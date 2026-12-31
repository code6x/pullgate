package gate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// Result says what a run or an apply did, for tests and logs.
type Result string

// Results.
const (
	Busy          Result = "busy"
	Paused        Result = "paused"
	Off           Result = "off"
	CutOff        Result = "cut-off"
	Nothing       Result = "nothing"
	NoFolder      Result = "no-folder" // [repo] dir: the folder is not in the tip yet, before the first apply
	Settling      Result = "settling"
	NothingToDo   Result = "nothing-to-apply"
	Refused       Result = "refused"
	LimitReached  Result = "limit"
	CheckLimited  Result = "check-limited"
	CheckFailed   Result = "check-failed"
	Asked         Result = "asked"
	Sent          Result = "sent"          // in the outbox; no receipt from the listener yet
	NotDelivered  Result = "not-delivered" // the receipt says the listener could not send it
	AutoQueued    Result = "auto"
	Applied       Result = "applied"
	Skipped       Result = "skipped"
	Ignored       Result = "ignored"
	RolledBack    Result = "rolled-back"
	RollbackError Result = "rollback-failed"
	Held          Result = "held"
	StillBroken   Result = "still-broken"
)

func (e *Env) head() string { return message.Head(e.Cfg.Host, e.Cfg.Name) }

func (e *Env) notice(text string) {
	e.send(e.outChannels(), spool.Message{Kind: spool.KindNotice, Text: e.head() + "\n" + text}, "a notice")
}

func (e *Env) reply(q int64, text string) (first bool) {
	return e.send(e.outChannels(), spool.Message{Kind: spool.KindReply, Question: q, Text: e.head() + "\n" + text}, "a reply")
}

func (e *Env) edit(q int64, text string) {
	e.send(e.outChannels(), spool.Message{Kind: spool.KindEdit, Question: q, Text: e.head() + "\n" + text}, "an edit")
}

// code shows a SHA in a message: short, in <code> (DESIGN.md section 12).
func code(sha string) string { return message.SHA(sha) }

// cutOff handles an apply in progress found at start (DESIGN.md section 10).
func (e *Env) cutOff(st *state.State) error {
	ip := st.InProgress
	e.Log.Error("an apply was cut off; pausing", "phase", ip.Phase, "sha", ip.SHA)
	if err := e.Dir.Pause("the " + ip.Phase + " of " + ip.SHA + " was cut off"); err != nil {
		return err
	}
	m := st.SetMark(ip.SHA, state.MarkFailed, e.now())
	m.Tries++
	st.InProgress = nil
	if err := e.Dir.Save(st); err != nil {
		return err
	}
	e.emitCutOff(ip)
	e.notice(fmt.Sprintf("⚠ The %s of %s was cut off. The host may be part way. The instance is paused.\nCheck the host, then run as root: <code>pullgate status %s --resume</code>", ip.Phase, code(ip.SHA), e.Cfg.Name))
	return nil
}

// expire removes questions whose time is up (DESIGN.md section 7, step 4).
func (e *Env) expire(st *state.State) {
	now := e.now()
	keep := st.Questions[:0]
	for _, q := range st.Questions {
		if now.Before(q.Expires) && !now.Before(q.Asked) {
			keep = append(keep, q)
			continue
		}
		again := e.markExpired(st, q, now)
		switch {
		case q.Open && again && !q.Auto:
			e.edit(q.ID, "This question for "+code(q.SHA)+" expired while the host slept. If the commit is still the newest one, it is asked again with a new code.")
		case q.Open && q.Reapply:
			e.edit(q.ID, "This question to apply "+code(q.SHA)+" again expired. If the drift stays, the next drift run sends its notice with the button again.")
			e.resendDrift()
		case q.Open && !q.Auto:
			e.edit(q.ID, "This question for "+code(q.SHA)+" expired. "+e.againHint())
		}
		e.Log.Info("question expired", "question", q.ID, "sha", q.SHA)
	}
	st.Questions = keep
}

// markExpired marks the SHA of the question q, which expired. When q
// expired while the host slept, nobody could answer it: then there is no
// mark, so the next run asks again, and it returns true.
func (e *Env) markExpired(st *state.State, q state.Question, now time.Time) bool {
	again := e.Asleep != nil && !now.Before(q.Expires) && !q.Reapply && e.Asleep(q.Expires)
	if askedAnew(st, q) {
		return again // the mark is of the newer question
	}
	if again {
		e.unmarkAsked(st, q.SHA)
	} else if m := st.Marks[q.SHA]; m != nil && m.Mark == state.MarkAsked {
		st.SetMark(q.SHA, state.MarkExpired, now)
	}
	return again
}

