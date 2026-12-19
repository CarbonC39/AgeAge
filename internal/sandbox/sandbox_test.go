package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBubblewrapMountOrderAndNetwork(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("bubblewrap requires Linux")
	}
	home := t.TempDir()
	notes := filepath.Join(home, "notes")
	library := filepath.Join(home, "library")
	for _, dir := range []string{notes, library} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{Backend: "bwrap", HomeDir: home, RW: []string{notes}, SystemRO: []string{library}}
	t.Setenv("PATH", t.TempDir())
	bwrap := filepath.Join(os.Getenv("PATH"), "bwrap")
	if err := os.WriteFile(bwrap, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bwrap, filepath.Join(os.Getenv("PATH"), "systemd-run")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bwrap, filepath.Join(os.Getenv("PATH"), "socat")); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		name, network string
		runDeny       bool
		wantDeny      bool
	}{
		{"instance deny", "deny", false, true},
		{"run deny", "allow", true, true},
		{"allow", "allow", false, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			cfg.Network = scenario.network
			cmd, err := BuildCommand(t.Context(), cfg, RunSpec{Args: []string{"sh", "-c", "true"}, DenyNet: scenario.runDeny})
			if err != nil {
				t.Fatal(err)
			}
			tmp, homeIndex := argumentIndex(cmd.Args, "--tmpfs", "/tmp"), argumentIndex(cmd.Args, "--tmpfs", home)
			rw := argumentIndex(cmd.Args, "--bind", notes, notes)
			ro := argumentIndex(cmd.Args, "--ro-bind", library, library)
			if tmp < 0 || tmp >= homeIndex || rw <= homeIndex || ro <= homeIndex {
				t.Fatalf("sandbox mount order: %v", cmd.Args)
			}
			for _, flag := range []string{"--unshare-pid", "--unshare-ipc", "--unshare-uts", "--new-session", "--die-with-parent", "--clearenv"} {
				if !slices.Contains(cmd.Args, flag) {
					t.Errorf("%s missing from command", flag)
				}
			}
			if !slices.Contains(cmd.Args, "--unshare-net") || (cmd.proxyDir == "") != scenario.wantDeny || !slices.Contains(cmd.Args, "--property=MemoryMax=512M") || !slices.Contains(cmd.Args, "--property=TasksMax=128") {
				t.Fatalf("unexpected network flags: %v", cmd.Args)
			}
		})
	}
	if err := os.Remove(bwrap); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildCommand(t.Context(), cfg, RunSpec{Args: []string{"sh"}}); err == nil || !strings.Contains(err.Error(), "install bwrap") {
		t.Fatalf("missing bubblewrap error = %v", err)
	}
}

func argumentIndex(args []string, sequence ...string) int {
	for i := 0; i+len(sequence) <= len(args); i++ {
		if slices.Equal(args[i:i+len(sequence)], sequence) {
			return i
		}
	}
	return -1
}

func TestSafeEnv(t *testing.T) {
	t.Setenv("TERM", "default-terminal")
	t.Setenv("LC_IDENTIFICATION", "locale")
	t.Setenv("EXPLICIT_VAR", "passthrough")
	t.Setenv("UNLISTED_VAR", "private")
	blocked := []string{
		"AGEAGE_TEST", "MATRIX_URL", "OPENAI_BASE_URL", "SSH_AUTH_SOCK", "XDG_RUNTIME_DIR",
		"EXAMPLE_KEY", "example_token", "EXAMPLE_SECRET", "EXAMPLE_PASSWORD", "EXAMPLE_COOKIE",
		"EXAMPLE_AUTHORIZATION", "LD_PRELOAD", "BASH_ENV",
	}
	extra := map[string]string{"TERM": "override", "MY_OPTION": "explicit", "BAD=NAME": "invalid"}
	for _, name := range blocked {
		t.Setenv(name, "private")
		extra[name] = "private"
	}
	env := SafeEnv(extra, append(blocked, "EXPLICIT_VAR"))
	for _, want := range []string{"TERM=override", "LC_IDENTIFICATION=locale", "EXPLICIT_VAR=passthrough", "MY_OPTION=explicit"} {
		if !slices.Contains(env, want) {
			t.Errorf("environment missing %s", want)
		}
	}
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		if slices.Contains(blocked, name) || name == "UNLISTED_VAR" || value == "private" || value == "invalid" {
			t.Errorf("environment leaked %s", name)
		}
	}
}

func TestRunCaptured(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("requires sh")
	}
	spec := RunSpec{Args: []string{"sh", "-c", "printf abc; printf def >&2"}}
	cmd, err := BuildCommand(t.Context(), Config{Backend: "none"}, spec)
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr, truncated, err := RunCaptured(t.Context(), cmd, 4)
	if err != nil || !truncated || len(stdout)+len(stderr) != 4 {
		t.Fatalf("capture = %q, %q, %v, %v", stdout, stderr, truncated, err)
	}
	spec.DenyNet = true
	if _, err := BuildCommand(t.Context(), Config{Backend: "none"}, spec); err == nil {
		t.Fatal("unsandboxed backend accepted mandatory network isolation")
	}
}

