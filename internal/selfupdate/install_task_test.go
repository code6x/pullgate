//go:build windows || darwin

package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/listener"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// swapRig is the update task on a protected test folder, with a fake
// service manager. The binaries are short texts: FinishUpdate runs none itself.
type swapRig struct {
	t *testing.T
	u *Updater
	// agent is what the start of the agent does, by the text of
	// the binary; none: it does not start.
	agent map[string]func()
	// stop is what the stop of the agent does.
	stop    func()
	removed bool
	started int
	// startErr is the error of the start of the update task.
	startErr error
}

func (r *swapRig) Check(context.Context) error { return nil }
func (r *swapRig) StartAgent(context.Context) error {
	b, _ := os.ReadFile(r.u.Bin)
	if f := r.agent[string(b)]; f != nil {
		f()
	}
	return nil
}
func (r *swapRig) StopAgent(context.Context) error {
	if r.stop != nil {
		r.stop()
	}
	return nil
}
func (r *swapRig) StartUpdate(context.Context, string) error { r.started++; return r.startErr }
func (r *swapRig) RemoveUpdate(context.Context) error        { r.removed = true; return nil }

// says is an agent of version that starts and keeps running: this process.
func (r *swapRig) says(version string) func() {
	return func() {
		v := *r.u
		v.Version = version
		if err := v.AgentStarted(); err != nil {
			r.t.Error(err)
		}
	}
}

func newSwapRig(t *testing.T, phase string) *swapRig {
	t.Helper()
	root := filepath.Join(protectedTemp(t), "pullgate")
	for _, p := range []string{root, filepath.Join(root, "state"), filepath.Join(root, "spool")} {
		if err := mkdirPrivate(p); err != nil {
			t.Fatal(err)
		}
	}
	r := &swapRig{t: t, agent: map[string]func(){}}
	r.u = &Updater{
		Cfg: &config.Listener{Instances: []string{"config-repo"}}, StateDir: filepath.Join(root, "state", spool.SelfName),
		Spool: spool.Dirs{Base: filepath.Join(root, "spool"), Name: spool.SelfName},
		UID:   testUID, Owners: testOwners,
		Bin: filepath.Join(root, binName), Version: "0.2.0", Host: "example-host", Arch: "amd64",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Out: io.Discard,
		PlatformUpdater: PlatformUpdater{Root: root, Tasks: r, LockWait: time.Second, StopWait: time.Second, HealthWait: time.Second, StayUp: 500 * time.Millisecond},
	}
	if err := r.u.ensure(); err != nil {
		t.Fatal(err)
	}
	r.put(r.u.Bin, "old")
	r.put(r.u.oldExe(), "old")
	r.put(r.u.newExe(), "new")
	r.agent["old"], r.agent["new"] = r.says("0.2.0"), r.says("0.3.0")
	if err := r.u.save(&State{Version: 1, NextID: 2, InProgress: &InProgress{
		Version: "0.3.0", From: "0.2.0", Started: time.Now(), Question: 1, Phase: phase, NewSHA256: sumOf([]byte("new")), OldSHA256: sumOf([]byte("old")),
	}}); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *swapRig) put(p, s string) {
	r.t.Helper()
	if err := state.WriteFileAtomic(p, []byte(s), 0o700); err != nil {
		r.t.Fatal(err)
	}
}

// finish runs the update task, and checks the result, the binary, the
// message, and that the update is over.
func (r *swapRig) finish(want Result, bin, text string) {
	r.t.Helper()
	res, err := r.u.FinishUpdate(context.Background())
	if err != nil || res != want {
		r.t.Fatalf("FinishUpdate: %q, %v; want %q", res, err, want)
	}
	if b, _ := os.ReadFile(r.u.Bin); string(b) != bin {
		r.t.Fatalf("the binary is %q, want %q", b, bin)
	}
	files, err := r.u.Spool.ReadOutbox()
	if err != nil || len(files) == 0 || !strings.Contains(files[len(files)-1].Message.Text, text) {
		r.t.Fatalf("the message: %+v, %v; want %q", files, err, text)
	}
	st, err := r.u.load()
	if err != nil || st.InProgress != nil || !r.removed {
		r.t.Fatalf("the update is not over: %+v, %v, task removed: %v", st, err, r.removed)
	}
}