// askedAnew says whether a newer question for the SHA of q is open: the
// mark "asked" is of that one.
func askedAnew(st *state.State, q state.Question) bool {
	o := st.Open()
	return o != nil && o.ID != q.ID && o.SHA == q.SHA
}

func (e *Env) closeOpen(st *state.State, why string) {
	if q := st.Open(); q != nil {
		q.Open = false
		e.unmarkAsked(st, q.SHA) // a closed question does not block a later ask
		if !q.Auto {
			e.edit(q.ID, "This question for "+code(q.SHA)+" is closed: "+why)
		}
	}
}

// Run is one "pullgate run" (DESIGN.md section 7). It also takes the check
// requests of /check (DESIGN.md section 8).
func (e *Env) Run(ctx context.Context) (Result, error) {
	if err := e.Dir.Ensure(); err != nil {
		return "", err
	}
	lock, err := e.Dir.Lock(false)
	if errors.Is(err, state.ErrBusy) {
		if !e.hasCheck() {
			e.Log.Info("busy: another run or apply holds the lock")
			return Busy, nil
		}
		// A check request waits for the lock, so that it is not lost and
		// the path unit does not start the run again and again.
		e.Log.Info("busy: a check request waits for the lock")
		lock, err = e.Dir.Lock(true)
		if err == nil && !e.hasCheck() {
			// Another run took the request (and replied, if it was a good one).
			_ = lock.Close()
			e.Log.Info("busy: the run before this one took the check request")
			return Busy, nil
		}
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = lock.Close() }()
	if e.configChanged() {
		return Busy, nil
	}
	// Also when paused, as drainUnused.
	if err := e.leaveChannels(); err != nil {
		return "", err
	}
	dropped, err := e.refuseChannels()
	if err != nil {
		return "", err
	}
	e.drainUnused()   // also when paused: its files would start the run again and again
	e.promoSeen = nil // the promotion rule asks GitHub again in each run
	e.sinkAlerts()
	for _, p := range e.Cfg.Watch.Problems() {
		e.Log.Warn("[watch] paths of the config has a wrong pattern; a later release refuses it. Fix: use the pattern of read_as", "file", e.Cfg.Path, "pattern", p.Pattern, "read_as", p.Read)
	}
	paused, off := e.Dir.Paused(), e.Cfg.Mode == config.ModeOff
	if (paused || off) && !e.hasCheck() {
		if paused {
			e.Log.Info("paused: the pause file exists", "file", e.Dir.PauseFile())
			return Paused, nil
		}
		e.Log.Info("off: mode is off")
		return Off, nil
	}
	if err := e.ensureSpools(); err != nil {
		return "", err
	}
	// Bad or refused files are removed and logged, and are no request.
	requests, refused, terr := e.takeChecks()
	refused += dropped
	st, err := e.Dir.Load()
	if err != nil {
		if requests.Pause > 0 {
			// A /pause that was taken still pauses.
			err = errors.Join(err, e.pauseRequest(&state.State{}))
		}
		return "", err
	}
	if terr != nil {
		// The run stops before it fetches (fail closed), but a /pause
		// that was taken already still pauses.
		if requests.Pause > 0 {
			terr = errors.Join(terr, e.pauseRequest(st))
			_ = e.Dir.Save(st)
		}
		return "", terr
	}
	// Only bad or refused files: the path unit started this run for
	// them. It goes on as a normal (timer) run, with no reply, at most
	// once a minute: it counts against the limit of check requests, so a
	// person whom root refuses cannot make the host fetch more often
	// than /check can. It never waits longer: the timer counts from the
	// end of the last run (OnUnitInactiveSec), so such runs must not put
	// off the timer's fetch by more than a minute.
	if refused > 0 && !requests.Any() {
		now := e.now()
		if d := now.Sub(st.CheckAt); d < CheckInterval && d > -CheckInterval {
			e.Log.Warn("run stopped: it was started only by bad or refused requests, and a check ran less than a minute ago")
			return CheckLimited, nil
		}
		st.CheckAt = now
		if err := e.Dir.Save(st); err != nil {
			return "", err
		}
	}
	// Saved at once: a paused or off run below may end without a save,
	// and the receipts are gone.
	if r, w := e.takeReceipts(st), e.warnLate(st, e.now()); r || w {
		if err := e.Dir.Save(st); err != nil {
			return "", err
		}
	}
	// When both came, the pause wins (fail closed): the resume is not done,
	// so a pause that is there is never lifted and made again. The one
	// answer is the answer to /pause, also right after an earlier one.
	switch {
	case requests.Resume > 0 && requests.Pause > 0:
		st.PauseNote = time.Time{}
	case requests.Resume > 0:
		e.resumeRequest(st)
		paused = e.Dir.Paused()
	}
	if requests.Pause > 0 {
		if err := e.pauseRequest(st); err != nil {
			return "", errors.Join(err, e.Dir.Save(st))
		}
		paused = e.Dir.Paused()
	}
	if requests.AskAgain > 0 {
		e.askAgainRequest(st)
	}
	if requests.Status > 0 {
		e.statusRequest(st)
	}
	if requests.Doctor > 0 {
		e.doctorRequest(ctx, st)
	}
	// Saved at once: a paused or off run below may end without a save,
	// and the limits of /status, /pause and /doctor must hold then too.
	if requests.Status+requests.Pause+requests.Doctor > 0 {
		if err := e.Dir.Save(st); err != nil {
			return "", err
		}
	}
	// Then the normal run goes on: /status never skips a fetch, and after
	// /pause the paused check below ends the run.
	requested := requests.Check > 0
	if requested {
		if r := e.limitCheck(st); r != "" {
			if requests.Reapply > 0 {
				e.notice("Not asked to apply the same commit again: a check ran less than a minute ago. If the drift stays, the next drift run sends its notice with the button again.")
				e.resendDrift()
			}
			return r, e.Dir.Save(st)
		}
		if err := e.Dir.Save(st); err != nil {
			return "", err
		}
	}
	if paused || off {
		why := e.Cfg.Name + " is off (mode = \"off\"), so nothing was fetched."
		res := Off
		if paused {
			why = e.Cfg.Name + " is paused, so nothing was fetched. " + e.resumeHint()
			res = Paused
		}
		e.Log.Info(string(res))
		if requested {
			e.notice(why)
		}
		if requests.Reapply > 0 && e.Cfg.Drift.Reapply == config.ReapplyAsk {
			e.notice("Not asked to apply the same commit again: " + why)
			e.resendDrift()
		}
		return res, nil
	}
	if st.InProgress.Booting() {
		// Not a cut-off: the change waits for the reboot (DESIGN.md
		// section 10).
		return e.waitRun(st, requested, requests.Reapply > 0)
	}
	if st.InProgress != nil {
		if requests.Reapply > 0 {
			e.notice("Not asked to apply the same commit again: an apply was cut off, and the instance is paused.")
			e.resendDrift()
		}
		return CutOff, e.cutOff(st)
	}
	if e.unserved && e.Cfg.Mode == config.ModeAsk {
		// Nobody could answer: it stops before the fetch and the check.
		return "", errors.New(e.notListed() + ". If the instance should not run, set mode = \"off\" in " + e.Cfg.Path)
	}
	if e.Cfg.Promotion == nil {
		st.Promotion = nil // the block was removed: an older pullgate can read the state
	}
	// [promotion]: a failure in from removes the open question and the
	// replaced ones. Before
	// the fetch, so a git server that is down does not keep it open.
	if err := e.promoRecheck(ctx, st); err != nil {
		return "", err
	}
	limitNote := st.LimitNote
	res, err := e.fetchAndDecide(ctx, st)
	if refused := new(gitx.Refused); errors.As(err, &refused) && !stopped(ctx, err) {
		e.gitRefused(refused, requested)
	} else if requested {
		e.checkReply(st, res, err, !st.LimitNote.Equal(limitNote))
	}
	// A tap on the re-apply button of a drift notice: after the normal
	// run, so that a new commit comes first (DESIGN.md section 25). A run
	// that failed asks nothing (fail closed).
	if requests.Reapply > 0 {
		if err != nil {
			e.notice("Not asked to apply the same commit again: the run failed. See the journal of the host. If the drift stays, the next drift run sends its notice with the button again.")
			e.resendDrift()
		} else if r, rerr := e.reapplyRequest(ctx, st); rerr != nil {
			err = rerr
		} else if r == ReapplyAsked || r == NotDelivered {
			res = r
		}
	}
	if serr := e.Dir.Save(st); serr != nil && err == nil {
		err = serr
	}
	return res, err
}

