package reboot

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
)

// noLock runs n starts that do not get the lock of the updates, and returns
// the messages.
func (f *fix) noLock(n int) []spool.Message {
	f.t.Helper()
	f.r.LockWait = time.Millisecond
	for range n {
		if _, err := f.r.Run(context.Background()); err == nil {
			f.t.Fatal("a start with no lock is an error")
		}
	}
	return f.out()
}

// TestRebootTellsABusyLockOnce: a request and then a tap wait, and no start
// gets the lock of the updates. The owner hears it once for each, and nothing
// is rebooted (code6x/pullgate#285).
func TestRebootTellsABusyLockOnce(t *testing.T) {
	f := newFix(t)
	l := f.hold()
	if ms := f.noLock(2); len(ms) != 0 {
		t.Fatalf("nobody waits for an answer: %+v", ms)
	}
	f.request(owner)
	ms := f.noLock(3)
	if len(ms) != 1 || ms[0].Kind != spool.KindNotice || !has(ms[0], "Nothing was done, and the host was not rebooted.", "still runs", "pullgate doctor") {
		t.Fatalf("want one notice for /reboot: %+v", ms)
	}
	for _, s := range []string{f.dir, "_update", "/var/", "/etc/", ".toml"} {
		if strings.Contains(ms[0].Text, s) {
			t.Errorf("%q is in the message: %s", s, ms[0].Text)
		}
	}
	_ = l.Close()
	f.r.LockWait = 300 * time.Millisecond
	q := f.ask(owner)
	l = f.hold()
	f.tap(q.Code, "apply", owner)
	if ms := f.noLock(3); len(ms) != 1 || ms[0].Kind != spool.KindReply || ms[0].Question != q.Question {
		t.Fatalf("want one reply to the question: %+v", ms)
	}
	if len(f.commands()) != 0 {
		t.Fatal("rebooted with no lock")
	}
	_ = l.Close()
}

// TestRebootTellsNobodyWhoMayNotReboot: no approver for /reboot, or a refused
// channel: no message goes out, and the request stays.
func TestRebootTellsNobodyWhoMayNotReboot(t *testing.T) {
	for what, do := range map[string]func(f *fix){
		"no listener.toml": func(f *fix) { f.r.Cfg = nil },
		"no approver with reboot": func(f *fix) {
			for i := range f.r.Cfg.Approvers {
				f.r.Cfg.Approvers[i].Reboot = false
			}
		},
		"a refused channel": func(f *fix) {
			f.r.BadChannels = func(*config.Listener) map[string]error {
				return map[string]error{"telegram": errors.New("refused")}
			}
		},
	} {
		t.Run(what, func(t *testing.T) {
			f := newFix(t)
			f.hold()
			f.request(owner)
			do(f)
			if ms := f.noLock(2); len(ms) != 0 || !f.sp.HasCheck() {
				t.Fatalf("got %+v, the request is there: %v", ms, f.sp.HasCheck())
			}
		})
	}
}
