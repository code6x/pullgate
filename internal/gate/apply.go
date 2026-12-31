package gate

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// Apply is one "pullgate apply" (DESIGN.md sections 9 and 10).
func (e *Env) Apply(ctx context.Context) (Result, error) {
	if err := e.Dir.Ensure(); err != nil {
		return "", err
	}
	lock, err := e.Dir.Lock(true)
	if err != nil {
		return "", err
	}
	defer func() { _ = lock.Close() }()
	if e.configChanged() {
		return Busy, nil
	}
	if err := e.leaveChannels(); err != nil {
		return "", err
	}
	if _, err := e.refuseChannels(); err != nil {
		return "", err
	}
	e.batch, e.loaded = nil, false
	e.drainUnused()
	st, err := e.Dir.Load()
	if err != nil {
		return "", err
	}
	defer e.dropBatch(st)
	if ip := st.InProgress; ip.Booting() {
		// Not a cut-off: the change waits for the reboot (DESIGN.md
		// section 10). No apply until health after the boot ends it.
		return e.ignoreWith(st, "pullgate waits for the reboot of "+code(bootSHA(ip))+". Nothing else is applied until health after the boot passes.", Waiting)
	}
	if st.InProgress != nil {
		return CutOff, e.cutOff(st)
	}
	paused, off := e.Dir.Paused(), e.Cfg.Mode == config.ModeOff
	if paused || off {
		return e.ignoreAll(st, paused)
	}
	if waits, err := e.pauseWaits(); err != nil {
		return "", err
	} else if waits {
		return e.ignoreWith(st, "there is a <code>/pause</code> too. The next run pauses "+e.Cfg.Name+".", Paused)
	}
	res := Nothing
	for {
		a, err := e.next()
		var bad badFile
		if errors.As(err, &bad) {
			e.Log.Warn("bad approval, removed", "err", err)
			continue
		}
		if err != nil {
			return "", err
		}
		if a == nil {
			break
		}
		r, done, err := e.handle(ctx, st, *a)
		if r != "" {
			res = r
		}
		if err != nil || done {
			if serr := e.Dir.Save(st); serr != nil && err == nil {
				err = serr
			}
			return res, err
		}
	}
	return res, e.Dir.Save(st)
}

// badFile is a bad approval file; it was removed already.
type badFile struct{ error }

// decision is one approval: root's own auto approval, or a decision of
// a channel from the inbox.
type decision struct {
	spool.Approval
	auto    bool   // root's own file (mode = "auto"), not from a channel
	channel string // the channel whose inbox it came from
	// checked, who and why cache refused: a signed decision's count is
	// used once.
	checked  bool
	who, why string
}

// next returns the next approval: the auto approval first, then the
// decisions of every channel's inbox. It returns nil when there is none.
// A bad file comes back as a badFile error; other errors mean an inbox
// cannot be read.
//
// Root reads every inbox at once, in the order of the channels and then
// of the file names (never by a time that a channel set), so that a
// batch holds the decisions of every channel (DESIGN.md section 30,
// "More than one channel").
func (e *Env) next() (*decision, error) {
	if a, err := e.takeAuto(); a != nil || err != nil {
		if err != nil {
			return nil, badFile{err}
		}
		return &decision{Approval: *a, auto: true}, nil
	}
	if !e.loaded {
		e.loaded = true
		var bad []error
		for _, c := range e.channels() {
			es, err := c.Spool.TakeApprovals(c.Owners.ListenerUID, maxBatch)
			// The files taken before an error were removed: they stay in
			// the batch, so a Skip among them still wins.
			for _, en := range es {
				if en.Err != nil {
					bad = append(bad, fmt.Errorf("inbox file %s of the channel %s: %w", en.Name, c.Name, en.Err))
					continue
				}
				e.batch = append(e.batch, decision{Approval: en.Approval, channel: c.Name})
			}
			if err != nil && len(e.channels()) == 1 {
				return nil, err // one channel: as before, an error
			}
			if err != nil {
				// Fail closed for that channel only: the rest of its
				// decisions wait, and the others go on.
				e.Log.Error("the inbox of a channel cannot be read", "channel", c.Name, "err", err)
			}
		}
		for _, b := range bad {
			e.Log.Warn("bad approval, removed", "err", b)
		}
	}
	if len(e.batch) == 0 {
		return nil, nil
	}
	d := e.batch[0]
	e.batch = e.batch[1:]
	return &d, nil
}

// maxBatch is the most decisions that root takes from one channel's
// inbox at one start; the rest wait for the next start.
const maxBatch = 64