// gitRefusedFile keeps the time of the last notice of gitRefused.
const gitRefusedFile = "git-refused"

// gitRefused tells the owner that no run looks for commits, because of
// the git of the host: at most once a day, and for each check request. A
// host stops asking when an update of pullgate needs a newer git, and
// without this only the journal says so (code6x/pullgate#233).
func (e *Env) gitRefused(err error, requested bool) {
	if !e.onceADay(gitRefusedFile, err.Error()) && !requested {
		return
	}
	e.notice("⚠ pullgate does not look for new commits here: " + message.Reason(err.Error()) + ". When git is good, the next run goes on by itself.")
}

func (e *Env) fetchAndDecide(ctx context.Context, st *state.State) (Result, error) {
	if err := e.Git.Init(ctx); err != nil {
		return "", err
	}
	e.Log.Info("fetch", "branch", e.Cfg.Repo.Branch)
	tip, err := e.Git.Fetch(ctx, e.Cfg.Repo.URL, e.Cfg.Repo.Branch)
	if err != nil {
		return "", fmt.Errorf("fetch: %w", err)
	}
	e.Log.Info("fetched", "tip", tip, "applied", st.Applied)
	st.BranchTip = ""
	if e.Cfg.Repo.Dir != "" {
		acted, err := e.actedTip(ctx, st, tip)
		if err != nil {
			return "", err
		}
		if acted != tip {
			e.Log.Info("the new commits do not change the folder; acting on the same commit as before", "dir", e.Cfg.Repo.Dir, "tip", tip, "acted", acted)
			st.BranchTip = tip
			tip = acted
		}
	}
	if now := e.now(); tip != st.LastTip || st.TipSince.IsZero() || st.TipSince.After(now) {
		// A new tip, or a clock that went back: the settle time starts
		// now (fail closed: never sooner).
		st.TipSince = now
	}
	st.LastTip = tip
	e.expire(st)
	return e.decide(ctx, st, tip)
}

