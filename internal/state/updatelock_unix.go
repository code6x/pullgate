//go:build unix

package state

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// LockUpdates takes the lock of the updates (UpdateLock) for a command that
// reads who may approve, and waits for it at most wait. The apply of a
// config instance holds that lock until it keeps the files that it wrote or
// puts the old ones back, so what is read under the lock does not go away
// again. It waits while another command holds the lock, while a config
// change that was cut off is not put back, and after any other error too:
// with an error at once, the taps that stay in the inbox would start the
// unit again and again, until systemd stops its path unit. waiting gets the
// first reason. The folder must be a folder of uid that only uid can write;
// it is made when it is missing. Close the file to free the lock.
func LockUpdates(ctx context.Context, stateDir string, uid uint32, wait time.Duration, waiting func(why error)) (*os.File, error) {
	until := time.Now().Add(wait)
	for said := false; ; said = true {
		// Stopped: no lock, else the caller takes a tap and does nothing.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lock, err := tryLockUpdates(stateDir, uid)
		if err == nil {
			return lock, nil
		}
		if !time.Now().Before(until) {
			return nil, err
		}
		if !said {
			waiting(err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// checkUpdateFolder refuses a folder d of the lock of the updates that
// another user than uid could write.
func checkUpdateFolder(d string, uid uint32) error {
	fi, err := os.Lstat(d)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		// No chown or chmod: they would follow a link.
		return fmt.Errorf("%s is not a folder. Fix: check what it is; when nothing of pullgate runs, remove it, and pullgate makes the folder again", d)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != uid || fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is not a folder of root that only root can write. Fix: check what is in it, then chown root %s and chmod 700 %s", d, d, d)
	}
	return nil
}

func tryLockUpdates(stateDir string, uid uint32) (*os.File, error) {
	d := filepath.Join(stateDir, UpdateLock)
	if err := os.Mkdir(d, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("make %s: %w. Fix: check that root can write %s", d, err, stateDir)
	}
	if err := checkUpdateFolder(d, uid); err != nil {
		return nil, err
	}
	lock, err := Dir{Path: d}.Lock(false)
	file := filepath.Join(d, "lock")
	switch {
	case err == nil:
		return lock, nil
	case errors.Is(err, ErrBusy):
		return nil, fmt.Errorf("pullgate update, a bootstrap or the apply of a config instance holds %s. Fix: wait until it ends (systemctl status pullgate-update.service; ps aux | grep pullgate)", file)
	case strings.Contains(err.Error(), "Fix: "): // a config change that was cut off
		return nil, fmt.Errorf("the lock %s: %w", file, err)
	}
	return nil, fmt.Errorf("the lock %s: %w. Fix: it must be a file of root, not a link; when nothing of pullgate runs, remove it", file, err)
}
