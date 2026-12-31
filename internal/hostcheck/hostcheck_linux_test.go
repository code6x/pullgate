package hostcheck

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/testgit"
)

func TestMain(m *testing.M) {
	syscall.Umask(0o077)
	os.Exit(m.Run())
}

// fx is a host with a fake check command: ctrl/exit is its exit status,
// ctrl/out its output, ctrl/sleep a time to sleep first. Each run adds a
// line to ctrl/runs.
type fx struct {
	t    *testing.T
	base string
	ctrl string
	r    *Runner
	now  time.Time
	logs *syncBuf
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newFx(t *testing.T, hc string) *fx {
	t.Helper()
	f := &fx{t: t, base: testgit.PrivateDir(t), now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC), logs: &syncBuf{}}
	f.ctrl = filepath.Join(f.base, "ctrl")
	for _, d := range []string{f.ctrl, filepath.Join(f.base, "bin"), filepath.Join(f.base, "state"), filepath.Join(f.base, "spool"), filepath.Join(f.base, "etc"), filepath.Join(f.base, "listener")} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	check := filepath.Join(f.base, "bin", "host-check.sh")
	c := f.ctrl
	script := "#!/bin/sh\necho run >> " + c + "/runs\n" +
		"[ -e " + c + "/sleep ] && sleep $(cat " + c + "/sleep)\n" +
		"[ -e " + c + "/out ] && cat " + c + "/out\n" +
		"exit $(cat " + c + "/exit 2>/dev/null || echo 0)\n"
	if err := os.WriteFile(check, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	toml := "owner_id = 1\nchat_id = 1\ninstances = [\"config-repo\"]\n[host_check]\ncommand = [\"" + check + "\"]\n" + hc
	lp := filepath.Join(f.base, "etc", "listener.toml")
	if err := os.WriteFile(lp, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Geteuid())
	lc, err := config.LoadListenerForUpdate(lp, uid)
	if err != nil {
		t.Fatal(err)
	}
	if err := lc.HostCheck.CheckFiles(uid); err != nil {
		t.Fatal(err)
	}
	f.r = &Runner{
		Cfg: lc.HostCheck, Instances: lc.Instances,
		AliveFile: filepath.Join(f.base, "listener", "alive"),
		StateBase: filepath.Join(f.base, "state"),
		Spool:     spool.Dirs{Base: filepath.Join(f.base, "spool"), Name: spool.HostName},
		Owners:    spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()},
		UID:       uid, Host: "example-host",
		Log:            slog.New(slog.NewTextHandler(f.logs, nil)),
		Now:            func() time.Time { return f.now },
		BootIDFile:     filepath.Join(f.ctrl, "boot_id"),
		UptimeFile:     filepath.Join(f.ctrl, "uptime"),
		ListenerActive: func(context.Context) bool { return true },
		LockWait:       2 * time.Second,
	}
	f.write("boot_id", "boot-1")
	f.write("uptime", "200000.12 100.00\n")
	if err := f.r.Prepare(); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fx) write(n, s string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.ctrl, n), []byte(s), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fx) set(exit int, out string) {
	f.write("exit", fmt.Sprint(exit))
	f.write("out", out)
}

func (f *fx) runs() int {
	b, _ := os.ReadFile(filepath.Join(f.ctrl, "runs"))
	return strings.Count(string(b), "run\n")
}

func (f *fx) run() Result {
	f.t.Helper()
	res, err := f.r.Run(context.Background())
	if err != nil {
		f.t.Fatalf("run: %v", err)
	}
	return res
}

