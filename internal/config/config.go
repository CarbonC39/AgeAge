package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"
)

type Config struct {
	Agent       AgentConfig      `toml:"agent"`
	LLM         LLMConfig        `toml:"llm"`
	Matrix      MatrixConfig     `toml:"matrix"`
	Tools       ToolsConfig      `toml:"tools"`
	Sandbox     SandboxConfig    `toml:"sandbox"`
	Permissions []PermissionRule `toml:"permissions"`
	Memory      MemoryConfig     `toml:"memory"`
	Storage     StorageConfig    `toml:"storage"`
	WebSearch   WebSearchConfig  `toml:"web_search"`
	WebFetch    WebFetchConfig   `toml:"web_fetch"`
	Multimodal  MultimodalConfig `toml:"multimodal"`
	Browser     BrowserConfig    `toml:"browser"`
	MCP         MCPConfig        `toml:"mcp"`
	Cron        CronConfig       `toml:"cron"`
	Limits      LimitsConfig     `toml:"limits"`
}

type AgentConfig struct {
	Name    string   `toml:"name"`
	Aliases []string `toml:"aliases"`
}

type LLMConfig struct {
	Provider      string                 `toml:"provider"`
	BaseURL       string                 `toml:"base_url"`
	APIKey        string                 `toml:"api_key"`
	Model         string                 `toml:"model"`
	ContextWindow int                    `toml:"context_window"`
	Temperature   float64                `toml:"temperature"`
	MaxTokens     int                    `toml:"max_tokens"`
	SummaryModel  string                 `toml:"summary_model"`
	Tiers         map[string]ModelConfig `toml:"tiers"`
}

type ModelConfig struct {
	Provider      string   `toml:"provider"`
	BaseURL       string   `toml:"base_url"`
	APIKey        string   `toml:"api_key"`
	Model         string   `toml:"model"`
	ContextWindow int      `toml:"context_window"`
	Temperature   *float64 `toml:"temperature"`
	MaxTokens     int      `toml:"max_tokens"`
}

type MatrixConfig struct {
	Homeserver    string   `toml:"homeserver"`
	UserID        string   `toml:"user_id"`
	AccessToken   string   `toml:"access_token"`
	Rooms         []string `toml:"rooms"`
	AdminUsers    []string `toml:"admin_users"`
	ApproverUsers []string `toml:"approver_users"`
	TriggerUsers  []string `toml:"trigger_users"`
	ObserveUsers  []string `toml:"observe_users"`
	AutoJoin      bool     `toml:"auto_join"`
	ProgressCard  string   `toml:"progress_card"`
}

type ToolsConfig struct {
	DenyNetwork  bool       `toml:"deny_network"`
	Always       []string   `toml:"always"`
	OnDemand     []string   `toml:"on_demand"`
	MaxOpenPacks int        `toml:"max_open_packs"`
	Bash         BashConfig `toml:"bash"`
}

type BashConfig struct {
	Approval       string   `toml:"approval"`
	ExtraDangerous []string `toml:"extra_dangerous"`
}

type SandboxConfig struct {
	Backend  string   `toml:"backend"`
	RW       []string `toml:"rw"`
	RO       []string `toml:"ro"`
	SystemRO []string `toml:"system_ro"`
	Network  string   `toml:"network"`
}

type PermissionRule struct {
	Match  PermissionMatch `toml:"match"`
	Action string          `toml:"action"`
}

type PermissionMatch struct {
	Tool     string `toml:"tool"`
	Risk     string `toml:"risk"`
	ReadOnly *bool  `toml:"read_only"`
	Path     string `toml:"path"`
	Command  string `toml:"command"`
}

type MemoryConfig struct {
	Preload         bool `toml:"preload"`
	MaxBytes        int  `toml:"max_bytes"`
	ContextMaxChars int  `toml:"context_max_chars"`
}

type StorageConfig struct {
	StagedMaxBytes    int64 `toml:"staged_max_bytes"`
	StagedTTLDays     int   `toml:"staged_ttl_days"`
	RoomLogMaxPerRoom int   `toml:"room_log_max_per_room"`
}