// dropBatch handles the decisions that are left after an apply. Those
// for a question that is still open in st go back into the inbox of
// their channel, for the next start; when they hold a Skip, only the
// Skip waits (it wins), and when it cannot wait, root closes the
// question, so nothing is applied for it. Every other one is refused:
// its question was decided or closed (DESIGN.md section 30).
func (e *Env) dropBatch(st *state.State) {
	defer func() { e.batch, e.loaded = nil, false }()
	skips := map[string]bool{}
	for _, d := range e.batch {
		if d.Action == "skip" {
			skips[d.QuestionID] = true
		}
	}
	closed := false
	for _, d := range e.batch {
		i := -1
		if !d.auto && st != nil {
			i = st.FindCode(d.QuestionID)
		}
		if i < 0 || (skips[d.QuestionID] && d.Action != "skip") {
			e.Log.Warn("decision refused: its question was decided or closed in this apply, or a Skip of the same batch wins", "channel", d.channel, "action", d.Action)
			continue
		}
		err := errors.New("its channel has no spool here")
		if c := e.channel(d.channel); c != nil {
			err = c.Spool.Requeue(d.Approval, c.Owners)
		}
		if err == nil {
			e.Log.Info("a decision for a question that is still open waits for the next start", "channel", d.channel, "action", d.Action)
			continue
		}
		e.Log.Error("a decision for a question that is still open cannot wait", "channel", d.channel, "action", d.Action, "err", err)
		if _, why := e.check(st.Questions[i], &d); d.Action == "skip" && why == "" {
			// A valid Skip must win: close the question, so no later
			// Apply counts.
			q := st.Remove(i)
			closed = true
			e.Log.Warn("the question is closed: its Skip could not wait", "question", q.ID, "sha", q.SHA)
		}
	}
	if closed {
		if err := e.Dir.Save(st); err != nil {
			e.Log.Error("save the state", "err", err)
		}
	}
}

// check is refused for d, once.
func (e *Env) check(q state.Question, d *decision) (string, string) {
	if !d.checked {
		d.who, d.why = e.refused(q, *d)
		d.checked = true
	}
	return d.who, d.why
}

// skipInBatch looks in the rest of the batch for a valid Skip of the
// question with the code: when one batch holds different valid actions
// for one question, Skip wins and nothing is applied (DESIGN.md section
// 30). It removes that Skip from the batch.
func (e *Env) skipInBatch(q state.Question, c string) *decision {
	for i := range e.batch {
		d := &e.batch[i]
		if d.Action != "skip" || subtle.ConstantTimeCompare([]byte(d.QuestionID), []byte(c)) != 1 {
			continue
		}
		if _, why := e.check(q, d); why != "" {
			continue
		}
		found := *d
		e.batch = append(e.batch[:i], e.batch[i+1:]...)
		return &found
	}
	return nil
}

// refused checks a decision of a channel against root's own record
// (DESIGN.md section 30, "Root checks every decision"): the channel is
// one that root sent the question to, the approver is an [[approver]] of
// that channel and in the subset of the instance, the action is one of
// the question's, and the level is the host's. It returns the name of
// the approver, or why the decision is refused. Root's auto approval
// needs no approver.
func (e *Env) refused(q state.Question, d decision) (string, string) {
	if d.auto {
		if !q.Auto {
			return "", "the auto approval is for a question that was asked"
		}
		return "", ""
	}
	a := e.Approval
	switch {
	case a == nil:
		return "", "no approvers are loaded for this instance (listener.toml)"
	case !q.Allows(d.Action):
		return "", "the action is not one of the question's"
	}
	ch := d.channel
	if ch == "" {
		ch = a.Inbox()
	}
	if (len(q.Channels) > 0 && !slices.Contains(q.Channels, ch)) || (len(q.Channels) == 0 && ch != a.Inbox()) {
		// A question of an older pullgate has no channels: it went to
		// the first channel only.
		return "", "root did not send the question to the channel " + ch
	}
	name, ok := a.Approver(ch, d.Approver)
	if !ok {
		return "", "the approver is not an [[approver]] of the channel " + ch + " in the approvers of this instance"
	}
	// The level comes from the evidence alone: a decision with evidence
	// is checked as signed and never counts as chat.
	if len(d.Evidence) == 0 {
		if a.Level != config.LevelChat {
			return "", "the instance needs the level " + a.Level + ", and the decision is chat (it has no passkey signature)"
		}
		return name, ""
	}
	if why := e.checkSigned(q, d.Approval, ch); why != "" {
		return "", why
	}
	return name, ""
}

// commitRecord is the canonical record of a question (DESIGN.md section
// 30), from root's own state.
func commitRecord(q state.Question) ([]byte, error) {
	acts := q.Actions
	if len(acts) == 0 {
		acts = state.QuestionActions
	}
	return passkey.Canonical(passkey.CommitRecord{
		Kind: passkey.KindCommit, QuestionID: q.Code, Host: q.Host, Instance: q.Instance,
		RepoSHA256: q.RepoSHA256, SHA: q.SHA, OldSHA: q.Base, Actions: acts,
		TextSHA256: q.TextSHA256, Asked: passkey.Time(q.Asked), Expires: passkey.Time(q.Expires),
	})
}

