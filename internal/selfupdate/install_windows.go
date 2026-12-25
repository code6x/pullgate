package selfupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/state"
)

// The phases of an update in the state (InProgress.Phase). "" is the
// agent, which gets and checks the files: a crash then installed nothing.
const (
	phaseReady = "ready" // the checked files are staged; the update task goes on
	phaseSwap  = "swap"  // pullgate.exe may be the new one
	phaseBack  = "back"  // the new one failed; the old one comes back
)

// newExe is the checked new binary, and oldExe the copy of the old one,
// which the update task runs and which comes back when the new one fails.
func (u *Updater) newExe() string    { return filepath.Join(u.StateDir, "new.exe") }
func (u *Updater) oldExe() string    { return filepath.Join(u.StateDir, "pullgate-update.exe") }
func (u *Updater) agentFile() string { return filepath.Join(u.StateDir, "agent.json") }

// install is the part of an approved update that the agent does: it gets
// the files of q again, checks them again, stages the new binary and a
// copy of the old one in the protected state folder, and starts the
// update task. The agent cannot do the rest: it must stop for it.
func (u *Updater) install(ctx context.Context, st *State, q *Question) (Result, error) {
	ip := &InProgress{Version: q.Version, From: u.Version, Started: u.now(), Question: q.ID}
	st.InProgress = ip
	if err := u.save(st); err != nil {
		return "", err
	}
	u.Log.Info("update started", "version", q.Version, "sha256", q.SHA256, "from", u.Version)
	if err := u.stage(ctx, ip, q); err != nil {
		return u.failed(st, plugin.CleanReason(err.Error()))
	}
	ip.Phase = phaseReady
	if err := u.save(st); err != nil {
		return "", err
	}
	if err := u.Tasks.StartUpdate(ctx, u.oldExe()); err != nil {
		return u.failed(st, plugin.CleanReason(err.Error()))
	}
	return ResHandedOver, nil
}

