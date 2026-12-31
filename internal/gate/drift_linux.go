package gate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// The results of pullgate drift (DESIGN.md section 25).
const (
	NoDriftCommand Result = "no-drift-command"
	DriftSkipped   Result = "not-checked" // a case of step 3: the owner knows already
	DriftTooSoon   Result = "too-soon"
	DriftNone      Result = "no-drift"
	DriftFound     Result = "drift"
	DriftFailed    Result = "drift-failed"
)

// DriftLines is the most lines of drift output that a notice shows, and
// that the record keeps.
const DriftLines = 10

// Drift is one "pullgate drift NAME" (DESIGN.md section 25). It runs the
// drift command as root on a fresh tree of the applied commit, writes the
// drift record and sends a notice when a drift is new. It never writes
// state.json, never asks, never applies, never touches refs/pullgate/*,
// and sends no GitHub post. It runs in pullgate-drift@.service, where the
// state directory is read-only except the drift and trees folders.
func (e *Env) Drift(ctx context.Context) (Result, error) {
	if len(e.Cfg.Commands.Drift) == 0 {
		e.Log.Info("no drift command: [commands] drift is not set; nothing to do")
		return NoDriftCommand, nil
	}
	lock, err := e.Dir.LockReadOnly()
	if errors.Is(err, state.ErrBusy) {
		e.Log.Info("busy: a run or an apply holds the lock; no drift run now")
		return Busy, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		e.Log.Info("not checked: pullgate never ran for this instance, so nothing is applied yet")
		return DriftSkipped, nil
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = lock.Close() }()
	if e.configChanged() {
		return Busy, nil
	}
	st, err := e.Dir.Load()
	if err != nil {
		return "", err
	}
	if why := e.driftSkip(st); why != "" {
		e.Log.Info("not checked: "+why+"; the owner knows already that the host may differ", "applied", st.Applied)
		return DriftSkipped, nil
	}
	rec, err := e.Dir.LoadDrift()
	if err != nil {
		return "", err
	}
	now := e.now()
	if d := now.Sub(rec.RunAt); !rec.RunAt.IsZero() && d < state.DriftInterval && d > -state.DriftInterval {
		e.Log.Info("too soon: the last drift run was less than 10 minutes ago", "last", rec.RunAt)
		return DriftTooSoon, nil
	}
	if fi, err := os.Lstat(e.Dir.DriftDir()); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("the drift folder %s is missing. Fix: start pullgate-run@%s.service once; the run makes it", e.Dir.DriftDir(), e.Cfg.Name)
	}
	// The time is saved first, so that a drift command that kills the run
	// still counts for the 10 minutes. Until the run ends, the record says
	// "started": a run that is stopped or killed never reads as "none"
	// (fail closed).
	prev := rec.Applied
	if prev != st.Applied {
		// A new applied commit: what was found on the old one is gone.
		rec.Hash, rec.Text, rec.FoundAt = "", "", time.Time{}
	}
	rec.RunAt, rec.Result, rec.Exit, rec.Applied = now, state.DriftStarted, -1, st.Applied
	if err := e.Dir.SaveDrift(rec); err != nil {
		return "", fmt.Errorf("write the drift record: %w. Fix: run pullgate doctor %s", err, e.Cfg.Name)
	}
	out, exit, err := e.runDrift(ctx, st.Applied)
	if stopped(ctx, err) {
		return "", err
	}
	res := e.driftResult(rec, prev, st.Applied, out, exit, err)
	if err := e.Dir.SaveDrift(rec); err != nil {
		return "", fmt.Errorf("write the drift record: %w. Fix: run pullgate doctor %s", err, e.Cfg.Name)
	}
	return res, nil
}

// driftSkip says why a drift run does nothing (DESIGN.md section 25, step
// 3), or "".
func (e *Env) driftSkip(st *state.State) string {
	switch {
	case e.Dir.Paused():
		return "the instance is paused"
	case e.Cfg.Mode == config.ModeOff:
		return "mode is off"
	case st.Applied == "":
		return "there is no applied commit yet"
	case st.InProgress != nil:
		return "an apply is in progress"
	case st.Broken != nil:
		return "the instance is broken"
	case st.Held != "":
		return "a commit is held (its apply failed)"
	}
	return ""
}