// actedTip is the commit that the run acts on, with [repo] dir (DESIGN.md
// section 7): the branch tip, or an older commit with the same folder
// that the tip descends from. The first target is the commit the instance
// acted on last (LastTip): so a commit to another folder never replaces a
// question, never asks again and never restarts settle. The second is the
// applied commit, when no apply is held or broken: a tip with the folder
// of the applied commit changes nothing. A LastTip that is not on top of
// the applied commit (a refused older commit) comes after the applied
// commit, and is a target only for a tip that is not on top of the
// applied commit either. A tip that is the applied commit is never mapped.
func (e *Env) actedTip(ctx context.Context, st *state.State, tip string) (string, error) {
	if tip == st.Applied {
		return tip, nil
	}
	var targets []string
	if last := st.LastTip; last != "" && last != tip && gitx.ValidSHA(last) {
		// A LastTip that is gone from the clone (a new clone after a
		// force push) is no target.
		ok, err := e.Git.HasCommit(ctx, last)
		if err != nil {
			return "", err
		}
		if ok {
			targets = append(targets, last)
		}
	}
	if a := st.Applied; a != "" && st.Held == "" && st.Broken == nil && (len(targets) == 0 || targets[0] != a) {
		first := len(targets) == 0
		if !first {
			// A LastTip on top of the applied commit comes first.
			onTop, err := e.Git.IsAncestor(ctx, a, targets[0])
			if err != nil {
				return "", err
			}
			first = !onTop
		}
		if first {
			targets = append([]string{a}, targets...)
		} else {
			targets = append(targets, a)
		}
	}
	if len(targets) == 0 {
		return tip, nil
	}
	id, err := e.Git.FolderTree(ctx, tip)
	if err != nil {
		return "", err
	}
	// A tip on top of the applied commit maps only to a commit on top of
	// it too: never to a refused older commit, whose mark would keep a
	// real fix forward silent.
	tipOnTop := st.Applied == ""
	if !tipOnTop {
		if tipOnTop, err = e.Git.IsAncestor(ctx, st.Applied, tip); err != nil {
			return "", err
		}
	}
	for _, c := range targets {
		ok, err := e.Git.IsAncestor(ctx, c, tip)
		if err != nil {
			return "", err
		}
		if ok && tipOnTop && st.Applied != "" && c != st.Applied {
			if ok, err = e.Git.IsAncestor(ctx, st.Applied, c); err != nil {
				return "", err
			}
		}
		if !ok {
			continue
		}
		cid, err := e.Git.FolderTree(ctx, c)
		if err != nil {
			return "", err
		}
		if cid == id {
			return c, nil
		}
	}
	return tip, nil
}

