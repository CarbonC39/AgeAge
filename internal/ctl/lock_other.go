//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris

package ctl

import "errors"

type InstanceLock struct{}

func AcquireInstanceLock(string) (*InstanceLock, error) {
	return nil, errors.New("instance locking is unsupported on this platform")
}

func (*InstanceLock) Close() error { return nil }

func (*InstanceLock) heldFor(string) bool { return false }
