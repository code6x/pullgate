package gate

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// withDrift adds [commands] drift to the config of f (drift.sh) and
// loads it again. The script prints ctrl/drift-out and exits with
// ctrl/drift-exit (0 when missing).
func (f *fixture) withDrift(extra string) {
	f.t.Helper()
	c := f.ctrl
	f.script("drift.sh", `env > `+c+`/drift-env
pwd > `+c+`/drift-pwd
echo x >> `+c+`/drift-count
cat "$PULLGATE_TREE/value" > `+c+`/drift-value
if [ -e `+c+`/drift-out ]; then cat `+c+`/drift-out; fi
if [ -e `+c+`/drift-sleep ]; then sleep 5; fi
exit "$(cat `+c+`/drift-exit 2>/dev/null || echo 0)"
`)
	p := filepath.Join(f.cfg, f.name+".toml")
	b, err := os.ReadFile(p)
	if err != nil {
		f.t.Fatal(err)
	}
	s := strings.Replace(string(b), "[commands]\n", "[commands]\ndrift = [\""+filepath.Join(f.base, "bin", "drift.sh")+"\"]\n"+extra, 1)
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.load()
}

func (f *fixture) drift() Result {
	f.t.Helper()
	res, err := f.env.Drift(context.Background())
	if err != nil {
		f.t.Fatalf("drift: %v", err)
	}
	return res
}