// runDrift exports a fresh tree of the applied SHA and runs the drift
// command in it as root. code is the exit status, -1 for a timeout, a
// signal or no start.
func (e *Env) runDrift(parent context.Context, applied string) (string, int, error) {
	t, err := e.driftTrees()
	if err != nil {
		return "", -1, err
	}
	defer t.remove()
	c := cmdEnv{SHA: applied, Drift: true}
	if e.Cfg.Repo.Dir != "" {
		id, err := e.Git.FolderTree(parent, applied)
		if err != nil {
			return "", -1, fmt.Errorf("read the applied commit: %w", err)
		}
		if id == "" {
			return "", -1, fmt.Errorf("the applied commit has no folder %q ([repo] dir)", e.Cfg.Repo.Dir)
		}
	}
	c.Tree = filepath.Join(t.dir, "drift-tree")
	tree, err := e.Git.Export(parent, applied, c.Tree, e.limits(), e.gid())
	if err != nil {
		return "", -1, fmt.Errorf("export the applied commit: %w", err)
	}
	if e.Cfg.Limits.RefuseSymlinks && len(tree.Symlinks) > 0 {
		return "", -1, fmt.Errorf("the applied commit has a symlink out of the tree (%s), and refuse_symlinks is on", tree.Symlinks[0].Path)
	}
	ctx, cancel := context.WithTimeout(parent, e.Cfg.Commands.DriftTimeout.Duration)
	defer cancel()
	cmd := e.command(ctx, e.Cfg.Commands.Drift, c, false)
	buf := &tailBuf{}
	cmd.Stdout, cmd.Stderr = buf, buf
	e.Log.Info("start drift", "sha", applied)
	err = cmd.Run()
	out := shortTrees(string(buf.b), c.Tree, "")
	switch {
	case err != nil && parent.Err() != nil:
		return out, -1, fmt.Errorf("drift stopped: %w", ErrStopped)
	case err != nil && ctx.Err() != nil:
		return out, -1, fmt.Errorf("timed out after %s", e.Cfg.Commands.DriftTimeout.Duration)
	case err == nil:
		return out, 0, nil
	}
	return out, exitCode(err), err
}

// driftTrees is newTrees without the Ensure of the state directory: in
// pullgate-drift@.service it is read-only, and the run made it.
func (e *Env) driftTrees() (*trees, error) {
	if fi, err := os.Lstat(e.Dir.Trees()); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("the trees folder %s is missing. Fix: start pullgate-run@%s.service once; the run makes it", e.Dir.Trees(), e.Cfg.Name)
	}
	// Rule 6, before anything in it is removed.
	if err := safedir.CheckParents(e.Dir.Trees(), e.UID); err != nil {
		return nil, fmt.Errorf("the trees folder is not safe: %w", err)
	}
	old, _ := filepath.Glob(filepath.Join(e.Dir.Trees(), "*"))
	hidden, _ := filepath.Glob(filepath.Join(e.Dir.Trees(), ".*"))
	for _, p := range append(old, hidden...) {
		if err := gitx.RemoveTree(p); err != nil {
			return nil, fmt.Errorf("remove an old tree %s: %w", p, err)
		}
	}
	d, err := os.MkdirTemp(e.Dir.Trees(), "d-")
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(d, 0o711); err != nil {
		return nil, err
	}
	return &trees{dir: d}, nil
}

// driftResult writes the result of one drift command into rec, and sends
// the notice that it needs (DESIGN.md section 25).
// prev is the applied SHA of the run before.
func (e *Env) driftResult(rec *state.Drift, prev, applied, out string, exit int, err error) Result {
	now := e.now()
	rec.Applied, rec.Exit = applied, exit
	text := message.Tail(out, DriftLines)
	switch exit {
	case 0:
		rec.Result, rec.Hash, rec.Text, rec.FoundAt = state.DriftNone, "", "", time.Time{}
		e.Log.Info("no drift: the host matches the applied commit", "sha", applied)
		// With no channel now, the notice of an earlier one is over too.
		if rec.SentHash != "" && (e.driftNotice(rec, now, "✅ Drift is gone: the host matches the applied commit "+code(applied)+" again.", false) || e.noChannel()) {
			rec.SentHash, rec.SentApplied = "", ""
		}
		return DriftNone
	case 1:
		h := sha256.Sum256([]byte(text))
		hash := hex.EncodeToString(h[:])
		// A failed run in between does not make it a new drift.
		if rec.Hash != hash || prev != applied || rec.FoundAt.IsZero() {
			rec.FoundAt = now
		}
		rec.Result, rec.Hash, rec.Text = state.DriftFound, hash, text
		e.Log.Warn("drift: the host differs from the applied commit", "sha", applied)
		if !e.noChannel() && rec.SentHash == hash && rec.SentApplied == applied {
			e.Log.Info("the same drift as the last notice; no new notice")
			return DriftFound
		}
		body := "⚠ Drift: the host differs from the applied commit " + code(applied) + ".\n"
		if o := message.Output(text, DriftLines); o != "" {
			body += o + "\n"
		}
		body += "Found: " + rec.FoundAt.UTC().Format("2006-01-02 15:04 MST")
		if e.driftNotice(rec, now, body, e.Cfg.Drift.Reapply == config.ReapplyAsk) {
			rec.SentHash, rec.SentApplied, rec.SentAt = hash, applied, now
		}
		return DriftFound
	}
	// Failed: it is no drift. The hash and the text of the last drift
	// stay, so that the same drift after this is not new; the end of the
	// output goes only into the notice.
	rec.Result = state.DriftFailed
	if prev != applied {
		rec.Hash, rec.Text, rec.FoundAt = "", "", time.Time{}
	}
	e.Log.Warn("the drift command failed", "sha", applied, "exit", exit, "err", err)
	if d := now.Sub(rec.FailNote); !e.noChannel() && !rec.FailNote.IsZero() && d < 24*time.Hour && d > -24*time.Hour {
		e.Log.Info("a notice of a failed drift command went out less than a day ago; no new notice")
		return DriftFailed
	}
	why := "an error"
	if err != nil {
		why = err.Error()
	}
	body := "⚠ The drift command failed on the applied commit " + code(applied) + ": " + message.Reason(why) + "\n"
	if o := message.Output(text, DriftLines); o != "" {
		body += o + "\n"
	}
	body += "So pullgate does not know whether the host still matches it. The next notice of a failed drift command comes at most a day later."
	if e.driftNotice(rec, now, body, false) {
		rec.FailNote = now
	}
	return DriftFailed
}

