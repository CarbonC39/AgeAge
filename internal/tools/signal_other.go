//go:build !unix

package tools

import "os/exec"

func processSignal(*exec.ExitError) string { return "" }
func exitSignalHint(int) string            { return "" }
