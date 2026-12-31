//go:build unix

package state

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/code6x/pullgate/internal/safedir"
)

// Ensure makes the state directory (0711) and the trees directory. The
// directories above must pass the check of rule 6.
func (d Dir) Ensure() error {
	if err := safedir.CheckParents(filepath.Dir(d.Path), uint32(os.Geteuid())); err != nil { //nolint:gosec // a uid fits in uint32
		return fmt.Errorf("the state directory is not safe: %w", err)
	}
	for _, p := range []string{d.Path, d.Trees()} {
		if err := os.Mkdir(p, 0o711); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("make %s: %w", p, err)
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("%s is not a directory. Fix: remove it", p)
		}
		if err := os.Chmod(p, 0o711); err != nil {
			return err
		}
		if runtime.GOOS == "darwin" { // also its owner and its ACL
			if err := safedir.CheckParents(p, uint32(os.Geteuid())); err != nil { //nolint:gosec // a uid fits in uint32
				return fmt.Errorf("the state directory is not safe: %w", err)
			}
		}
	}
	// The drift folder: only root reads it (DESIGN.md section 25).
	// pullgate-drift@.service can write only there, so the run makes it.
	p := d.DriftDir()
	if err := os.Mkdir(p, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("make %s: %w", p, err)
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory. Fix: remove it", p)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s is not owned by this user (root). Fix: chown root:root %s", p, p)
	}
	return os.Chmod(p, 0o700)
}

// PauseIfNone writes the pause file only if there is none. It never
// replaces one, even one that appears at the same time (a hard link
// fails when the name exists). It reports whether it wrote it.
func (d Dir) PauseIfNone(reason string) (bool, error) {
	f, err := os.CreateTemp(filepath.Dir(d.PauseFile()), ".tmp-")
	if err != nil {
		return false, err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	_, werr := f.WriteString(reason + "\n")
	if werr == nil {
		werr = f.Chmod(0o644)
	}
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = stampPause(tmp)
	}
	if werr != nil {
		return false, werr
	}
	if err := os.Link(tmp, d.PauseFile()); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// SyncPause brings the pause file, its time and its folder to the disk.
func (d Dir) SyncPause() error {
	if f, err := os.OpenFile(d.PauseFile(), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0); err == nil {
		err = syncFile(f)
		_ = f.Close()
		if err != nil {
			return err
		}
	}
	return syncDir(filepath.Dir(d.PauseFile()))
}

func syncDir(dir string) error {
	df, err := os.Open(dir) //nolint:gosec // root's own state directory
	if err != nil {
		return err
	}
	defer func() { _ = df.Close() }()
	return syncFile(df)
}

// syncFile brings a file or a folder to the disk, on a file system that can do it.
func syncFile(f *os.File) error {
	if err := f.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
		return err
	}
	return nil
}

// PauseReason is the first line of the pause file, at most 200 bytes, or
// "" when there is none. The file is root's; it is never followed.
func (d Dir) PauseReason() string {
	f, err := os.OpenFile(d.PauseFile(), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, 200)
	n, _ := io.ReadFull(f, b)
	line, _, _ := strings.Cut(string(b[:n]), "\n")
	return line
}

// ResumeChannel removes the pause file only if it is a /pause one
// (ChannelPaused). It moves the file aside first and checks that the file
// it moved is the one it checked; if not (root wrote a new pause in
// between), it puts that one back without replacing anything, and keeps
// the pause. It reports whether the pause was lifted.
func (d Dir) ResumeChannel(uid uint32) (bool, error) {
	f, err := os.OpenFile(d.PauseFile(), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false, nil
	}
	defer func() { _ = f.Close() }()
	checked, err := f.Stat()
	if err != nil || !linuxChannelPauseFile(f, checked, uid) {
		return false, nil
	}
	tmp := d.file(".resume-tmp")
	_ = os.Remove(tmp)
	if err := os.Rename(d.PauseFile(), tmp); err != nil {
		return false, err
	}
	moved, err := os.Lstat(tmp)
	if err != nil || !os.SameFile(checked, moved) {
		// Not the file that was checked: put it back, never over a new one.
		if lerr := os.Link(tmp, d.PauseFile()); lerr != nil && !errors.Is(lerr, fs.ErrExist) {
			return false, lerr
		}
		_ = os.Remove(tmp)
		return false, nil
	}
	return true, os.Remove(tmp)
}

