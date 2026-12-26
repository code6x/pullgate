package gate

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// hostHook is a fake host check of an instance: it records the state of
// the instance at each call and returns lines.
type hostHook struct {
	f      *fixture
	lines  string
	calls  int
	states []*state.State
	// shown counts the calls that mark the result as seen; onShown runs in
	// each.
	shown   int
	onShown func()
}

func (h *hostHook) run(context.Context, int) (string, func(context.Context)) {
	h.calls++
	h.states = append(h.states, h.f.state())
	return h.lines, func(context.Context) {
		h.shown++
		if h.onShown != nil {
			h.onShown()
		}
	}
}

func withHostHook(f *fixture, lines string) *hostHook {
	h := &hostHook{f: f, lines: lines}
	f.setup = func(e *Env) { e.HostCheck = h.run }
	f.load()
	if err := f.env.ensureSpools(); err != nil {
		f.t.Fatal(err)
	}
	return h
}

func replyWith(ms []spool.Message, s string) string {
	for _, m := range ms {
		if m.Kind == spool.KindReply && strings.Contains(m.Text, s) {
			return m.Text
		}
	}
	return ""
}

// TestHostCheckLinesInTheAppliedMessage: after an apply, the host check
// runs once, after the state is saved (it sees the new applied commit),
// and its lines are in the "Applied" message. Problems do not change the
// result: no rollback, no hold.
func TestHostCheckLinesInTheAppliedMessage(t *testing.T) {
	f := newFixture(t, `on_failure = "rollback"`, "")
	a := f.applyNew("one")
	h := withHostHook(f, "⚠ host check: PROBLEMS (2)\n<pre>disk /var 96% full</pre>")
	b := f.commit("two", "two", nil)
	f.run()
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r != Applied {
		t.Fatalf("apply: %s, want applied: the host check must not change the result", r)
	}
	if h.calls != 1 {
		t.Fatalf("the host check ran %d times, want 1", h.calls)
	}
	if st := h.states[0]; st.Applied != b || st.InProgress != nil {
		t.Fatalf("the host check ran before the state was saved: %+v", st)
	}
	text := replyWith(f.outbox(), "✅ Applied")
	if !strings.Contains(text, "PROBLEMS (2)") || !strings.Contains(text, "disk /var 96% full") {
		t.Fatalf("the Applied message has no host check lines:\n%s", text)
	}
	if st := f.state(); st.Applied != b || st.Held != "" || st.Broken != nil || f.env.Dir.Paused() {
		t.Fatalf("the host check changed the state: %+v", st)
	}
	_ = a
}

// TestHostCheckAfterRollbackAndHold: the host check also runs after a
// rollback and after a failed apply that is held, with its lines in those
// messages; the result stays the one of the apply.
func TestHostCheckAfterRollbackAndHold(t *testing.T) {
	for _, tc := range []struct {
		top  string
		want Result
		text string
	}{
		{`on_failure = "rollback"`, RolledBack, "Rolled back to"},
		{`on_failure = "pause"`, Held, "It is held"},
	} {
		t.Run(string(tc.want), func(t *testing.T) {
			f := newFixture(t, tc.top, "")
			a := f.applyNew("one")
			h := withHostHook(f, "host check: OK")
			f.commit("bad", "two", map[string]string{"fail-health": "1"})
			f.run()
			f.tap(f.ask().Code, "apply")
			if r := f.apply(); r != tc.want {
				t.Fatalf("apply: %s, want %s", r, tc.want)
			}
			if h.calls != 1 {
				t.Fatalf("the host check ran %d times, want 1 (after the rollback, not also before it)", h.calls)
			}
			text := replyWith(f.outbox(), tc.text)
			if !strings.HasSuffix(text, "\nhost check: OK") {
				t.Fatalf("no host check line in the message:\n%s", text)
			}
			if tc.want == RolledBack && (f.state().Applied != a || !strings.Contains(text, message.Short(a))) {
				t.Fatalf("rollback: %+v", f.state())
			}
		})
	}
}

// TestNoHostCheckNoLine: an empty result adds nothing; a nil hook (no
// [host_check]) changes no message.
func TestNoHostCheckNoLine(t *testing.T) {
	f := newFixture(t, ``, "")
	withHostHook(f, "")
	f.commit("one", "one", nil)
	f.run()
	f.tap(f.ask().Code, "apply")
	f.apply()
	if text := replyWith(f.outbox(), "✅ Applied"); strings.Contains(text, "host check") || text == "" {
		t.Fatalf("message %q", text)
	}
}

