//go:build !unix

package egress

import "os"

func checkWGFileOwner(os.FileInfo) error {
	return nil
}

func openWGFileReadOnly(path string) (*os.File, error) {
	return os.Open(path) //nolint:gosec // Path validated via Lstat and re-checked via f.Stat().
}
