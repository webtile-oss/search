//go:build !unix

package client

// VerifyUnixSocket is a no-op on platforms without Unix domain socket support.
func VerifyUnixSocket(string) error {
	return nil
}