// TestHostCheckLinesKeepTheMessageInOneMessage: a long report and long
// host check lines would pass the limit of one Telegram message; then the
// message gets only the first line of the host check, with where to find
// the rest.
func TestHostCheckLinesKeepTheMessageInOneMessage(t *testing.T) {
	f := newFixture(t, ``, "")
	long := "⚠ host check failed (exit 2)\n<pre>" + strings.Repeat("x", message.OutputMax) + "</pre>"
	withHostHook(f, long)
	report := strings.Repeat("r", message.Limit-200)
	got, shown := f.env.withHost(context.Background(), report)
	if shown != nil {
		t.Fatal("cut lines count as seen")
	}
	if message.Len(f.env.head())+message.Len(got) > message.Limit+100 || !strings.HasSuffix(got, "\n⚠ host check failed (exit 2) (the lines: pullgate status --host)") {
		t.Fatalf("message of %d characters, end %q", message.Len(got), got[len(got)-80:])
	}
	short, _ := f.env.withHost(context.Background(), "✅ Applied")
	if short != "✅ Applied\n"+long {
		t.Fatalf("a short message must keep all lines: %q", short)
	}
}

// TestHostCheckSeenOnlyAfterTheOutbox: the result counts as seen after the
// message of the apply is in the outbox, and not when the outbox cannot be
// written: then the timer sends the result.
func TestHostCheckSeenOnlyAfterTheOutbox(t *testing.T) {
	f := newFixture(t, ``, "")
	h := withHostHook(f, "host check: OK")
	inOutbox := false
	h.onShown = func() { inOutbox = replyWith(f.outbox(), "host check: OK") != "" }
	f.env.replyHost(context.Background(), 1, "✅ Applied")
	if h.shown != 1 || !inOutbox {
		t.Fatalf("marked %d times, message in the outbox before that: %v", h.shown, inOutbox)
	}
	out := f.env.Spool.Outbox()
	if err := os.RemoveAll(out); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.env.replyHost(context.Background(), 1, "✅ Applied")
	if h.calls != 2 || h.shown != 1 {
		t.Fatalf("%d calls, marked %d times: a message that was not written counts as seen", h.calls, h.shown)
	}
}

// TestHostCheckSeenOnlyOnTheFirstChannel: the notices of the host check go
// only to the first channel, so the message of an instance that only the
// second channel serves does not count.
func TestHostCheckSeenOnlyOnTheFirstChannel(t *testing.T) {
	f := newFixture(t, ``, "")
	h := withHostHook(f, "⚠ host check: PROBLEMS (1)")
	twoChannels(f)
	if err := f.env.ensureSpools(); err != nil {
		t.Fatal(err)
	}
	f.env.replyHost(context.Background(), 1, "✅ Applied")
	if h.shown != 1 {
		t.Fatalf("both channels: marked %d times, want 1", h.shown)
	}
	f.env.Approval = config.NewApproval(config.LevelChat, []string{"telegram", "mail"}, map[string]map[string]string{
		"mail": {helperID: "helper"},
	})
	f.env.replyHost(context.Background(), 1, "✅ Applied")
	if ms := f.drain(f.second()); len(ms) == 0 {
		t.Fatal("the second channel got no message")
	}
	if h.calls != 2 || h.shown != 1 {
		t.Fatalf("%d calls, marked %d times: a message on the second channel only counts as seen", h.calls, h.shown)
	}
}

// TestHostCheckSeenWithPrivateChats: with private_chats = true each
// approver of the first channel gets the notices of the host check. The
// message of an instance goes only to its own approvers, so it counts only
// when these are all of them.
func TestHostCheckSeenWithPrivateChats(t *testing.T) {
	f := newFixture(t, ``, "")
	h := withHostHook(f, "⚠ host check: PROBLEMS (1)")
	l := &config.Listener{PrivateChats: true, Instances: []string{f.env.Cfg.Name}, Channels: []config.Channel{{Name: "telegram", Plugin: config.ChannelTelegram}},
		Approvers: []config.Approver{{Name: "owner", Channel: "telegram", ID: fixtureApprover}, {Name: "helper", Channel: "telegram", ID: helperID}}}
	if err := f.env.UseChannels(l); err != nil {
		t.Fatal(err)
	}
	for i, c := range []struct {
		ids  map[string]string
		want int
	}{
		{map[string]string{fixtureApprover: "owner"}, 0},
		{map[string]string{fixtureApprover: "owner", helperID: "helper"}, 1},
	} {
		f.env.Approval = config.NewApproval(config.LevelChat, []string{"telegram"}, map[string]map[string]string{"telegram": c.ids})
		f.env.replyHost(context.Background(), 1, "✅ Applied")
		if h.calls != i+1 || h.shown != c.want {
			t.Fatalf("approvers %v: %d calls, marked %d times, want %d", c.ids, h.calls, h.shown, c.want)
		}
	}
	// No listener reads the outbox of an instance that is not in the list.
	l.Instances = []string{"other"}
	if err := f.env.UseChannels(l); err != nil {
		t.Fatal(err)
	}
	f.env.replyHost(context.Background(), 1, "✅ Applied")
	if h.shown != 1 {
		t.Fatal("an instance that listener.toml does not list: its message counts as seen")
	}
	f.env.unserved = false
	// The approvers could not be loaded: then UseChannels never ran.
	f.env.Approval, f.env.privateFirst = nil, nil
	f.env.replyHost(context.Background(), 1, "✅ Applied")
	if h.shown != 1 {
		t.Fatal("with no approvers loaded, the message counts as seen by all")
	}
}
