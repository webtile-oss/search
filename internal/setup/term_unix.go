//go:build unix

package setup

import (
	"io"
	"os"
)

func effectiveUID() int {
	return os.Geteuid()
}

func openControllingTerminal() (io.ReadCloser, error) {
	return os.Open("/dev/tty")
}
