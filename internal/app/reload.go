package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"ageage/internal/browser"
	"ageage/internal/config"
	"ageage/internal/ctl"
	"ageage/internal/llm"
	"ageage/internal/mcp"
	"ageage/internal/policy"
	"ageage/internal/runtime"
	"ageage/internal/sandbox"
	"ageage/internal/tools"
	"ageage/internal/workflow"

	"github.com/BurntSushi/toml"
)

type snapshot struct {
	version                  uint64
	loadedAt                 time.Time
	cfg                      *config.Config
	ext                      *config.ExtSnapshot
	roots                    *tools.RootSet
	llmClient, summaryClient *llm.Client
	policyCfg                policy.Config
	packs                    *runtime.PackCatalog
	runtime                  *runtime.Engine
	mcpMgr                   *mcp.Manager
	browser                  *browser.Browser
	workflowEng              *workflow.Engine
	restartRequired          bool
	restartFields            []string

	matrixToken     string
	workflowSources map[string][]byte
	usage           *llm.UsageTracker
	users           sync.WaitGroup
	retired         sync.Once
}

type ReloadResult struct {
	OK                 bool      `json:"ok"`
	Applied            bool      `json:"applied"`
	DryRun             bool      `json:"dry_run"`
	PreviousVersion    uint64    `json:"previous_version"`
	ConfigVersion      uint64    `json:"config_version"`
	ReloadedAt         time.Time `json:"reloaded_at"`
	RevokedApprovals   int       `json:"revoked_approvals"`
	DrainedMCPServers  []string  `json:"drained_mcp_servers"`
	Warnings           []string  `json:"warnings"`
	AppliedImmediately []string  `json:"applied_immediately"`
	AppliedNextSession []string  `json:"applied_next_session"`
	RestartRequired    bool      `json:"restart_required"`
	RestartFields      []string  `json:"restart_fields"`
}

func sandboxConfig(cfg *config.Config) sandbox.Config {
	return sandbox.Config{Backend: cfg.Sandbox.Backend, RW: cfg.Sandbox.RW, RO: cfg.Sandbox.RO,
		SystemRO: cfg.Sandbox.SystemRO, Network: cfg.Sandbox.Network}
}

func checkConfig(ctx context.Context, paths config.InstancePaths, cfg *config.Config, ext *config.ExtSnapshot, probe bool) error {
	var findings []error
	for _, issue := range config.Check(paths, cfg, ext, func(cfg *config.Config) error {
		if probe {
			return sandbox.Probe(ctx, sandboxConfig(cfg))
		}
		return nil
	}) {
		findings = append(findings, fmt.Errorf("%s: %s", issue.Field, issue.Message))
	}
	return errors.Join(findings...)
}

// CheckConfig validates configuration without starting a daemon.
func CheckConfig(ctx context.Context, paths config.InstancePaths) error {
	a := &application{paths: paths}
	cfg, err := config.Load(paths)
	if err != nil {
		return err
	}
	ext, err := config.LoadExt(paths, cfg, 1)
	if err != nil {
		return err
	}
	a.vault, err = openVault(paths)
	if err != nil {
		return err
	}
	a.registerVaultSecrets()
	_, err = a.resolveConfigSecrets(cfg)
	_, modelErr := llm.NewClient(llm.Config{Provider: llm.Provider(cfg.LLM.Provider), BaseURL: cfg.LLM.BaseURL})
	return errors.Join(checkConfig(ctx, paths, cfg, ext, true), err, modelErr, validateExtensions(paths, cfg, ext))
}

