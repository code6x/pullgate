package hostcheck

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// The results of one "pullgate host-check".
type Result string

const (
	// NoHostCheck: listener.toml has no [host_check] table.
	NoHostCheck Result = "no-host-check"
	// NotDue: a timer run, but the interval has not passed and there
	// was no boot since the last run.
	NotDue Result = "not-due"
	// Busy: another host check run, an apply or a run of an instance
	// holds a lock; the next timer run tries again.
	Busy Result = "busy"
	// The check ran: its exit was 0, 1, or something else.
	OK       Result = "ok"
	Problems Result = "problems"
	Failed   Result = "failed"
	// The results of "pullgate host-check --answer" (/host).
	Answered  Result = "answered"
	NoRequest Result = "no-request"
	// Limited: the last answer was less than AnswerGap ago.
	Limited Result = "limited"
)

// The triggers of a run, as the record keeps them.
const (
	TriggerTimer = "timer"
	TriggerBoot  = "boot"
	// TriggerFirst is the first run ever (no record yet).
	TriggerFirst = "first"
	// TriggerApply is followed by a space and the instance name.
	TriggerApply = "apply"
)

// UnitEnv is set by the units of the host check. As root, the check runs
// only there: a run by hand would have no read-only sandbox.
const UnitEnv = "PULLGATE_HOST_CHECK_UNIT"

// ListenerUnit is the unit of the listener; the heartbeat needs it active.
const ListenerUnit = "pullgate-listen.service"

// AliveMax is the oldest time of the listener's alive file that still
// counts as a live listener.
const AliveMax = 10 * time.Minute

// PingTimeout is the time limit of one heartbeat ping.
const PingTimeout = 10 * time.Second

// MessageLines is the most lines of the check that the message of an
// apply shows; NoticeLines the most that a notice shows; KeepLines the
// most that the record keeps.
const (
	MessageLines = 5
	NoticeLines  = 10
	KeepLines    = 20
)

// MaxOutput is the most output of the check that is kept (its end).
const MaxOutput = 64 << 10

// DefaultBootIDFile is the kernel's boot ID: new on each boot.
const DefaultBootIDFile = "/proc/sys/kernel/random/boot_id"

// DefaultUptimeFile is the kernel's uptime: the seconds since the boot.
const DefaultUptimeFile = "/proc/uptime"

// MaxCuts is how many cut runs in a row there may be before the timer stops
// trying at once: then the check counts as failed, and the next run comes
// when the interval has passed, or after a boot or an apply.
const MaxCuts = 3

// cmdPath is the PATH of the check command.
const cmdPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// Runner runs the host check. Fields with a nil or zero value get the
// production default.
type Runner struct {
	Cfg *config.HostCheck // nil: no host check
	// Instances are every instance config of the host and the instances
	// of listener.toml, also twice: a timer run takes the lock of each, so
	// it never runs during an apply.
	Instances []string
	// Approver is the name of the approver id of the first channel, which
	// gets the notices of the host check. nil refuses every /host.
	Approver func(id string) (name string, ok bool)
	// Refused is why the plugin of the first channel is refused
	// (plugin.BadChannels), or nil. Then nobody can approve, so the
	// listener counts as not alive, and it gets no notice and no answer.
	Refused error
	// AliveFile is the listener's alive file (listener.AliveFile).
	AliveFile string
	StateBase string     // /var/lib/pullgate
	Spool     spool.Dirs // Base/_host
	Owners    spool.Owners
	UID       uint32 // root: the owner of the gate files
	Host      string // the host name in the notices
	Log       *slog.Logger
	Now       func() time.Time
	// BootIDFile: "" is DefaultBootIDFile. Only tests set it.
	BootIDFile string
	// UptimeFile: "" is DefaultUptimeFile. Only tests set it.
	UptimeFile string
	// HTTP is the client of the heartbeat; nil is NewHTTPClient().
	HTTP *http.Client
	// ListenerActive says whether the listener unit is active; nil asks
	// systemctl.
	ListenerActive func(ctx context.Context) bool
	// LockWait is how long a run after an apply waits for the lock of
	// the host check; 0 is the timeout of the check plus one minute.
	LockWait time.Duration
}

