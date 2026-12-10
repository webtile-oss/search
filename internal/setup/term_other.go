//go:build !unix

package setup

import (
	"io"
	"os"
)

func effectiveUID() int {
	return -1
}

func openControllingTerminal() (io.ReadCloser, error) {
	return os.Open("CONIN$")
}