func (f *fx) rec() *state.HostCheck {
	f.t.Helper()
	r, err := f.r.Dir().LoadHostCheck()
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

// notices reads and removes the outbox, as the listener would.
func (f *fx) notices() []string {
	f.t.Helper()
	files, err := f.r.Spool.ReadOutbox()
	if err != nil {
		f.t.Fatal(err)
	}
	var out []string
	for _, of := range files {
		if of.Err != nil {
			f.t.Fatal(of.Err)
		}
		if of.Message.Kind != spool.KindNotice {
			f.t.Fatalf("kind %q, want notice", of.Message.Kind)
		}
		out = append(out, of.Message.Text)
		_ = f.r.Spool.Done(of.Name)
	}
	return out
}

// later moves the clock past the interval.
func (f *fx) later() { f.now = f.now.Add(61 * time.Minute) }

// TestFirstRunOKSendsNothing: the first run after a boot with exit 0 is
// OK, with no notice: nothing changed for the owner.
func TestFirstRunOKSendsNothing(t *testing.T) {
	f := newFx(t, "")
	f.set(0, "")
	if r := f.run(); r != OK {
		t.Fatalf("run: %s", r)
	}
	rec := f.rec()
	if rec.Result != state.HostOK || rec.Trigger != TriggerFirst || rec.BootID != "boot-1" || rec.Exit != 0 {
		t.Fatalf("record %+v", rec)
	}
	if n := f.notices(); len(n) != 0 {
		t.Fatalf("notices %q", n)
	}
	// Not due: the interval has not passed, and no boot.
	if r := f.run(); r != NotDue || f.runs() != 1 {
		t.Fatalf("run: %s, %d runs", r, f.runs())
	}
	f.later()
	if r := f.run(); r != OK || f.runs() != 2 || f.rec().Trigger != TriggerTimer {
		t.Fatalf("run: %s, %d runs, %+v", r, f.runs(), f.rec())
	}
}

// TestProblemsOnceThenOKAgain: problems send one notice with the lines;
// the same problems again send nothing; new problems send one; the end
// of the problems sends one "OK again"; OK after that sends nothing.
func TestProblemsOnceThenOKAgain(t *testing.T) {
	f := newFx(t, "")
	f.set(1, "disk /var 96% full\nunit app.service failed <b>\n")
	if r := f.run(); r != Problems {
		t.Fatalf("run: %s", r)
	}
	n := f.notices()
	if len(n) != 1 || !strings.Contains(n[0], "PROBLEMS (2)") || !strings.Contains(n[0], "disk /var 96% full") ||
		!strings.Contains(n[0], "&lt;b&gt;") || !strings.Contains(n[0], "<b>example-host</b>") || strings.Contains(n[0], "after a boot") {
		t.Fatalf("notices %q", n)
	}
	f.later()
	f.run()
	if n := f.notices(); len(n) != 0 {
		t.Fatalf("the same problems sent again: %q", n)
	}
	f.set(1, "disk /var 97% full\n")
	f.later()
	f.run()
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "PROBLEMS (1)") || strings.Contains(n[0], "after a boot") {
		t.Fatalf("new problems: %q", n)
	}
	f.set(0, "")
	f.later()
	f.run()
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "OK again") {
		t.Fatalf("OK again: %q", n)
	}
	f.later()
	f.run()
	if n := f.notices(); len(n) != 0 {
		t.Fatalf("OK twice: %q", n)
	}
}

// TestOtherExitIsAFailedCheck: an exit other than 0 and 1 is "host check
// failed", with its last lines, once; a second failure with other output
// sends nothing.
func TestOtherExitIsAFailedCheck(t *testing.T) {
	f := newFx(t, "")
	f.set(3, "line 1\nline 2\nsome error\n")
	if r := f.run(); r != Failed {
		t.Fatalf("run: %s", r)
	}
	rec := f.rec()
	if rec.Result != state.HostFailed || rec.Exit != 3 || rec.Key != "failed" {
		t.Fatalf("record %+v", rec)
	}
	n := f.notices()
	if len(n) != 1 || !strings.Contains(n[0], "host check failed (exit 3)") || !strings.Contains(n[0], "some error") {
		t.Fatalf("notices %q", n)
	}
	f.set(2, "another error\n")
	f.later()
	f.run()
	if n := f.notices(); len(n) != 0 {
		t.Fatalf("a second failure sent again: %q", n)
	}
}

// TestTimeoutIsAFailedCheck: a check that runs past its timeout is
// killed, with its whole process group, and is a failed check.
func TestTimeoutIsAFailedCheck(t *testing.T) {
	f := newFx(t, "timeout = \"1s\"\n")
	f.write("sleep", "30")
	start := time.Now()
	if r := f.run(); r != Failed {
		t.Fatalf("run: %s", r)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("the timeout did not stop the check: %s", d)
	}
	rec := f.rec()
	if rec.Exit != -1 || !strings.Contains(rec.Text, "timed out after 1s") {
		t.Fatalf("record %+v", rec)
	}
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "timed out") {
		t.Fatalf("notices %q", n)
	}
}

// TestNoticesPerDay: at most notices_per_day notices in 24 hours; a
// notice held back by the limit goes out with a later run.
func TestNoticesPerDay(t *testing.T) {
	f := newFx(t, "notices_per_day = 1\n")
	f.set(1, "a\n")
	f.run()
	if n := f.notices(); len(n) != 1 {
		t.Fatalf("notices %q", n)
	}
	f.set(1, "b\n")
	f.later()
	f.run()
	if n := f.notices(); len(n) != 0 {
		t.Fatalf("over the limit: %q", n)
	}
	if rec := f.rec(); rec.SentKey == rec.Key {
		t.Fatal("a notice that was not sent counts as sent")
	}
	f.now = f.now.Add(24 * time.Hour)
	f.run()
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "b") {
		t.Fatalf("the held notice: %q", n)
	}
}