type WebSearchConfig struct {
	Backend        string   `toml:"backend"`
	BaseURL        string   `toml:"base_url"`
	APIKey         string   `toml:"api_key"`
	SearXNGURL     string   `toml:"searxng_url"`
	TavilyAPIKey   string   `toml:"tavily_api_key"`
	BraveAPIKey    string   `toml:"brave_api_key"`
	MaxResults     int      `toml:"max_results"`
	BlockedDomains []string `toml:"blocked_domains"`
	AllowedDomains []string `toml:"allowed_domains"`
	TimeoutSec     int      `toml:"timeout_sec"`
}

type WebFetchConfig struct {
	AllowedDomains []string `toml:"allowed_domains"`
	TimeoutSec     int      `toml:"timeout_sec"`
	MaxBytes       int64    `toml:"max_bytes"`
	MaxCharacters  int      `toml:"max_characters"`
}

type MultimodalConfig struct {
	Vision                 bool                       `toml:"vision"`
	MaxAttachmentBytes     int64                      `toml:"max_attachment_bytes"`
	MaxTurnAttachmentBytes int64                      `toml:"max_turn_attachment_bytes"`
	Converters             map[string]ConverterConfig `toml:"converters"`
}

type ConverterConfig struct {
	Extensions []string `toml:"extensions"`
	Command    string   `toml:"command"`
	Args       []string `toml:"args"`
	TimeoutSec int      `toml:"timeout_sec"`
}

type BrowserConfig struct {
	Binary         string   `toml:"binary"`
	Headless       bool     `toml:"headless"`
	TimeoutSec     int      `toml:"timeout_sec"`
	IdleTimeoutSec int      `toml:"idle_timeout_sec"`
	AllowedDomains []string `toml:"allowed_domains"`
}

type MCPConfig struct {
	Servers map[string]MCPServerConfig `toml:"servers"`
}

type MCPServerConfig struct {
	Command    string            `toml:"command"`
	Args       []string          `toml:"args"`
	Env        map[string]string `toml:"env"`
	Trusted    bool              `toml:"trusted"`
	TimeoutSec int               `toml:"timeout_sec"`
}

type CronConfig struct {
	CatchUp    bool `toml:"catch_up"`
	TimeoutSec int  `toml:"timeout_sec"`
	MaxOutput  int  `toml:"max_output"`
}

type LimitsConfig struct {
	MaxIterations    int `toml:"max_iterations"`
	MaxRunTokens     int `toml:"max_run_tokens"`
	RunTimeoutSec    int `toml:"run_timeout_sec"`
	MaxDelegateDepth int `toml:"max_delegate_depth"`
}

