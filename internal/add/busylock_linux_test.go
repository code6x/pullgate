package add

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// noLock runs n starts that do not get the lock of the updates, and returns
// the messages.
func (f *fix) noLock(n int) []spool.Message {
	f.t.Helper()
	f.a.UpdateWait = time.Millisecond
	for range n {
		if _, err := f.a.Run(context.Background()); err == nil {
			f.t.Fatal("a start with no lock is an error")
		}
	}
	return f.out()
}

// safe checks that a message names no path and no file of the host.
func safe(t *testing.T, m spool.Message, base string) {
	t.Helper()
	for _, s := range []string{base, "_update", ".toml", "journal", "/var/", "/etc/", "chmod"} {
		if strings.Contains(m.Text, s) {
			t.Errorf("%q is in the message: %s", s, m.Text)
		}
	}
}

// TestAddTellsABusyLockOnce: a tap waits, and no start gets the lock of the
// updates. The owner hears it once for the question, and the tap still counts
// later (code6x/pullgate#285).
func TestAddTellsABusyLockOnce(t *testing.T) {
	f := newFix(t)
	f.req(name+".toml", goodReq)
	q := f.ask()
	l := f.hold()
	if ms := f.noLock(2); len(ms) != 0 {
		t.Fatalf("nobody waits for an answer: %+v", ms)
	}
	f.tap(q.Code, "apply", owner)
	ms := f.noLock(3)
	if len(ms) != 1 || ms[0].Kind != spool.KindReply || ms[0].Question != q.Question || !has(ms[0], "Nothing was added.", "still runs", "pullgate doctor") {
		t.Fatalf("want one reply to the question: %+v", ms)
	}
	safe(t, ms[0], f.a.StateBase)
	// Another request is another matter: told once too.
	f.slash(owner)
	if ms := f.noLock(3); len(ms) != 1 || ms[0].Kind != spool.KindNotice || !has(ms[0], "Nothing was done.") {
		t.Fatalf("want one notice for /add: %+v", ms)
	}
	_ = l.Close()
	if res := f.run(); res != ResAdded || len(f.runs) != 1 {
		t.Fatalf("the tap was lost: %s", res)
	}
	f.out()
	f.hold()
	f.slash(owner)
	if ms := f.noLock(2); len(ms) != 1 {
		t.Fatalf("a new wait after a good start is told again, once: %+v", ms)
	}
}

// TestAddTellsNobodyWhoMayNotAdd: with no approver for /add, with a refused
// channel, and when the start was stopped, no message goes out.
func TestAddTellsNobodyWhoMayNotAdd(t *testing.T) {
	for what, do := range map[string]func(f *fix){
		"no listener.toml": func(f *fix) { f.a.Cfg = nil },
		"no approver with update": func(f *fix) {
			for i := range f.a.Cfg.Approvers {
				f.a.Cfg.Approvers[i].Update = false
			}
		},
		"a refused channel": func(f *fix) {
			f.a.BadChannels = func(*config.Listener) map[string]error {
				return map[string]error{"telegram": errors.New("refused")}
			}
		},
		"listener.toml went away while it waited": func(f *fix) {
			f.a.Reload = func() (*config.Listener, string) { return nil, "" }
		},
		"the record cannot be written": func(f *fix) {
			if err := os.Mkdir(filepath.Join(f.a.Dir(), "lock-told.json"), 0o700); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(what, func(t *testing.T) {
			f := newFix(t)
			f.hold()
			f.slash(owner)
			do(f)
			if ms := f.noLock(2); len(ms) != 0 {
				t.Fatalf("got %+v", ms)
			}
			if !f.sp.HasCheck() {
				t.Fatal("the request was taken")
			}
		})
	}
	f := newFix(t)
	f.hold()
	f.slash(owner)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := f.a.Run(ctx); !errors.Is(err, context.DeadlineExceeded) || len(f.out()) != 0 {
		t.Fatalf("a stopped start tells nothing: %v", err)
	}
}

// TestAddTellsTheApproversOfNow: the owner moved the right to add to the
// helper while the start waited. The message goes out by the new config. And
// when no channel takes it, a later start sends it.
func TestAddTellsTheApproversOfNow(t *testing.T) {
	f := newFix(t)
	f.hold()
	f.slash(owner)
	next := withUpdate(f.a.Cfg)
	for i := range f.a.Cfg.Approvers {
		f.a.Cfg.Approvers[i].Update = false
	}
	f.a.Reload = func() (*config.Listener, string) { return next, config.LevelChat }
	good := f.a.Channels[0].Owners
	f.a.Channels[0].Owners.ListenerGID = -2 // no file can get this group
	if ms := f.noLock(1); len(ms) != 0 {
		// This user (root) can give a file to any group: it is sent already.
		if ms = append(ms, f.noLock(2)...); len(ms) != 1 {
			t.Fatalf("want one message: %+v", ms)
		}
		return
	}
	f.a.Channels[0].Owners = good
	if ms := f.noLock(3); len(ms) != 1 {
		t.Fatalf("want one message: %+v", ms)
	}
}

// TestAddTellsACutOffChange: also when the lock is free, but a config change
// was cut off, or the folder of the lock is not safe.
func TestAddTellsACutOffChange(t *testing.T) {
	for what, do := range map[string]func(f *fix){
		"a config change was cut off": func(f *fix) {
			p := state.ConfigJournalFile(f.a.StateBase)
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				f.t.Fatal(err)
			}
			f.write(p, `{"instance": "host-config"}`)
		},
		"a folder that others can write": func(f *fix) {
			d := filepath.Join(f.a.StateBase, state.UpdateLock)
			if err := errors.Join(os.MkdirAll(d, 0o700), os.Chmod(d, 0o777)); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(what, func(t *testing.T) {
			f := newFix(t)
			do(f)
			f.slash(owner)
			ms := f.noLock(3)
			if len(ms) != 1 || !has(ms[0], "Nothing was done.", "cut off") {
				t.Fatalf("got %+v", ms)
			}
			safe(t, ms[0], f.a.StateBase)
			if strings.Contains(ms[0].Text, "host-config") {
				t.Errorf("the name of the config instance is in the message: %s", ms[0].Text)
			}
		})
	}
}