// Dir is the state folder of the host check: StateBase/_host.
func (r *Runner) Dir() state.Dir {
	return state.Dir{Path: filepath.Join(r.StateBase, state.HostDirName)}
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Prepare makes the folders of the host check as root: the state folder
// (root, 0700) and the outbox. It also makes the lock file of each instance
// that never ran, so a timer run can hold it and the first run of the
// instance waits. It runs before the sandbox of the unit (ExecStartPre=+),
// where these paths cannot be made. A lock file that cannot be made is only
// logged: a timer run then skips the check (instanceLocks), and a run after
// an apply needs no instance lock.
func (r *Runner) Prepare() error {
	if err := r.makeDir(); err != nil {
		return err
	}
	for _, n := range r.Instances {
		if err := (state.Dir{Path: filepath.Join(r.StateBase, n)}).EnsureLock(); err != nil {
			r.Log.Error("make the lock file of an instance; no timer run of the host check until it is there. Fix: run pullgate doctor", "instance", n, "err", err)
		}
	}
	return r.Spool.Ensure(r.UID, r.Owners)
}

// makeDir makes the state folder of the host check (root, 0700).
func (r *Runner) makeDir() error {
	d := r.Dir()
	if err := os.MkdirAll(d.Path, 0o700); err != nil {
		return fmt.Errorf("make %s: %w", d.Path, err)
	}
	return os.Chmod(d.Path, 0o700)
}

// Run is one timer run: it runs the check when the interval has passed
// or a boot happened since the last run, or the last run was cut before it
// had a result, and when no apply or run of any
// instance holds its lock (it never sees a half-applied host). It sends
// a notice when the result differs from what the owner saw last.
func (r *Runner) Run(ctx context.Context) (Result, error) {
	if r.Cfg == nil {
		r.Log.Info("no host check: listener.toml has no [host_check] table; nothing to do")
		return NoHostCheck, nil
	}
	d := r.Dir()
	lock, err := d.Lock(false)
	if errors.Is(err, state.ErrBusy) {
		r.Log.Info("busy: another host check run holds the lock; no timer run now")
		return Busy, nil
	}
	if err != nil {
		return "", fmt.Errorf("the lock of the host check: %w. Fix: run pullgate doctor", err)
	}
	defer func() { _ = lock.Close() }()
	rec, err := d.LoadHostCheck()
	if err != nil {
		return "", err
	}
	now := r.now()
	boot := r.bootID()
	trigger := ""
	switch {
	case rec.RunAt.IsZero():
		trigger = TriggerFirst
	case boot != "" && rec.BootID != boot:
		trigger = TriggerBoot
	case rec.Result == state.HostStarted:
		// This run holds the lock, so the last run was cut before it had
		// a result (its unit was stopped, or the host went down). Run it
		// again, for the same reason; the run after an apply for the
		// timer, because its apply no longer waits for it.
		trigger = rec.Trigger
		if trigger != TriggerBoot && trigger != TriggerFirst {
			trigger = TriggerTimer
		}
	case r.Cfg.Every > 0 && due(now, rec.RunAt, r.Cfg.Every):
		trigger = TriggerTimer
	case (strings.HasPrefix(rec.Trigger, TriggerApply+" ") || r.Cfg.Every == 0) && rec.Key != rec.SentKey && r.noticeRoom(rec, now):
		// The owner has not seen this result: the apply did not show it
		// in full (it stopped waiting, or cut the lines), or, with
		// interval = "off", notices_per_day held its notice back. The
		// next timer run with room for a notice sends it.
		trigger = TriggerTimer
	case rec.Key != rec.SentKey && !r.noticeRoom(rec, now):
		r.Log.Info("not due: a result is not sent yet, and notices_per_day is reached; a later run sends it", "last", rec.RunAt, "limit", r.Cfg.NoticesPerDay)
		return NotDue, nil
	default:
		r.Log.Info("not due: the interval has not passed, and there was no boot since the last run", "last", rec.RunAt, "interval", r.Cfg.Interval)
		return NotDue, nil
	}
	if rec.Result == state.HostStarted && rec.Cuts+1 >= MaxCuts {
		// For example, the check takes all the memory, and systemd stops the
		// unit, or the host goes down. Without this it would run on every
		// tick of the timer, or after each boot, and the owner would hear
		// nothing.
		if boot != "" {
			rec.BootID = boot
		}
		return r.finish(ctx, d, rec, trigger, "", -1, "the last "+strconv.Itoa(MaxCuts)+" runs were cut before they had a result; see journalctl -u 'pullgate-host-check*'")
	}
	locks, why := r.instanceLocks()
	defer func() {
		for _, l := range locks {
			_ = l.Close()
		}
	}()
	if why != "" {
		r.Log.Info("busy: " + why + "; the next timer run tries again")
		return Busy, nil
	}
	return r.check(ctx, d, rec, trigger, boot)
}

// due says whether a timer run is due: every has passed since last (with
// one minute of slack for the timer), or the clock went back.
func due(now, last time.Time, every time.Duration) bool {
	if last.IsZero() {
		return true
	}
	d := now.Sub(last)
	return d < 0 || d >= every-time.Minute
}

// instanceLocks takes the lock of each instance with no wait, and
// checks that no apply is in progress (also one staged for a boot,
// whose health after the boot has not run yet). why is "" when all is
// free; else the caller closes the locks and skips the run.
func (r *Runner) instanceLocks() ([]*os.File, string) {
	var locks []*os.File
	seen := map[string]bool{}
	for _, n := range r.Instances {
		if seen[n] {
			continue // its lock is held already
		}
		seen[n] = true
		sd := state.Dir{Path: filepath.Join(r.StateBase, n)}
		l, err := sd.LockReadOnly()
		if errors.Is(err, fs.ErrNotExist) {
			// It never ran, and its first run could start and apply
			// during the check. Prepare makes the file before each run.
			return locks, "instance " + n + " has no lock file yet"
		}
		if errors.Is(err, state.ErrBusy) {
			return locks, "a run or an apply of instance " + n + " holds its lock"
		}
		if err != nil {
			return locks, "the lock of instance " + n + " cannot be taken (" + err.Error() + ")"
		}
		locks = append(locks, l)
		st, err := sd.Load()
		if err != nil {
			return locks, "the state of instance " + n + " cannot be read (" + err.Error() + "). If the instance is gone, remove the config " + n + ".toml"
		}
		if st.InProgress != nil {
			// Also an apply that was cut off: then the timer runs stop
			// until the owner resolves it (pullgate status NAME), the
			// heartbeat stops, and doctor reports the old last run.
			// Nothing clears it by itself when the instance does not run
			// any more: off, paused, or no timer.
			r.Log.Warn("busy: an apply of instance "+n+" is in progress, or was cut off; no host check run until it ends. Fix: if none runs, look at the host, then run as root pullgate status "+n+" --resume, or remove the config "+n+".toml if the instance is gone", "instance", n, "phase", st.InProgress.Phase)
			return locks, "an apply of instance " + n + " is in progress (phase " + st.InProgress.Phase + ")"
		}
	}
	return locks, ""
}

// AfterApply is the run after an apply, a rollback or a health after the
// boot of instance name. That run holds the lock of its instance, so this
// takes no instance lock; it waits for the lock of the host check. The
// owner sees the result in the message of the apply, so it sends no
// notice.
func (r *Runner) AfterApply(ctx context.Context, name string) (Result, error) {
	if r.Cfg == nil {
		r.Log.Info("no host check: listener.toml has no [host_check] table; nothing to do")
		return NoHostCheck, nil
	}
	if !config.ValidName(name) {
		return "", fmt.Errorf("%q is not an instance name. Fix: give the name of the instance that was applied", name)
	}
	d := r.Dir()
	wait := r.LockWait
	if wait == 0 {
		wait = r.Cfg.Timeout.Duration + time.Minute
	}
	until := time.Now().Add(wait)
	var lock *os.File
	for {
		l, err := d.Lock(false)
		if err == nil {
			lock = l
			break
		}
		if !errors.Is(err, state.ErrBusy) {
			return "", fmt.Errorf("the lock of the host check: %w. Fix: run pullgate doctor", err)
		}
		if time.Now().After(until) {
			r.Log.Warn("busy: another host check run held the lock too long; no run after this apply", "instance", name)
			return Busy, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	defer func() { _ = lock.Close() }()
	rec, err := d.LoadHostCheck()
	if err != nil {
		return "", err
	}
	// Read the ID under the lock and before the check: the check then runs
	// after the apply that waits for this ID.
	id, err := d.HostApplyID(name)
	if err != nil {
		r.Log.Warn("host check: the apply gets no result of this run; the timer sends it", "instance", name, "err", err)
	}
	res, err := r.check(ctx, d, rec, TriggerApply+" "+name, r.bootID())
	if err != nil || id == "" {
		return res, err
	}
	if now, err := d.HostApplyID(name); err != nil || now != id {
		// The apply stopped waiting, and removed its files.
		r.Log.Info("host check: no apply waits for this result; the timer sends it", "instance", name)
		return res, nil
	}
	if err := d.SaveHostApply(name, id, rec); err != nil {
		r.Log.Warn("host check: write the result for the apply; the timer sends it", "instance", name, "err", err)
	}
	if now, err := d.HostApplyID(name); err != nil || now != id {
		// It stopped waiting while the file was written. DropHostApply
		// removes the ID first, so one of the two removes the file. No
		// other run writes it now: this one holds the lock.
		if err := d.DropHostApplyResult(name); err != nil {
			r.Log.Warn("host check: remove the result that no apply waits for", "instance", name, "err", err)
		}
	}
	return res, nil
}

// check runs the command, writes the record, sends the notice that the
// result needs and pings the heartbeat. The record says "started" while
// the command runs, so a run that is killed never reads as OK.
func (r *Runner) check(ctx context.Context, d state.Dir, rec *state.HostCheck, trigger, boot string) (Result, error) {
	if rec.Result == state.HostStarted {
		rec.Cuts++ // the last run was cut
	} else {
		rec.Cuts = 0
	}
	rec.RunAt, rec.Trigger, rec.Result, rec.Exit = r.now(), trigger, state.HostStarted, -1
	if boot != "" {
		rec.BootID = boot
	}
	if err := d.SaveHostCheck(rec); err != nil {
		return "", fmt.Errorf("write the host check record: %w. Fix: run pullgate doctor", err)
	}
	out, exit, why := r.runCommand(ctx)
	if ctx.Err() != nil {
		return "", fmt.Errorf("the host check was stopped: %w", ctx.Err())
	}
	return r.finish(ctx, d, rec, trigger, out, exit, why)
}

// finish writes the result of a run into the record, sends the notice that
// it needs and pings the heartbeat.
func (r *Runner) finish(ctx context.Context, d state.Dir, rec *state.HostCheck, trigger, out string, exit int, why string) (Result, error) {
	now := r.now()
	rec.Cuts = 0
	res := r.result(rec, out, exit, why)
	r.Log.Info("host check", "trigger", trigger, "result", string(res), "exit", exit, "problems", rec.Problems)
	if strings.HasPrefix(trigger, TriggerApply+" ") {
		// No notice: the message of the apply shows this result. The
		// apply marks it as seen once its message is in the outbox
		// (MarkShown); a result that no message shows stays unseen, so the
		// timer sends it.
	} else if rec.Key != rec.SentKey {
		if r.notice(rec, now, trigger) {
			rec.SentKey, rec.SentAt = rec.Key, now
		}
	}
	rec.Ping, rec.PingAt = r.heartbeat(ctx, res == OK), r.now()
	if err := d.SaveHostCheck(rec); err != nil {
		return "", fmt.Errorf("write the host check record: %w. Fix: run pullgate doctor", err)
	}
	return res, nil
}

// runCommand runs the check as root with the timeout. exit is -1 for a
// timeout, a signal or no start; why then says which.
func (r *Runner) runCommand(parent context.Context) (out string, exit int, why string) {
	argv := r.Cfg.Command
	if err := config.CheckProgram(argv[0], r.UID); err != nil {
		return "", -1, "the program is not safe: " + err.Error()
	}
	ctx, cancel := context.WithTimeout(parent, r.Cfg.Timeout.Duration)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // argv comes from root's listener.toml (rule 1)
	cmd.Env = []string{"PATH=" + cmdPath, "LANG=C.UTF-8", "PULLGATE_HOST_CHECK=1"}
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	buf := &tailBuf{}
	cmd.Stdout, cmd.Stderr = buf, buf
	err := cmd.Run()
	out = string(buf.b)
	switch {
	case err == nil:
		return out, 0, ""
	case parent.Err() != nil:
		return out, -1, "stopped"
	case ctx.Err() != nil:
		return out, -1, "timed out after " + r.Cfg.Timeout.String()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() >= 0 {
		return out, ee.ExitCode(), ""
	}
	if errors.As(err, &ee) {
		return out, -1, "killed by a signal"
	}
	return out, -1, "it did not start: " + err.Error()
}

// result writes the result of one run into rec.
func (r *Runner) result(rec *state.HostCheck, out string, exit int, why string) Result {
	now := r.now()
	prev := rec.Key
	rec.Exit, rec.Problems = exit, 0
	var res Result
	switch exit {
	case 0:
		res, rec.Result, rec.Key, rec.Text = OK, state.HostOK, "", ""
	case 1:
		lines := problemLines(out)
		h := sha256.Sum256([]byte(strings.Join(lines, "\n")))
		res, rec.Result, rec.Problems = Problems, state.HostProblems, len(lines)
		rec.Key = "problems:" + hex.EncodeToString(h[:])
		rec.Text = strings.Join(firstN(lines, KeepLines), "\n")
	default:
		res, rec.Result, rec.Key = Failed, state.HostFailed, "failed"
		t := message.Tail(out, MessageLines)
		if why != "" {
			t = strings.TrimSpace(t + "\n" + message.CutLine(why))
		}
		rec.Text = t
	}
	if rec.Key != prev || rec.Since.IsZero() {
		rec.Since = now
	}
	return res
}

// problemLines are the lines of a check that exited 1: each cleaned and
// cut, without empty lines.
func problemLines(out string) []string {
	var lines []string
	for l := range strings.SplitSeq(out, "\n") {
		if c := message.CutLine(message.Clean(l)); c != "" {
			lines = append(lines, c)
		}
	}
	return lines
}

func firstN(lines []string, n int) []string {
	if len(lines) > n {
		return lines[:n]
	}
	return lines
}

// Lines is the result of rec for the message of an apply (DESIGN.md
// section 32): "host check: OK", or the head line and the first lines of
// the check, as code.
func Lines(rec *state.HostCheck, n int) string {
	switch rec.Result {
	case state.HostOK:
		return "host check: OK"
	case state.HostProblems:
		s := "⚠ host check: PROBLEMS (" + strconv.Itoa(rec.Problems) + ")"
		if t := strings.Join(firstN(strings.Split(rec.Text, "\n"), n), "\n"); strings.TrimSpace(t) != "" {
			s += "\n<pre>" + html.EscapeString(t) + "</pre>"
		}
		return s
	case state.HostFailed:
		s := "⚠ host check failed (" + exitText(rec.Exit) + ")"
		if o := message.Output(rec.Text, n); o != "" {
			s += "\n" + o
		}
		return s
	}
	return "⚠ host check: no result. Fix: see journalctl -u 'pullgate-host-check*'"
}

func exitText(exit int) string {
	if exit < 0 {
		return "timed out, killed or did not start"
	}
	return "exit " + strconv.Itoa(exit)
}

// recentNotices are the notices of rec in the 24 hours around now.
func recentNotices(rec *state.HostCheck, now time.Time) []time.Time {
	var recent []time.Time
	for _, t := range rec.Notices {
		if d := now.Sub(t); d < 24*time.Hour && d > -24*time.Hour {
			recent = append(recent, t)
		}
	}
	return recent
}

// noticeRoom says whether notices_per_day allows one more notice now.
func (r *Runner) noticeRoom(rec *state.HostCheck, now time.Time) bool {
	return len(recentNotices(rec, now)) < r.Cfg.NoticesPerDay
}

// notice sends one notice of a timer or boot run, within
// notices_per_day. It reports whether it went to the outbox.
func (r *Runner) notice(rec *state.HostCheck, now time.Time, trigger string) bool {
	recent := recentNotices(rec, now)
	rec.Notices = recent
	if r.Refused != nil {
		r.Log.Error("no host check notice: the first channel is refused; a later run sends it", "err", r.Refused)
		return false
	}
	if len(recent) >= r.Cfg.NoticesPerDay {
		r.Log.Warn("notices_per_day of [host_check] reached; no notice now, a later run sends it", "limit", r.Cfg.NoticesPerDay)
		return false
	}
	var body string
	switch rec.Result {
	case state.HostOK:
		body = "✅ host check: OK again."
	case state.HostProblems:
		body = Lines(rec, NoticeLines) + "\nFound: " + rec.Since.UTC().Format("2006-01-02 15:04 MST")
	default:
		body = Lines(rec, MessageLines) + "\nSo pullgate does not know the state of the host. The next notice comes when the result changes."
	}
	if trigger == TriggerBoot {
		body += "\n(the first run after a boot)"
	}
	head := "pullgate on <b>" + html.EscapeString(r.Host) + "</b>, host check"
	if _, err := r.Spool.Send(r.Owners.ListenerGID, spool.Message{Kind: spool.KindNotice, Text: head + "\n" + body}); err != nil {
		// A failed try counts against notices_per_day too: with
		// interval = "off", a broken outbox must not run the check
		// again on every tick of the timer.
		rec.Notices = append(rec.Notices, now)
		r.Log.Error("write a host check notice to the outbox", "err", err)
		return false
	}
	rec.Notices = append(rec.Notices, now)
	return true
}

// bootID is the kernel's boot ID, or "" when it cannot be read.
func (r *Runner) bootID() string {
	p := r.BootIDFile
	if p == "" {
		p = DefaultBootIDFile
	}
	b, err := os.ReadFile(p) //nolint:gosec // the kernel's file, or a test file
	if err != nil {
		r.Log.Warn("read the boot ID; no run after a boot is known", "err", err)
		return ""
	}
	return strings.TrimSpace(string(b))
}

// uptime is the time since the boot; ok is false when it cannot be read.
func (r *Runner) uptime() (up time.Duration, ok bool) {
	p := r.UptimeFile
	if p == "" {
		p = DefaultUptimeFile
	}
	b, err := os.ReadFile(p) //nolint:gosec // the kernel's file, or a test file
	if err != nil {
		return 0, false
	}
	first, _, _ := strings.Cut(strings.TrimSpace(string(b)), " ")
	s, err := strconv.ParseFloat(first, 64)
	if err != nil || !(s >= 0 && s < 1e9) { // also refuses NaN
		return 0, false
	}
	return time.Duration(s * float64(time.Second)), true
}

// tailBuf keeps the last MaxOutput bytes of the output.
type tailBuf struct{ b []byte }

func (t *tailBuf) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if over := len(t.b) - MaxOutput; over > 0 {
		t.b = append(t.b[:0], t.b[over:]...)
	}
	return len(p), nil
}

// Status is the text of "pullgate status --host" (DESIGN.md section 32):
// the last result, its time and what started it, and the heartbeat. It
// never shows a heartbeat URL.
func Status(cfg *config.HostCheck, rec *state.HostCheck) string {
	head, lines, tail := status(cfg, rec)
	var b strings.Builder
	b.WriteString(head)
	for _, l := range lines {
		b.WriteString("  " + l + "\n")
	}
	b.WriteString(tail)
	return b.String()
}

// status is the text of Status in three parts: the result, the lines of the
// check, and the timer and the heartbeat.
func status(cfg *config.HostCheck, rec *state.HostCheck) (head string, lines []string, tail string) {
	if cfg == nil {
		return "host check: none ([host_check] is not set in listener.toml)\n", nil, ""
	}
	t := func(x time.Time) string { return x.UTC().Format("2006-01-02 15:04 MST") }
	by := ""
	if rec.Trigger != "" {
		by = ", " + rec.Trigger
	}
	switch rec.Result {
	case state.HostOK:
		head = fmt.Sprintf("host check: OK (last run %s%s)\n", t(rec.RunAt), by)
	case state.HostProblems:
		head = fmt.Sprintf("host check: PROBLEMS (%d) since %s (last run %s%s)\n", rec.Problems, t(rec.Since), t(rec.RunAt), by)
	case state.HostFailed:
		head = fmt.Sprintf("host check: failed since %s (%s; last run %s%s)\n", t(rec.Since), exitText(rec.Exit), t(rec.RunAt), by)
	case state.HostStarted:
		head = fmt.Sprintf("host check: a run started %s%s and has no result yet (it still runs, or it was stopped or killed; see journalctl -u 'pullgate-host-check*')\n", t(rec.RunAt), by)
	default:
		head = "host check: not run yet\n"
	}
	// While a run has no result, the lines are of the run before it.
	if rec.Text != "" && rec.Result != state.HostStarted {
		lines = strings.Split(rec.Text, "\n")
	}
	interval := cfg.Interval
	if cfg.Every > 0 {
		interval = "every " + interval
	} else {
		interval = "off: only after applies and boots"
	}
	tail = "timer: " + interval + "\n"
	switch {
	case cfg.HeartbeatURLFile == "":
		tail += "heartbeat: not set\n"
	case rec.Ping == "":
		tail += "heartbeat: no ping yet\n"
	default:
		tail += fmt.Sprintf("heartbeat: %s (%s)\n", pingText(rec.Ping), t(rec.PingAt))
	}
	return head, lines, tail
}

func pingText(p string) string {
	switch p {
	case PingOK:
		return "ping sent"
	case PingFail:
		return "fail ping sent"
	case PingSilent:
		return "no ping on purpose (problems, a failed check or a dead listener)"
	case PingFailed:
		return "the last ping failed; see the journal"
	case PingBadFile:
		return "a URL file did not pass its check; run pullgate doctor"
	case PingNone:
		return "not set"
	}
	return "unknown"
}

// AfterApplyUnit is the unit of the run after an apply of name.
func AfterApplyUnit(name string) string { return "pullgate-host-check@" + name + ".service" }

// Message runs the host check after an apply of name, in its unit, and
// returns its lines for the message of the apply. start starts the unit
// and waits for its end. It waits at most the timeout of the check plus
// two minutes. The run writes its result under the ID of this apply; with
// no result under that ID, the line says so: the apply's own result never
// depends on it. The caller holds the lock of the instance.
//
// The caller runs shown once the message with the lines is in the outbox of
// the channel that gets the notices of the host check. It marks the result
// as seen. It is nil when the lines do not show the result in full.
//
// room is the most characters that the lines may take in the message
// (message.Len). Longer lines are cut to their first line and a pointer
// to pullgate status --host; then shown is nil, so the timer sends the
// result in full.
func Message(ctx context.Context, r *Runner, name string, room int, start func(ctx context.Context, unit string) error) (lines string, shown func(context.Context)) {
	unit := AfterApplyUnit(name)
	d := r.Dir()
	id, aerr := "", r.makeDir()
	if aerr == nil {
		id, aerr = d.AskHostApply(name)
	}
	if aerr != nil {
		// The check still runs: its record and heartbeat do not need the ID.
		r.Log.Warn("host check: write the ID of this apply; its message gets no result", "instance", name, "err", aerr)
		id = ""
	}
	defer func() {
		if err := d.DropHostApply(name); err != nil {
			r.Log.Warn("host check: remove the files of this apply", "instance", name, "err", err)
		}
	}()
	cctx, cancel := context.WithTimeout(ctx, r.Cfg.Timeout.Duration+2*time.Minute)
	err := start(cctx, unit)
	cancel()
	rec, lerr := d.LoadHostApply(name, id)
	if lerr == nil && rec.Result != state.HostStarted && rec.Result != "" {
		l := Lines(rec, MessageLines)
		if message.Len(l) > room {
			first, _, _ := strings.Cut(l, "\n")
			return first + " (the lines: pullgate status --host)", nil
		}
		return l, func(ctx context.Context) { r.MarkShown(ctx, rec) }
	}
	r.Log.Warn("host check: no result after this apply", "unit", unit, "start_failed", err != nil, "result_err", lerr)
	return "⚠ host check: no result after this apply. Fix: see journalctl -u " + unit, nil
}

// MarkShown records that the owner saw the result of seen last, in the
// message of an apply, so the timer does not send it again (DESIGN.md
// section 32). It takes the lock of the host check for at most 10 seconds;
// without it the record keeps what the owner saw before. A newer run may
// have replaced the record meanwhile: its result then stays unseen, also
// when the owner saw the same problems before this result. The order is
// that of the runs, not of the marks: SentAt gets the time of the run, and
// when the owner saw a newer run already, nothing changes.
func (r *Runner) MarkShown(ctx context.Context, seen *state.HostCheck) {
	d := r.Dir()
	until := time.Now().Add(10 * time.Second)
	for {
		l, err := d.Lock(false)
		if err == nil {
			defer func() { _ = l.Close() }()
			break
		}
		if !errors.Is(err, state.ErrBusy) || time.Now().After(until) {
			r.Log.Warn("host check: could not mark the result as shown; the timer may send it once more", "err", err)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
	rec, err := d.LoadHostCheck()
	if err != nil || rec.SentAt.After(seen.RunAt) {
		return
	}
	rec.SentKey, rec.SentAt = seen.Key, seen.RunAt
	if err := d.SaveHostCheck(rec); err != nil {
		r.Log.Warn("host check: could not mark the result as shown; the timer may send it once more", "err", err)
	}
}
