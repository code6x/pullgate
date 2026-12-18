package gate

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// withReapply sets [drift] reapply = "ask" (withDrift must come first).
func (f *fixture) withReapply() {
	f.t.Helper()
	p := filepath.Join(f.cfg, f.name+".toml")
	b, err := os.ReadFile(p)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, append(b, []byte("\n[drift]\nreapply = \"ask\"\n")...), 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.load()
}

// reapplyFixture: an applied commit, [drift] reapply = "ask", a drift
// found by the last drift run, and its notice taken from the outbox. The
// apply script writes its environment to ctrl/apply-env.
func reapplyFixture(t *testing.T, top, sections string) (*fixture, string) {
	t.Helper()
	f := newFixture(t, top, sections)
	f.withDrift("")
	f.withReapply()
	var sha string
	if f.env.Cfg.Mode == config.ModeAuto {
		sha = f.commit("set one", "one", nil)
		if r := f.run(); r != AutoQueued {
			t.Fatalf("run: %s", r)
		}
		if r := f.apply(); r != Applied {
			t.Fatalf("apply: %s", r)
		}
		f.outbox()
	} else {
		sha = f.applyNew("one")
	}
	c := f.ctrl
	f.script("apply.sh", `env > `+c+`/apply-env
echo "apply $PULLGATE_SHA old=$PULLGATE_OLD_SHA rb=$PULLGATE_ROLLBACK" >> `+c+`/log
tr '\0' '\n' < "$PULLGATE_CHANGED_FILES" > `+c+`/changed
cat "$PULLGATE_TREE/value" "$PULLGATE_OLD_TREE/value" > `+c+`/trees
if [ -e `+c+`/fail-apply ]; then exit 2; fi
`)
	f.later()
	f.setDrift("1", "PLAY a / TASK b\n")
	if r := f.drift(); r != DriftFound {
		t.Fatalf("drift: %s", r)
	}
	f.outbox()
	return f, sha
}

func (f *fixture) requestReapply() {
	f.t.Helper()
	if err := f.env.Spool.WriteRequest(spool.RequestReapply, fixtureApprover); err != nil {
		f.t.Fatal(err)
	}
}

// TestReapplyOff: with [drift] reapply = "off" (the default), the drift
// notice has no button, and a re-apply request asks nothing.
func TestReapplyOff(t *testing.T) {
	f := newFixture(t, ``, "")
	f.withDrift("")
	f.applyNew("one")
	f.setDrift("1", "x\n")
	f.drift()
	ms := f.outbox()
	if len(ms) != 1 || ms[0].Kind != spool.KindNotice || !ms[0].Expires.IsZero() {
		t.Fatalf("a drift notice with no button: %+v", ms)
	}
	f.requestReapply()
	f.run()
	if ms := f.outbox(); len(ms) != 0 {
		t.Fatalf("reapply off accepts no request: %+v", ms)
	}
	if st := f.state(); st.Open() != nil {
		t.Fatal("no question")
	}
}

// TestReapplyAskNotice: with "ask", the drift notice has the button for 24
// hours; "drift is gone" and a failed command have none.
func TestReapplyAskNotice(t *testing.T) {
	f := newFixture(t, ``, "")
	f.withDrift("")
	f.withReapply()
	f.applyNew("one")
	f.setDrift("1", "x\n")
	f.drift()
	ms := f.outbox()
	if len(ms) != 1 || ms[0].Kind != spool.KindDrift || !ms[0].Expires.Equal(f.now.Add(24*time.Hour)) || ms[0].Code != "" || !slices.Equal(ms[0].Approvers, []string{fixtureApprover}) {
		t.Fatalf("a drift notice with the button: %+v", ms)
	}
	checkRepoText(t, ms)
	for _, exit := range []string{"0", "2"} {
		f.later()
		f.setDrift(exit, "y\n")
		f.drift()
		for _, m := range f.outbox() {
			if m.Kind != spool.KindNotice {
				t.Fatalf("exit %s: no button: %+v", exit, m)
			}
		}
	}
}

