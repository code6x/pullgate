package gate

import (
	"context"
	"fmt"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/state"
)

// ReapplyInterval is the least time between two re-apply requests that
// root takes, by its own clock (DESIGN.md section 25).
const ReapplyInterval = time.Minute

// ReapplyMaxAge is how old the drift of root's drift record may be for a
// re-apply question, and how long the button of a drift notice works.
const ReapplyMaxAge = 24 * time.Hour

// ReapplyAsked is the result of a re-apply request that asked.
const ReapplyAsked Result = "reapply-asked"

// reapplyRequest acts on a tap on "Apply the same commit again" of a drift
// notice (DESIGN.md section 25). The request holds no data: root asks the
// normal question about the applied SHA only when its own drift record
// shows a drift on that SHA, not older than a day, and every rule holds.
// Else it replies why and asks nothing. It never applies by itself, also
// not in auto mode.
func (e *Env) reapplyRequest(ctx context.Context, st *state.State) (Result, error) {
	now := e.now()
	no := func(why string) (Result, error) {
		e.Log.Info("re-apply not asked: " + why)
		e.notice("Not asked to apply the same commit again: " + why + " If the drift stays, the next drift run sends its notice with the button again.")
		e.resendDrift()
		return Ignored, nil
	}
	if e.Cfg.Drift.Reapply != config.ReapplyAsk {
		e.Log.Warn("a re-apply request, but [drift] reapply is not \"ask\"; ignored")
		return Ignored, nil
	}
	if d := now.Sub(st.ReapplyAt); !st.ReapplyAt.IsZero() && d < ReapplyInterval && d > -ReapplyInterval {
		e.Log.Info("re-apply not asked: a re-apply request was taken less than a minute ago")
		e.notice("Not asked to apply the same commit again: a re-apply request came less than a minute ago.")
		return Ignored, nil
	}
	st.ReapplyAt = now
	if err := e.Dir.Save(st); err != nil {
		return "", err
	}
	switch {
	case e.Dir.Paused():
		return no(e.Cfg.Name + " is paused.")
	case e.Cfg.Mode == config.ModeOff:
		return no(e.Cfg.Name + " is off (mode = \"off\").")
	case st.Applied == "":
		return no("there is no applied commit.")
	case st.InProgress != nil:
		return no("an apply is in progress.")
	case st.Broken != nil:
		return no(e.Cfg.Name + " is broken: only a fix forward is asked.")
	case st.Held != "":
		return no("the last apply (" + code(st.Held) + ") failed and it is held.")
	case st.Open() != nil:
		return no("a question is open. Answer it first.")
	}
	rec, err := e.Dir.LoadDrift()
	if err != nil {
		e.Log.Error("read the drift record", "err", err)
		return no("the drift record cannot be read. See the journal of the host.")
	}
	if age := now.Sub(rec.RunAt); rec.Result != state.DriftFound || rec.Applied != st.Applied || rec.RunAt.IsZero() || age < 0 || age > ReapplyMaxAge {
		return no("the last drift run found no drift on the applied commit " + code(st.Applied) + " in the last 24 hours.")
	}
	var recent []time.Time
	for _, t := range st.AskTimes {
		if now.Sub(t) < 24*time.Hour && !t.After(now) {
			recent = append(recent, t)
		}
	}
	st.AskTimes = recent
	if len(recent) >= e.Cfg.Limits.QuestionsPerDay {
		return no(fmt.Sprintf("%d questions in the last 24 hours: the limit questions_per_day is reached.", len(recent)))
	}
	q := &message.Question{Host: e.Cfg.Host, Instance: e.Cfg.Name, SHA: st.Applied, Applied: st.Applied,
		Reapply: rec.FoundAt.UTC().Format("2006-01-02 15:04 MST"), Summary: rec.Text}
	e.Log.Info("re-apply: asking to apply the applied commit again", "sha", st.Applied)
	res, err := e.askQuestion(ctx, st, st.Applied, q.Text(), true, true)
	if res == Asked || res == Sent {
		res = ReapplyAsked
	}
	if err != nil {
		e.resendDrift() // not asked: the next drift run sends the button again
	}
	return res, err
}

