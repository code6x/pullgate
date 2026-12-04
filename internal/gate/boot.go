package gate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/ghdeploy"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/state"
)

// An apply that ends with a reboot (DESIGN.md section 10, "An apply
// that ends with a reboot").

// The results of the boot phase.
const (
	// Staged: apply exited 10, the phase boot is saved, and the reboot
	// command ran (or failed: then the notice says to reboot by hand).
	Staged Result = "staged"
	// Waiting: the phase boot waits for the reboot; nothing was done.
	Waiting Result = "waiting-for-reboot"
)

// ApplyExitStaged is the exit status of apply that means "staged; a
// reboot finishes it". It counts only when [commands] reboot is set.
const ApplyExitStaged = 10

// DefaultBootIDFile is the kernel's boot ID: new on each boot.
const DefaultBootIDFile = "/proc/sys/kernel/random/boot_id"

// RebootTimeout is the most time the reboot command may take. It asks
// for the reboot and returns; the reboot itself comes after.
const RebootTimeout = 2 * time.Minute

// BootWaitNotice is how long the phase boot waits before a notice that
// the host has not rebooted yet (or that health after the boot has not
// run), and then between two such notices.
const BootWaitNotice = 24 * time.Hour

// rebootGrace is how long root waits after the reboot command was ended
// by a signal, before it says that the command failed: a shutdown stops
// that command and pullgate at about the same time. Tests make it short.
var rebootGrace = 10 * time.Second

// killedBySignal reports whether a command ended by a signal.
func killedBySignal(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled()
}

// errStaged: apply exited 10 and [commands] reboot is set. Health did
// not run.
var errStaged = errors.New("apply staged the change; a reboot finishes it")

// stagedOr turns the error of apply into errStaged when apply exited 10
// and the config has reboot. A re-apply of the applied commit cannot end
// with a reboot: there, exit 10 is a failure.
func stagedOr(err error, reboot, reapply bool) error {
	if exitCode(err) != ApplyExitStaged {
		return err
	}
	switch {
	case !reboot:
		return fmt.Errorf("%w (exit 10 means \"staged; a reboot finishes it\" only when [commands] reboot is set; without it, it is a failure)", err)
	case reapply:
		return fmt.Errorf("%w (staged for a reboot, but applying the same commit again cannot end with a reboot)", err)
	}
	return errStaged
}

// fullSHARE is the form of a full commit ID (SHA-1 or SHA-256).
var fullSHARE = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// bootIDRE is the form of a boot ID: a UUID.
var bootIDRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// bootID reads the kernel's boot ID.
func (e *Env) bootID() (string, error) {
	p := e.BootIDFile
	if p == "" {
		p = DefaultBootIDFile
	}
	// Only a regular file (the kernel's /proc file is one), with no
	// link and no wait, and at most 128 bytes: a UUID is 37.
	f, err := os.OpenFile(p, reportReadFlags, 0) //nolint:gosec // a kernel file, or the file of a test
	if err != nil {
		return "", fmt.Errorf("read the boot ID: %w. Fix: check that %s can be read", err, p)
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("read the boot ID: %s is not a regular file. Fix: check the kernel of the host", p)
	}
	b, err := io.ReadAll(io.LimitReader(f, 128))
	if err != nil {
		return "", fmt.Errorf("read the boot ID: %w. Fix: check that %s can be read", err, p)
	}
	id := strings.TrimSpace(string(b))
	if !bootIDRE.MatchString(id) {
		return "", fmt.Errorf("the boot ID in %s is not a UUID. Fix: check the kernel of the host", p)
	}
	return id, nil
}

// bootSHA is the commit that the phase stages: SHA in phase boot, the
// old SHA in phase boot-rollback.
func bootSHA(ip *state.InProgress) string {
	if ip.Phase == state.PhaseBootRollback {
		return ip.OldSHA
	}
	return ip.SHA
}