func (u *Updater) stage(ctx context.Context, ip *InProgress, q *Question) error {
	if err := u.Tasks.Check(ctx); err != nil {
		return err
	}
	_, dir, err := u.getRelease(ctx, q.Version)
	if err != nil {
		return fmt.Errorf("cannot get the files of the release: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	archive, sum, err := u.checkFiles(ctx, dir, q.Version)
	if err != nil {
		return err
	}
	if sum != q.SHA256 {
		return fmt.Errorf("the SHA-256 of the release is now %s, not the %s of the question", sum, q.SHA256)
	}
	exe, _, err := unpack(archive)
	if err != nil {
		return err
	}
	old, err := readPrivate(u.Bin)
	if err != nil {
		return fmt.Errorf("cannot read the installed pullgate.exe: %w", err)
	}
	for _, f := range []struct {
		path, version string
		b             []byte
	}{{u.oldExe(), u.Version, old}, {u.newExe(), q.Version, exe}} {
		if err := state.WriteFileAtomic(f.path, f.b, 0o700); err != nil {
			return err
		}
		if out, err := u.binVersion(ctx, f.path); err != nil || out != "pullgate "+f.version {
			return fmt.Errorf("%s does not run, or does not say that it is pullgate %s", filepath.Base(f.path), f.version)
		}
	}
	ip.OldSHA256, ip.NewSHA256 = sumOf(old), sumOf(exe)
	return nil
}

// Forget ends an update that is not finished, after an administrator
// installed a version by hand: that one stays, also when it is the version
// that the update would take back.
func (u *Updater) Forget() error {
	st, err := u.load()
	if err != nil {
		// The update task refuses this state too, so it changes nothing.
		u.Log.Warn("the state of the updates cannot be read", "err", err)
		return nil
	}
	if st.InProgress == nil {
		return nil
	}
	lock, err := lockWithin(context.Background(), state.Dir{Path: u.StateDir}, 5*time.Second)
	if err != nil {
		return fmt.Errorf("end the unfinished update: %w. Fix: run install.ps1 again", err)
	}
	defer func() { _ = lock.Close() }()
	if st, err = u.load(); err != nil {
		return err
	}
	st.InProgress = nil
	return u.save(st)
}

// failed reports an update that installed nothing.
func (u *Updater) failed(st *State, reason string) (Result, error) {
	ip := st.InProgress
	st.InProgress = nil
	if err := u.save(st); err != nil {
		return "", err
	}
	_ = os.Remove(u.newExe())
	u.Log.Error("update failed, nothing was installed", "version", ip.Version, "reason", reason)
	u.reply(ip.Question, "❌ The update to "+message.Code(ip.Version)+" failed: "+message.Code(reason)+". Nothing was installed; pullgate "+message.Code(ip.From)+" still runs. Send <code>/update</code> to try again.")
	return ResFailed, nil
}

// FinishUpdate is "pullgate update-install", which the update task runs
// from the copy of the old binary. It waits until no apply runs, stops
// the agent, puts the new binary in place, starts the agent and checks
// that it runs. Else it puts the old binary back. The task also starts at
// boot, so a power cut in the middle does not leave a broken agent.
func (u *Updater) FinishUpdate(ctx context.Context) (Result, error) {
	if err := u.ensure(); err != nil {
		return "", err
	}
	lock, err := lockWithin(ctx, state.Dir{Path: u.StateDir}, u.StopWait)
	if err != nil {
		return "", fmt.Errorf("take the lock of the updates: %w", err)
	}
	defer func() { _ = lock.Close() }()
	st, err := u.load()
	if err != nil {
		return "", err
	}
	res := ResNothing
	if ip := st.InProgress; ip != nil && ip.Phase != "" {
		if res, err = u.swap(ctx, st, ip); err != nil {
			return res, err // the task stays, and tries again at the next boot
		}
	}
	if err := u.Tasks.RemoveUpdate(ctx); err != nil {
		u.Log.Warn("remove the update task", "err", err)
	}
	return res, nil
}

func (u *Updater) swap(ctx context.Context, st *State, ip *InProgress) (Result, error) {
	if ip.Phase != phaseReady && ip.Phase != phaseSwap && ip.Phase != phaseBack {
		return "", fmt.Errorf("the update state has the unknown step %q", ip.Phase)
	}
	// With the locks of all instances no apply runs, so none is cut off
	// when the agent stops. They stay until the new agent is judged.
	release, err := u.holdInstances(ctx)
	defer release()
	if ctx.Err() != nil {
		// A shutdown of the PC judges nothing: the state and the task
		// stay, and the task goes on at the next boot. The same below.
		return "", ctx.Err()
	}
	switch ip.Phase {
	case phaseReady:
		if d := u.now().Sub(ip.Started); d > QuestionTTL || d < -QuestionTTL {
			return u.failed(st, "the approval is too old")
		}
		if err != nil {
			return u.failed(st, plugin.CleanReason(err.Error()))
		}
		b, err := readSum(u.newExe(), ip.NewSHA256)
		if err == nil {
			_, err = readSum(u.oldExe(), ip.OldSHA256)
		}
		if err != nil {
			return u.failed(st, plugin.CleanReason(err.Error()))
		}
		// From here on pullgate.exe may be the new one.
		ip.Phase = phaseSwap
		if err := u.save(st); err != nil {
			return "", err
		}
		if err := u.replace(ctx, b, ip.OldSHA256); err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			u.startAnyAgent(ctx)
			if errors.Is(err, errOther) {
				return u.other(st)
			}
			return u.failed(st, plugin.CleanReason(err.Error()))
		}
	case phaseSwap, phaseBack: // after a crash or a reboot
		if errors.Is(err, state.ErrBusy) {
			return "", err // an apply runs: judge it later
		}
		if err != nil {
			why := plugin.CleanReason(err.Error())
			return "", u.tellOnce(st, "⚠ The update to "+message.Code(ip.Version)+" is not finished: "+message.Code(why)+". pullgate tries again in a few minutes and at the next boot of the PC.", why)
		}
		if ip.Phase == phaseBack {
			return u.rollback(ctx, st, ip.Reason)
		}
		_, err := readSum(u.Bin, ip.NewSHA256)
		if err == nil {
			break
		}
		if _, oerr := readSum(u.Bin, ip.OldSHA256); oerr == nil {
			u.startAnyAgent(ctx)
			return u.failed(st, "it was cut off by a crash or a reboot")
		}
		if errors.Is(err, errSum) {
			u.startAnyAgent(ctx)
			return u.other(st)
		}
		return u.rollback(ctx, st, "pullgate.exe cannot be used: "+err.Error())
	}
	if err := u.startAgent(ctx, ip.Version); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return u.rollback(ctx, st, err.Error())
	}
	st.InProgress = nil
	if err := u.save(st); err != nil {
		return "", err
	}
	_ = os.Remove(u.newExe())
	u.Log.Info("updated", "version", ip.Version, "from", ip.From)
	// The new agent sends this: so the report also shows that it runs.
	u.reply(ip.Question, "✅ pullgate is updated: "+message.Code(ip.From)+" → "+message.Code(ip.Version)+".")
	return ResInstalled, nil
}