// reapplySHA applies the applied SHA again, after a tap on a re-apply
// question (DESIGN.md section 25). There is no rollback: there is no older
// commit to go to. A failure holds the SHA; the applied SHA stays.
func (e *Env) reapplySHA(ctx context.Context, st *state.State, q state.Question) (Result, error) {
	sha := q.SHA
	if e.Cfg.Drift.Reapply != config.ReapplyAsk {
		e.Log.Warn("re-apply refused: [drift] reapply is not \"ask\" any more", "sha", sha)
		e.reply(q.ID, "Refused: applying the same commit again is off now ([drift] reapply in the host config).")
		return Refused, nil
	}
	if sha != st.Applied || q.Base != st.Applied || st.Broken != nil || st.Held != "" {
		e.Log.Warn("re-apply refused: the state changed since the question", "sha", sha, "applied", st.Applied)
		e.reply(q.ID, "Refused: "+code(sha)+" is not the applied commit any more, or the instance is broken or holds a failed commit.")
		return Refused, nil
	}
	// As in applySHA: a git that is refused is not a failed apply.
	if _, err := e.Git.CheckVersion(ctx); err != nil {
		return "", e.notStarted(st, q, err)
	}
	dep := sink.NewID()
	st.InProgress = &state.InProgress{Phase: "apply", SHA: sha, OldSHA: sha, Started: e.now(), Deployment: dep}
	if err := e.Dir.Save(st); err != nil {
		st.InProgress = nil
		return "", e.notStarted(st, q, err)
	}
	// The same events as an apply, with sha = old_sha (DESIGN.md section
	// 28).
	who := e.approverOf(sha)
	e.emit(sink.Approved, sink.Data{SHA: sha, OldSHA: sha, Approver: who})
	e.emit(sink.ApplyStarted, sink.Data{SHA: sha, OldSHA: sha, Deployment: dep, Approver: who})
	t, err := e.newTrees()
	if err != nil {
		return "", err
	}
	defer t.remove()
	e.dropSummary()
	report, err := e.tryApply(ctx, t, "apply", sha, sha, "", dep, false, true)
	if stopped(ctx, err) {
		return "", err // in_progress stays: the next start pauses
	}
	if err == nil {
		st.InProgress = nil
		if err := e.Dir.Save(st); err != nil {
			return "", err
		}
		e.emit(sink.Applied, sink.Data{SHA: sha, OldSHA: sha, Deployment: dep})
		e.clearDrift()
		e.Log.Info("applied again", "sha", sha)
		e.replyHost(ctx, q.ID, withReport("✅ Applied "+code(sha)+" again"+by(who)+". The next drift run checks the host.", report))
		return Applied, nil
	}
	st.Held, st.InProgress = sha, nil
	if err := e.Dir.Save(st); err != nil {
		return "", err
	}
	e.emit(sink.Failed, sink.Data{SHA: sha, OldSHA: sha, Deployment: dep, Outcome: sink.OutcomeHeld})
	e.Log.Error("the apply of the same commit again failed; it is held", "sha", sha)
	e.replyHost(ctx, q.ID, withReport("❌ The apply of "+code(sha)+" again failed ("+message.Reason(err.Error())+"). No rollback: there is no older commit to go to. It is held, and the applied commit stays "+code(sha)+". A newer commit will be asked, so you can fix it forward.", report))
	return Held, nil
}

// driftFound starts the notice of a drift. Without the button
// ([drift] reapply = "ask") its kind is only "notice".
const driftFound = "⚠ Drift: the host differs from the applied commit "

// resendDrift makes the next drift run send the drift notice (with its
// button) again when the drift is still there: a re-apply that was not
// asked, or a question that ended without an apply, must not leave the
// owner without a button.
func (e *Env) resendDrift() {
	rec, err := e.Dir.LoadDrift()
	if err != nil || rec.SentHash == "" {
		return
	}
	rec.SentHash, rec.SentApplied = "", ""
	if err := e.Dir.SaveDrift(rec); err != nil {
		e.Log.Warn("update the drift record", "err", err)
	}
}

// clearDrift clears the drift of the drift record after an apply of the
// same commit again: the next drift run that finds a drift sends a new
// notice.
func (e *Env) clearDrift() {
	rec, err := e.Dir.LoadDrift()
	if err != nil {
		e.Log.Warn("read the drift record", "err", err)
		return
	}
	rec.Result, rec.Hash, rec.Text, rec.FoundAt = "", "", "", time.Time{}
	rec.SentHash, rec.SentApplied = "", ""
	if err := e.Dir.SaveDrift(rec); err != nil {
		e.Log.Warn("clear the drift record", "err", err)
	}
}
