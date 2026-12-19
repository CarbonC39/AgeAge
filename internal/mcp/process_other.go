//go:build !unix

package mcp

import (
	"os"
	"os/exec"
)

func configureProcessGroup(*exec.Cmd)      {}
func killProcessGroup(process *os.Process) { _ = process.Kill() }
