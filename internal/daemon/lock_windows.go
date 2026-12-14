//go:build windows

package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
)

const supportsUnixSockets = false

const detachedProcess uint32 = 0x00000008

// AcquireLock takes an exclusive non-blocking OS lock via LockFileEx on path, creating its
// parent directory (0700) and lock file (0600) if missing. Returns ErrLocked when held.
func AcquireLock(path string) (func() error, error) {
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: lock path from config.
	if err != nil {
		return nil, fmt.Errorf("daemon: open lock %s: %w", path, err)
	}
	handle := windows.Handle(f.Fd())
	var ol windows.Overlapped
	if err := windows.LockFileEx(handle, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol); err != nil {
		_ = f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("daemon: lock %s: %w", path, err)
	}
	return func() error {
		var unlockOL windows.Overlapped
		unlockErr := windows.UnlockFileEx(handle, 0, 1, 0, &unlockOL)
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

// terminateProcess stops pid. Windows has no SIGTERM, so this is a hard stop; StopDaemon only reaches it
// when a peer process id is known, which never happens without Unix sockets.
func terminateProcess(pid int) error {
	return killProcess(pid)
}

// killProcess stops pid at once.
func killProcess(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