// rollback puts the old binary back and starts its agent. When that does
// not work, the state and the task stay, so it is tried again: at the next
// boot, or when the agent that runs sees that it is not finished.
func (u *Updater) rollback(ctx context.Context, st *State, reason string) (Result, error) {
	ip := st.InProgress
	reason = plugin.CleanReason(reason)
	u.Log.Error("the update failed, rolling back", "version", ip.Version, "reason", reason)
	if ip.Phase != phaseBack {
		ip.Told = false // a new problem, with its own message
	}
	ip.Phase, ip.Reason = phaseBack, reason
	if err := u.save(st); err != nil {
		return "", err
	}
	var problems []string
	if _, cur := readSum(u.Bin, ip.OldSHA256); cur != nil {
		want := ip.NewSHA256
		if errors.Is(cur, os.ErrNotExist) {
			want = "" // for example removed by a virus scanner
		}
		old, err := readSum(u.oldExe(), ip.OldSHA256)
		if err == nil {
			err = u.replace(ctx, old, want)
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(err, errOther) {
			u.startAnyAgent(ctx)
			return u.other(st)
		}
		if err != nil {
			problems = append(problems, "the old pullgate.exe was not put back: "+err.Error())
		}
	}
	if err := u.startAgent(ctx, ip.From); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		problems = append(problems, err.Error())
	}
	failed := "❌ The update to " + message.Code(ip.Version) + " failed: " + message.Code(reason) + ". "
	if len(problems) > 0 {
		why := plugin.CleanReason(strings.Join(problems, "; "))
		return "", u.tellOnce(st, failed+"The rollback to "+message.Code(ip.From)+" had problems: "+message.Code(why)+
			". The PC tries again in a few minutes and at its next boot. Fix: run "+message.Code("install.ps1 -Version "+ip.From)+" on the PC as an administrator.", "the rollback had problems: "+why)
	}
	st.InProgress = nil
	if err := u.save(st); err != nil {
		return "", err
	}
	_ = os.Remove(u.newExe())
	u.reply(ip.Question, failed+"pullgate "+message.Code(ip.From)+" is back.")
	return ResFailed, nil
}

// tellOnce tells the owner about a problem of an update that stays in the
// state, but only about the first one: the update is tried again and again.
// It returns why as the error.
func (u *Updater) tellOnce(st *State, text, why string) error {
	if ip := st.InProgress; !ip.Told {
		ip.Told = true
		if err := u.save(st); err != nil {
			return err
		}
		u.reply(ip.Question, text)
	}
	return errors.New(why)
}

// errOther: pullgate.exe is neither the old nor the new file of the
// update, so an administrator installed another one meanwhile.
var errOther = errors.New("pullgate.exe is another file")

