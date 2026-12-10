//go:build windows

package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

const supportsUnixSockets = false

const detachedProcess uint32 = 0x00000008

// AcquireLock takes an exclusive lock by creating path with O_CREATE|O_EXCL on Windows.
func AcquireLock(path string) (func() error, error) {
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // G304: lock path from config.
	if errors.Is(err, fs.ErrExist) {
		return nil, ErrLocked
	}
	if err != nil {
		return nil, fmt.Errorf("daemon: create lock %s: %w", path, err)
	}
	return func() error {
		closeErr := f.Close()
		removeErr := os.Remove(path)
		return errors.Join(closeErr, removeErr)
	}, nil
}

func ensurePrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("daemon: create directory %s: %w", dir, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("daemon: inspect directory %s: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("daemon: %s is not a directory", dir)
	}
	return nil
}

func detachedSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		CreationFlags: detachedProcess | syscall.CREATE_NEW_PROCESS_GROUP,
	}
}