// stage saves the phase boot (or boot-rollback) after apply exited 10,
// reports, and runs the reboot command. st.InProgress is the phase apply
// (or rollback) of the step; its start time stays, so the GitHub
// deployment of the step is still found (DESIGN.md section 22). failure
// is the reason of the failed apply, for boot-rollback.
func (e *Env) stage(ctx context.Context, st *state.State, phase string, qid int64, report, failure string) (Result, error) {
	ip := st.InProgress
	id, err := e.bootID()
	if err != nil {
		// Without a boot ID no reboot can be seen: fail closed. The phase
		// apply (or rollback) stays, and the next start pauses.
		return "", fmt.Errorf("apply staged the change, but %w", err)
	}
	before := *ip
	ip.Phase, ip.BootID, ip.Staged, ip.Question, ip.Failure = phase, id, e.now(), qid, failure
	if err := e.Dir.Save(st); err != nil {
		*ip = before // the file has the phase before: the next start pauses
		return "", err
	}
	sha := bootSHA(ip)
	// No question asked before the staging may apply after it: a tap that
	// waits for the lock while health after the boot runs would apply
	// once the phase ends. The next run after the boot asks again.
	if len(st.Questions) > 0 {
		e.dropQuestions(st, "pullgate waits for the reboot of "+code(sha)+". The next run after the boot asks again.")
		if err := e.Dir.Save(st); err != nil {
			e.Log.Error("save the state after closing the questions", "err", err)
		}
	}
	e.Log.Info("staged; the host reboots now", "phase", phase, "sha", sha)
	text := "⏳ " + code(sha) + " is staged. The host reboots now; pullgate reports after the boot."
	if phase == state.PhaseBootRollback {
		text = "❌ The apply of " + code(ip.SHA) + " failed (" + message.Reason(failure) + "). The rollback to " + code(sha) + " is staged. The host reboots now; pullgate reports after the boot."
	}
	e.reply(qid, withReport(text, report))
	e.ghSend() // what waits goes out before the reboot
	argv := e.Cfg.Commands.Reboot
	// As for apply: in a rollback, PULLGATE_SHA is the commit that boots
	// (the last good one), and PULLGATE_OLD_SHA the one that failed.
	c := cmdEnv{SHA: ip.SHA, OldSHA: ip.OldSHA}
	if phase == state.PhaseBootRollback {
		c = cmdEnv{SHA: ip.OldSHA, OldSHA: ip.SHA, Rollback: true}
	}
	rerr := e.runRootFor(ctx, "reboot", argv, c, RebootTimeout)
	if rerr != nil && killedBySignal(rerr) && ctx.Err() == nil {
		// The shutdown may stop the reboot command a moment before it
		// stops pullgate: wait a little before a "failed" reply.
		select {
		case <-ctx.Done():
		case <-time.After(rebootGrace):
		}
	}
	if stopped(ctx, rerr) || (rerr != nil && ctx.Err() != nil) {
		return Staged, nil // the reboot stops pullgate: the phase is saved
	}
	if rerr != nil {
		e.Log.Error("the reboot command failed; reboot the host by hand", "err", rerr)
		e.reply(qid, "⚠ The reboot command failed ("+message.Reason(rerr.Error())+"). "+code(sha)+" stays staged. Reboot the host by hand: pullgate reports after the boot.")
	}
	return Staged, nil
}

