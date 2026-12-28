//go:build unix

package state

import (
	"os"
	"path/filepath"
	"testing"
)

// TestTellLock: at most once for each question, and once for the requests
// until a start got the lock. With no record written, nobody is told.
func TestTellLock(t *testing.T) {
	d := Dir{Path: t.TempDir()}
	tell := func(what string, q int64, r, wantQ, wantR bool) {
		t.Helper()
		gotQ, gotR, err := d.TellLock(q, r)
		if err != nil || gotQ != wantQ || gotR != wantR {
			t.Fatalf("%s: question %v, request %v, %v", what, gotQ, gotR, err)
		}
	}
	forget := func() {
		t.Helper()
		if err := d.ForgetLock(); err != nil {
			t.Fatal(err)
		}
	}
	tell("nothing waits", 0, false, false, false)
	if _, err := os.Lstat(d.lockToldFile()); err == nil {
		t.Fatal("a record with nothing to tell")
	}
	forget()
	tell("a tap", 5, false, true, false)
	tell("the same tap", 5, false, false, false)
	tell("the same tap and a request", 5, true, false, true)
	tell("both again", 5, true, false, false)
	forget()
	tell("the same tap after a good start", 5, false, false, false)
	tell("a new request after a good start", 0, true, false, true)
	tell("the next question", 6, true, true, false)
	if err := os.WriteFile(d.lockToldFile(), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	tell("a broken record", 6, false, true, false)
	tell("written whole again", 6, false, false, false)

	d.Path = filepath.Join(d.Path, "missing")
	if q, r, err := d.TellLock(7, true); err == nil || q || r {
		t.Fatalf("no record, but told: %v %v %v", q, r, err)
	}
}
