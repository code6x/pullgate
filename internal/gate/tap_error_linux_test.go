package gate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/spool"
)

// gitErrorAtTap makes every git command fail (the check of the git
// directory refuses it) during one apply, after a tap on the question c.
// It returns the messages of that apply.
func gitErrorAtTap(t *testing.T, f *fixture, c string) []spool.Message {
	t.Helper()
	head := filepath.Join(f.env.Dir.Repo(), "HEAD")
	if err := os.Chmod(head, 0o666); err != nil {
		t.Fatal(err)
	}
	log := f.read("log")
	f.tap(c, "apply")
	r, err := f.env.Apply(context.Background())
	if err == nil {
		t.Fatalf("the apply must end with the git error, got %q", r)
	}
	if err := os.Chmod(head, 0o600); err != nil {
		t.Fatal(err)
	}
	if f.read("log") != log {
		t.Fatalf("a command ran:\n%s", f.read("log"))
	}
	return f.outbox()
}

// askedAgain checks the reply out of the failed tap on old, that the next
// run asks sha again with a new code, that nothing is applied without a
// new tap (also not by the old code), and that a new tap applies it.
func askedAgain(t *testing.T, f *fixture, old spool.Message, out []spool.Message, sha string) {
	t.Helper()
	if len(out) != 1 || out[0].Kind != spool.KindReply || out[0].Question != old.Question ||
		!strings.Contains(out[0].Text, "Nothing was applied. ") ||
		!strings.Contains(out[0].Text, "The next run asks again") ||
		!strings.Contains(out[0].Text, "could not be applied: <code>") {
		t.Fatalf("one reply with the reason, got %+v", out)
	}
	applied, log := f.state().Applied, f.read("log")
	if r := f.run(); r != Sent {
		t.Fatalf("the next run asks again: %s", r)
	}
	q := f.ask()
	if q.Code == old.Code || q.Question == old.Question {
		t.Fatal("the new question needs a new code")
	}
	if r := f.apply(); r != Nothing {
		t.Fatalf("no tap: %s", r)
	}
	f.tap(old.Code, "apply")
	if r := f.apply(); r != Ignored {
		t.Fatalf("the old code stays used: %s", r)
	}
	if st := f.state(); st.Applied != applied || st.InProgress != nil || f.read("log") != log {
		t.Fatalf("applied without a new tap: %+v\n%s", st, f.read("log"))
	}
	f.tap(q.Code, "apply")
	if r := f.apply(); r != Applied || f.state().Applied != sha {
		t.Fatalf("the new tap applies it: %s", r)
	}
}

func TestGitErrorAtTapAsksAgain(t *testing.T) {
	f := newFixture(t, "", "")
	f.applyNew("one")
	sha := f.commit("x", "two", nil)
	f.run()
	q := f.ask()
	askedAgain(t, f, q, gitErrorAtTap(t, f, q.Code), sha)
}

func TestGitErrorAtTapOfAFixForwardAsksAgain(t *testing.T) {
	f := newFixture(t, `on_failure = "rollback"`, "")
	_, b := breakIt(t, f)
	f.outbox()
	f.r.Git("rm", "--quiet", "fail-health")
	sha := f.commit("fix", "three", nil)
	f.run()
	q := f.ask()
	out := gitErrorAtTap(t, f, q.Code)
	if st := f.state(); st.Broken == nil || st.Broken.SHA != b {
		t.Fatalf("the instance stays broken: %+v", st.Broken)
	}
	askedAgain(t, f, q, out, sha)
}

// TestGitErrorAtTapOfAnOlderQuestion: a newer question is open. It stays
// open, and the reply points to it.
func TestGitErrorAtTapOfAnOlderQuestion(t *testing.T) {
	f := newFixture(t, "", "")
	f.applyNew("one")
	f.commit("x", "two", nil)
	f.run()
	old := f.ask()
	sha := f.commit("y", "three", nil)
	f.run()
	q := f.ask()
	out := gitErrorAtTap(t, f, old.Code)
	if len(out) != 1 || !strings.Contains(out[0].Text, "Nothing was applied. The question for <code>"+sha[:12]) {
		t.Fatalf("got %+v", out)
	}
	if r := f.run(); r != Nothing {
		t.Fatalf("the newer question stays open: %s", r)
	}
	f.tap(q.Code, "apply")
	if r := f.apply(); r != Applied || f.state().Applied != sha {
		t.Fatalf("apply: %s", r)
	}
}

