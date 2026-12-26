package gate

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/testgit"
)

// An old git stops a run before it fetches, with one line that says what
// to do. When git is updated, the next run works: the refused run left
// no half-made clone (code6x/pullgate#233).
func TestRunRefusesAnOldGit(t *testing.T) {
	f := newFixture(t, "", "")
	f.commit("first", "1", nil)
	git := testgit.NewFakeGit(t, "echo 'git version 2.25.1'")
	var log bytes.Buffer
	f.env.Log = slog.New(slog.NewTextHandler(&log, nil))
	for range 2 {
		_, err := f.env.Run(context.Background())
		if err == nil {
			t.Fatal("git 2.25.1 was not refused")
		}
		for _, w := range []string{"git 2.25.1 is too old", "git 2.32 or newer", "Fix: "} {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("no %q in: %v", w, err)
			}
		}
		if strings.Contains(err.Error(), "\n") || strings.HasPrefix(err.Error(), "fetch") {
			t.Errorf("want one line, from before the fetch: %v", err)
		}
	}
	if strings.Contains(log.String(), "msg=fetch") {
		t.Fatalf("the run went on to the fetch:\n%s", log.String())
	}
	if _, err := os.Lstat(f.env.Dir.Repo()); err == nil {
		t.Fatal("the refused run made the clone")
	}
	if slices.ContainsFunc(git.Calls(), func(c string) bool { return c != "version" }) {
		t.Fatalf("the old git ran: %q", git.Calls())
	}
	// The owner is told once, not at each run of the timer.
	if ms := f.outbox(); len(ms) != 1 || !contains(ms, "pullgate does not look for new commits here") || !contains(ms, "git 2.25.1 is too old") {
		t.Fatalf("want one notice: %+v", ms)
	}

	git.Set("echo 'git version 2.32.0'")
	if res := f.run(); res != Sent {
		t.Fatalf("after the update of git: %s", res)
	}
	if n := git.Asked(); n != 3 {
		t.Fatalf("one run must ask for the version once, asked %d times", n-2)
	}
}

// The notice comes again after a day, and each /check gets the reason as
// its answer.
func TestOldGitNotices(t *testing.T) {
	f := newFixture(t, "", "")
	f.commit("first", "1", nil)
	testgit.NewFakeGit(t, "echo 'git version 2.30.2'")
	refused := func(after time.Duration, check bool, want int) {
		t.Helper()
		f.now = f.now.Add(after)
		if check {
			f.request()
		}
		if _, err := f.env.Run(context.Background()); err == nil {
			t.Fatal("git 2.30.2 was not refused")
		}
		ms := f.outbox()
		if len(ms) != want || (want > 0 && !contains(ms, "git 2.30.2 is too old")) || contains(ms, "The check failed") {
			t.Fatalf("after %s, check %v: want %d notices: %+v", after, check, want, ms)
		}
	}
	refused(0, false, 1)
	refused(23*time.Hour, false, 0)
	refused(2*time.Hour, false, 1)
	refused(time.Hour, true, 1)
	refused(2*time.Minute, false, 0)
	refused(25*time.Hour, true, 1) // one message, not two
}

// A run that is stopped while git answers tells nothing: git is not bad.
func TestStoppedRunSendsNoGitNotice(t *testing.T) {
	f := newFixture(t, "", "")
	f.commit("first", "1", nil)
	testgit.NewFakeGit(t, "echo 'git version 2.30.2'")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.env.Run(ctx); err == nil {
		t.Fatal("a stopped run is an error")
	}
	if ms := f.outbox(); len(ms) != 0 {
		t.Fatalf("a stopped run sent: %+v", ms)
	}
}

// A tap does not apply anything with an old git: no command runs, and the
// applied commit stays.
func TestApplyRefusesAnOldGit(t *testing.T) {
	f := newFixture(t, "", "")
	first := f.applyNew("1")
	f.commit("second", "2", nil)
	if res := f.run(); res != Sent {
		t.Fatal(res)
	}
	f.tap(f.ask().Code, "apply")
	before := f.read("log")
	testgit.NewFakeGit(t, "echo 'git version 2.31.9'")
	_, err := f.env.Apply(context.Background())
	if err == nil || !strings.Contains(err.Error(), "git 2.31.9 is too old") {
		t.Fatalf("an apply with an old git: %v", err)
	}
	if l := f.read("log"); l != before || f.read("live") != "1" {
		t.Fatalf("a command ran: %q, live %q", l, f.read("live"))
	}
	if st := f.state(); st.Applied != first || st.InProgress != nil {
		t.Fatalf("applied %s, in progress %v", st.Applied, st.InProgress)
	}
}

// oldGitAtTheTap taps Apply on the question q while git is too old. No
// command runs, and it is not a failed apply. It returns the messages,
// and a good git again.
func oldGitAtTheTap(t *testing.T, f *fixture, q spool.Message) []spool.Message {
	t.Helper()
	before, log := f.state(), f.read("log")
	git := testgit.NewFakeGit(t, "echo 'git version 2.31.9'")
	f.tap(q.Code, "apply")
	r, err := f.env.Apply(context.Background())
	if err == nil || !strings.Contains(err.Error(), "git 2.31.9 is too old") || strings.HasPrefix(err.Error(), "prepare") {
		t.Fatalf("an apply with an old git: %s %v", r, err)
	}
	if l := f.read("log"); l != log {
		t.Fatalf("a command ran:\n%s", l)
	}
	if slices.ContainsFunc(git.Calls(), func(c string) bool { return c != "version" }) {
		t.Fatalf("the old git ran: %q", git.Calls())
	}
	st := f.state()
	if st.InProgress != nil || st.Held != "" || st.Broken != nil || st.Applied != before.Applied || st.Open() != nil || len(st.Marks) != 0 {
		t.Fatalf("it counts as a failed apply: %+v", st)
	}
	if f.env.Dir.Paused() {
		t.Fatal("the instance is paused")
	}
	git.Set("echo 'git version 2.32.0'")
	return f.outbox()
}