func (a *application) buildSnapshot(ctx context.Context, previous *snapshot, force bool) (*snapshot, error) {
	version := uint64(1)
	if previous != nil {
		version = previous.version + 1
	}
	cfg, err := config.Load(a.paths)
	if err != nil {
		return nil, err
	}
	ext, err := config.LoadExt(a.paths, cfg, version)
	if err != nil {
		return nil, err
	}
	resolved, err := a.resolveConfigSecrets(cfg)
	if err != nil {
		return nil, err
	}
	probe := force || previous == nil || !reflect.DeepEqual(previous.cfg.Sandbox, cfg.Sandbox)
	if err := checkConfig(ctx, a.paths, cfg, ext, probe); err != nil {
		return nil, err
	}
	s := &snapshot{version: version, loadedAt: time.Now().UTC(), cfg: cfg, ext: ext,
		matrixToken: resolved["matrix.access_token"], restartFields: []string{}, usage: &llm.UsageTracker{}}
	if previous != nil {
		s.usage = previous.usage
	}
	if err := a.wire(s, resolved); err != nil {
		_ = s.close()
		return nil, err
	}
	if previous != nil {
		identity := a.matrixIdentity
		for _, field := range []struct{ key, startup, candidate string }{
			{"matrix.homeserver", identity.Homeserver, cfg.Matrix.Homeserver},
			{"matrix.user_id", identity.UserID, cfg.Matrix.UserID},
			{"matrix.access_token", identity.AccessToken, s.matrixToken},
		} {
			if field.startup != field.candidate {
				s.restartFields = append(s.restartFields, field.key)
			}
		}
	}
	s.restartRequired = len(s.restartFields) > 0
	return s, nil
}

func (a *application) resolveConfigSecrets(cfg *config.Config) (map[string]string, error) {
	if strings.TrimSpace(cfg.LLM.Model) == "" {
		return nil, errors.New("llm.model is required")
	}
	if cfg.Matrix.Homeserver != "" {
		u, err := url.Parse(cfg.Matrix.Homeserver)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
			cfg.Matrix.UserID == "" || cfg.Matrix.AccessToken == "" {
			return nil, errors.New("Matrix requires a valid homeserver URL, user ID, and access token")
		}
	}
	refs := map[string]string{
		"llm.api_key": cfg.LLM.APIKey, "matrix.access_token": cfg.Matrix.AccessToken,
		"web_search.api_key": cfg.WebSearch.APIKey, "web_search.brave_api_key": cfg.WebSearch.BraveAPIKey,
		"web_search.tavily_api_key": cfg.WebSearch.TavilyAPIKey,
	}
	for name, tier := range cfg.LLM.Tiers {
		refs["llm.tiers."+name+".api_key"] = tier.APIKey
	}
	for name, server := range cfg.MCP.Servers {
		for key, value := range server.Env {
			refs["mcp.servers."+name+".env."+key] = value
		}
	}
	a.credMu.Lock()
	defer a.credMu.Unlock()
	resolved := make(map[string]string, len(refs))
	for field, ref := range refs {
		value, err := config.ResolveSecret(ref, func(name string) (string, bool) {
			if a.vault == nil {
				return "", false
			}
			return a.vault.Get(name)
		})
		if err != nil {
			return nil, fmt.Errorf("%s: secret reference could not be resolved", field)
		}
		resolved[field] = value
		a.secrets.add(value)
	}
	return resolved, nil
}

func (a *application) lease() (*snapshot, func()) {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	s := a.active.Load()
	s.users.Add(1)
	return s, s.users.Done
}

func (s *snapshot) close() error {
	var err error
	if s.mcpMgr != nil {
		err = s.mcpMgr.CloseAll()
	}
	if s.browser != nil {
		err = errors.Join(err, s.browser.Close())
	}
	if s.roots != nil {
		err = errors.Join(err, s.roots.Close())
	}
	return err
}

func (a *application) retire(s *snapshot) {
	s.retired.Do(func() {
		a.cleanup.Go(func() {
			s.users.Wait()
			if err := s.close(); err != nil {
				a.report("snapshot cleanup", err)
			}
		})
	})
}

func (a *application) publish(s *snapshot) int {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	previous := a.active.Swap(s)
	revoked := 0
	if previous != nil && previous.policyCfg.PolicyVersion != s.policyCfg.PolicyVersion {
		revoked = a.approvals.RevokeForPolicyVersion(previous.policyCfg.PolicyVersion)
	}
	a.approvals.SetApproverUsers(s.cfg.Matrix.ApproverUsers)
	a.db.SetRoomLogMaxPerRoom(s.cfg.Storage.RoomLogMaxPerRoom)
	a.db.SetStagedMaxBytes(s.cfg.Storage.StagedMaxBytes)
	a.scheduler.SetCatchUp(s.cfg.Cron.CatchUp)
	if a.matrix != nil {
		cfg := s.cfg.Matrix
		cfg.Homeserver, cfg.UserID, cfg.AccessToken = a.matrixIdentity.Homeserver, a.matrixIdentity.UserID, a.matrixIdentity.AccessToken
		a.matrix.UpdateConfig(cfg, s.cfg.Multimodal)
	}
	return revoked
}