// checkSigned checks the passkey signature of a decision against the
// record that root rebuilds from its own state, and the sign count under
// the host-wide lock. It returns why it is refused, or "".
func (e *Env) checkSigned(q state.Question, d spool.Approval, ch string) string {
	rec, err := commitRecord(q)
	if err != nil {
		return "root cannot make the record of the question: " + err.Error()
	}
	if err := passkey.Check(e.Approval.Relying, e.Approval.Credentials(ch, d.Approver), e.counts(), rec, d.Action, d.Evidence); err != nil {
		if errors.Is(err, passkey.ErrCount) {
			e.Log.Error("a passkey signature with a sign count that did not grow: maybe a cloned key. Check the key, and remove its [[passkey]] from listener.toml if it is lost", "err", err)
		}
		return "the passkey signature is refused: " + err.Error()
	}
	return ""
}

func (e *Env) counts() passkey.Counts {
	if e.Counts.Dir != "" {
		return e.Counts
	}
	return passkey.Counts{Dir: filepath.Dir(e.Dir.Path)}
}

// ignoreAll removes every approval while the instance is paused or off.
func (e *Env) ignoreAll(st *state.State, paused bool) (Result, error) {
	why := "the instance is off (mode = \"off\")."
	res := Off
	if paused {
		why = "the instance is paused. " + e.resumeHint()
		res = Paused
	}
	return e.ignoreWith(st, why, res)
}

// ignoreWith removes every approval; each known one gets the reply that
// its tap was ignored, and why.
func (e *Env) ignoreWith(st *state.State, why string, res Result) (Result, error) {
	for {
		a, err := e.next()
		var bad badFile
		if errors.As(err, &bad) {
			continue
		}
		if err != nil {
			return "", err
		}
		if a == nil {
			break
		}
		if i := st.FindCode(a.QuestionID); i >= 0 {
			if _, why := e.check(st.Questions[i], a); why != "" {
				e.Log.Warn("decision refused", "question", st.Questions[i].ID, "reason", why)
				continue
			}
			q := st.Remove(i)
			if q.Reapply {
				e.resendDrift() // the next drift run sends the button again
			}
			e.unmarkAsked(st, q.SHA) // ask again after resume
			e.reply(q.ID, "The tap for "+code(q.SHA)+" was ignored: "+why)
		}
		e.Log.Info("approval ignored", "reason", string(res))
	}
	return res, e.Dir.Save(st)
}

// handle acts on one approval. done is true after an apply.
func (e *Env) handle(ctx context.Context, st *state.State, a decision) (Result, bool, error) {
	i := st.FindCode(a.QuestionID)
	if i < 0 {
		e.Log.Warn("approval with an unknown code ignored")
		return Ignored, false, nil
	}
	if a.auto && e.autoEnded() {
		// The mode counts at the apply, not only when the run queued it.
		q := st.Remove(i)
		q.Auto = false // the next run asks
		_ = e.notStarted(st, q, errors.New(e.Cfg.Name+" is not in mode = \"auto\" any more, so this commit needs a tap"))
		return Ignored, false, nil
	}
	who, why := e.check(st.Questions[i], &a)
	if why != "" {
		// A refused decision writes nothing: the question stays open.
		// The owner is told, as the channel may have closed its buttons.
		q := st.Questions[i]
		e.Log.Warn("decision refused", "question", q.ID, "sha", q.SHA, "reason", why)
		e.reply(q.ID, "A decision for "+code(q.SHA)+" was refused: "+message.Code(why)+". Nothing was applied. The question stays open until it expires; to ask again, run as root: <code>pullgate status "+e.Cfg.Name+" --ask-again</code>")
		return Ignored, false, nil
	}
	if a.Action == "apply" && !a.auto {
		if s := e.skipInBatch(st.Questions[i], a.QuestionID); s != nil {
			e.Log.Info("a Skip of another approver or channel came in the same batch as this Apply: Skip wins", "question", st.Questions[i].ID, "apply_channel", a.channel, "skip_channel", s.channel)
			a, who = *s, s.who
		}
	}
	if who != "" {
		e.Log.Info("decision", "question", st.Questions[i].ID, "action", a.Action, "approver", who, "channel", a.channel)
	}
	now := e.now()
	q := st.Remove(i) // the code works once
	if now.Before(q.Asked) || !now.Before(q.Expires) {
		e.markExpired(st, q, now)
		if q.Reapply {
			e.resendDrift() // the next drift run sends the button again
		}
		e.Log.Warn("approval out of its time; ignored", "question", q.ID, "sha", q.SHA)
		e.reply(q.ID, "The tap for "+code(q.SHA)+" came outside the time limit of the question, so it was ignored.")
		return Ignored, false, e.Dir.Save(st)
	}
	if err := e.Dir.Save(st); err != nil {
		if a.Action == "skip" {
			return "", true, err
		}
		return "", true, e.notStarted(st, q, err)
	}
	// The last decision, for pullgate status and the reply after the
	// apply: the name of the approver, never an ID of a channel. It is
	// only a record: an error is logged, and the decision goes on.
	rec := state.Decision{Action: a.Action, SHA: q.SHA, Approver: who, Channel: a.channel, At: now}
	if a.auto {
		rec.Channel = ""
	}
	if err := e.Dir.SaveDecision(rec); err != nil {
		// An old record must not name the approver of this decision.
		e.Log.Error("write the record of the decision", "err", err)
		if err := os.Remove(e.Dir.DecisionFile()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			e.Log.Error("remove the old record of the decision", "err", err)
		}
	}
	e.closeOthers(q, a.channel, who)
	if a.Action == "skip" && q.Reapply {
		e.Log.Info("skipped: the applied commit is not applied again", "sha", q.SHA)
		e.reply(q.ID, "Skipped"+by(who)+". "+code(q.SHA)+" is not applied again. A new drift notice comes when the drift changes.")
		e.emit(sink.Skipped, sink.Data{SHA: q.SHA, OldSHA: q.SHA, Approver: who})
		return Skipped, false, nil
	}
	if a.Action == "skip" {
		st.SetMark(q.SHA, state.MarkSkipped, now)
		e.Log.Info("skipped", "sha", q.SHA)
		e.reply(q.ID, "Skipped "+code(q.SHA)+by(who)+". "+e.skipHint())
		if err := e.Dir.Save(st); err != nil {
			return Skipped, false, err
		}
		e.emit(sink.Skipped, sink.Data{SHA: q.SHA, OldSHA: st.Applied, Approver: who})
		return Skipped, false, nil
	}
	r, err := e.applySHA(ctx, st, q)
	ran := r != Ignored && r != Refused
	return r, ran || err != nil, err
}

