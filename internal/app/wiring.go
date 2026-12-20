package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"ageage/internal/browser"
	"ageage/internal/config"
	"ageage/internal/llm"
	"ageage/internal/mcp"
	"ageage/internal/policy"
	"ageage/internal/runtime"
	"ageage/internal/tools"
	"ageage/internal/workflow"
)

func validateExtensions(paths config.InstancePaths, cfg *config.Config, ext *config.ExtSnapshot) error {
	known := knownWorkflowTools(cfg)
	for _, endpoint := range []string{cfg.WebSearch.BaseURL, cfg.WebSearch.SearXNGURL} {
		if endpoint == "" {
			continue
		}
		u, err := url.Parse(endpoint)
		if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
			return errors.New("invalid web search endpoint")
		}
	}
	enabled := make(map[string]bool)
	for _, name := range slices.Concat(cfg.Tools.Always, cfg.Tools.OnDemand) {
		if _, ok := builtinPackSpecs[name]; !ok {
			return fmt.Errorf("unknown tool pack %q", name)
		}
		if enabled[name] {
			return fmt.Errorf("duplicate tool pack %q", name)
		}
		enabled[name] = true
	}
	for name := range cfg.MCP.Servers {
		if _, exists := builtinPackSpecs[name]; exists || name == runtime.OpenPackToolName {
			return fmt.Errorf("MCP server %q collides with a built-in pack", name)
		}
		enabled[name] = true
	}
	for name, skill := range ext.Skills {
		if enabled[name] || name == runtime.OpenPackToolName {
			return fmt.Errorf("skill %q collides with a tool pack", name)
		}
		for _, required := range skill.Requires {
			if !enabled[required] {
				return fmt.Errorf("skill %q requires unavailable pack %q", name, required)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(ext.Workflows)) {
		file := ext.Workflows[name]
		if len(file.Source) > 1<<20 {
			return fmt.Errorf("workflow %q exceeds 1 MiB", name)
		}
		for _, finding := range workflow.CheckSource(filepath.Join(paths.ExtDir(), "workflows", file.Filename), []byte(file.Source), known) {
			return finding
		}
	}
	return nil
}

func (a *application) wire(s *snapshot, secrets map[string]string) (err error) {
	cfg := s.cfg
	if err := validateExtensions(a.paths, cfg, s.ext); err != nil {
		return err
	}
	llmCfg := llm.Config{Provider: llm.Provider(cfg.LLM.Provider), BaseURL: cfg.LLM.BaseURL,
		APIKey: secrets["llm.api_key"], Model: cfg.LLM.Model}
	s.llmClient, err = llm.NewClient(llmCfg)
	if err != nil {
		return err
	}
	s.summaryClient = s.llmClient
	if cfg.LLM.SummaryModel != "" && cfg.LLM.SummaryModel != cfg.LLM.Model {
		llmCfg.Model = cfg.LLM.SummaryModel
		s.summaryClient, err = llm.NewClient(llmCfg)
		if err != nil {
			return err
		}
	}
	if err := a.wireBoundaries(s, secrets); err != nil {
		return err
	}
	if a.vault != nil {
		s.policyCfg.AuthorizeCredential = func(rule policy.CredentialRule) bool {
			if rule.Tool != "web_search" || rule.ActionKey != "web_search/search" || rule.Field != "credential" {
				return false
			}
			target, err := url.Parse(rule.CanonicalScope)
			if err != nil || target.Scheme != "https" || target.Hostname() == "" {
				return false
			}
			meta, ok := a.vault.Metadata(rule.Name)
			return ok && slices.Contains(meta.AllowedTools, rule.Tool) &&
				slices.ContainsFunc(meta.AllowedHosts, func(host string) bool { return strings.EqualFold(host, target.Hostname()) })
		}
		s.policyCfg.LookupCredential = func(_ context.Context, name string) (string, error) {
			value, ok := a.vault.Get(name)
			if !ok {
				return "", errors.New("credential not found")
			}
			return value, nil
		}
	}
	s.policyCfg.IsCurrent = func() bool {
		current := a.active.Load()
		return !a.draining.Load() && current != nil && current.policyCfg.PolicyVersion == s.policyCfg.PolicyVersion
	}

	s.browser = browser.New(browser.Config{Headless: cfg.Browser.Headless, BinaryPath: cfg.Browser.Binary,
		Timeout: seconds(cfg.Browser.TimeoutSec), IdleTTL: seconds(cfg.Browser.IdleTimeoutSec),
		Network: tools.NewNetworkPolicy(cfg.Browser.AllowedDomains, nil)})

	s.workflowSources = make(map[string][]byte, len(s.ext.Workflows))
	for name, wf := range s.ext.Workflows {
		s.workflowSources[name] = []byte(wf.Source)
	}
	s.workflowEng = a.workflowHost(s, llmCfg, secrets)
	builtin := a.builtinPacks(s, secrets)
	always, onDemand := make(map[string]runtime.Pack), make(map[string]runtime.Pack)
	for _, name := range cfg.Tools.Always {
		always[name] = builtin[name]
	}
	for _, name := range cfg.Tools.OnDemand {
		onDemand[name] = builtin[name]
	}
	for name := range cfg.MCP.Servers {
		onDemand[name] = runtime.Pack{Description: "External MCP tools.", Open: func(ctx context.Context) ([]policy.Tool, error) {
			return s.mcpMgr.OpenServer(ctx, name)
		}}
	}

	s.packs = runtime.NewPackCatalog(runtime.PackCatalogOptions{Store: a.db, Always: always, OnDemand: onDemand,
		Skills: s.ext.Skills, Workflows: s.ext.Workflows, MaxOpenPacks: cfg.Tools.MaxOpenPacks})
	s.runtime, err = runtime.NewEngine(runtime.EngineOptions{Store: a.db, Client: s.llmClient,
		SummaryClient: s.summaryClient, Config: *cfg, Policy: s.policyCfg, Packs: s.packs,
		MemoryPath: a.paths.MemoryFile(), Usage: s.usage,
		Prompt: runtime.PromptSnapshot{AgentName: cfg.Agent.Name, AgentAliases: cfg.Agent.Aliases,
			Soul: s.ext.Soul, Agent: s.ext.Agent,
			SandboxSummary: cfg.Sandbox.Backend + " (network=" + cfg.Sandbox.Network + ")"}})
	return err
}

func workflowLimits(cfg *config.Config) workflow.Limits {
	return workflow.Limits{Timeout: seconds(cfg.Limits.RunTimeoutSec), MaxTokens: cfg.Limits.MaxRunTokens}
}

func (a *application) workflowHost(s *snapshot, base llm.Config, secrets map[string]string) *workflow.Engine {
	type endpoint struct {
		provider llm.Provider
		url, key string
	}
	endpointFor := func(cfg llm.Config) endpoint { return endpoint{cfg.Provider, cfg.BaseURL, cfg.APIKey} }
	clients := map[endpoint]*llm.Client{endpointFor(base): s.llmClient}
	var clientsMu sync.Mutex
	clientFor := func(cfg llm.Config) (*llm.Client, error) {
		key := endpointFor(cfg)
		clientsMu.Lock()
		defer clientsMu.Unlock()
		if client := clients[key]; client != nil {
			return client, nil
		}
		client, err := llm.NewClient(cfg)
		if err == nil {
			clients[key] = client
		}
		return client, err
	}
	return &workflow.Engine{
		CallTool: func(ctx context.Context, name string, args map[string]any) (any, error) {
			raw, err := json.Marshal(args)
			if err != nil {
				return nil, err
			}
			result, err := s.runtime.DispatchWorkflowTool(ctx, runScope(ctx).dispatch, name, string(raw))
			return result.Text, err
		},
		IsIdempotent: func(ctx context.Context, name string, args map[string]any) bool {
			raw, err := json.Marshal(args)
			return err == nil && s.runtime.WorkflowToolIsIdempotent(ctx, runScope(ctx).dispatch, name, raw)
		},
		CallLLM: func(ctx context.Context, prompt, tier string, extract bool) (any, error) {
			model := s.cfg.LLM.Model
			cfg := base
			temperature, maxTokens := s.cfg.LLM.Temperature, s.cfg.LLM.MaxTokens
			if tier != "" && tier != "default" && tier != "base" {
				override, ok := s.cfg.LLM.Tiers[tier]
				if !ok {
					return nil, errors.New("unknown model tier")
				}
				if override.Model != "" {
					model = override.Model
				}
				if override.Provider != "" {
					cfg.Provider = llm.Provider(override.Provider)
					if cfg.Provider != base.Provider {
						cfg.BaseURL = ""
					}
				}
				if override.BaseURL != "" {
					cfg.BaseURL = override.BaseURL
				}
				if cfg.Provider != base.Provider || cfg.BaseURL != base.BaseURL {
					cfg.APIKey = ""
				}
				if override.APIKey != "" {
					cfg.APIKey = secrets["llm.tiers."+tier+".api_key"]
				}
				if override.Temperature != nil {
					temperature = *override.Temperature
				}
				if override.MaxTokens > 0 {
					maxTokens = override.MaxTokens
				}
			}
			client, err := clientFor(cfg)
			if err != nil {
				return nil, err
			}
			req := llm.ChatRequest{Model: model, Temperature: &temperature, Messages: []llm.Message{{Role: "user", Content: prompt}}}
			if extract {
				req.ResponseFormat = &llm.ResponseFormat{Type: "json_object"}
			}
			promptTokens := llm.EstimateTokens(req.Messages, nil)
			output, settle, err := workflow.ReserveModelTokens(ctx, promptTokens, maxTokens)
			req.MaxTokens = output
			if err != nil {
				return nil, err
			}
			response, err := client.Complete(ctx, req)
			if err != nil {
				_ = settle(0)
				return nil, err
			}
			completion := response.Usage.CompletionTokens
			if completion <= 0 {
				completion = llm.EstimateTokens([]llm.Message{response.Message}, nil)
			}
			used := max(response.Usage.TotalTokens, max(promptTokens, response.Usage.PromptTokens)+completion)
			if err := settle(used); err != nil {
				return nil, err
			}
			s.usage.Add(response.Usage)
			runScope(ctx).usage.Add(response.Usage)
			text := a.secrets.scrub(response.Message.Content)
			if extract {
				var value any
				err := json.Unmarshal([]byte(text), &value)
				return value, err
			}
			return text, nil
		},
		NotifyContext: a.notify,
	}
}

func seconds(value int) time.Duration { return time.Duration(value) * time.Second }

func toolWorkDir(paths config.InstancePaths, cfg *config.Config) string {
	for _, path := range slices.Concat(cfg.Sandbox.RW, cfg.Sandbox.RO) {
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			return path
		}
	}
	return paths.DataDir
}

