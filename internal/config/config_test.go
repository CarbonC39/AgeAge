package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testPaths(t *testing.T) InstancePaths {
	t.Helper()
	base := t.TempDir()
	p, err := ResolvePaths("personal", filepath.Join(base, "config"), filepath.Join(base, "data"), filepath.Join(base, "runtime"))
	must(t, err)
	must(t, p.EnsureDirectories())
	return p
}

func writeConfig(t *testing.T, p InstancePaths, source string) {
	t.Helper()
	must(t, os.WriteFile(p.ConfigFile(), []byte(source), 0600))
}

func TestInstancePaths(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "relative")
	t.Setenv("XDG_RUNTIME_DIR", "")
	p, err := ResolvePaths("", "", "", "")
	must(t, err)
	if p.Instance != "default" || p.ConfigDir != filepath.Join(base, ".config/ageage/default") ||
		p.DataDir != filepath.Join(base, ".local/share/ageage/default") || p.RuntimeDir != filepath.Join(runtimeFallback(), "default") {
		t.Fatalf("fallback paths = %+v", p)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg-config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "xdg-data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "xdg-run"))
	p, err = ResolvePaths("second", "", "", "")
	must(t, err)
	for name, path := range map[string]string{
		"xdg-config/ageage/second/config.toml": p.ConfigFile(), "xdg-config/ageage/second/credentials.toml": p.CredentialsFile(),
		"xdg-config/ageage/second/master.key": p.MasterKeyFile(), "xdg-data/ageage/second/ageage.db": p.DBFile(),
		"xdg-data/ageage/second/MEMORY.md": p.MemoryFile(), "xdg-data/ageage/second/staged": p.StagedDir(),
		"xdg-data/ageage/second/ext": p.ExtDir(), "xdg-run/ageage/second/daemon.sock": p.SocketPath(),
		"xdg-run/ageage/second/instance.lock": p.LockPath(),
	} {
		if path != filepath.Join(base, name) {
			t.Fatalf("path = %q, want %q", path, name)
		}
	}
	must(t, p.EnsureDirectories())
	fi, err := os.Stat(p.RuntimeDir)
	must(t, err)
	if fi.Mode().Perm() != 0700 {
		t.Fatalf("runtime directory mode = %o", fi.Mode().Perm())
	}
	if _, err := ResolvePaths("../other", "", "", ""); err == nil {
		t.Fatal("accepted traversing instance name")
	}
}