// stays runs the update task, which must fail and stay for the next boot.
func (r *swapRig) stays() {
	r.t.Helper()
	if res, err := r.u.FinishUpdate(context.Background()); err == nil || r.removed {
		r.t.Fatalf("the update ended: %q, task removed: %v", res, r.removed)
	}
	if st, err := r.u.load(); err != nil || st.InProgress == nil {
		r.t.Fatalf("the update is not in the state any more: %+v, %v", st, err)
	}
}

func TestSwap(t *testing.T) {
	t.Run("good", func(t *testing.T) {
		newSwapRig(t, phaseReady).finish(ResInstalled, "new", "pullgate is updated")
	})
	t.Run("the new agent does not start", func(t *testing.T) {
		r := newSwapRig(t, phaseReady)
		delete(r.agent, "new")
		r.finish(ResFailed, "old", "<code>0.2.0</code> is back.")
	})
	t.Run("the new agent stops again", func(t *testing.T) {
		r := newSwapRig(t, phaseReady)
		r.agent["new"] = func() {
			pid, at := shortProcess(t)
			b, _ := json.Marshal(agentInfo{Version: "0.3.0", PID: pid, Started: at})
			r.put(r.u.agentFile(), string(b))
		}
		r.u.StayUp = 5 * time.Second
		r.finish(ResFailed, "old", "stopped again at once")
	})
	t.Run("the new agent is not healthy", func(t *testing.T) {
		r := newSwapRig(t, phaseReady)
		r.u.Healthy = func(context.Context) error {
			if b, _ := os.ReadFile(r.u.Bin); string(b) != "new" {
				t.Errorf("asked about %q", b)
			}
			return errors.New("the listener did not stay up")
		}
		r.finish(ResFailed, "old", "the listener did not stay up")
	})
	t.Run("another version answers", func(t *testing.T) {
		r := newSwapRig(t, phaseReady)
		r.agent["new"] = r.says("0.2.5")
		r.finish(ResFailed, "old", "<code>0.2.0</code> is back.")
	})
	t.Run("a changed new file", func(t *testing.T) {
		r := newSwapRig(t, phaseReady)
		r.put(r.u.newExe(), "evil")
		r.finish(ResFailed, "old", "Nothing was installed")
	})
	t.Run("a changed old file", func(t *testing.T) {
		r := newSwapRig(t, phaseReady)
		r.put(r.u.oldExe(), "evil")
		r.finish(ResFailed, "old", "Nothing was installed")
	})
	t.Run("an apply runs", func(t *testing.T) {
		r := newSwapRig(t, phaseReady)
		stopped := false
		r.stop = func() { stopped = true }
		l := r.lock(filepath.Join("state", "config-repo"))
		defer func() { _ = l.Close() }()
		r.finish(ResFailed, "old", "config-repo is still busy")
		if stopped {
			t.Fatal("the agent was stopped while an apply ran")
		}
	})
	t.Run("the agent does not stop", func(t *testing.T) {
		r := newSwapRig(t, phaseReady)
		l := r.lock("")
		defer func() { _ = l.Close() }()
		r.finish(ResFailed, "old", "Nothing was installed")
	})
	t.Run("an administrator installed another version", func(t *testing.T) {
		r := newSwapRig(t, phaseReady)
		r.stop = func() { r.put(r.u.Bin, "newer") }
		r.finish(ResFailed, "newer", "That one stays")
	})
	t.Run("another version during the rollback", func(t *testing.T) {
		r := newSwapRig(t, phaseReady)
		r.agent["new"] = func() { r.put(r.u.Bin, "newer") }
		r.finish(ResFailed, "newer", "That one stays")
	})
	t.Run("the first start of another version is ignored", func(t *testing.T) {
		r := newSwapRig(t, phaseReady)
		r.u.HealthWait = 15 * time.Second
		r.stop = func() { r.put(r.u.Bin, "newer") }
		starts := 0
		r.agent["newer"] = func() {
			if starts++; starts == 2 {
				r.says("0.4.0")()
			}
		}
		r.finish(ResFailed, "newer", "That one stays")
		if starts != 2 {
			t.Fatalf("the agent was started %d times, want 2", starts)
		}
	})
	t.Run("an old approval", func(t *testing.T) {
		r := newSwapRig(t, phaseReady)
		r.u.Now = func() time.Time { return time.Now().Add(QuestionTTL + time.Hour) }
		r.finish(ResFailed, "old", "the approval is too old")
	})
	t.Run("the rollback fails, and works at the next boot", func(t *testing.T) {
		r := newSwapRig(t, phaseReady)
		old := r.agent["old"]
		delete(r.agent, "old")
		delete(r.agent, "new")
		r.stays()
		files, err := r.u.Spool.ReadOutbox()
		if err != nil || len(files) != 1 || !strings.Contains(files[0].Message.Text, "had problems") {
			t.Fatalf("no message about the rollback: %+v, %v", files, err)
		}
		r.agent["old"] = old
		r.finish(ResFailed, "old", "<code>0.2.0</code> is back.")
	})
	t.Run("the new file is gone", func(t *testing.T) {
		r := newSwapRig(t, phaseReady)
		r.agent["new"] = func() { _ = os.Remove(r.u.Bin) } // a virus scanner
		r.finish(ResFailed, "old", "<code>0.2.0</code> is back.")
	})
	t.Run("a power cut before the swap, and the old agent does not start", func(t *testing.T) {
		r := newSwapRig(t, phaseSwap)
		old := r.agent["old"]
		delete(r.agent, "old")
		r.stays()
		if r.removed {
			t.Fatal("the update task is gone while no agent runs")
		}
		r.agent["old"] = old
		r.finish(ResFailed, "old", "<code>0.2.0</code> is back.")
	})
	t.Run("the swap fails, and the old agent does not start", func(t *testing.T) {
		r := newSwapRig(t, phaseReady)
		old := r.agent["old"]
		delete(r.agent, "old")
		l := r.lock("")
		r.stays()
		_ = l.Close()
		r.agent["old"] = old
		r.finish(ResFailed, "old", "<code>0.2.0</code> is back.")
	})
	t.Run("a power cut in the rollback", func(t *testing.T) {
		r := newSwapRig(t, phaseBack)
		r.put(r.u.Bin, "new")
		r.finish(ResFailed, "old", "<code>0.2.0</code> is back.")
	})
	t.Run("a power cut, then an apply runs", func(t *testing.T) {
		r := newSwapRig(t, phaseSwap)
		r.put(r.u.Bin, "new")
		r.stop = func() { t.Error("the agent was stopped while an apply ran") }
		delete(r.agent, "new")
		l := r.lock(filepath.Join("state", "config-repo"))
		defer func() { _ = l.Close() }()
		r.stays()
	})
	t.Run("a power cut, then another version", func(t *testing.T) {
		r := newSwapRig(t, phaseSwap)
		r.put(r.u.Bin, "newer")
		r.agent["newer"] = r.says("0.4.0")
		r.finish(ResFailed, "newer", "That one stays")
	})
	t.Run("an unknown step", func(t *testing.T) {
		newSwapRig(t, "other").stays()
	})
	t.Run("an apply of an instance that listener.toml no longer names", func(t *testing.T) {
		r := newSwapRig(t, phaseReady)
		l := r.lock(filepath.Join("state", "old-repo"))
		defer func() { _ = l.Close() }()
		r.finish(ResFailed, "old", "old-repo is still busy")
	})
	t.Run("no listener.toml", func(t *testing.T) {
		r := newSwapRig(t, phaseReady)
		r.u.Cfg = nil
		r.finish(ResFailed, "old", "Nothing was installed")
	})
	t.Run("a power cut before the swap", func(t *testing.T) {
		newSwapRig(t, phaseSwap).finish(ResFailed, "old", "Nothing was installed")
	})
	t.Run("a power cut after the swap", func(t *testing.T) {
		r := newSwapRig(t, phaseSwap)
		r.put(r.u.Bin, "new")
		r.finish(ResInstalled, "new", "pullgate is updated")
	})
	t.Run("a power cut after the swap to a broken version", func(t *testing.T) {
		r := newSwapRig(t, phaseSwap)
		r.put(r.u.Bin, "new")
		delete(r.agent, "new")
		r.finish(ResFailed, "old", "<code>0.2.0</code> is back.")
	})
}

