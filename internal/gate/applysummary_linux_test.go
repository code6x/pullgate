package gate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/message"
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

const failedSummary = `{"version":1,"ok":9,"changed":7,"failed":1,"skipped":3,` +
	`"changed_steps":["c1","c2 <b>","c3","c4","c5","c6"],"failed_steps":["db : start @someone"]}`

// TestApplySummaryIsShown: the report of the apply has the counts and the
// first names as code, before the report lines; pullgate status has every
// name, and /status only the counts.
func TestApplySummaryIsShown(t *testing.T) {
	f := newFixture(t, ``, "")
	r, text := f.askAndApply("first", "one", map[string]string{"fail-apply": "1", "report": "a report line", "apply-summary": failedSummary})
	if r != Held {
		t.Fatalf("apply: %s", r)
	}
	want := "Summary of apply: ok 9, changed 7, failed 1, skipped 3\n" +
		"Failed: <code>db : start @someone</code>\n" +
		"Changed (5 of 7): <code>c1</code>, <code>c2 &lt;b&gt;</code>, <code>c3</code>, <code>c4</code>, <code>c5</code>\n" +
		"Report of apply:\n<code>a report line</code>"
	if !strings.Contains(text, want) {
		t.Fatalf("want\n%s\nin\n%s", want, text)
	}
	var out strings.Builder
	if err := f.env.Status(&out, StatusFlags{}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"summary:     ok 9, changed 7, failed 1, skipped 3 (the apply of " + f.state().Held, "failed step: db : start @someone\n", "changed step: c6\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in the status:\n%s", want, &out)
		}
	}
	f.env.statusRequest(f.state())
	ms := f.outbox()
	if !contains(ms, "ok 9, changed 7, failed 1, skipped 3") || contains(ms, "changed step") || contains(ms, "db : start") {
		t.Fatalf("/status has only the counts: %+v", ms)
	}
	// A broken record is shown as such, and status goes on.
	if err := os.WriteFile(f.env.Dir.ApplySummaryFile(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := f.env.Status(&out, StatusFlags{}); err != nil || !strings.Contains(out.String(), "summary:     the record cannot be read") || !strings.Contains(out.String(), "paused:") {
		t.Fatalf("%v\n%s", err, &out)
	}
}

// TestApplySummaryFitsTheMessage: the longest names never fill a message.
func TestApplySummaryFitsTheMessage(t *testing.T) {
	names := make([]string, state.MaxSummarySteps)
	for i := range names {
		names[i] = strings.Repeat("&", state.MaxSummaryName)
	}
	s := &state.Summary{Changed: 1000000, Failed: 1000000, OK: 1000000, Skipped: 1000000, ChangedSteps: names, FailedSteps: names}
	if n := message.Len(summaryText(s)); n > 1300 {
		t.Fatalf("%d characters", n)
	}
	// With a long text and a long report, only the counts stay.
	rep := summaryText(s) + "\nReport of apply:\n<code>x</code>"
	if got := withReport(strings.Repeat("e", 2600), rep); !strings.HasSuffix(got, "e\n"+summaryHead+s.Counts()+"\nReport of apply:\n<code>x</code>") {
		t.Fatalf("want only the counts and the report: %s", got[2590:])
	}
	if got := withReport("short", rep); got != "short\n"+rep {
		t.Fatalf("a short message keeps the names: %s", got)
	}
	if got := withReport(strings.Repeat("e", 3700), "Report of apply:\n<code>Failed</code>"); !strings.HasSuffix(got, "<code>Failed</code>") {
		t.Fatal("a report with no summary stays as it is")
	}
	if summaryText(nil) != "" {
		t.Fatal("no summary, no text")
	}
}

// TestApplySummaryBeforeAReboot: the staged message has the summary.
func TestApplySummaryBeforeAReboot(t *testing.T) {
	f := newFixture(t, ``, "")
	withReboot(f, "")
	f.prepend("apply.sh", `if [ -n "$PULLGATE_SUMMARY_FILE" ]; then echo '`+goodSummary+`' > "$PULLGATE_SUMMARY_FILE"; fi`)
	f.stageNew("one")
	if ms := f.outbox(); !contains(ms, "Summary of apply: ok 5, changed 2") {
		t.Fatalf("%+v", ms)
	}
	if s := f.lastSummary(); s == nil || s.Deployment != f.state().InProgress.Deployment {
		t.Fatalf("the record names the deployment of the staged apply: %+v", s)
	}
}