// TestIntervalOffHeldNoticeIsSentLater: with interval = "off", a notice
// that notices_per_day held back is sent by the first timer run with room
// for it, and the timer does not run the check while there is none.
func TestIntervalOffHeldNoticeIsSentLater(t *testing.T) {
	f := newFx(t, "interval = \"off\"\nnotices_per_day = 1\n")
	f.run() // the first run: OK, no notice
	f.write("boot_id", "boot-2")
	f.set(1, "a problem\n")
	if r := f.run(); r != Problems {
		t.Fatalf("run after a boot: %s", r)
	}
	if n := f.notices(); len(n) != 1 {
		t.Fatalf("notices %q", n)
	}
	f.now = f.now.Add(time.Hour)
	f.write("boot_id", "boot-3")
	f.set(0, "")
	if r := f.run(); r != OK {
		t.Fatalf("run after a boot: %s", r)
	}
	if n := f.notices(); len(n) != 0 {
		t.Fatalf("over the limit: %q", n)
	}
	runs := f.runs()
	f.now = f.now.Add(time.Hour)
	if r := f.run(); r != NotDue || f.runs() != runs {
		t.Fatalf("run: %s, %d runs; want not due while the limit holds", r, f.runs()-runs)
	}
	f.now = f.now.Add(23 * time.Hour)
	if r := f.run(); r != OK {
		t.Fatalf("run: %s, want a run once there is room", r)
	}
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "OK again") {
		t.Fatalf("the held notice: %q", n)
	}
	if r := f.run(); r != NotDue {
		t.Fatalf("run: %s, want not due once sent", r)
	}
}

// TestACutRunRunsAgain: a run that was cut (the unit was stopped, or the
// host went down) has no result. The next timer run runs the check again,
// with the same trigger, also with interval = "off" and after a boot run.
func TestACutRunRunsAgain(t *testing.T) {
	f := newFx(t, "interval = \"off\"\n")
	f.run() // the first run
	f.write("boot_id", "boot-2")
	f.set(1, "a problem\n")
	f.write("sleep", "30")
	before := f.runs()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := f.r.Run(ctx); done <- err }()
	for until := time.Now().Add(10 * time.Second); f.runs() == before; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("the check did not start")
		}
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a cut run must be an error")
	}
	if rec := f.rec(); rec.Result != state.HostStarted || rec.BootID != "boot-2" {
		t.Fatalf("record %+v", rec)
	}
	_ = os.Remove(filepath.Join(f.ctrl, "sleep"))
	if r := f.run(); r != Problems || f.rec().Trigger != TriggerBoot {
		t.Fatalf("run after a cut run: %s, %+v; want the boot run again", r, f.rec())
	}
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "(the first run after a boot)") {
		t.Fatalf("notices %q", n)
	}
	if r := f.run(); r != NotDue {
		t.Fatalf("run: %s, want not due once it has a result", r)
	}
}

// TestACheckThatIsAlwaysCut: after MaxCuts cut runs the check counts as
// failed, with one notice and no heartbeat ping, and the timer goes back to
// the interval: it does not run the check on every tick for ever.
func TestACheckThatIsAlwaysCut(t *testing.T) {
	f := newFx(t, "")
	b := withBeat(t, f, false)
	f.write("sleep", "30")
	cut := func() {
		t.Helper()
		before := f.runs()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { _, err := f.r.Run(ctx); done <- err }()
		for until := time.Now().Add(10 * time.Second); f.runs() == before; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(until) {
				t.Fatal("the check did not start")
			}
		}
		cancel()
		if err := <-done; err == nil {
			t.Fatal("a cut run must be an error")
		}
		f.now = f.now.Add(5 * time.Minute)
	}
	for range MaxCuts {
		cut()
	}
	if r := f.run(); r != Failed || f.runs() != MaxCuts {
		t.Fatalf("run: %s, %d runs; want failed with no new run", r, f.runs())
	}
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "were cut before they had a result") {
		t.Fatalf("notices %q", n)
	}
	if got := b.paths(); len(got) != 0 {
		t.Fatalf("requests %q, want none", got)
	}
	if r := f.run(); r != NotDue || f.runs() != MaxCuts {
		t.Fatalf("run: %s, %d runs; want not due", r, f.runs())
	}
	_ = os.Remove(filepath.Join(f.ctrl, "sleep"))
	f.later()
	if r := f.run(); r != OK || f.rec().Cuts != 0 {
		t.Fatalf("run: %s, %+v", r, f.rec())
	}
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "OK again") {
		t.Fatalf("notices %q", n)
	}
}