// TestSwapShutdown: a shutdown of the PC judges nothing; the next start of
// the update task goes on.
func TestSwapShutdown(t *testing.T) {
	r := newSwapRig(t, phaseReady)
	ctx, cancel := context.WithCancel(context.Background())
	good := r.agent["new"]
	r.agent["new"] = cancel // the PC shuts down before the agent is up
	if _, err := r.u.FinishUpdate(ctx); err == nil || r.removed {
		t.Fatalf("the update ended in the shutdown: %v, task removed: %v", err, r.removed)
	}
	if b, _ := os.ReadFile(r.u.Bin); string(b) != "new" {
		t.Fatalf("the shutdown put %q back", b)
	}
	r.agent["new"] = good
	r.finish(ResInstalled, "new", "pullgate is updated")
}

// TestReloadRecovers: a listener.toml that cannot be read refuses, and
// counts again after its repair, in the same agent.
func TestReloadRecovers(t *testing.T) {
	r := newSwapRig(t, "")
	st, _ := r.u.load()
	st.InProgress = nil
	if err := r.u.save(st); err != nil {
		t.Fatal(err)
	}
	no := false
	good := r.u.Cfg
	good.Updates.Check = &no
	good.Channels = []config.Channel{{Name: "telegram"}}
	good.Approvers = []config.Approver{{Name: "owner", Channel: "telegram", ID: "4242", Update: true}}
	var now *config.Listener
	r.u.Reload = func() (*config.Listener, string) { return now, config.LevelChat }
	for _, step := range []struct {
		cfg     *config.Listener
		refused bool
	}{{nil, true}, {good, false}} {
		now = step.cfg
		if _, err := r.u.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if why := r.u.allowOn("telegram", spool.CommandUpdate, "4242"); (why != "") != step.refused {
			t.Fatalf("refused: %q, want refused = %v", why, step.refused)
		}
	}
}