// TestReapplyAsks: a re-apply request asks the normal question about the
// applied commit, with the drift as its summary, also in auto mode.
func TestReapplyAsks(t *testing.T) {
	for _, mode := range []string{"ask", "auto"} {
		t.Run(mode, func(t *testing.T) {
			f, sha := reapplyFixture(t, `mode = "`+mode+`"`, "")
			f.requestReapply()
			if r := f.run(); r != ReapplyAsked {
				t.Fatalf("run: %s", r)
			}
			q := f.ask()
			for _, w := range []string{"⚠ This commit is applied already. The host differs from it (drift found at 2026-11-11 12:", "Apply runs it again.", "Apply this commit again?", "Drift:\n<pre>PLAY a / TASK b\n</pre>", "Full: <code>" + sha + "</code>"} {
				if !strings.Contains(q.Text, w) {
					t.Errorf("the question has no %q:\n%s", w, q.Text)
				}
			}
			checkRepoText(t, []spool.Message{q})
			st := f.state()
			if o := st.Open(); o == nil || !o.Reapply || o.SHA != sha || o.Auto || o.Base != sha {
				t.Fatalf("question: %+v", o)
			}
			if _, err := os.Stat(f.env.Dir.AutoFile()); !os.IsNotExist(err) {
				t.Fatal("nothing is applied again by itself")
			}
			if st.Marks[sha] != nil {
				t.Fatal("a re-apply question sets no mark")
			}
			// The next run keeps the question open.
			f.later()
			f.run()
			if f.state().Open() == nil {
				t.Fatal("the next run closed the re-apply question")
			}
		})
	}
}

// TestReapplyRefused: each rule that fails asks nothing and replies why.
func TestReapplyRefused(t *testing.T) {
	cases := map[string]struct {
		setup func(f *fixture, sha string)
		why   string
	}{
		"paused": {func(f *fixture, _ string) { _ = f.env.Dir.Pause("by root") }, "is paused"},
		"off":    {func(f *fixture, _ string) { f.env.Cfg.Mode = config.ModeOff }, "is off"},
		"broken": {func(f *fixture, sha string) {
			st := f.state()
			st.Broken = &state.Broken{Since: f.now, SHA: sha, OldSHA: sha, Reason: "x"}
			_ = f.env.Dir.Save(st)
		}, "is broken"},
		"held": {func(f *fixture, sha string) {
			st := f.state()
			st.Held = sha
			_ = f.env.Dir.Save(st)
		}, "it is held"},
		"a question is open": {func(f *fixture, _ string) {
			f.commit("two", "two", nil)
			f.run()
			f.outbox()
		}, "a question is open"},
		"no drift": {func(f *fixture, _ string) {
			f.later()
			f.setDrift("0", "")
			f.drift()
			f.outbox()
		}, "found no drift"},
		"a failed drift run": {func(f *fixture, _ string) {
			f.later()
			f.setDrift("2", "")
			f.drift()
			f.outbox()
		}, "found no drift"},
		"drift on another commit": {func(f *fixture, _ string) {
			rec := f.driftRecord()
			rec.Applied = strings.Repeat("b", 40)
			_ = f.env.Dir.SaveDrift(rec)
		}, "found no drift"},
		"drift older than a day": {func(f *fixture, _ string) { f.now = f.now.Add(25 * time.Hour) }, "found no drift"},
		"questions_per_day": {func(f *fixture, _ string) {
			st := f.state()
			for range 10 {
				st.AskTimes = append(st.AskTimes, f.now)
			}
			_ = f.env.Dir.Save(st)
		}, "questions_per_day"},
	}
	for n, c := range cases {
		t.Run(n, func(t *testing.T) {
			f, sha := reapplyFixture(t, ``, "")
			c.setup(f, sha)
			open := f.state().Open()
			f.requestReapply()
			f.run()
			ms := f.outbox()
			for _, m := range ms {
				if m.Kind == spool.KindAsk {
					t.Fatalf("asked: %+v", m)
				}
			}
			if !contains(ms, "Not asked to apply the same commit again") || !contains(ms, c.why) {
				t.Fatalf("the reply says why (%q): %+v", c.why, ms)
			}
			if o := f.state().Open(); o != nil && (open == nil || o.ID != open.ID) {
				t.Fatalf("a question was asked: %+v", o)
			}
			if rec := f.driftRecord(); rec.SentHash != "" {
				t.Fatalf("the next drift run must send the button again: %+v", rec)
			}
		})
	}
}