func knownWorkflowTools(cfg *config.Config) map[string]bool {
	names := KnownTools()
	names["mcp::*"] = len(cfg.MCP.Servers) > 0
	return names
}

// wireBoundaries builds the local policy and MCP configuration without starting any processes.
func (a *application) wireBoundaries(s *snapshot, secrets map[string]string) (err error) {
	cfg := s.cfg
	protected := []string{a.paths.DBFile(), a.paths.DBFile() + "-wal", a.paths.DBFile() + "-shm",
		a.paths.DBFile() + "-journal", a.paths.StagedDir(), a.paths.RuntimeDir, a.paths.MasterKeyFile(), a.paths.CredentialsFile(), a.paths.MemoryFile()}
	workDir := toolWorkDir(a.paths, cfg)
	s.roots, err = tools.NewRootSet(tools.RootOptions{RO: cfg.Sandbox.RO, RW: cfg.Sandbox.RW,
		WorkDir: workDir, ConfigDir: a.paths.ConfigDir, ProtectedPaths: protected})
	if err != nil {
		return err
	}
	s.policyCfg = policy.Config{PolicyVersion: a.policyVersion(s), RO: cfg.Sandbox.RO, RW: cfg.Sandbox.RW,
		WorkDir: workDir, ConfigDir: a.paths.ConfigDir, ProtectedPaths: protected,
		DenyNetwork: cfg.Tools.DenyNetwork, BashApproval: cfg.Tools.Bash.Approval, BashExtraDangerous: cfg.Tools.Bash.ExtraDangerous,
		CrossDomainSend: func(ctx context.Context, tool string) bool {
			return tool == "send_file" && runScope(ctx).matrix
		},
		ParseArgs: llm.ParseArgs, Scrub: a.secrets.scrub, Approvals: a.approvals,
		SendApproval: a.sendApproval, VirtualRead: tools.IsVirtualDoc, PathFields: policy.BuiltinPathFields()}
	for _, rule := range cfg.Permissions {
		s.policyCfg.Rules = append(s.policyCfg.Rules, policy.Rule{Tool: rule.Match.Tool, Risk: rule.Match.Risk, Path: rule.Match.Path,
			Command: rule.Match.Command, ReadOnly: rule.Match.ReadOnly, Action: policy.Action(rule.Action)})
	}
	if _, err := policy.NewToolDispatcher(s.policyCfg); err != nil {
		return err
	}
	var mcpServers []mcp.ServerConfig
	for name, cfg := range cfg.MCP.Servers {
		env := make(map[string]string, len(cfg.Env))
		for key := range cfg.Env {
			env[key] = secrets["mcp.servers."+name+".env."+key]
		}
		mcpServers = append(mcpServers, mcp.ServerConfig{Name: name, Command: cfg.Command, Args: cfg.Args,
			Env: env, Trusted: cfg.Trusted, Timeout: seconds(cfg.TimeoutSec)})
	}
	s.mcpMgr, err = mcp.NewManager(mcpServers)
	if err != nil {
		return err
	}

	return err
}