// AfterBoot is "pullgate apply NAME --after-boot", from
// pullgate-boot@NAME.service at each boot. It acts only in the phase boot
// or boot-rollback, and only when the boot ID is not the one of the
// staging: then it runs health and ends the apply (or the rollback).
func (e *Env) AfterBoot(ctx context.Context) (Result, error) {
	if err := e.Dir.Ensure(); err != nil {
		return "", err
	}
	lock, err := e.Dir.Lock(true)
	if err != nil {
		return "", err
	}
	defer func() { _ = lock.Close() }()
	e.ghOpen()
	defer e.ghDone()
	st, err := e.Dir.Load()
	if err != nil {
		return "", err
	}
	e.ghCheck(st)
	ip := st.InProgress
	if !ip.Booting() {
		e.Log.Info("after the boot: nothing waits for a reboot")
		return Nothing, nil
	}
	if !bootIDRE.MatchString(ip.BootID) || !fullSHARE.MatchString(ip.SHA) || (ip.OldSHA != "" && !fullSHARE.MatchString(ip.OldSHA)) || (ip.Phase == state.PhaseBootRollback && ip.OldSHA == "") {
		// Only a broken state file has this: no reboot can be seen.
		return "", fmt.Errorf("the phase %s in the state file has no valid boot ID or commit, so pullgate cannot see whether the host rebooted or what booted. Fix: check the host, then run as root: pullgate status %s --resume", ip.Phase, e.Cfg.Name)
	}
	id, err := e.bootID()
	if err != nil {
		return "", err
	}
	if id == ip.BootID {
		e.Log.Info("after the boot: the host has not rebooted since the change was staged", "sha", bootSHA(ip))
		return Waiting, nil
	}
	if res, why := Paused, "paused"; e.Dir.Paused() || e.Cfg.Mode == config.ModeOff {
		if !e.Dir.Paused() {
			res, why = Off, "off (mode = \"off\")"
		}
		// Nothing runs health later in this boot by itself: say so.
		e.Log.Info("after the boot: health after the boot does not run", "why", why, "sha", bootSHA(ip))
		fix := "set the mode back to ask or auto"
		if res == Paused {
			fix = "send /resume " + e.Cfg.Name + " after a /pause, or as root remove " + e.Dir.PauseFile() + " (not pullgate status --resume: it ends the wait for the reboot)"
		}
		e.notice("⚠ The host rebooted, but " + e.Cfg.Name + " is " + why + ", so health after the boot of " + code(bootSHA(ip)) + " did not run. pullgate still waits for it. Fix: " + fix + ", then run as root: <code>systemctl start pullgate-boot@" + e.Cfg.Name + ".service</code>")
		return res, nil
	}
	t, err := e.newTrees()
	if err != nil {
		return "", err
	}
	defer t.remove()
	sha, old := ip.SHA, ip.OldSHA
	e.Log.Info("after the boot: health runs", "phase", ip.Phase, "sha", bootSHA(ip))
	if ip.Phase == state.PhaseBootRollback {
		rk := e.ghStepKey(ip, ghdeploy.RoleRollback, old)
		herr := e.bootHealth(ctx, t, "rb", old, sha, sha, true)
		if stopped(ctx, herr) {
			return "", herr // the phase stays: health runs again
		}
		return e.finishRollback(st, ip.Question, sha, old, ip.Failure, "", herr, rk, true)
	}
	gk := e.ghStepKey(ip, ghdeploy.RoleApply, sha)
	herr := e.bootHealth(ctx, t, "apply", sha, old, failedSHA(st), false)
	if stopped(ctx, herr) {
		return "", herr
	}
	return e.finishApply(ctx, st, t, ip.Question, sha, old, "", herr, gk, st.Broken, true)
}

// bootHealth runs health after the boot, in a fresh tree of sha, for at
// most boot_timeout. With no health command the boot is enough.
func (e *Env) bootHealth(ctx context.Context, t *trees, tag, sha, old, failed string, rollback bool) error {
	argv := e.Cfg.Commands.Health
	if len(argv) == 0 {
		e.Log.Info("after the boot: no health command; the boot is the check", "sha", sha)
		return nil
	}
	p, err := e.prepare(ctx, t, tag, sha, old)
	if err != nil {
		return fmt.Errorf("prepare: %w", err)
	}
	p.env.Failed, p.env.Rollback, p.env.AfterBoot = failed, rollback, true
	return e.runRootFor(ctx, "health", argv, p.env, e.Cfg.Commands.BootTimeout.Duration)
}