func TestCancellationKillsProcessGroup(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process liveness assertion uses Linux procfs")
	}
	for _, mode := range []string{"build context", "capture context"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			buildCtx, captureCtx := t.Context(), t.Context()
			if mode == "build context" {
				buildCtx = ctx
			} else {
				captureCtx = ctx
			}
			pidfile := filepath.Join(t.TempDir(), "child.pid")
			cmd, err := BuildCommand(buildCtx, Config{Backend: "none"}, RunSpec{
				Args: []string{"sh", "-c", `sleep 30 & printf '%s\n' "$!" > "$1"; wait`, "sh", pidfile},
			})
			if err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			go func() {
				_, _, _, err := RunCaptured(captureCtx, cmd, 128)
				result <- err
			}()
			var pid string
			until := time.Now().Add(3 * time.Second)
			for time.Now().Before(until) {
				raw, _ := os.ReadFile(pidfile)
				pid = strings.TrimSpace(string(raw))
				if pid != "" {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if pid == "" {
				t.Fatal("child did not start")
			}
			cancel()
			select {
			case err := <-result:
				if err == nil {
					t.Fatal("canceled execution returned success")
				}
			case <-time.After(4 * time.Second):
				t.Fatal("process group did not exit promptly")
			}
			stat := fmt.Sprintf("/proc/%s/stat", pid)
			until = time.Now().Add(time.Second)
			for time.Now().Before(until) {
				raw, err := os.ReadFile(stat)
				if errors.Is(err, os.ErrNotExist) || strings.Contains(string(raw), ") Z ") {
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			t.Fatalf("child %s survived cancellation", pid)
		})
	}
}

func TestLiveBubblewrap(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("bubblewrap requires Linux")
	}
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("bubblewrap is not installed")
	}
	for _, network := range []string{"allow", "deny"} {
		t.Run(network, func(t *testing.T) {
			if network == "allow" {
				if _, err := exec.LookPath("socat"); err != nil {
					t.Skip("socat is not installed")
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			home := t.TempDir()
			notes := filepath.Join(home, "notes")
			if err := os.Mkdir(notes, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, "unmounted"), []byte("hidden"), 0600); err != nil {
				t.Fatal(err)
			}
			git := filepath.Join(notes, ".git")
			if err := os.Mkdir(git, 0700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"refs", "objects"} {
				if err := os.Mkdir(filepath.Join(git, name), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(git, "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(git, "config"), []byte("hidden"), 0600); err != nil {
				t.Fatal(err)
			}
			cfg := Config{Backend: "bwrap", HomeDir: home, Network: network, RW: []string{notes}}
			err := Probe(ctx, cfg)
			if err != nil && strings.Contains(err.Error(), "check unprivileged user namespaces") {
				t.Skipf("host restricts bubblewrap namespaces: %v", err)
			}
			if err != nil {
				t.Fatal(err)
			}
			script := `set -eu
test ! -e "$HOME/unmounted"
test ! -e "$HOME/notes/.git/config"
git -C "$HOME/notes" status --porcelain
! touch "$HOME/notes/.git/probe" 2>/dev/null
printf mounted > "$HOME/notes/check"
`
			if network == "allow" {
				script += `test "$http_proxy" = http://127.0.0.1:18080
printf 'GET http://127.0.0.1/ HTTP/1.0\r\nHost: 127.0.0.1\r\n\r\n' | /run/ageage-relay - TCP4:127.0.0.1:18080 | grep '403 Forbidden'
`
			} else {
				script += `test -z "${http_proxy:-}" && test ! -e /run/ageage-proxy.sock`
			}
			cmd, err := BuildCommand(ctx, cfg, RunSpec{
				Args: []string{"sh", "-c", script},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, stderr, _, err := RunCaptured(ctx, cmd, 4096); err != nil {
				t.Fatalf("mount check failed: %v (%s)", err, stderr)
			}
			if data, err := os.ReadFile(filepath.Join(notes, "check")); err != nil || string(data) != "mounted" {
				t.Fatalf("mounted file = %q, %v", data, err)
			}
		})
	}
}

func TestExplicitEnvAllowsOnlyConfiguredSecrets(t *testing.T) {
	t.Setenv("HOST_TOKEN", "host")
	env := SafeEnvWithExplicit(map[string]string{
		"OPENAI_API_KEY": "configured", "MCP_TOKEN": "configured", "BASH_ENV": "bad",
		"LD_PRELOAD": "bad", "NODE_OPTIONS": "bad", "PYTHONPATH": "bad", "IFS": "bad",
		"1INVALID": "bad", "NUL_VALUE": "x\x00y",
	}, []string{"HOST_TOKEN"})
	for _, item := range []string{"OPENAI_API_KEY=configured", "MCP_TOKEN=configured"} {
		if !slices.Contains(env, item) {
			t.Fatalf("missing %s", item)
		}
	}
	for _, item := range env {
		if strings.Contains(item, "=bad") || strings.HasPrefix(item, "HOST_TOKEN=") || strings.ContainsRune(item, 0) {
			t.Fatalf("unsafe entry %q", item)
		}
	}
}

func TestBubblewrapCanonicalMountAndGitMask(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "work")
	git := filepath.Join(root, ".git")
	if err := os.MkdirAll(git, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(home, "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	args, err := bubblewrapArgs(Config{HomeDir: home, RW: []string{alias}}, RunSpec{Args: []string{"sh"}, WorkDir: alias, Env: map[string]string{"PATH": alias}})
	if err != nil {
		t.Fatal(err)
	}
	mount := argumentIndex(args, "--bind", root, root)
	mask := argumentIndex(args, "--tmpfs", git, "--remount-ro", git)
	if mount < 0 || mask <= mount || argumentIndex(args, "--chdir", root) < 0 {
		t.Fatalf("unexpected mounts: %v", args)
	}
	if argumentIndex(args, "--setenv", "PATH", systemPath(home)+":"+alias) < 0 {
		t.Fatalf("system PATH does not take precedence: %v", args)
	}
}