// by is " by NAME" for the name of an approver, and "" for root's own
// auto approval. NAME is a checked name of listener.toml.
func by(who string) string {
	if who == "" {
		return ""
	}
	return " by " + who
}

// approverOf is the name of the approver whose decision applies sha, or
// "" (mode = "auto", no record, or a record of another commit).
func (e *Env) approverOf(sha string) string {
	d, err := e.Dir.LastDecision()
	if err != nil {
		e.Log.Warn("the record of the last decision", "err", err)
		return ""
	}
	if d != nil && d.SHA == sha && d.Action == "apply" {
		return d.Approver
	}
	return ""
}

// applySHA applies the SHA of question q, taken from root's own state.
func (e *Env) applySHA(ctx context.Context, st *state.State, q state.Question) (Result, error) {
	sha, now := q.SHA, e.now()
	if q.Reapply && !q.Auto {
		// The one exception to "applied already" (DESIGN.md section 25).
		return e.reapplySHA(ctx, st, q)
	}
	if sha == st.Applied {
		e.reply(q.ID, code(sha)+" is applied already.")
		return Ignored, nil
	}
	if b := st.Broken; b != nil {
		// Only a fix forward: a commit on top of the last failed one.
		// An auto question is never applied here: the owner must tap.
		ok := sha != b.SHA && sha != b.OldSHA && !q.Auto
		if ok {
			var err error
			if ok, err = e.Git.IsAncestor(ctx, b.SHA, sha); err != nil {
				return "", e.notStarted(st, q, err)
			}
		}
		if !ok {
			st.SetMark(sha, state.MarkRefused, now)
			e.Log.Warn("broken: refused, not a fix forward", "sha", sha, "failed", b.SHA)
			e.reply(q.ID, "Refused "+code(sha)+": the instance is broken, and only a commit on top of the failed commit "+code(b.SHA)+" is applied.")
			return Refused, nil
		}
	}
	if st.Applied != "" && !e.Cfg.Limits.AllowOlder {
		ok, err := e.Git.IsAncestor(ctx, st.Applied, sha)
		if err != nil {
			return "", e.notStarted(st, q, err)
		}
		if !ok {
			st.SetMark(sha, state.MarkRefused, now)
			e.Log.Warn("refused: not a descendant of the applied SHA", "sha", sha, "applied", st.Applied)
			e.reply(q.ID, "Refused "+code(sha)+": it is not a descendant of the applied commit "+code(st.Applied)+".")
			return Refused, nil
		}
	}
	// A first apply and allow_older ran no git until here. A git that is
	// refused must not count as a failed apply (DESIGN.md section 10).
	if _, err := e.Git.CheckVersion(ctx); err != nil {
		return "", e.notStarted(st, q, err)
	}
	if e.Cfg.Config != nil {
		if err := e.sameConfig(q.ViewSHA256); err != nil {
			return "", e.notStarted(st, q, err)
		}
		e.viewSHA = q.ViewSHA256
	}
	old := st.Applied
	dep := sink.NewID()
	st.InProgress = &state.InProgress{Phase: "apply", SHA: sha, OldSHA: old, Started: now, Deployment: dep}
	if err := e.Dir.Save(st); err != nil {
		// The command never runs: the save at the end of Apply must not
		// write in_progress, or the next start would see a cut-off.
		st.InProgress = nil
		return "", e.notStarted(st, q, err)
	}
	// The events are queued after the state save of their step: a crash
	// before it loses the event, and the next start sends cut_off.
	who := e.approverOf(sha)
	e.emit(sink.Approved, sink.Data{SHA: sha, OldSHA: old, Approver: who})
	e.emit(sink.ApplyStarted, sink.Data{SHA: sha, OldSHA: old, Deployment: dep, Approver: who})
	t, err := e.newTrees()
	if err != nil {
		return "", err
	}
	defer t.remove()

	e.dropSummary()
	wasBroken := st.Broken
	report, err := e.tryApply(ctx, t, "apply", sha, old, failedSHA(st), dep, false, false)
	if stopped(ctx, err) {
		return "", err // in_progress stays: the next start pauses
	}
	if errors.Is(err, errStaged) {
		return e.stage(ctx, st, state.PhaseBoot, q.ID, report, "")
	}
	return e.finishApply(ctx, st, t, q.ID, sha, old, report, err, wasBroken, false)
}