// ghStepKey is the key of the GitHub deployment of the step of ip (role
// and sha), or 0. It finds it also when a final status is queued for it
// already: a crash after that queue and before the state save leaves the
// phase, and health after the boot then runs again and may fail. Only a
// deployment queued within the window of the step's start is its own, as
// in ghCutOff.
func (e *Env) ghStepKey(ip *state.InProgress, role, sha string) int64 {
	if !e.ghOn() {
		return 0
	}
	d := e.gh.q.Newest(role, sha, false)
	if d == nil || d.Dropped || d.Queued.Sub(ip.Started).Abs() > ghStepWindow {
		return 0
	}
	return d.Key
}

// waitRun is a run in the phase boot: no fetch, no question. A check
// request gets a reply, and after BootWaitNotice one notice says that
// the host has not rebooted yet.
func (e *Env) waitRun(st *state.State, requested, reapply bool) (Result, error) {
	ip := st.InProgress
	sha := bootSHA(ip)
	e.Log.Info("waiting for the reboot; nothing is fetched", "phase", ip.Phase, "sha", sha)
	if requested {
		e.notice("Nothing was fetched: pullgate waits for the reboot of " + code(sha) + ". " + e.bootState(ip) + ".")
	}
	if reapply {
		e.notice("Not asked to apply the same commit again: pullgate waits for the reboot of " + code(sha) + ".")
		e.resendDrift()
	}
	now := e.now()
	last := ip.WaitNote
	if last.IsZero() {
		last = ip.Staged
	}
	if now.Sub(last) >= BootWaitNotice {
		ip.WaitNote = now
		id, err := e.bootID()
		switch {
		case err != nil:
			// pullgate-run@.service has ProcSubset=pid: no boot ID there.
			e.notice("⚠ " + code(sha) + " is staged since " + ip.Staged.UTC().Format("2006-01-02 15:04 MST") + ", and the apply has not ended: the host has not rebooted yet, or health after the boot has not run. Fix: reboot the host, or, if it rebooted, run as root: <code>systemctl status pullgate-boot@" + e.Cfg.Name + ".service</code>")
		case id != ip.BootID:
			e.notice("⚠ The host rebooted, but health after the boot has not run for " + code(sha) + " (staged " + ip.Staged.UTC().Format("2006-01-02 15:04 MST") + "). Fix: run as root: <code>systemctl enable pullgate-boot@" + e.Cfg.Name + ".service</code> and <code>systemctl start pullgate-boot@" + e.Cfg.Name + ".service</code>")
		default:
			e.notice("⚠ The host has not rebooted yet: " + code(sha) + " is staged since " + ip.Staged.UTC().Format("2006-01-02 15:04 MST") + ". The apply ends only after a reboot. Reboot the host: pullgate reports after the boot.")
		}
	}
	return Waiting, e.Dir.Save(st)
}

// bootState is the state of the phase boot, for status and the replies.
func (e *Env) bootState(ip *state.InProgress) string {
	since := ip.Staged.UTC().Format("2006-01-02 15:04 MST")
	what := "staged " + ip.SHA
	if ip.Phase == state.PhaseBootRollback {
		what = "the rollback to " + ip.OldSHA + " is staged, after the failed apply of " + ip.SHA
	}
	id, err := e.bootID()
	switch {
	case err != nil:
		// pullgate-run@.service (/status) has ProcSubset=pid: it cannot
		// read the boot ID, so it cannot tell the two cases apart.
		return "waiting for the reboot, or for health after the boot, since " + since + " (" + what + ")"
	case id != ip.BootID:
		return "booted; health after the boot runs, or has not run yet (" + what + ", since " + since + "; see systemctl status pullgate-boot@" + e.Cfg.Name + ".service)"
	}
	return "waiting for the reboot since " + since + " (" + what + ")"
}