func (e *Env) decide(ctx context.Context, st *state.State, tip string) (Result, error) {
	now := e.now()
	open := st.Open()
	switch {
	case tip == st.Applied && open != nil && open.Reapply:
		return Nothing, nil // the question to apply it again stays open
	case tip == st.Applied:
		e.closeOpen(st, "the branch is back to the applied commit.")
		return Nothing, nil
	case open != nil && open.SHA == tip:
		return Nothing, nil
	case tip == st.Held:
		e.Log.Info("the tip is the held SHA; waiting for a new commit", "sha", tip)
		return Nothing, nil
	}
	if b := st.Broken; b != nil && (tip == b.SHA || tip == b.OldSHA) {
		e.Log.Info("broken: the tip is the failed or the old commit; waiting for a fix forward", "sha", tip)
		return Nothing, nil
	}
	// In the broken state the owner is always asked, also in auto mode.
	ask := e.Cfg.Mode == config.ModeAsk || st.Broken != nil
	if m := st.Marks[tip]; m != nil {
		// In the broken state the last failed commit never gets here: this
		// one failed before the instance broke, and may be the fix forward.
		retry := m.Mark == state.MarkFailed && e.retries(st, m)
		reask := e.reaskOn() && e.reaskDue(m, now)
		if !retry && !reask {
			e.Log.Info("the tip was handled before; waiting for a new commit", "sha", tip, "mark", m.Mark)
			return Nothing, nil
		}
		if reask {
			e.Log.Info("reask_after: asking once more", "sha", tip, "mark", m.Mark, "since", m.At)
		}
	}
	if until, ok := e.settling(st, now); ok {
		e.Log.Info("settling: the tip changed not long ago; nothing is asked yet", "sha", tip, "until", until)
		return Settling, nil
	}
	notDesc := false
	if st.Applied != "" {
		ok, err := e.Git.IsAncestor(ctx, st.Applied, tip)
		if err != nil {
			return "", err
		}
		if !ok {
			if !e.Cfg.Limits.AllowOlder {
				st.SetMark(tip, state.MarkRefused, now)
				e.Log.Warn("refused: the tip does not descend from the applied SHA", "tip", tip, "applied", st.Applied)
				e.notice("⚠ Refused " + code(tip) + ": it is not a descendant of the applied commit " + code(st.Applied) + " (an older commit, a force push, or a rewritten branch). Nothing was asked.\nTo allow it, set <code>allow_older = true</code> in [limits] of the host config.")
				return Refused, nil
			}
			notDesc = true
		}
	}
	if b := st.Broken; b != nil {
		ok, err := e.Git.IsAncestor(ctx, b.SHA, tip)
		if err != nil {
			return "", err
		}
		if !ok {
			st.SetMark(tip, state.MarkRefused, now)
			e.Log.Warn("broken: refused, the tip does not descend from the failed commit", "tip", tip, "failed", b.SHA)
			out := "Push a fix on top of it, or check the host and run as root: <code>pullgate status " + e.Cfg.Name + " --resume</code>"
			if e.noChannel() {
				out = e.waysOut()
			}
			e.notice("⚠ Refused " + code(tip) + ": the instance is broken, and only a fix forward is asked: a commit on top of the failed commit " + code(b.SHA) + ". Nothing was asked.\n" + out)
			return Refused, nil
		}
	}
	if e.Cfg.Repo.Dir != "" {
		id, err := e.Git.FolderTree(ctx, tip)
		if err != nil {
			return "", err
		}
		if id == "" {
			if st.Applied == "" {
				// The instance may be set up before its data is committed.
				e.Log.Info("waiting: the tip has no folder [repo] dir yet; nothing is asked before it exists", "dir", e.Cfg.Repo.Dir, "sha", tip)
				return NoFolder, nil
			}
			st.SetMark(tip, state.MarkNoFolder, now)
			e.Log.Warn("refused: the tip has no folder [repo] dir, but an applied commit had it", "dir", e.Cfg.Repo.Dir, "sha", tip)
			e.notice("⚠ Refused " + code(tip) + ": it has no folder " + message.Code(e.Cfg.Repo.Dir) + " ([repo] dir), but the applied commit " + code(st.Applied) + " had it. Nothing was asked.\nCommit the folder again, or change [repo] dir in the host config.")
			return Refused, nil
		}
	}
	// [promotion] (DESIGN.md section 26): only a commit that has had
	// success in another environment is checked and asked.
	if !e.promoted(ctx, st, tip) {
		return Promoting, nil
	}
	// Questions per day.
	var recent []time.Time
	for _, t := range st.AskTimes {
		if now.Sub(t) < 24*time.Hour && !t.After(now) {
			recent = append(recent, t)
		}
	}
	st.AskTimes = recent
	if ask && len(recent) >= e.Cfg.Limits.QuestionsPerDay {
		e.Log.Warn("questions_per_day reached; not asking", "tip", tip)
		if now.Sub(st.LimitNote) >= 24*time.Hour {
			st.LimitNote = now
			e.notice(fmt.Sprintf("⚠ %d questions in the last 24 hours: the limit questions_per_day is reached. %s waits.", len(recent), code(tip)))
		}
		return LimitReached, nil
	}

	t, err := e.newTrees()
	if err != nil {
		return "", err
	}
	defer t.remove()
	p, err := e.prepare(ctx, t, "run", tip, st.Applied)
	if err != nil {
		var hostile *gitx.HostileError
		if errors.As(err, &hostile) {
			// The commit itself is bad: it is not tried again.
			st.SetMark(tip, state.MarkCheckFailed, now)
			e.notice("⚠ " + code(tip) + " is refused, so it is not asked: " + message.Code(err.Error()))
			return CheckFailed, nil
		}
		return "", fmt.Errorf("export %s: %w", tip, err)
	}
	p.env.Failed = failedSHA(st)
	if argv := e.Cfg.Commands.Check; len(argv) > 0 {
		out, _, err := e.runSandboxed(ctx, argv, p.env)
		if err != nil && ctx.Err() != nil {
			// pullgate stops: the commit is not judged, and the next run
			// looks at it again.
			return "", fmt.Errorf("the check of %s stopped: %w", tip, ErrStopped)
		}
		if exitCode(err) == CheckExitNothing && st.Broken == nil {
			// The check says this commit changes nothing on this host.
			// No message, and the applied SHA stays, so that the next
			// question lists every commit since the last real apply. In
			// the broken state exit 3 is a failed check with a notice:
			// the owner must not miss that a fix forward was not asked.
			st.SetMark(tip, state.MarkNothing, now)
			e.Log.Info("check: nothing to apply on this host; not asking", "sha", tip)
			return NothingToDo, nil
		}
		if err != nil {
			st.SetMark(tip, state.MarkCheckFailed, now)
			e.Log.Warn("check failed; not asking", "sha", tip, "err", err)
			e.notice("⚠ The check of " + code(tip) + " failed, so it is not asked and not checked again: " + message.Code(err.Error()) + "\n" + message.Output(shortTrees(out, p.env.Tree, p.env.OldTree), 10))
			return CheckFailed, nil
		}
		e.Log.Info("check passed", "sha", tip)
	}
	q := &message.Question{
		Host: e.Cfg.Host, Instance: e.Cfg.Name, SHA: tip, Applied: st.Applied,
		Held: st.Held, Broken: brokenReason(st), NotDescendant: notDesc, Files: p.files, Watch: e.Cfg.Watch.Patterns(), WatchProblem: e.Cfg.Watch.ProblemText(),
		Submodules: p.tree.Submodules, Promotion: e.promoHead(st, tip),
	}
	for _, s := range p.tree.Symlinks {
		q.Symlinks = append(q.Symlinks, message.Symlink{Path: s.Path, Target: s.Target})
	}
	q.Subjects, q.TotalCommits, err = e.Git.Subjects(ctx, st.Applied, tip, 50)
	if err != nil {
		return "", err
	}
	if argv := e.Cfg.Commands.Summary; len(argv) > 0 {
		out, cut, err := e.runSandboxed(ctx, argv, p.env)
		if err != nil && ctx.Err() != nil {
			// pullgate stops: the commit is not judged, and the next run
			// looks at it again.
			return "", fmt.Errorf("the summary of %s stopped: %w", tip, ErrStopped)
		}
		if err == nil && cut && e.Cfg.Commands.SummaryRequired {
			// A line that the owner must see may be in the lost part.
			err = fmt.Errorf("its output is longer than %d KiB, so its end is lost. Fix: make the summary print less, its WARN: lines first", MaxCmdOutput>>10)
		}
		if err != nil && e.Cfg.Commands.SummaryRequired {
			// The owner must never approve without the lines that only
			// the summary gives (summary_required, DESIGN.md section 7).
			st.SetMark(tip, state.MarkCheckFailed, now)
			e.Log.Warn("summary failed and summary_required is set; not asking", "sha", tip, "err", err)
			e.notice("⚠ The summary of " + code(tip) + " failed, and summary_required is set, so it is not asked and not checked again: " + message.Code(err.Error()) + "\n" + message.Output(shortTrees(out, p.env.Tree, p.env.OldTree), 10))
			return CheckFailed, nil
		}
		if err != nil {
			q.SummaryFailed = err.Error()
		} else {
			q.Summary, q.SummaryCut = out, cut
		}
	}
	text := q.Text()
	if e.Cfg.Config != nil {
		// The owner must see every change of the gate, whole: root looks
		// itself, also when the check said that it fits.
		if !q.WarningsWhole(text) {
			st.SetMark(tip, state.MarkCheckFailed, now)
			e.Log.Warn("the question cannot show every change whole; not asking", "sha", tip)
			e.notice("⚠ " + code(tip) + " is not asked: one question cannot show all of its changes whole. Fix: make smaller commits, and apply them one after the other.")
			return CheckFailed, nil
		}
		e.viewSHA = e.configToken(p.view, q.Summary)
	}
	return e.askQuestion(ctx, st, tip, text, ask, false)
}

