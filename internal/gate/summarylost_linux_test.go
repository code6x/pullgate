package gate

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A commit has a hand in what its summary does. These tests make sure that
// the question always says when the warnings of the summary are lost.

const longOutput = `i=0; while [ $i -lt 1500 ]; do echo "changed file number $i ........................................"; i=$((i+1)); done
`

// headOfAsk is the question before the list of commits.
func (f *fixture) headOfAsk() string {
	f.t.Helper()
	head, _, ok := strings.Cut(f.ask().Text, "\nCommits (")
	if !ok {
		f.t.Fatal("the question has no list of commits")
	}
	return head
}

func TestSummaryThatLosesItsWarnings(t *testing.T) {
	cases := []struct{ name, script, want string }{
		{"failed", "echo 'WARN: drops the database'; exit 1\n", "⚠ The summary command failed, so its warnings are missing: <code>exit status 1</code>"},
		{"killed", "echo 'WARN: drops the database'; kill -9 $$\n", "⚠ The summary command failed, so its warnings are missing: <code>"},
		{"cut", longOutput + "echo 'WARN: drops the database'\n", "⚠ The summary output was cut at 64 KiB; warnings may be missing."},
		{"failed and cut", longOutput + "exit 1\n", "⚠ The summary command failed"},
	}
	for _, c := range cases {
		for _, sys := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/unit %v", c.name, sys), func(t *testing.T) {
				f := newFixture(t, "", "")
				if sys {
					f.useSystemd("")
				}
				f.applyNew("one")
				f.script("summary.sh", c.script)
				more := map[string]string{}
				for i := range 150 {
					more[fmt.Sprintf("docs/some/page-%03d.md", i)] = "x"
				}
				f.commit("many docs", "two", more)
				if r := f.run(); r != Sent {
					t.Fatal(r)
				}
				if head := f.headOfAsk(); !strings.Contains(head, c.want) {
					t.Fatalf("no %q in the head:\n%s", c.want, head)
				}
			})
		}
	}
}

// TestSummaryAtTheLimit: exactly 64 KiB is not cut, and a warning in it
// is shown.
func TestSummaryAtTheLimit(t *testing.T) {
	for _, sys := range []bool{false, true} {
		t.Run(fmt.Sprintf("unit %v", sys), func(t *testing.T) {
			f := newFixture(t, "", "")
			if sys {
				f.useSystemd("")
			}
			f.applyNew("one")
			out := filepath.Join(f.ctrl, "out")
			const last = "WARN: drops the database\n"
			if err := os.WriteFile(out, []byte(strings.Repeat("x", MaxCmdOutput-len(last)-1)+"\n"+last), 0o600); err != nil {
				t.Fatal(err)
			}
			f.script("summary.sh", "cat "+out+"\n")
			f.commit("x", "two", nil)
			if r := f.run(); r != Sent {
				t.Fatal(r)
			}
			if head := f.headOfAsk(); strings.Contains(head, "was cut") || !strings.Contains(head, "drops the database") {
				t.Fatal(head)
			}
		})
	}
}

// TestSummaryRequiredAndCut: with summary_required, a cut output sends no
// question, as a failed summary.
func TestSummaryRequiredAndCut(t *testing.T) {
	f := newFixture(t, "", "")
	f.applyNew("one")
	f.env.Cfg.Commands.SummaryRequired = true
	f.script("summary.sh", longOutput)
	f.commit("x", "two", nil)
	if r := f.run(); r != CheckFailed {
		t.Fatal(r)
	}
	ms := f.outbox()
	if contains(ms, "Apply this commit?") || !contains(ms, "its output is longer than 64 KiB") {
		t.Fatalf("%+v", ms)
	}
}