// TestACheckThatTakesTheHostDown: each run after a boot is cut by the next
// boot. After MaxCuts of them the check counts as failed, with a notice,
// and does not run after this boot; it runs after the next one.
func TestACheckThatTakesTheHostDown(t *testing.T) {
	f := newFx(t, "interval = \"off\"\n")
	f.run() // the first run
	rec := f.rec()
	rec.Trigger, rec.Result, rec.Cuts = TriggerBoot, state.HostStarted, MaxCuts-1
	if err := f.r.Dir().SaveHostCheck(rec); err != nil {
		t.Fatal(err)
	}
	f.write("boot_id", "boot-2")
	if r := f.run(); r != Failed || f.runs() != 1 || f.rec().BootID != "boot-2" {
		t.Fatalf("run: %s, %d runs, %+v", r, f.runs(), f.rec())
	}
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "were cut") {
		t.Fatalf("notices %q", n)
	}
	if r := f.run(); r != NotDue {
		t.Fatalf("run: %s", r)
	}
	f.write("boot_id", "boot-3")
	if r := f.run(); r != OK || f.runs() != 2 {
		t.Fatalf("run after the next boot: %s, %d runs", r, f.runs())
	}
}

// TestACutRunAfterAnApplyRunsAgain: the apply got no result of the cut
// run, so the timer runs the check and sends the result.
func TestACutRunAfterAnApplyRunsAgain(t *testing.T) {
	f := newFx(t, "")
	f.run() // the first run
	rec := f.rec()
	rec.RunAt, rec.Trigger, rec.Result, rec.Exit = f.now, TriggerApply+" config-repo", state.HostStarted, -1
	if err := f.r.Dir().SaveHostCheck(rec); err != nil {
		t.Fatal(err)
	}
	f.set(1, "a problem\n")
	if r := f.run(); r != Problems || f.rec().Trigger != TriggerTimer {
		t.Fatalf("run: %s, %+v", r, f.rec())
	}
	if n := f.notices(); len(n) != 1 {
		t.Fatalf("notices %q", n)
	}
}

// TestIntervalOffBrokenOutboxStops: with interval = "off", a notice that
// cannot be written is tried again, but each try counts against
// notices_per_day, so a broken outbox does not run the check on every
// tick of the timer.
func TestIntervalOffBrokenOutboxStops(t *testing.T) {
	f := newFx(t, "interval = \"off\"\nnotices_per_day = 2\n")
	f.run() // the first run: OK, no notice
	out := f.r.Spool.Outbox()
	if err := os.RemoveAll(out); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.write("boot_id", "boot-2")
	f.set(1, "a problem\n")
	before := f.runs()
	for range 5 {
		f.now = f.now.Add(5 * time.Minute)
		f.run()
	}
	if got := f.runs() - before; got != 2 {
		t.Fatalf("%d runs with a broken outbox, want 2 (the boot run and one try)", got)
	}
	if rec := f.rec(); rec.SentKey == rec.Key {
		t.Fatal("a notice that was not written counts as sent")
	}
}

// TestIntervalOffRunsOnlyAfterABoot: with interval = "off", the timer
// runs the check only once after each boot.
func TestIntervalOffRunsOnlyAfterABoot(t *testing.T) {
	f := newFx(t, "interval = \"off\"\n")
	f.run()
	f.now = f.now.Add(30 * 24 * time.Hour)
	if r := f.run(); r != NotDue {
		t.Fatalf("run: %s", r)
	}
	f.write("boot_id", "boot-2")
	f.set(1, "a problem\n")
	if r := f.run(); r != Problems || f.runs() != 2 || f.rec().Trigger != TriggerBoot {
		t.Fatalf("run after a boot: %s, %d runs", r, f.runs())
	}
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "(the first run after a boot)") {
		t.Fatalf("notices %q", n)
	}
}

// TestUnseenApplyResultIsSentWithIntervalOff: with interval = "off", a
// result of a run after an apply that the apply did not show makes the
// next timer run due, so its notice goes out; a shown one does not.
func TestUnseenApplyResultIsSentWithIntervalOff(t *testing.T) {
	f := newFx(t, "interval = \"off\"\n")
	f.run() // the first run
	f.set(1, "a problem\n")
	if _, err := f.r.AfterApply(context.Background(), "config-repo"); err != nil {
		t.Fatal(err)
	}
	if r := f.run(); r != Problems {
		t.Fatalf("run: %s, want a run for the unseen result", r)
	}
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "a problem") {
		t.Fatalf("notices %q", n)
	}
	if r := f.run(); r != NotDue {
		t.Fatalf("run: %s, want not due once sent", r)
	}
	f.set(1, "other\n")
	got, shown := f.message(3000)
	if !strings.Contains(got, "other") || shown == nil {
		t.Fatalf("message %q", got)
	}
	shown(context.Background())
	if r := f.run(); r != NotDue {
		t.Fatalf("run: %s, want not due: the apply showed it", r)
	}
}