// other ends an update when an administrator installed another version
// meanwhile. That version stays.
func (u *Updater) other(st *State) (Result, error) {
	ip := st.InProgress
	st.InProgress = nil
	if err := u.save(st); err != nil {
		return "", err
	}
	_ = os.Remove(u.newExe())
	u.Log.Warn("another pullgate.exe was installed during the update; it stays", "version", ip.Version)
	u.reply(ip.Question, "The update to "+message.Code(ip.Version)+" stopped: another pullgate.exe was installed on the PC meanwhile. That one stays. Send <code>/update</code> to look again.")
	return ResFailed, nil
}

// replace stops the agent and puts b in the place of pullgate.exe, which
// must have the SHA-256 want ("": must not be there). The agent holds the lock of Root while it
// runs, and install-binary while it writes, so with this lock neither
// runs. The rename is atomic: pullgate.exe is the old file or the new one.
func (u *Updater) replace(ctx context.Context, b []byte, want string) error {
	if err := u.Tasks.StopAgent(ctx); err != nil {
		u.Log.Warn("stop the pullgate task", "err", err) // the lock below decides
	}
	lock, err := lockWithin(ctx, state.Dir{Path: u.Root}, u.StopWait)
	if err != nil {
		return fmt.Errorf("the pullgate agent did not stop: %w", err)
	}
	defer func() { _ = lock.Close() }()
	_, err = readSum(u.Bin, want)
	switch {
	case want == "" && errors.Is(err, os.ErrNotExist):
	case errors.Is(err, errSum):
		return fmt.Errorf("%w: %w", errOther, err)
	case err != nil:
		return fmt.Errorf("cannot read pullgate.exe: %w", err)
	}
	if err := os.Remove(u.agentFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cannot remove the old agent.json: %w", err)
	}
	// Windows can keep the file of a program open for a moment after it
	// ended.
	end := time.Now().Add(u.StopWait)
	for {
		err := state.WriteFileAtomic(u.Bin, b, 0o700)
		if err == nil || time.Now().After(end) {
			return err
		}
		if !sleep(ctx, 500*time.Millisecond) {
			return ctx.Err()
		}
	}
}

// startAnyAgent starts the task of the agent until an agent of any version
// runs, when no new version is in place to be judged.
func (u *Updater) startAnyAgent(ctx context.Context) {
	if err := u.startAgent(ctx, ""); err != nil {
		u.Log.Error("start the agent", "err", err)
	}
}

// startAgent starts the task of the agent, and returns nil when an agent
// of version ("": of any) said that it started and still runs StayUp later.
func (u *Updater) startAgent(ctx context.Context, version string) error {
	end := time.Now().Add(u.HealthWait)
	var last error
	var next time.Time
	for {
		// Again now and then: Task Scheduler ignores a start while it
		// still counts the old process as running.
		if time.Now().After(next) {
			last = u.Tasks.StartAgent(ctx)
			next = time.Now().Add(10 * time.Second)
		}
		if a, h, ok := u.runningAgent(); ok {
			defer func() { _ = windows.CloseHandle(h) }()
			if version != "" && a.Version != version {
				return fmt.Errorf("the agent that started is pullgate %s, not %s", a.Version, version)
			}
			ev, err := windows.WaitForSingleObject(h, uint32(u.StayUp.Milliseconds())) //nolint:gosec // a few seconds
			if err != nil || ev != uint32(windows.WAIT_TIMEOUT) {
				return fmt.Errorf("the agent of pullgate %s stopped again at once", a.Version)
			}
			return nil
		}
		if time.Now().After(end) {
			return errors.Join(fmt.Errorf("the agent of pullgate %s did not start in %s", version, u.HealthWait), last)
		}
		if !sleep(ctx, 500*time.Millisecond) {
			return ctx.Err()
		}
	}
}

// agentInfo is agent.json: the agent writes it when its setup is complete.
// The next versions of pullgate must write it too: the update task of the
// old version reads it.
type agentInfo struct {
	Version string `json:"version"`
	PID     uint32 `json:"pid"`
	Started int64  `json:"started"` // when the process was made, so another process with the PID does not count
}

