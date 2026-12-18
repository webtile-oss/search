//go:build !unix

package config

import (
	"fmt"
	"io"
	"os"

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

	f, err := os.Open(path) //nolint:gosec // Path validated above and re-checked via f.Stat().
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
	if requirePrivatePerm {
		if err := verifyPrivateFile(path, label); err != nil {
			return nil, err
		}
	}
	if statInfo.Size() > maxBytes {
		return nil, serr.New(serr.CodeBodyTooLarge, fmt.Sprintf("%s exceeds %d KiB", label, maxBytes/1024))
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