// retries says whether decide asks again about a SHA with m.Tries failed
// tries, when its mark is "failed". In the broken state the count does not
// matter: a run asks only a commit on top of the last failed one, always
// with a tap, and no rollback is tried.
func (e *Env) retries(st *state.State, m *state.Mark) bool {
	if m.Tries == 0 {
		return false
	}
	return st.Broken != nil || (e.Cfg.OnFailure == config.OnFailureRollback && m.Tries < e.Cfg.Limits.MaxFailedTries)
}

// unmarkAsked takes the mark "asked" away from sha, whose question is gone
// without a decision, so that a later run may ask it again. A commit that
// failed before, and that decide asks again for that, gets its mark
// "failed" back: its tries still count for max_failed_tries. Any other
// commit keeps no mark, or decide would never ask it again (DESIGN.md
// section 10, "Tries").
func (e *Env) unmarkAsked(st *state.State, sha string) {
	m := st.Marks[sha]
	switch {
	case m == nil || m.Mark != state.MarkAsked:
	case e.retries(st, m):
		m.Mark = state.MarkFailed
	default:
		delete(st.Marks, sha)
	}
}

// notStarted ends an Apply that failed with err before in_progress was
// saved: no command ran. The question is gone and its code is used, so
// the mark "asked" goes (else no later run asks this commit again),
// and the owner is told. It never applies: that needs a new question and
// a new tap (in mode = "auto", a new run). It returns err.
func (e *Env) notStarted(st *state.State, q state.Question, err error) error {
	e.unmarkAsked(st, q.SHA)
	next := "The next run asks again, with a new question."
	switch open := st.Open(); {
	case q.Reapply:
		e.resendDrift() // the next drift run sends the button again
		next = "If the drift stays, the next drift run sends its notice with the button again."
	case open != nil:
		next = "The question for " + code(open.SHA) + " is still open."
	case q.SHA != st.LastTip:
		// Runs act only on the tip: this commit is not asked again.
		next = "The branch is at " + code(st.LastTip) + " now, so " + code(q.SHA) + " is not asked again. The next run looks at the branch. If it asks nothing, push a new commit."
	case q.Auto:
		next = "The next run tries again."
	}
	if refused := new(gitx.Refused); errors.As(err, &refused) && !errors.Is(err, context.Canceled) {
		next = "Fix git first. " + next
	}
	if serr := e.Dir.Save(st); serr != nil {
		e.Log.Error("save the state after an apply that did not start", "sha", q.SHA, "err", serr)
		switch {
		case q.Reapply:
			next = "A new notice with the button may come only when the drift changes."
		case q.SHA == st.LastTip:
			next = "It may not be asked again by itself: then run as root: <code>pullgate status " + e.Cfg.Name + " --ask-again</code>"
		}
		next = "The state could not be saved either. Check the free disk space of the host. " + next
	}
	e.Log.Error("the apply did not start; nothing was applied", "question", q.ID, "sha", q.SHA, "err", err)
	e.reply(q.ID, "❌ "+code(q.SHA)+" could not be applied: "+message.Reason(err.Error())+". Nothing was applied. "+next)
	return err
}

