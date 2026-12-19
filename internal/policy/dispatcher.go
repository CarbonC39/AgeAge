package policy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ageage/internal/shellrisk"

	"github.com/bmatcuk/doublestar/v4"
)

type Config struct {
	revoked             *atomic.Bool // shared by all tool sets bound to this prepared snapshot
	PolicyVersion       string
	IsCurrent           func() bool
	RO, RW              []string
	HomeDir, WorkDir    string
	ConfigDir           string
	ProtectedPaths      []string
	DenyNetwork         bool
	BashApproval        string
	BashExtraDangerous  []string
	CrossDomainSend     func(context.Context, string) bool
	Rules               []Rule
	PathFields          map[string][]PathField
	VirtualRead         func(workDir, path string) bool
	ParseArgs           func(string) (json.RawMessage, error)
	Approvals           *ApprovalManager
	SendApproval        func(context.Context, ApprovalRequest) (eventID string, err error)
	ApprovalTimeout     time.Duration
	AuthorizeCredential func(CredentialRule) bool
	Credentials         []CredentialRule
	LookupCredential    func(context.Context, string) (string, error)
	Scrub               ScrubFunc
}

// DispatchRequest carries the trusted caller scope and untrusted tool arguments.
// Nil tool sets are unrestricted. Empty non-nil sets permit no tools.
type DispatchRequest struct {
	Tool, Args                                     string
	RoomID, ThreadID, SessionID, RunID, ApproverID string
	AllowedTools, ParentTools                      []string
	Unattended, Cron                               bool
	// OnExecute runs after approval and validation, just before invoking the tool.
	OnExecute func()
}

type ToolDispatcher struct {
	mu     sync.RWMutex
	config *Config
	tools  map[string]Tool
}

func NewToolDispatcher(cfg Config, tools ...Tool) (*ToolDispatcher, error) {
	d := &ToolDispatcher{}
	if err := d.UpdatePolicy(cfg); err != nil {
		return nil, err
	}
	return d.WithTools(tools...)
}

// WithTools binds a tool set to the current prepared policy snapshot.
func (d *ToolDispatcher) WithTools(tools ...Tool) (*ToolDispatcher, error) {
	d.mu.RLock()
	cfg := d.config
	d.mu.RUnlock()
	bound := &ToolDispatcher{config: cfg, tools: make(map[string]Tool, len(tools))}
	for _, tool := range tools {
		if tool == nil || tool.Name() == "" {
			return nil, errors.New("registered tools must have a name")
		}
		name := tool.Name()
		if _, exists := bound.tools[name]; exists {
			return nil, fmt.Errorf("duplicate tool %q", name)
		}
		bound.tools[name] = tool
	}
	return bound, nil
}

// UpdatePolicy publishes a validated snapshot and revokes the previous version.
func (d *ToolDispatcher) UpdatePolicy(cfg Config) error {
	if err := prepareConfig(&cfg); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if previous := d.config; previous != nil {
		if previous.PolicyVersion == cfg.PolicyVersion {
			return errors.New("updated policy requires a new version")
		}
		previous.revoked.Store(true)
		if previous.Approvals != nil {
			previous.Approvals.RevokeForPolicyVersion(previous.PolicyVersion)
		}
	}
	cfg.revoked = new(atomic.Bool)
	d.config = &cfg
	return nil
}

func (cfg *Config) current() bool {
	return !cfg.revoked.Load() && (cfg.IsCurrent == nil || cfg.IsCurrent())
}

