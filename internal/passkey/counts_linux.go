package passkey

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/code6x/pullgate/internal/state"
)

// maxCounts is the largest counts file root reads.
const maxCounts = 1 << 20

func lockCounts(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // root's state folder
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

// readCounts reads the file only when root owns it and no other user can
// write it.
func readCounts(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0) //nolint:gosec // root's state folder
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.Mode().IsRegular() || int(st.Uid) != os.Geteuid() || fi.Mode().Perm()&0o022 != 0 {
		return nil, errors.New("it is not a regular file of root that only root can write")
	}
	b, err := io.ReadAll(io.LimitReader(f, maxCounts+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxCounts {
		return nil, fmt.Errorf("it is larger than %d bytes", maxCounts)
	}
	return b, nil
}

// writeCounts writes the file and syncs it and its folder; an error of
// the sync is an error, as root must not act on a count that a crash can
// take back.
func writeCounts(path string, b []byte) error {
	if err := state.WriteFileAtomic(path, b, 0o600); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path)) //nolint:gosec // root's state folder
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}
