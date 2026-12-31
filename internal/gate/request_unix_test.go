//go:build unix

package gate

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

func (f *fixture) requestKind(kind string) {
	f.t.Helper()
	if err := f.env.Spool.Ensure(f.env.UID, f.env.Owners); err != nil {
		f.t.Fatal(err)
	}
	if err := f.env.Spool.WriteRequest(kind, fixtureApprover); err != nil {
		f.t.Fatal(err)
	}
}

func TestStatusRequest(t *testing.T) {
	f := newFixture(t, ``, "")
	a := f.applyNew("one")
	f.commit("second", "two", nil)
	f.requestKind(spool.RequestStatus)
	// /status never skips the normal run: a stream of them cannot stop
	// fetches.
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	ms := f.outbox()
	if len(ms) != 2 || ms[0].Kind != spool.KindNotice || !strings.Contains(ms[0].Text, "applied:") ||
		!strings.Contains(ms[0].Text, a) || !strings.Contains(ms[0].Text, "paused:      no") || ms[1].Kind != spool.KindAsk {
		t.Fatalf("status notice, then the question: %+v", ms)
	}
	// A second one within a minute is dropped.
	f.requestKind(spool.RequestStatus)
	f.run()
	if len(f.outbox()) != 0 {
		t.Fatal("a second /status within a minute must get no answer")
	}
	// It works while paused, and shows why.
	f.now = f.now.Add(2 * time.Minute)
	if err := f.env.Dir.Pause("paused by the owner"); err != nil {
		t.Fatal(err)
	}
	f.requestKind(spool.RequestStatus)
	f.run()
	if !contains(f.outbox(), "paused:      yes: paused by the owner") {
		t.Fatal("the status must show the pause and its reason")
	}
}

func TestPauseRequest(t *testing.T) {
	f := newFixture(t, ``, "")
	f.applyNew("one")
	f.requestKind(spool.RequestPause)
	f.run()
	if !f.env.Dir.Paused() || !strings.HasPrefix(f.env.Dir.PauseReason(), state.ChannelPause+"2026-11-11 12:00") {
		t.Fatalf("not paused from the channel: %q", f.env.Dir.PauseReason())
	}
	if !contains(f.outbox(), "is paused. Nothing is fetched") {
		t.Fatal("no reply")
	}
	f.commit("second", "two", nil)
	if r := f.run(); r != Paused {
		t.Fatalf("a paused instance does nothing: %s", r)
	}
}

func TestPauseRequestKeepsAnOtherPause(t *testing.T) {
	f := newFixture(t, ``, "")
	if err := f.env.Dir.Ensure(); err != nil {
		t.Fatal(err)
	}
	if err := f.env.Dir.Pause("the apply of x was cut off"); err != nil {
		t.Fatal(err)
	}
	f.requestKind(spool.RequestPause)
	f.run()
	if f.env.Dir.PauseReason() != "the apply of x was cut off" {
		t.Fatalf("a pause that is there must not change: %q", f.env.Dir.PauseReason())
	}
	if !contains(f.outbox(), "was paused already") {
		t.Fatal("no reply")
	}
}