// driftNotice sends one drift notice, within [limits]
// drift_notices_per_day. It reports whether it went to the outbox.
// With button ([drift] reapply = "ask"), it is a drift notice with the
// button "Apply the same commit again", which works for ReapplyMaxAge.
// When no channel serves the instance the text goes to the journal, on each
// drift run.
func (e *Env) driftNotice(rec *state.Drift, now time.Time, text string, button bool) bool {
	if e.noChannel() {
		e.logText(text)
		return false
	}
	var recent []time.Time
	for _, t := range rec.Notices {
		if d := now.Sub(t); d < 24*time.Hour && d > -24*time.Hour {
			recent = append(recent, t)
		}
	}
	rec.Notices = recent
	if len(recent) >= e.Cfg.Limits.DriftNoticesPerDay {
		e.Log.Warn("drift_notices_per_day reached; no notice", "limit", e.Cfg.Limits.DriftNoticesPerDay)
		return false
	}
	if err := e.badChannels[e.allChannels()[0].Name]; err != nil {
		e.Log.Error("no drift notice: the first channel is refused; a later drift run sends it", "err", err)
		return false
	}
	m := spool.Message{Kind: spool.KindNotice, Text: e.head() + "\n" + text}
	// The approvers of the instance on the channel: whose tap root takes,
	// so that the channel leaves the button for them when someone else
	// taps it, and, with private_chats, the only ones who get the notice
	// (DESIGN.md section 30). Root checks the tap itself.
	if e.Approval != nil {
		m.Approvers = e.Approval.IDs(e.Approval.Inbox())
	}
	if button {
		m.Kind, m.Expires = spool.KindDrift, now.Add(ReapplyMaxAge)
	}
	if _, err := e.Spool.Send(e.Owners.ListenerGID, m); err != nil {
		e.Log.Error("write a drift notice to the outbox", "err", err)
		return false
	}
	rec.Notices = append(rec.Notices, now)
	return true
}

// DriftLine is the line "drift:" of pullgate status and /status
// (DESIGN.md section 25).
func (e *Env) DriftLine() string {
	if len(e.Cfg.Commands.Drift) == 0 {
		return "no drift command"
	}
	rec, err := e.Dir.LoadDrift()
	if err != nil {
		return "the drift record cannot be read: " + err.Error()
	}
	t := func(x time.Time) string { return x.UTC().Format("2006-01-02 15:04 MST") }
	on := ""
	if rec.Applied != "" {
		on = " on " + message.Short(rec.Applied)
	}
	switch rec.Result {
	case state.DriftNone:
		return "none (checked " + t(rec.RunAt) + on + ")"
	case state.DriftFound:
		s := "found " + t(rec.FoundAt) + on
		if rec.SentHash == rec.Hash && rec.SentApplied == rec.Applied {
			return s + ", notice sent " + t(rec.SentAt) + " (last checked " + t(rec.RunAt) + ")"
		}
		return s + ", no notice sent yet (no bot, not in instances of listener.toml, drift_notices_per_day, or the outbox failed; see the journal)"
	case state.DriftStarted:
		return "a drift run started " + t(rec.RunAt) + on + " and has no result yet (it still runs, or it was stopped or killed; see journalctl -u pullgate-drift@" + e.Cfg.Name + ".service)"
	case state.DriftFailed:
		ex := fmt.Sprintf("exit %d", rec.Exit)
		if rec.Exit < 0 {
			ex = "timed out, killed or did not start"
		}
		return "the drift command failed " + t(rec.RunAt) + on + " (" + ex + ")"
	}
	if !rec.RunAt.IsZero() {
		return "not checked since " + t(rec.RunAt)
	}
	return "not checked yet"
}

// tailBuf keeps the last MaxCmdOutput bytes of the output: the end of
// the output says what differs, and two runs that differ only at the end
// must not have the same text.
type tailBuf struct{ b []byte }

func (t *tailBuf) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if over := len(t.b) - MaxCmdOutput; over > 0 {
		t.b = append(t.b[:0], t.b[over:]...)
	}
	return len(p), nil
}