func (a *application) reload(ctx context.Context, force, dryRun bool) (ReloadResult, error) {
	if !a.reloadMu.TryLock() {
		return ReloadResult{}, apiError(409, "conflict", "A reload is already running.", true)
	}
	defer a.reloadMu.Unlock()
	if a.draining.Load() {
		return ReloadResult{}, apiError(503, "shutting_down", "Daemon is shutting down.", true)
	}
	previous := a.active.Load()
	result := ReloadResult{DryRun: dryRun, PreviousVersion: previous.version, ConfigVersion: previous.version,
		DrainedMCPServers: []string{}, Warnings: []string{}, AppliedImmediately: []string{}, AppliedNextSession: []string{}}
	candidate, err := a.buildSnapshot(ctx, previous, force)
	if ctx.Err() != nil {
		if candidate != nil {
			a.retire(candidate)
		}
		return result, ctx.Err()
	}
	if err != nil {
		failure := apiError(412, "precondition_failed", "Configuration validation failed.", false)
		failure.Details = map[string]any{"file": a.paths.ConfigFile(), "reason": a.secrets.scrub(err.Error())}
		var parse toml.ParseError
		var check workflow.CheckError
		switch {
		case errors.As(err, &parse):
			failure.Details["line"], failure.Details["column"] = parse.Position.Line, parse.Position.Col
			failure.Details["reason"] = "Invalid TOML syntax or value."
		case errors.As(err, &check):
			failure.Details["file"], failure.Details["line"], failure.Details["column"] = check.File, check.Line, check.Column
		}
		return result, failure
	}
	result.OK, result.RestartRequired, result.RestartFields = true, candidate.restartRequired, candidate.restartFields
	if dryRun {
		a.retire(candidate)
		return result, nil
	}
	result.RevokedApprovals = a.publish(candidate)
	result.Applied, result.ConfigVersion, result.ReloadedAt = true, candidate.version, candidate.loadedAt
	result.AppliedImmediately = []string{"permissions", "matrix admission", "storage limits", "cron settings", "models and tool packs for new runs", "skills and workflows for new runs"}
	result.AppliedNextSession = []string{"SOUL.md", "AGENT.md", "preloaded memory", "static prompt pack index"}
	for _, health := range previous.mcpMgr.Health() {
		if health.State == "connected" || health.State == "connecting" {
			result.Warnings = append(result.Warnings, "Previous MCP connections close after their active runs finish.")
			break
		}
	}
	a.retire(previous)
	return result, nil
}

func policyChanged(old, next *config.Config) bool {
	return !reflect.DeepEqual(old.Permissions, next.Permissions) ||
		!reflect.DeepEqual(old.Sandbox, next.Sandbox) ||
		!reflect.DeepEqual(old.Tools, next.Tools) ||
		!reflect.DeepEqual(old.MCP, next.MCP) ||
		!reflect.DeepEqual(old.Matrix.ApproverUsers, next.Matrix.ApproverUsers) ||
		!slices.Equal(old.Matrix.AdminUsers, next.Matrix.AdminUsers) ||
		!slices.Equal(old.Matrix.TriggerUsers, next.Matrix.TriggerUsers) ||
		!slices.Equal(old.Matrix.Rooms, next.Matrix.Rooms)
}

func (a *application) policyVersion(s *snapshot) string {
	if active := a.active.Load(); active != nil && !policyChanged(active.cfg, s.cfg) {
		return active.policyCfg.PolicyVersion
	}
	return fmt.Sprint(s.version)
}

func workflowName(name string) string {
	return strings.TrimSuffix(name, ".star")
}

func (h controlHandler) Reload(ctx context.Context, req ctl.ReloadRequest) (any, error) {
	ctx, done, err := h.requestContext(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return h.reload(ctx, req.Force, req.DryRun)
}

func (a *application) safeConfigError(err error) error {
	var parse toml.ParseError
	if errors.As(err, &parse) {
		return fmt.Errorf("invalid TOML syntax or value in %s at line %d, column %d", a.paths.ConfigFile(), parse.Position.Line, parse.Position.Col)
	}
	return errors.New(a.secrets.scrub(err.Error()))
}