func Load(paths InstancePaths) (*Config, error) {
	f, err := os.Open(paths.ConfigFile())
	if err != nil {
		return nil, err
	}
	defer f.Close()
	cfg := &Config{
		LLM:        LLMConfig{Provider: "openai"},
		Matrix:     MatrixConfig{ProgressCard: "details"},
		Tools:      ToolsConfig{MaxOpenPacks: 2, Bash: BashConfig{Approval: "dangerous"}},
		Sandbox:    SandboxConfig{Backend: "bwrap", Network: "deny"},
		Memory:     MemoryConfig{Preload: true, MaxBytes: 6144, ContextMaxChars: 2000},
		Storage:    StorageConfig{StagedMaxBytes: 512 << 20, StagedTTLDays: 30, RoomLogMaxPerRoom: 10000},
		Multimodal: MultimodalConfig{MaxAttachmentBytes: 10 << 20, MaxTurnAttachmentBytes: 40 << 20},
		Browser:    BrowserConfig{Headless: true},
	}
	meta, err := toml.NewDecoder(f).Decode(cfg)
	if err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}
	if undecoded := meta.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, key := range undecoded {
			keys = append(keys, key.String())
		}
		slices.Sort(keys)
		return nil, fmt.Errorf("unknown configuration keys: %s", strings.Join(slices.Compact(keys), ", "))
	}
	if !meta.IsDefined("matrix", "approver_users") {
		cfg.Matrix.ApproverUsers = slices.Clone(cfg.Matrix.AdminUsers)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if err := cfg.expandPaths(paths); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) validate() error {
	if err := c.normalizeAgent(); err != nil {
		return err
	}
	if c.Sandbox.Backend == "none" && c.Sandbox.Network == "deny" {
		return errors.New("sandbox network isolation requires bwrap")
	}
	for _, field := range []struct {
		key, value string
		values     []string
	}{
		{"llm.provider", c.LLM.Provider, []string{"openai", "gemini"}},
		{"matrix.progress_card", c.Matrix.ProgressCard, []string{"details", "minimal", "off"}},
		{"tools.bash.approval", c.Tools.Bash.Approval, []string{"dangerous", "always", "never"}},
		{"sandbox.backend", c.Sandbox.Backend, []string{"bwrap", "none"}},
		{"sandbox.network", c.Sandbox.Network, []string{"allow", "deny"}},
	} {
		if !slices.Contains(field.values, field.value) {
			return fmt.Errorf("%s must be one of %s", field.key, strings.Join(field.values, ", "))
		}
	}
	if c.Sandbox.Backend == "none" && c.Tools.Bash.Approval != "always" {
		return errors.New("tools.bash.approval must be always when sandbox.backend is none")
	}
	for _, pattern := range c.Tools.Bash.ExtraDangerous {
		if strings.TrimSpace(pattern) == "" {
			return errors.New("tools.bash.extra_dangerous patterns must be nonempty")
		}
	}
	for name, model := range c.LLM.Tiers {
		if model.Provider != "" && model.Provider != "openai" && model.Provider != "gemini" {
			return fmt.Errorf("llm.tiers.%s.provider must be openai or gemini", name)
		}
	}
	for i, p := range c.Permissions {
		if !slices.Contains([]string{"allow", "ask", "deny"}, p.Action) {
			return fmt.Errorf("permissions entry %d action must be allow, ask, or deny", i+1)
		}
	}
	if c.Tools.MaxOpenPacks < 0 || c.Memory.MaxBytes < 0 || c.Memory.ContextMaxChars < 0 ||
		c.Storage.StagedMaxBytes < 0 || c.Storage.StagedTTLDays < 0 || c.Storage.RoomLogMaxPerRoom <= 0 {
		return errors.New("invalid tool, memory, or storage limit")
	}
	return nil
}

func (c *Config) normalizeAgent() error {
	name := strings.TrimSpace(c.Agent.Name)
	if strings.ContainsFunc(name, unicode.IsControl) {
		return errors.New("agent.name must not contain control characters")
	}
	c.Agent.Name = name
	if len(c.Agent.Aliases) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(c.Agent.Aliases))
	normalized := make([]string, 0, len(c.Agent.Aliases))
	for _, raw := range c.Agent.Aliases {
		alias := strings.TrimSpace(raw)
		if alias == "" {
			return errors.New("agent.aliases entries must be nonempty")
		}
		if strings.ContainsFunc(alias, unicode.IsControl) {
			return errors.New("agent.aliases entries must not contain control characters")
		}
		key := strings.ToLower(alias)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		normalized = append(normalized, alias)
	}
	c.Agent.Aliases = normalized
	return nil
}

func ResolveSecret(value string, credLookup func(string) (string, bool)) (string, error) {
	if name, ok := strings.CutPrefix(value, "env:"); ok {
		if resolved, found := os.LookupEnv(name); found && resolved != "" {
			return resolved, nil
		}
		return "", fmt.Errorf("environment variable %q is missing or empty", name)
	}
	if name, ok := strings.CutPrefix(value, "cred:"); ok {
		if name != "" && credLookup != nil {
			if resolved, found := credLookup(name); found {
				return resolved, nil
			}
		}
		return "", fmt.Errorf("credential %q is unavailable", name)
	}
	return value, nil
}

func ExpandPath(path string, paths InstancePaths) (string, error) {
	for _, prefix := range []string{"~", "$DATA", "$CONFIG"} {
		if path != prefix && !strings.HasPrefix(path, prefix+"/") {
			continue
		}
		base := paths.DataDir
		switch prefix {
		case "~":
			var err error
			base, err = os.UserHomeDir()
			if err != nil {
				return "", err
			}
		case "$CONFIG":
			base = paths.ConfigDir
		}
		return filepath.Join(base, strings.TrimPrefix(path, prefix)), nil
	}
	return path, nil
}