// ChannelPaused reports whether the pause file is one that /pause wrote:
// a regular file of uid, not linked twice, of one line that is exactly the
// reason of /pause. Any other pause (by pullgate itself or by root) is not.
func (d Dir) ChannelPaused(uid uint32) bool {
	f, err := os.OpenFile(d.PauseFile(), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return linuxChannelPauseFile(f, fi, uid)
}

// Lock takes the lock of the instance. With wait false it fails at once
// when another process holds it. Close the file to free it.
//
// The lock of the updates is also held, by its journal, while a change of the
// host's config is not done (DESIGN.md section 38). When the apply of that
// change is alive, this is as if another process has the lock. When it was cut
// off, nothing may be written on top of it, and Lock fails.
func (d Dir) Lock(wait bool) (*os.File, error) {
	for {
		f, err := d.flock(wait)
		if err != nil || d.Restore || filepath.Base(d.Path) != UpdateLock {
			return f, err
		}
		base := filepath.Dir(d.Path)
		n, err := ConfigJournal(base)
		if err == nil && n == "" {
			return f, nil
		}
		_ = f.Close()
		if err != nil || !(Dir{Path: filepath.Join(base, filepath.Base(n))}).held() {
			if again, aerr := ConfigJournal(base); err == nil && aerr == nil && again == "" {
				continue // it ended just now
			}
			if err != nil {
				return nil, err // no apply can put the files back: it cannot read the journal either
			}
			return nil, ConfigCutOff(n)
		}
		if !wait {
			return nil, ErrBusy
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// held reports whether a process has the lock of the instance now.
func (d Dir) held() bool {
	f, err := os.OpenFile(d.file("lock"), os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}

// flock is Lock without a look at the journal.
func (d Dir) flock(wait bool) (*os.File, error) {
	f, err := os.OpenFile(d.file("lock"), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open the lock: %w", err)
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, fmt.Errorf("take the lock: %w", err)
	}
	return f, nil
}

// EnsureLock makes the lock file of the instance, and its state folders,
// when there is none yet: the instance never ran. A process that then takes
// the lock keeps the first run of the instance out, as it keeps out any
// other run. It does not take the lock.
func (d Dir) EnsureLock() error {
	if fi, err := os.Lstat(d.file("lock")); err == nil && fi.Mode().IsRegular() {
		return nil
	}
	if err := d.Ensure(); err != nil {
		return err
	}
	f, err := os.OpenFile(d.file("lock"), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("make the lock: %w", err)
	}
	return f.Close()
}

// LockReadOnly takes the lock like Lock with no wait, but opens the lock
// file read-only and never makes it: pullgate drift runs where the state
// directory is read-only (DESIGN.md section 25). flock works on a file
// that is open read-only. A missing lock file is fs.ErrNotExist: no run
// was ever made (EnsureLock makes the file).
func (d Dir) LockReadOnly() (*os.File, error) {
	f, err := os.OpenFile(d.file("lock"), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open the lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, fmt.Errorf("take the lock: %w", err)
	}
	return f, nil
}

func linuxChannelPauseFile(f *os.File, fi os.FileInfo, uid uint32) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uid && st.Nlink == 1 && safedir.CheckMore(f.Name()) == nil && channelPauseFile(f, fi)
}

// readPrivateFile reads a small private file of root (the drift record):
// never through a symlink, never a FIFO or a device, owned by this user
// with no group or other bits, at most max bytes. The drift command can
// write the drift folder, so pullgate run (/status) must not block on it.
func readPrivateFile(path string, max int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // root's own state directory
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.Mode().IsRegular() || !ok || int(st.Uid) != os.Geteuid() || fi.Mode().Perm()&0o077 != 0 || fi.Size() > max {
		return nil, fmt.Errorf("%s is not a private regular file of this user of at most %d bytes. Fix: remove it", path, max)
	}
	return io.ReadAll(io.LimitReader(f, max+1))
}

func readStateFile(path string) ([]byte, error) {
	if runtime.GOOS == "darwin" {
		if err := safedir.CheckFile(path, uint32(os.Geteuid()), false); err != nil { //nolint:gosec // a uid fits in uint32
			return nil, err // also fs.ErrNotExist
		}
	}
	return os.ReadFile(path) //nolint:gosec // state under root's directory
}

func replaceStateFile(tmp, path string) error {
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	_ = syncDir(filepath.Dir(path))
	return nil
}

func createStateTemp(dir string) (*os.File, error) { return os.CreateTemp(dir, ".tmp-") }
