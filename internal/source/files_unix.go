//go:build unix

package source

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/code6x/pullgate/internal/safedir"
)

// NewDir makes the folder of one fetch: a new folder, 0700, in the
// temporary folder of root, which must pass the check of rule 6 for uid
// (root; a folder that others can write only when it has the sticky bit,
// as /tmp). So no other user can rename it or put a link in its place,
// and the file that core reads is the file the plugin wrote.
func NewDir(uid uint32) (string, error) {
	dir, err := os.MkdirTemp("", "pullgate-source-")
	if err != nil {
		return "", err
	}
	if err := safedir.CheckParents(dir, uid); err != nil {
		_ = os.Remove(dir)
		return "", fmt.Errorf("the temporary folder %s is not safe (%w). Fix: unset TMPDIR, or set it to a folder that only root can write", os.TempDir(), err)
	}
	return dir, nil
}

func removeAll(dir string) error { return os.RemoveAll(dir) }

// readOne reads dir/name: a regular file, not a link, at most max bytes.
// The folder must hold only this file.
func readOne(dir, name string, max int64) ([]byte, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("its folder cannot be read: %w", err)
	}
	if len(ents) != 1 || ents[0].Name() != name {
		return nil, fmt.Errorf("its folder holds %d entries, not only %s", len(ents), name)
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // a file in root's own folder
	if err != nil {
		return nil, fmt.Errorf("the file cannot be opened (a link is refused): %w", err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("it is not a regular file")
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

// WriteNew writes the body of r to dir/name, a new file (0600; a file or
// a link there already is refused), at most max bytes. A larger body is
// a failure, and the file is removed. A source plugin uses it in fetch.
func WriteNew(dir, name string, r io.Reader, max int64) (int64, error) {
	if !ValidName(name) {
		return 0, fmt.Errorf("%q is not a file name", name)
	}
	p := filepath.Join(dir, name)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // a new file in the folder of the request
	if err != nil {
		return 0, fmt.Errorf("create %s: %w", name, err)
	}
	n, err := io.Copy(f, io.LimitReader(r, max+1))
	if err == nil && n > max {
		err = fmt.Errorf("%s is larger than %d bytes", name, max)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(p)
		return 0, err
	}
	return n, nil
}