// TestTimerInstanceListedTwice: an instance that listener.toml names
// twice does not make every timer run busy.
func TestTimerInstanceListedTwice(t *testing.T) {
	f := newFx(t, "")
	f.r.Instances = append(f.r.Instances, f.r.Instances...)
	sd := state.Dir{Path: filepath.Join(f.base, "state", "config-repo")}
	if err := os.MkdirAll(sd.Path, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := sd.Lock(true)
	if err != nil {
		t.Fatal(err)
	}
	if r := f.run(); r != Busy || f.runs() != 0 {
		t.Fatalf("run while its lock is held: %s, %d runs", r, f.runs())
	}
	if err := sd.Save(&state.State{Version: 1, InProgress: &state.InProgress{Phase: state.PhaseBoot, SHA: strings.Repeat("a", 40), Started: f.now}}); err != nil {
		t.Fatal(err)
	}
	_ = lock.Close()
	if r := f.run(); r != Busy || f.runs() != 0 {
		t.Fatalf("run during an apply: %s, %d runs", r, f.runs())
	}
	if err := sd.Save(&state.State{Version: 1}); err != nil {
		t.Fatal(err)
	}
	if r := f.run(); r != OK || f.runs() != 1 {
		t.Fatalf("run: %s, %d runs", r, f.runs())
	}
}

// TestTimerSkipsABusyInstance: a timer run never runs while an apply or
// a run of any instance holds its lock, or while an apply is in progress
// (also one that waits for its health after a boot). It tries again on
// the next timer run, also after a boot.
func TestTimerSkipsABusyInstance(t *testing.T) {
	f := newFx(t, "")
	sd := state.Dir{Path: filepath.Join(f.base, "state", "config-repo")}
	if err := os.MkdirAll(sd.Path, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := sd.Lock(true)
	if err != nil {
		t.Fatal(err)
	}
	if r := f.run(); r != Busy || f.runs() != 0 {
		t.Fatalf("run during an apply: %s, %d runs", r, f.runs())
	}
	_ = lock.Close()
	if err := sd.Save(&state.State{Version: 1, InProgress: &state.InProgress{Phase: state.PhaseBoot, SHA: strings.Repeat("a", 40), Started: f.now}}); err != nil {
		t.Fatal(err)
	}
	if r := f.run(); r != Busy || f.runs() != 0 {
		t.Fatalf("run before the health after a boot: %s, %d runs", r, f.runs())
	}
	// It may wait for ever, so the log says how to end it.
	for _, want := range []string{"pullgate status config-repo --resume", "remove the config config-repo.toml"} {
		if !strings.Contains(f.logs.String(), want) {
			t.Errorf("the log does not say %q:\n%s", want, f.logs.String())
		}
	}
	if err := sd.Save(&state.State{Version: 1}); err != nil {
		t.Fatal(err)
	}
	if r := f.run(); r != OK || f.rec().Trigger != TriggerFirst {
		t.Fatalf("run: %s, %+v", r, f.rec())
	}
}

// TestFirstRunOfANewInstance: an instance that never ran has no lock
// file. A timer run skips the check until Prepare made it: else the first
// run of the instance could apply while the check runs. After Prepare the
// check holds the lock, so the first run finds it busy.
func TestFirstRunOfANewInstance(t *testing.T) {
	f := newFx(t, "")
	sd := state.Dir{Path: filepath.Join(f.base, "state", "web")}
	f.r.Instances = append(f.r.Instances, "web")
	if r := f.run(); r != Busy || f.runs() != 0 {
		t.Fatalf("run with no lock file: %s, %d runs", r, f.runs())
	}
	if !strings.Contains(f.logs.String(), "instance web has no lock file yet") {
		t.Fatalf("log %s", f.logs)
	}
	if err := f.r.Prepare(); err != nil {
		t.Fatal(err)
	}
	f.write("sleep", "2")
	done := make(chan Result, 1)
	go func() { res, _ := f.r.Run(context.Background()); done <- res }()
	for until := time.Now().Add(10 * time.Second); f.runs() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("the check did not start")
		}
	}
	if err := sd.Ensure(); err != nil {
		t.Fatal(err)
	}
	l, err := sd.Lock(false) // the first run
	if err == nil {
		_ = l.Close()
	}
	if !errors.Is(err, state.ErrBusy) {
		t.Fatalf("the first run got its lock during the check (%v), want busy", err)
	}
	if r := <-done; r != OK {
		t.Fatalf("run: %s", r)
	}
}

