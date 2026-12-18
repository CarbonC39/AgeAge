//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package ctl

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

type InstanceLock struct {
	file *os.File
}

func AcquireInstanceLock(path string) (*InstanceLock, error) {
	if err := ensureRuntimeDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, fmt.Errorf("open instance lock: %w", err)
	}
	file := os.NewFile(uintptr(fd), path)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Uid != uint32(os.Geteuid()) || stat.Mode&0777 != 0600 {
		return nil, errors.Join(errors.New("instance lock requires a regular file owned by the current user with permissions 0600"), file.Close())
	}
	err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		err = ErrInstanceLocked
	}
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return &InstanceLock{file: file}, nil
}

func (l *InstanceLock) Close() error { return l.file.Close() }

func (l *InstanceLock) heldFor(path string) bool {
	if l.file == nil {
		return false
	}
	held, err := l.file.Stat()
	if err != nil {
		return false
	}
	expected, err := os.Lstat(path)
	return err == nil && os.SameFile(held, expected)
}

func ensureRuntimeDir(dir string) error {
	// Check the shared fallback parent before creating a private instance directory.
	parent := filepath.Dir(dir)
	if parent == fmt.Sprintf("/tmp/ageage-%d", os.Getuid()) {
		if err := privateDirectory(parent); err != nil {
			return err
		}
	}
	return privateDirectory(dir)
}

func privateDirectory(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	var stat unix.Stat_t
	if err := unix.Lstat(dir, &stat); err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR || stat.Mode&0777 != 0700 || stat.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("runtime directory %q must be owned by the current user with permissions 0700", dir)
	}
	return nil
}