// TestReapplyOncePerMinute: a second request within a minute asks
// nothing and sends nothing.
func TestReapplyOncePerMinute(t *testing.T) {
	f, _ := reapplyFixture(t, ``, "")
	f.requestReapply()
	f.run()
	q := f.ask()
	f.tap(q.Code, "skip")
	f.apply()
	f.outbox()
	f.now = f.now.Add(30 * time.Second)
	f.requestReapply()
	f.run()
	if ms := f.outbox(); len(ms) != 1 || ms[0].Kind != spool.KindNotice || !contains(ms, "less than a minute ago") {
		t.Fatalf("a second request within a minute asks nothing and says why: %+v", ms)
	}
	f.now = f.now.Add(31 * time.Second)
	f.requestReapply()
	if r := f.run(); r != ReapplyAsked {
		t.Fatalf("after a minute: %s", r)
	}
}

// TestReapplyApplies: the tap applies the applied SHA again with the
// environment of DESIGN.md section 25, and clears the drift.
func TestReapplyApplies(t *testing.T) {
	f, sha := reapplyFixture(t, `on_failure = "rollback"`, "")
	appliedAt := f.state().AppliedAt
	f.requestReapply()
	f.run()
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r != Applied {
		t.Fatalf("apply: %s", r)
	}
	env := f.read("apply-env")
	for _, w := range []string{"PULLGATE_SHA=" + sha, "PULLGATE_OLD_SHA=" + sha, "PULLGATE_REAPPLY=1", "PULLGATE_ROLLBACK=\n"} {
		if !strings.Contains(env+"\n", w) {
			t.Errorf("env has no %q", w)
		}
	}
	if f.read("changed") != "" || f.read("trees") != "one\none" {
		t.Fatalf("changed %q, trees %q", f.read("changed"), f.read("trees"))
	}
	st := f.state()
	if st.Applied != sha || !st.AppliedAt.Equal(appliedAt) || st.Held != "" || st.InProgress != nil || st.Open() != nil {
		t.Fatalf("state: %+v", st)
	}
	if !contains(f.outbox(), "Applied <code>"+sha[:12]+"</code> again by owner.") {
		t.Fatal("the report says applied again")
	}
	if rec := f.driftRecord(); rec.Result != "" || rec.SentHash != "" || rec.Hash != "" {
		t.Fatalf("the drift record is cleared: %+v", rec)
	}
	// The same drift again is a new notice.
	f.later()
	f.drift()
	if ms := f.outbox(); driftNotices(ms, "⚠ Drift") != 1 {
		t.Fatalf("a drift after the re-apply is sent: %+v", ms)
	}
}

// TestReapplyFails: a failed re-apply holds the SHA and does not roll
// back, also with on_failure = "rollback".
func TestReapplyFails(t *testing.T) {
	f, sha := reapplyFixture(t, `on_failure = "rollback"`, "")
	f.requestReapply()
	f.run()
	f.touch("fail-apply")
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r != Held {
		t.Fatalf("apply: %s", r)
	}
	st := f.state()
	if st.Applied != sha || st.Held != sha || st.InProgress != nil {
		t.Fatalf("state: %+v", st)
	}
	if strings.Contains(f.read("log"), "rb=1") {
		t.Fatalf("no rollback: %s", f.read("log"))
	}
	if !contains(f.outbox(), "No rollback") {
		t.Fatal("the report says no rollback")
	}
	// A held SHA stops the drift runs.
	f.later()
	if r := f.drift(); r != DriftSkipped {
		t.Fatalf("drift: %s", r)
	}
}

// TestReapplySkip: Skip sets no mark and applies nothing.
func TestReapplySkip(t *testing.T) {
	f, sha := reapplyFixture(t, ``, "")
	f.requestReapply()
	f.run()
	f.tap(f.ask().Code, "skip")
	if r := f.apply(); r != Skipped {
		t.Fatalf("apply: %s", r)
	}
	if st := f.state(); st.Marks[sha] != nil || st.Open() != nil || f.read("apply-env") != "" {
		t.Fatalf("state: %+v", st)
	}
}

// TestNormalQuestionForAppliedIsRefused: a question for the applied SHA
// that root did not mark as a re-apply is still "applied already".
func TestNormalQuestionForAppliedIsRefused(t *testing.T) {
	f, sha := reapplyFixture(t, ``, "")
	st := f.state()
	st.Questions = append(st.Questions, state.Question{ID: 99, Code: "abcdefghijklmnopqrstuv", SHA: sha, Base: sha, Asked: f.now, Expires: f.now.Add(time.Hour), Open: true})
	if err := f.env.Dir.Save(st); err != nil {
		t.Fatal(err)
	}
	f.tap("abcdefghijklmnopqrstuv", "apply")
	if r := f.apply(); r != Ignored {
		t.Fatalf("apply: %s", r)
	}
	if !contains(f.outbox(), "is applied already") || f.read("apply-env") != "" {
		t.Fatal("refused as applied already, with no apply")
	}
}

