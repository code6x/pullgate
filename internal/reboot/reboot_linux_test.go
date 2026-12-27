package reboot

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/testgit"
)

const (
	inst   = "config-repo"
	owner  = "111"
	helper = "333" // an approver without reboot = true
	second = "444" // second-admin: reboot = true, no update = true
	bootA  = "aaaaaaaa-0000-4000-8000-000000000001"
	bootB  = "bbbbbbbb-0000-4000-8000-000000000002"
)

func TestMain(m *testing.M) {
	syscall.Umask(0o077)
	os.Exit(m.Run())
}

type fix struct {
	t     *testing.T
	r     *Rebooter
	sp    spool.Dirs
	dir   string
	now   time.Time
	mu    sync.Mutex
	ran   [][]string
	runFn func(ctx context.Context, argv []string) error
}

func newFix(t *testing.T) *fix {
	t.Helper()
	d := testgit.PrivateDir(t)
	f := &fix{t: t, dir: d, now: time.Date(2026, 12, 18, 7, 0, 0, 0, time.UTC)}
	for _, p := range []string{"state", "spool", "run"} {
		if err := os.Mkdir(filepath.Join(d, p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f.sp = spool.Dirs{Base: filepath.Join(d, "spool"), Name: spool.RebootName}
	own := spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}
	cfg := &config.Listener{Instances: []string{inst}, SpoolDir: f.sp.Base,
		Channels: []config.Channel{{Name: "telegram", Plugin: config.ChannelTelegram}},
		Approvers: []config.Approver{
			{Name: "owner", Channel: "telegram", ID: owner, Update: true, Reboot: true},
			{Name: "helper", Channel: "telegram", ID: helper},
			{Name: "second-admin", Channel: "telegram", ID: second, Reboot: true},
		}}
	f.r = &Rebooter{
		Cfg: cfg, StateBase: filepath.Join(d, "state"), UID: uint32(os.Geteuid()), Host: "example-host",
		Channels:   []Channel{{Name: "telegram", Spool: f.sp, Owners: own}},
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:        func() time.Time { return f.now },
		BootIDFile: filepath.Join(d, "run", "boot_id"), UptimeFile: filepath.Join(d, "run", "uptime"),
		RequiredFile: filepath.Join(d, "run", "reboot-required"), PkgsFile: filepath.Join(d, "run", "reboot-required.pkgs"),
		LockWait: 300 * time.Millisecond, DownWait: 200 * time.Millisecond, SentWait: 10 * time.Millisecond,
	}
	f.r.Command = func(ctx context.Context, argv []string) error {
		f.mu.Lock()
		f.ran = append(f.ran, argv)
		fn := f.runFn
		f.mu.Unlock()
		if fn != nil {
			return fn(ctx, argv)
		}
		return nil
	}
	f.write("boot_id", bootA+"\n")
	f.write("uptime", "2000000.12 100.00\n")
	// The instance ran once: it has its state folder and its lock.
	sd := state.Dir{Path: filepath.Join(f.r.StateBase, inst)}
	if err := os.Mkdir(sd.Path, 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := sd.Lock(false)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	if err := f.r.ensure(); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fix) write(name, s string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, "run", name), []byte(s), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// run is one start of pullgate reboot.
func (f *fix) run(ctx context.Context) Result {
	f.t.Helper()
	res, err := f.r.Run(ctx)
	if err != nil {
		f.t.Fatalf("run: %v", err)
	}
	return res
}

// out takes the messages of the outbox, in order.
func (f *fix) out() []spool.Message {
	f.t.Helper()
	fs, err := f.sp.ReadOutbox()
	if err != nil {
		f.t.Fatal(err)
	}
	var ms []spool.Message
	for _, o := range fs {
		if o.Err != nil {
			f.t.Fatalf("a bad outbox file: %v", o.Err)
		}
		ms = append(ms, o.Message)
		if err := f.sp.Done(o.Name); err != nil {
			f.t.Fatal(err)
		}
	}
	return ms
}

func (f *fix) request(approver string) {
	f.t.Helper()
	if err := f.sp.WriteCheck(approver); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fix) tap(code, action, approver string) {
	f.t.Helper()
	if err := f.sp.WriteApproval(spool.Approval{QuestionID: code, Action: action, Approver: approver}); err != nil {
		f.t.Fatal(err)
	}
}

// ask sends /reboot of the approver and returns the question.
func (f *fix) ask(approver string) spool.Message {
	f.t.Helper()
	f.request(approver)
	if res := f.run(context.Background()); res != ResAsked {
		f.t.Fatalf("want a question, got %s", res)
	}
	ms := f.out()
	if len(ms) != 1 || ms[0].Kind != spool.KindAsk || len(ms[0].Code) != 22 {
		f.t.Fatalf("want one question: %+v", ms)
	}
	return ms[0]
}

func (f *fix) state() *State {
	f.t.Helper()
	st, err := f.r.load()
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

func (f *fix) commands() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ran)
}

func has(m spool.Message, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(m.Text, p) {
			return false
		}
	}
	return true
}

// TestRebootWithATap: /reboot of the second admin, the question, Reboot
// now: the marker with the boot ID, "Rebooting now", then the reboot
// command of listener.toml; after the boot one "Up again" (DESIGN.md
// section 33).
func TestRebootWithATap(t *testing.T) {
	f := newFix(t)
	f.write("reboot-required", "*** System restart required ***\n")
	f.write("reboot-required.pkgs", "linux-image-generic\nlibc6\nlibc6\n")
	f.r.Cfg.Reboot.Command = []string{"/usr/sbin/shutdown", "-r", "now"}
	q := f.ask(second)
	if !has(q, "example-host", "Reboot this host?", "Asked by <b>second-admin</b>", "Reboot needed: yes (linux-image-generic, libc6)", "Instances: all idle", "Uptime: 23 days", "at most until 07:10 UTC, then reboots with <code>/usr/sbin/shutdown -r now</code>") {
		t.Fatalf("the question: %s", q.Text)
	}
	if !q.Expires.Equal(f.now.Add(QuestionTTL)) {
		t.Fatalf("the question expires in 10 minutes: %v", q.Expires)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var markerAtRun *Marker
	f.runFn = func(context.Context, []string) error {
		// The marker is on the disk before the command runs.
		st, err := f.r.load()
		if err == nil {
			markerAtRun = st.Marker
		}
		cancel() // systemd stops the unit: the host goes down
		return nil
	}
	f.now = f.now.Add(time.Minute)
	f.tap(q.Code, "apply", owner)
	if res := f.run(ctx); res != ResRebooting {
		t.Fatalf("want rebooting, got %s", res)
	}
	if got := f.commands(); len(got) != 1 || strings.Join(got[0], " ") != "/usr/sbin/shutdown -r now" {
		t.Fatalf("the reboot command of listener.toml: %q", got)
	}
	if markerAtRun == nil || markerAtRun.BootID != bootA || markerAtRun.By != "second-admin" || markerAtRun.Tapped != "owner" {
		t.Fatalf("the marker before the command: %+v", markerAtRun)
	}
	ms := f.out()
	if len(ms) != 1 || ms[0].Kind != spool.KindReply || !has(ms[0], "Rebooting now", "Asked by <b>second-admin</b>", "tapped by <b>owner</b>") {
		t.Fatalf("Rebooting now: %+v", ms)
	}
	if st := f.state(); st.Question != nil || st.Marker == nil {
		t.Fatalf("the question is closed, the marker stays: %+v", st)
	}
	// After the boot: a new boot ID, 40 s of uptime, 100 s after the
	// marker. The reboot took 60 s.
	f.write("boot_id", bootB+"\n")
	f.write("uptime", "40.00 10.00\n")
	_ = os.Remove(filepath.Join(f.dir, "run", "reboot-required"))
	f.now = f.now.Add(100 * time.Second)
	if res := f.run(context.Background()); res != ResUp {
		t.Fatalf("want up again, got %s", res)
	}
	ms = f.out()
	if len(ms) != 1 || ms[0].Kind != spool.KindNotice || !has(ms[0], "Up again", "after 60 s", "Asked by <b>second-admin</b>", "tapped by <b>owner</b>", "Reboot needed: no", "Instances: all idle") {
		t.Fatalf("Up again: %+v", ms)
	}
	if strings.Contains(ms[0].Text, "host check") {
		t.Fatalf("no host check line without [host_check]: %s", ms[0].Text)
	}
	if st := f.state(); st.Marker != nil || st.Last == nil || st.Last.Up.IsZero() {
		t.Fatalf("the marker is gone, the last reboot is kept: %+v", st)
	}
	// Only one "Up again".
	f.now = f.now.Add(5 * time.Minute)
	if res := f.run(context.Background()); res != ResNothing || len(f.out()) != 0 {
		t.Fatalf("a second run sends nothing: %s", res)
	}
	if !strings.Contains(f.r.Status(f.state()), "last reboot: ") {
		t.Fatal("pullgate status --reboot shows the last reboot")
	}
}

// TestRebootDefaultCommand: without reboot.command, the command is
// systemctl reboot.
func TestRebootDefaultCommand(t *testing.T) {
	if a := Argv(&config.Listener{}); len(a) != 2 || !strings.HasSuffix(a[0], "/systemctl") || a[1] != "reboot" {
		t.Fatalf("the default: %q", a)
	}
	if a := Argv(&config.Listener{Reboot: config.Reboot{Command: []string{"/sbin/reboot"}}}); !slices.Equal(a, []string{"/sbin/reboot"}) {
		t.Fatalf("the config: %q", a)
	}
}

// TestRequestsThatDoNotCount: a request of an approver without reboot =
// true, of a stranger, of another command, or with more text, asks
// nothing.
func TestRequestsThatDoNotCount(t *testing.T) {
	f := newFix(t)
	for name, write := range map[string]func(){
		"no reboot = true": func() { f.request(helper) },
		"a stranger":       func() { f.request("999") },
		"another command": func() {
			_ = os.WriteFile(filepath.Join(f.sp.CheckDir(), spool.CheckFile), []byte(`{"command":"update","approvers":["444"]}`+"\n"), 0o600)
		},
		"a command in the file": func() {
			_ = os.WriteFile(filepath.Join(f.sp.CheckDir(), spool.CheckFile), []byte(`{"command":"reboot","approvers":["444"],"argv":["/bin/sh"]}`+"\n"), 0o600)
		},
		"another file name": func() {
			_ = os.WriteFile(filepath.Join(f.sp.CheckDir(), "shutdown"), []byte(`{"command":"reboot","approvers":["444"]}`+"\n"), 0o600)
		},
	} {
		write()
		if res := f.run(context.Background()); res != ResNothing {
			t.Errorf("%s: %s", name, res)
		}
		if ms := f.out(); len(ms) != 0 {
			t.Errorf("%s: messages %+v", name, ms)
		}
		if f.sp.HasCheck() {
			t.Errorf("%s: the file must be removed", name)
		}
	}
	if st := f.state(); st.Question != nil || !st.AskedAt.IsZero() {
		t.Fatalf("no question: %+v", st)
	}
	// Without a loaded listener.toml, nothing counts.
	f.r.Reload = func() (*config.Listener, string) { return nil, config.LevelSigned }
	f.request(owner)
	if res := f.run(context.Background()); res != ResNothing || len(f.out()) != 0 {
		t.Fatalf("no config: %s", res)
	}
}

// TestDecisionsThatDoNotCount: a tap of an approver without reboot =
// true, a stranger, an unknown action, a signed decision or a wrong code
// reboots nothing; the question stays open for the others.
func TestDecisionsThatDoNotCount(t *testing.T) {
	f := newFix(t)
	q := f.ask(second)
	f.tap(q.Code, "apply", helper)
	f.tap(q.Code, "apply", "999")
	f.tap(q.Code, "poweroff", owner)
	if err := f.sp.WriteApproval(spool.Approval{QuestionID: q.Code, Action: "apply", Approver: owner, Evidence: []byte(`{"x":1}`)}); err != nil {
		t.Fatal(err)
	}
	if res := f.run(context.Background()); res != ResNothing {
		t.Fatalf("got %s", res)
	}
	if len(f.commands()) != 0 || f.state().Question == nil || f.state().Marker != nil {
		t.Fatal("nothing rebooted, the question stays open")
	}
	_ = f.out()
	f.tap(strings.Repeat("x", 22), "apply", owner)
	f.run(context.Background())
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "closed", "Nothing was rebooted") || len(f.commands()) != 0 {
		t.Fatalf("a wrong code: %+v", ms)
	}
	// A decision on a channel that did not get the question.
	f.r.Channels = append(f.r.Channels, Channel{Name: "other", Spool: spool.Dirs{Base: filepath.Join(f.dir, "spool2"), Name: spool.RebootName}, Owners: f.r.Channels[0].Owners})
	f.r.Cfg.Approvers = append(f.r.Cfg.Approvers, config.Approver{Name: "owner", Channel: "other", ID: owner, Reboot: true})
	if err := os.Mkdir(filepath.Join(f.dir, "spool2"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := f.r.ensure(); err != nil {
		t.Fatal(err)
	}
	if err := f.r.Channels[1].Spool.WriteApproval(spool.Approval{QuestionID: q.Code, Action: "apply", Approver: owner}); err != nil {
		t.Fatal(err)
	}
	f.run(context.Background())
	if len(f.commands()) != 0 || f.state().Question == nil {
		t.Fatal("a decision from a channel without the question reboots nothing")
	}
}

// TestCancel: Cancel closes the question; nothing runs. A Cancel in the
// same batch as Reboot now wins.
func TestCancel(t *testing.T) {
	f := newFix(t)
	q := f.ask(second)
	f.tap(q.Code, "apply", owner)
	f.tap(q.Code, "skip", second)
	if res := f.run(context.Background()); res != ResCancelled {
		t.Fatalf("got %s", res)
	}
	if len(f.commands()) != 0 || f.state().Question != nil || f.state().Marker != nil {
		t.Fatal("nothing rebooted")
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "Cancelled by <b>second-admin</b>", "Nothing was rebooted") {
		t.Fatalf("cancel: %+v", ms)
	}
}

// TestRateLimitAndExpiry: at most one question in 10 minutes; the
// question expires after 10 minutes, and a tap after it reboots nothing.
func TestRateLimitAndExpiry(t *testing.T) {
	f := newFix(t)
	q := f.ask(second)
	// While it is open, a second /reboot points to it.
	f.now = f.now.Add(time.Minute)
	f.request(owner)
	f.run(context.Background())
	if ms := f.out(); len(ms) != 1 || ms[0].Kind != spool.KindReply || !has(ms[0], "open already") {
		t.Fatalf("a second /reboot: %+v", ms)
	}
	// It expires after 10 minutes.
	f.now = f.now.Add(9 * time.Minute)
	f.run(context.Background())
	if ms := f.out(); len(ms) != 1 || ms[0].Kind != spool.KindEdit || !has(ms[0], "Expired", "Nothing was rebooted") || strings.Count(ms[0].Text, "reboot of the host") != 1 {
		t.Fatalf("expiry: %+v", ms)
	}
	f.tap(q.Code, "apply", owner)
	f.run(context.Background())
	if len(f.commands()) != 0 {
		t.Fatal("a tap after the expiry reboots nothing")
	}
	_ = f.out()
	// A new question after a cancel, within 10 minutes: refused once
	// with a notice, then silent for a minute.
	f.now = f.now.Add(time.Minute)
	q = f.ask(owner)
	f.tap(q.Code, "skip", owner)
	f.run(context.Background())
	_ = f.out()
	f.now = f.now.Add(2 * time.Minute)
	f.request(owner)
	if res := f.run(context.Background()); res != ResNothing {
		t.Fatalf("got %s", res)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "at most once in 10 minutes") {
		t.Fatalf("the limit: %+v", ms)
	}
	f.now = f.now.Add(10 * time.Second)
	f.request(owner)
	f.run(context.Background())
	if ms := f.out(); len(ms) != 0 {
		t.Fatalf("the limit notice at most once a minute: %+v", ms)
	}
	f.now = f.now.Add(8 * time.Minute)
	f.ask(owner)
}

// TestRebootRateLimit: a second reboot within 10 minutes of the last one
// is refused, also after a question was asked.
func TestRebootRateLimit(t *testing.T) {
	f := newFix(t)
	st := f.state()
	st.RebootAt = f.now.Add(-5 * time.Minute)
	if err := f.r.save(st); err != nil {
		t.Fatal(err)
	}
	q := f.ask(owner)
	f.tap(q.Code, "apply", owner)
	if res := f.run(context.Background()); res != ResRefused {
		t.Fatalf("got %s", res)
	}
	if len(f.commands()) != 0 || f.state().Marker != nil {
		t.Fatal("refused: nothing ran")
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "Not rebooted", "less than 10 minutes ago") {
		t.Fatalf("the reply: %+v", ms)
	}
}

// TestRunningApplyIsWaitedForOrRefused: Reboot now waits for the lock of
// a running apply; after LockWait it refuses, with no marker and no
// command. When the apply ends in time, it reboots.
func TestRunningApplyIsWaitedForOrRefused(t *testing.T) {
	f := newFix(t)
	sd := state.Dir{Path: filepath.Join(f.r.StateBase, inst)}
	l, err := sd.Lock(false)
	if err != nil {
		t.Fatal(err)
	}
	q := f.ask(owner)
	if !has(q, "busy (a run or an apply)") {
		t.Fatalf("the question shows the busy instance: %s", q.Text)
	}
	f.tap(q.Code, "apply", owner)
	if res := f.run(context.Background()); res != ResRefused {
		t.Fatalf("got %s", res)
	}
	if len(f.commands()) != 0 || f.state().Marker != nil {
		t.Fatal("refused: nothing ran, no marker")
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "Not rebooted", "instance config-repo is still busy") {
		t.Fatalf("the reply: %+v", ms)
	}
	// The apply ends within the wait: the reboot goes on.
	f.now = f.now.Add(11 * time.Minute)
	q = f.ask(owner)
	f.tap(q.Code, "apply", owner)
	f.r.LockWait = 5 * time.Second
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = l.Close()
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.runFn = func(context.Context, []string) error { cancel(); return nil }
	if res := f.run(ctx); res != ResRebooting {
		t.Fatalf("got %s", res)
	}
	if len(f.commands()) != 1 {
		t.Fatal("the reboot ran after the apply")
	}
}

// TestUnlistedInstanceIsLocked: an instance that listener.toml does not
// list, but that has a config or ran once, is locked too, and shown.
func TestUnlistedInstanceIsLocked(t *testing.T) {
	for _, how := range []string{"config", "state"} {
		f := newFix(t)
		f.r.ConfigDir = filepath.Join(f.dir, "etc")
		if err := os.Mkdir(f.r.ConfigDir, 0o700); err != nil {
			t.Fatal(err)
		}
		sd := state.Dir{Path: filepath.Join(f.r.StateBase, "web")}
		if err := os.Mkdir(sd.Path, 0o700); err != nil {
			t.Fatal(err)
		}
		if how == "config" {
			if err := os.WriteFile(filepath.Join(f.r.ConfigDir, "web.toml"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		l, err := sd.Lock(false)
		if err != nil {
			t.Fatal(err)
		}
		q := f.ask(owner)
		if !has(q, "<b>web</b>: busy") {
			t.Fatalf("%s: the question shows the unlisted instance: %s", how, q.Text)
		}
		f.tap(q.Code, "apply", owner)
		if res := f.run(context.Background()); res != ResRefused || len(f.commands()) != 0 {
			t.Fatalf("%s: got %s", how, res)
		}
		if ms := f.out(); len(ms) != 1 || !has(ms[0], "instance web is still busy") {
			t.Fatalf("%s: the reply: %+v", how, ms)
		}
		_ = l.Close()
	}
}

// TestFirstRunCannotStartDuringTheReboot: an instance that never ran has
// no lock file. Root makes it and holds it while the reboot command runs,
// so the first run of the instance cannot start and be cut.
func TestFirstRunCannotStartDuringTheReboot(t *testing.T) {
	for _, how := range []string{"listed", "config", "folder"} {
		t.Run(how, func(t *testing.T) {
			f := newFix(t)
			sd := state.Dir{Path: filepath.Join(f.r.StateBase, "web")}
			switch how {
			case "listed":
				f.r.Cfg.Instances = append(f.r.Cfg.Instances, "web")
			case "config":
				f.r.ConfigDir = filepath.Join(f.dir, "etc")
				if err := os.Mkdir(f.r.ConfigDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(f.r.ConfigDir, "web.toml"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			case "folder":
				if err := os.Mkdir(sd.Path, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			var first error
			f.runFn = func(context.Context, []string) error {
				if first = sd.Ensure(); first != nil {
					return nil
				}
				var l *os.File
				if l, first = sd.Lock(false); first == nil { // its first run
					_ = l.Close()
				}
				return nil
			}
			f.tap(f.ask(owner).Code, "apply", owner)
			f.run(context.Background())
			if len(f.commands()) != 1 {
				t.Fatalf("%d reboot commands, want 1", len(f.commands()))
			}
			if !errors.Is(first, state.ErrBusy) {
				t.Fatalf("the first run got its lock during the reboot (%v), want busy", first)
			}
		})
	}
}

// TestNoRebootWhenALockFileCannotBeMade: without the lock of an instance
// root cannot keep its first run out, so it reboots nothing.
func TestNoRebootWhenALockFileCannotBeMade(t *testing.T) {
	f := newFix(t)
	f.r.Cfg.Instances = append(f.r.Cfg.Instances, "web")
	if err := os.WriteFile(filepath.Join(f.r.StateBase, "web"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.tap(f.ask(owner).Code, "apply", owner)
	if res := f.run(context.Background()); res != ResRefused || len(f.commands()) != 0 {
		t.Fatalf("got %s, %d commands", res, len(f.commands()))
	}
	if ms := f.out(); len(ms) == 0 || !has(ms[len(ms)-1], "the lock of instance web cannot be") {
		t.Fatalf("the reply: %+v", ms)
	}
}

// TestAnInstanceAddedWhileRootWaits: an instance that an add or a
// bootstrap finished while the reboot waited for its lock is locked too,
// so an apply of it holds the reboot back.
func TestAnInstanceAddedWhileRootWaits(t *testing.T) {
	for _, c := range []struct {
		dir   string // the lock that root waits for
		added string // the folder that gets a busy lock meanwhile
		what  string
	}{
		{spool.AddName, "web", "instance web"},
		{spool.SelfName, "web", "instance web"},
		{spool.SelfName, spool.AddName, "an add of an instance"},
		{spool.SelfName, state.UpdateRun, "an update of pullgate"},
	} {
		dir := c.dir
		f := newFix(t)
		f.r.LockWait = 2 * time.Second
		nd := state.Dir{Path: filepath.Join(f.r.StateBase, c.added)}
		q := f.ask(owner)
		f.tap(q.Code, "apply", owner)
		held := f.holdLater(dir)
		done := make(chan error, 1)
		var web *os.File
		go func() {
			l := <-held
			time.Sleep(400 * time.Millisecond)
			err := os.Mkdir(nd.Path, 0o700)
			if err == nil {
				web, err = nd.Lock(false) // its first run
			}
			_ = l.Close()
			done <- err
		}()
		res := f.run(context.Background())
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		_ = web.Close()
		if res != ResRefused || len(f.commands()) != 0 {
			t.Fatalf("%s: got %s", dir, res)
		}
		if ms := f.out(); len(ms) == 0 || !has(ms[len(ms)-1], c.what+" is still busy") {
			t.Fatalf("%+v: the reply: %+v", c, ms)
		}
	}
}

// TestANewAddThatWaitsForTheUpdates: an add that starts while root waits
// for the lock of the updates takes that lock too. Root lets its locks go,
// so the add ends, and then root reboots.
func TestANewAddThatWaitsForTheUpdates(t *testing.T) {
	f := newFix(t)
	f.r.LockWait = 10 * time.Second
	up := state.Dir{Path: filepath.Join(f.r.StateBase, spool.SelfName)}
	add := state.Dir{Path: filepath.Join(f.r.StateBase, spool.AddName)}
	q := f.ask(owner)
	f.tap(q.Code, "apply", owner)
	held := f.holdLater(spool.SelfName)
	done := make(chan error, 1)
	go func() {
		done <- func() error {
			l := <-held
			time.Sleep(400 * time.Millisecond)
			if err := os.Mkdir(add.Path, 0o700); err != nil {
				return err
			}
			al, err := add.Lock(false)
			if err != nil {
				return err
			}
			defer func() { _ = al.Close() }()
			_ = l.Close()
			time.Sleep(300 * time.Millisecond) // root takes the lock of the updates
			for until := time.Now().Add(5 * time.Second); time.Now().Before(until); time.Sleep(5 * time.Millisecond) {
				if ul, err := up.Lock(false); err == nil {
					return ul.Close()
				}
			}
			return errors.New("the add never got the lock of the updates")
		}()
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.runFn = func(context.Context, []string) error { cancel(); return nil }
	res := f.run(ctx)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if res != ResRebooting || len(f.commands()) != 1 {
		t.Fatalf("got %s, commands %v", res, f.commands())
	}
}

// TestAConfigApplyThatWaitsForAnInstance: the apply of a config instance
// holds its own lock and waits for the other instances. Root holds none of
// them while it waits for the config instance, so the apply ends, and then
// root reboots.
func TestAConfigApplyThatWaitsForAnInstance(t *testing.T) {
	f := newFix(t)
	f.r.LockWait = 10 * time.Second
	app := state.Dir{Path: filepath.Join(f.r.StateBase, "app")} // before config-repo
	if err := os.Mkdir(app.Path, 0o700); err != nil {
		t.Fatal(err)
	}
	q := f.ask(owner)
	f.tap(q.Code, "apply", owner)
	own, err := state.Dir{Path: filepath.Join(f.r.StateBase, inst)}.Lock(false)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		defer func() { _ = own.Close() }()
		time.Sleep(300 * time.Millisecond) // root waits for config-repo
		for until := time.Now().Add(3 * time.Second); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
			if l, err := app.Lock(false); err == nil {
				done <- l.Close()
				return
			}
		}
		done <- errors.New("the apply never got the lock of the instance app")
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.runFn = func(context.Context, []string) error { cancel(); return nil }
	res := f.run(ctx)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if res != ResRebooting || len(f.commands()) != 1 {
		t.Fatalf("got %s, commands %v", res, f.commands())
	}
}

// TestManyInstancesFit: a long list of busy instances is cut.
func TestManyInstancesFit(t *testing.T) {
	f := newFix(t)
	for i := range 30 {
		sd := state.Dir{Path: filepath.Join(f.r.StateBase, "app-"+strings.Repeat("x", 20)+string(rune('a'+i%26))+string(rune('a'+i/26)))}
		if err := os.Mkdir(sd.Path, 0o700); err != nil {
			t.Fatal(err)
		}
		_ = sd.Pause("test")
		l, _ := sd.Lock(false)
		_ = l.Close()
	}
	q := f.ask(owner)
	if !has(q, "and 20 more") || len(q.Text) > 3000 {
		t.Fatalf("the list is cut: %d %s", len(q.Text), q.Text)
	}
}

// TestRebootsPerDay: at most MaxRebootsPerDay reboots in 24 hours, also
// when each one is 10 minutes after the last.
func TestRebootsPerDay(t *testing.T) {
	f := newFix(t)
	st := f.state()
	for i := range MaxRebootsPerDay {
		st.Reboots = append(st.Reboots, f.now.Add(-time.Duration(23-i)*time.Hour))
	}
	if err := f.r.save(st); err != nil {
		t.Fatal(err)
	}
	q := f.ask(owner)
	f.tap(q.Code, "apply", owner)
	if res := f.run(context.Background()); res != ResRefused || len(f.commands()) != 0 {
		t.Fatalf("got %s", res)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "at most 3 reboots in 24 hours") {
		t.Fatalf("the reply: %+v", ms)
	}
	// An hour later the oldest is more than a day old.
	f.now = f.now.Add(time.Hour + time.Minute)
	q = f.ask(owner)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.runFn = func(context.Context, []string) error { cancel(); return nil }
	f.tap(q.Code, "apply", owner)
	if res := f.run(ctx); res != ResRebooting {
		t.Fatalf("got %s", res)
	}
	if n := len(f.state().Reboots); n != MaxRebootsPerDay {
		t.Fatalf("the old ones are dropped: %d", n)
	}
}

// TestCommandOutputIsCapped: the output of the reboot command is kept up
// to its cap.
func TestCommandOutputIsCapped(t *testing.T) {
	c := &capBuf{max: 10}
	for range 3 {
		if n, err := c.Write([]byte("0123456789")); n != 10 || err != nil {
			t.Fatal(n, err)
		}
	}
	if string(c.b) != "0123456789" {
		t.Fatalf("%q", c.b)
	}
}

// TestApplyInProgressIsRefused: an apply in progress or cut off (also one
// staged for a boot) refuses the reboot.
func TestApplyInProgressIsRefused(t *testing.T) {
	f := newFix(t)
	sd := state.Dir{Path: filepath.Join(f.r.StateBase, inst)}
	st, _ := sd.Load()
	st.InProgress = &state.InProgress{Phase: state.PhaseApply, SHA: strings.Repeat("a", 40), OldSHA: strings.Repeat("b", 40), Started: f.now}
	if err := sd.Save(st); err != nil {
		t.Fatal(err)
	}
	q := f.ask(owner)
	if !has(q, "an apply is in progress") {
		t.Fatalf("the question shows it: %s", q.Text)
	}
	f.tap(q.Code, "apply", owner)
	if res := f.run(context.Background()); res != ResRefused || len(f.commands()) != 0 {
		t.Fatalf("got %s", res)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "in progress, or was cut off") {
		t.Fatalf("the reply: %+v", ms)
	}
}

// TestUpdateAddAndHostCheckLocks: a running update of pullgate, add of an
// instance or host check holds the reboot back too.
func TestUpdateAddAndHostCheckLocks(t *testing.T) {
	for dir, what := range map[string]string{
		spool.SelfName: "an update of pullgate", state.UpdateRun: "an update of pullgate",
		spool.AddName: "an add of an instance", state.HostDirName: "the host check",
	} {
		f := newFix(t)
		f.r.LockWait = 2 * time.Second
		q := f.ask(owner)
		f.tap(q.Code, "apply", owner)
		held := f.holdLater(dir)
		if res := f.run(context.Background()); res != ResRefused || len(f.commands()) != 0 {
			t.Fatalf("%s: got %s", dir, res)
		}
		if ms := f.out(); len(ms) != 1 || !has(ms[0], what+" is still busy") {
			t.Fatalf("%s: the reply: %+v", dir, ms)
		}
		_ = (<-held).Close()
	}
}

// TestCommandFails: a failed reboot command clears the marker and says
// so.
func TestCommandFails(t *testing.T) {
	f := newFix(t)
	f.runFn = func(context.Context, []string) error { return errors.New("exit status 1") }
	q := f.ask(owner)
	f.tap(q.Code, "apply", owner)
	if res := f.run(context.Background()); res != ResFailed {
		t.Fatalf("got %s", res)
	}
	if f.state().Marker != nil {
		t.Fatal("no marker after a failed command")
	}
	ms := f.out()
	if len(ms) != 2 || !has(ms[1], "The reboot command failed", "Nothing was rebooted", "Fix") {
		t.Fatalf("the reply: %+v", ms)
	}
	// The next boot sends no "Up again".
	f.write("boot_id", bootB)
	f.now = f.now.Add(time.Hour)
	if res := f.run(context.Background()); res != ResNothing || len(f.out()) != 0 {
		t.Fatalf("no Up again: %s", res)
	}
}

// TestStoppedWhileTheCommandRuns: when systemd stops the unit while the
// reboot command runs (the shutdown), the marker stays for "Up again".
func TestStoppedWhileTheCommandRuns(t *testing.T) {
	f := newFix(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.runFn = func(context.Context, []string) error { cancel(); return errors.New("signal: terminated") }
	q := f.ask(owner)
	f.tap(q.Code, "apply", owner)
	if res := f.run(ctx); res != ResRebooting {
		t.Fatalf("got %s", res)
	}
	if f.state().Marker == nil {
		t.Fatal("the marker stays")
	}
}

// TestRealCommand: without the fake, the reboot command must be a gate
// file, and its exit counts; it runs with a fixed environment.
func TestRealCommand(t *testing.T) {
	f := newFix(t)
	f.r.Command = nil
	good := filepath.Join(f.dir, "run", "good.sh")
	if err := os.WriteFile(good, []byte("#!/bin/sh\nenv >"+filepath.Join(f.dir, "run", "env")+"\nexit \"$1\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PULLGATE_TEST_SECRET", "x")
	if err := f.r.run(context.Background(), []string{good, "0"}); err != nil {
		t.Fatalf("a good command: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(f.dir, "run", "env")); strings.Contains(string(b), "PULLGATE_TEST_SECRET") || !strings.Contains(string(b), "PATH=/usr/local/sbin") {
		t.Fatalf("a fixed environment: %s", b)
	}
	if err := f.r.run(context.Background(), []string{good, "1"}); err == nil {
		t.Fatal("exit 1 must fail")
	}
	// A program that others can write is refused, and never runs.
	p := filepath.Join(f.dir, "run", "reboot.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\ntouch "+filepath.Join(f.dir, "run", "ran")+"\n"), 0o777); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(p, 0o777)
	if err := f.r.run(context.Background(), []string{p}); err == nil || !strings.Contains(err.Error(), "not safe") {
		t.Fatalf("an unsafe program: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "run", "ran")); err == nil {
		t.Fatal("an unsafe program must not run")
	}
}

// TestStoppedBeforeTheCommand: a stop of the unit after the tap and
// before the command reboots nothing, and removes the marker.
func TestStoppedBeforeTheCommand(t *testing.T) {
	f := newFix(t)
	q := f.ask(owner)
	f.tap(q.Code, "apply", owner)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	looks, cfg := 0, f.r.Cfg
	f.r.Reload = func() (*config.Listener, string) {
		if looks++; looks == 2 { // the last look, with every lock
			cancel()
		}
		return cfg, config.LevelChat
	}
	if res := f.run(ctx); res != ResRefused {
		t.Fatalf("got %s", res)
	}
	st := f.state()
	if len(f.commands()) != 0 || st.Marker != nil {
		t.Fatal("nothing ran, no marker")
	}
	if len(st.Reboots) != 0 || !st.RebootAt.IsZero() || st.Last != nil {
		t.Fatalf("a stop before the command does not count: %+v", st)
	}
}

// TestCommandKilledBySignal: a command that a signal ended counts as
// failed when this process is not stopped too.
func TestCommandKilledBySignal(t *testing.T) {
	f := newFix(t)
	f.r.Command = nil
	p := filepath.Join(f.dir, "run", "die.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\nkill -TERM $$\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	err := f.r.run(context.Background(), []string{p})
	if err == nil || !killedBySignal(err) {
		t.Fatalf("want killed by a signal: %v", err)
	}
	if killedBySignal(errors.New("exit status 1")) {
		t.Fatal("not a signal")
	}
}

// TestUpAgainIsKeptWhenItCannotBeSent: with no channel to send to (for
// example listener.toml cannot be read after the boot), the marker stays
// for the next run.
func TestUpAgainIsKeptWhenItCannotBeSent(t *testing.T) {
	f := newFix(t)
	st := f.state()
	st.Marker = &Marker{BootID: bootA, At: f.now, By: "owner", Tapped: "owner"}
	if err := f.r.save(st); err != nil {
		t.Fatal(err)
	}
	f.write("boot_id", bootB)
	f.now = f.now.Add(time.Hour)
	cfg := f.r.Cfg
	f.r.Reload = func() (*config.Listener, string) { return nil, config.LevelSigned }
	f.run(context.Background())
	if f.state().Marker == nil {
		t.Fatal("the marker stays while Up again cannot be sent")
	}
	f.r.Reload = nil
	f.r.Cfg = cfg
	if res := f.run(context.Background()); res != ResUp || f.state().Marker != nil {
		t.Fatalf("the next run sends it: %s", res)
	}
}

// TestOldMarkerIsDropped: a marker that no outbox took for a day is
// dropped, so an old "Up again" does not come much later.
func TestOldMarkerIsDropped(t *testing.T) {
	f := newFix(t)
	st := f.state()
	st.Marker = &Marker{BootID: bootA, At: f.now, By: "owner", Tapped: "owner"}
	if err := f.r.save(st); err != nil {
		t.Fatal(err)
	}
	f.write("boot_id", bootB)
	f.r.Reload = func() (*config.Listener, string) { return nil, config.LevelSigned }
	f.now = f.now.Add(MarkerTTL - time.Minute)
	f.run(context.Background())
	if f.state().Marker == nil {
		t.Fatal("kept within MarkerTTL")
	}
	f.now = f.now.Add(2 * time.Minute)
	f.run(context.Background())
	if f.state().Marker != nil {
		t.Fatal("dropped after MarkerTTL")
	}
	if len(f.out()) != 0 {
		t.Fatal("nothing was sent")
	}
}

// TestHostStaysUp: the command returned, but the host did not go down:
// after DownWait, a notice, and no marker.
func TestHostStaysUp(t *testing.T) {
	f := newFix(t)
	q := f.ask(owner)
	f.tap(q.Code, "apply", owner)
	if res := f.run(context.Background()); res != ResFailed {
		t.Fatalf("got %s", res)
	}
	ms := f.out()
	if len(ms) != 2 || !has(ms[1], "still up") || f.state().Marker != nil {
		t.Fatalf("the notice: %+v", ms)
	}
}

// TestMarkerOfTheSameBoot: a marker of this boot that is older than
// DownWait (the start was cut) tells that the reboot did not happen.
func TestMarkerOfTheSameBoot(t *testing.T) {
	f := newFix(t)
	st := f.state()
	st.Marker = &Marker{BootID: bootA, At: f.now, By: "second-admin", Tapped: "owner", Channel: "telegram"}
	if err := f.r.save(st); err != nil {
		t.Fatal(err)
	}
	if res := f.run(context.Background()); res != ResNothing || f.state().Marker == nil {
		t.Fatalf("within DownWait: %s", res)
	}
	f.now = f.now.Add(time.Hour)
	if res := f.run(context.Background()); res != ResFailed {
		t.Fatalf("got %s", res)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "did not happen", "second-admin") || f.state().Marker != nil {
		t.Fatalf("the notice: %+v", ms)
	}
}

// TestUpAgainWaitsForTheHostCheck: with [host_check], "Up again" waits
// for the result of the host check of this boot, at most 15 minutes after
// the boot, and shows it.
func TestUpAgainWaitsForTheHostCheck(t *testing.T) {
	f := newFix(t)
	f.r.Cfg.HostCheck = &config.HostCheck{Command: []string{"/usr/local/sbin/host-check"}}
	st := f.state()
	st.Marker = &Marker{BootID: bootA, At: f.now, By: "second-admin", Tapped: "owner", Channel: "telegram"}
	if err := f.r.save(st); err != nil {
		t.Fatal(err)
	}
	f.write("boot_id", bootB)
	f.write("uptime", "60.0 1.0\n")
	f.now = f.now.Add(2 * time.Minute)
	hd := state.Dir{Path: filepath.Join(f.r.StateBase, state.HostDirName)}
	if err := os.Mkdir(hd.Path, 0o700); err != nil {
		t.Fatal(err)
	}
	// The record of the boot before: not this boot's.
	if err := hd.SaveHostCheck(&state.HostCheck{BootID: bootA, RunAt: f.now.Add(-time.Hour), Trigger: "timer", Result: state.HostOK, Exit: 0}); err != nil {
		t.Fatal(err)
	}
	if res := f.run(context.Background()); res != ResNothing || len(f.out()) != 0 {
		t.Fatalf("waits for the host check: %s", res)
	}
	if err := hd.SaveHostCheck(&state.HostCheck{BootID: bootB, RunAt: f.now, Trigger: "boot", Result: state.HostProblems, Exit: 1, Problems: 1, Text: "disk /srv is 97% full"}); err != nil {
		t.Fatal(err)
	}
	if res := f.run(context.Background()); res != ResUp {
		t.Fatalf("got %s", res)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "Up again", "after 60 s", "host check", "disk /srv is 97% full") {
		t.Fatalf("Up again with the host check: %+v", ms)
	}
	// Without a result in 15 minutes, it goes out without one.
	st = f.state()
	st.Marker = &Marker{BootID: bootB, At: f.now, By: "owner", Tapped: "owner"}
	_ = f.r.save(st)
	f.write("boot_id", bootA)
	f.write("uptime", "1000.0 1.0\n")
	f.now = f.now.Add(time.Hour)
	if res := f.run(context.Background()); res != ResUp {
		t.Fatalf("got %s", res)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "no result of this boot yet", "pullgate status --host") {
		t.Fatalf("Up again without the host check: %+v", ms)
	}
}

// TestSignedLevelIsRefused: at the level signed, /reboot is refused: a
// reboot with a passkey is not built.
func TestSignedLevelIsRefused(t *testing.T) {
	f := newFix(t)
	f.r.Level = config.LevelSigned
	f.request(owner)
	if res := f.run(context.Background()); res != ResRefused {
		t.Fatalf("got %s", res)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "level <b>signed</b>") || f.state().Question != nil {
		t.Fatalf("refused: %+v", ms)
	}
}

// TestNoChannelWithAReboot: with no approver with reboot = true, a
// request is refused, and nothing is sent.
func TestNoChannelWithAReboot(t *testing.T) {
	f := newFix(t)
	for i := range f.r.Cfg.Approvers {
		f.r.Cfg.Approvers[i].Reboot = false
	}
	f.request(owner)
	if res := f.run(context.Background()); res != ResNothing || len(f.out()) != 0 {
		t.Fatalf("got %s", res)
	}
}

// TestRebootNeededNotice: off by default; on, one notice with the button
// when /run/reboot-required is there, at most once a day.
func TestRebootNeededNotice(t *testing.T) {
	f := newFix(t)
	f.write("reboot-required", "*** System restart required ***\n")
	f.write("reboot-required.pkgs", "linux-image-generic\n<b>x</b>\n")
	if res := f.run(context.Background()); res != ResNothing || len(f.out()) != 0 {
		t.Fatalf("off by default: %s", res)
	}
	f.r.Cfg.Reboot.Notice = true
	// No channel takes it: it is tried again at the next run.
	approvers := f.r.Cfg.Approvers
	f.r.Cfg.Approvers = nil
	if res := f.run(context.Background()); res != ResNothing || !f.state().NoticeAt.IsZero() {
		t.Fatalf("not sent, not counted: %s", res)
	}
	f.r.Cfg.Approvers = approvers
	if res := f.run(context.Background()); res != ResNoticed {
		t.Fatalf("got %s", res)
	}
	ms := f.out()
	if len(ms) != 1 || ms[0].Kind != spool.KindDrift || !has(ms[0], "A reboot is needed", "linux-image-generic", "&lt;b&gt;x&lt;/b&gt;", "Reboot now") {
		t.Fatalf("the notice: %+v", ms)
	}
	if !ms[0].Expires.Equal(f.now.Add(NoticeGap)) {
		t.Fatalf("its button holds a day: %v", ms[0].Expires)
	}
	f.now = f.now.Add(23 * time.Hour)
	if res := f.run(context.Background()); res != ResNothing || len(f.out()) != 0 {
		t.Fatalf("at most once a day: %s", res)
	}
	f.now = f.now.Add(time.Hour)
	if res := f.run(context.Background()); res != ResNoticed || len(f.out()) != 1 {
		t.Fatalf("again after a day: %s", res)
	}
	// Not while a question is open, and not when the file is gone.
	f.now = f.now.Add(25 * time.Hour)
	f.ask(owner)
	f.now = f.now.Add(time.Minute)
	if res := f.run(context.Background()); res != ResNothing || len(f.out()) != 0 {
		t.Fatalf("not while a question is open: %s", res)
	}
	f.now = f.now.Add(20 * time.Minute)
	f.run(context.Background()) // expires the question
	_ = f.out()
	_ = os.Remove(filepath.Join(f.dir, "run", "reboot-required"))
	if res := f.run(context.Background()); res != ResNothing || len(f.out()) != 0 {
		t.Fatalf("no file, no notice: %s", res)
	}
	// A symlink is not the file.
	if err := os.Symlink(filepath.Join(f.dir, "run", "uptime"), filepath.Join(f.dir, "run", "reboot-required")); err != nil {
		t.Fatal(err)
	}
	if res := f.run(context.Background()); res != ResNothing {
		t.Fatalf("a symlink: %s", res)
	}
}

// TestBrokenState: a broken state file takes the request, tells the
// owner how to fix it, and reboots nothing.
func TestBrokenState(t *testing.T) {
	f := newFix(t)
	if err := os.MkdirAll(f.r.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.r.stateFile(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.request(owner)
	if _, err := f.r.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "Fix") {
		t.Fatalf("want the error with a fix: %v", err)
	}
	if f.sp.HasCheck() {
		t.Fatal("the request is taken")
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "Error") {
		t.Fatalf("the owner is told: %+v", ms)
	}
}

// refuse makes the plugin of the channels bad, as plugin.BadChannels
// says it under the lock.
func (f *fix) refuse(names ...string) {
	f.r.BadChannels = func(*config.Listener) map[string]error {
		bad := map[string]error{}
		for _, n := range names {
			bad[n] = errors.New("its plugin is not good. Fix: repair the catalog")
		}
		return bad
	}
}

// TestRebootRefusedChannel: a channel whose plugin is refused reboots
// nothing, also not later, when the plugin is good again (DESIGN.md
// section 30). A refused first channel is an error, and its files do not
// stay to start the unit again and again.
func TestRebootRefusedChannel(t *testing.T) {
	f := newFix(t)
	f.r.Cfg.Channels = append(f.r.Cfg.Channels, config.Channel{Name: "other", Plugin: "example.chat/channel-other"})
	f.r.Cfg.Approvers = append(f.r.Cfg.Approvers, config.Approver{Name: "other-admin", Channel: "other", ID: "777", Reboot: true})
	later := spool.Dirs{Base: config.ChannelSpool(f.sp.Base, 1), Name: spool.RebootName}
	f.r.Channels = append(f.r.Channels, Channel{Name: "other", Spool: later, Owners: f.r.Channels[0].Owners})
	if err := f.r.ensure(); err != nil {
		t.Fatal(err)
	}
	all := slices.Clone(f.r.Channels)
	q := f.ask(owner)
	tap := func(d spool.Dirs, who string) {
		t.Helper()
		if err := d.WriteApproval(spool.Approval{QuestionID: q.Code, Action: "apply", Approver: who}); err != nil {
			t.Fatal(err)
		}
	}
	run := func(bad ...string) error {
		f.refuse(bad...)
		f.r.Channels = slices.Clone(all)
		_, err := f.r.Run(context.Background())
		return err
	}
	tap(later, "777")
	if err := run("other"); err != nil || later.HasInbox() || len(f.commands()) != 0 {
		t.Fatalf("a refused later channel: %v, its files stay, or it ran %v", err, f.commands())
	}
	if q := f.state().Question; q == nil || !slices.Equal(q.Channels, []string{"telegram"}) {
		t.Fatalf("the question must be closed for the refused channel only: %+v", q)
	}
	tap(later, "777")
	if err := run(); err != nil || len(f.commands()) != 0 {
		t.Fatalf("a refused channel answered its old question later: %v %v", err, f.commands())
	}
	tap(f.sp, owner)
	var refused *plugin.RefusedError
	if err := run("telegram"); !errors.As(err, &refused) || !strings.Contains(err.Error(), "Fix: ") {
		t.Fatalf("a refused first channel: %v", err)
	}
	if f.sp.HasInbox() || f.state().Question != nil {
		t.Fatal("its files and its question must be gone")
	}
	tap(f.sp, owner)
	if err := run(); err != nil || len(f.commands()) != 0 {
		t.Fatalf("a refused first channel answered its old question later: %v %v", err, f.commands())
	}
}
