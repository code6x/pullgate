package macos

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// MaxLog is the most bytes of a log before CapLog cuts it.
const MaxLog = 10 << 20

// CapLog keeps the open log file f, which launchd opened at path, below
// max bytes: it copies a longer one to path.1 and empties it. launchd has
// no rotation of its own, and the job keeps its file open. The folder is
// root's.
func CapLog(f *os.File, path string, max int64) error {
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= max {
		return err
	}
	// Each write goes to the end, also after the cut.
	fl, err := unix.FcntlInt(f.Fd(), unix.F_GETFL, 0)
	if err == nil {
		_, err = unix.FcntlInt(f.Fd(), unix.F_SETFL, fl|unix.O_APPEND)
	}
	if err != nil {
		return fmt.Errorf("the flags of the log: %w", err)
	}
	in, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0) //nolint:gosec // the log of the agent in root's folder
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if ifi, err := in.Stat(); err != nil || !os.SameFile(fi, ifi) {
		return err // the output does not go to the log
	}
	old := path + ".1"
	_ = os.Remove(old)
	out, err := os.OpenFile(old, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // as above
	if err != nil {
		return err
	}
	_, err = io.Copy(out, io.LimitReader(in, 2*max))
	if err := errors.Join(err, out.Close()); err != nil {
		return err
	}
	return f.Truncate(0)
}