func (r *swapRig) lock(name string) *os.File {
	r.t.Helper()
	d := state.Dir{Path: filepath.Join(r.u.Root, name)}
	if name != "" {
		if err := d.Ensure(); err != nil {
			r.t.Fatal(err)
		}
	}
	l, err := d.Lock(false)
	if err != nil {
		r.t.Fatal(err)
	}
	return l
}

// TestNoticeButtonAsks: a tap on the notice of a new release makes the
// request of /update, and the agent asks the same question
// (code6x/pullgate#307). What the look found is made up: a real check needs
// the GitHub CLI.
func TestNoticeButtonAsks(t *testing.T) {
	r := newSwapRig(t, "")
	const mayUpdate, helper = "4242", "4243"
	r.u.Cfg.Channels = []config.Channel{{Name: "telegram"}}
	r.u.Cfg.Approvers = []config.Approver{{Name: "owner", Channel: "telegram", ID: mayUpdate, Update: true}, {Name: "helper", Channel: "telegram", ID: helper}}
	st, err := r.u.load()
	if err != nil {
		t.Fatal(err)
	}
	st.InProgress = nil
	good := found{Version: "0.3.0", Checked: true, SHA256: strings.Repeat("a", 64)}
	tell := func(f found, requested bool, want Result) {
		t.Helper()
		if res, err := r.u.tell(st, f, requested); err != nil || res != want {
			t.Fatalf("tell: %q, %v; want %q", res, err, want)
		}
	}
	c := newChat(t, r.u, filepath.Join(r.u.Root, "listener-state.json"))

	// A release that failed a check: a warning, with no button.
	tell(found{Version: "0.3.0", Fetched: true, Err: errAttestation, Reason: "x"}, false, ResNoticed)
	if m := c.shown(); len(m.Buttons) != 0 || !strings.Contains(m.Text, "failed a check") {
		t.Fatalf("the warning: %+v", m)
	}
	tell(good, false, ResNoticed)
	m := c.shown()
	if a := c.press(m, helper); !strings.Contains(a, "update = true") || r.u.HasWork() {
		t.Fatalf("an approver without update = true: %q", a)
	}
	if a := c.press(m, mayUpdate); a != "Update asked." || !r.u.HasWork() {
		t.Fatalf("the tap made no request: %q", a)
	}
	n, bad, err := r.u.takeChecks()
	if n != 1 || len(bad) != 0 || err != nil {
		t.Fatalf("the request: %d, %v, %v", n, bad, err)
	}
	tell(good, true, ResAsked)
	if q := c.shown(); len(q.Buttons) != 2 || !strings.Contains(q.Text, "Update pullgate to <code>0.3.0</code>?") {
		t.Fatalf("the question: %+v", q)
	}
	// After the limit of the listener, which would hide a button that works
	// twice.
	r.u.Now = func() time.Time { return time.Now().Add(listener.CheckGap) }
	if a := c.again(m, mayUpdate); a == "Update asked." || r.u.HasWork() {
		t.Fatalf("a second tap: %q", a)
	}
}