// TestPrepareWithALockThatCannotBeMade: one broken state folder stops the
// timer runs, but not the runs after an apply.
func TestPrepareWithALockThatCannotBeMade(t *testing.T) {
	f := newFx(t, "")
	f.r.Instances = append(f.r.Instances, "web")
	if err := os.WriteFile(filepath.Join(f.base, "state", "web"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.r.Prepare(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.logs.String(), "make the lock file of an instance") {
		t.Fatalf("log %s", f.logs)
	}
	if r := f.run(); r != Busy || f.runs() != 0 {
		t.Fatalf("run: %s, %d runs", r, f.runs())
	}
	if r, err := f.r.AfterApply(context.Background(), "config-repo"); err != nil || r != OK {
		t.Fatalf("after apply: %s %v", r, err)
	}
}

// TestTimerSkipsWhileAnotherHostCheckRuns: the lock of the host check.
func TestTimerSkipsWhileAnotherHostCheckRuns(t *testing.T) {
	f := newFx(t, "")
	lock, err := f.r.Dir().Lock(true)
	if err != nil {
		t.Fatal(err)
	}
	if r := f.run(); r != Busy || f.runs() != 0 {
		t.Fatalf("run: %s", r)
	}
	if r, err := f.r.AfterApply(context.Background(), "config-repo"); err != nil || r != Busy {
		t.Fatalf("after apply: %s %v, want busy after LockWait", r, err)
	}
	_ = lock.Close()
}

// TestAfterApplyCountsAsSeen: the run after an apply takes no instance
// lock (its apply holds it), sends no notice (the message of the apply
// shows the result), and its result counts as seen: the timer does not
// send the same problems again. It counts as the run after a boot too.
func TestAfterApplyCountsAsSeen(t *testing.T) {
	f := newFx(t, "")
	sd := state.Dir{Path: filepath.Join(f.base, "state", "config-repo")}
	if err := os.MkdirAll(sd.Path, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := sd.Lock(true)
	if err != nil {
		t.Fatal(err)
	}
	f.set(1, "firewall rule missing\n")
	res, err := f.r.AfterApply(context.Background(), "config-repo")
	if err != nil || res != Problems {
		t.Fatalf("after apply: %s %v", res, err)
	}
	_ = lock.Close()
	if n := f.notices(); len(n) != 0 {
		t.Fatalf("notices %q", n)
	}
	rec := f.rec()
	if rec.Trigger != "apply config-repo" || rec.SentKey == rec.Key || rec.BootID != "boot-1" {
		t.Fatalf("record %+v: not seen until the apply has the result", rec)
	}
	got := Lines(rec, MessageLines)
	if !strings.HasPrefix(got, "⚠ host check: PROBLEMS (1)\n<pre>firewall rule missing</pre>") {
		t.Fatalf("lines %q", got)
	}
	// The apply got the result for its message.
	f.r.MarkShown(context.Background(), rec)
	if rec := f.rec(); rec.SentKey != rec.Key {
		t.Fatalf("record %+v: not marked as seen", rec)
	}
	f.later()
	f.run()
	if n := f.notices(); len(n) != 0 {
		t.Fatalf("the timer sent what the apply showed: %q", n)
	}
	if _, err := f.r.AfterApply(context.Background(), "../x"); err == nil {
		t.Fatal("a bad instance name was taken")
	}
}

// TestAfterApplyNotShownIsSent: when the apply did not get the result of
// its run (it gave up waiting, or the record changed), the result is not
// seen, and the next timer run sends it. A later run does not let an old
// MarkShown mark it either.
func TestAfterApplyNotShownIsSent(t *testing.T) {
	f := newFx(t, "")
	f.set(1, "firewall rule missing\n")
	if _, err := f.r.AfterApply(context.Background(), "config-repo"); err != nil {
		t.Fatal(err)
	}
	old := f.rec()
	f.later()
	f.set(1, "other problem\n")
	if _, err := f.r.AfterApply(context.Background(), "config-repo"); err != nil {
		t.Fatal(err)
	}
	f.r.MarkShown(context.Background(), old) // the owner saw only the old one
	if rec := f.rec(); rec.SentKey != old.Key || rec.SentKey == rec.Key {
		t.Fatalf("a stale result marked the record: %+v", rec)
	}
	f.later()
	f.run()
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "other problem") {
		t.Fatalf("notices %q", n)
	}
}

// TestOldProblemsAgainAfterAnOK: the owner saw the problems, then "OK" in
// the message of an apply. Before that message counts, a run after another
// apply, which no message on the first channel shows, finds the same
// problems again. The timer sends them: the owner saw "OK" last.
func TestOldProblemsAgainAfterAnOK(t *testing.T) {
	f := newFx(t, "")
	f.set(1, "firewall rule missing\n")
	f.run()
	if n := f.notices(); len(n) != 1 {
		t.Fatalf("notices %q", n)
	}
	f.later()
	f.set(0, "")
	_, shown := Message(context.Background(), f.r, "config-repo", 3000, func(ctx context.Context, _ string) error {
		_, err := f.r.AfterApply(ctx, "config-repo")
		return err
	})
	f.now = f.now.Add(time.Second)
	f.set(1, "firewall rule missing\n")
	if _, err := f.r.AfterApply(context.Background(), "other"); err != nil {
		t.Fatal(err)
	}
	shown(context.Background())
	f.later()
	f.run()
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "firewall rule missing") {
		t.Fatalf("notices %q", n)
	}
	// A message from before the last notice changes nothing.
	old := &state.HostCheck{RunAt: f.rec().SentAt.Add(-time.Minute), Key: "failed"}
	f.r.MarkShown(context.Background(), old)
	if rec := f.rec(); rec.SentKey != rec.Key {
		t.Fatalf("record %+v: an older message counts as the last one", rec)
	}
}

// TestMarksInTheOrderOfTheRuns: two applies close together. The older one
// marks its problems late, after the run of the newer one started. The OK of
// the newer one still counts as seen last, in both orders of the marks, so
// the same problems are sent when they come back.
func TestMarksInTheOrderOfTheRuns(t *testing.T) {
	for _, late := range []bool{false, true} {
		f := newFx(t, "")
		one := func(name string, exit int, out string) *state.HostCheck {
			f.now = f.now.Add(time.Second)
			f.set(exit, out)
			if _, err := f.r.AfterApply(context.Background(), name); err != nil {
				t.Fatal(err)
			}
			return f.rec()
		}
		marks := []*state.HostCheck{one("config-repo", 1, "firewall rule missing\n"), one("other", 0, "")}
		if late {
			marks[0], marks[1] = marks[1], marks[0]
		}
		for _, m := range marks {
			f.now = f.now.Add(time.Second)
			f.r.MarkShown(context.Background(), m)
		}
		if rec := f.rec(); rec.SentKey != "" {
			t.Fatalf("late %v: record %+v: the OK was seen last", late, rec)
		}
		f.later()
		f.set(1, "firewall rule missing\n")
		f.run()
		if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "firewall rule missing") {
			t.Fatalf("late %v: notices %q", late, n)
		}
	}
}

