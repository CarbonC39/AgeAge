package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

type Config struct {
	Backend  string
	RW       []string
	RO       []string
	SystemRO []string
	Network  string
	HomeDir  string
}

type RunSpec struct {
	Args           []string
	WorkDir        string
	ExtraRO        []string
	ExtraRW        []string
	DenyNet        bool
	Env            map[string]string
	PassthroughEnv []string
}

// BuildCommand creates a context-bound command. Config and RunSpec mounts are
// trusted host paths supplied by the caller after policy evaluation.
func BuildCommand(ctx context.Context, cfg Config, spec RunSpec) (*exec.Cmd, error) {
	if len(spec.Args) == 0 || spec.Args[0] == "" {
		return nil, errors.New("command executable is required")
	}
	if cfg.Network != "" && cfg.Network != "allow" && cfg.Network != "deny" {
		return nil, errors.New("sandbox network must be allow or deny")
	}
	var cmd *exec.Cmd
	switch cfg.Backend {
	case "none":
		if spec.DenyNet || cfg.Network == "deny" {
			return nil, errors.New("network isolation requires the bwrap backend")
		}
		cmd = exec.CommandContext(ctx, spec.Args[0], spec.Args[1:]...)
		cmd.Dir = spec.WorkDir
		extra := maps.Clone(spec.Env)
		if cfg.HomeDir != "" {
			if extra == nil {
				extra = make(map[string]string)
			}
			extra["HOME"] = cfg.HomeDir
		}
		cmd.Env = SafeEnv(extra, spec.PassthroughEnv)
	case "bwrap":
		if runtime.GOOS != "linux" {
			return nil, errors.New("bubblewrap requires Linux")
		}
		path, err := exec.LookPath("bwrap")
		if err != nil {
			return nil, fmt.Errorf("bubblewrap executable unavailable; install bwrap and add it to PATH: %w", err)
		}
		args, err := bubblewrapArgs(cfg, spec)
		if err != nil {
			return nil, err
		}
		cmd = exec.CommandContext(ctx, path, args...)
		// bwrap constructs the tool environment from its --setenv arguments.
		cmd.Env = []string{}
	default:
		return nil, errors.New("sandbox backend must be bwrap or none")
	}
	setProcessGroup(cmd)
	cmd.Cancel = groupCancellation(cmd)
	cmd.WaitDelay = 3 * time.Second
	return cmd, nil
}

func bubblewrapArgs(cfg Config, spec RunSpec) ([]string, error) {
	home := cfg.HomeDir
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolve sandbox home directory: %w", err)
		}
	}
	home, err := canonicalMount(home)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(home) || home == "/" || home == "/tmp" || within(home, "/tmp") ||
		within("/proc", home) || within("/dev", home) {
		return nil, errors.New("sandbox home must be an absolute directory separate from system mounts")
	}
	args := []string{"--unshare-pid", "--unshare-ipc", "--unshare-uts", "--new-session", "--die-with-parent", "--clearenv", "--proc", "/proc", "--dev", "/dev"}
	if spec.DenyNet || cfg.Network == "deny" {
		args = append(args, "--unshare-net")
	}
	args = append(args, "--tmpfs", "/tmp", "--tmpfs", home)

	systemPaths := []string{
		"/usr", "/lib", "/lib64", "/bin", "/sbin", "/etc/ssl", "/etc/ca-certificates",
		"/etc/ld.so.cache", "/etc/alternatives", "/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf", "/nix/store",
		"/run/current-system/sw", "/etc/static", filepath.Join(home, ".nix-profile"),
	}
	var systemRO []string
	for _, name := range systemPaths {
		if _, err := os.Stat(name); err == nil {
			systemRO = append(systemRO, name)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("inspect system mount %s: %w", name, err)
		}
	}
	systemRO = append(systemRO, cfg.SystemRO...)
	// Keep standard filesystem aliases such as /bin on merged-/usr hosts.
	aliases := make(map[string]string)
	for i, name := range systemRO {
		path, err := canonicalMount(name)
		if err != nil {
			return nil, err
		}
		if name != path {
			aliases[name] = path
		}
		systemRO[i] = path
	}
	mounts := make(map[string]string)
	for _, group := range []struct {
		flag  string
		paths []string
	}{
		{"--ro-bind", systemRO},
		{"--ro-bind", cfg.RO},
		{"--ro-bind", spec.ExtraRO},
		{"--bind", cfg.RW},
		{"--bind", spec.ExtraRW},
	} {
		for _, name := range group.paths {
			path, err := canonicalMount(name)
			if err != nil {
				return nil, err
			}
			if !filepath.IsAbs(path) || within(path, home) || within(path, "/tmp") ||
				overlaps(path, "/dev") || overlaps(path, "/proc") {
				return nil, fmt.Errorf("sandbox mount %q overlaps an isolated filesystem or is relative", name)
			}
			if group.flag == "--bind" {
				for alias := range aliases {
					if overlaps(alias, path) {
						return nil, fmt.Errorf("writable sandbox mount %q overlaps a system alias", name)
					}
				}
				for _, systemPath := range systemRO {
					if overlaps(path, systemPath) {
						return nil, fmt.Errorf("writable sandbox mount %q overlaps a read-only system mount", name)
					}
				}
			}
			if previous, ok := mounts[path]; ok && previous != group.flag {
				return nil, fmt.Errorf("sandbox mount %q has conflicting access modes", name)
			}
			mounts[path] = group.flag
		}
	}
	// Mount parents first so nested mounts retain their own access modes.
	for _, path := range slices.Sorted(maps.Keys(mounts)) {
		args = append(args, mounts[path], path, path)
	}
	for _, alias := range slices.Sorted(maps.Keys(aliases)) {
		args = append(args, "--ro-bind", aliases[alias], alias)
	}
	for _, path := range slices.Sorted(maps.Keys(mounts)) {
		if mounts[path] != "--bind" {
			continue
		}
		git := filepath.Join(path, ".git")
		if info, err := os.Lstat(git); err == nil && info.IsDir() {
			args = append(args, "--tmpfs", git, "--remount-ro", git)
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}

	extra := maps.Clone(spec.Env)
	if extra == nil {
		extra = make(map[string]string)
	}
	extra["HOME"], extra["TMPDIR"] = home, "/tmp"
	env := SafeEnv(extra, spec.PassthroughEnv)
	pathSet := false
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		if name == "PATH" {
			pathSet = true
			value = systemPath(home) + ":" + value
		}
		args = append(args, "--setenv", name, value)
	}
	if !pathSet {
		args = append(args, "--setenv", "PATH", systemPath(home))
	}
	workDir := spec.WorkDir
	if workDir == "" {
		workDir = "/tmp"
	}
	if !filepath.IsAbs(workDir) {
		return nil, errors.New("sandbox working directory must be absolute")
	}
	workDir, err = canonicalMount(workDir)
	if err != nil {
		return nil, err
	}
	args = append(args, "--chdir", workDir, "--")
	return append(args, spec.Args...), nil
}

