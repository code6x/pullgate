package winsecure

import (
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// CheckUserPath checks a path that the current user may own, such as a
// file in that user's own profile: the path and each folder above it must
// be owned by SYSTEM, Administrators, TrustedInstaller or the current
// user, and no other user may change them. Other users may read them. The
// root of the drive and ProgramData may let users make new folders, as
// ProgramRoot allows. A reparse point anywhere in the path is refused, and so is a
// file with more than one hard link.
//
// It is the Windows form of the Linux check "a file of this user or root,
// in folders that no other user can change" (internal/safedir).
func CheckUserPath(path string, directory bool) error {
	volume := filepath.VolumeName(path)
	if _, err := relativeParts(path, path); err != nil {
		return err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("check %s: cannot read the current user: %w", path, err)
	}
	me := user.User.Sid
	installer, _, _, _ := windows.LookupSID("", `NT SERVICE\TrustedInstaller`)
	trusted := func(sid *windows.SID) bool {
		return privileged(sid) || (sid != nil && (sid.Equals(me) || (installer != nil && sid.Equals(installer))))
	}
	root := volume + `\`
	drive, err := windows.UTF16PtrFromString(root)
	if err != nil || windows.GetDriveType(drive) != windows.DRIVE_FIXED {
		return fmt.Errorf("check %s: use a fixed local drive", path)
	}
	// ProgramData, like the root of the drive, lets users make their own
	// new folders (ProgramRoot).
	data, _ := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	read := uint32(windows.FILE_GENERIC_READ | windows.FILE_GENERIC_EXECUTE | windows.GENERIC_READ | windows.GENERIC_EXECUTE)
	for _, item := range pathChain(root, path) {
		dir := item != path || directory
		allowed := read
		if item == root || (dir && data != "" && strings.EqualFold(item, data)) {
			allowed |= windows.FILE_GENERIC_WRITE | windows.GENERIC_WRITE
		}
		if err := checkWithPolicy(item, dir, !dir, func(sd *windows.SECURITY_DESCRIPTOR) error {
			return checkAccess(sd, trusted, allowed, true)
		}); err != nil {
			return fmt.Errorf("check %s: %w. Fix: use a file in your own profile or in a folder of SYSTEM or Administrators, with no reparse point, that no other user can change", item, err)
		}
	}
	return nil
}