func TestStrictConfigAndDefaults(t *testing.T) {
	p := testPaths(t)
	writeConfig(t, p, MinimalConfigTemplate())
	cfg, err := Load(p)
	must(t, err)
	if cfg.Matrix.AutoJoin || cfg.Matrix.ProgressCard != "details" || len(cfg.Matrix.ApproverUsers) != 1 ||
		cfg.Matrix.ApproverUsers[0] != cfg.Matrix.AdminUsers[0] || cfg.Tools.MaxOpenPacks != 2 ||
		!cfg.Memory.Preload || cfg.Memory.MaxBytes != 6144 || cfg.Memory.ContextMaxChars != 2000 ||
		cfg.Storage.StagedMaxBytes != 512<<20 || cfg.Storage.StagedTTLDays != 30 || cfg.Storage.RoomLogMaxPerRoom != 10000 {
		t.Fatalf("defaults = %+v", cfg)
	}
	if cfg.Sandbox.RW[0] != filepath.Join(p.ExtDir(), "skills") {
		t.Fatalf("expanded mounts = %v", cfg.Sandbox.RW)
	}
	writeConfig(t, p, `
[llm]
provider = "gemini"

[llm.tiers.fast]
model = "fast-model"
temperature = 0.0

[matrix]
admin_users = ["admin"]
approver_users = []
progress_card = "off"

[memory]
preload = false

[mcp.servers.example]
command = "server"
args = ["--stdio"]
env = { TOKEN = "cred:token" }
trusted = true
timeout_sec = 25

[multimodal.converters.pdf]
command = "converter"
args = ["{input}", "{output}"]

[[permissions]]
action = "deny"
match = {tool = "file_*", path = "$DATA/ext/**", read_only = false}
`)
	cfg, err = Load(p)
	must(t, err)
	if len(cfg.Matrix.ApproverUsers) != 0 || cfg.Memory.Preload || !cfg.MCP.Servers["example"].Trusted ||
		cfg.LLM.Tiers["fast"].Temperature == nil || cfg.Multimodal.Converters["pdf"].Command != "converter" ||
		cfg.Permissions[0].Match.ReadOnly == nil || *cfg.Permissions[0].Match.ReadOnly ||
		cfg.Permissions[0].Match.Path != filepath.Join(p.ExtDir(), "**") {
		t.Fatalf("explicit config = %+v", cfg)
	}
	writeConfig(t, p, "[llm.tiers.fast]\ntemperatur = 1\n[matrix]\nauto_jon = true\n")
	_, err = Load(p)
	if err == nil || !strings.Contains(err.Error(), "llm.tiers.fast.temperatur") || !strings.Contains(err.Error(), "matrix.auto_jon") {
		t.Fatalf("unknown keys error = %v", err)
	}
	writeConfig(t, p, "[matrix]\nprogress_card = 'verbose'\n")
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "matrix.progress_card") {
		t.Fatalf("invalid enum error = %v", err)
	}
}

func TestPathBoundaries(t *testing.T) {
	p := testPaths(t)
	writeConfig(t, p, "[sandbox]\nrw = ['$CONFIG/config.toml']\n")
	cfg, err := Load(p)
	must(t, err)
	if got := cfg.Sandbox.RW[0]; got != p.ConfigFile() {
		t.Fatalf("mount = %q", got)
	}
	must(t, os.WriteFile(p.MasterKeyFile(), nil, 0600))
	alias := filepath.Join(p.DataDir, "alias")
	must(t, os.Symlink(p.MasterKeyFile(), alias))
	hardlink := filepath.Join(p.DataDir, "hardlink")
	must(t, os.Link(p.MasterKeyFile(), hardlink))
	for _, item := range []struct{ group, path string }{
		{"rw", "$CONFIG"}, {"ro", "$CONFIG/credentials.toml"}, {"system_ro", "$CONFIG/master.key"},
		{"rw", "$CONFIG/other.toml"}, {"rw", "$CONFIG/../"}, {"rw", "$DATA"}, {"ro", p.RuntimeDir},
		{"rw", "$DATA/.git"}, {"ro", alias}, {"ro", hardlink},
	} {
		writeConfig(t, p, "[sandbox]\n"+item.group+" = ['"+item.path+"']\n")
		if _, err := Load(p); err == nil {
			t.Errorf("accepted %s mount %q", item.group, item.path)
		}
	}
	t.Setenv("HOME", p.DataDir)
	path, err := ExpandPath("~/notes", p)
	must(t, err)
	if path != filepath.Join(p.DataDir, "notes") {
		t.Fatalf("home expansion = %q", path)
	}
}

func TestResolveSecret(t *testing.T) {
	t.Setenv("AGEAGE_TEST_TOKEN", "external")
	t.Setenv("AGEAGE_TEST_EMPTY", "")
	lookup := func(name string) (string, bool) { return "vault value", name == "token" }
	for input, want := range map[string]string{"literal": "literal", "env:AGEAGE_TEST_TOKEN": "external", "cred:token": "vault value", "": ""} {
		got, err := ResolveSecret(input, lookup)
		must(t, err)
		if got != want {
			t.Fatalf("resolved %q = %q", input, got)
		}
	}
	for _, input := range []string{"env:AGEAGE_TEST_EMPTY", "cred:missing", "cred:", "env:"} {
		if _, err := ResolveSecret(input, lookup); err == nil {
			t.Fatalf("accepted unresolved %q", input)
		}
	}
}