// On a first apply, and with allow_older, no git command runs before the
// apply is saved as started. An old git must not make it a failed apply
// there, nor a failed rollback. With a good git the same commit is asked
// again, and applied after a new tap.
func TestOldGitAtTheTapIsNoFailedApply(t *testing.T) {
	for _, c := range []struct {
		name, top, sections string
		applied             bool
	}{
		{"first apply", ``, "", false},
		{"first apply, rollback", `on_failure = "rollback"`, "", false},
		{"allow_older, rollback", `on_failure = "rollback"`, "[limits]\nallow_older = true\n", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, c.top, c.sections)
			if c.applied {
				f.applyNew("one")
			}
			sha := f.commit("x", "two", nil)
			if r := f.run(); r != Sent {
				t.Fatal(r)
			}
			q := f.ask()
			out := oldGitAtTheTap(t, f, q)
			if !contains(out, "Fix git first. ") {
				t.Fatalf("the reply must say what to do: %+v", out)
			}
			askedAgain(t, f, q, out, sha)
		})
	}
}

// The same for a re-apply after a drift: the applied commit is not held,
// and the next drift run sends the button again.
func TestOldGitAtTheTapOfAReapply(t *testing.T) {
	f, sha := reapplyFixture(t, `on_failure = "rollback"`, "")
	f.requestReapply()
	f.run()
	out := oldGitAtTheTap(t, f, f.ask())
	if len(out) != 1 || !strings.Contains(out[0].Text, "git 2.31.9 is too old") || !strings.Contains(out[0].Text, "Nothing was applied. Fix git first. If the drift stays, the next drift run sends its notice with the button again.") {
		t.Fatalf("one reply with the reason: %+v", out)
	}
	f.later()
	f.drift()
	if ms := f.outbox(); driftNotices(ms, "⚠ Drift") != 1 {
		t.Fatalf("the next drift run sends the button: %+v", ms)
	}
	f.requestReapply()
	f.run()
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r != Applied || f.state().Applied != sha {
		t.Fatalf("with a good git: %s", r)
	}
}

// After the boot, an old git (the new image may have one) is no failed
// health: no rollback starts, the phase stays, and a notice says what to
// do. With a good git, health runs and ends the apply.
func TestOldGitAfterTheBoot(t *testing.T) {
	f := newFixture(t, `on_failure = "rollback"`, "")
	f.applyNew("zero")
	withReboot(f, "")
	sha := f.stageNew("one")
	f.outbox()
	log := f.read("log")
	f.boot(2)
	git := testgit.NewFakeGit(t, "echo 'git version 2.25.1'")
	for range 2 {
		if r, err := f.env.AfterBoot(context.Background()); err == nil || !strings.Contains(err.Error(), "git 2.25.1 is too old") {
			t.Fatalf("after the boot with an old git: %s %v", r, err)
		}
		st := f.state()
		m := st.Marks[sha]
		if !st.InProgress.Booting() || st.InProgress.SHA != sha || st.Broken != nil || st.Held != "" || (m != nil && (m.Tries != 0 || m.Mark == state.MarkFailed)) {
			t.Fatalf("the phase must stay: %+v", st)
		}
		if f.read("log") != log || f.read("health") != "" {
			t.Fatalf("a command ran: %s\n%s", f.read("log"), f.read("health"))
		}
		out := f.outbox()
		if len(out) != 1 || !strings.Contains(out[0].Text, "could not run: <code>git 2.25.1 is too old") || !strings.Contains(out[0].Text, "systemctl start pullgate-boot@"+f.name+".service") {
			t.Fatalf("one notice with the fix: %+v", out)
		}
	}
	git.Set("echo 'git version 2.32.0'")
	if r := f.afterBoot(); r != Applied || f.state().Applied != sha {
		t.Fatalf("with a good git: %s", r)
	}
}

// Without a health command, the boot is the check, and it needs no git.
func TestOldGitAfterTheBootWithNoHealth(t *testing.T) {
	f := newFixture(t, ``, "")
	withReboot(f, "")
	sha := f.stageNew("one")
	f.boot(2)
	f.env.Cfg.Commands.Health = nil
	testgit.NewFakeGit(t, "echo 'git version 2.25.1'")
	if r := f.afterBoot(); r != Applied || f.state().Applied != sha {
		t.Fatalf("after the boot: %s", r)
	}
}

// An apply command that puts an old git in place and then fails: the
// rollback needs git, so it fails, and the reason names git. The half
// state is not hidden.
func TestApplyThatBreaksGitAndFails(t *testing.T) {
	f := newFixture(t, `on_failure = "rollback"`, "")
	f.applyNew("one")
	git := testgit.NewFakeGit(t, "echo 'git version 2.32.0'")
	f.prepend("apply.sh", `if [ -e "$PULLGATE_TREE/fail-apply" ]; then printf '#!/bin/sh\necho git version 2.25.1\n' > '`+git.Path+`'; fi`)
	b := f.commit("bad", "two", map[string]string{"fail-apply": "1"})
	f.run()
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r != RollbackError {
		t.Fatalf("apply: %s", r)
	}
	if st := f.state(); st.Broken == nil || st.Broken.SHA != b || st.InProgress != nil || !strings.Contains(st.Broken.Reason, "git 2.25.1 is too old") {
		t.Fatalf("state: %+v", st)
	}
	if strings.Contains(f.read("log"), "rb=1") {
		t.Fatalf("the rollback ran a command with no fresh tree:\n%s", f.read("log"))
	}
}
