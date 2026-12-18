package gate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/sink/sinkgithub"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// Tests of an apply that ends with a reboot (DESIGN.md section 10).

// withReboot adds [commands] reboot (a fake that records the phase in
// state.json when it runs), a test boot ID file, and the exits of the
// boot phase to the scripts: apply exits 10 when the tree has "stage"
// (or, in a rollback, when ctrl has "stage-rollback"); health after the
// boot fails when ctrl has "fail-boot-health".
func withReboot(f *fixture, more string) {
	f.t.Helper()
	c := f.ctrl
	f.script("reboot.sh", `grep -o '"phase": "[a-z-]*"' `+filepath.Join(f.base, "state", f.name, "state.json")+` >> `+c+`/reboots
grep -o '"boot_id": "[0-9a-f-]*"' `+filepath.Join(f.base, "state", f.name, "state.json")+` >> `+c+`/reboot-ids
echo "rb=$PULLGATE_ROLLBACK sha=$PULLGATE_SHA" >> `+c+`/reboot-env
if [ -e `+c+`/fail-reboot ]; then echo "no bus"; exit 1; fi
`)
	f.prepend("apply.sh", `if [ "$PULLGATE_ROLLBACK" = 1 ] && [ -e `+c+`/stage-rollback ]; then echo "apply rb staged report=$PULLGATE_REPORT_FILE" >> `+c+`/log; exit 10; fi
if [ "$PULLGATE_ROLLBACK" != 1 ] && [ -e "$PULLGATE_TREE/stage" ]; then echo "staged image" > "$PULLGATE_REPORT_FILE"; echo "apply staged $PULLGATE_SHA" >> `+c+`/log; exit 10; fi`)
	f.prepend("health.sh", `echo "health after_boot=$PULLGATE_AFTER_BOOT rb=$PULLGATE_ROLLBACK sha=$PULLGATE_SHA" >> `+c+`/health
if [ "$PULLGATE_AFTER_BOOT" = 1 ] && [ -e `+c+`/slow-boot-health ]; then sleep 3; fi
if [ "$PULLGATE_AFTER_BOOT" = 1 ] && [ -e `+c+`/fail-boot-health ]; then echo "degraded"; exit 1; fi`)
	p := filepath.Join(f.cfg, f.name+".toml")
	b, err := os.ReadFile(p)
	if err != nil {
		f.t.Fatal(err)
	}
	cfg := strings.Replace(string(b), "[commands]\n", "[commands]\nreboot = [\""+filepath.Join(f.base, "bin", "reboot.sh")+"\"]\n"+more, 1)
	if err := os.WriteFile(p, []byte(cfg), 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.boot(1)
	old := f.setup
	f.setup = func(e *Env) {
		if old != nil {
			old(e)
		}
		e.BootIDFile = filepath.Join(c, "boot_id")
	}
	f.load()
}

// boot writes boot ID number n: a new number is a reboot.
func (f *fixture) boot(n int) {
	f.t.Helper()
	id := fmt.Sprintf("%08d-0000-4000-8000-000000000000\n", n)
	if err := os.WriteFile(filepath.Join(f.ctrl, "boot_id"), []byte(id), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) afterBoot() Result {
	f.t.Helper()
	res, err := f.env.AfterBoot(context.Background())
	if err != nil {
		f.t.Fatalf("after the boot: %v", err)
	}
	return res
}

// stageNew commits a value that apply stages, asks, taps Apply, and
// applies: apply exits 10.
func (f *fixture) stageNew(value string) string {
	f.t.Helper()
	sha := f.commit("stage "+value, value, map[string]string{"stage": "1"})
	if r := f.run(); r != Sent {
		f.t.Fatalf("run: %s, want asked", r)
	}
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r != Staged {
		f.t.Fatalf("apply: %s, want staged", r)
	}
	return sha
}

func TestBootStagesSavesThenReboots(t *testing.T) {
	f := newFixture(t, ``, "")
	withReboot(f, "")
	sha := f.stageNew("one")
	st := f.state()
	ip := st.InProgress
	if ip == nil || ip.Phase != state.PhaseBoot || ip.SHA != sha || ip.BootID != "00000001-0000-4000-8000-000000000000" || ip.Staged.IsZero() || ip.Question == 0 {
		t.Fatalf("in_progress: %+v", ip)
	}
	if st.Applied != "" {
		t.Fatalf("applied before the boot: %q", st.Applied)
	}
	// The phase boot was on disk before the reboot command ran.
	if got := f.read("reboots"); got != `"phase": "boot"` {
		t.Fatalf("the reboot command saw %q", got)
	}
	if got := f.read("reboot-ids"); got != `"boot_id": "00000001-0000-4000-8000-000000000000"` {
		t.Fatalf("the boot ID was not on disk before the reboot command: %q", got)
	}
	if f.read("health") != "" {
		t.Fatalf("health ran before the boot: %s", f.read("health"))
	}
	ms := f.outbox()
	if !contains(ms, "is staged. The host reboots now; pullgate reports after the boot.") || !contains(ms, "staged image") {
		t.Fatalf("the staged report with the report file: %+v", ms)
	}
	// The same boot ID: nothing happens.
	if r := f.afterBoot(); r != Waiting {
		t.Fatalf("after-boot with the same boot ID: %s", r)
	}
	if f.state().InProgress == nil || f.read("health") != "" || len(f.outbox()) != 0 {
		t.Fatal("after-boot with the same boot ID changed something")
	}
	// The reboot: health runs with PULLGATE_AFTER_BOOT=1, and the apply
	// ends.
	f.boot(2)
	if r := f.afterBoot(); r != Applied {
		t.Fatalf("after the boot: %s", r)
	}
	st = f.state()
	if st.Applied != sha || st.InProgress != nil || len(st.Marks) != 0 {
		t.Fatalf("state after the boot: applied %q, in progress %+v", st.Applied, st.InProgress)
	}
	if got := f.read("health"); got != "health after_boot=1 rb= sha="+sha {
		t.Fatalf("health: %q", got)
	}
	if ms := f.outbox(); !contains(ms, "✅ Applied "+code(sha)+" by owner.") || !contains(ms, "Health after the boot passed.") {
		t.Fatalf("report after the boot: %+v", ms)
	}
	// Once more after the end: nothing waits.
	if r := f.afterBoot(); r != Nothing {
		t.Fatalf("after-boot with no phase boot: %s", r)
	}
}

func TestBootExit10WithoutRebootIsAFailure(t *testing.T) {
	f := newFixture(t, ``, "")
	f.prepend("apply.sh", `if [ -e "$PULLGATE_TREE/stage" ]; then exit 10; fi`)
	f.commit("stage", "one", map[string]string{"stage": "1"})
	f.run()
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r != Held {
		t.Fatalf("exit 10 without reboot: %s, want held", r)
	}
	if ms := f.outbox(); !contains(ms, "only when [commands] reboot is set") {
		t.Fatalf("the reason: %+v", ms)
	}
	if f.state().InProgress != nil {
		t.Fatal("in_progress stays")
	}
}

func TestBootHealthFailsThenRollbackRebootsToo(t *testing.T) {
	f := newFixture(t, `on_failure = "rollback"`, "")
	withReboot(f, "")
	a := f.applyNew("one")
	b := f.stageNew("two")
	f.outbox()
	f.touch("fail-boot-health")
	f.touch("stage-rollback")
	f.boot(2)
	if r := f.afterBoot(); r != Staged {
		t.Fatalf("a failed health after the boot, and a rollback that stages: %s", r)
	}
	ip := f.state().InProgress
	if ip == nil || ip.Phase != state.PhaseBootRollback || ip.SHA != b || ip.OldSHA != a || ip.BootID != "00000002-0000-4000-8000-000000000000" || !strings.Contains(ip.Failure, "health") {
		t.Fatalf("in_progress: %+v", ip)
	}
	if got := f.read("reboots"); got != "\"phase\": \"boot\"\n\"phase\": \"boot-rollback\"" {
		t.Fatalf("two reboots, each after its save: %q", got)
	}
	// As for apply: in a rollback, PULLGATE_SHA is the commit that boots.
	if got := f.read("reboot-env"); got != "rb= sha="+b+"\nrb=1 sha="+a {
		t.Fatalf("the environment of the reboot command: %q", got)
	}
	// The rollback has no report file (DESIGN.md section 11).
	if !strings.Contains(f.read("log"), "apply rb staged report=\n") && !strings.HasSuffix(f.read("log"), "apply rb staged report=") {
		t.Fatalf("the rollback got a report file: %s", f.read("log"))
	}
	if m := f.state().Marks[b]; m == nil || m.Mark != state.MarkFailed || m.Tries != 1 {
		t.Fatalf("mark: %+v", m)
	}
	if ms := f.outbox(); !contains(ms, "The rollback to") || !contains(ms, "is staged") {
		t.Fatalf("the staged rollback report: %+v", ms)
	}
	// The second boot: health of the old commit passes.
	if err := os.Remove(filepath.Join(f.ctrl, "fail-boot-health")); err != nil {
		t.Fatal(err)
	}
	f.boot(3)
	if r := f.afterBoot(); r != RolledBack {
		t.Fatalf("after the second boot: %s", r)
	}
	st := f.state()
	if st.Applied != a || st.InProgress != nil || st.Broken != nil {
		t.Fatalf("state: %+v", st)
	}
	if !strings.HasSuffix(f.read("health"), "health after_boot=1 rb=1 sha="+a) {
		t.Fatalf("health of the rollback: %s", f.read("health"))
	}
	if ms := f.outbox(); !contains(ms, "Rolled back to") || !contains(ms, "Health after the boot passed.") {
		t.Fatalf("report: %+v", ms)
	}
}

func TestBootRollbackHealthFailsIsBroken(t *testing.T) {
	f := newFixture(t, `on_failure = "rollback"`, "")
	withReboot(f, "")
	f.applyNew("one")
	b := f.stageNew("two")
	f.touch("fail-boot-health")
	f.touch("stage-rollback")
	f.boot(2)
	if r := f.afterBoot(); r != Staged {
		t.Fatal(r)
	}
	f.outbox()
	f.boot(3)
	if r := f.afterBoot(); r != RollbackError {
		t.Fatalf("a failed health after the rollback's boot: %s", r)
	}
	st := f.state()
	if st.Broken == nil || st.Broken.SHA != b || st.InProgress != nil || !strings.Contains(st.Broken.Reason, "the rollback to") {
		t.Fatalf("broken: %+v, in progress %+v", st.Broken, st.InProgress)
	}
	if ms := f.outbox(); !contains(ms, "The instance is now broken.") {
		t.Fatalf("%+v", ms)
	}
}

func TestBootRollbackWithNoReboot(t *testing.T) {
	// The rollback's apply exits 0: health runs at once, no second reboot.
	f := newFixture(t, `on_failure = "rollback"`, "")
	withReboot(f, "")
	a := f.applyNew("one")
	f.stageNew("two")
	f.touch("fail-boot-health")
	f.boot(2)
	if r := f.afterBoot(); r != RolledBack {
		t.Fatalf("%s", r)
	}
	if st := f.state(); st.Applied != a || st.InProgress != nil {
		t.Fatalf("%+v", st)
	}
	if got := f.read("reboots"); got != `"phase": "boot"` {
		t.Fatalf("one reboot only: %q", got)
	}
}

func TestBootHealthFailsPauseHolds(t *testing.T) {
	f := newFixture(t, ``, "") // on_failure = "pause"
	withReboot(f, "")
	f.applyNew("one")
	b := f.stageNew("two")
	f.touch("fail-boot-health")
	f.boot(2)
	if r := f.afterBoot(); r != Held {
		t.Fatalf("%s", r)
	}
	if st := f.state(); st.Held != b || st.InProgress != nil {
		t.Fatalf("held %q, in progress %+v", st.Held, st.InProgress)
	}
}

func TestBootTimeout(t *testing.T) {
	f := newFixture(t, ``, "")
	withReboot(f, "boot_timeout = \"1s\"\n")
	f.stageNew("one")
	f.touch("slow-boot-health")
	f.boot(2)
	if r := f.afterBoot(); r != Held {
		t.Fatalf("%s", r)
	}
	if ms := f.outbox(); !contains(ms, "timed out after 1s") {
		t.Fatalf("%+v", ms)
	}
}

func TestBootPowerLossGoesToHealth(t *testing.T) {
	// The phase boot was saved, but the reboot command never ran (power
	// lost): the next boot has a new boot ID, and health decides.
	f := newFixture(t, ``, "")
	withReboot(f, "")
	a := f.applyNew("one")
	sha := f.commit("stage two", "two", map[string]string{"stage": "1"})
	f.run() // fetch it
	f.outbox()
	st := f.state()
	st.InProgress = &state.InProgress{Phase: state.PhaseBoot, SHA: sha, OldSHA: a, Started: f.now, BootID: "00000001-0000-4000-8000-000000000000", Staged: f.now}
	if err := f.env.Dir.Save(st); err != nil {
		t.Fatal(err)
	}
	f.boot(2)
	if r := f.afterBoot(); r != Applied {
		t.Fatalf("%s: %+v %s", r, f.outbox(), f.read("health"))
	}
	if f.state().Applied != sha || f.state().InProgress != nil {
		t.Fatal("not applied")
	}
	if f.read("reboots") != "" {
		t.Fatalf("the reboot command ran: %q", f.read("reboots"))
	}
	if got := f.read("health"); !strings.HasSuffix(got, "health after_boot=1 rb= sha="+sha) {
		t.Fatalf("health: %q", got)
	}
}

func TestBootFailedRebootCommandKeepsThePhase(t *testing.T) {
	f := newFixture(t, ``, "")
	withReboot(f, "")
	f.touch("fail-reboot")
	f.stageNew("one")
	if ip := f.state().InProgress; ip == nil || ip.Phase != state.PhaseBoot {
		t.Fatalf("%+v", ip)
	}
	if ms := f.outbox(); !contains(ms, "The reboot command failed") || !contains(ms, "Reboot the host by hand") {
		t.Fatalf("%+v", ms)
	}
}

func TestBootRunAndApplyWait(t *testing.T) {
	f := newFixture(t, ``, "")
	withReboot(f, "")
	a := f.stageNew("one")
	f.outbox()
	// A newer commit: the run fetches nothing and asks nothing; it is no
	// cut-off.
	f.commit("newer", "two", nil)
	if r := f.run(); r != Waiting {
		t.Fatalf("run in phase boot: %s", r)
	}
	if f.env.Dir.Paused() {
		t.Fatal("a run in phase boot paused the instance")
	}
	if ms := f.outbox(); len(ms) != 0 {
		t.Fatalf("a run in phase boot sent %+v", ms)
	}
	// /check gets a reply.
	if err := f.env.Spool.Ensure(f.env.UID, f.env.Owners); err != nil {
		t.Fatal(err)
	}
	if err := f.env.Spool.WriteCheck(fixtureApprover); err != nil {
		t.Fatal(err)
	}
	if r := f.run(); r != Waiting {
		t.Fatal(r)
	}
	if ms := f.outbox(); !contains(ms, "Nothing was fetched: pullgate waits for the reboot of") {
		t.Fatalf("%+v", ms)
	}
	// An approval that comes in (an old question) is dropped with a reply.
	oldCode, err := state.NewCode()
	if err != nil {
		t.Fatal(err)
	}
	st := f.state()
	st.Questions = append(st.Questions, state.Question{ID: 99, Code: oldCode, SHA: a, Asked: f.now, Expires: f.now.Add(time.Hour), Open: true})
	if err := f.env.Dir.Save(st); err != nil {
		t.Fatal(err)
	}
	f.tap(oldCode, "apply")
	if r := f.apply(); r != Waiting {
		t.Fatalf("apply in phase boot: %s", r)
	}
	if ms := f.outbox(); !contains(ms, "was ignored: pullgate waits for the reboot of") {
		t.Fatalf("%+v", ms)
	}
	if st := f.state(); len(st.Questions) != 0 || st.InProgress == nil || st.InProgress.Phase != state.PhaseBoot {
		t.Fatalf("%+v", st)
	}
	if strings.Count(f.read("log"), "apply staged") != 1 {
		t.Fatalf("apply ran again: %s", f.read("log"))
	}
	// After 24 hours, one notice that the host has not rebooted.
	f.now = f.now.Add(BootWaitNotice + time.Minute)
	if r := f.run(); r != Waiting {
		t.Fatalf("run after 24 hours: %s", r)
	}
	if ms := f.outbox(); !contains(ms, "The host has not rebooted yet") {
		t.Fatalf("%+v", ms)
	}
	f.now = f.now.Add(time.Hour)
	f.run()
	if ms := f.outbox(); len(ms) != 0 {
		t.Fatalf("a second notice: %+v", ms)
	}
	// One more a day later: the wait never goes quiet.
	f.now = f.now.Add(BootWaitNotice)
	f.run()
	if ms := f.outbox(); !contains(ms, "The host has not rebooted yet") {
		t.Fatalf("no notice on the second day: %+v", ms)
	}
}

func TestBootRebootedButNoHealthNotice(t *testing.T) {
	f := newFixture(t, ``, "")
	withReboot(f, "")
	f.stageNew("one")
	f.outbox()
	f.boot(2) // rebooted, but pullgate-boot@ did not run
	f.now = f.now.Add(BootWaitNotice + time.Minute)
	f.run()
	if ms := f.outbox(); !contains(ms, "health after the boot has not run") || !contains(ms, "pullgate-boot@"+name+".service") {
		t.Fatalf("%+v", ms)
	}
}

func TestBootCrashInPhaseApplyIsStillACutOff(t *testing.T) {
	f := newFixture(t, ``, "")
	withReboot(f, "")
	if err := f.env.Dir.Ensure(); err != nil {
		t.Fatal(err)
	}
	st := f.state()
	st.InProgress = &state.InProgress{Phase: state.PhaseApply, SHA: strings.Repeat("a", 40), Started: f.now}
	if err := f.env.Dir.Save(st); err != nil {
		t.Fatal(err)
	}
	if r := f.afterBoot(); r != Nothing {
		t.Fatalf("after-boot in phase apply: %s", r)
	}
	if r := f.run(); r != CutOff {
		t.Fatalf("run in phase apply: %s", r)
	}
	if !f.env.Dir.Paused() {
		t.Fatal("not paused")
	}
}

func TestBootStatusLines(t *testing.T) {
	f := newFixture(t, ``, "")
	withReboot(f, "")
	sha := f.stageNew("one")
	f.outbox()
	status := func() string {
		var b strings.Builder
		if err := f.env.Status(&b, StatusFlags{}); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	if s := status(); !strings.Contains(s, "boot: waiting for the reboot since 2026-11-11 12:00 UTC (staged "+sha+")") {
		t.Fatalf("status:\n%s", s)
	}
	f.boot(2)
	if s := status(); !strings.Contains(s, "boot: booted; health after the boot runs, or has not run yet (staged "+sha) || !strings.Contains(s, "systemctl status pullgate-boot@"+name+".service") {
		t.Fatalf("status:\n%s", s)
	}
	// /status sends the same line.
	f.requestKind(spool.RequestStatus)
	f.run()
	if ms := f.outbox(); !contains(ms, "boot: booted; health after the boot runs") {
		t.Fatalf("/status: %+v", ms)
	}
}

func TestBootReapplyCannotReboot(t *testing.T) {
	f := newFixture(t, ``, "")
	withReboot(f, "")
	if err := stagedOr(fmt.Errorf("apply: %w", exitErr(t, 10)), true, true); err == nil || errors.Is(err, errStaged) || !strings.Contains(err.Error(), "cannot end with a reboot") {
		t.Fatalf("%v", err)
	}
	if err := stagedOr(fmt.Errorf("apply: %w", exitErr(t, 10)), true, false); !errors.Is(err, errStaged) {
		t.Fatalf("%v", err)
	}
	if err := stagedOr(fmt.Errorf("apply: %w", exitErr(t, 2)), true, false); errors.Is(err, errStaged) {
		t.Fatal("exit 2 staged")
	}
}

func TestBootIDMustBeAUUID(t *testing.T) {
	f := newFixture(t, ``, "")
	withReboot(f, "")
	if err := os.WriteFile(filepath.Join(f.ctrl, "boot_id"), []byte("not a uuid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sha := f.commit("stage", "one", map[string]string{"stage": "1"})
	f.run()
	f.tap(f.ask().Code, "apply")
	if _, err := f.env.Apply(context.Background()); err == nil || !strings.Contains(err.Error(), "not a UUID") {
		t.Fatalf("%v", err)
	}
	// Fail closed: the phase apply stays, so the next start pauses.
	if ip := f.state().InProgress; ip == nil || ip.Phase != state.PhaseApply || ip.SHA != sha {
		t.Fatalf("%+v", ip)
	}
	if f.read("reboots") != "" {
		t.Fatal("the reboot command ran")
	}
}

func TestBootGitHub(t *testing.T) {
	f := newGH(t, `on_failure = "rollback"`, "")
	withReboot(f.fixture, "")
	a := f.applyNew("one")
	f.deliver()
	f.srv.Reset()
	b := f.stageNew("two")
	f.want(create(b), started(b))
	// A run during the phase boot posts no "stopped before the step
	// started": the open deployment is the one of the phase.
	f.now = f.now.Add(3 * time.Hour)
	f.run()
	f.apply()
	f.want(create(b), started(b))
	// After the boot, health passes: success.
	f.boot(2)
	if r := f.afterBoot(); r != Applied {
		t.Fatal(r)
	}
	f.want(create(b), started(b), post(sinkgithub.Success, b, sinkgithub.DescApplied))
	// A failed health after the boot, and a rollback that stages.
	f.srv.Reset()
	c := f.stageNew("three")
	f.touch("fail-boot-health")
	f.touch("stage-rollback")
	f.boot(3)
	if r := f.afterBoot(); r != Staged {
		t.Fatal(r)
	}
	f.now = f.now.Add(2 * time.Hour)
	f.run()
	f.boot(4)
	if err := os.Remove(filepath.Join(f.ctrl, "fail-boot-health")); err != nil {
		t.Fatal(err)
	}
	if r := f.afterBoot(); r != RolledBack {
		t.Fatal(r)
	}
	f.want(create(c), started(c), post(sinkgithub.Failure, c, sinkgithub.DescRollbackStarts),
		create(b), post(sinkgithub.InProgress, b, sinkgithub.DescRollbackStarted), post(sinkgithub.Success, b, sinkgithub.DescRolledBack))
	_ = a
}

func TestBootResumeIsACutOffOnGitHub(t *testing.T) {
	f := newGH(t, ``, "")
	withReboot(f.fixture, "")
	f.srv.Reset()
	b := f.stageNew("one")
	f.now = f.now.Add(5 * time.Hour)
	var w strings.Builder
	if err := f.env.Status(&w, StatusFlags{Resume: true}); err != nil {
		t.Fatal(err)
	}
	f.want(create(b), started(b), post(sinkgithub.Error, b, sinkgithub.DescCutOff))
	if f.state().InProgress != nil {
		t.Fatal("in_progress stays")
	}
}

// exitErr is the error of a command that exited with code.
func exitErr(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("/bin/sh", "-c", fmt.Sprintf("exit %d", code)).Run()
	if exitCode(err) != code {
		t.Fatalf("exit %d: %v", code, err)
	}
	return err
}

// TestBootAfterBootPausedOrOff: a reboot while the instance is paused or
// off runs no health, keeps the phase, and says so; a start of the unit
// after the resume ends the apply.
func TestBootAfterBootPausedOrOff(t *testing.T) {
	f := newFixture(t, ``, "")
	withReboot(f, "")
	sha := f.stageNew("one")
	f.outbox()
	if err := f.env.Dir.Pause("test"); err != nil {
		t.Fatal(err)
	}
	f.boot(2)
	if r := f.afterBoot(); r != Paused {
		t.Fatalf("after the boot while paused: %s", r)
	}
	if f.read("health") != "" || f.state().InProgress == nil || f.state().Applied != "" {
		t.Fatalf("health ran while paused: %s", f.read("health"))
	}
	if ms := f.outbox(); !contains(ms, "is paused, so health after the boot of") || !contains(ms, "systemctl start pullgate-boot@"+name+".service") {
		t.Fatalf("%+v", ms)
	}
	if err := f.env.Dir.Resume(); err != nil {
		t.Fatal(err)
	}
	// Off: the same.
	p := filepath.Join(f.cfg, f.name+".toml")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, append([]byte("mode = \"off\"\n"), b...), 0o600); err != nil {
		t.Fatal(err)
	}
	f.load()
	if r := f.afterBoot(); r != Off {
		t.Fatalf("after the boot while off: %s", r)
	}
	if ms := f.outbox(); !contains(ms, "is off (mode = \"off\")") {
		t.Fatalf("%+v", ms)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	f.load()
	if r := f.afterBoot(); r != Applied || f.state().Applied != sha {
		t.Fatalf("after the resume: %s", r)
	}
}

// TestBootIDUnreadableAfterBoot: no boot ID, no health; the phase stays.
func TestBootIDUnreadableAfterBoot(t *testing.T) {
	f := newFixture(t, ``, "")
	withReboot(f, "")
	f.stageNew("one")
	if err := os.Remove(filepath.Join(f.ctrl, "boot_id")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.env.AfterBoot(context.Background()); err == nil || !strings.Contains(err.Error(), "Fix:") {
		t.Fatalf("want an error with a fix: %v", err)
	}
	if f.read("health") != "" || f.state().InProgress == nil || f.state().InProgress.Phase != state.PhaseBoot {
		t.Fatal("health ran, or the phase is gone, with no boot ID")
	}
	// A saved boot ID that is not a UUID (a broken state file) never
	// counts as a reboot.
	f.boot(2)
	st := f.state()
	st.InProgress.BootID = ""
	if err := f.env.Dir.Save(st); err != nil {
		t.Fatal(err)
	}
	if _, err := f.env.AfterBoot(context.Background()); err == nil || !strings.Contains(err.Error(), "no valid boot ID") {
		t.Fatalf("a saved boot ID that is not a UUID: %v", err)
	}
	if f.read("health") != "" || f.state().Applied != "" {
		t.Fatal("health ran with no saved boot ID")
	}
	if err := os.Remove(filepath.Join(f.ctrl, "boot_id")); err != nil {
		t.Fatal(err)
	}
	// A boot ID file that is not a regular file is refused too.
	if err := os.Mkdir(filepath.Join(f.ctrl, "boot_id"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := f.env.AfterBoot(context.Background()); err == nil {
		t.Fatal("a folder as the boot ID file must be refused")
	}
}

// TestBootFixForward: a fix forward of a broken instance that ends with a
// reboot ends the broken state when health after the boot passes, and
// keeps it (no rollback) when it fails.
func TestBootFixForward(t *testing.T) {
	for _, fail := range []bool{false, true} {
		f := newFixture(t, `on_failure = "rollback"`, "")
		withReboot(f, "")
		a := f.applyNew("one")
		sha := f.stageNew("two")
		f.outbox()
		st := f.state()
		st.Broken = &state.Broken{Since: f.now, SHA: a, OldSHA: a, Reason: "test"}
		if err := f.env.Dir.Save(st); err != nil {
			t.Fatal(err)
		}
		if fail {
			f.touch("fail-boot-health")
			f.touch("stage-rollback")
		}
		f.boot(2)
		r := f.afterBoot()
		st = f.state()
		switch {
		case !fail && (r != Applied || st.Broken != nil || st.Applied != sha):
			t.Fatalf("fix forward passed: %s, %+v", r, st.Broken)
		case fail && (r != StillBroken || st.Broken == nil || st.Broken.SHA != sha || st.InProgress != nil || strings.Contains(f.read("log"), "apply rb")):
			t.Fatalf("fix forward failed: %s, %+v, log %s", r, st.Broken, f.read("log"))
		}
		ms := f.outbox()
		if !fail && !contains(ms, "The fix forward worked") {
			t.Fatalf("%+v", ms)
		}
		if fail && !contains(ms, "No rollback was tried") {
			t.Fatalf("%+v", ms)
		}
	}
}

// TestBootRebootCommandKilled: a reboot command that a signal ends (a
// shutdown) gets a short wait before the "failed" reply.
func TestBootRebootCommandKilled(t *testing.T) {
	old := rebootGrace
	rebootGrace = 10 * time.Millisecond
	defer func() { rebootGrace = old }()
	f := newFixture(t, ``, "")
	withReboot(f, "")
	f.prepend("reboot.sh", `kill -TERM $$`)
	f.stageNew("one")
	if ip := f.state().InProgress; ip == nil || ip.Phase != state.PhaseBoot {
		t.Fatalf("%+v", ip)
	}
	if ms := f.outbox(); !contains(ms, "The reboot command failed") {
		t.Fatalf("%+v", ms)
	}
	if !killedBySignal(exec.Command("/bin/sh", "-c", "kill -TERM $$").Run()) || killedBySignal(exitErr(t, 1)) {
		t.Fatal("killedBySignal")
	}
}

// TestBootStagingClosesOtherQuestions: no question asked before the
// staging can apply after it.
func TestBootStagingClosesOtherQuestions(t *testing.T) {
	f := newFixture(t, ``, "")
	withReboot(f, "")
	sha := f.commit("stage one", "one", map[string]string{"stage": "1"})
	if r := f.run(); r != Sent {
		t.Fatal(r)
	}
	q := f.ask()
	other, err := state.NewCode()
	if err != nil {
		t.Fatal(err)
	}
	st := f.state()
	st.Questions = append(st.Questions, state.Question{ID: 99, Code: other, SHA: sha, Asked: f.now, Expires: f.now.Add(time.Hour), Open: true})
	if err := f.env.Dir.Save(st); err != nil {
		t.Fatal(err)
	}
	f.tap(q.Code, "apply")
	if r := f.apply(); r != Staged {
		t.Fatal(r)
	}
	if st := f.state(); len(st.Questions) != 0 {
		t.Fatalf("questions after the staging: %+v", st.Questions)
	}
	if ms := f.outbox(); !contains(ms, "is closed: pullgate waits for the reboot of") {
		t.Fatalf("%+v", ms)
	}
	// Its tap after the boot finds no question.
	f.boot(2)
	if r := f.afterBoot(); r != Applied {
		t.Fatal(r)
	}
	f.tap(other, "apply")
	if r := f.apply(); r == Applied || r == Staged {
		t.Fatalf("an old tap applied after the boot: %s", r)
	}
}

// TestBootResumeFromTelegramKeepsTheWait: /resume of a pause from root
// during the phase boot says how to lift it without ending the wait.
func TestBootResumeFromTelegramKeepsTheWait(t *testing.T) {
	f := newFixture(t, ``, "")
	withReboot(f, "")
	f.stageNew("one")
	f.outbox()
	if err := f.env.Dir.Pause("set by root"); err != nil {
		t.Fatal(err)
	}
	f.requestKind(spool.RequestResume)
	f.run()
	ms := f.outbox()
	if !contains(ms, "To keep that wait, run as root: <code>rm ") || contains(ms, "pullgate status "+name+" --resume") {
		t.Fatalf("%+v", ms)
	}
	if ip := f.state().InProgress; !ip.Booting() {
		t.Fatalf("%+v", ip)
	}
}
