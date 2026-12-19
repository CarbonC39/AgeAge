//go:build unix

package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"testing"
)

func TestKillProcessGroupRejectsInvalidPIDs(t *testing.T) {
	for _, cmd := range []*exec.Cmd{nil, {}, {Process: &os.Process{}}, {Process: &os.Process{Pid: -1}}} {
		if err := killProcessGroup(cmd); !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("unexpected error: %v", err)
		}
	}
}