// TestSaveErrorAtTap: the state cannot be written at the tap. Nothing is
// applied, and the reply says how to ask again.
func TestSaveErrorAtTap(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write everywhere")
	}
	f := newFixture(t, "", "")
	one := f.applyNew("one")
	f.commit("x", "two", nil)
	f.run()
	q := f.ask()
	log := f.read("log")
	st := f.state()
	if err := os.Chmod(f.env.Dir.Path, 0o500); err != nil {
		t.Fatal(err)
	}
	// handle, not Apply: Apply sets the mode of the state directory first.
	_, _, err := f.env.handle(context.Background(), st, decision{channel: "telegram",
		Approval: spool.Approval{QuestionID: q.Code, Action: "apply", Approver: fixtureApprover}})
	if cerr := os.Chmod(f.env.Dir.Path, 0o700); cerr != nil {
		t.Fatal(cerr)
	}
	if err == nil {
		t.Fatal("the apply must end with the error of the save")
	}
	if out := f.outbox(); len(out) != 1 || !strings.Contains(out[0].Text, "--ask-again") || !strings.Contains(out[0].Text, "Nothing was applied.") {
		t.Fatalf("got %+v", out)
	}
	if f.state().Applied != one || f.read("log") != log {
		t.Fatal("applied")
	}
}

// TestGitErrorAtTapWhenTheTipIsAnother: the newer commit has nothing for
// this host, so the older question is still open. A run acts only on the
// tip, so the reply must not promise a new question.
func TestGitErrorAtTapWhenTheTipIsAnother(t *testing.T) {
	f := newFixture(t, "", "")
	one := f.applyNew("one")
	f.commit("x", "two", nil)
	f.run()
	q := f.ask()
	tip := f.commit("docs", "two", map[string]string{"nothing-here": "1"})
	if r := f.run(); r != NothingToDo {
		t.Fatalf("run: %s", r)
	}
	out := gitErrorAtTap(t, f, q.Code)
	if len(out) != 1 || !strings.Contains(out[0].Text, "Nothing was applied. The branch is at <code>"+tip[:12]) || strings.Contains(out[0].Text, "asks again") {
		t.Fatalf("got %+v", out)
	}
	if r := f.run(); r != Nothing || f.state().Applied != one {
		t.Fatalf("run: %s", r)
	}
}

// TestGitErrorAtTapKeepsTheTries: the failed tries of a commit still
// count for max_failed_tries.
func TestGitErrorAtTapKeepsTheTries(t *testing.T) {
	f := newFixture(t, `on_failure = "rollback"`, "[limits]\nmax_failed_tries = 2\n")
	f.applyNew("one")
	f.commit("bad", "two", map[string]string{"fail-health": "1"})
	for i := range 2 {
		if r := f.run(); r != Sent {
			t.Fatalf("try %d: run: %s", i+1, r)
		}
		if i == 1 {
			gitErrorAtTap(t, f, f.ask().Code)
			if r := f.run(); r != Sent {
				t.Fatalf("asked again: %s", r)
			}
		}
		f.tap(f.ask().Code, "apply")
		if r := f.apply(); r != RolledBack {
			t.Fatalf("try %d: apply: %s", i+1, r)
		}
		f.outbox()
	}
	if r := f.run(); r != Nothing {
		t.Fatalf("two failed tries are the most: %s", r)
	}
}

// TestGitErrorInAutoMode: no tap in this mode, so the next run tries again.
func TestGitErrorInAutoMode(t *testing.T) {
	f := newFixture(t, `mode = "auto"`, "")
	f.commit("one", "one", nil)
	f.run()
	if r := f.apply(); r != Applied {
		t.Fatalf("apply: %s", r)
	}
	f.outbox()
	sha := f.commit("two", "two", nil)
	f.run()
	head := filepath.Join(f.env.Dir.Repo(), "HEAD")
	if err := os.Chmod(head, 0o666); err != nil {
		t.Fatal(err)
	}
	_, err := f.env.Apply(context.Background())
	if cerr := os.Chmod(head, 0o600); cerr != nil {
		t.Fatal(cerr)
	}
	if out := f.outbox(); err == nil || !contains(out, "Nothing was applied. The next run tries again.") {
		t.Fatalf("err %v, messages %+v", err, out)
	}
	if r := f.run(); r != AutoQueued {
		t.Fatalf("run: %s", r)
	}
	if r := f.apply(); r != Applied || f.state().Applied != sha {
		t.Fatalf("apply: %s", r)
	}
}

// TestSaveErrorAtReapply: in_progress cannot be saved. No command runs,
// and the reply does not name --ask-again, which never asks about the
// applied commit.
func TestSaveErrorAtReapply(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write everywhere")
	}
	f, _ := reapplyFixture(t, "", "")
	f.later()
	f.requestReapply()
	f.run()
	f.ask()
	st, log := f.state(), f.read("log")
	q := st.Remove(len(st.Questions) - 1)
	if !q.Reapply {
		t.Fatalf("not a re-apply question: %+v", q)
	}
	if err := os.Chmod(f.env.Dir.Path, 0o500); err != nil {
		t.Fatal(err)
	}
	_, err := f.env.applySHA(context.Background(), st, q)
	if cerr := os.Chmod(f.env.Dir.Path, 0o700); cerr != nil {
		t.Fatal(cerr)
	}
	out := f.outbox()
	if err == nil || st.InProgress != nil || f.read("log") != log {
		t.Fatalf("err %v, in_progress %+v", err, st.InProgress)
	}
	if len(out) != 1 || !strings.Contains(out[0].Text, "Nothing was applied.") || strings.Contains(out[0].Text, "--ask-again") {
		t.Fatalf("got %+v", out)
	}
}
