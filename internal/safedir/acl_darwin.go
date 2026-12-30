package safedir

import (
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

// From <sys/attr.h>, <sys/kauth.h> and <sys/mount.h> of macOS.
const (
	sysGetattrlist          = 220
	attrBitMapCount         = 5
	attrCmnExtendedSecurity = 0x00400000
	fsoptNoFollow           = 0x1
	filesecMagic            = 0x012cc16d
	filesecNoACL            = 0xffffffff
	filesecACL              = 36 // the offset of the entry count
	aceSize                 = 24
	aceKindMask             = 0xf
	aceDeny                 = 2
	mntIgnoreOwnership      = 0x00200000
)

type attrlist struct {
	count, _                      uint16
	common, vol, dir, file, forks uint32
}

// CheckMore checks what the owner and the mode of p do not show on macOS:
// an extended ACL that gives anyone more rights, and a volume that ignores
// owners (there root sees every file as its own, and every user can change
// it). An entry that only denies is fine. It does not follow a link.
func CheckMore(p string) error {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(p, &fs); err != nil {
		return fmt.Errorf("read the volume of %s: %w", p, err)
	}
	if fs.Flags&mntIgnoreOwnership != 0 {
		return fmt.Errorf("%s is on a volume that ignores the owners of files, so any user can change it. Fix: use a folder of the startup disk, or run \"diskutil enableOwnership\" for the volume", p)
	}
	b, err := readSecurity(p)
	if err != nil {
		return fmt.Errorf("read the ACL of %s: %w", p, err)
	}
	allows, err := aclAllows(b)
	if err != nil {
		return fmt.Errorf("read the ACL of %s: %w", p, err)
	}
	if allows {
		return fmt.Errorf("%s has an ACL (ls -lde) that can give other users more rights. Fix: chmod -N %s", p, p)
	}
	return nil
}

// readSecurity returns the kauth_filesec of p, or nothing when p has none.
func readSecurity(p string) ([]byte, error) {
	path, err := syscall.BytePtrFromString(p)
	if err != nil {
		return nil, err
	}
	al := attrlist{count: attrBitMapCount, common: attrCmnExtendedSecurity}
	// The most entries of an ACL are 128, so 8 KiB hold every one.
	buf := make([]byte, 8<<10)
	//nolint:gosec // a system call with the addresses of a path, a request and a buffer
	_, _, errno := syscall.Syscall6(sysGetattrlist, uintptr(unsafe.Pointer(path)), uintptr(unsafe.Pointer(&al)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), fsoptNoFollow, 0)
	runtime.KeepAlive(path)
	if errno != 0 {
		return nil, errno
	}
	// A length, then an attrreference: the offset of the data from the
	// reference itself, and its length.
	total := uint64(binary.NativeEndian.Uint32(buf))
	off, n := 4+uint64(binary.NativeEndian.Uint32(buf[4:])), uint64(binary.NativeEndian.Uint32(buf[8:]))
	switch {
	case total < 12 || total > uint64(len(buf)):
		return nil, errors.New("macOS gave an answer that pullgate cannot read")
	case n == 0:
		return nil, nil
	case off < 12 || off+n > total:
		return nil, errors.New("macOS gave an answer that pullgate cannot read")
	}
	return buf[off : off+n], nil
}

// aclAllows reports whether the kauth_filesec b has an entry that does
// anything but deny.
func aclAllows(b []byte) (bool, error) {
	if len(b) == 0 {
		return false, nil
	}
	if len(b) < filesecACL+8 || binary.NativeEndian.Uint32(b) != filesecMagic {
		return false, errors.New("it has an unknown form")
	}
	n := binary.NativeEndian.Uint32(b[filesecACL:])
	if n == filesecNoACL {
		return false, nil
	}
	entries := b[filesecACL+8:]
	if uint64(len(entries)) < uint64(n)*aceSize {
		return false, errors.New("it has an unknown form")
	}
	for i := range int(n) {
		if binary.NativeEndian.Uint32(entries[i*aceSize+16:])&aceKindMask != aceDeny {
			return true, nil
		}
	}
	return false, nil
}
