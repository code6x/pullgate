package gate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/state"
)

// Tests of code6x/pullgate#153: the summary file of apply.

const goodSummary = `{"version":1,"ok":5,"changed":2,"failed":0,"skipped":1,"changed_steps":["web : install the config"]}`

func (f *fixture) lastSummary() *state.ApplySummary {
	f.t.Helper()
	s, err := f.env.Dir.LastApplySummary()
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func TestApplySummaryIsKept(t *testing.T) {
	f := newFixture(t, ``, "")
	log := f.logTo()
	if r, _ := f.askAndApply("first", "one", map[string]string{"apply-summary": goodSummary}); r != Applied {
		t.Fatalf("apply: %s", r)
	}
	s := f.lastSummary()
	if s == nil || s.SHA != f.state().Applied || s.Deployment == "" || s.Summary.Changed != 2 || len(s.Summary.ChangedSteps) != 1 {
		t.Fatalf("the record: %+v", s)
	}
	fi, err := os.Stat(f.env.Dir.ApplySummaryFile())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the record is root's alone: %v %v", fi, err)
	}
	env := f.read("env")
	if !strings.Contains(env, "summary="+f.env.Dir.Trees()) || !strings.HasSuffix(env, "health report=") {
		t.Fatalf("apply gets the summary file and health does not:\n%s", env)
	}
	if strings.Contains(log.String(), "the summary of apply is dropped") {
		t.Fatalf("a good summary is not dropped:\n%s", log)
	}
	// The next apply writes none: the old one is gone, with no log line.
	if r, _ := f.askAndApply("second", "two", map[string]string{"apply-summary": ""}); r != Applied {
		t.Fatalf("apply: %s", r)
	}
	if s := f.lastSummary(); s != nil {
		t.Fatalf("the summary of the apply before stays: %+v", s)
	}
	if strings.Contains(log.String(), "is dropped") {
		t.Fatalf("no summary is no problem:\n%s", log)
	}
}

func TestApplySummaryOfAFailedApply(t *testing.T) {
	f := newFixture(t, ``, "")
	r, _ := f.askAndApply("first", "one", map[string]string{"fail-apply": "1",
		"apply-summary": `{"version":1,"ok":1,"changed":0,"failed":1,"skipped":0,"failed_steps":["db : start"]}`})
	if r != Held {
		t.Fatalf("apply: %s", r)
	}
	if s := f.lastSummary(); s == nil || s.Summary.FailedSteps[0] != "db : start" {
		t.Fatalf("the record: %+v", s)
	}
}

// TestBadApplySummaryIsDropped: a bad summary gives no record and exactly
// one log line without its text, and the apply ends as it would without it.
func TestBadApplySummaryIsDropped(t *testing.T) {
	const secret = "hunter2"
	for name, files := range map[string]map[string]string{
		"broken":           {"apply-summary": `{"version":1,"` + secret},
		"free text":        {"apply-summary": secret},
		"an error text":    {"apply-summary": `{"version":1,"ok":1,"changed":0,"failed":0,"skipped":0,"error":"` + secret + `"}`},
		"too large":        {"apply-summary": goodSummary + strings.Repeat(" ", state.MaxSummaryFile) + secret},
		"a link":           {"summary-link": "1"},
		"a hard link":      {"summary-hardlink": "1"},
		"a FIFO":           {"summary-fifo": "1"},
		"removed by apply": {"summary-gone": "1"},
	} {
		for _, fail := range []bool{false, true} {
			f := newFixture(t, ``, "")
			// The target of the links is a good summary: only the check
			// of the file refuses it.
			if err := os.WriteFile(filepath.Join(f.ctrl, "secret"), []byte(goodSummary), 0o600); err != nil {
				t.Fatal(err)
			}
			log := f.logTo()
			more, want, lines := map[string]string{}, Applied, 1
			for k, v := range files {
				more[k] = v
			}
			if fail {
				more["fail-apply"], want = "1", Held
			}
			if name == "removed by apply" {
				lines = 0
			}
			r, text := f.askAndApply("first", "one", more)
			if r != want {
				t.Fatalf("%s: apply: %s, want %s", name, r, want)
			}
			if s := f.lastSummary(); s != nil {
				t.Errorf("%s: kept: %+v", name, s)
			}
			if n := strings.Count(log.String(), "the summary of apply is dropped"); n != lines {
				t.Errorf("%s: %d log lines, want %d:\n%s", name, n, lines, log)
			}
			if strings.Contains(log.String(), secret) || strings.Contains(text, secret) {
				t.Errorf("%s: the text of a bad summary shows:\n%s\n%s", name, log, text)
			}
		}
	}
}

// TestApplySummaryNotInARollback: the rollback gets no summary file, and
// the summary of the failed apply stays.
func TestApplySummaryNotInARollback(t *testing.T) {
	f := newFixture(t, `on_failure = "rollback"`, "")
	f.applyNew("one")
	bad := f.commit("bad", "two", map[string]string{"fail-apply": "1", "apply-summary": goodSummary})
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r != RolledBack {
		t.Fatalf("apply: %s", r)
	}
	if s := f.lastSummary(); s == nil || s.SHA != bad {
		t.Fatalf("the record: %+v", s)
	}
	if !strings.Contains(f.read("env"), "summary=\n") {
		t.Fatalf("a rollback gets no summary file:\n%s", f.read("env"))
	}
}
