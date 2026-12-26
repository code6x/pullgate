//go:build unix

package gate

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/testgit"
)

// Tests of [repo] dir (code6x/pullgate#78): two instances on one repo,
// each acting only on its own folder.

// pair makes the instances app-a and app-b on one repo, with the folders
// app-a and app-b.
func pair(t *testing.T, top, sections string) (*fixture, *fixture) {
	t.Helper()
	testgit.NeedGit(t)
	r := testgit.New(t)
	return newFixtureOn(t, r, "app-a", "app-a", top, sections), newFixtureOn(t, r, "app-b", "app-b", top, sections)
}

// quiet fails when f has a message in its outbox.
func quiet(t *testing.T, f *fixture, what string) {
	t.Helper()
	if ms := f.outbox(); len(ms) > 0 {
		t.Fatalf("%s: want no message, got %d: %q", what, len(ms), ms[0].Text)
	}
}

func TestDirTreeChangedFilesAndCommitsAreTheFolder(t *testing.T) {
	a, b := pair(t, ``, "")
	b.commit("b data", "bee", map[string]string{"policy/b.toml": "1"})
	a.script("check.sh", `cd "$PULLGATE_TREE" && find . | sort > `+a.ctrl+`/tree`)
	first := a.commit("a data", "one", map[string]string{"policy/main.toml": "x = 1\n"})
	if r := a.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	if got := a.read("tree"); got != ".\n./policy\n./policy/main.toml\n./value" {
		t.Fatalf("PULLGATE_TREE must hold only the folder app-a:\n%s", got)
	}
	q := a.ask()
	for _, want := range []string{"All 2 files are listed.", "⚠ Watched path changed: <code>policy/main.toml</code>", "Commits (1):", "<code>a data</code>", "value one"} {
		if !strings.Contains(q.Text, want) {
			t.Errorf("the question misses %q:\n%s", want, q.Text)
		}
	}
	if strings.Contains(q.Text, "b data") || strings.Contains(q.Text, "b.toml") {
		t.Fatalf("the question must not show the other folder:\n%s", q.Text)
	}
	a.tap(q.Code, "apply")
	if r := a.apply(); r != Applied || a.read("live") != "one" {
		t.Fatalf("apply: %s, live %q", r, a.read("live"))
	}
	if got := a.read("changed"); got != "policy/main.toml\nvalue" {
		t.Fatalf("PULLGATE_CHANGED_FILES must be relative to the folder: %q", got)
	}
	a.outbox()
	// Two more commits: one to the other folder, one to this one.
	b.commit("b again", "bee2", nil)
	a.commit("a second", "two", nil)
	if r := a.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	q = a.ask()
	if !strings.Contains(q.Text, "Commits (1):") || strings.Contains(q.Text, "b again") || !strings.Contains(q.Text, "old value one") {
		t.Fatalf("the commit list has only the commits of the folder, and OLD is the folder:\n%s", q.Text)
	}
	a.tap(q.Code, "apply")
	if r := a.apply(); r != Applied || a.read("changed") != "value" {
		t.Fatalf("apply: %s, changed %q", r, a.read("changed"))
	}
	if !strings.Contains(a.read("log"), "old="+first) {
		t.Fatalf("PULLGATE_OLD_SHA is the applied commit: %s", a.read("log"))
	}
}

func TestDirLimitsCountOnlyTheFolder(t *testing.T) {
	a, b := pair(t, ``, "[limits]\nmax_files = 3\n")
	b.commit("b many", "bee", map[string]string{"1": "1", "2": "2", "3": "3"})
	a.commit("a few", "one", map[string]string{"x": "1"})
	if r := a.run(); r != Sent {
		t.Fatalf("a has 2 files in its folder, under max_files: %s", r)
	}
	if r := b.run(); r != CheckFailed {
		t.Fatalf("b has 4 files in its folder, over max_files: %s", r)
	}
	if ms := b.outbox(); !contains(ms, "max_files = 3") {
		t.Fatalf("b's notice names the limit: %v", ms)
	}
}

