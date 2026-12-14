//go:build unix

package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

const supportsUnixSockets = true

// AcquireLock takes an exclusive non-blocking advisory flock on path, creating its parent
// directory (0700) and lock file (0600) if missing. Returns ErrLocked when held by another process.
func AcquireLock(path string) (func() error, error) {
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: lock path from config.
	if err != nil {
		return nil, fmt.Errorf("daemon: open lock %s: %w", path, err)
	}
	fd := int(f.Fd()) //nolint:gosec // G115: file descriptor fits in int on Unix targets.
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("daemon: lock %s: %w", path, err)
	}
	return func() error {
		unlockErr := syscall.Flock(fd, syscall.LOCK_UN)
		closeErr := f.Close()
		return errors.Join(unlockErr, closeErr)
	}, nil
}

func ensurePrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("daemon: create directory %s: %w", dir, err)
		}
		if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: private directory requires 0700.
			return fmt.Errorf("daemon: chmod directory %s: %w", dir, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("daemon: inspect directory %s: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("daemon: %s is not a directory", dir)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("daemon: directory %s has mode %04o; must be 0700", dir, perm)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("daemon: cannot determine owner of %s", dir)
	}
	if int64(st.Uid) != int64(os.Getuid()) {
		return fmt.Errorf("daemon: directory %s is owned by uid %d, not current user", dir, st.Uid)
	}
	return nil
}

func detachedSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}

// terminateProcess asks pid to shut down gracefully.
func terminateProcess(pid int) error {
	return syscall.Kill(pid, syscall.SIGTERM)
}

// killProcess stops pid at once.
func killProcess(pid int) error {
	return syscall.Kill(pid, syscall.SIGKILL)
}
