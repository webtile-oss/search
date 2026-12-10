//go:build unix

package egress

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func checkWGFileOwner(info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("owner of the file is unknown")
	}
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("must be owned by the current user (uid %d)", os.Getuid())
	}
	return nil
}

func openWGFileReadOnly(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0) //nolint:gosec // Path validated via Lstat and re-checked via f.Stat().
}