func TestSnapshotAndCollisions(t *testing.T) {
	p := testPaths(t)
	writeConfig(t, p, MinimalConfigTemplate())
	skills := filepath.Join(p.ExtDir(), "skills")
	workflows := filepath.Join(p.ExtDir(), "workflows")
	must(t, os.MkdirAll(skills, 0700))
	must(t, os.MkdirAll(workflows, 0700))
	must(t, os.WriteFile(filepath.Join(p.ExtDir(), "SOUL.md"), []byte("Purpose"), 0600))
	must(t, os.WriteFile(filepath.Join(p.ExtDir(), "AGENT.md"), []byte("Guidance"), 0600))
	must(t, os.WriteFile(filepath.Join(skills, "sample.md"), []byte("---\r\nname: Research\r\ndescription: Examine sources\r\nrequires: [web]\r\n---\r\nRead the source.\r\n"), 0600))
	workflow := filepath.Join(workflows, "digest.star")
	must(t, os.WriteFile(workflow, []byte("# Description: Produce a digest\n\ndef main():\n    pass\n"), 0600))
	snap, err := LoadSnapshot(p, 7)
	must(t, err)
	skill := snap.Skills["Research"]
	if snap.Version != 7 || snap.LoadedAt.IsZero() || snap.Soul != "Purpose" || snap.Agent != "Guidance" ||
		skill.Body != "Read the source.\r\n" || len(skill.Requires) != 1 || skill.Requires[0] != "web" ||
		snap.Workflows["digest"].Description != "Produce a digest" || snap.Workflows["digest"].Filename != "digest.star" {
		t.Fatalf("snapshot = %+v", snap)
	}
	for _, name := range []string{"research", "Help"} {
		collision := filepath.Join(workflows, name+".star")
		must(t, os.WriteFile(collision, nil, 0600))
		if _, err := LoadSnapshot(p, 8); err == nil {
			t.Fatalf("accepted extension collision %q", name)
		}
		must(t, os.Remove(collision))
	}
	must(t, os.WriteFile(filepath.Join(skills, "duplicate.md"), []byte("---\nname: Research\n---\n"), 0600))
	if _, err := LoadSnapshot(p, 8); err == nil {
		t.Fatal("accepted duplicate skill")
	}
	if snap.Workflows["digest"].Description != "Produce a digest" {
		t.Fatal("failed candidate load modified previous snapshot")
	}
	for _, bad := range []string{"no front matter", "---\nname: invalid\n", "---\ngarbage: true\n---\n"} {
		if _, err := parseSkill([]byte(bad)); err == nil {
			t.Fatalf("accepted bad skill %q", bad)
		}
	}
}

func TestCheck(t *testing.T) {
	p := testPaths(t)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("AGEAGE_TEST_EMPTY", "")
	writeConfig(t, p, `
[llm]
api_key = "env:AGEAGE_TEST_EMPTY"
[tools]
always = ["fs"]
[sandbox]
rw = ["$DATA/notes"]
ro = ["$DATA/notes/ref"]
`)
	cfg, err := Load(p)
	must(t, err)
	must(t, os.Chmod(p.RuntimeDir, 0755))
	var calls int
	issues := Check(p, cfg, nil, func(got *Config) error {
		calls++
		if got != cfg {
			t.Error("probe received a different configuration")
		}
		return errors.New("user namespace unavailable")
	})
	if calls != 1 {
		t.Fatalf("probe calls = %d", calls)
	}
	for _, want := range []string{"AGEAGE_TEST_EMPTY", "permissions", "overlaps", "rg executable", "fd or fdfind", "user namespace unavailable"} {
		found := false
		for _, issue := range issues {
			found = found || strings.Contains(issue.Message, want)
		}
		if !found {
			t.Errorf("missing issue %q in %+v", want, issues)
		}
	}
	must(t, os.Chmod(p.RuntimeDir, 0700))
	cfg.Sandbox = SandboxConfig{Backend: "none", Network: "allow"}
	cfg.Tools = ToolsConfig{Bash: BashConfig{Approval: "always"}}
	cfg.LLM.APIKey = ""
	issues = Check(p, cfg, &ExtSnapshot{}, func(*Config) error {
		t.Error("probe called for disabled sandbox")
		return nil
	})
	if len(issues) != 0 {
		t.Fatalf("disabled modules generated issues: %+v", issues)
	}
}

