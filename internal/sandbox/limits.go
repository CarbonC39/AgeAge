package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
)

// Check the effective cgroup before starting bwrap. A user manager can accept
// properties even when its parent has not delegated the required controllers.
// Arguments are positional, never interpolated into the host shell script.
const checkLimits = `
fail() { echo 'bwrap: sandbox needs delegated cgroup v2 memory and pids controllers' >&2; exit 125; }
read -r line < /proc/self/cgroup || fail
case "$line" in 0::/*) ;; *) fail ;; esac
root=/sys/fs/cgroup${line#0::}
read -r memory < "$root/memory.max" && [ "$memory" = 536870912 ] &&
read -r swap < "$root/memory.swap.max" && [ "$swap" = 0 ] &&
read -r tasks < "$root/pids.max" && [ "$tasks" = 128 ] || fail
exec "$@"
`

func limitedCommand(ctx context.Context, path string, args []string) (*exec.Cmd, error) {
	runner, err := exec.LookPath("systemd-run")
	if err != nil {
		return nil, fmt.Errorf("sandbox resource limits require systemd-run: %w", err)
	}
	prefix := []string{"--user", "--scope", "--quiet", "--description=AgeAge sandbox", "--expand-environment=no",
		"--property=MemoryMax=512M", "--property=MemorySwapMax=0", "--property=TasksMax=128",
		"--", "/bin/sh", "-c", checkLimits, "sandbox", path}
	cmd := exec.CommandContext(ctx, runner, append(prefix, args...)...)
	cmd.Env = []string{}
	for _, name := range []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"} {
		if v, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+v)
		}
	}
	return cmd, nil
}