func TestDirMissingBeforeTheFirstApplyWaitsQuietly(t *testing.T) {
	a, b := pair(t, ``, "")
	b.commit("b data", "bee", nil)
	if r := a.run(); r != NoFolder {
		t.Fatalf("run: %s", r)
	}
	quiet(t, a, "a missing folder before the first apply")
	a.request()
	if r := a.run(); r != NoFolder {
		t.Fatalf("run: %s", r)
	}
	if ms := a.outbox(); len(ms) != 1 || !contains(ms, "has no folder <code>app-a</code>") {
		t.Fatalf("only /check gets a reply: %v", ms)
	}
	a.now = a.now.Add(2 * time.Minute)
	a.commit("a data", "one", nil)
	if r := a.run(); r != Sent {
		t.Fatalf("the folder is there now: %s", r)
	}
}

func TestDirGoneAfterAnApplyIsRefusedWithOneNotice(t *testing.T) {
	a, b := pair(t, ``, "")
	a.applyNew("one")
	gone := a.r.Commit("remove app-a", map[string]string{"app-a/value": ""})
	if r := a.run(); r != Refused {
		t.Fatalf("run: %s", r)
	}
	if ms := a.outbox(); len(ms) != 1 || !contains(ms, "has no folder <code>app-a</code>") {
		t.Fatalf("one notice: %v", ms)
	}
	b.commit("b data", "bee", nil)
	if r := a.run(); r != Nothing {
		t.Fatalf("a commit to the other folder: %s", r)
	}
	quiet(t, a, "the second run")
	if st := a.state(); st.LastTip != gone || st.Marks[gone].Mark != "no-folder" {
		t.Fatalf("acted on %s, marks %v", st.LastTip, st.Marks[gone])
	}
	if s := a.status(); !strings.Contains(s, "no-folder (the commit has no folder app-a)") {
		t.Fatalf("status:\n%s", s)
	}
}

func TestDirOtherFolderAsksNothingOwnFolderAsks(t *testing.T) {
	a, b := pair(t, ``, "")
	applied := a.applyNew("one")
	other := b.commit("b data", "bee", nil)
	if r := a.run(); r != Nothing {
		t.Fatalf("a commit to the other folder: %s", r)
	}
	quiet(t, a, "a commit to the other folder")
	st := a.state()
	if st.LastTip != applied || st.BranchTip != other {
		t.Fatalf("the acted-on SHA stays the applied one: acted %s, branch %s", st.LastTip, st.BranchTip)
	}
	s := a.status()
	for _, want := range []string{"dir:", "acted on:    " + applied, "branch tip:  " + other + " (it does not change the folder)"} {
		if !strings.Contains(s, want) {
			t.Errorf("status misses %q:\n%s", want, s)
		}
	}
	if r := b.run(); r != Sent {
		t.Fatalf("b asks for its folder: %s", r)
	}
	a.commit("a second", "two", nil)
	if r := a.run(); r != Sent {
		t.Fatalf("a commit to the folder asks as today: %s", r)
	}
}

func TestDirOtherFolderKeepsTheOpenQuestion(t *testing.T) {
	a, b := pair(t, ``, "")
	a.applyNew("one")
	two := a.commit("a second", "two", nil)
	a.run()
	q := a.ask()
	b.commit("b data", "bee", nil)
	if r := a.run(); r != Nothing {
		t.Fatalf("run: %s", r)
	}
	quiet(t, a, "the open question is not replaced and not edited")
	if o := a.state().Open(); o == nil || o.SHA != two || o.Code != q.Code {
		t.Fatalf("the open question must stay: %+v", o)
	}
	a.tap(q.Code, "apply")
	if r := a.apply(); r != Applied || a.state().Applied != two {
		t.Fatalf("apply: %s", r)
	}
	a.outbox()
	if r := a.run(); r != Nothing {
		t.Fatalf("after the apply: %s", r)
	}
	quiet(t, a, "after the apply")
}

