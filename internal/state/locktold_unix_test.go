//go:build unix

package state

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestTellLock: at most once for each question, and once for the requests
// until a start got the lock. With no record written, nobody is told.
func TestTellLock(t *testing.T) {
	d := Dir{Path: t.TempDir()}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	five, six := QuestionKey(5, now), QuestionKey(6, now)
	const none, question, request = "", "question", "request"
	try := func(q string, r, sent bool) (got string, err error) {
		err = d.TellLock(q, r, func(aboutQuestion bool) bool {
			if got += request; aboutQuestion {
				got = question
			}
			return sent
		})
		return got, err
	}
	tell := func(what, q string, r bool, want string) {
		t.Helper()
		if got, err := try(q, r, true); err != nil || got != want {
			t.Fatalf("%s: told %q, want %q; %v", what, got, want, err)
		}
	}
	forget := func() {
		t.Helper()
		if err := d.ForgetLock(); err != nil {
			t.Fatal(err)
		}
	}
	tell("nothing waits", "", false, none)
	if _, err := os.Lstat(d.lockToldFile()); err == nil {
		t.Fatal("a record with nothing to tell")
	}
	forget()
	if got, err := try(five, false, false); err == nil || got != question {
		t.Fatalf("no channel took it: %q %v", got, err)
	}
	tell("a tap", five, false, question)
	tell("the same tap", five, false, none)
	tell("the same tap and a request", five, true, request)
	tell("both again", five, true, none)
	forget()
	tell("the same tap after a good start", five, false, none)
	tell("a new request after a good start", "", true, request)
	tell("the next question, and the same request", six, true, question)
	tell("the same ID after root removed the state", QuestionKey(6, now.Add(time.Minute)), false, question)

	if err := os.WriteFile(d.lockToldFile(), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := try(five, true, true); err == nil || got != none {
		t.Fatalf("a broken record: told %q, %v", got, err)
	}
	tell("it is whole again, and silent", five, true, none)
	tell("the next question", six, false, question)

	d.Path = filepath.Join(d.Path, "missing")
	if got, err := try(five, true, true); err == nil || got != none {
		t.Fatalf("no record, but told: %q %v", got, err)
	}
}