// askQuestion records a question for tip and writes it to the outbox, or,
// when ask is false (auto mode), the auto approval. A re-apply question
// (DESIGN.md section 25) sets no mark: its SHA is the applied one.
func (e *Env) askQuestion(_ context.Context, st *state.State, tip, text string, ask, reapply bool) (Result, error) {
	now := e.now()
	e.closeOpen(st, "a newer commit replaced this question.")
	c, err := state.NewCode()
	if err != nil {
		return "", err
	}
	nq := state.Question{
		ID: st.NextID, Code: c, SHA: tip, Base: st.Applied, Asked: now,
		Expires: now.Add(e.Cfg.Limits.ApprovalTTL.Duration), Open: true,
		Auto: !ask, Reapply: reapply,
		Host: e.Cfg.Host, Instance: e.Cfg.Name, RepoSHA256: hexSHA256(e.Cfg.Repo.URL),
		Actions: slices.Clone(state.QuestionActions), TextSHA256: hexSHA256(text),
	}
	if ask {
		if e.Approval == nil {
			// Nobody could approve it: never ask (DESIGN.md section 30).
			if e.NoBot != nil {
				return "", errors.New("the instance is broken, and this host has no bot, so nobody can approve the fix. Fix: look at the host, then run pullgate status " + e.Cfg.Name + " --resume")
			}
			if e.unserved {
				return "", errors.New("the instance is broken, and the fix needs a tap, but " + e.notListed() + ". Or look at the host, then run pullgate status " + e.Cfg.Name + " --resume")
			}
			return "", errors.New("no approvers are loaded for this instance, so it does not ask. Fix: run pullgate doctor, and check listener.toml and approvers")
		}
		nq.Channels = slices.Clone(e.Approval.Channels)
	}
	if !reapply {
		nq.ViewSHA256 = e.viewSHA
	}
	if ask {
		// Saved with the question before the file exists, so a receipt
		// always finds its question, also after a crash.
		nq.Outbox = spool.NewMessageName()
	}
	st.NextID++
	st.Questions = append(st.Questions, nq)
	if !reapply {
		st.SetMark(tip, state.MarkAsked, now)
	}
	if err := e.Dir.Save(st); err != nil {
		return "", err
	}
	// undo forgets the question when it could not be delivered, so the
	// next run tries again.
	undo := func(err error) (Result, error) {
		if i := st.FindCode(c); i >= 0 {
			st.Remove(i)
		}
		if !reapply {
			e.unmarkAsked(st, tip)
		}
		return "", err
	}
	if nq.Auto {
		if err := state.WriteFileAtomic(e.Dir.AutoFile(), []byte(c+"\n"), 0o600); err != nil {
			return undo(err)
		}
		e.Log.Info("auto mode: apply queued", "sha", tip)
		return AutoQueued, nil
	}
	m := spool.Message{Kind: spool.KindAsk, Question: nq.ID, Code: c, Expires: nq.Expires, Text: text}
	if e.Approval.Level == config.LevelSigned {
		// The level "signed": the channel shows a link to the signing
		// page with root's record (DESIGN.md section 30).
		rec, err := commitRecord(nq)
		if err != nil {
			return undo(err)
		}
		m.Sign = passkey.SignLink(e.Approval.Page, e.Approval.Relying.RPID, rec, text)
	}
	// The question goes to each channel that root asks on, with the IDs
	// of the instance's approvers on that channel (DESIGN.md section 30).
	sent := 0
	var written []string
	for _, name := range nq.Channels {
		ch := e.channel(name)
		if ch == nil {
			e.Log.Error("the channel of listener.toml has no spool here", "channel", name)
			continue
		}
		m.Approvers = e.Approval.IDs(name)
		if _, err := ch.Spool.SendAs(ch.Owners.ListenerGID, nq.Outbox, m); err != nil {
			e.Log.Error("write the question to the outbox", "channel", name, "err", err)
			continue
		}
		sent++
		written = append(written, name)
	}
	if sent == 0 {
		return undo(fmt.Errorf("the question could not be written to the outbox of any channel (%s). Fix: run pullgate doctor as root", strings.Join(nq.Channels, ", ")))
	}
	if i := st.FindCode(c); i >= 0 && len(written) < len(nq.Channels) {
		// Root takes decisions only from the channels that got it.
		st.Questions[i].Channels = written
		if err := e.Dir.Save(st); err != nil {
			return "", err
		}
	}
	e.emit(sink.QuestionSent, sink.Data{SHA: tip, OldSHA: st.Applied})
	st.AskTimes = append(st.AskTimes, now)
	// "asked" is logged only after the receipt of the listener (takeReceipts).
	switch e.waitReceipt(st, c, nq.Outbox) {
	case state.DeliverySent:
		return Asked, nil
	case state.DeliveryFailed:
		return NotDelivered, fmt.Errorf("the listener could not read or send question %d for %s, and removed it. Fix: run \"pullgate doctor\" as root, then \"pullgate status %s --ask-again\"", nq.ID, tip, e.Cfg.Name)
	}
	e.Log.Info("sent: the question is in the outbox; no receipt from the listener yet. The next run checks it", "sha", tip, "question", nq.ID)
	return Sent, nil
}

