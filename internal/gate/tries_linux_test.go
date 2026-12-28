package gate

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/state"
)

// closings are the ways a question for sha closes without a decision.
// Each asks first, and leaves a gate that may ask again.
var closings = map[string]func(t *testing.T, f *fixture, sha string){
	"ignoreWith: a tap while paused": func(t *testing.T, f *fixture, _ string) {
		q := f.askFor()
		if err := os.WriteFile(f.env.Dir.PauseFile(), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		f.answer(f.env.Spool, q, "apply")
		if r := f.apply(); r != Paused {
			t.Fatalf("apply: %s", r)
		}
		if err := os.Remove(f.env.Dir.PauseFile()); err != nil {
			t.Fatal(err)
		}
	},
	"closeOpen: a newer commit": func(t *testing.T, f *fixture, sha string) {
		f.askFor()
		f.commit("newer", "newer", nil)
		f.askFor()
		f.r.Push(sha)
	},
	"closeRefused: the plugin of the channel is refused": func(t *testing.T, f *fixture, _ string) {
		f.askFor()
		refusals["not in the catalog"].spoil(f)
		if _, err := f.env.Apply(context.Background()); err == nil {
			t.Fatal("a refused first channel is an error")
		}
		oneMailChannel(f)
	},
	"dropQuestions: another change waits for a reboot": func(t *testing.T, f *fixture, _ string) {
		f.askFor()
		st := f.state()
		f.env.dropQuestions(st, "test")
		if err := f.env.Dir.Save(st); err != nil {
			t.Fatal(err)
		}
	},
	"undo: the question cannot be written": func(t *testing.T, f *fixture, _ string) {
		good := f.env.Approval
		bad := *good
		bad.Channels = []string{"no-such-channel"}
		f.env.Approval = &bad
		if _, err := f.env.Run(context.Background()); err == nil {
			t.Fatal("a question that no channel got is an error")
		}
		f.env.Approval = good
	},
}

// askFor runs, wants a question, and returns its code.
func (f *fixture) askFor() string {
	f.t.Helper()
	if r := f.run(); r != Sent {
		f.t.Fatalf("run: %s, want sent", r)
	}
	return f.ask().Code
}

// TestClosedQuestionKeepsTheTries: a question that closes without a
// decision does not start the count of max_failed_tries again
// (code6x/pullgate#286).
func TestClosedQuestionKeepsTheTries(t *testing.T) {
	for n, closing := range closings {
		t.Run(n, func(t *testing.T) {
			f := newFixture(t, `on_failure = "rollback"`, "[limits]\nmax_failed_tries = 2\n")
			oneMailChannel(f)
			f.commit("good", "one", nil)
			f.answer(f.env.Spool, f.askFor(), "apply")
			if r := f.apply(); r != Applied {
				t.Fatalf("apply: %s", r)
			}
			sha := f.commit("bad", "two", map[string]string{"fail-health": "1"})
			try := func() {
				t.Helper()
				f.answer(f.env.Spool, f.askFor(), "apply")
				if r := f.apply(); r != RolledBack {
					t.Fatalf("apply: %s", r)
				}
				f.outbox()
			}
			try()
			closing(t, f, sha)
			f.outbox()
			try() // it is asked again, as max_failed_tries allows
			if m := f.state().Marks[sha]; m == nil || m.Mark != state.MarkFailed || m.Tries != 2 {
				t.Fatalf("the mark after two failed tries: %+v", m)
			}
			if r := f.run(); r != Nothing {
				t.Fatalf("two failed tries are the most: %s", r)
			}
		})
	}
}

// TestClosedQuestionLeavesNoMark: a commit that never failed is asked
// again after its question closed, and has no mark before that.
func TestClosedQuestionLeavesNoMark(t *testing.T) {
	for n, closing := range closings {
		t.Run(n, func(t *testing.T) {
			f := newFixture(t, `on_failure = "rollback"`, "[limits]\nmax_failed_tries = 2\n")
			oneMailChannel(f)
			sha := f.commit("good", "one", nil)
			closing(t, f, sha)
			f.outbox()
			if m := f.state().Marks[sha]; m != nil {
				t.Fatalf("a mark is left: %+v", m)
			}
			f.answer(f.env.Spool, f.askFor(), "apply")
			if r := f.apply(); r != Applied || f.state().Applied != sha {
				t.Fatalf("apply: %s", r)
			}
		})
	}
}

// TestFailedCommitIsAFixForward: a commit that failed once is on top of the
// commit that broke the instance. It is asked, whatever its count is, and
// never applied without a tap.
func TestFailedCommitIsAFixForward(t *testing.T) {
	for n, limit := range map[string]string{"a try left": "2", "no try left": "1"} {
		t.Run(n, func(t *testing.T) {
			f := newFixture(t, `on_failure = "rollback"`, "[limits]\nmax_failed_tries = "+limit+"\n")
			f.applyNew("one")
			b := f.commit("b", "two", map[string]string{"fail-health": "1"})
			c := f.commit("c", "three", nil)
			f.tap(f.askFor(), "apply")
			if r := f.apply(); r != RolledBack {
				t.Fatalf("apply of c: %s", r)
			}
			f.run() // c is asked again when a try is left
			f.outbox()
			f.r.Push(b)
			f.touch("fail-rollback")
			f.tap(f.askFor(), "apply")
			if r := f.apply(); r != RollbackError {
				t.Fatalf("apply of b: %s", r)
			}
			f.outbox()
			f.r.Push(c)
			f.env.Cfg.Mode = config.ModeAuto
			if r := f.run(); r != Sent {
				t.Fatalf("the fix forward is asked with a tap: %s", r)
			}
			if q := f.ask(); !strings.Contains(q.Text, "This commit is a fix forward.") {
				t.Fatalf("the question:\n%s", q.Text)
			}
		})
	}
}

// TestExpiredOldQuestionKeepsTheMarkOfTheNew: the older question of a
// commit expires while a newer one for the same commit is open.
func TestExpiredOldQuestionKeepsTheMarkOfTheNew(t *testing.T) {
	t.Run("awake", func(t *testing.T) { expiredOldQuestion(t, false) })
	t.Run("the host slept", func(t *testing.T) { expiredOldQuestion(t, true) })
}

func expiredOldQuestion(t *testing.T, asleep bool) {
	f := newFixture(t, "", "")
	f.env.Asleep = func(time.Time) bool { return asleep }
	b := f.commit("b", "one", nil)
	f.askFor()
	f.now = f.now.Add(time.Hour)
	f.commit("c", "two", nil)
	f.askFor()
	f.r.Push(b)
	f.askFor()
	f.now = f.state().Questions[0].Expires
	if r := f.run(); r != Nothing {
		t.Fatalf("the newer question is open: %s", r)
	}
	if st := f.state(); len(st.Questions) != 2 || st.Marks[b] == nil || st.Marks[b].Mark != state.MarkAsked {
		t.Fatalf("%d questions, mark %+v", len(st.Questions), st.Marks[b])
	}
}

// TestUnmarkAsked: the mark "failed" comes back only when a run asks the
// commit again by it. Else no mark stays, or the commit is never asked.
func TestUnmarkAsked(t *testing.T) {
	const sha = "1111111111111111111111111111111111111111"
	for n, tc := range map[string]struct {
		mark      string
		tries     int
		onFailure string
		broken    bool
		want      string // "": no mark
	}{
		"never failed":     {state.MarkAsked, 0, config.OnFailureRollback, false, ""},
		"failed once":      {state.MarkAsked, 1, config.OnFailureRollback, false, state.MarkFailed},
		"no try left":      {state.MarkAsked, 2, config.OnFailureRollback, false, ""},
		"on_failure pause": {state.MarkAsked, 1, config.OnFailurePause, false, ""},
		"broken":           {state.MarkAsked, 1, config.OnFailureRollback, true, state.MarkFailed},
		"skipped":          {state.MarkSkipped, 1, config.OnFailureRollback, false, state.MarkSkipped},
	} {
		t.Run(n, func(t *testing.T) {
			e := &Env{Cfg: &config.Instance{OnFailure: tc.onFailure}}
			e.Cfg.Limits.MaxFailedTries = 2
			st := &state.State{Marks: map[string]*state.Mark{sha: {Mark: tc.mark, Tries: tc.tries}}}
			if tc.broken {
				st.Broken = &state.Broken{}
			}
			e.unmarkAsked(st, sha)
			m := st.Marks[sha]
			switch {
			case tc.want == "" && m != nil:
				t.Fatalf("a mark is left: %+v", m)
			case tc.want != "" && (m == nil || m.Mark != tc.want || m.Tries != tc.tries):
				t.Fatalf("got %+v, want %s with %d tries", m, tc.want, tc.tries)
			}
		})
	}
}