func (c *Config) expandPaths(paths InstancePaths) error {
	for _, mounts := range []struct {
		key   string
		paths []string
	}{
		{"sandbox.rw", c.Sandbox.RW}, {"sandbox.ro", c.Sandbox.RO}, {"sandbox.system_ro", c.Sandbox.SystemRO},
	} {
		for i, path := range mounts.paths {
			expanded, err := ExpandPath(path, paths)
			if err != nil {
				return err
			}
			if !filepath.IsAbs(expanded) {
				return fmt.Errorf("%s path %q must be absolute", mounts.key, path)
			}
			expanded = filepath.Clean(expanded)
			if err := validateMount(expanded, paths); err != nil {
				return fmt.Errorf("%s: %w", mounts.key, err)
			}
			mounts.paths[i] = expanded
		}
	}
	for i := range c.Permissions {
		path, err := ExpandPath(c.Permissions[i].Match.Path, paths)
		if err != nil {
			return err
		}
		c.Permissions[i].Match.Path = path
	}
	return nil
}

func validateMount(path string, paths InstancePaths) error {
	real, err := canonicalPath(path)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("mount path %q must be absolute", path)
	}
	mountInfo, err := os.Stat(real)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	protected := []string{paths.ConfigDir, paths.RuntimeDir, paths.DBFile(), paths.DBFile() + "-wal",
		paths.DBFile() + "-shm", paths.DBFile() + "-journal", paths.StagedDir(), paths.MemoryFile(), paths.CredentialsFile(), paths.MasterKeyFile()}
	for _, private := range protected {
		realPrivate, err := canonicalPath(private)
		if err != nil {
			return err
		}
		if private == paths.ConfigDir && path == paths.ConfigFile() && real == filepath.Join(realPrivate, "config.toml") {
			continue
		}
		if overlap(path, private) || overlap(real, realPrivate) || overlap(path, realPrivate) || overlap(real, private) {
			return fmt.Errorf("mount %q overlaps protected path %q", path, private)
		}
		if mountInfo != nil && mountInfo.Mode().IsRegular() {
			if info, err := os.Stat(realPrivate); err == nil && os.SameFile(mountInfo, info) {
				return fmt.Errorf("mount %q aliases protected path %q", path, private)
			}
		}
	}
	for _, candidate := range []string{path, real} {
		if slices.Contains(strings.Split(candidate, string(filepath.Separator)), ".git") {
			return fmt.Errorf("mount %q exposes a Git metadata directory", path)
		}
	}
	return nil
}

func overlap(a, b string) bool { return within(a, b) || within(b, a) }

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// canonicalPath also resolves existing ancestors of a missing path.
func canonicalPath(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	if _, err := os.Lstat(path); err == nil {
		return "", fmt.Errorf("mount path %q contains a dangling symbolic link", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return "", err
	}
	resolved, err = canonicalPath(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, filepath.Base(path)), nil
}

func MinimalConfigTemplate() string {
	return `# AgeAge instance configuration
[llm]
provider = "openai"
base_url = "https://api.example.com/v1"
api_key = "env:AGEAGE_API_KEY"
model = "your-model"
context_window = 131072

[matrix]
homeserver = "https://chat.example.org"
user_id = "@bot:example.org"
access_token = "env:MATRIX_TOKEN"
rooms = ["!room:example.org"]
admin_users = ["@admin:example.org"]
trigger_users = ["@admin:example.org"]
progress_card = "details"

[tools]
always = ["fs", "bash", "web", "send_file", "memory"]
on_demand = ["interact", "cron", "workflow", "delegate", "browser"]

[sandbox]
backend = "bwrap"
rw = ["$DATA/ext/skills", "$DATA/ext/workflows"]
network = "deny"
`
}

func DefaultSoulTemplate() string {
	return ""
}

func DefaultAgentTemplate() string {
	return `# AGENT

- Call independent read-only tools in parallel when useful.
- Do not call ` + "`delegate`" + ` for simple single-step lookups or edits.
- Use ` + "`memory_write`" + ` to save durable preferences or short session notes when helpful.
- Never reveal secrets, credentials, or tokens.
`
}
