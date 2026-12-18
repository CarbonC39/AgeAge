package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Skill struct {
	Name        string   `yaml:"name"`
	Description string   `yaml:"description"`
	Requires    []string `yaml:"requires"`
	Body        string   `yaml:"-"`
}

type WorkflowMeta struct {
	Filename, Name, Description string
	Source                      string
}

type ExtSnapshot struct {
	Version   uint64
	Config    *Config
	Soul      string
	Agent     string
	Skills    map[string]Skill
	Workflows map[string]WorkflowMeta
	LoadedAt  time.Time
}

var commandName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

var reservedCommands = []string{
	"help", "stop", "session", "sessions", "clear", "summarize", "undo", "retry",
	"cred", "reload", "status",
}

func LoadSnapshot(paths InstancePaths, version uint64) (*ExtSnapshot, error) {
	cfg, err := Load(paths)
	if err != nil {
		return nil, err
	}
	return LoadExt(paths, cfg, version)
}

// LoadExt captures the extension files and takes ownership of cfg. Treat the
// returned snapshot and its fields as read-only once published.
func LoadExt(paths InstancePaths, cfg *Config, version uint64) (*ExtSnapshot, error) {
	dir := paths.ExtDir()
	snapshot := &ExtSnapshot{Version: version, Config: cfg, Skills: make(map[string]Skill), Workflows: make(map[string]WorkflowMeta)}
	for name, dest := range map[string]*string{"SOUL.md": &snapshot.Soul, "AGENT.md": &snapshot.Agent} {
		p := filepath.Join(dir, name)
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("extension file %q must be a regular file", p)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		*dest = string(data)
	}
	seen := make(map[string]string)
	add := func(name, source string) error {
		key := strings.ToLower(name)
		if !commandName.MatchString(name) {
			return fmt.Errorf("invalid extension name %q in %s", name, source)
		}
		if slices.Contains(reservedCommands, key) {
			return fmt.Errorf("extension name %q in %s collides with a built-in command", name, source)
		}
		if previous, exists := seen[key]; exists {
			return fmt.Errorf("duplicate extension name %q in %s and %s", name, source, previous)
		}
		seen[key] = source
		return nil
	}
	if err := readExtensions(filepath.Join(dir, "skills"), ".md", func(path string, data []byte) error {
		skill, err := parseSkill(data)
		if err != nil {
			return err
		}
		if err := add(skill.Name, path); err != nil {
			return err
		}
		snapshot.Skills[skill.Name] = skill
		return nil
	}); err != nil {
		return nil, err
	}
	if err := readExtensions(filepath.Join(dir, "workflows"), ".star", func(path string, data []byte) error {
		name := strings.TrimSuffix(filepath.Base(path), ".star")
		if err := add(name, path); err != nil {
			return err
		}
		snapshot.Workflows[name] = WorkflowMeta{Filename: filepath.Base(path), Name: name, Description: workflowDescription(string(data)), Source: string(data)}
		return nil
	}); err != nil {
		return nil, err
	}
	snapshot.LoadedAt = time.Now()
	return snapshot, nil
}

func readExtensions(dir, ext string, load func(string, []byte) error) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("extension directory %q must be a directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ext {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if !entry.Type().IsRegular() {
			return fmt.Errorf("extension file %q must be a regular file", path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := load(path, data); err != nil {
			return fmt.Errorf("load %s: %w", path, err)
		}
	}
	return nil
}

func parseSkill(data []byte) (Skill, error) {
	var skill Skill
	line, rest, _ := bytes.Cut(data, []byte("\n"))
	if string(bytes.TrimSuffix(line, []byte("\r"))) != "---" {
		return skill, errors.New("skill requires YAML front matter")
	}
	header := rest
	for len(rest) > 0 {
		offset := len(header) - len(rest)
		line, rest, _ = bytes.Cut(rest, []byte("\n"))
		if string(bytes.TrimSuffix(line, []byte("\r"))) != "---" {
			continue
		}
		dec := yaml.NewDecoder(bytes.NewReader(header[:offset]))
		dec.KnownFields(true)
		if err := dec.Decode(&skill); err != nil {
			return Skill{}, err
		}
		if err := dec.Decode(new(any)); err != io.EOF {
			return Skill{}, errors.New("skill front matter must contain one YAML document")
		}
		skill.Body = string(rest)
		return skill, nil
	}
	return skill, errors.New("skill front matter is missing its closing delimiter")
}

func workflowDescription(source string) string {
	var first string
	for line := range strings.SplitSeq(source, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		comment, ok := strings.CutPrefix(line, "#")
		if !ok {
			break
		}
		comment = strings.TrimSpace(comment)
		if strings.HasPrefix(strings.ToLower(comment), "description:") {
			return strings.TrimSpace(comment[len("description:"):])
		}
		if first == "" && !strings.HasPrefix(comment, "!") {
			first = comment
		}
	}
	return first
}

type CheckIssue struct {
	Field   string
	Message string
}