func prepareConfig(cfg *Config) error {
	if cfg.PolicyVersion == "" || cfg.ParseArgs == nil {
		return errors.New("policy version and argument parser are required")
	}
	if cfg.HomeDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("resolve policy home directory: %w", err)
		}
		cfg.HomeDir = home
	}
	if cfg.WorkDir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("resolve policy working directory: %w", err)
		}
		cfg.WorkDir = cwd
	}
	if !filepath.IsAbs(cfg.WorkDir) || (cfg.HomeDir != "" && !filepath.IsAbs(cfg.HomeDir)) {
		return errors.New("policy working directory and home must be absolute")
	}
	for _, roots := range []*[]string{&cfg.RO, &cfg.RW, &cfg.ProtectedPaths} {
		*roots = slices.Clone(*roots)
		for index, root := range *roots {
			expanded := expandHome(root, cfg.HomeDir)
			if !filepath.IsAbs(expanded) {
				return errors.New("policy mount and protected paths must be absolute")
			}
			canonical, err := resolvePath(filepath.Clean(expanded))
			if err != nil {
				return fmt.Errorf("resolve policy path %q: %w", root, err)
			}
			(*roots)[index] = canonical
		}
	}
	if cfg.ConfigDir != "" {
		path := expandHome(cfg.ConfigDir, cfg.HomeDir)
		if !filepath.IsAbs(path) {
			return errors.New("policy config directory must be absolute")
		}
		resolved, err := resolvePath(filepath.Clean(path))
		if err != nil {
			return fmt.Errorf("resolve policy config directory: %w", err)
		}
		cfg.ConfigDir = resolved
	}
	cfg.Rules = slices.Clone(cfg.Rules)
	for i := range cfg.Rules {
		rule := &cfg.Rules[i]
		if rule.Action != Allow && rule.Action != Ask && rule.Action != Deny {
			return fmt.Errorf("invalid action in permission rule %d", i+1)
		}
		if rule.Risk != "" && rule.Risk != string(Low) && rule.Risk != string(Medium) && rule.Risk != string(High) {
			return fmt.Errorf("invalid risk in permission rule %d", i+1)
		}
		rule.Path = expandHome(rule.Path, cfg.HomeDir)
		for _, pattern := range []string{rule.Tool, rule.Path} {
			if !doublestar.ValidatePattern(pattern) {
				return fmt.Errorf("invalid glob in permission rule %d", i+1)
			}
		}
		if rule.Path != "" {
			prefix, suffix := rule.Path, ""
			if i := strings.IndexAny(prefix, `*?[{\`); i >= 0 {
				split := strings.LastIndex(prefix[:i], "/") + 1
				prefix, suffix = prefix[:split], prefix[split:]
			}
			if prefix != "" {
				canonical, err := resolvePath(filepath.Clean(prefix))
				if err != nil {
					return fmt.Errorf("resolve permission rule %d: %w", i+1, err)
				}
				rule.Path = strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`, "{", `\{`).Replace(filepath.ToSlash(canonical))
				if suffix != "" {
					rule.Path = strings.TrimSuffix(rule.Path, "/") + "/" + suffix
				}
			}
		}
		if rule.ReadOnly != nil {
			readOnly := *rule.ReadOnly
			rule.ReadOnly = &readOnly
		}
	}
	cfg.PathFields = maps.Clone(cfg.PathFields)
	for name, fields := range cfg.PathFields {
		cfg.PathFields[name] = slices.Clone(fields)
	}
	cfg.Credentials = slices.Clone(cfg.Credentials)
	cfg.BashExtraDangerous = slices.Clone(cfg.BashExtraDangerous)
	if cfg.ApprovalTimeout <= 0 {
		cfg.ApprovalTimeout = 2 * time.Minute
	}
	return nil
}

