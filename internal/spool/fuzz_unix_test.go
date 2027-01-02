//go:build unix

package spool

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/testgit"
)

// The kinds of a file that FuzzListenerFiles plants.
const (
	plantFile = iota
	plantLink // a symlink to a good file outside of the spool
	plantDir
	plantFIFO
	plantKinds
)

// plant puts one thing with the name into dir.
func plant(dir, name, outside string, content []byte, kind int) error {
	p := filepath.Join(dir, name)
	switch kind {
	case plantLink:
		return os.Symlink(outside, p)
	case plantDir:
		if err := os.Mkdir(p, 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(p, "x"), content, 0o600)
	case plantFIFO:
		return syscall.Mkfifo(p, 0o600)
	}
	return os.WriteFile(p, content, 0o600)
}

// FuzzListenerFiles: root takes only a regular file, of the listener user, of
// the right size, with a name and a content that the listener writes, and it
// removes the others. It never follows a link out of the spool (DESIGN.md
// section 8).
func FuzzListenerFiles(f *testing.F) {
	names := []string{"00000000000000000001-0011223344556677.json", "request", "pause", "resume", "status", ".pause", ".taken", ".tmp-0011223344556677", "Request", "a b\n"}
	for i, s := range fuzzContents {
		f.Add(names[i%len(names)], []byte(s), uint8(0), false)
	}
	for _, c := range []struct{ name, content string }{{names[0], fuzzApproval}, {"request", fuzzCheck}, {"pause", fuzzPause}, {".pause", fuzzPause}, {"resume", fuzzResume}, {names[0], ReceiptSent}} {
		for kind := range plantKinds {
			f.Add(c.name, []byte(c.content), uint8(kind), false)
		}
		f.Add(c.name, []byte(c.content), uint8(plantFile), true)
	}
	// The command of another file.
	for _, c := range [][2]string{{"request", fuzzPause}, {"pause", fuzzCheck}, {"status", fuzzResume}, {"resume", fuzzCheck}} {
		f.Add(c[0], []byte(c[1]), uint8(plantFile), false)
	}
	// A decision at the limit of its size, and one over it: spaces after it
	// do not change what it says.
	f.Add(names[0], []byte(fuzzApproval+strings.Repeat(" ", MaxApproval-len(fuzzApproval))), uint8(0), false)
	f.Add(names[0], []byte(fuzzApproval+strings.Repeat(" ", MaxApproval-len(fuzzApproval)+1)), uint8(0), false)
	f.Fuzz(func(t *testing.T, name string, content []byte, kind uint8, other bool) {
		if name == "" || name == "." || name == ".." || len(name) > 200 || strings.ContainsAny(name, "/\x00") {
			return // no name of a file
		}
		k := int(kind) % plantKinds
		file := name // as the file system of macOS opens it: in any letter case
		if runtime.GOOS == "darwin" {
			file = strings.ToLower(name)
		}
		base := testgit.PrivateDir(t)
		d := Dirs{Base: filepath.Join(base, "spool"), Name: "x"}
		uid := os.Geteuid()
		if err := d.Ensure(uint32(uid), Owners{ListenerUID: uid, ListenerGID: os.Getegid()}); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(base, "outside")
		if err := os.WriteFile(outside, content, 0o600); err != nil {
			t.Fatal(err)
		}
		// put plants the thing again, and says whether the file system takes
		// the name. An old file, so that root also looks at a temporary one.
		old := time.Now().Add(-time.Hour)
		put := func(dir string) bool {
			if err := plant(dir, name, outside, content, k); err != nil {
				return false
			}
			if k != plantLink {
				_ = os.Chtimes(filepath.Join(dir, name), old, old)
			}
			return true
		}
		listener := uid
		if other {
			listener++ // the files are of another user
		}
		good := func(what string, max int) {
			t.Helper()
			if k != plantFile || other || len(content) > max {
				t.Errorf("root took a %s from a file of kind %d, another user: %v, %d bytes", what, k, other, len(content))
			}
		}
		// empty checks that nothing is left that would start root again.
		empty := func(dir string) {
			t.Helper()
			ents, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range ents {
				if !strings.HasPrefix(e.Name(), ".") {
					t.Errorf("%q is still in %s", e.Name(), filepath.Base(dir))
				}
			}
		}
		allow := func(command, approver string) string {
			if approver == "111" {
				return ""
			}
			return "not an approver"
		}

		if !put(d.Inbox()) {
			return
		}
		es, err := d.TakeApprovals(listener, 0)
		if err != nil {
			t.Fatalf("the inbox: %v", err)
		}
		for _, e := range es {
			if e.Name != name || strings.HasPrefix(name, ".") {
				t.Errorf("root read %q as a decision", e.Name)
			}
			if e.Err == nil {
				good("decision", 4096)
			}
		}
		empty(d.Inbox())

		// The request files. The only ones that count have the fixed name and
		// the exact content, from an approver that root accepts.
		want := map[string]string{"request": "check", "status": "status", "pause": "pause", "resume": "resume", "ask-again": "ask_again", "doctor": "doctor", "reapply": "reapply"}
		exact := func(command string) {
			t.Helper()
			if s := string(content); command == "" || !strings.HasPrefix(s, `{"command":"`+command+`","approvers":["`) || !strings.Contains(s, `"111"`) {
				t.Errorf("the file %q with %q counts as a request", name, s)
			}
		}
		put(d.CheckDir())
		r, _, err := d.TakeRequests(listener, allow)
		if err != nil {
			t.Fatalf("the requests: %v", err)
		}
		if r.Any() {
			good("request", 32<<10)
			exact(want[file])
			if one := (Requests{Check: 1}); file == "request" && r != one {
				t.Errorf("a check request gave %+v", r)
			}
		}
		empty(d.CheckDir())
		// A /resume from before a pause never lifts it.
		put(d.CheckDir())
		if r, _, err := d.TakeOthers(listener, allow, old); err != nil || r.Resume != 0 || r.Pause != 0 {
			t.Errorf("with a pause of the same time: %+v, %v", r, err)
		}
		waits, err := d.PauseWaits(listener, allow)
		if err != nil {
			t.Fatal(err)
		}
		pause, _, err := d.TakePause(listener, allow)
		if err != nil {
			t.Fatal(err)
		}
		if pause != waits {
			t.Errorf("a /pause waits: %v, but root took one: %v", waits, pause)
		}
		if pause {
			good("pause", 32<<10)
			exact("pause")
			if file != "pause" && file != ".pause" {
				t.Errorf("the file %q pauses", name)
			}
			if !d.HoldsPause() {
				t.Error("the pause is gone before it is done")
			}
		}
		if err := d.PauseDone(); err != nil || d.HoldsPause() {
			t.Errorf("the pause stays: %v", err)
		}
		empty(d.CheckDir())

		put(d.Receipts())
		sent, _, err := d.TakeReceipts(listener)
		if err != nil {
			t.Fatalf("the receipts: %v", err)
		}
		for n, ok := range sent {
			good("receipt", 16)
			if s := string(content); n != name || (s != "sent\n" && s != "failed\n") || ok != (s == "sent\n") {
				t.Errorf("the file %q with %q gave the receipt %q: %v", name, s, n, ok)
			}
		}
		if k != plantDir {
			empty(d.Receipts())
		}

		if b, err := os.ReadFile(outside); err != nil || string(b) != string(content) {
			t.Errorf("the file outside of the spool changed: %v", err)
		}
	})
}