// TestSwapNeedsReady: the update task does nothing for an update that the
// agent did not finish to check, or with no update.
func TestSwapNeedsReady(t *testing.T) {
	r := newSwapRig(t, "")
	res, err := r.u.FinishUpdate(context.Background())
	if b, _ := os.ReadFile(r.u.Bin); err != nil || res != ResNothing || string(b) != "old" || !r.removed {
		t.Fatalf("an update that is not ready was used: %q, %v, %s", res, err, b)
	}
}

// TestHandOver: the agent leaves an update alone while the update task can
// still come, and reports it as cut off after handOverTime.
func TestHandOver(t *testing.T) {
	r := newSwapRig(t, phaseReady)
	now := time.Now()
	r.u.Now = func() time.Time { return now }
	r.u.Bin = filepath.Join(r.u.Root, "none") // cutOff runs it
	run := func(want Result) {
		t.Helper()
		if !r.u.HasWork() {
			t.Fatal("the update in progress is not seen")
		}
		if res, err := r.u.Run(context.Background()); err != nil || res != want {
			t.Fatalf("Run: %q, %v; want %q", res, err, want)
		}
	}
	run(ResBusy)
	l := r.lock(filepath.Join("state", spool.SelfName))
	run(ResBusy) // the update task holds the lock
	_ = l.Close()
	now = now.Add(handOverTime + time.Second)
	no := false
	r.u.Cfg.Updates.Check = &no
	run(ResNothing)
	files, err := r.u.Spool.ReadOutbox()
	if err != nil || len(files) != 1 || !strings.Contains(files[0].Message.Text, "was cut off") {
		t.Fatalf("no message about the cut-off update: %+v, %v", files, err)
	}
	if r.u.HasWork() {
		t.Fatal("the cut-off update is still in progress")
	}
}

// TestRollbackAgain: after a rollback that did not work, the agent that
// runs starts the update task again, says so once, and the task ends it.
func TestRollbackAgain(t *testing.T) {
	r := newSwapRig(t, phaseBack)
	r.put(r.u.Bin, "new")
	now := time.Now()
	r.u.Now = func() time.Time { return now }
	delete(r.agent, "old")
	r.stays()
	r.stays()
	files, err := r.u.Spool.ReadOutbox()
	if err != nil || len(files) != 1 || !strings.Contains(files[0].Message.Text, "tries again") {
		t.Fatalf("want one message about the rollback: %+v, %v", files, err)
	}
	r.startErr = errors.New("the service manager failed") // no reason to drop the update
	for range 2 {
		if res, err := r.u.Run(context.Background()); err != nil || res != ResBusy {
			t.Fatalf("Run: %q, %v", res, err)
		}
		now = now.Add(handOverTime + time.Second)
	}
	if r.started != 1 {
		t.Fatalf("the update task started %d times, want 1", r.started)
	}
	r.agent["old"] = r.says("0.2.0")
	r.finish(ResFailed, "old", "is back")
}

