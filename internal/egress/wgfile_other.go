//go:build !unix

package egress

import "os"

func checkWGFileOwner(os.FileInfo) error {
	return nil
}