func (f *fixture) setDrift(exit, out string) {
	f.t.Helper()
	for n, v := range map[string]string{"drift-exit": exit, "drift-out": out} {
		if err := os.WriteFile(filepath.Join(f.ctrl, n), []byte(v), 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *fixture) driftRecord() *state.Drift {
	f.t.Helper()
	r, err := f.env.Dir.LoadDrift()
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fixture) driftRuns() int {
	return strings.Count(f.read("drift-count"), "x")
}

// later moves the clock past the 10 minute limit of drift runs.
func (f *fixture) later() { f.now = f.now.Add(11 * time.Minute) }

func TestDriftNoCommand(t *testing.T) {
	f := newFixture(t, ``, "")
	f.applyNew("one")
	if r := f.drift(); r != NoDriftCommand {
		t.Fatalf("drift: %s", r)
	}
	if _, err := os.Stat(f.env.Dir.DriftFile()); !os.IsNotExist(err) {
		t.Fatalf("no drift command writes no record: %v", err)
	}
}

// TestDriftSkips: each case of DESIGN.md section 25, step 3, does nothing.
func TestDriftSkips(t *testing.T) {
	cases := map[string]func(f *fixture){
		"no applied commit": func(f *fixture) { f.commit("one", "one", nil); f.run(); f.outbox() },
		"paused": func(f *fixture) {
			f.applyNew("one")
			if err := f.env.Dir.Pause("by root"); err != nil {
				t.Fatal(err)
			}
		},
		"off": func(f *fixture) {
			f.applyNew("one")
			f.env.Cfg.Mode = config.ModeOff
		},
		"apply in progress": func(f *fixture) {
			sha := f.applyNew("one")
			st := f.state()
			st.InProgress = &state.InProgress{Phase: "apply", SHA: sha, OldSHA: sha, Started: f.now}
			if err := f.env.Dir.Save(st); err != nil {
				t.Fatal(err)
			}
		},
		"broken": func(f *fixture) {
			sha := f.applyNew("one")
			st := f.state()
			st.Broken = &state.Broken{Since: f.now, SHA: sha, OldSHA: sha, Reason: "x"}
			if err := f.env.Dir.Save(st); err != nil {
				t.Fatal(err)
			}
		},
		"held": func(f *fixture) {
			f.applyNew("one")
			f.commit("bad", "two", map[string]string{"fail-apply": "x"})
			f.run()
			f.tap(f.ask().Code, "apply")
			if r := f.apply(); r != Held {
				t.Fatalf("apply: %s", r)
			}
			f.outbox()
		},
		"never ran": func(*fixture) {},
	}
	for n, setup := range cases {
		t.Run(n, func(t *testing.T) {
			f := newFixture(t, ``, "")
			f.withDrift("")
			f.setDrift("1", "changed: x\n")
			setup(f)
			if r := f.drift(); r != DriftSkipped {
				t.Fatalf("drift: %s, want %s", r, DriftSkipped)
			}
			if f.driftRuns() != 0 {
				t.Fatal("the drift command must not run")
			}
			if len(f.outbox()) != 0 {
				t.Fatal("no message")
			}
		})
	}
}

func TestDriftBusy(t *testing.T) {
	f := newFixture(t, ``, "")
	f.withDrift("")
	f.applyNew("one")
	lock, err := f.env.Dir.Lock(false)
	if err != nil {
		t.Fatal(err)
	}
	if r := f.drift(); r != Busy {
		t.Fatalf("drift with the lock held: %s", r)
	}
	_ = lock.Close()
	if f.driftRuns() != 0 {
		t.Fatal("a busy drift run must not run the command")
	}
	if r := f.drift(); r != DriftNone {
		t.Fatalf("drift: %s", r)
	}
}

// TestDriftInterval: at most one drift run per 10 minutes, by root's
// clock, also when the clock goes back.
func TestDriftInterval(t *testing.T) {
	f := newFixture(t, ``, "")
	f.withDrift("")
	f.applyNew("one")
	if r := f.drift(); r != DriftNone {
		t.Fatalf("drift: %s", r)
	}
	f.now = f.now.Add(9 * time.Minute)
	if r := f.drift(); r != DriftTooSoon {
		t.Fatalf("drift after 9 minutes: %s", r)
	}
	f.now = f.now.Add(-15 * time.Minute)
	if r := f.drift(); r != DriftTooSoon {
		t.Fatalf("drift with the clock 6 minutes back: %s", r)
	}
	f.now = f.now.Add(17 * time.Minute)
	if r := f.drift(); r != DriftNone {
		t.Fatalf("drift after 11 minutes: %s", r)
	}
	if n := f.driftRuns(); n != 2 {
		t.Fatalf("runs: %d, want 2", n)
	}
}

// TestDriftEnvironment: the environment of DESIGN.md section 25.
func TestDriftEnvironment(t *testing.T) {
	f := newFixture(t, ``, "")
	f.withDrift("")
	f.applyNew("one")
	sha := f.applyNew("two")
	f.drift()
	env := map[string]string{}
	for _, l := range strings.Split(f.read("drift-env"), "\n") {
		k, v, _ := strings.Cut(l, "=")
		env[k] = v
	}
	for k, want := range map[string]string{
		"PULLGATE_SHA": sha, "PULLGATE_OLD_SHA": "", "PULLGATE_OLD_TREE": "", "PULLGATE_DRIFT": "1",
		"PULLGATE_INSTANCE": name, "PULLGATE_ROLLBACK": "", "PULLGATE_CHANGED_FILES": "",
	} {
		if got, ok := env[k]; !ok || got != want {
			t.Errorf("%s = %q (set %v), want %q", k, got, ok, want)
		}
	}
	if _, ok := env["PULLGATE_REPORT_FILE"]; ok {
		t.Error("the drift command gets no PULLGATE_REPORT_FILE")
	}
	if env["PULLGATE_TREE"] == "" || f.read("drift-pwd") != env["PULLGATE_TREE"] {
		t.Errorf("the tree is the working directory: %q, %q", env["PULLGATE_TREE"], f.read("drift-pwd"))
	}
	if f.read("drift-value") != "two" {
		t.Errorf("the tree is the applied commit: %q", f.read("drift-value"))
	}
	if _, err := os.Stat(env["PULLGATE_TREE"]); !os.IsNotExist(err) {
		t.Errorf("the tree is removed after the run: %v", err)
	}
}

// TestDriftIgnoresCheckSandbox: check_sandbox = "systemd" is for check
// and summary only. The drift command still runs as a child of pullgate
// drift, inside pullgate-drift@.service, never in a transient unit.
func TestDriftIgnoresCheckSandbox(t *testing.T) {
	f := newFixture(t, ``, "")
	sha := f.applyNew("one")
	f.withDrift("check_sandbox = \"systemd\"\n")
	if !f.env.Cfg.Commands.Systemd() {
		t.Fatal("the config must have check_sandbox = \"systemd\"")
	}
	marker := filepath.Join(f.ctrl, "systemd-run-called")
	f.script("no-systemd-run.sh", "touch "+marker+"\nexit 1\n")
	old := SystemdRun
	SystemdRun = filepath.Join(f.base, "bin", "no-systemd-run.sh")
	t.Cleanup(func() { SystemdRun = old })
	f.setDrift("1", "drift found\n")
	f.drift()
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("the drift command must not run through systemd-run: %v", err)
	}
	if f.driftRuns() != 1 || !strings.Contains(f.read("drift-env"), "PULLGATE_DRIFT=1") || !strings.Contains(f.read("drift-env"), "PULLGATE_SHA="+sha) {
		t.Fatalf("the drift command did not run as a child: %d runs, env %q", f.driftRuns(), f.read("drift-env"))
	}
	if r := f.driftRecord(); r.Result != state.DriftFound {
		t.Fatalf("result %q, want drift", r.Result)
	}
}

// snapshot is every file of the state directory but the drift record and
// the trees, with its bytes: state.json, the clone with refs/pullgate/*,
// and the events of the sinks.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if rel == "drift" || rel == "trees" {
			return filepath.SkipDir
		}
		if d.Type().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = string(b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestDriftChangesNoState: a drift run leaves state.json, refs/pullgate/*
// and the events of the sinks as they were, and asks no
// question.
func TestDriftChangesNoState(t *testing.T) {
	f := newGH(t, ``, "")
	f.withDrift("")
	f.applyNew("one")
	f.down() // a post that waits stays in the queue
	f.commit("bad", "two", map[string]string{"fail-apply": "x"})
	f.run()
	f.tap(f.ask().Code, "apply")
	f.apply()
	f.outbox()
	// The held commit stops drift runs; lift it by hand for this test.
	st := f.state()
	st.Held = ""
	if err := f.env.Dir.Save(st); err != nil {
		t.Fatal(err)
	}
	if f.waiting() == 0 {
		t.Fatal("the test needs an event that waits")
	}
	f.up()
	before := snapshot(t, f.stateDir())
	for _, exit := range []string{"0", "1", "2"} {
		f.later()
		f.setDrift(exit, "changed "+exit+"\n")
		f.drift()
	}
	if after := snapshot(t, f.stateDir()); len(after) != len(before) {
		t.Fatalf("files: %d before, %d after", len(before), len(after))
	} else {
		for k, v := range before {
			if after[k] != v {
				t.Errorf("%s changed in a drift run", k)
			}
		}
	}
	for _, m := range f.outbox() {
		if m.Kind == spool.KindAsk || m.Code != "" {
			t.Fatalf("a drift run asked: %+v", m)
		}
	}
}

// TestDriftResults: exit 0 is no drift, 1 is drift, anything else (and a
// timeout) is a failed drift command.
func TestDriftResults(t *testing.T) {
	f := newFixture(t, ``, "")
	f.withDrift("drift_timeout = \"1s\"\n")
	sha := f.applyNew("one")
	for _, c := range []struct {
		exit string
		want Result
		rec  string
		code int
	}{{"0", DriftNone, state.DriftNone, 0}, {"1", DriftFound, state.DriftFound, 1}, {"2", DriftFailed, state.DriftFailed, 2}, {"7", DriftFailed, state.DriftFailed, 7}} {
		f.later()
		f.setDrift(c.exit, "x\n")
		if r := f.drift(); r != c.want {
			t.Fatalf("exit %s: %s, want %s", c.exit, r, c.want)
		}
		rec := f.driftRecord()
		if rec.Result != c.rec || rec.Exit != c.code || rec.Applied != sha || !rec.RunAt.Equal(f.now) {
			t.Fatalf("exit %s: record %+v", c.exit, rec)
		}
	}
	f.later()
	f.touch("drift-sleep")
	if r := f.drift(); r != DriftFailed {
		t.Fatalf("timeout: %s", r)
	}
	if rec := f.driftRecord(); rec.Exit != -1 {
		t.Fatalf("a timeout has exit -1: %+v", rec)
	}
}

func driftNotices(ms []spool.Message, s string) int {
	n := 0
	for _, m := range ms {
		if strings.Contains(m.Text, s) {
			n++
		}
	}
	return n
}

// TestDriftNotices: one notice per new drift, "drift is gone" once, and
// the notice of a failed command at most once a day.
func TestDriftNotices(t *testing.T) {
	f := newFixture(t, ``, "[limits]\ndrift_notices_per_day = 20\n")
	f.withDrift("")
	sha := f.applyNew("one")
	step := func(exit, out string) []spool.Message {
		t.Helper()
		f.later()
		f.setDrift(exit, out)
		f.drift()
		return f.outbox()
	}
	ms := step("1", "PLAY a / TASK b\n")
	if len(ms) != 1 || ms[0].Kind != spool.KindNotice || !strings.Contains(ms[0].Text, "⚠ Drift: the host differs from the applied commit "+code(sha)) ||
		!strings.Contains(ms[0].Text, "<pre>PLAY a / TASK b</pre>") || !strings.Contains(ms[0].Text, "Found: 2026-11-11 12:") {
		t.Fatalf("one drift notice: %+v", ms)
	}
	// A notice without its button names the approvers of the instance
	// too: with private_chats, only they get it (code6x/pullgate#164).
	if len(ms[0].Approvers) != 1 || ms[0].Approvers[0] != fixtureApprover {
		t.Fatalf("the drift notice must name the approvers of the instance: %+v", ms[0])
	}
	if ms := step("1", "PLAY a / TASK b\n"); len(ms) != 0 {
		t.Fatalf("the same drift again sends nothing: %+v", ms)
	}
	if ms := step("1", "PLAY a / TASK c\n"); driftNotices(ms, "⚠ Drift") != 1 {
		t.Fatalf("a new text sends a new notice: %+v", ms)
	}
	// A failed command between two runs with the same drift: one notice
	// of the failure, and the drift is not sent again.
	if ms := step("2", "error: cannot read\n"); driftNotices(ms, "The drift command failed") != 1 || !strings.Contains(ms[0].Text, "<pre>error: cannot read</pre>") {
		t.Fatalf("a failed command sends one notice: %+v", ms)
	}
	if ms := step("2", "error: cannot read\n"); len(ms) != 0 {
		t.Fatalf("a failed command again within a day sends nothing: %+v", ms)
	}
	if ms := step("1", "PLAY a / TASK c\n"); len(ms) != 0 {
		t.Fatalf("the same drift after a failure sends nothing: %+v", ms)
	}
	if ms := step("0", ""); driftNotices(ms, "Drift is gone") != 1 {
		t.Fatalf("drift is gone, once: %+v", ms)
	}
	if ms := step("0", ""); len(ms) != 0 {
		t.Fatalf("no drift again sends nothing: %+v", ms)
	}
	f.now = f.now.Add(25 * time.Hour)
	if ms := step("2", "error\n"); driftNotices(ms, "The drift command failed") != 1 {
		t.Fatalf("a failed command a day later sends a notice: %+v", ms)
	}
	// A new applied commit with the same drift text sends a new notice.
	step("1", "same\n")
	f.applyNew("two")
	if ms := step("1", "same\n"); driftNotices(ms, "⚠ Drift") != 1 {
		t.Fatalf("a new applied commit sends a new notice: %+v", ms)
	}
}

func TestDriftNoticesPerDay(t *testing.T) {
	f := newFixture(t, ``, "[limits]\ndrift_notices_per_day = 2\n")
	f.withDrift("")
	f.applyNew("one")
	sent := 0
	for i := range 4 {
		f.later()
		f.setDrift("1", "drift "+string(rune('a'+i))+"\n")
		f.drift()
		sent += len(f.outbox())
	}
	if sent != 2 {
		t.Fatalf("notices: %d, want 2", sent)
	}
	if !strings.Contains(f.env.DriftLine(), "no notice sent yet") {
		t.Fatalf("status says the notice was not sent: %s", f.env.DriftLine())
	}
	f.now = f.now.Add(25 * time.Hour)
	f.drift()
	if len(f.outbox()) != 1 {
		t.Fatal("a day later the drift that was not sent goes out")
	}
}

// TestDriftTextIsOnlyCode: hostile drift output is shown only as code
// (DESIGN.md section 12), and the tree path is NEW.
func TestDriftTextIsOnlyCode(t *testing.T) {
	f := newFixture(t, ``, "")
	f.withDrift("")
	f.applyNew("one")
	f.script("drift2.sh", `echo "`+strings.ReplaceAll(hostileLine, `"`, `\"`)+`"; echo "file $PULLGATE_TREE/x differs"; exit 1`+"\n")
	p := filepath.Join(f.cfg, f.name+".toml")
	b, _ := os.ReadFile(p)
	_ = os.WriteFile(p, []byte(strings.Replace(string(b), "drift.sh", "drift2.sh", 1)), 0o600)
	f.load()
	f.drift()
	ms := f.outbox()
	if len(ms) != 1 || !strings.Contains(ms[0].Text, "file NEW/x differs") {
		t.Fatalf("drift notice: %+v", ms)
	}
	checkRepoText(t, ms)
	f.script("drift2.sh", `echo "`+strings.ReplaceAll(hostileLine, `"`, `\"`)+`"; exit 4`+"\n")
	f.later()
	f.drift()
	ms = f.outbox()
	if driftNotices(ms, "The drift command failed") != 1 {
		t.Fatalf("failed notice: %+v", ms)
	}
	checkRepoText(t, ms)
}

// TestDriftStatus: the line "drift:" of pullgate status (DESIGN.md
// section 25).
func TestDriftStatus(t *testing.T) {
	status := func(f *fixture) string {
		t.Helper()
		var b strings.Builder
		if err := f.env.Status(&b, StatusFlags{}); err != nil {
			t.Fatal(err)
		}
		for _, l := range strings.Split(b.String(), "\n") {
			if strings.HasPrefix(l, "drift:") {
				return strings.TrimSpace(strings.TrimPrefix(l, "drift:"))
			}
		}
		t.Fatalf("no drift line:\n%s", b.String())
		return ""
	}
	f := newFixture(t, ``, "")
	f.applyNew("one")
	if s := status(f); s != "no drift command" {
		t.Fatalf("status: %q", s)
	}
	f.withDrift("")
	if s := status(f); s != "not checked yet" {
		t.Fatalf("status: %q", s)
	}
	f.drift()
	if s := status(f); !strings.HasPrefix(s, "none (checked 2026-11-11 12:00 UTC") {
		t.Fatalf("status: %q", s)
	}
	f.later()
	f.setDrift("1", "x\n")
	f.drift()
	if s := status(f); !strings.HasPrefix(s, "found 2026-11-11 12:11 UTC") || !strings.Contains(s, "notice sent 2026-11-11 12:11 UTC") {
		t.Fatalf("status: %q", s)
	}
	f.later()
	f.setDrift("5", "x\n")
	f.drift()
	if s := status(f); !strings.HasPrefix(s, "the drift command failed 2026-11-11 12:22 UTC") || !strings.HasSuffix(s, "(exit 5)") {
		t.Fatalf("status: %q", s)
	}
}

// TestDriftNeedsItsFolder: a drift folder that the run did not make yet
// is an error with the fix.
func TestDriftNeedsItsFolder(t *testing.T) {
	f := newFixture(t, ``, "")
	f.withDrift("")
	f.applyNew("one")
	if err := os.Remove(f.env.Dir.DriftDir()); err != nil {
		t.Fatal(err)
	}
	_, err := f.env.Drift(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Fix: start pullgate-run@") {
		t.Fatalf("drift without its folder: %v", err)
	}
}

// TestDriftCutOff: a drift run that is stopped or killed never reads as
// "no drift".
func TestDriftCutOff(t *testing.T) {
	f := newFixture(t, ``, "")
	f.withDrift("")
	f.applyNew("one")
	f.drift()
	rec := f.driftRecord()
	rec.Result, rec.Exit = state.DriftStarted, -1 // as the first save of a run leaves it
	f.later()
	rec.RunAt = f.now
	if err := f.env.Dir.SaveDrift(rec); err != nil {
		t.Fatal(err)
	}
	if s := f.env.DriftLine(); !strings.HasPrefix(s, "a drift run started 2026-11-11 12:11 UTC") || !strings.Contains(s, "has no result yet") {
		t.Fatalf("status: %q", s)
	}
	// The script reads the record while it runs: it says "started".
	f.script("drift.sh", "cat "+f.env.Dir.DriftFile()+" > "+f.ctrl+"/during\nexit 0\n")
	f.later()
	f.drift()
	if !strings.Contains(f.read("during"), `"result": "started"`) {
		t.Fatalf("during the run the record says started: %s", f.read("during"))
	}
}

// TestDriftRecordIsPrivate: a drift record that is not a private regular
// file (the drift command can write the folder) is an error, never a
// block: /status reads it in pullgate run, with the lock held.
func TestDriftRecordIsPrivate(t *testing.T) {
	f := newFixture(t, ``, "")
	f.withDrift("")
	f.applyNew("one")
	p := f.env.Dir.DriftFile()
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() { done <- f.env.DriftLine() }()
	select {
	case s := <-done:
		if !strings.Contains(s, "cannot be read") || !strings.Contains(s, "Fix: remove it") {
			t.Fatalf("status: %q", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reading a FIFO as the drift record blocks")
	}
	_ = os.Remove(p)
	if err := os.WriteFile(p, []byte(`{"version":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.env.Drift(context.Background()); err == nil {
		t.Fatal("a drift record that others can read must be refused")
	}
}

// TestDriftFoundStays: a failed run between two runs with the same drift
// keeps the time the drift was found.
func TestDriftFoundStays(t *testing.T) {
	f := newFixture(t, ``, "")
	f.withDrift("")
	f.applyNew("one")
	f.setDrift("1", "x\n")
	f.drift()
	found := f.driftRecord().FoundAt
	f.later()
	f.setDrift("2", "error\n")
	f.drift()
	f.later()
	f.setDrift("1", "x\n")
	f.drift()
	if got := f.driftRecord().FoundAt; !got.Equal(found) {
		t.Fatalf("found %s, want %s", got, found)
	}
}

// TestDriftSignal: a drift command killed by a signal before its timeout
// is a failed drift command, with exit -1.
func TestDriftSignal(t *testing.T) {
	f := newFixture(t, ``, "")
	f.withDrift("")
	f.applyNew("one")
	f.script("drift.sh", "echo x\nkill -KILL $$\n")
	if r := f.drift(); r != DriftFailed {
		t.Fatalf("drift: %s", r)
	}
	if rec := f.driftRecord(); rec.Exit != -1 || rec.Result != state.DriftFailed {
		t.Fatalf("record: %+v", rec)
	}
}

// TestDriftTailOfLongOutput: the last lines of a long output count, so two
// runs that differ only at the end are two drifts.
func TestDriftTailOfLongOutput(t *testing.T) {
	f := newFixture(t, ``, "")
	f.withDrift("")
	f.applyNew("one")
	long := strings.Repeat(strings.Repeat("y", 99)+"\n", 1000) // 100 KB
	f.setDrift("1", long+"the end A\n")
	f.drift()
	if ms := f.outbox(); len(ms) != 1 || !strings.Contains(ms[0].Text, "the end A") {
		t.Fatalf("notice: %+v", ms)
	}
	f.later()
	f.setDrift("1", long+"the end B\n")
	f.drift()
	if ms := f.outbox(); len(ms) != 1 || !strings.Contains(ms[0].Text, "the end B") {
		t.Fatalf("a drift that differs at the end is new: %+v", ms)
	}
}

// TestDriftRefuseSymlinks: with refuse_symlinks, an applied tree with a
// symlink out of it is a failed drift command; the command does not run.
func TestDriftRefuseSymlinks(t *testing.T) {
	f := newFixture(t, ``, "")
	f.withDrift("")
	// The link is applied first; then the owner sets refuse_symlinks.
	if err := os.Symlink("../../x", filepath.Join(f.r.Work, "out")); err != nil {
		t.Fatal(err)
	}
	f.applyNew("two")
	f.env.Cfg.Limits.RefuseSymlinks = true
	if r := f.drift(); r != DriftFailed {
		t.Fatalf("drift: %s", r)
	}
	if f.driftRuns() != 0 {
		t.Fatal("the drift command must not run")
	}
}
