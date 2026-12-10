//go:build unix

package client

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/webtile-oss/search/internal/serr"
)

// VerifyUnixSocket checks that socketPath's parent directory and socket file (when present)
// are real (non-symlink), owned by the current user, and have no group or other permissions.
// If the directory or socketPath does not exist, an error matching fs.ErrNotExist is returned.
func VerifyUnixSocket(socketPath string) error {
	dir := filepath.Dir(socketPath)
	dirInfo, err := os.Lstat(dir) //nolint:gosec // Caller-configured socket path validated below.
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return serr.Wrap(serr.CodeDaemonUnavailable, "refusing untrusted Unix socket directory "+dir, err)
	}
	if dirInfo.Mode()&fs.ModeSymlink != 0 || !dirInfo.IsDir() {
		return serr.New(serr.CodeDaemonUnavailable, fmt.Sprintf("refusing untrusted Unix socket directory %s: must be a real directory", dir))
	}
	dirStat, ok := dirInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return serr.New(serr.CodeDaemonUnavailable, fmt.Sprintf("refusing untrusted Unix socket directory %s: cannot verify owner", dir))
	}
	if int64(dirStat.Uid) != int64(os.Getuid()) {
		return serr.New(serr.CodeDaemonUnavailable, fmt.Sprintf("refusing untrusted Unix socket directory %s: owned by uid %d", dir, dirStat.Uid))
	}
	if perm := dirInfo.Mode().Perm(); perm&0o077 != 0 {
		return serr.New(serr.CodeDaemonUnavailable, fmt.Sprintf("refusing untrusted Unix socket directory %s: mode %04o too permissive", dir, perm))
	}

	sockInfo, err := os.Lstat(socketPath) //nolint:gosec // Caller-configured socket path validated below.
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return serr.Wrap(serr.CodeDaemonUnavailable, "refusing untrusted Unix socket "+socketPath, err)
	}
	if sockInfo.Mode()&fs.ModeSymlink != 0 || sockInfo.Mode()&fs.ModeSocket == 0 {
		return serr.New(serr.CodeDaemonUnavailable, fmt.Sprintf("refusing untrusted Unix socket %s: must be a Unix socket", socketPath))
	}
	sockStat, ok := sockInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return serr.New(serr.CodeDaemonUnavailable, fmt.Sprintf("refusing untrusted Unix socket %s: cannot verify owner", socketPath))
	}
	if int64(sockStat.Uid) != int64(os.Getuid()) {
		return serr.New(serr.CodeDaemonUnavailable, fmt.Sprintf("refusing untrusted Unix socket %s: owned by uid %d", socketPath, sockStat.Uid))
	}
	if perm := sockInfo.Mode().Perm(); perm&0o077 != 0 {
		return serr.New(serr.CodeDaemonUnavailable, fmt.Sprintf("refusing untrusted Unix socket %s: mode %04o too permissive", socketPath, perm))
	}
	return nil
}