// TestUnsafeInstance: an instance folder that cannot be locked keeps the
// update, and the owner hears of it once.
func TestUnsafeInstance(t *testing.T) {
	r := newSwapRig(t, phaseSwap)
	r.put(r.u.Bin, "new")
	dir := filepath.Join(r.u.Root, "state", "old-repo")
	if err := mkdirPrivate(dir); err != nil {
		t.Fatal(err)
	}
	openFolder(t, dir)
	r.stays()
	r.stays()
	files, err := r.u.Spool.ReadOutbox()
	if err != nil || len(files) != 1 || !strings.Contains(files[0].Message.Text, "old-repo") {
		t.Fatalf("want one message about old-repo: %+v, %v", files, err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	// A new problem has its own message.
	delete(r.agent, "new")
	delete(r.agent, "old")
	r.stays()
	files, err = r.u.Spool.ReadOutbox()
	if err != nil || len(files) != 2 || !strings.Contains(files[1].Message.Text, "had problems") {
		t.Fatalf("want a message about the rollback: %+v, %v", files, err)
	}
}

// TestForget: a version that an administrator installs by hand stays, also
// when it is the one that the update would take back.
func TestForget(t *testing.T) {
	r := newSwapRig(t, phaseBack)
	r.put(r.u.Bin, "new")
	l := r.lock(filepath.Join("state", spool.SelfName))
	go func() { time.Sleep(300 * time.Millisecond); _ = l.Close() }()
	if err := r.u.Forget(); err != nil {
		t.Fatal(err)
	}
	if res, err := r.u.FinishUpdate(context.Background()); err != nil || res != ResNothing {
		t.Fatalf("FinishUpdate: %q, %v", res, err)
	}
	if b, _ := os.ReadFile(r.u.Bin); string(b) != "new" {
		t.Fatalf("the binary is %q", b)
	}
}

// TestLostOldBinary: without the old binary the task cannot go on, so the
// update ends as cut off, and /update works again.
func TestLostOldBinary(t *testing.T) {
	r := newSwapRig(t, phaseSwap)
	r.put(r.u.oldExe(), "other")
	now := time.Now()
	r.u.Now = func() time.Time { return now }
	if r.u.Bin = filepath.Join(r.u.Root, "none"); !r.u.stillInstalling(context.Background(), &InProgress{Phase: phaseSwap}) {
		t.Fatal("cut off at once")
	}
	now = now.Add(handOverTime + time.Second)
	no := false
	r.u.Cfg.Updates.Check = &no
	if res, err := r.u.Run(context.Background()); err != nil || res != ResNothing || r.started != 0 || r.u.HasWork() {
		t.Fatalf("the update is not over: %q, %v, started %d", res, err, r.started)
	}
}

func archiveOf(t *testing.T, files ...tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range files {
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(bytes.Repeat([]byte("x"), int(h.Size)))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func TestUnpack(t *testing.T) {
	exe := tar.Header{Name: binName, Size: 3, Typeflag: tar.TypeReg}
	if b, _, err := unpack(archiveOf(t, exe, tar.Header{Name: "LICENSE", Size: 1, Typeflag: tar.TypeReg})); err != nil || string(b) != "xxx" {
		t.Fatalf("a good archive: %q, %v", b, err)
	}
	good := archiveOf(t, exe)
	for name, b := range map[string][]byte{
		"no exe":    archiveOf(t, tar.Header{Name: "other", Size: 3, Typeflag: tar.TypeReg}),
		"a path":    archiveOf(t, tar.Header{Name: "../" + binName, Size: 3, Typeflag: tar.TypeReg}),
		"twice":     archiveOf(t, exe, exe),
		"a link":    archiveOf(t, tar.Header{Name: binName, Linkname: "x", Typeflag: tar.TypeSymlink}),
		"empty":     archiveOf(t, tar.Header{Name: binName, Typeflag: tar.TypeReg}),
		"cut":       good[:len(good)/2],
		"no gzip":   []byte("pullgate"),
		"no archiv": nil,
	} {
		if _, _, err := unpack(b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestStageReason: the whole reason of a refused config reaches the owner,
// with the right form at its end; another error is cut and cleaned.
func TestStageReason(t *testing.T) {
	long := strings.Repeat("x", 500) + " Fix: use gate/**"
	if got := stageReason(fmt.Errorf("stage: %w", &refusedError{long})); got != long {
		t.Errorf("a refused config: %q", got)
	}
	if got := stageReason(errors.New(long + "\nmore")); len(got) > 250 || strings.Contains(got, "more") {
		t.Errorf("another error: %q", got)
	}
}
