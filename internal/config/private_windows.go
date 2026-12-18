//go:build windows

package config

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/webtile-oss/search/internal/serr"
)

// sharedGroup is a well-known group whose read access to a private file would make the file shared.
type sharedGroup struct {
	sid  windows.WELL_KNOWN_SID_TYPE
	name string
}

// sharedGroups lists the groups that a credentials file must not grant read access to.
var sharedGroups = []sharedGroup{
	{windows.WinWorldSid, "Everyone"},
	{windows.WinBuiltinUsersSid, `BUILTIN\Users`},
	{windows.WinAuthenticatedUserSid, "Authenticated Users"},
}

// readAccessMask holds the access rights that let a principal read the data of a file.
const readAccessMask = windows.FILE_READ_DATA | windows.GENERIC_READ | windows.GENERIC_ALL

// verifyPrivateFile is the Windows counterpart of the 0600 check on the other systems. Windows has no permission bits to
// compare, so it refuses a file whose access control list allows read access to Everyone, BUILTIN\Users or Authenticated
// Users, and a file that has no access control list at all. Deny entries are not needed for the check: they only remove
// access.
func verifyPrivateFile(path, label string) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read the permissions of %s: %w", path, err)
	}
	defer func() { _, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(sd))) }() //nolint:gosec // G103: sd is the security descriptor that GetNamedSecurityInfo allocated.

	dacl, _, err := sd.DACL()
	if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) || (err == nil && dacl == nil) {
		return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("%s %s has no access control list, so every user can read it", label, path))
	}
	if err != nil {
		return fmt.Errorf("read the access control list of %s: %w", path, err)
	}

	shared := make([]*windows.SID, len(sharedGroups))
	for i, group := range sharedGroups {
		sid, err := windows.CreateWellKnownSid(group.sid)
		if err != nil {
			return fmt.Errorf("create the SID of %s: %w", group.name, err)
		}
		shared[i] = sid
	}

	for i := range dacl.AceCount {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, uint32(i), &ace); err != nil {
			return fmt.Errorf("read an access entry of %s: %w", path, err)
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Mask&readAccessMask == 0 {
			continue
		}
		// The SID of an access-allowed entry starts at SidStart, inside the entry that GetAce returned.
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart)) //nolint:gosec // G103: the SID lies in the entry memory that GetAce returned.
		for j, group := range sharedGroups {
			if sid.Equals(shared[j]) {
				return serr.New(serr.CodeInvalidRequest, fmt.Sprintf("%s %s grants read access to %s; must be private to its owner", label, path, group.name))
			}
		}
	}
	return nil
}
