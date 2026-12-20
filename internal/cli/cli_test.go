//go:build unix

package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ageage/internal/app"
	"ageage/internal/config"
	"ageage/internal/ctl"
)

func executeCommand(ctx context.Context, flags []string, args ...string) (string, error) {
	cmd := NewRootCmd()
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs(append(append([]string{}, flags...), args...))
	err := cmd.ExecuteContext(ctx)
	return output.String(), err
}

func cliPaths(t *testing.T) (config.InstancePaths, []string) {
	t.Helper()
	base, err := os.MkdirTemp("", "ageage-cli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	paths, err := config.ResolvePaths("cli-test", filepath.Join(base, "config"), filepath.Join(base, "data"), filepath.Join(base, "runtime"))
	if err != nil {
		t.Fatal(err)
	}
	return paths, []string{"--instance", paths.Instance, "--config-dir", paths.ConfigDir, "--data-dir", paths.DataDir, "--runtime-dir", paths.RuntimeDir}
}

func writeCLIFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestInitAndConfigCheck(t *testing.T) {
	paths, flags := cliPaths(t)
	if _, err := executeCommand(t.Context(), flags, "init", "--minimal"); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{
		paths.ConfigFile():                         0600,
		paths.MemoryFile():                         0600,
		filepath.Join(paths.ExtDir(), "SOUL.md"):   0600,
		filepath.Join(paths.ExtDir(), "AGENT.md"):  0600,
		paths.ConfigDir:                            0700,
		paths.DataDir:                              0700,
		paths.StagedDir():                          0700,
		filepath.Join(paths.ExtDir(), "skills"):    0700,
		filepath.Join(paths.ExtDir(), "workflows"): 0700,
	} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("unexpected mode for %s: %v %v", path, info, err)
		}
	}
	soul, err := os.ReadFile(filepath.Join(paths.ExtDir(), "SOUL.md"))
	if err != nil || string(soul) != "" || string(soul) != config.DefaultSoulTemplate() {
		t.Fatalf("SOUL.md template mismatch: got %q, err %v", string(soul), err)
	}
	agent, err := os.ReadFile(filepath.Join(paths.ExtDir(), "AGENT.md"))
	if err != nil || string(agent) != config.DefaultAgentTemplate() {
		t.Fatalf("AGENT.md template mismatch: %v", err)
	}
	actual, err := os.ReadFile(paths.ConfigFile())
	if err != nil || string(actual) != config.MinimalConfigTemplate() {
		t.Fatalf("configuration template mismatch: %v", err)
	}
	t.Setenv("AGEAGE_API_KEY", "fake-api-token")
	t.Setenv("MATRIX_TOKEN", "fake-matrix-token")
	bin := t.TempDir()
	for _, name := range []string{"rg", "fd"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	valid := strings.Replace(string(actual), `backend = "bwrap"`, `backend = "none"`, 1)
	valid += "\n[tools.bash]\napproval = \"always\"\n"
	valid = strings.Replace(valid, `network = "deny"`, `network = "allow"`, 1)
	writeCLIFile(t, paths.ConfigFile(), valid)
	if output, err := executeCommand(t.Context(), flags, "config", "check"); err != nil || !strings.Contains(output, "Configuration is valid") {
		t.Fatalf("config check failed: %s %v", output, err)
	}
	for _, test := range []struct{ name, config, expected string }{
		{"unknown key", valid + "\n[unknown]\nfield=1\n", "unknown configuration keys"},
		{"unsandboxed Bash", strings.Replace(valid, `approval = "always"`, `approval = "never"`, 1), "approval must be always"},
		{"invalid TOML", "[llm\n", "invalid TOML syntax"},
	} {
		t.Run(test.name, func(t *testing.T) {
			writeCLIFile(t, paths.ConfigFile(), test.config)
			if _, err := executeCommand(t.Context(), flags, "config", "check"); err == nil || !strings.Contains(err.Error(), test.expected) {
				t.Fatalf("expected %q, got %v", test.expected, err)
			}
		})
	}
}

func TestInitFull(t *testing.T) {
	paths, flags := cliPaths(t)
	if _, err := executeCommand(t.Context(), flags, "init", "--full"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(paths.ConfigFile())
	if err != nil || string(raw) != config.FullConfigTemplate() {
		t.Fatalf("full template mismatch: %v", err)
	}
}

func TestOfflineGCUsesInstanceLock(t *testing.T) {
	paths, flags := cliPaths(t)
	if _, err := executeCommand(t.Context(), flags, "init", "--minimal"); err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, paths.ConfigFile(), "[llm]\nmodel = 'unused'\n[tools.bash]\napproval = 'always'\n[sandbox]\nbackend = 'none'\nnetwork = 'allow'\n")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	lifetime, stop := context.WithCancel(ctx)
	defer stop()
	stopped := make(chan error, 1)
	go func() { stopped <- app.RunDaemon(lifetime, app.Options{Paths: paths}) }()
	client := ctl.NewClient(paths.SocketPath())
	defer client.Close()
	for {
		if err := client.Status(ctx, new(app.StatusResult)); err == nil {
			break
		}
		select {
		case err := <-stopped:
			t.Fatalf("daemon startup failed: %v", err)
		case <-ctx.Done():
			t.Fatal("daemon did not become ready")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if _, err := executeCommand(ctx, flags, "gc", "--offline"); !errors.Is(err, ctl.ErrInstanceLocked) {
		t.Fatalf("expected a lock conflict, got %v", err)
	}
	stop()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("daemon did not stop")
	}
	if output, err := executeCommand(ctx, flags, "gc", "--offline", "--dry-run", "--max-age", "72h"); err != nil || !strings.Contains(output, "Would remove") {
		t.Fatalf("offline GC failed: %s %v", output, err)
	}
}

func TestWorkflowCheck(t *testing.T) {
	for _, test := range []struct{ name, source, want string }{
		{"valid", "def run(input):\n    return tool(\"file_read\", path=input)\n", ""},
		{"unknown tool", "def run(input):\n    return tool(\"missing_tool\", {})\n", "unknown tool"},
		{"syntax error", "def run(input)\n    return input\n", "got newline"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.star")
			writeCLIFile(t, path, test.source)
			output, err := executeCommand(t.Context(), nil, "workflow", "check", path)
			if test.want == "" {
				if err != nil || !strings.Contains(output, "Workflow is valid") {
					t.Fatalf("expected a valid workflow: %s %v", output, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
		})
	}
}
