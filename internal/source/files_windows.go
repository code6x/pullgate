package source

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"

	"github.com/code6x/pullgate/internal/winsecure"
)

// NewDir makes the folder of one fetch: a new folder with a random name in
// the Temp folder of Windows, made with an ACL for SYSTEM and
// Administrators only. Users may add folders to that Temp folder, but
// cannot delete or rename what others made, so no other user can change
// the file between the source and core. uid is not used on Windows.
func NewDir(uint32) (string, error) {
	sys, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return "", fmt.Errorf("find the Windows folder: %w. Fix: check the Windows installation", err)
	}
	var b [16]byte
	rand.Read(b[:])
	dir := filepath.Join(sys, "Temp", "pullgate-source-"+hex.EncodeToString(b[:]))
	if err := winsecure.Mkdir(dir); err != nil {
		return "", err
	}
	return dir, nil
}

func removeAll(dir string) error { return os.RemoveAll(dir) }

// readOne reads dir/name: a regular file with the private ACL, not a
// reparse point, at most max bytes. The folder must hold only this file.
func readOne(dir, name string, max int64) ([]byte, error) {
	if err := winsecure.Check(dir, true); err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("its folder cannot be read: %w", err)
	}
	if len(ents) != 1 || ents[0].Name() != name {
		return nil, fmt.Errorf("its folder holds %d entries, not only %s", len(ents), name)
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDONLY|int(windows.O_FILE_FLAG_OPEN_REPARSE_POINT), 0) //nolint:gosec // a file in a folder that only SYSTEM and Administrators can change
	if err != nil {
		return nil, fmt.Errorf("the file cannot be opened: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := winsecure.CheckFileHandle(f); err != nil {
		return nil, fmt.Errorf("the file is not safe: %w", err)
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("it is larger than %d bytes", max)
	}
	return b, nil
}

// WriteNew writes the body of r to dir/name, a new file with a private
// ACL (a file there already is refused), at most max bytes. A larger body
// is a failure, and the file is removed. A source uses it in fetch.
func WriteNew(dir, name string, r io.Reader, max int64) (int64, error) {
	if !ValidName(name) || !winsecure.ValidPathPart(name) {
		return 0, fmt.Errorf("%q is not a file name", name)
	}
	p := filepath.Join(dir, name)
	f, err := winsecure.CreateExclusive(p)
	if err != nil {
		return 0, fmt.Errorf("create %s: %w", name, err)
	}
	n, err := io.Copy(f, io.LimitReader(r, max+1))
	if err == nil && n > max {
		err = fmt.Errorf("%s is larger than %d bytes", name, max)
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		_ = os.Remove(p)
		return 0, err
	}
	return n, nil
}