func TestDirOtherFolderDoesNotAskAgainForAMarkedTip(t *testing.T) {
	t.Run("skipped", func(t *testing.T) {
		a, b := pair(t, ``, "")
		a.applyNew("one")
		a.commit("a second", "two", nil)
		a.run()
		a.tap(a.ask().Code, "skip")
		if r := a.apply(); r != Skipped {
			t.Fatalf("apply: %s", r)
		}
		a.outbox()
		b.commit("b data", "bee", nil)
		if r := a.run(); r != Nothing {
			t.Fatalf("run: %s", r)
		}
		quiet(t, a, "a skipped tip")
	})
	t.Run("check-failed", func(t *testing.T) {
		a, b := pair(t, ``, "")
		a.applyNew("one")
		a.commit("a bad", "two", map[string]string{"fail-check": "1"})
		if r := a.run(); r != CheckFailed {
			t.Fatalf("run: %s", r)
		}
		a.outbox()
		b.commit("b data", "bee", nil)
		if r := a.run(); r != Nothing {
			t.Fatalf("run: %s", r)
		}
		quiet(t, a, "a failed check")
	})
}

func TestDirOtherFolderDoesNotAskAfterAHeldSHA(t *testing.T) {
	a, b := pair(t, `on_failure = "pause"`, "")
	a.applyNew("one")
	bad := a.commit("a bad", "two", map[string]string{"fail-apply": "1"})
	a.run()
	a.tap(a.ask().Code, "apply")
	if r := a.apply(); r != Held {
		t.Fatalf("apply: %s", r)
	}
	a.outbox()
	b.commit("b data", "bee", nil)
	if r := a.run(); r != Nothing {
		t.Fatalf("run: %s", r)
	}
	quiet(t, a, "a held SHA")
	if st := a.state(); st.Held != bad || st.LastTip != bad {
		t.Fatalf("held %s, acted %s", st.Held, st.LastTip)
	}
	a.commit("a fix", "three", map[string]string{"fail-apply": ""})
	if r := a.run(); r != Sent {
		t.Fatalf("a commit to the folder fixes forward: %s", r)
	}
}

func TestDirOtherFolderIsSilentWhenBroken(t *testing.T) {
	a, b := pair(t, `on_failure = "rollback"`, "")
	_, bad := breakIt(t, a)
	a.outbox()
	b.commit("b data", "bee", nil)
	if r := a.run(); r != Nothing {
		t.Fatalf("run: %s", r)
	}
	quiet(t, a, "the broken state: not a fix forward and not refused")
	if st := a.state(); st.Broken == nil || st.LastTip != bad {
		t.Fatalf("still broken on %s: %+v", bad, st.Broken)
	}
	a.commit("a fix", "three", map[string]string{"fail-health": ""})
	if r := a.run(); r != Sent {
		t.Fatalf("a fix forward in the folder is asked: %s", r)
	}
}

func TestDirOtherFolderDoesNotRestartSettle(t *testing.T) {
	a, b := pair(t, ``, "[limits]\nsettle = \"30m\"\n")
	a.commit("a data", "one", nil)
	if r := a.run(); r != Settling {
		t.Fatalf("run: %s", r)
	}
	a.now = a.now.Add(20 * time.Minute)
	b.commit("b data", "bee", nil)
	if r := a.run(); r != Settling {
		t.Fatalf("run: %s", r)
	}
	a.now = a.now.Add(11 * time.Minute)
	if r := a.run(); r != Sent {
		t.Fatalf("settle counts from the change of the folder, not the branch tip: %s", r)
	}
}

func TestDirRewrittenBranchIsStillRefused(t *testing.T) {
	a, _ := pair(t, ``, "")
	one := a.applyNew("one")
	a.applyNew("two")
	// A commit on top of "one" with the same folder as the applied "two":
	// not a descendant of the applied commit.
	a.r.Git("checkout", "--quiet", "--detach", one)
	a.r.Commit("rewritten", map[string]string{"app-a/value": "two\n"})
	if r := a.run(); r != Refused {
		t.Fatalf("run: %s", r)
	}
	if ms := a.outbox(); !contains(ms, "not a descendant of the applied commit") {
		t.Fatalf("notice: %v", ms)
	}
}

