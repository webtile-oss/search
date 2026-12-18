//go:build windows

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// setFileDACL replaces the access control list of path with one entry that grants rights to sid.
func setFileDACL(t *testing.T, path string, sid *windows.SID, rights windows.ACCESS_MASK) {
	t.Helper()
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: rights,
		AccessMode:        windows.SET_ACCESS,
		Inheritance:       windows.NO_INHERITANCE,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeValue: windows.TrusteeValueFromSID(sid),
		},
	}}, nil)
	if err != nil {
		t.Fatalf("ACLFromEntries: %v", err)
	}
	err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
	if err != nil {
		t.Fatalf("SetNamedSecurityInfo: %v", err)
	}
}

// TestVerifyPrivateFileRefusesSharedReadAccess sets the access control list of a file to one entry for Everyone, which
// must be refused, and then to one entry for LocalSystem, which must pass. The check reads the list only, so the test does
// not need to open the file.
func TestVerifyPrivateFileRefusesSharedReadAccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.toml")
	if err := os.WriteFile(path, []byte("x = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	everyone, err := windows.CreateWellKnownSid(windows.WinWorldSid)
	if err != nil {
		t.Fatal(err)
	}
	setFileDACL(t, path, everyone, windows.GENERIC_READ)
	err = verifyPrivateFile(path, "credentials file")
	if err == nil || !strings.Contains(err.Error(), "grants read access to Everyone") {
		t.Fatalf("verifyPrivateFile with Everyone = %v, want an error that names Everyone", err)
	}

	local, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		t.Fatal(err)
	}
	setFileDACL(t, path, local, windows.GENERIC_ALL)
	if err := verifyPrivateFile(path, "credentials file"); err != nil {
		t.Fatalf("verifyPrivateFile with LocalSystem only = %v, want nil", err)
	}
}