// TestLinesShowFirstFive: the message of an apply shows the first five
// lines of the problems, and the count of all.
func TestLinesShowFirstFive(t *testing.T) {
	f := newFx(t, "")
	var b strings.Builder
	for i := 1; i <= 8; i++ {
		fmt.Fprintf(&b, "problem %d\n", i)
	}
	f.set(1, b.String())
	if _, err := f.r.AfterApply(context.Background(), "config-repo"); err != nil {
		t.Fatal(err)
	}
	got := Lines(f.rec(), MessageLines)
	if !strings.Contains(got, "PROBLEMS (8)") || !strings.Contains(got, "problem 5") || strings.Contains(got, "problem 6") {
		t.Fatalf("lines %q", got)
	}
}

// TestMessage: the hook of an apply reads the fresh result of its unit
// run, and says so when there is none; neither is an error.
func TestMessage(t *testing.T) {
	f := newFx(t, "")
	f.set(0, "")
	got, _ := Message(context.Background(), f.r, "config-repo", 3000, func(ctx context.Context, unit string) error {
		if unit != "pullgate-host-check@config-repo.service" {
			t.Errorf("unit %q", unit)
		}
		_, err := f.r.AfterApply(ctx, "config-repo")
		return err
	})
	if got != "host check: OK" {
		t.Fatalf("message %q", got)
	}
	f.set(1, "a problem\n")
	got, shown := f.message(3000)
	if rec := f.rec(); !strings.Contains(got, "PROBLEMS (1)") || shown == nil || rec.SentKey == rec.Key {
		t.Fatalf("message %q, record %+v: not seen before the message is out", got, rec)
	}
	shown(context.Background())
	if rec := f.rec(); rec.SentKey != rec.Key {
		t.Fatalf("record %+v: the shown result must count as seen", rec)
	}
	// No room for the lines: only the first line, and not seen, so the
	// timer sends the lines.
	f.set(1, "a problem\nanother problem\n")
	got, shown = f.message(20)
	if rec := f.rec(); shown != nil || got != "⚠ host check: PROBLEMS (2) (the lines: pullgate status --host)" || rec.SentKey == rec.Key {
		t.Fatalf("message %q, record %+v", got, rec)
	}
	f.later()
	f.run()
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "another problem") {
		t.Fatalf("notices %q", n)
	}
	got, shown = Message(context.Background(), f.r, "other", 3000, func(context.Context, string) error { return fmt.Errorf("unit failed") })
	if !strings.Contains(got, "no result after this apply") || shown != nil {
		t.Fatalf("message %q", got)
	}
}