func TestDirAskAgainUsesTheActedOnSHA(t *testing.T) {
	a, b := pair(t, ``, "")
	a.applyNew("one")
	two := a.commit("a second", "two", nil)
	a.run()
	a.tap(a.ask().Code, "skip")
	a.apply()
	a.outbox()
	b.commit("b data", "bee", nil)
	if r := a.run(); r != Nothing {
		t.Fatalf("run: %s", r)
	}
	if err := a.env.Status(new(strings.Builder), StatusFlags{AskAgain: true}); err != nil {
		t.Fatal(err)
	}
	if r := a.run(); r != Sent {
		t.Fatalf("--ask-again asks again: %s", r)
	}
	if o := a.state().Open(); o == nil || o.SHA != two {
		t.Fatalf("the question is for the acted-on SHA %s: %+v", two, o)
	}
}

func TestDirTelegramAskAgainOnALostQuestion(t *testing.T) {
	a, b := pair(t, ``, "")
	a.applyNew("one")
	two := a.commit("a second", "two", nil)
	a.run()
	lost := a.ask()
	b.commit("b data", "bee", nil)
	a.run()
	a.requestKind(spool.RequestAskAgain)
	if r := a.run(); r != Sent {
		t.Fatalf("/ask_again: %s", r)
	}
	q := a.ask()
	if q.Code == lost.Code || !strings.Contains(q.Text, two) {
		t.Fatalf("a new question for %s:\n%s", two, q.Text)
	}
}

func TestDirReaskAfterWithTheSameFolder(t *testing.T) {
	a, b := pair(t, ``, "[limits]\nreask_after = \"24h\"\n")
	a.applyNew("one")
	a.commit("a second", "two", nil)
	a.run()
	a.tap(a.ask().Code, "skip")
	a.apply()
	a.outbox()
	b.commit("b data", "bee", nil)
	if r := a.run(); r != Nothing {
		t.Fatalf("before reask_after: %s", r)
	}
	a.now = a.now.Add(25 * time.Hour)
	if r := a.run(); r != Sent {
		t.Fatalf("reask_after: the folder is still the same, so it is asked once more: %s", r)
	}
}

func TestDirCheckReplySaysTheFolderDidNotChange(t *testing.T) {
	a, b := pair(t, ``, "")
	a.applyNew("one")
	a.commit("a second", "two", nil)
	a.run()
	a.ask()
	tip := b.commit("b data", "bee", nil)
	a.request()
	if r := a.run(); r != Nothing {
		t.Fatalf("run: %s", r)
	}
	ms := a.outbox()
	if !contains(ms, "The branch tip <code>"+tip[:7]) || !contains(ms, "does not change the folder <code>app-a</code>") || !contains(ms, "is still open") {
		t.Fatalf("the /check reply: %v", ms)
	}
}

// The branch goes back to an older commit with the same folder, then
// forward to the applied commit again: the run acts on the applied
// commit, never on the older one.
func TestDirBackToTheAppliedCommitIsNotMappedToAnOlderOne(t *testing.T) {
	for _, allowOlder := range []bool{false, true} {
		t.Run(map[bool]string{false: "refused", true: "allow_older"}[allowOlder], func(t *testing.T) {
			sections := ""
			if allowOlder {
				sections = "[limits]\nallow_older = true\n"
			}
			a, _ := pair(t, ``, sections)
			old := a.applyNew("one")
			a.applyNew("two")
			back := a.applyNew("one") // the same folder as old
			a.r.Push(old)
			want := Refused
			if allowOlder {
				want = Sent
			}
			if r := a.run(); r != want {
				t.Fatalf("the older commit: %s", r)
			}
			a.outbox()
			a.r.Push(back)
			if r := a.run(); r != Nothing {
				t.Fatalf("back to the applied commit: %s", r)
			}
			st := a.state()
			if st.LastTip != back || st.Open() != nil {
				t.Fatalf("acted on %s (want the applied %s), open %+v", st.LastTip, back, st.Open())
			}
			if allowOlder && !contains(a.outbox(), "the branch is back to the applied commit") {
				t.Fatal("the question for the older commit must be closed")
			}
		})
	}
}

