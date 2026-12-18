//go:build !unix && !windows

package config

// verifyPrivateFile has nothing to check on this system: its files carry no access control list that this package reads.
func verifyPrivateFile(string, string) error {
	return nil
}
