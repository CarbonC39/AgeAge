package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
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
	Args               []string
	WorkDir            string
	ExtraRO            []string
	ExtraRW            []string
	DenyNet            bool
	Env                map[string]string
	PassthroughEnv     []string
	proxySocket, relay string
}

type Command struct {
	*exec.Cmd
	proxyDir string
}

// BuildCommand creates a context-bound command. Config and RunSpec mounts are
// trusted host paths supplied by the caller after policy evaluation.
func BuildCommand(ctx context.Context, cfg Config, spec RunSpec) (*Command, error) {
	if len(spec.Args) == 0 || spec.Args[0] == "" {
		return nil, errors.New("command executable is required")
	}
	if cfg.Network != "" && cfg.Network != "allow" && cfg.Network != "deny" {
		return nil, errors.New("sandbox network must be allow or deny")
	}
	var cmd *exec.Cmd
	var proxyDir string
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
		if cfg.Network == "allow" && !spec.DenyNet {
			proxyDir = filepath.Join("/tmp", "ageage-proxy-"+rand.Text())
			relay, err := exec.LookPath("socat")
			if err != nil {
				return nil, fmt.Errorf("sandbox network=allow requires socat: %w", err)
			}
			spec.relay, err = filepath.EvalSymlinks(relay)
			if err != nil {
				return nil, fmt.Errorf("resolve sandbox relay: %w", err)
			}
			spec.proxySocket = filepath.Join(proxyDir, "socket")
			spec.Args = append([]string{"/bin/sh", "-c", proxyRelay, "sandbox"}, spec.Args...)
		}
		args, err := bubblewrapArgs(cfg, spec)
		if err != nil {
			return nil, err
		}
		cmd, err = limitedCommand(ctx, path, args)
		if err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("sandbox backend must be bwrap or none")
	}
	setProcessGroup(cmd)
	cmd.Cancel = groupCancellation(cmd)
	cmd.WaitDelay = 3 * time.Second
	return &Command{cmd, proxyDir}, nil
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
	args := []string{"--unshare-user", "--disable-userns", "--unshare-pid", "--unshare-net", "--unshare-ipc", "--unshare-uts", "--new-session", "--die-with-parent", "--clearenv", "--proc", "/proc", "--dev", "/dev",
		"--size", "134217728", "--tmpfs", "/tmp", "--size", "67108864", "--tmpfs", home}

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
	workspace := make(map[string]bool)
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
			if slices.Contains(cfg.RW, name) || slices.Contains(cfg.RO, name) {
				workspace[path] = true
			}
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
		if !workspace[path] {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("inspect sandbox mount %q: %w", path, err)
		}
		if !info.IsDir() {
			continue
		}
		git := filepath.Join(path, ".git")
		info, err = os.Lstat(git)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("sandbox requires a standalone repository at %q (.git must be a directory)", path)
		}
		// Provide the read-only history and index without exposing config,
		// credential-bearing remotes, hooks or logs.
		args = append(args, "--tmpfs", git)
		for _, name := range []string{"HEAD", "index", "objects", "refs", "packed-refs", "shallow"} {
			part := filepath.Join(git, name)
			meta, err := os.Lstat(part)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if !meta.IsDir() && !meta.Mode().IsRegular() {
				return nil, fmt.Errorf("unsupported Git metadata at %q", part)
			}
			args = append(args, "--ro-bind", part, part)
		}
		args = append(args, "--remount-ro", git)
	}

	extra := maps.Clone(spec.Env)
	if extra == nil {
		extra = make(map[string]string)
	}
	extra["HOME"], extra["TMPDIR"] = home, "/tmp"
	extra["GIT_OPTIONAL_LOCKS"] = "0"
	if spec.proxySocket != "" {
		args = append(args, "--ro-bind", spec.proxySocket, "/run/ageage-proxy.sock", "--ro-bind", spec.relay, "/run/ageage-relay")
		for _, name := range []string{"http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY"} {
			extra[name] = "http://127.0.0.1:18080"
		}
	}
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
		if cfg.Network == "deny" {
			return errors.New("network isolation requires the bwrap backend")
		}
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
	if strings.Contains(message, "failed to connect to") || strings.Contains(message, "failed to start transient") || strings.Contains(message, "cgroup") {
		return fmt.Errorf("sandbox resource isolation failed; check user systemd and delegated controllers: %w (%s)", err, diagnostic)
	}
	if strings.Contains(message, "namespace") || strings.Contains(message, "operation not permitted") ||
		strings.Contains(message, "permission denied") || strings.Contains(message, "apparmor") {
		return fmt.Errorf("bubblewrap probe failed; check unprivileged user namespaces, AppArmor, or LXC container restrictions: %w (%s)", err, diagnostic)
	}
	return fmt.Errorf("bubblewrap probe failed; check the configured mounts and shell availability: %w (%s)", err, diagnostic)
}

// RunCaptured captures at most maxBytes combined across stdout and stderr.
func RunCaptured(ctx context.Context, command *Command, maxBytes int) (stdout, stderr []byte, truncated bool, err error) {
	if maxBytes < 0 {
		return nil, nil, false, errors.New("capture limit must be nonnegative")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	cmd := command.Cmd
	if dir := command.proxyDir; dir != "" {
		if err := os.Mkdir(dir, 0700); err != nil {
			return nil, nil, false, fmt.Errorf("create sandbox proxy directory: %w", err)
		}
		defer os.RemoveAll(dir)
		stop, err := startProxy(ctx, filepath.Join(dir, "socket"))
		if err != nil {
			return nil, nil, false, fmt.Errorf("start sandbox proxy: %w", err)
		}
		defer stop()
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

// The relay runs in the private network namespace. Wait for LISTEN on
// 127.0.0.1:18080 before exec so the first request cannot race startup.
const proxyRelay = `
/run/ageage-relay TCP4-LISTEN:18080,bind=127.0.0.1,reuseaddr,fork,max-children=16 UNIX-CONNECT:/run/ageage-proxy.sock &
relay=$!
i=0
while kill -0 "$relay" 2>/dev/null && [ "$i" -lt 100 ]; do
    while read -r idx addr peer state rest; do
        if [ "$addr" = 0100007F:46A0 ] && [ "$state" = 0A ]; then exec "$@"; fi
    done < /proc/net/tcp
    sleep 0.01
    i=$((i+1))
done
echo 'bwrap: sandbox network relay failed to start, check socat' >&2
exit 125
`
