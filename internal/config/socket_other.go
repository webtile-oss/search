//go:build !unix

package config

// isPrivateDir is false on systems without owner-only mode bits to check: the default socket path never uses the
// /run/user probe there.
func isPrivateDir(string) bool { return false }