// A last_tip that is not in the clone any more is not mapped to: the run
// does not fail on every pass. The tip has the folder of the applied
// commit, so nothing is asked.
func TestDirMissingLastTipIsNotATarget(t *testing.T) {
	a, b := pair(t, ``, "")
	a.applyNew("one")
	st := a.state()
	st.LastTip = strings.Repeat("1", 40)
	if err := a.env.Dir.Save(st); err != nil {
		t.Fatal(err)
	}
	b.commit("b data", "bee", nil)
	if r, err := a.env.Run(context.Background()); err != nil || r != Nothing || a.state().LastTip != a.state().Applied {
		t.Fatalf("run: %s %v", r, err)
	}
}

// allow_older: an open question for an older commit stays open when a
// commit to another folder comes on top of it.
func TestDirAllowOlderQuestionStaysOpen(t *testing.T) {
	a, b := pair(t, ``, "[limits]\nallow_older = true\n")
	old := a.applyNew("one")
	a.applyNew("two")
	a.r.Push(old)
	if r := a.run(); r != Sent {
		t.Fatalf("the older commit is asked: %s", r)
	}
	q := a.ask()
	a.r.Git("checkout", "--quiet", "--detach", old)
	b.commit("b data", "bee", nil)
	if r := a.run(); r != Nothing {
		t.Fatalf("a commit to the other folder on top of it: %s", r)
	}
	quiet(t, a, "the question for the older commit is not replaced")
	if o := a.state().Open(); o == nil || o.Code != q.Code || o.SHA != old {
		t.Fatalf("open %+v", o)
	}
}

// After a refused rewrite, the branch goes back on top of the applied
// commit with a commit to another folder only: no question without a
// change.
func TestDirNoEmptyQuestionAfterARefusedRewrite(t *testing.T) {
	a, b := pair(t, ``, "")
	one := a.applyNew("one")
	two := a.applyNew("two")
	a.r.Git("checkout", "--quiet", "--detach", one)
	a.r.Commit("rewritten", map[string]string{"app-a/value": "three\n"})
	if r := a.run(); r != Refused {
		t.Fatalf("run: %s", r)
	}
	a.outbox()
	a.r.Git("checkout", "--quiet", "--detach", two)
	b.commit("b data", "bee", nil)
	if r := a.run(); r != Nothing {
		t.Fatalf("a commit to the other folder on top of the applied one: %s", r)
	}
	quiet(t, a, "no question without a change")
	if st := a.state(); st.LastTip != two {
		t.Fatalf("acted on %s, want the applied %s", st.LastTip, two)
	}
}

// A held apply: a commit that brings the folder back to the applied one
// is asked (a fix forward), not mapped to the applied commit.
func TestDirHeldRevertIsAsked(t *testing.T) {
	a, _ := pair(t, `on_failure = "pause"`, "")
	a.applyNew("one")
	a.commit("a bad", "two", map[string]string{"fail-apply": "1"})
	a.run()
	a.tap(a.ask().Code, "apply")
	if r := a.apply(); r != Held {
		t.Fatalf("apply: %s", r)
	}
	a.outbox()
	a.commit("revert", "one", map[string]string{"fail-apply": ""})
	if r := a.run(); r != Sent {
		t.Fatalf("the revert is a fix forward and is asked: %s", r)
	}
}

// After a refused force push back to "one", a commit on top of the
// applied "two" that sets the folder back to "one" is a real change: it
// is asked, not mapped to the refused commit.
func TestDirFixForwardIsNotMappedToARefusedOlderCommit(t *testing.T) {
	a, _ := pair(t, ``, "")
	one := a.applyNew("one")
	two := a.applyNew("two")
	a.r.Push(one)
	if r := a.run(); r != Refused {
		t.Fatalf("run: %s", r)
	}
	a.outbox()
	a.r.Git("checkout", "--quiet", "--detach", two)
	a.commit("back to one", "one", nil)
	if r := a.run(); r != Sent {
		t.Fatalf("a commit on top of the applied one that changes the folder is asked: %s", r)
	}
}