func TestMemoryCannotBeMounted(t *testing.T) {
	p := testPaths(t)
	for _, path := range []string{p.MemoryFile(), p.DataDir} {
		if err := validateMount(path, p); err == nil {
			t.Errorf("accepted memory mount %s", path)
		}
	}
}

func TestNoSandboxCannotDenyNetwork(t *testing.T) {
	cfg := &Config{Sandbox: SandboxConfig{Backend: "none", Network: "deny"}}
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "requires bwrap") {
		t.Fatalf("validation error = %v", err)
	}
}

func TestCheckRejectsPrivateDirSymlinkAndGroupRead(t *testing.T) {
	p := testPaths(t)
	must(t, os.Chmod(p.ConfigDir, 0740))
	moved := p.DataDir + "-real"
	must(t, os.Rename(p.DataDir, moved))
	must(t, os.Symlink(moved, p.DataDir))
	issues := Check(p, &Config{}, &ExtSnapshot{}, nil)
	for _, field := range []string{"config_dir", "data_dir"} {
		found := false
		for _, issue := range issues {
			found = found || issue.Field == field
		}
		if !found {
			t.Errorf("missing finding for %s: %+v", field, issues)
		}
	}
}

func TestAgentConfigAndDefaultSoulTemplate(t *testing.T) {
	if got := DefaultSoulTemplate(); got != "" {
		t.Fatalf("DefaultSoulTemplate() = %q, want empty string", got)
	}

	p := testPaths(t)
	writeConfig(t, p, `
[agent]
name = "  Atlas  "
aliases = ["  At  ", "ATLAS-BOT", "at", " Atlas-Bot ", "Helper"]
`)
	cfg, err := Load(p)
	must(t, err)
	if cfg.Agent.Name != "Atlas" {
		t.Fatalf("Agent.Name = %q, want %q", cfg.Agent.Name, "Atlas")
	}
	wantAliases := []string{"At", "ATLAS-BOT", "Helper"}
	if len(cfg.Agent.Aliases) != len(wantAliases) {
		t.Fatalf("Agent.Aliases = %v, want %v", cfg.Agent.Aliases, wantAliases)
	}
	for i := range wantAliases {
		if cfg.Agent.Aliases[i] != wantAliases[i] {
			t.Fatalf("Agent.Aliases[%d] = %q, want %q", i, cfg.Agent.Aliases[i], wantAliases[i])
		}
	}

	for _, tc := range []struct {
		name, source, wantErr string
	}{
		{"empty alias", "[agent]\naliases = ['ok', '   ']\n", "agent.aliases entries must be nonempty"},
		{"name newline", "[agent]\nname = \"Bad\\nName\"\n", "agent.name must not contain control characters"},
		{"name control", "[agent]\nname = \"Bad\\u0007Name\"\n", "agent.name must not contain control characters"},
		{"alias cr", "[agent]\naliases = [\"a\\rb\"]\n", "agent.aliases entries must not contain control characters"},
		{"alias control", "[agent]\naliases = [\"a\\u001fb\"]\n", "agent.aliases entries must not contain control characters"},
		{"unknown agent key", "[agent]\ndisplay_name = 'x'\n", "unknown configuration keys"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeConfig(t, p, tc.source)
			if _, err := Load(p); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Load error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}
