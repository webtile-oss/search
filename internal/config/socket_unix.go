//go:build unix

package config

import (
	"os"
	"syscall"
)

// isPrivateDir reports whether dir is a real directory that the current user owns and nobody else can enter.
func isPrivateDir(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int64(stat.Uid) == int64(os.Getuid())
}