// TestReapplyQuestionSupersededByANewCommit: a new commit replaces an
// open re-apply question, as any question.
func TestReapplyQuestionSupersededByANewCommit(t *testing.T) {
	f, _ := reapplyFixture(t, ``, "")
	f.requestReapply()
	f.run()
	f.outbox()
	two := f.commit("two", "two", nil)
	f.run()
	if o := f.state().Open(); o == nil || o.SHA != two || o.Reapply {
		t.Fatalf("question: %+v", o)
	}
}

// TestReapplyRefusedAtTheTap: at the tap, root checks again that the SHA
// is still the applied SHA, that the instance is not broken or held, and
// that reapply is still "ask".
func TestReapplyRefusedAtTheTap(t *testing.T) {
	cases := map[string]func(f *fixture, sha string){
		"a newer commit was applied": func(f *fixture, _ string) {
			st := f.state()
			st.Applied = f.commit("two", "two", nil)
			_ = f.env.Dir.Save(st)
		},
		"held": func(f *fixture, sha string) {
			st := f.state()
			st.Held = sha
			_ = f.env.Dir.Save(st)
		},
		"broken": func(f *fixture, sha string) {
			st := f.state()
			st.Broken = &state.Broken{Since: f.now, SHA: sha, OldSHA: sha, Reason: "x"}
			_ = f.env.Dir.Save(st)
		},
		"reapply is off now": func(f *fixture, _ string) { f.env.Cfg.Drift.Reapply = config.ReapplyOff },
	}
	for n, setup := range cases {
		t.Run(n, func(t *testing.T) {
			f, sha := reapplyFixture(t, ``, "")
			f.requestReapply()
			f.run()
			c := f.ask().Code
			setup(f, sha)
			f.tap(c, "apply")
			r := f.apply()
			if r != Refused && r != Ignored {
				t.Fatalf("apply: %s", r)
			}
			if f.read("apply-env") != "" {
				t.Fatal("apply must not run")
			}
			if st := f.state(); st.InProgress != nil {
				t.Fatalf("state: %+v", st)
			}
		})
	}
}

// TestReapplyTapAfterItsTime: a tap after the time limit applies nothing;
// the expired question makes the next drift run send the button again.
func TestReapplyTapAfterItsTime(t *testing.T) {
	f, _ := reapplyFixture(t, ``, "")
	f.requestReapply()
	f.run()
	c := f.ask().Code
	f.now = f.now.Add(13 * time.Hour)
	f.tap(c, "apply")
	if r := f.apply(); r != Ignored {
		t.Fatalf("apply: %s", r)
	}
	if f.read("apply-env") != "" {
		t.Fatal("apply must not run")
	}
	f.outbox()
	f.drift()
	if ms := f.outbox(); len(ms) != 1 || ms[0].Kind != spool.KindDrift {
		t.Fatalf("the drift notice with the button again: %+v", ms)
	}
}

// TestReapplyExpiredQuestion: an open re-apply question that expires says
// so, and the next drift run sends the drift notice with the button again.
func TestReapplyExpiredQuestion(t *testing.T) {
	f, _ := reapplyFixture(t, ``, "")
	f.requestReapply()
	f.run()
	f.outbox()
	f.now = f.now.Add(13 * time.Hour)
	f.run()
	if ms := f.outbox(); !contains(ms, "again expired") {
		t.Fatalf("expired: %+v", ms)
	}
	f.drift()
	if ms := f.outbox(); len(ms) != 1 || ms[0].Kind != spool.KindDrift {
		t.Fatalf("the drift notice with the button again: %+v", ms)
	}
}

// TestReapplyCutOff: a re-apply that was cut off pauses the instance, as
// any apply.
func TestReapplyCutOff(t *testing.T) {
	f, sha := reapplyFixture(t, ``, "")
	st := f.state()
	st.InProgress = &state.InProgress{Phase: "apply", SHA: sha, OldSHA: sha, Started: f.now}
	if err := f.env.Dir.Save(st); err != nil {
		t.Fatal(err)
	}
	f.requestReapply()
	if r := f.run(); r != CutOff {
		t.Fatalf("run: %s", r)
	}
	if !f.env.Dir.Paused() {
		t.Fatal("a cut-off re-apply pauses")
	}
	if st := f.state(); st.Applied != sha || st.Open() != nil {
		t.Fatalf("state: %+v", st)
	}
}