// finishApply ends an apply whose apply and health ran: right after
// them, or after the boot (phase boot). err is their error, nil when
// both passed. wasBroken is the broken state before the apply.
// afterBoot: health ran after the boot.
func (e *Env) finishApply(ctx context.Context, st *state.State, t *trees, qid int64, sha, old, report string, err error, wasBroken *state.Broken, afterBoot bool) (Result, error) {
	booted := ""
	if afterBoot {
		booted = " Health after the boot passed."
	}
	dep := deployment(st.InProgress)
	who := by(e.approverOf(sha))
	if err == nil {
		st.Applied, st.AppliedAt = sha, e.now()
		st.InProgress, st.Held, st.Broken = nil, "", nil
		st.Marks = map[string]*state.Mark{}
		if gerr := e.Git.SetApplied(ctx, sha); gerr != nil {
			e.Log.Warn("keep the applied ref", "err", gerr)
		}
		e.afterApply(st)
		if err := e.Dir.Save(st); err != nil {
			return "", err
		}
		ev := sink.Data{SHA: sha, OldSHA: old, Deployment: dep}
		if wasBroken != nil {
			ev.Outcome = sink.OutcomeFixForward
		}
		e.emit(sink.Applied, ev)
		e.Log.Info("applied", "sha", sha)
		if wasBroken != nil {
			e.replyHost(ctx, qid, withReport("✅ Applied "+code(sha)+who+"."+booted+" The fix forward worked: the instance is no longer broken.", report))
			return Applied, nil
		}
		e.replyHost(ctx, qid, withReport("✅ Applied "+code(sha)+who+"."+booted, report))
		return Applied, nil
	}

	m := st.SetMark(sha, state.MarkFailed, e.now())
	m.Tries++
	if err := e.Dir.Save(st); err != nil {
		return "", err
	}
	failure := message.Reason(err.Error())
	if b := st.Broken; b != nil {
		// A failed fix forward: no rollback against a half state.
		b.SHA, b.Reason = sha, "the fix forward "+message.Short(sha)+" failed: "+message.CutLine(err.Error())
		st.InProgress = nil
		if err := e.Dir.Save(st); err != nil {
			return "", err
		}
		e.emit(sink.Failed, sink.Data{SHA: sha, OldSHA: old, Deployment: dep, Outcome: sink.OutcomeBroken})
		e.emit(sink.Broken, sink.Data{SHA: sha, OldSHA: old, Deployment: dep, Outcome: sink.OutcomeFixForward})
		e.Log.Error("the fix forward failed; the instance stays broken", "sha", sha)
		e.replyHost(ctx, qid, withReport("❌ The fix forward "+code(sha)+" failed ("+failure+"). No rollback was tried. The instance stays broken.\n"+e.waysOut(), report))
		return StillBroken, nil
	}
	if e.Cfg.OnFailure == config.OnFailureRollback && old != "" {
		applying := st.InProgress
		rdep := sink.NewID()
		st.InProgress = &state.InProgress{Phase: state.PhaseRollback, SHA: sha, OldSHA: old, Started: e.now(), Deployment: rdep}
		if err := e.Dir.Save(st); err != nil {
			// The rollback never runs: the save at the end of Apply keeps
			// the phase before, which the next start cuts off (phase
			// apply) or waits on (phase boot).
			st.InProgress = applying
			return "", err
		}
		e.emit(sink.Failed, sink.Data{SHA: sha, OldSHA: old, Deployment: dep, Outcome: sink.OutcomeRollingBack})
		e.emit(sink.RollbackStarted, sink.Data{SHA: old, OldSHA: sha, Deployment: rdep})
		_, rerr := e.tryApply(ctx, t, "rb", old, sha, sha, rdep, true, false)
		if stopped(ctx, rerr) {
			return "", rerr
		}
		if errors.Is(rerr, errStaged) {
			return e.stage(ctx, st, state.PhaseBootRollback, qid, report, message.CutLine(err.Error()))
		}
		return e.finishRollback(ctx, st, qid, sha, old, message.CutLine(err.Error()), report, rerr, false)
	}
	// on_failure = "pause", or nothing to roll back to: hold the SHA.
	st.Held = sha
	st.InProgress = nil
	if err := e.Dir.Save(st); err != nil {
		return "", err
	}
	e.emit(sink.Failed, sink.Data{SHA: sha, OldSHA: old, Deployment: dep, Outcome: sink.OutcomeHeld})
	e.replyHost(ctx, qid, withReport("❌ The apply of "+code(sha)+" failed ("+failure+"). It is held and not tried again. A newer commit will be asked, so you can fix it forward.", report))
	return Held, nil
}

// finishRollback ends a rollback whose apply and health ran: right after
// them, or after the boot (phase boot-rollback). failure is the reason of
// the failed apply of sha, as one line; rerr the error of the rollback,
// nil when it passed.
// afterBoot: health ran after the boot.
func (e *Env) finishRollback(ctx context.Context, st *state.State, qid int64, sha, old, failure, report string, rerr error, afterBoot bool) (Result, error) {
	booted := ""
	if afterBoot {
		booted = " Health after the boot passed."
	}
	rdep := deployment(st.InProgress)
	if rerr == nil {
		st.InProgress = nil
		if err := e.Dir.Save(st); err != nil {
			return "", err
		}
		e.emit(sink.RolledBack, sink.Data{SHA: old, OldSHA: sha, Deployment: rdep})
		e.replyHost(ctx, qid, withReport("❌ The apply of "+code(sha)+" failed ("+message.Reason(failure)+"). Rolled back to "+code(old)+"."+booted, report))
		return RolledBack, nil
	}
	// The broken state (DESIGN.md section 10). If this save fails,
	// in_progress stays in the file, and the next start pauses.
	rolling := st.InProgress
	st.InProgress = nil
	st.Broken = &state.Broken{
		Since: e.now(), SHA: sha, OldSHA: old,
		Reason: "the apply of " + message.Short(sha) + " failed: " + failure +
			"; the rollback to " + message.Short(old) + " failed: " + message.CutLine(rerr.Error()),
	}
	// Questions asked before have no warning (or are auto ones): drop
	// them all, so no old tap applies. The next run asks again.
	e.dropQuestions(st, "the instance is broken. A fix forward is asked again, with a warning.")
	if err := e.Dir.Save(st); err != nil {
		// Keep in_progress, so the next start pauses (a crash), or, in
		// phase boot-rollback, health runs again after the next boot.
		st.Broken = nil
		st.InProgress = rolling
		return RollbackError, err
	}
	e.emit(sink.Broken, sink.Data{SHA: old, OldSHA: sha, Deployment: rdep, Outcome: sink.OutcomeRollbackFails})
	e.Log.Error("the apply and its rollback failed; the instance is broken", "sha", sha, "old", old)
	e.replyHost(ctx, qid, withReport("❌ The apply of "+code(sha)+" failed ("+message.Reason(failure)+"), and the rollback to "+code(old)+" failed too ("+message.Reason(rerr.Error())+"). The host may be in a half state. The instance is now broken.\n"+e.waysOut(), report))
	return RollbackError, nil
}