// hexSHA256 is the SHA-256 of s, in hex.
func hexSHA256(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// CheckExitNothing is the exit status of check that means "this commit
// has nothing to apply on this host" (DESIGN.md section 11).
const CheckExitNothing = 3

// exitCode is the exit status of a command that ran to its end and
// failed, else -1 (no error, a timeout, a signal, or no start).
func exitCode(err error) int {
	// *exec.ExitError, or on Windows the exit status from the job.
	var ee interface{ ExitCode() int }
	if err == nil || !errors.As(err, &ee) {
		return -1
	}
	return ee.ExitCode()
}

// settling says whether the tip changed less than settle ago, and until
// when it waits ([limits] settle).
func (e *Env) settling(st *state.State, now time.Time) (time.Time, bool) {
	s := e.Cfg.Limits.Settle.Duration
	if s <= 0 {
		return time.Time{}, false
	}
	until := st.TipSince.Add(s)
	return until, st.TipSince.IsZero() || now.Before(until)
}

// reaskDue says whether a skipped or expired tip is asked once more
// ([limits] reask_after). Each new Skip or expiry starts the wait again.
func (e *Env) reaskDue(m *state.Mark, now time.Time) bool {
	r := e.Cfg.Limits.ReaskAfter.Duration
	if !e.reaskOn() || (m.Mark != state.MarkSkipped && m.Mark != state.MarkExpired) {
		return false
	}
	return !m.At.After(now) && now.Sub(m.At) >= r
}

// reaskOn says whether reask_after is used: only in ask mode, where a
// question has Skip.
func (e *Env) reaskOn() bool {
	return e.Cfg.Limits.ReaskAfter.Duration > 0 && e.Cfg.Mode == config.ModeAsk
}

// againHint says when a skipped or expired tip is asked again.
func (e *Env) againHint() string {
	h := "A new commit, or <code>pullgate status " + e.Cfg.Name + " --ask-again</code>, asks again."
	if e.reaskOn() {
		h += " Else it is asked once more after " + e.Cfg.Limits.ReaskAfter.String() + " (reask_after)."
	}
	return h
}

// skipHint says when a skipped tip is asked again.
func (e *Env) skipHint() string {
	if e.reaskOn() {
		return "A new commit asks again, or this one once more after " + e.Cfg.Limits.ReaskAfter.String() + " (reask_after)."
	}
	return "A new commit asks again."
}

// shortTrees replaces the long tree paths in command output with NEW and
// OLD: they say nothing to the owner and push the reason out of the
// message (code6x/pullgate#25).
func shortTrees(out, tree, oldTree string) string {
	if tree != "" {
		out = strings.ReplaceAll(out, tree, "NEW")
	}
	if oldTree != "" {
		out = strings.ReplaceAll(out, oldTree, "OLD")
	}
	// The paths in the transient unit of check_sandbox = "systemd".
	out = strings.ReplaceAll(out, CheckMount+"/new", "NEW")
	return strings.ReplaceAll(out, CheckMount+"/old", "OLD")
}

// failedSHA is PULLGATE_FAILED_SHA: the last commit that failed in the
// broken state, else the held SHA.
func failedSHA(st *state.State) string {
	if st.Broken != nil {
		return st.Broken.SHA
	}
	return st.Held
}

func brokenReason(st *state.State) string {
	if st.Broken == nil {
		return ""
	}
	return st.Broken.Reason
}