// message is the hook of an apply of config-repo whose unit runs.
func (f *fx) message(room int) (string, func(context.Context)) {
	return Message(context.Background(), f.r, "config-repo", room, func(ctx context.Context, _ string) error {
		_, err := f.r.AfterApply(ctx, "config-repo")
		return err
	})
}

// TestMessageAfterARunOfAnotherInstance: a run for another instance
// replaces the shared record before the apply reads its result. The apply
// still shows its own, and does not mark the other one as seen.
func TestMessageAfterARunOfAnotherInstance(t *testing.T) {
	f := newFx(t, "")
	got, shown := Message(context.Background(), f.r, "config-repo", 3000, func(ctx context.Context, _ string) error {
		f.set(1, "mine\n")
		if _, err := f.r.AfterApply(ctx, "config-repo"); err != nil {
			return err
		}
		f.now = f.now.Add(time.Second)
		f.set(1, "of the other\n")
		_, err := f.r.AfterApply(ctx, "other")
		return err
	})
	if !strings.Contains(got, "mine") || strings.Contains(got, "of the other") || shown == nil {
		t.Fatalf("message %q", got)
	}
	shown(context.Background())
	if rec := f.rec(); rec.Trigger != "apply other" || rec.SentKey == rec.Key {
		t.Fatalf("record %+v: the result of the other run was not shown", rec)
	}
	f.later()
	f.run()
	if n := f.notices(); len(n) != 1 || !strings.Contains(n[0], "of the other") {
		t.Fatalf("notices %q", n)
	}
}

// TestMessageTakesNoOldResult: the unit does not start, and there is a
// result of the same instance from this very second; or the unit was still
// running for an older apply. Neither is the result of this apply.
func TestMessageTakesNoOldResult(t *testing.T) {
	f := newFx(t, "")
	f.set(0, "")
	if got, _ := f.message(3000); got != "host check: OK" {
		t.Fatalf("message %q", got)
	}
	got, shown := Message(context.Background(), f.r, "config-repo", 3000, func(context.Context, string) error { return errors.New("no unit") })
	if !strings.Contains(got, "no result after this apply") || shown != nil {
		t.Fatalf("message %q", got)
	}
	got, shown = Message(context.Background(), f.r, "config-repo", 3000, func(context.Context, string) error {
		return f.r.Dir().SaveHostApply("config-repo", "ID-of-an-older-apply", f.rec())
	})
	if !strings.Contains(got, "no result after this apply") || shown != nil {
		t.Fatalf("message %q", got)
	}
	// The apply stops waiting while the check runs: no result file.
	if _, err := f.r.Dir().AskHostApply("config-repo"); err != nil {
		t.Fatal(err)
	}
	f.write("sleep", "1")
	before, done := f.runs(), make(chan error, 1)
	go func() { _, err := f.r.AfterApply(context.Background(), "config-repo"); done <- err }()
	for until := time.Now().Add(10 * time.Second); f.runs() == before; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("the check did not start")
		}
	}
	if err := f.r.Dir().DropHostApply("config-repo"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// A run that no apply waits for writes no result file, and nothing of
	// the applies above is left.
	if _, err := f.r.AfterApply(context.Background(), "config-repo"); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(f.r.Dir().Path, "apply-*")); len(left) != 0 {
		t.Fatalf("files left: %q", left)
	}
}

// TestRunAsRootOnlyInTheUnit is in cmd/pullgate. Here: the program of the
// check must stay a gate file at each run.
func TestUnsafeProgramIsAFailedCheck(t *testing.T) {
	f := newFx(t, "")
	if err := os.Chmod(f.r.Cfg.Command[0], 0o777); err != nil {
		t.Fatal(err)
	}
	if r := f.run(); r != Failed || f.runs() != 0 {
		t.Fatalf("run: %s, %d runs", r, f.runs())
	}
	if !strings.Contains(f.rec().Text, "not safe") {
		t.Fatalf("record %+v", f.rec())
	}
}

// TestStatus: the text of pullgate status --host.
func TestStatus(t *testing.T) {
	f := newFx(t, "")
	if got := Status(nil, &state.HostCheck{}); !strings.Contains(got, "none") {
		t.Fatalf("%q", got)
	}
	if got := Status(f.r.Cfg, f.rec()); !strings.Contains(got, "not run yet") || !strings.Contains(got, "heartbeat: not set") {
		t.Fatalf("%q", got)
	}
	f.set(1, "a problem\n")
	f.run()
	got := Status(f.r.Cfg, f.rec())
	if !strings.Contains(got, "PROBLEMS (1) since 2026-12-10 12:00 UTC") || !strings.Contains(got, "  a problem") || !strings.Contains(got, "timer: every 1h") {
		t.Fatalf("%q", got)
	}
}
