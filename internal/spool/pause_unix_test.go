//go:build unix

package spool

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func (d Dirs) mustTakePause(t *testing.T, allow Allow, want bool, wantBad int) {
	t.Helper()
	got, bad, err := d.TakePause(os.Geteuid(), allow)
	if err != nil || got != want || len(bad) != wantBad {
		t.Fatalf("taken %v, want %v; bad %v, want %d; err %v", got, want, bad, wantBad, err)
	}
}

func refuseAll(string, string) string { return "not an approver of this instance" }

// TestTakePauseStaysUntilDone: a stop of root after the take loses nothing.
func TestTakePauseStaysUntilDone(t *testing.T) {
	d := dirs(t)
	d.mustTakePause(t, allowAll, false, 0)
	if err := d.WriteRequest(RequestPause, "111"); err != nil {
		t.Fatal(err)
	}
	for range 3 { // the first take, and two runs after a stop
		d.mustTakePause(t, allowAll, true, 0)
		if d.Pending(RequestPause) || d.HasCheck() || !d.HoldsPause() {
			t.Fatal("root took it: no new request, and it is held")
		}
	}
	// A new one says nothing more. It goes too: a file that stays starts the
	// run again and again.
	if err := d.WriteRequest(RequestPause, "111"); err != nil {
		t.Fatal(err)
	}
	d.mustTakePause(t, allowAll, true, 0)
	if d.Pending(RequestPause) || !d.HoldsPause() {
		t.Fatal("the new /pause must go, and the first one must be held")
	}
	// One that comes after the take is not of this run.
	if err := d.WriteRequest(RequestPause, "111"); err != nil {
		t.Fatal(err)
	}
	if err := d.PauseDone(); err != nil || d.HoldsPause() || !d.Pending(RequestPause) {
		t.Fatalf("only the one that is done must go: %v", err)
	}
	d.mustTakePause(t, allowAll, true, 0)
	if err := d.PauseDone(); err != nil {
		t.Fatal(err)
	}
	d.mustTakePause(t, allowAll, false, 0)
	if err := d.PauseDone(); err != nil { // nothing is held
		t.Fatal(err)
	}
}

