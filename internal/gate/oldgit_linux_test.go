package gate

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"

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
	if msgs := f.outbox(); len(msgs) != 0 {
		t.Fatalf("the refused run asked: %v", msgs)
	}

	git.Set("echo 'git version 2.32.0'")
	if res := f.run(); res != Sent {
		t.Fatalf("after the update of git: %s", res)
	}
	if n := git.Asked(); n != 3 {
		t.Fatalf("one run must ask for the version once, asked %d times", n-2)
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
