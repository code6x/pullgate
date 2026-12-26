package safedir

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func acl(t *testing.T, p, entry string) {
	t.Helper()
	if out, err := exec.Command("/bin/chmod", "+a", entry, p).CombinedOutput(); err != nil {
		t.Fatalf("chmod +a %q: %v: %s", entry, err, out)
	}
}

// private is a folder that passes every check, before a test changes it.
func private(t *testing.T) (string, uint32) {
	t.Helper()
	d := t.TempDir()
	for _, p := range []string{filepath.Dir(d), d} {
		if err := os.Chmod(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	real, err := filepath.EvalSymlinks(d)
	if err != nil {
		t.Fatal(err)
	}
	return real, uint32(os.Getuid())
}

// TestACL: an ACL entry that allows anything is refused on a file, on a
// folder above it and in a tree, although the owner and the mode are
// right. An entry that only denies is fine.
func TestACL(t *testing.T) {
	d, uid := private(t)
	sub := filepath.Join(d, "sub")
	f := filepath.Join(sub, "f")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	all := func() []error {
		return []error{CheckFile(f, uid, true), CheckParents(sub, uid), CheckTree(sub, uid)}
	}
	for i, err := range all() {
		if err != nil {
			t.Fatalf("check %d with no ACL: %v", i, err)
		}
	}
	t.Cleanup(func() { _ = exec.Command("/bin/chmod", "-RN", sub).Run() }) // else the entry keeps the folder
	acl(t, sub, "everyone deny delete")
	acl(t, f, "everyone deny write")
	for i, err := range all() {
		if err != nil {
			t.Fatalf("check %d with entries that deny: %v", i, err)
		}
	}
	acl(t, f, "everyone allow write")
	for i, want := range []bool{true, false, true} {
		if err := all()[i]; (err != nil) != want || (want && !strings.Contains(err.Error(), "ACL")) {
			t.Fatalf("check %d with an entry on the file that allows: %v", i, err)
		}
	}
	if out, err := exec.Command("/bin/chmod", "-N", f).CombinedOutput(); err != nil {
		t.Fatalf("chmod -N: %v: %s", err, out)
	}
	acl(t, sub, "everyone allow add_file,file_inherit,only_inherit")
	for i, want := range []bool{false, true, true} {
		if err := all()[i]; (err != nil) != want {
			t.Fatalf("check %d with an entry on the folder that allows: %v", i, err)
		}
	}
}

// TestACLUnknownForm: an answer that cannot be read counts as unsafe.
func TestACLUnknownForm(t *testing.T) {
	good := make([]byte, filesecACL+8+aceSize)
	binary.NativeEndian.PutUint32(good, filesecMagic)
	binary.NativeEndian.PutUint32(good[filesecACL:], 1)
	binary.NativeEndian.PutUint32(good[filesecACL+8+16:], aceDeny)
	if allows, err := aclAllows(good); allows || err != nil {
		t.Fatalf("one entry that denies: %v, %v", allows, err)
	}
	if _, err := aclAllows(good[:len(good)-1]); err == nil {
		t.Fatal("an entry that is cut off was accepted")
	}
	if _, err := aclAllows(good[:20]); err == nil {
		t.Fatal("a header that is cut off was accepted")
	}
	bad := append([]byte(nil), good...)
	bad[0]++
	if _, err := aclAllows(bad); err == nil {
		t.Fatal("another magic number was accepted")
	}
	binary.NativeEndian.PutUint32(good[filesecACL+8+16:], 7)
	if allows, _ := aclAllows(good); !allows {
		t.Fatal("an entry of an unknown kind was accepted")
	}
}

// TestSymlinkNamesRealPath: /etc, /var and /tmp are symlinks on macOS, so
// the error says the real path.
func TestSymlinkNamesRealPath(t *testing.T) {
	err := CheckParents("/etc", 0)
	if err == nil || !strings.Contains(err.Error(), "/private/etc") {
		t.Fatalf("got %v", err)
	}
	if err := CheckParents("/private/etc", 0); err != nil {
		t.Fatal(err)
	}
}

// TestIgnoredOwners: on a volume that ignores owners, root would see each
// file as its own.
func TestIgnoredOwners(t *testing.T) {
	if os.Getenv("CI") == "" {
		t.Skip("makes and mounts a disk image; only on CI")
	}
	d, _ := private(t)
	img, mnt := filepath.Join(d, "t.dmg"), filepath.Join(d, "mnt")
	if err := os.Mkdir(mnt, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/usr/bin/hdiutil", "create", "-size", "8m", "-fs", "HFS+", "-volname", "t", img).CombinedOutput(); err != nil {
		t.Fatalf("hdiutil create: %v: %s", err, out)
	}
	if out, err := exec.Command("/usr/bin/hdiutil", "attach", "-owners", "off", "-nobrowse", "-mountpoint", mnt, img).CombinedOutput(); err != nil {
		t.Fatalf("hdiutil attach: %v: %s", err, out)
	}
	defer func() { _ = exec.Command("/usr/bin/hdiutil", "detach", "-force", mnt).Run() }()
	f := filepath.Join(mnt, "f")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckFile(f, uint32(os.Getuid()), true); err == nil || !strings.Contains(err.Error(), "ignores the owners") {
		t.Fatalf("got %v", err)
	}
}
