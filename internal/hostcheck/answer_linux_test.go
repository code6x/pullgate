package hostcheck

import (
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/state"
)

const askerID = "111"

// answerFx is a host whose first channel has one approver, askerID.
func answerFx(t *testing.T, hc string) *fx {
	t.Helper()
	f := newFx(t, hc)
	f.r.Approver = func(id string) (string, bool) { return "owner", id == askerID }
	return f
}

// ask writes the request of /host as the listener does, and runs root.
func (f *fx) ask(id string) Result {
	f.t.Helper()
	if err := f.r.Spool.WriteCheck(id); err != nil {
		f.t.Fatal(err)
	}
	return f.answer()
}

func (f *fx) answer() Result {
	f.t.Helper()
	res, err := f.r.Answer()
	if err != nil {
		f.t.Fatal(err)
	}
	if f.r.Spool.HasCheck() {
		f.t.Fatal("a request is left: the path unit would start again and again")
	}
	return res
}

// TestAnswer: /host answers with what pullgate status --host prints: the
// result, its time, what started it, and the heartbeat. It runs no check.
func TestAnswer(t *testing.T) {
	f := answerFx(t, "")
	f.set(1, "disk /var is 96% full <b>\n")
	f.run()
	f.notices()
	if res := f.ask(askerID); res != Answered {
		t.Fatalf("answer: %s", res)
	}
	n := f.notices()
	if len(n) != 1 {
		t.Fatalf("answers %q", n)
	}
	for _, want := range []string{
		"pullgate on <b>example-host</b>",
		"host check: PROBLEMS (1) since 2026-12-10 12:00 UTC (last run 2026-12-10 12:00 UTC, first)",
		"<pre>disk /var is 96% full &lt;b&gt;</pre>",
		"timer: every 1h", "heartbeat: not set",
	} {
		if !strings.Contains(n[0], want) {
			t.Errorf("no %q in the answer:\n%s", want, n[0])
		}
	}
	if f.runs() != 1 {
		t.Fatalf("%d runs of the check: /host must not run it", f.runs())
	}
	if rec := f.rec(); len(rec.Notices) != 1 {
		t.Fatalf("an answer counts as a notice: %+v", rec)
	}
}

// TestAnswerWithoutAResult: before the first run, and with no
// [host_check], the answer says so.
func TestAnswerWithoutAResult(t *testing.T) {
	f := answerFx(t, "")
	f.ask(askerID)
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "host check: not run yet") {
		t.Fatalf("answers %q", n)
	}
	f.set(1, "a problem\n")
	f.run()
	f.notices()
	f.r.Cfg = nil
	f.now = f.now.Add(AnswerGap)
	f.ask(askerID)
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "[host_check] is not set in listener.toml") || strings.Contains(n[0], "more") {
		t.Fatalf("answers %q", n)
	}
}

// TestAnswerHasNoHeartbeatURL: with both URL files set, and after each
// kind of ping, neither the answer nor the log of the answer holds a URL
// or its host name.
func TestAnswerHasNoHeartbeatURL(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		prep       func(f *fx, b *fakeBeat)
	}{
		{"ok", "heartbeat: ping sent", func(*fx, *fakeBeat) {}},
		{"fail ping", "heartbeat: fail ping sent", func(f *fx, _ *fakeBeat) { f.set(1, "a problem\n") }},
		{"failed", "heartbeat: the last ping failed", func(_ *fx, b *fakeBeat) { b.down = true }},
		{"bad file", "heartbeat: a URL file did not pass its check", func(f *fx, _ *fakeBeat) {
			if err := os.Chmod(f.r.Cfg.HeartbeatURLFile, 0o644); err != nil {
				f.t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := answerFx(t, "")
			b := withBeat(t, f, true)
			tc.prep(f, b)
			f.run()
			f.notices()
			f.logs.b.Reset()
			f.ask(askerID)
			n := f.notices()
			if len(n) != 1 || !strings.Contains(n[0], tc.want) {
				t.Fatalf("answers %q", n)
			}
			for what, s := range map[string]string{"the answer": n[0], "the log": f.logs.String()} {
				noSecret(t, what, s)
				if strings.Contains(s, "monitor.example.invalid") || strings.Contains(s, "https://") {
					t.Fatalf("%s holds the address of the heartbeat:\n%s", what, s)
				}
			}
		})
	}
}

