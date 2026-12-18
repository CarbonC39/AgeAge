//go:build unix

package tools

import (
	"os"
	"syscall"
)

const readOnlyOpenFlags = os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_NOFOLLOW