// dropQuestions removes every question from the state, and closes the
// open one in the chat.
func (e *Env) dropQuestions(st *state.State, why string) {
	for _, q := range st.Questions {
		e.unmarkAsked(st, q.SHA)
		if q.Open && !q.Auto {
			e.edit(q.ID, "This question for "+code(q.SHA)+" is closed: "+why)
		}
	}
	st.Questions = nil
}

// waysOut says how the broken state ends.
func (e *Env) waysOut() string {
	if e.noChannel() {
		why := "the host has no bot"
		if e.unserved {
			why = "listener.toml does not list this instance"
		}
		return "Nobody can approve a fix forward here, as " + why + ". Check the host and run as root: <code>pullgate status " + e.Cfg.Name + " --resume</code>"
	}
	return "Two ways out: push a fix forward (a commit on top of the failed one; it is asked with a warning), or check the host and run as root: <code>pullgate status " + e.Cfg.Name + " --resume</code>"
}

// stopped reports whether err comes from a stop of pullgate itself.
func stopped(ctx context.Context, err error) bool {
	return err != nil && (ctx.Err() != nil || errors.Is(err, ErrStopped))
}

// tryApply exports fresh trees and runs apply, then health. Outside a
// rollback, apply gets a report file and a summary file; report is the
// text of both for the message (DESIGN.md section 11), "" when they are
// empty. The summary also goes to its record for the deployment dep.
// With reapply, sha and old are the same applied SHA (DESIGN.md section 25).
func (e *Env) tryApply(ctx context.Context, t *trees, tag, sha, old, failed, dep string, rollback, reapply bool) (report string, err error) {
	p, err := e.prepare(ctx, t, tag, sha, old)
	if err != nil {
		return "", fmt.Errorf("prepare: %w", err)
	}
	p.env.Failed = failed
	p.env.Rollback = rollback
	p.env.Reapply = reapply
	p.env.Config, p.env.ConfigSHA = "", e.viewSHA // root's commands look at the host itself
	var madeSummary os.FileInfo
	summary := ""
	if !rollback {
		p.env.Report = filepath.Join(t.dir, tag+"-report")
		made, err := makeFile(p.env.Report)
		if err != nil {
			return "", fmt.Errorf("prepare: make the report file: %w", err)
		}
		defer func() { report = strings.Trim(summary+"\n"+e.readReport(p.env.Report, made), "\n") }()
		p.env.Summary = filepath.Join(t.dir, tag+"-summary")
		if madeSummary, err = makeFile(p.env.Summary); err != nil {
			// The summary never changes the apply.
			e.Log.Warn("make the summary file of apply; this apply has no summary", "err", err)
			p.env.Summary = ""
		}
	}
	err = e.runRoot(ctx, "apply", e.Cfg.Commands.Apply, p.env)
	if madeSummary != nil && !stopped(ctx, err) {
		summary = summaryText(e.takeSummary(p.env.Summary, madeSummary, sha, dep))
	}
	if err != nil {
		return "", stagedOr(e.undoConfig(ctx, err), len(e.Cfg.Commands.Reboot) > 0, reapply)
	}
	if argv := e.Cfg.Commands.Health; len(argv) > 0 {
		h := p.env
		h.Report, h.Summary = "", "" // both files are for apply only
		if err := e.runRoot(ctx, "health", argv, h); err != nil {
			return "", e.undoConfig(ctx, err)
		}
	}
	return "", nil
}

// takeSummary reads the summary file of apply, checks it, writes it to its
// record and returns it. A missing, too large or broken one is nil: it is
// dropped with one log line that never holds text of the file. It never
// changes the apply.
func (e *Env) takeSummary(path string, made os.FileInfo, sha, dep string) *state.Summary {
	b, _, err := readMade(path, made, state.MaxSummaryFile)
	if len(b) == 0 && (err == nil || errors.Is(err, fs.ErrNotExist)) {
		return nil // apply wrote none
	}
	var s *state.Summary
	if err == nil {
		s, err = state.ParseSummary(b)
	}
	if err == nil {
		err = e.Dir.SaveApplySummary(state.ApplySummary{SHA: sha, Deployment: dep, At: e.now(), Summary: *s})
	}
	if err != nil {
		e.Log.Warn("the summary of apply is dropped; the apply goes on", "sha", sha, "err", err)
		return nil
	}
	return s
}