// TestAnswerLimits: root answers at most once a minute; the requests in
// between are taken and dropped.
func TestAnswerLimits(t *testing.T) {
	f := answerFx(t, "")
	f.ask(askerID)
	f.now = f.now.Add(AnswerGap - time.Second)
	if res := f.ask(askerID); res != Limited {
		t.Fatalf("answer: %s", res)
	}
	if n := f.notices(); len(n) != 1 {
		t.Fatalf("%d answers in a minute, want 1", len(n))
	}
	f.now = f.now.Add(2 * time.Second)
	if res := f.ask(askerID); res != Answered {
		t.Fatalf("answer after a minute: %s", res)
	}
	// The time of the answer cannot be written: then no answer, as the
	// limit could not hold.
	p := filepath.Join(f.r.Dir().Path, answerFile)
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(p, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.notices()
	if err := f.r.Spool.WriteCheck(askerID); err != nil {
		t.Fatal(err)
	}
	if res, err := f.r.Answer(); err == nil {
		t.Fatalf("answer with no limit: %s", res)
	}
	if n := f.notices(); len(n) != 0 {
		t.Fatalf("answers %q", n)
	}
}

// TestAnswerRefusesOtherRequests: what a stolen token or a listener that
// was taken over can write. Only the fixed command of an approver of the
// first channel gets an answer; every other file is removed. Nothing runs
// the check or changes its record.
func TestAnswerRefusesOtherRequests(t *testing.T) {
	f := answerFx(t, "")
	f.run()
	before, err := os.ReadFile(f.r.Dir().HostCheckFile())
	if err != nil {
		t.Fatal(err)
	}
	for name, file := range map[string][2]string{
		"a stranger":           {"request", `{"command":"host","approvers":["999"]}`},
		"no approver":          {"request", `{"command":"host","approvers":[]}`},
		"another command":      {"request", `{"command":"reboot","approvers":["111"]}`},
		"the check command":    {"request", `{"command":"check","approvers":["111"]}`},
		"more than a command":  {"request", `{"command":"host","approvers":["111"],"args":["--prepare"]}`},
		"not JSON":             {"request", `host`},
		"a status request":     {"status", `{"command":"status","approvers":["111"]}`},
		"a pause request":      {"pause", `{"command":"pause","approvers":["111"]}`},
		"a file of its choice": {"answer", `{"command":"host","approvers":["111"]}`},
	} {
		if err := os.WriteFile(filepath.Join(f.r.Spool.CheckDir(), file[0]), []byte(file[1]+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if res := f.answer(); res != NoRequest {
			t.Errorf("%s: %s, want no answer", name, res)
		}
	}
	// A symlink to a file that root can read is not followed.
	target := filepath.Join(f.base, "etc", "target")
	if err := os.WriteFile(target, []byte(`{"command":"host","approvers":["111"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(f.r.Spool.CheckDir(), "request")); err != nil {
		t.Fatal(err)
	}
	if res := f.answer(); res != NoRequest {
		t.Errorf("a symlink: %s", res)
	}
	f.r.Approver = nil
	if res := f.ask(askerID); res != NoRequest {
		t.Errorf("with no approvers loaded: %s", res)
	}
	if n := f.notices(); len(n) != 0 {
		t.Errorf("answers %q", n)
	}
	after, err := os.ReadFile(f.r.Dir().HostCheckFile())
	if err != nil || string(after) != string(before) || f.runs() != 1 {
		t.Errorf("the record changed, or the check ran (%d runs): %v", f.runs(), err)
	}
}

// TestAnswerFitsInOneMessage: a record with the most and the longest lines.
func TestAnswerFitsInOneMessage(t *testing.T) {
	f := answerFx(t, "")
	var b strings.Builder
	for i := range 30 {
		fmt.Fprintf(&b, "%02d %s\n", i, strings.Repeat("<", 400))
	}
	f.set(1, b.String())
	f.run()
	f.notices()
	f.ask(askerID)
	n := f.notices()
	if len(n) != 1 || message.Len(n[0]) > message.Limit || !strings.Contains(n[0], "and 26 more") || !strings.Contains(n[0], "timer: every 1h") {
		t.Fatalf("answer of %d characters, limit %d", message.Len(n[0]), message.Limit)
	}
}

// TestAnswerWithABrokenRecord: the answer says so, with no content of it.
func TestAnswerWithABrokenRecord(t *testing.T) {
	f := answerFx(t, "")
	if err := os.WriteFile(f.r.Dir().HostCheckFile(), []byte("EXAMPLE"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.ask(askerID)
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "cannot be read") || strings.Contains(n[0], "EXAMPLE") {
		t.Fatalf("answers %q", n)
	}
}

// TestAnswerDuringARun: a run that has no result yet shows no lines of the
// run before it: the owner would take them for the state of now.
func TestAnswerDuringARun(t *testing.T) {
	f := answerFx(t, "")
	rec := &state.HostCheck{Result: state.HostStarted, RunAt: f.now, Trigger: TriggerTimer, Problems: 30, Text: "an old problem"}
	for _, got := range []string{f.r.answerText(rec), Status(f.r.Cfg, rec)} {
		if !strings.Contains(got, "has no result yet") || strings.Contains(got, "an old problem") || strings.Contains(got, "more") {
			t.Errorf("text %q", got)
		}
	}
}

// TestStatusAndAnswerSayTheSame: every line of pullgate status --host is in
// the answer.
func TestStatusAndAnswerSayTheSame(t *testing.T) {
	f := answerFx(t, "")
	for _, rec := range []*state.HostCheck{
		{},
		{Result: state.HostOK, RunAt: f.now, Trigger: "apply config-repo"},
		{Result: state.HostFailed, RunAt: f.now, Since: f.now, Exit: 3, Text: "a\nb"},
		{Result: state.HostStarted, RunAt: f.now, Trigger: TriggerBoot},
	} {
		got := html.UnescapeString(f.r.answerText(rec))
		for l := range strings.SplitSeq(strings.TrimSpace(Status(f.r.Cfg, rec)), "\n") {
			l = strings.TrimSpace(l)
			if !strings.Contains(got, l) {
				t.Errorf("no %q in %q", l, got)
			}
		}
	}
}

// TestRefusedFirstChannel: when the plugin of the first channel is
// refused, nobody can approve: the watcher gets no OK, and the channel
// gets no notice and no answer. Its request is removed. The notice goes
// out when the plugin is good again.
func TestRefusedFirstChannel(t *testing.T) {
	f := answerFx(t, "")
	b := withBeat(t, f, true)
	f.run()
	if got := b.paths(); len(got) != 1 || got[0] != "GET /ping/EXAMPLE" {
		t.Fatalf("a good channel: requests %q", got)
	}
	f.r.Refused = errors.New("its plugin is not good. Fix: repair the catalog")
	f.later()
	f.set(1, "disk /var is 96% full\n")
	f.run()
	if n := f.notices(); len(n) != 0 {
		t.Fatalf("a refused channel got a notice: %q", n)
	}
	if err := f.r.Spool.WriteCheck(askerID); err != nil {
		t.Fatal(err)
	}
	if res, err := f.r.Answer(); err == nil || res != NoRequest || f.r.Spool.HasCheck() || len(f.notices()) != 0 {
		t.Fatalf("the request must go with no answer: %s %v", res, err)
	}
	if alive, why := f.r.listenerAlive(t.Context()); alive || !strings.Contains(why, "nobody can approve") {
		t.Fatalf("alive %v: %s", alive, why)
	}
	f.r.Refused = nil
	f.later()
	f.run()
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "96%") {
		t.Fatalf("the notice must come when the plugin is good again: %q", n)
	}
}
