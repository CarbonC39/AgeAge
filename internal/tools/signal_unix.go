//go:build unix

package tools

import (
	"fmt"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

func processSignal(exit *exec.ExitError) string {
	status, ok := exit.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		return ""
	}
	sig := status.Signal()
	return fmt.Sprintf("%s (%d, %s)", unix.SignalName(sig), sig, sig)
}

// Shells also use 128+signal for children. The same status can come from
// an explicit exit, so this is only a hint.
func exitSignalHint(code int) string {
	if code > 128 && code < 256 {
		if name := unix.SignalName(syscall.Signal(code - 128)); name != "" {
			return fmt.Sprintf(" (possible child signal %s)", name)
		}
	}
	return ""
}
