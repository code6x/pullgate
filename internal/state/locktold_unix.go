//go:build unix

package state

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// LockTold is what the owner heard about starts of /add or /reboot that did
// not get the lock of the updates (code6x/pullgate#285). It is a file of its
// own, not a part of the state: an older pullgate refuses a state with a field
// that it does not know.
type LockTold struct {
	Question int64 `json:"question,omitempty"` // the last question that it was told for
	Request  bool  `json:"request,omitempty"`  // told for a request; false again after a start that got the lock
}

func (d Dir) lockToldFile() string { return d.file("lock-told.json") }

// TellLock says whether the owner must hear now that a start got no lock:
// question is the ID of the open question with a tap that waits, or 0, and
// request says that a request waits. aboutQuestion is true at most once for
// each question, and aboutRequest once until ForgetLock; one message is enough
// for both. The answer is written first: after a crash the owner hears nothing,
// and never the same again and again. The caller holds the lock of d.
func (d Dir) TellLock(question int64, request bool) (aboutQuestion, aboutRequest bool, err error) {
	t := d.lockTold()
	aboutQuestion = question != 0 && question != t.Question
	aboutRequest = request && !t.Request
	if !aboutQuestion && !aboutRequest {
		return false, false, nil
	}
	if question != 0 {
		t.Question = question
	}
	t.Request = t.Request || request
	if err := d.saveLockTold(t); err != nil {
		return false, false, err
	}
	return aboutQuestion, aboutRequest, nil
}

// ForgetLock is for a start that got the lock: the next request that waits is
// told again. A question is never told twice.
func (d Dir) ForgetLock() error {
	t := d.lockTold()
	if !t.Request {
		return nil
	}
	t.Request = false
	return d.saveLockTold(t)
}

// lockTold reads the file. One that is missing or broken is empty: TellLock
// writes it whole again before anything is sent.
func (d Dir) lockTold() (t LockTold) {
	b, err := os.ReadFile(d.lockToldFile())
	if err != nil || json.Unmarshal(b, &t) != nil {
		return LockTold{}
	}
	return t
}

func (d Dir) saveLockTold(t LockTold) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return WriteFileAtomic(d.lockToldFile(), append(b, '\n'), 0o600)
}

// LockBusyText is the message about it. It names no path and no file: the
// host says the reason only in its journal and in pullgate doctor.
func LockBusyText(nothing string) string {
	return "⚠ " + nothing + " Another change of the host still runs, or it was cut off, so root did not look at your message yet. It is kept, and pullgate tries again by itself. If nothing comes, run as root: <code>pullgate doctor</code>"
}

// ConfigChange says whether a change of the config of this host is not done:
// name is its config instance, or "". alive says that its apply runs now; else
// it was cut off, and its old files are not back yet.
func ConfigChange(stateDir string) (name string, alive bool, err error) {
	for range 2 {
		if name, err = ConfigJournal(stateDir); err != nil || name == "" {
			return "", false, err
		}
		if (Dir{Path: filepath.Join(stateDir, filepath.Base(name))}).held() {
			return name, true, nil
		}
		// Again: it may have ended between the two looks.
	}
	return name, false, nil
}

// CheckUpdateLock checks the folder and the file of the lock of the updates,
// and changes nothing. Both may be missing: the first command makes them.
func CheckUpdateLock(stateDir string, uid uint32) error {
	d := filepath.Join(stateDir, UpdateLock)
	if err := checkUpdateFolder(d, uid); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	fi, err := os.Lstat(filepath.Join(d, "lock"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errors.New(filepath.Join(d, "lock") + " is not a file, so no command gets the lock. Fix: when nothing of pullgate runs, remove it")
	}
	return nil
}