func canonicalMount(path string) (string, error) {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("sandbox path %q must be absolute", path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		return path, nil
	}
	return resolved, err
}

func systemPath(home string) string {
	return "/usr/bin:/bin:/run/current-system/sw/bin:" + filepath.Join(home, ".nix-profile", "bin")
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func overlaps(a, b string) bool { return within(a, b) || within(b, a) }

// Probe verifies that bwrap can create the configured sandbox and run a shell.
func Probe(ctx context.Context, cfg Config) error {
	if cfg.Backend == "none" {
		return nil
	}
	cmd, err := BuildCommand(ctx, cfg, RunSpec{Args: []string{"sh", "-c", "true"}})
	if err != nil {
		return err
	}
	_, stderr, _, err := RunCaptured(ctx, cmd, 4096)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	diagnostic := strings.TrimSpace(string(stderr))
	message := strings.ToLower(diagnostic)
	if strings.Contains(message, "namespace") || strings.Contains(message, "operation not permitted") ||
		strings.Contains(message, "permission denied") || strings.Contains(message, "apparmor") {
		return fmt.Errorf("bubblewrap probe failed; check unprivileged user namespaces, AppArmor, or LXC container restrictions: %w (%s)", err, diagnostic)
	}
	return fmt.Errorf("bubblewrap probe failed; check the configured mounts and shell availability: %w (%s)", err, diagnostic)
}

// RunCaptured captures at most maxBytes combined across stdout and stderr.
func RunCaptured(ctx context.Context, cmd *exec.Cmd, maxBytes int) (stdout, stderr []byte, truncated bool, err error) {
	if maxBytes < 0 {
		return nil, nil, false, errors.New("capture limit must be nonnegative")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	capture := newCapture(maxBytes)
	cmd.Stdout, cmd.Stderr = capture.writer(&capture.stdout), capture.writer(&capture.stderr)
	setProcessGroup(cmd)
	cmd.WaitDelay = 3 * time.Second
	var processMu sync.Mutex
	exited, groupSafe := false, true
	kill := groupCancellation(cmd)
	cancelGroup := func() error {
		processMu.Lock()
		defer processMu.Unlock()
		if exited {
			return os.ErrProcessDone
		}
		if !groupSafe {
			return cmd.Process.Kill()
		}
		return kill()
	}
	if cmd.Cancel != nil {
		cmd.Cancel = cancelGroup
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, false, err
	}
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(stopped)
		_ = cancelGroup()
	})
	// On Linux, observe the exit while the PID remains reserved for Wait.
	observedExit := waitBeforeReap(cmd)
	processMu.Lock()
	exited, groupSafe = observedExit, false
	processMu.Unlock()
	err = cmd.Wait()
	processMu.Lock()
	exited = true
	processMu.Unlock()
	if !stop() {
		<-stopped
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	capture.mu.Lock()
	defer capture.mu.Unlock()
	return capture.stdout.Bytes(), capture.stderr.Bytes(), capture.truncated, err
}

func groupCancellation(cmd *exec.Cmd) func() error {
	return sync.OnceValue(func() error { return killProcessGroup(cmd) })
}

type capture struct {
	stdout, stderr bytes.Buffer
	remaining      int
	truncated      bool
	mu             sync.Mutex
}

func newCapture(limit int) *capture {
	return &capture{remaining: limit}
}

type captureWriter struct {
	capture *capture
	buffer  *bytes.Buffer
}

func (c *capture) writer(buffer *bytes.Buffer) captureWriter {
	return captureWriter{capture: c, buffer: buffer}
}

func (w captureWriter) Write(p []byte) (int, error) {
	c := w.capture
	c.mu.Lock()
	defer c.mu.Unlock()
	n := min(len(p), c.remaining)
	_, _ = w.buffer.Write(p[:n])
	c.remaining -= n
	c.truncated = c.truncated || n < len(p)
	return len(p), nil
}