// AgentStarted writes agent.json. The agent calls it after it loaded the
// configs and the token, before it starts the instances.
func (u *Updater) AgentStarted() error {
	if err := u.ensure(); err != nil {
		return err
	}
	t, err := processStart(windows.CurrentProcess())
	if err != nil {
		return err
	}
	b, err := json.Marshal(agentInfo{Version: u.Version, PID: windows.GetCurrentProcessId(), Started: t})
	if err != nil {
		return err
	}
	return state.WriteFileAtomic(u.agentFile(), append(b, '\n'), 0o600)
}

// runningAgent is the agent of agent.json, if it still runs.
func (u *Updater) runningAgent() (agentInfo, windows.Handle, bool) {
	var a agentInfo
	b, err := readPrivate(u.agentFile())
	if err != nil || json.Unmarshal(b, &a) != nil || a.PID == 0 {
		return a, 0, false
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, a.PID)
	if err != nil {
		return a, 0, false
	}
	t, err := processStart(h)
	ev, werr := windows.WaitForSingleObject(h, 0)
	if err != nil || werr != nil || t != a.Started || ev != uint32(windows.WAIT_TIMEOUT) {
		_ = windows.CloseHandle(h)
		return a, 0, false
	}
	return a, h, true
}

func processStart(h windows.Handle) (int64, error) {
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return 0, fmt.Errorf("read the start time of the agent: %w", err)
	}
	return created.Nanoseconds(), nil
}

// holdInstances takes the lock of every instance, as run and apply do. It
// returns the function that lets them go.
func (u *Updater) holdInstances(ctx context.Context) (func(), error) {
	var locks []*os.File
	release := func() {
		for _, l := range slices.Backward(locks) {
			_ = l.Close()
		}
	}
	if u.Cfg == nil {
		return release, errors.New("listener.toml cannot be read. Fix: run pullgate doctor on the PC")
	}
	ctx, cancel := context.WithTimeout(ctx, u.LockWait)
	defer cancel()
	// Also an instance that listener.toml no longer names: the agent may
	// still run it, with the list of its start.
	names := slices.Clone(u.Cfg.Instances)
	dirs, err := os.ReadDir(filepath.Join(u.Root, "state"))
	if err != nil {
		return release, fmt.Errorf("read the state folder: %w", err)
	}
	for _, e := range dirs {
		if n := e.Name(); e.IsDir() && config.ValidName(n) && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	for _, n := range names {
		d := state.Dir{Path: filepath.Join(u.Root, "state", n)}
		err := d.Ensure()
		if err == nil {
			var l *os.File
			if l, err = lockWithin(ctx, d, u.LockWait); err == nil {
				locks = append(locks, l)
			}
		}
		if errors.Is(err, state.ErrBusy) {
			return release, fmt.Errorf("the instance %s is still busy: %w", n, err)
		}
		if err != nil {
			return release, fmt.Errorf("cannot lock the instance %s: %w. Fix: repair the folder %s, or remove it when the instance is gone", n, err, d.Path)
		}
	}
	return release, nil
}

// lockWithin takes the lock of d, and waits for it for at most max.
func lockWithin(ctx context.Context, d state.Dir, max time.Duration) (*os.File, error) {
	end := time.Now().Add(max)
	for {
		l, err := d.Lock(false)
		if err == nil || !errors.Is(err, state.ErrBusy) || time.Now().After(end) {
			return l, err
		}
		if !sleep(ctx, 200*time.Millisecond) {
			return nil, err
		}
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

var errSum = errors.New("the SHA-256")

// readSum reads a protected file, and checks its SHA-256.
func readSum(p, sum string) ([]byte, error) {
	b, err := readPrivate(p)
	if err != nil {
		return nil, err
	}
	if got := sumOf(b); sum == "" || got != sum {
		return nil, fmt.Errorf("%w of %s is %s, not %s", errSum, filepath.Base(p), got, sum)
	}
	return b, nil
}