func (d *ToolDispatcher) Dispatch(ctx context.Context, req DispatchRequest) (result ToolResult, err error) {
	d.mu.RLock()
	cfg := d.config
	d.mu.RUnlock()
	stage := "policy checks"
	// Never format a panic value. Tools and scrubbers may panic with credentials.
	defer func() {
		if recovered := recover(); recovered != nil {
			_, file, line, _ := runtime.Caller(2)
			result = ToolResult{}
			err = &ErrorEnvelope{Category: Internal,
				Message: fmt.Sprintf("Tool %.128q panicked during %s (%T at %s:%d).", req.Tool, stage, recovered, filepath.Base(file), line),
				Hint:    "Check the tool implementation and any partial side effects before retrying."}
		}
	}()
	var secretValues []string
	defer func() {
		previous := stage
		stage = "result redaction"
		result, err = scrubResult(result, err, cfg.Scrub, secretValues)
		stage = previous
	}()

	if !cfg.current() {
		return ToolResult{}, failure(ApprovalDenied, "Policy changed before execution.")
	}
	if InScheduledRun(ctx) {
		req.Cron, req.Unattended = true, true
	}
	tool, ok := d.tools[req.Tool]
	if !ok {
		return ToolResult{}, failure(NotFound, "Tool is unavailable.")
	}
	meta := tool.Meta()
	classifier, composite := tool.(ActionClassifier)

	// 1. Check the instance ceiling against any already-decodable path arguments.
	if cfg.DenyNetwork && meta.Network {
		return ToolResult{}, failure(NetworkBlocked, "The instance blocks network access.")
	}
	if preview, previewErr := decodeObject(json.RawMessage(req.Args)); previewErr == nil {
		paths, err := cfg.localPaths(req.Tool, preview)
		if err != nil {
			return ToolResult{}, err
		}
		if !composite && !cfg.allowPaths(paths, meta) {
			return ToolResult{}, failure(PermissionDenied, "The operation requires a writable mount.")
		}
	}

	// 2. Evaluate the caller and parent tool sets.
	if (req.AllowedTools != nil && !slices.Contains(req.AllowedTools, req.Tool)) ||
		(req.ParentTools != nil && !slices.Contains(req.ParentTools, req.Tool)) ||
		(req.Cron && strings.HasPrefix(req.Tool, "cron_")) {
		return ToolResult{}, failure(PermissionDenied, "Tool is outside the caller's authorized tool set.")
	}

	// 3. Repair and canonicalize arguments before hashing them.
	stage = "argument parsing"
	raw, err := cfg.ParseArgs(req.Args)
	if err != nil {
		return ToolResult{}, failure(InvalidArgs, "Tool arguments are invalid JSON: "+err.Error())
	}
	args, err := decodeObject(raw)
	if err != nil {
		return ToolResult{}, err
	}
	paths, err := cfg.localPaths(req.Tool, args)
	if err != nil {
		return ToolResult{}, err
	}
	for _, path := range paths {
		args[path.field.Name] = path.path
	}
	canonical, err := json.Marshal(args)
	if err != nil {
		return ToolResult{}, failure(InvalidArgs, "Tool arguments could not be canonicalized.")
	}
	sum := sha256.Sum256(canonical)
	hash := hex.EncodeToString(sum[:])

	// 4. Classify the concrete operation and enforce the remaining ceiling checks.
	stage = "action classification"
	info := ActionInfo{Meta: meta, ActionKey: req.Tool, ActionLabel: req.Tool}
	command, _ := args["command"].(string)
	if composite {
		info, err = classifier.ClassifyAction(slices.Clone(canonical))
		if err != nil {
			return ToolResult{}, err
		}
		if info.ActionKey == "" {
			return ToolResult{}, failure(Internal, "Tool classifier omitted its action key.")
		}
		if !strings.HasPrefix(info.ActionKey, req.Tool+"/") {
			info.ActionKey = req.Tool + "/" + info.ActionKey
		}
		info.Meta.UntrustedMCP = info.Meta.UntrustedMCP || meta.UntrustedMCP
	}
	info.Meta.Name = req.Tool
	if info.Meta.Risk == "" {
		info.Meta.Risk = Medium
	}
	var shell shellrisk.Result
	if req.Tool == "bash" {
		cwd, _ := args["cwd"].(string)
		if cwd == "" {
			cwd = cfg.WorkDir
		}
		shell = shellrisk.Classify(command, shellrisk.Options{
			Home: cfg.HomeDir, WorkDir: cwd, WritableRoots: cfg.RW, ExtraPatterns: cfg.BashExtraDangerous,
		})
		if command == "" || strings.Contains(command, "{{cred:") {
			shell.Dangerous = true
			if !slices.Contains(shell.Reasons, "unanalyzable") {
				shell.Reasons = append(shell.Reasons, "unanalyzable")
			}
		}
		info.Meta.Risk = Medium
		if shell.Dangerous {
			info.Meta.Risk = High
			slog.InfoContext(ctx, "Bash command flagged", "approval", cfg.BashApproval, "reasons", shell.Reasons)
		}
		// Bash grants always cover the full canonical arguments.
		info.CanonicalScope = hash
	}
	if info.ActionLabel == "" {
		info.ActionLabel = info.ActionKey
	}
	if info.CanonicalScope == "" {
		switch {
		case command != "":
			info.CanonicalScope = hash
		case len(paths) == 1:
			info.CanonicalScope = paths[0].path
		}
	}
	if info.Summary == "" {
		switch {
		case command != "":
			info.Summary = command
		case len(paths) == 1:
			info.Summary = paths[0].path
		default:
			info.Summary = info.ActionLabel
		}
	}
	if shell.Dangerous {
		info.Summary = "flagged: " + strings.Join(shell.Reasons, "; ") + "\n" + info.Summary
	}
	if cfg.CrossDomainSend != nil && cfg.CrossDomainSend(ctx, req.Tool) {
		info.CrossDomain = true
	}
	if cfg.DenyNetwork && (info.Meta.Network || info.CrossDomain) {
		return ToolResult{}, failure(NetworkBlocked, "The instance blocks network access.")
	}
	if !cfg.allowPaths(paths, info.Meta) {
		return ToolResult{}, failure(PermissionDenied, "The operation requires a writable mount.")
	}
	var references map[string]string
	if containsCredentialReference(args) {
		references, err = cfg.credentialReferences(info, args)
		if err != nil {
			return ToolResult{}, err
		}
	}
	hasCredentials := len(references) > 0
	info.Meta.SensitiveData = info.Meta.SensitiveData || hasCredentials

	// 5. Evaluate the first matching permission rule.
	action := cfg.evaluate(info, paths, command)
	if action == Deny {
		return ToolResult{}, failure(PermissionDenied, "The instance policy denies this operation.")
	}

	// 6. Resolve an interactive approval if required.
	stage = "approval"
	approver := req.ApproverID
	if action == Ask {
		approval := ApprovalRequest{
			RoomID: req.RoomID, ThreadID: req.ThreadID, SessionID: req.SessionID, RunID: req.RunID,
			ApproverID: req.ApproverID, PolicyVersion: cfg.PolicyVersion, Tool: req.Tool,
			ActionKey: info.ActionKey, ActionLabel: info.ActionLabel, CanonicalScope: info.CanonicalScope,
			ArgsHash: hash, Summary: info.Summary,
			AllowAlways: !hasCredentials && !info.Meta.SensitiveData && !info.CrossDomain &&
				info.Meta.Risk != High && !info.Meta.UntrustedMCP,
		}
		if err := d.approve(ctx, cfg, req, approval, &approver); err != nil {
			return ToolResult{}, err
		}
	}
	if err := d.checkCurrent(ctx, cfg, req.Tool, args, paths, info.Meta); err != nil {
		return ToolResult{}, err
	}

	// 7. Substitute credentials only into explicitly authorized fields.
	stage = "credential resolution"
	if hasCredentials {
		references, err = cfg.credentialReferences(info, args)
		if err != nil {
			return ToolResult{}, err
		}
		canonical, secretValues, err = cfg.injectCredentials(ctx, args, references)
		if err != nil {
			return ToolResult{}, err
		}
	}

	// 8. Execute with a deadline. The deferred scrub covers results and errors.
	if err := d.checkCurrent(ctx, cfg, req.Tool, args, paths, info.Meta); err != nil {
		return ToolResult{}, err
	}

	if action == Ask && !cfg.Approvals.IsApprover(approver) {
		return ToolResult{}, failure(ApprovalDenied, "The resolving approver is no longer authorized.")
	}
	timeout := info.Meta.Timeout
	if timeout <= 0 {
		timeout = time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	scope, _ := CallerScopeFromContext(ctx)
	if req.SessionID != "" || req.RoomID != "" {
		scope.RoomID, scope.ThreadID, scope.SessionID = req.RoomID, req.ThreadID, req.SessionID
	}
	if req.RunID != "" {
		scope.RunID = req.RunID
	}
	scope.Unattended = scope.Unattended || req.Unattended || req.Cron
	stage = "execution"
	if req.OnExecute != nil {
		req.OnExecute()
	}
	result, err = tool.Execute(WithCallerScope(ctx, scope), canonical)
	if ctx.Err() != nil {
		return ToolResult{}, contextFailure(ctx.Err())
	}
	return result, err
}

func (cfg Config) allowPaths(paths []checkedPath, meta ToolMeta) bool {
	for _, path := range paths {
		if !meta.ReadOnly && !path.field.ReadOnly && !cfg.writable(path.path) {
			return false
		}
	}
	return true
}

func (cfg Config) evaluate(info ActionInfo, paths []checkedPath, command string) Action {
	meta := info.Meta
	for _, rule := range cfg.Rules {
		// Shell arguments can themselves select programs or change their behavior.
		// Only an explicit, exact bash command may bypass approval.
		if meta.Name == "bash" && rule.Action == Allow && (rule.Tool != "bash" || rule.Command == "") {
			continue
		}
		if !match(rule.Tool, meta.Name) || !commandMatches(rule, command) ||
			(rule.Risk != "" && rule.Risk != string(meta.Risk)) ||
			(rule.ReadOnly != nil && *rule.ReadOnly != meta.ReadOnly) {
			continue
		}
		if rule.Path != "" {
			if len(paths) == 0 || (rule.Action == Allow && !allPathsMatch(rule.Path, paths)) ||
				(rule.Action != Allow && !anyPathMatches(rule.Path, paths)) {
				continue
			}
		}
		if meta.UntrustedMCP && rule.Action == Allow {
			return Ask
		}
		return rule.Action
	}
	if meta.Name == "bash" {
		if cfg.BashApproval == "never" || cfg.BashApproval == "dangerous" && meta.Risk != High {
			return Allow
		}
		return Ask
	}
	if meta.Name == "memory_write" || meta.Name == "context_update" {
		return Allow
	}
	if (meta.ReadOnly || meta.Name == "ask_user") && !meta.Network && !meta.SensitiveData && !meta.UntrustedMCP &&
		!info.CrossDomain {
		return Allow
	}
	return Ask
}

func commandMatches(rule Rule, command string) bool {
	pattern := rule.Command
	if pattern == "" {
		return true
	}
	if command == "" {
		return false
	}
	if !strings.ContainsAny(pattern, "*?") {
		return pattern == command
	}
	if rule.Action == Allow {
		return false
	}
	expr := regexp.QuoteMeta(pattern)
	expr = strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(expr)
	matched, _ := regexp.MatchString("(?s)^"+expr+"$", command)
	return matched
}

func match(pattern, value string) bool {
	if pattern == "" {
		return true
	}
	ok, _ := doublestar.Match(pattern, filepath.ToSlash(value))
	return ok
}

func anyPathMatches(pattern string, paths []checkedPath) bool {
	return slices.ContainsFunc(paths, func(path checkedPath) bool { return match(pattern, path.path) })
}

func allPathsMatch(pattern string, paths []checkedPath) bool {
	for _, path := range paths {
		if !match(pattern, path.path) {
			return false
		}
	}
	return true
}

func (d *ToolDispatcher) approve(ctx context.Context, cfg *Config, dispatch DispatchRequest, req ApprovalRequest, approver *string) error {
	if dispatch.Unattended || dispatch.Cron {
		return failure(ApprovalDenied, "This operation requires approval and the run is unattended.")
	}
	manager := cfg.Approvals
	if manager == nil || cfg.SendApproval == nil {
		return failure(ApprovalDenied, "This operation requires an interactive approver.")
	}
	if !cfg.current() {
		return failure(ApprovalDenied, "Policy changed before approval.")
	}
	if grantor, ok := manager.matchingGrant(req); ok {
		if approver != nil {
			*approver = grantor
		}
		return nil
	}
	// Check revocation under the manager lock, so registration cannot race
	// past RevokeForPolicyVersion. No dispatcher lock spans a callback.
	registered, err := manager.register(req, cfg.current)
	if err != nil {
		return err
	}
	defer manager.RevokeByID(registered.RequestID)
	waitCtx, cancel := context.WithTimeout(ctx, cfg.ApprovalTimeout)
	defer cancel()
	card := registered
	if cfg.Scrub != nil {
		card.Summary = cfg.Scrub(card.Summary)
		card.ActionLabel = cfg.Scrub(card.ActionLabel)
		card.CanonicalScope = cfg.Scrub(card.CanonicalScope)
	}
	eventID, err := cfg.SendApproval(waitCtx, card)
	if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
		return failure(ApprovalTimeout, "Approval request timed out.")
	}
	if waitCtx.Err() != nil {
		return contextFailure(waitCtx.Err())
	}
	if err != nil {
		return &ErrorEnvelope{Category: ApprovalDenied, Message: fmt.Sprintf("Approval card delivery failed (%T).", err), Hint: "Check the Matrix connection and room permissions before requesting approval again."}
	}
	if err := manager.BindEvent(registered, eventID); err != nil {
		return err
	}
	return manager.await(waitCtx, registered, approver)
}

func (d *ToolDispatcher) checkCurrent(ctx context.Context, cfg *Config, tool string, args map[string]any, original []checkedPath, meta ToolMeta) error {
	if err := ctx.Err(); err != nil {
		return contextFailure(err)
	}
	paths, err := cfg.localPaths(tool, args)
	if err != nil || !slices.Equal(paths, original) || !cfg.allowPaths(paths, meta) {
		return failure(PermissionDenied, "The filesystem boundary changed before execution.")
	}
	if !cfg.current() {
		return failure(ApprovalDenied, "Policy changed before execution.")
	}
	return nil
}

func contextFailure(err error) *ErrorEnvelope {
	if errors.Is(err, context.DeadlineExceeded) {
		return &ErrorEnvelope{Category: Timeout, Retryable: true, Message: "Tool execution timed out."}
	}
	return failure(Timeout, "Tool execution was canceled.")
}