// dropSummary removes the summary of the apply before, when a new apply
// starts. A record that stays names its own commit and deployment.
func (e *Env) dropSummary() {
	if err := e.Dir.DropApplySummary(); err != nil {
		e.Log.Warn("remove the summary of the apply before", "err", err)
	}
}

// makeFile makes an empty file for apply (root's, 0600).
func makeFile(path string) (os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // in root's own trees directory
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.Stat()
}

// errNotMade: the file is not the one that root made.
var errNotMade = errors.New("it is not the file that pullgate made")

// readMade reads a file of makeFile after apply: only the same file that
// root made (made), not a link and not another file put in its place (a
// hard link to another file has another inode). more says that it is
// longer than max; then b is its first max+1 bytes.
func readMade(path string, made os.FileInfo, max int64) (b []byte, more bool, err error) {
	f, err := os.OpenFile(path, reportReadFlags, 0) //nolint:gosec // root made this file in its own trees directory
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() || !os.SameFile(fi, made) {
		return nil, false, errNotMade
	}
	b, err = io.ReadAll(io.LimitReader(f, max+1))
	return b, int64(len(b)) > max, err
}

// maxReport is the most bytes of the report file that root reads.
const maxReport = 64 << 10

// readReport reads the report file of apply, at most maxReport bytes. A
// file that cannot be read is logged and shown as a short note; it never
// stops the report of the apply.
func (e *Env) readReport(path string, made os.FileInfo) string {
	b, truncated, err := readMade(path, made, maxReport)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "" // apply removed it: no report
	case errors.Is(err, errNotMade):
		e.Log.Warn("the report file of apply is not the file that root made", "path", path)
		return "(The report file of apply is not the file that pullgate made, so it is not shown.)"
	case err != nil:
		e.Log.Warn("read the report file of apply", "err", err)
		return "(The report file of apply could not be read. " + seeLog + ")"
	}
	if truncated {
		b = b[:maxReport]
	}
	return message.Report(string(b), truncated)
}

// replyHost sends the message of an apply or a rollback, with the result of
// the host check. The result counts as seen only after the message is in
// the outbox, and only when everyone who gets the notices of the host check
// gets the message too: else the timer sends the result (DESIGN.md section
// 32).
func (e *Env) replyHost(ctx context.Context, q int64, text string) {
	text, shown := e.withHost(ctx, text)
	if e.reply(q, text) && shown != nil && e.hostReaders() {
		shown(ctx)
	}
}

// hostReaders is true when a message of this instance on the first channel
// reaches everyone who gets the notices of the host check there: always
// with one chat; with private_chats = true, only when every approver of
// that channel is an approver of this instance. With no approvers loaded it
// is not known, so false: the timer may send the result once more. False
// also when listener.toml does not list the instance: no listener reads its
// outbox.
func (e *Env) hostReaders() bool {
	if e.Approval == nil || e.unserved {
		return false
	}
	first := e.allChannels()[0].Name
	if e.badChannels[first] != nil {
		return false // it gets no message
	}
	ids := e.Approval.IDs(first)
	return !slices.ContainsFunc(e.privateFirst, func(id string) bool { return !slices.Contains(ids, id) })
}

// withHost adds the result of the host check to the message of an apply
// or a rollback (DESIGN.md section 32). It runs after the state of the
// apply is saved: it never changes the result, and a check that fails or
// hangs only shows as such in the message. shown marks the result as seen;
// nil when the text does not show it in full.
func (e *Env) withHost(ctx context.Context, text string) (full string, shown func(context.Context)) {
	if e.HostCheck == nil {
		return text, nil
	}
	// The whole message must stay within one Telegram message
	// (message.Limit, with the head line): else only the first line of
	// the host check, which says where the rest is.
	room := message.Limit - message.Len(e.head()) - message.Len(text) - 2
	l, shown := e.HostCheck(ctx, room)
	if l == "" {
		return text, nil
	}
	if message.Len(l) > room {
		first, _, _ := strings.Cut(l, "\n")
		l, shown = first+" (the lines: pullgate status --host)", nil
	}
	return text + "\n" + l, shown
}

// withReport adds the summary and the report of apply to a message. When
// the message would be too long, the names of the summary stay out.
func withReport(text, report string) string {
	if report == "" {
		return text
	}
	if message.Len(text)+message.Len(report)+reportHead > message.Limit {
		report = countsOnly(report)
	}
	return text + "\n" + report
}

// afterApply closes questions whose base is no longer the applied SHA, so
// the next run asks again with a right summary.
func (e *Env) afterApply(st *state.State) {
	keep := st.Questions[:0]
	for _, q := range st.Questions {
		if q.Base == st.Applied {
			keep = append(keep, q)
			continue
		}
		if !q.Auto {
			e.edit(q.ID, "This question for "+code(q.SHA)+" is closed: the applied commit changed. The next run asks again.")
		}
	}
	st.Questions = keep
}
