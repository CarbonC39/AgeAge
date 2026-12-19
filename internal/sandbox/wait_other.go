//go:build !linux

package sandbox

import "os/exec"

func waitBeforeReap(*exec.Cmd) bool { return false }