func Check(paths InstancePaths, cfg *Config, ext *ExtSnapshot, probeBwrap func(*Config) error) []CheckIssue {
	var issues []CheckIssue
	add := func(field string, err error) {
		issues = append(issues, CheckIssue{Field: field, Message: err.Error()})
	}
	if cfg == nil {
		add("config", errors.New("configuration is required"))
		return issues
	}
	if err := cfg.validate(); err != nil {
		add("config", err)
	}
	for field, value := range secretFields(cfg) {
		if strings.HasPrefix(value, "env:") {
			if _, err := ResolveSecret(value, nil); err != nil {
				add(field, err)
			}
		}
	}
	for _, dir := range []struct{ field, path string }{
		{"config_dir", paths.ConfigDir}, {"data_dir", paths.DataDir}, {"runtime_dir", paths.RuntimeDir},
	} {
		info, err := os.Stat(dir.path)
		if err != nil {
			add(dir.field, err)
			continue
		}
		if !info.IsDir() || info.Mode().Perm()&0700 != 0700 || info.Mode().Perm()&0022 != 0 ||
			(dir.field == "runtime_dir" && info.Mode().Perm() != 0700) {
			add(dir.field, fmt.Errorf("directory %q has unsuitable permissions %04o", dir.path, info.Mode().Perm()))
		}
	}
	var checked []string
	for _, group := range []struct {
		field  string
		mounts []string
	}{
		{"sandbox.rw", cfg.Sandbox.RW}, {"sandbox.ro", cfg.Sandbox.RO}, {"sandbox.system_ro", cfg.Sandbox.SystemRO},
	} {
		for _, mount := range group.mounts {
			path, err := ExpandPath(mount, paths)
			if err == nil {
				err = validateMount(path, paths)
			}
			if err != nil {
				add(group.field, err)
				continue
			}
			real, err := canonicalPath(path)
			if err != nil {
				add(group.field, err)
				continue
			}
			for _, previous := range checked {
				if overlap(real, previous) {
					add(group.field, fmt.Errorf("mount %q overlaps %q", path, previous))
				}
			}
			checked = append(checked, real)
		}
	}
	if ext == nil {
		if _, err := LoadExt(paths, cfg, 0); err != nil {
			add("ext", err)
		}
	} else if err := checkExtensionNames(ext); err != nil {
		add("ext", err)
	}
	enabled := func(name string) bool {
		return slices.Contains(cfg.Tools.Always, name) || slices.Contains(cfg.Tools.OnDemand, name)
	}
	if (enabled("fs") || enabled("grep")) && !hasExecutable("rg") {
		add("tools", errors.New("grep requires the rg executable"))
	}
	if (enabled("fs") || enabled("glob")) && !hasExecutable("fd") && !hasExecutable("fdfind") {
		add("tools", errors.New("glob requires the fd or fdfind executable"))
	}
	if cfg.Sandbox.Backend == "bwrap" {
		if probeBwrap == nil {
			probeBwrap = smokeTestBwrap
		}
		if err := probeBwrap(cfg); err != nil {
			add("sandbox.backend", fmt.Errorf("bwrap smoke test failed: %w; verify that unprivileged user namespaces are available", err))
		}
	}
	slices.SortFunc(issues, func(a, b CheckIssue) int {
		if c := strings.Compare(a.Field, b.Field); c != 0 {
			return c
		}
		return strings.Compare(a.Message, b.Message)
	})
	return issues
}

func checkExtensionNames(ext *ExtSnapshot) error {
	names := make(map[string]bool)
	for _, extensions := range [][]string{mapKeys(ext.Skills), mapKeys(ext.Workflows)} {
		for _, name := range extensions {
			key := strings.ToLower(name)
			if !commandName.MatchString(name) || names[key] || slices.Contains(reservedCommands, key) {
				return fmt.Errorf("invalid or conflicting extension name %q", name)
			}
			names[key] = true
		}
	}
	return nil
}

func mapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func secretFields(cfg *Config) map[string]string {
	fields := map[string]string{
		"llm.api_key": cfg.LLM.APIKey, "matrix.access_token": cfg.Matrix.AccessToken,
		"web_search.api_key": cfg.WebSearch.APIKey, "web_search.brave_api_key": cfg.WebSearch.BraveAPIKey,
		"web_search.tavily_api_key": cfg.WebSearch.TavilyAPIKey,
	}
	for tier, model := range cfg.LLM.Tiers {
		fields["llm.tiers."+tier+".api_key"] = model.APIKey
	}
	for server, definition := range cfg.MCP.Servers {
		for key, value := range definition.Env {
			fields["mcp.servers."+server+".env."+key] = value
		}
	}
	return fields
}

func hasExecutable(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func smokeTestBwrap(_ *Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bwrap", "--unshare-user", "--unshare-pid", "--die-with-parent",
		"--ro-bind", "/", "/", "--", "/bin/sh", "-c", "true")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	output, err := cmd.CombinedOutput()
	if err != nil && len(output) != 0 {
		return fmt.Errorf("%w (%s)", err, strings.TrimSpace(string(output)))
	}
	return err
}
