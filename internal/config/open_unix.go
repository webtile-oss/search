//go:build unix

package config

import (
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/webtile-oss/search/internal/serr"
)

func readRegularFileBounded(path string, maxBytes int64, requirePrivatePerm bool, label string) ([]byte, error) {
	info, err := os.Lstat(path) //nolint:gosec // Caller-configured path validated below as non-symlink regular file.
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, serr.New(serr.CodeInvalidRequest, label+" must be a regular file (not a symlink or directory)")
	}

	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0) //nolint:gosec // Path validated above and re-checked via f.Stat().
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	statInfo, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !statInfo.Mode().IsRegular() {
		return nil, serr.New(serr.CodeInvalidRequest, label+" must be a regular file (not a symlink or directory)")
	}
	if statInfo.Size() > maxBytes {
		return nil, serr.New(serr.CodeBodyTooLarge, fmt.Sprintf("%s exceeds %d KiB", label, maxBytes/1024))
	}
	if requirePrivatePerm && statInfo.Mode().Perm()&0o077 != 0 {
		return nil, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("%s %s has mode %04o; must be 0600", label, path, statInfo.Mode().Perm()))
	}
	st, ok := statInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, serr.New(serr.CodeInvalidRequest, label+" owner is unknown")
	}
	if int(st.Uid) != os.Getuid() {
		return nil, serr.New(serr.CodeInvalidRequest, fmt.Sprintf("%s %s must be owned by current user (uid %d)", label, path, os.Getuid()))
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, serr.New(serr.CodeBodyTooLarge, fmt.Sprintf("%s exceeds %d KiB", label, maxBytes/1024))
	}
	return data, nil
}