// TestTakePauseBadFiles: what is no request of an approver is removed, also
// under the name that only root uses, and never hides a good /pause.
func TestTakePauseBadFiles(t *testing.T) {
	good := `{"command":"pause","approvers":["111"]}` + "\n"
	for _, c := range []struct {
		name  string
		plant func(t *testing.T, path string)
	}{
		{"another command", func(t *testing.T, p string) { putAt(t, p, `{"command":"resume","approvers":["111"]}`+"\n") }},
		{"junk", func(t *testing.T, p string) { putAt(t, p, "junk") }},
		{"a folder", func(t *testing.T, p string) {
			if err := os.MkdirAll(filepath.Join(p, "x"), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{"a link", func(t *testing.T, p string) {
			target := filepath.Join(t.TempDir(), "pause")
			putAt(t, target, good)
			if err := os.Symlink(target, p); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := dirs(t)
			c.plant(t, filepath.Join(d.CheckDir(), RequestPause))
			d.mustTakePause(t, allowAll, false, 1)
			c.plant(t, filepath.Join(d.CheckDir(), heldPause))
			if err := d.WriteRequest(RequestPause, "111"); err != nil {
				t.Fatal(err)
			}
			d.mustTakePause(t, allowAll, true, 1)
			if err := d.PauseDone(); err != nil {
				t.Fatal(err)
			}
			if left, _ := os.ReadDir(d.CheckDir()); len(left) != 0 {
				t.Fatalf("left: %v", left)
			}
		})
	}
	t.Run("an approver whom root refuses", func(t *testing.T) {
		d := dirs(t)
		if err := d.WriteRequest(RequestPause, "333"); err != nil {
			t.Fatal(err)
		}
		d.mustTakePause(t, refuseAll, false, 1)
		if d.HoldsPause() || d.Pending(RequestPause) {
			t.Fatal("a refused request must be removed")
		}
		// Also when a run took it and stopped, and the rights changed since.
		putAt(t, filepath.Join(d.CheckDir(), heldPause), good)
		d.mustTakePause(t, refuseAll, false, 1)
		d.mustTakePause(t, nil, false, 0)
		if d.HoldsPause() {
			t.Fatal("a refused request must be removed")
		}
	})
}

func putAt(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestTakeOthersLeavesPause: only TakePause takes a /pause.
func TestTakeOthersLeavesPause(t *testing.T) {
	d := dirs(t)
	for _, k := range []string{RequestPause, RequestResume, RequestStatus} {
		if err := d.WriteRequest(k, "111"); err != nil {
			t.Fatal(err)
		}
	}
	r, bad, err := d.TakeOthers(os.Geteuid(), allowAll, time.Time{})
	if err != nil || len(bad) != 0 || r != (Requests{Resume: 1, Status: 1}) || !d.Pending(RequestPause) {
		t.Fatalf("%+v %v %v, /pause waits: %v", r, bad, err, d.Pending(RequestPause))
	}
}

// TestResumeMustBeNewerThanThePause: only a /resume looks at the time.
func TestResumeMustBeNewerThanThePause(t *testing.T) {
	d := dirs(t)
	at := filepath.Join(d.CheckDir(), RequestResume)
	for _, c := range []struct {
		name string
		diff time.Duration
		want int
	}{{"older", -time.Millisecond, 0}, {"the same time", 0, 0}, {"newer", time.Millisecond, 1}} {
		t.Run(c.name, func(t *testing.T) {
			for _, k := range []string{RequestResume, RequestStatus} {
				if err := d.WriteRequest(k, "111"); err != nil {
					t.Fatal(err)
				}
			}
			fi, err := os.Stat(at)
			if err != nil {
				t.Fatal(err)
			}
			r, bad, err := d.TakeOthers(os.Geteuid(), allowAll, fi.ModTime().Add(-c.diff))
			if err != nil || r != (Requests{Resume: c.want, Status: 1}) || len(bad) != 1-c.want {
				t.Fatalf("%+v %v %v", r, bad, err)
			}
			if d.HasCheck() {
				t.Fatal("a /resume that does nothing must go")
			}
		})
	}
}

// TestSameSenderAgain: a request that waits says all already. A new file could
// only come after root took the first, as a second command. Only a /resume of the
// same person alone is written again: the new one can be newer than a pause.
func TestSameSenderAgain(t *testing.T) {
	for _, kind := range []string{RequestStatus, RequestPause, RequestResume} {
		t.Run(kind, func(t *testing.T) {
			d := dirs(t)
			at := filepath.Join(d.CheckDir(), kind)
			old := time.Now().Add(-time.Minute)
			write := func(from string, newTime bool, want ...string) {
				t.Helper()
				if err := os.Chtimes(at, old, old); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if err := d.WriteRequest(kind, from); err != nil {
					t.Fatal(err)
				}
				fi, err := os.Stat(at)
				if err != nil {
					t.Fatal(err)
				}
				b, err := os.ReadFile(at)
				if err != nil {
					t.Fatal(err)
				}
				if c, err := ParseCommand(b); err != nil || !slices.Equal(c.Approvers, want) {
					t.Fatalf("after %s: %s %v, want %v", from, b, err, want)
				}
				if fi.ModTime().After(old) != newTime {
					t.Fatalf("after %s: the time is %s", from, fi.ModTime())
				}
			}
			resume := kind == RequestResume
			write("111", true, "111")
			write("111", resume, "111")
			write("333", !resume, "111", "333") // a /resume keeps the time of the first one
			write("111", false, "111", "333")
		})
	}
}

// TestAddedSenderBringsNoOldResumeBack: 111 sends /resume and then /pause. While
// root takes them, 333, whom root refuses, sends /resume. The file of 333 can hold
// 111 once more, and this old /resume must not count.
func TestAddedSenderBringsNoOldResumeBack(t *testing.T) {
	only111 := func(_, a string) string {
		if a != "111" {
			return "not an approver of this instance"
		}
		return ""
	}
	d := dirs(t)
	again := 0
	for i := range 120 {
		for _, k := range []string{RequestResume, RequestPause} {
			if err := d.WriteRequest(k, "111"); err != nil {
				t.Fatal(err)
			}
		}
		done := make(chan error, 1)
		go func() { done <- d.WriteRequest(RequestResume, "333") }()
		time.Sleep(time.Duration(i%40) * 5 * time.Microsecond) // each moment of the write
		if ok, _, err := d.TakePause(os.Geteuid(), only111); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		if _, _, err := d.TakeOthers(os.Geteuid(), only111, time.Time{}); err != nil {
			t.Fatal(err)
		}
		paused := time.Now() // root pauses
		if err := d.PauseDone(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(filepath.Join(d.CheckDir(), RequestResume)); err == nil && strings.Contains(string(b), `"111"`) {
			again++
		}
		if r, _, err := d.TakeOthers(os.Geteuid(), only111, paused); err != nil || r.Resume != 0 {
			t.Fatalf("try %d: the old /resume counts: %+v %v", i, r, err)
		}
	}
	t.Logf("the old /resume was in the new file %d times", again)

	// The same with no luck: 333 is added after the pause.
	if err := d.WriteRequest(RequestResume, "111"); err != nil {
		t.Fatal(err)
	}
	paused := time.Now()
	if err := d.WriteRequest(RequestResume, "333"); err != nil {
		t.Fatal(err)
	}
	if r, _, err := d.TakeOthers(os.Geteuid(), only111, paused); err != nil || r.Resume != 0 {
		t.Fatalf("the old /resume counts: %+v %v", r, err)
	}
}

// TestAPauseThatCannotBeTakenIsAnError: root must not go on, and maybe act on a
// /resume.
func TestAPauseThatCannotBeTakenIsAnError(t *testing.T) {
	d := dirs(t)
	take := func(want bool, wantErr string) {
		t.Helper()
		got, _, err := d.TakePause(os.Geteuid(), allowAll)
		if got != want || (err == nil) != (wantErr == "") || (err != nil && (!strings.Contains(err.Error(), wantErr) || !strings.Contains(err.Error(), "Fix: "))) {
			t.Fatalf("%v %v", got, err)
		}
	}
	fails := func(e error) {
		old := readRequestFile
		t.Cleanup(func() { readRequestFile = old })
		readRequestFile = func(*os.Root, string, int64, int) ([]byte, time.Time, error) {
			return nil, time.Time{}, &os.PathError{Op: "read", Path: "pause", Err: e}
		}
	}
	good := readRequestFile
	for _, e := range []error{syscall.EIO, syscall.EMFILE, syscall.ENFILE, syscall.ENOMEM} {
		if err := d.WriteRequest(RequestPause, "111"); err != nil {
			t.Fatal(err)
		}
		fails(e)
		take(false, "It stays for the next run") // the new file
		take(false, "It stays for the next run") // the held one
		if ok, err := d.PauseWaits(os.Geteuid(), allowAll); ok || err == nil {
			t.Fatalf("an apply must not go on: %v %v", ok, err)
		}
		// The listener must not write over it either: 333 can be refused.
		held := filepath.Join(d.CheckDir(), heldPause)
		if err := os.Rename(held, filepath.Join(d.CheckDir(), RequestPause)); err != nil {
			t.Fatal(err)
		}
		if err := d.WriteRequest(RequestPause, "333"); err == nil || !strings.Contains(err.Error(), "Fix: ") {
			t.Fatalf("the waiting /pause was replaced: %v", err)
		}
		readRequestFile = good
		take(true, "")
		if err := d.PauseDone(); err != nil {
			t.Fatal(err)
		}
	}
	if os.Geteuid() == 0 {
		t.Skip("root can rename in each folder")
	}
	if err := d.WriteRequest(RequestPause, "111"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(d.CheckDir(), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(d.CheckDir(), 0o700) })
	take(false, "take the request")
	if err := os.Chmod(d.CheckDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	take(true, "")
}

// TestResumeKeepsTheTimeItCame: a listener that is slow to write a /resume must not
// make it newer than a /pause that came in between.
func TestResumeKeepsTheTimeItCame(t *testing.T) {
	d := dirs(t)
	came := time.Now()
	paused := time.Now()
	if err := d.WriteRequestAt(RequestResume, "111", came); err != nil {
		t.Fatal(err)
	}
	if r, bad, err := d.TakeOthers(os.Geteuid(), allowAll, paused); err != nil || r.Resume != 0 || len(bad) != 1 {
		t.Fatalf("%+v %v %v", r, bad, err)
	}
}

// TestPauseWaits: only a valid /pause of an approver counts, and nothing is
// removed. A name alone is no /pause: the channel could stop each apply with it.
func TestPauseWaits(t *testing.T) {
	good := `{"command":"pause","approvers":["111"]}` + "\n"
	for _, name := range []string{RequestPause, heldPause} {
		for _, c := range []struct {
			what  string
			plant func(p string) error
			allow Allow
			want  bool
		}{
			{"nothing", func(string) error { return nil }, allowAll, false},
			{"a /pause", func(p string) error { return os.WriteFile(p, []byte(good), 0o600) }, allowAll, true},
			{"a refused one", func(p string) error { return os.WriteFile(p, []byte(good), 0o600) }, refuseAll, false},
			{"no approvers", func(p string) error { return os.WriteFile(p, []byte(good), 0o600) }, nil, false},
			{"an empty file", func(p string) error { return os.WriteFile(p, nil, 0o600) }, allowAll, false},
			{"a folder", func(p string) error { return os.Mkdir(p, 0o700) }, allowAll, false},
			{"a link", func(p string) error { return os.Symlink("/dev/zero", p) }, allowAll, false},
			{"a FIFO", func(p string) error { return syscall.Mkfifo(p, 0o600) }, allowAll, false},
		} {
			t.Run(name+" is "+c.what, func(t *testing.T) {
				d := dirs(t)
				if err := c.plant(filepath.Join(d.CheckDir(), name)); err != nil {
					t.Fatal(err)
				}
				before, _ := os.ReadDir(d.CheckDir())
				if ok, err := d.PauseWaits(os.Geteuid(), c.allow); err != nil || ok != c.want {
					t.Fatalf("%v %v", ok, err)
				}
				if after, _ := os.ReadDir(d.CheckDir()); len(after) != len(before) {
					t.Fatal("it must only look")
				}
			})
		}
	}
}

// TestDropTakesAHeldPause: nothing of a refused channel stays.
func TestDropTakesAHeldPause(t *testing.T) {
	d := dirs(t)
	if err := d.WriteRequest(RequestPause, "111"); err != nil {
		t.Fatal(err)
	}
	d.mustTakePause(t, allowAll, true, 0)
	if _, _, err := d.Drop(); err != nil || d.HoldsPause() {
		t.Fatalf("held %v, %v", d.HoldsPause(), err)
	}
}
