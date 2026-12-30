//go:build unix

package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// lockTold is what the owner heard about starts of /add or /reboot that did
// not get the lock of the updates (code6x/pullgate#285). It is a file of its
// own, not a part of the state: an older pullgate refuses a state with a field
// that it does not know.
type lockTold struct {
	Question string `json:"question,omitempty"` // the last question that it was told for (QuestionKey)
	Request  bool   `json:"request,omitempty"`  // told for a request; false again after a start that got the lock
}

func (d Dir) lockToldFile() string { return d.file("lock-told.json") }

// QuestionKey names one question for TellLock. The ID alone is not enough: it
// starts at 1 again when root removed a broken state.
func QuestionKey(id int64, asked time.Time) string {
	return fmt.Sprintf("%d asked %s", id, asked.UTC().Format(time.RFC3339Nano))
}

// TellLock lets a start that got no lock tell the owner: question is the
// QuestionKey of the open question with a tap that waits, or "", and request
// says that a request waits. It calls send at most once for each question, and
// once for the requests until ForgetLock; one message is enough for both.
// aboutQuestion: it is for the question.
//
// The record is written before the message: after a crash, or when the record
// was broken, the owner hears nothing, and never the same again and again. When
// send reports that no channel took the message, the next start tries again.
// The caller holds the lock of d.
func (d Dir) TellLock(question string, request bool, send func(aboutQuestion bool) bool) error {
	was, broken := d.lockTold()
	aboutQuestion := question != "" && question != was.Question
	if !aboutQuestion && (!request || was.Request) && !broken {
		return nil
	}
	now := lockTold{Question: was.Question, Request: was.Request || request}
	if question != "" {
		now.Question = question
	}
	if err := d.saveLockTold(now); err != nil {
		return err
	}
	if broken {
		return errors.New("the record of what the owner was told was broken, so nothing was sent; it is written again")
	}
	if !send(aboutQuestion) {
		return errors.Join(errors.New("no channel took the message; the next start tries again"), d.saveLockTold(was))
	}
	return nil
}

// ForgetLock is for a start that got the lock: the next request that waits is
// told again. A question is never told twice.
func (d Dir) ForgetLock() error {
	t, broken := d.lockTold()
	if !t.Request || broken {
		return nil
	}
	t.Request = false
	return d.saveLockTold(t)
}

// lockTold reads the record. A missing one is empty.
func (d Dir) lockTold() (t lockTold, broken bool) {
	b, err := os.ReadFile(d.lockToldFile())
	if errors.Is(err, fs.ErrNotExist) {
		return t, false
	}
	if err != nil || json.Unmarshal(b, &t) != nil {
		return lockTold{}, true
	}
	return t, false
}

func (d Dir) saveLockTold(t lockTold) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return WriteFileAtomic(d.lockToldFile(), append(b, '\n'), 0o600)
}

// LockBusyText is the message about it. It names no path and no file: the
// host says the reason only in its journal and in pullgate doctor.
func LockBusyText(nothing string) string {
	return "⚠ " + nothing + " Another change of the host still runs or was cut off, or its lock is not safe. pullgate looks at your message again by itself; if the question expires before that, send the command again. If this stays, run as root: <code>pullgate doctor</code>"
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

// UpdateLockHeld says whether a command holds the lock of the updates now. Call
// it only after CheckUpdateLock found the folder safe.
func UpdateLockHeld(stateDir string) bool {
	return Dir{Path: filepath.Join(stateDir, UpdateLock)}.held()
}
