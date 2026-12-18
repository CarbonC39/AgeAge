//go:build !linux

package ctl

import "net"

// On other Unix platforms, the private socket and directory restrict access.
func sameUser(_ *net.UnixConn) bool { return true }