// The listener can only write request files; a bad one pauses nothing.
func TestListenerCannotPauseByOtherFiles(t *testing.T) {
	for _, c := range []struct{ name, content string }{
		{"pause", "pause\nby a thief\n"},
		{"paused", "x\n"},
		{"state.json", `{"applied":""}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, ``, "")
			f.commit("first", "one", nil)
			f.request()
			if err := os.WriteFile(filepath.Join(f.env.Spool.CheckDir(), c.name), []byte(c.content), 0o600); err != nil {
				t.Fatal(err)
			}
			f.run()
			if f.env.Dir.Paused() {
				t.Fatal("a bad request file must not pause")
			}
			if _, err := os.Lstat(filepath.Join(f.env.Spool.CheckDir(), c.name)); err == nil {
				t.Fatal("root must remove the bad file")
			}
		})
	}
}

// /resume lifts the pause of /pause, with the text of this version or of
// an older one (code6x/pullgate#239). It lifts no other pause.
func TestResumeLiftsOnlyAChannelPause(t *testing.T) {
	const at = "2026-11-11 12:00 UTC"
	pause := func(reason string) func(f *fixture) {
		return func(f *fixture) { _ = f.env.Dir.Pause(reason) }
	}
	cases := map[string]struct {
		set   func(f *fixture) // nil: /pause itself
		lifts bool
	}{
		"/pause":          {nil, true},
		"old version":     {pause("paused from Telegram at " + at), true},
		"new text":        {pause("paused from the channel at " + at), true},
		"root --pause":    {func(f *fixture) { _ = f.env.Status(new(strings.Builder), StatusFlags{Pause: true}) }, false},
		"cut off":         {pause("the apply of x was cut off"), false},
		"planted prefix":  {pause(state.ChannelPause + at + " and more"), false},
		"old, and more":   {pause(state.TelegramPause + at + " and more"), false},
		"two lines":       {pause(state.ChannelPause + at + "\nx"), false},
		"old, two lines":  {pause(state.TelegramPause + at + "\nx"), false},
		"no date":         {pause(state.ChannelPause), false},
		"both prefixes":   {pause(state.ChannelPause + state.TelegramPause + at), false},
		"another channel": {pause("paused from the chat at " + at), false},
		"text before":     {pause("x " + state.TelegramPause + at), false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, ``, "")
			f.applyNew("one")
			if c.set == nil {
				f.requestKind(spool.RequestPause)
				f.run()
			} else {
				c.set(f)
			}
			f.outbox()
			f.requestKind(spool.RequestResume)
			f.run()
			out := f.outbox()
			if c.lifts {
				if f.env.Dir.Paused() || !contains(out, "goes on") {
					t.Fatalf("/resume must lift this pause: %+v", out)
				}
				return
			}
			if !f.env.Dir.Paused() || !contains(out, "this pause was not set from the channel") {
				t.Fatalf("/resume must not lift this pause: %+v", out)
			}
		})
	}
}

// A /pause after a /resume gets its answer, also within a minute: else
// the last message would say that the instance goes on.
func TestPauseAfterResumeIsAnswered(t *testing.T) {
	for name, resume := range map[string]func(f *fixture){
		"/resume":         func(f *fixture) { f.requestKind(spool.RequestResume); f.run() },
		"status --resume": func(f *fixture) { _ = f.env.Status(new(strings.Builder), StatusFlags{Resume: true}) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, ``, "")
			f.applyNew("one")
			f.requestKind(spool.RequestPause)
			f.run()
			resume(f)
			f.outbox()
			f.now = f.now.Add(10 * time.Second)
			f.requestKind(spool.RequestPause)
			f.run()
			if out := f.outbox(); !f.env.Dir.Paused() || len(out) != 1 || !strings.Contains(out[0].Text, "is paused.") {
				t.Fatalf("paused %v, answers %+v", f.env.Dir.Paused(), out)
			}
		})
	}
}

// /resume and /pause in one run: the pause wins, its file is not lifted
// and made again, and there is one answer.
func TestPauseAndResumeInOneRun(t *testing.T) {
	for _, paused := range []bool{false, true} {
		f := newFixture(t, ``, "")
		f.applyNew("one")
		before, says := "", "is paused."
		if paused {
			f.requestKind(spool.RequestPause)
			f.run()
			f.outbox()
			before, says = f.env.Dir.PauseReason(), "was paused already"
			f.now = f.now.Add(10 * time.Minute)
			// Within a minute of the last answer too.
			st := f.state()
			st.PauseNote = f.now
			if err := f.env.Dir.Save(st); err != nil {
				t.Fatal(err)
			}
		}
		f.requestKind(spool.RequestResume)
		f.requestKind(spool.RequestPause)
		if r := f.run(); r != Paused {
			t.Fatalf("paused before %v: run: %s", paused, r)
		}
		if !f.env.Dir.Paused() || (paused && f.env.Dir.PauseReason() != before) {
			t.Fatalf("paused before %v: the pause file is %q", paused, f.env.Dir.PauseReason())
		}
		if out := f.outbox(); len(out) != 1 || !strings.Contains(out[0].Text, says) {
			t.Fatalf("paused before %v: one answer that it is paused: %+v", paused, out)
		}
	}
}

func TestResumeDoesNotEndBroken(t *testing.T) {
	f := newFixture(t, `on_failure = "rollback"`, "")
	breakIt(t, f)
	f.requestKind(spool.RequestPause)
	f.run()
	f.requestKind(spool.RequestResume)
	f.run()
	if f.env.Dir.Paused() || f.state().Broken == nil || !contains(f.outbox(), "still broken") {
		t.Fatal("/resume lifts the pause, but the broken state stays")
	}
}

func TestAskAgainOnlyExpiredOrLost(t *testing.T) {
	t.Run("expired", func(t *testing.T) {
		f := newFixture(t, ``, "")
		f.applyNew("one")
		f.commit("second", "two", nil)
		f.run()
		f.ask()
		f.now = f.now.Add(13 * time.Hour) // approval_ttl is 12h
		if r := f.run(); r != Nothing {
			t.Fatalf("after expiry: %s", r)
		}
		f.outbox()
		f.requestKind(spool.RequestAskAgain)
		if r := f.run(); r != Sent {
			t.Fatalf("/ask_again on an expired question: %s", r)
		}
	})
	t.Run("lost", func(t *testing.T) {
		f := newFixture(t, ``, "")
		f.applyNew("one")
		f.commit("second", "two", nil)
		f.run()
		old := f.ask() // as if it never reached the chat
		f.requestKind(spool.RequestAskAgain)
		if r := f.run(); r != Sent {
			t.Fatalf("/ask_again on an open question: %s", r)
		}
		if f.ask().Code == old.Code {
			t.Fatal("the new question needs a new code")
		}
	})
	for _, mark := range []string{"skipped", "failed", "held", "refused", "check-failed"} {
		t.Run(mark, func(t *testing.T) {
			f := newFixture(t, ``, "")
			f.applyNew("one")
			sha := f.commit("second", "two", nil)
			f.run()
			f.outbox()
			st := f.state()
			st.Questions = nil
			if mark == "held" {
				st.Held = sha
				st.SetMark(sha, state.MarkFailed, f.now)
			} else {
				st.SetMark(sha, mark, f.now)
			}
			if err := f.env.Dir.Save(st); err != nil {
				t.Fatal(err)
			}
			f.requestKind(spool.RequestAskAgain)
			if r := f.run(); r != Nothing {
				t.Fatalf("/ask_again on %s: %s", mark, r)
			}
			if !contains(f.outbox(), "Not asked again") {
				t.Fatal("no reply")
			}
		})
	}
}

func TestChannelPauseFileForm(t *testing.T) {
	for _, prefix := range []string{state.ChannelPause, state.TelegramPause} {
		testPauseFileForm(t, prefix)
	}
}

func testPauseFileForm(t *testing.T, prefix string) {
	good := prefix + "2026-11-11 12:00 UTC"
	for name, setup := range map[string]func(f *fixture){
		"hard link": func(f *fixture) {
			_ = f.env.Dir.Pause(good)
			_ = os.Link(f.env.Dir.PauseFile(), f.env.Dir.PauseFile()+"2")
		},
		"symlink": func(f *fixture) {
			other := filepath.Join(f.base, "other")
			_ = os.WriteFile(other, []byte(good+"\n"), 0o644)
			_ = os.Symlink(other, f.env.Dir.PauseFile())
		},
		"trailing space": func(f *fixture) { _ = f.env.Dir.Pause(good + " ") },
		"not UTC":        func(f *fixture) { _ = f.env.Dir.Pause(prefix + "2026-11-11 12:00 CET") },
	} {
		t.Run(prefix+name, func(t *testing.T) {
			f := newFixture(t, ``, "")
			if err := f.env.Dir.Ensure(); err != nil {
				t.Fatal(err)
			}
			setup(f)
			if f.env.Dir.ChannelPaused(f.env.UID) {
				t.Fatal("must not count as a /pause")
			}
			if ok, _ := f.env.Dir.ResumeChannel(f.env.UID); ok || !f.env.Dir.Paused() {
				t.Fatal("must not be lifted")
			}
		})
	}
}

func TestPauseWinsOverResumeInOneRun(t *testing.T) {
	f := newFixture(t, ``, "")
	f.applyNew("one")
	f.requestKind(spool.RequestPause)
	f.run()
	f.now = f.now.Add(2 * time.Minute)
	f.requestKind(spool.RequestResume)
	f.requestKind(spool.RequestPause)
	f.run()
	if !f.env.Dir.Paused() {
		t.Fatal("with /resume and /pause in one run, the pause wins")
	}
}

func TestAskAgainRefusedWhilePausedOrBroken(t *testing.T) {
	f := newFixture(t, `on_failure = "rollback"`, "")
	breakIt(t, f)
	f.outbox()
	f.requestKind(spool.RequestAskAgain)
	f.run()
	if !contains(f.outbox(), "failed commit of the broken state") {
		t.Fatal("/ask_again must refuse the broken failed commit")
	}
	g := newFixture(t, ``, "")
	g.applyNew("one")
	g.commit("second", "two", nil)
	g.run()
	q := g.ask()
	_ = g.env.Dir.Pause("paused by the owner")
	g.requestKind(spool.RequestAskAgain)
	g.run()
	if !contains(g.outbox(), "is paused or off") {
		t.Fatal("/ask_again while paused must be refused")
	}
	if g.state().FindCode(q.Code) < 0 {
		t.Fatal("the question must stay while paused")
	}
}

// TestDoctorRequest: root answers /doctor with what Env.Doctor returns,
// cleaned, at most once a minute; the normal run goes on (code6x/pullgate#50).
func TestDoctorRequest(t *testing.T) {
	f := newFixture(t, ``, "")
	f.applyNew("one")
	calls := 0
	f.env.Doctor = func(context.Context) string {
		calls++
		return "PROBLEM  unit pullgate-listen.service: <b>down</b>\nok       3 checks\n1 problem(s). Fix them."
	}
	f.requestKind(spool.RequestDoctor)
	f.run()
	ms := f.outbox()
	if calls != 1 || len(ms) != 1 || ms[0].Kind != spool.KindNotice || !strings.Contains(ms[0].Text, "Doctor of "+f.env.Cfg.Name) ||
		!strings.Contains(ms[0].Text, "<pre>PROBLEM  unit pullgate-listen.service: &lt;b&gt;down&lt;/b&gt;") {
		t.Fatalf("one doctor notice, escaped: %d %+v", calls, ms)
	}
	// A second one within a minute is dropped and runs nothing.
	f.requestKind(spool.RequestDoctor)
	f.run()
	if calls != 1 || len(f.outbox()) != 0 {
		t.Fatal("a second /doctor within a minute must run nothing and get no answer")
	}
	// It works while paused.
	f.now = f.now.Add(2 * time.Minute)
	if err := f.env.Dir.Pause("paused by the owner"); err != nil {
		t.Fatal(err)
	}
	f.requestKind(spool.RequestDoctor)
	f.run()
	if calls != 2 || !contains(f.outbox(), "Doctor of") {
		t.Fatal("/doctor must work while paused")
	}
	// The limit holds while paused too: the run saves doctor_at.
	f.requestKind(spool.RequestDoctor)
	f.requestKind(spool.RequestStatus)
	f.run()
	if calls != 2 {
		t.Fatal("a second /doctor within a minute while paused must run nothing")
	}
	f.outbox()
	// Without a doctor (not pullgate run), it says how to run it as root.
	f.now = f.now.Add(2 * time.Minute)
	f.env.Doctor = nil
	f.requestKind(spool.RequestDoctor)
	f.run()
	if !contains(f.outbox(), "pullgate doctor "+f.env.Cfg.Name) {
		t.Fatal("without a doctor, the reply names the root command")
	}
}

// TestDoctorRequestNeedsTheRightFile: a doctor file with other content, or
// of another user, runs nothing.
func TestDoctorRequestNeedsTheRightFile(t *testing.T) {
	f := newFixture(t, ``, "")
	f.applyNew("one")
	calls := 0
	f.env.Doctor = func(context.Context) string { calls++; return "" }
	f.requestKind(spool.RequestDoctor)
	if err := os.WriteFile(filepath.Join(f.env.Spool.CheckDir(), spool.RequestDoctor), []byte("doctor all\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.run()
	if calls != 0 {
		t.Fatal("a doctor file with other content must run nothing")
	}
}

// TestCommandsNeedAnApproverOfTheSubset: root checks the approver that a
// command names (DESIGN.md section 30). A command of a person who is not
// an [[approver]] of the channel, of an approver outside the instance's
// subset, of an approver of another channel, or an "update" in the spool
// of an instance, is refused and does nothing. A command without an
// instance name was written to every instance: an instance whose subset
// does not hold the approver leaves it out in the same way.
func TestCommandsNeedAnApproverOfTheSubset(t *testing.T) {
	cases := map[string]func(f *fixture){
		"a stranger": func(f *fixture) {
			if err := f.env.Spool.WriteRequest(spool.RequestPause, "999"); err != nil {
				f.t.Fatal(err)
			}
		},
		"an approver outside the subset": func(f *fixture) {
			f.env.Approval = config.NewApproval(config.LevelChat, []string{"telegram"}, map[string]map[string]string{"telegram": {"333": "helper"}})
			f.requestKind(spool.RequestPause)
		},
		"an approver of another channel": func(f *fixture) {
			f.env.Approval = config.NewApproval(config.LevelChat, []string{"telegram", "other"}, map[string]map[string]string{"telegram": {"333": "helper"}, "other": {fixtureApprover: "owner"}})
			f.requestKind(spool.RequestPause)
		},
		"no approvers loaded": func(f *fixture) {
			f.env.Approval = nil
			f.requestKind(spool.RequestPause)
		},
		"update in the spool of an instance": func(f *fixture) {
			if err := os.WriteFile(filepath.Join(f.env.Spool.CheckDir(), spool.CheckFile), []byte(`{"command":"update","approvers":["`+fixtureApprover+`"]}`), 0o600); err != nil {
				f.t.Fatal(err)
			}
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, ``, "")
			f.applyNew("one")
			if err := f.env.Spool.Ensure(f.env.UID, f.env.Owners); err != nil {
				t.Fatal(err)
			}
			var log bytes.Buffer
			f.env.Log = slog.New(slog.NewTextHandler(&log, nil))
			c(f)
			f.run()
			if f.env.Dir.Paused() {
				t.Fatal("a refused /pause must not pause the instance")
			}
			if f.env.Spool.HasCheck() {
				t.Fatal("a refused request must be removed")
			}
			if !strings.Contains(log.String(), "bad check request, removed") || strings.Contains(log.String(), "requests taken") {
				t.Fatalf("a refused request is logged and does not count: %s", log.String())
			}
		})
	}
	// The approver of the subset pauses it.
	f := newFixture(t, ``, "")
	f.applyNew("one")
	f.requestKind(spool.RequestPause)
	f.run()
	if !f.env.Dir.Paused() {
		t.Fatal("the approver of the subset must pause the instance")
	}
}

// TestRefusedRequestIsATimerRun: a run that the path unit started only
// for refused requests goes on as a normal (timer) run, with no reply,
// at most once a minute (DESIGN.md section 8): a person whom root refuses
// cannot make the host fetch more often than /check can, and cannot put
// off the timer's fetch by more than a minute either.
func TestRefusedRequestIsATimerRun(t *testing.T) {
	f := newFixture(t, ``, "")
	a := f.applyNew("one")
	if err := f.env.Spool.Ensure(f.env.UID, f.env.Owners); err != nil {
		t.Fatal(err)
	}
	refused := func() {
		t.Helper()
		if err := f.env.Spool.WriteCheck("999"); err != nil {
			t.Fatal(err)
		}
	}
	refused()
	if r := f.run(); r != Nothing || !f.state().CheckAt.Equal(f.now) {
		t.Fatalf("the first one goes on as a normal run, and counts: %s", r)
	}
	b := f.commit("second", "two", nil)
	f.now = f.now.Add(10 * time.Second)
	refused()
	if r := f.run(); r != CheckLimited || f.state().LastTip != a {
		t.Fatalf("a second one within a minute stops before the fetch: %s", r)
	}
	if ms := f.outbox(); len(ms) != 0 {
		t.Fatalf("no reply: %d messages", len(ms))
	}
	f.now = f.now.Add(CheckInterval)
	refused()
	if r := f.run(); r != Sent || f.state().LastTip != b {
		t.Fatalf("a minute later it fetches again: %s", r)
	}
	if ms := f.outbox(); len(ms) != 1 || ms[0].Kind != spool.KindAsk {
		t.Fatalf("only the question of the normal run, no reply: %d messages", len(ms))
	}
}

// TestTakeErrorStopsTheRun: when root cannot take the requests, the run
// stops before it fetches (fail closed), and a /pause still pauses.
func TestTakeErrorStopsTheRun(t *testing.T) {
	f := newFixture(t, ``, "")
	f.applyNew("one")
	f.requestKind(spool.RequestPause)
	f.requestKind(spool.RequestResume)
	// The leftover name of a take is a folder root cannot remove: a
	// file in it that the test makes read-only by its folder.
	stuck := filepath.Join(f.env.Spool.CheckDir(), ".taken", "x")
	if err := os.MkdirAll(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stuck, "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stuck, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stuck, 0o700) })
	if os.Geteuid() == 0 {
		t.Skip("root can remove the folder")
	}
	b := f.commit("second", "two", nil)
	if _, err := f.env.Run(context.Background()); err == nil {
		t.Fatal("the run must fail")
	}
	if f.state().LastTip == b {
		t.Fatal("the run must stop before it fetches")
	}
	if !f.env.Dir.Paused() || f.env.Spool.HoldsPause() {
		t.Fatal("the /pause was taken before the error: it must pause")
	}
	// The older /resume was not taken before. Now it is, and it must not win.
	if err := os.Chmod(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(5 * time.Minute)
	if r := f.run(); r != Paused || !f.env.Dir.Paused() {
		t.Fatalf("the older /resume won: %s", r)
	}
	if f.env.hasCheck() {
		t.Fatal("the requests are done")
	}
	f.requestKind(spool.RequestResume)
	if r := f.run(); r == Paused {
		t.Fatal("a new /resume must lift it")
	}
}
