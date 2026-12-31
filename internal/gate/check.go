package gate

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/spool"

	"github.com/code6x/pullgate/internal/state"
)

// CheckInterval is the least time between two runs that check requests
// start (DESIGN.md section 8). Root keeps the time in its own state, so a
// listener that writes many requests cannot make the host fetch more often.
const CheckInterval = time.Minute

// takeChecks reads and removes the files in the check directory, and
// returns the valid requests and the number of bad or refused files. A
// bad or refused file is logged and removed. An error of the directory
// is returned with the requests taken before it. A /pause that was taken stays
// on the disk until pauseRequest did it.
func (e *Env) takeChecks() (spool.Requests, int, error) {
	// The requests of every channel, each checked against the
	// approvers of its own channel. /pause is the last one, on all of them:
	// so one that comes while root reads a /resume still wins (spool.TakePause).
	var r spool.Requests
	var bad []error
	var err error
	keep := func(b []error, terr error) {
		bad = append(bad, b...)
		if terr != nil && err == nil {
			err = terr
		}
	}
	paused, terr := e.Dir.PauseTime()
	keep(nil, terr)
	allow := func(ch string) spool.Allow {
		return func(cmd, approver string) string { return e.allowCommandOn(ch, cmd, approver) }
	}
	for _, c := range e.channels() {
		got, b, terr := c.Spool.TakeOthers(c.Owners.ListenerUID, allow(c.Name), paused)
		r = r.Add(got)
		keep(b, terr)
	}
	for _, c := range e.channels() {
		ok, b, terr := c.Spool.TakePause(c.Owners.ListenerUID, allow(c.Name))
		if ok {
			r.Pause++
		}
		keep(b, terr)
	}
	for _, b := range bad {
		e.Log.Warn("bad check request, removed", "err", b)
	}
	if err != nil {
		return r, len(bad), fmt.Errorf("read the check requests: %w", err)
	}
	if r.Any() {
		e.Log.Info("requests taken", "check", r.Check, "status", r.Status, "pause", r.Pause, "resume", r.Resume, "ask-again", r.AskAgain, "doctor", r.Doctor)
	}
	return r, len(bad), nil
}

// allowCommandOn checks the approver of a command that came on the
// channel ch (DESIGN.md section 30): an [[approver]] of that channel, in
// the subset of this instance. A command without an instance name was
// written to each instance by the channel; here the instances whose
// subset does not hold the approver leave it out. Commands never need
// "signed".
func (e *Env) allowCommandOn(ch, cmd, approver string) string {
	a := e.Approval
	if a == nil {
		return "no approvers are loaded for this instance (listener.toml)"
	}
	if cmd == spool.CommandUpdate {
		return "an update is not a command of an instance"
	}
	name, ok := a.Approver(ch, approver)
	if !ok {
		return "the approver is not an [[approver]] of the channel " + ch + " in the approvers of this instance"
	}
	e.Log.Info("command", "command", cmd, "approver", name)
	return ""
}

// resumeHint says how to go on after a pause: /resume for a /pause, else
// root.
func (e *Env) resumeHint() string {
	if !e.noChannel() && e.Dir.ChannelPaused(e.UID) {
		return "Send <code>/resume " + e.Cfg.Name + "</code>"
	}
	return "Run as root: <code>pullgate status " + e.Cfg.Name + " --resume</code>"
}

// pauseRequest acts on /pause: it writes the pause file, unless there is
// one. The text of a pause that is there already is never changed, so that a
// later /resume (code6x/pullgate#33) cannot lift it; it only gets the new time.
// The pause itself is never
// rate-limited; its reply is, once a minute. With an error there is no pause:
// the request stays for the next run, and this run must not go on.
func (e *Env) pauseRequest(st *state.State) error {
	now := e.now()
	var text string
	wrote, err := e.Dir.PauseIfNone(state.ChannelPause + now.UTC().Format("2006-01-02 15:04 MST"))
	if err == nil && !wrote {
		// A /resume from before this /pause may be left somewhere.
		err = e.Dir.TouchPause()
	}
	if err != nil {
		e.Log.Error("write the pause file", "err", err)
	}
	switch {
	case err != nil && !e.Dir.Paused():
		text = "Error: " + e.Cfg.Name + " could not be paused. Each run tries it again, and does nothing else. " + seeLog
	case !wrote:
		text = "⏸ " + e.Cfg.Name + " was paused already: " + message.Code(e.Dir.PauseReason())
	default:
		e.Log.Info("paused from the channel")
		e.emit(sink.Paused, sink.Data{})
		text = "⏸ " + e.Cfg.Name + " is paused. Nothing is fetched, asked or applied. To go on, send <code>/resume " + e.Cfg.Name + "</code>."
	}
	if d := now.Sub(st.PauseNote); d >= CheckInterval || d <= -CheckInterval {
		st.PauseNote = now
		e.notice(text)
	}
	if err != nil {
		return fmt.Errorf("write the pause file %s for /pause: %w. This run does nothing else. Fix: make it possible to write there, or stop the timer pullgate-run@%s.timer", e.Dir.PauseFile(), err, e.Cfg.Name)
	}
	e.pauseDone()
	return nil
}

// pauseDone removes the requests of /pause that this run took: the pause is in
// place. It must be on the disk first: a power cut must not lose both.
func (e *Env) pauseDone() {
	if err := e.Dir.SyncPause(); err != nil {
		e.Log.Error("bring the pause file to the disk. The request of /pause stays, and the next run does it again. Fix: check the disk", "file", e.Dir.PauseFile(), "err", err)
		return
	}
	for _, c := range e.channels() {
		if err := c.Spool.PauseDone(); err != nil {
			e.Log.Warn("the request of /pause is done and still there", "err", err)
		}
	}
}

// pauseWaits reports whether a /pause of an approver is there that no run did
// yet: it came just now, or a run was stopped before its end.
func (e *Env) pauseWaits() (bool, error) {
	for _, c := range e.channels() {
		ok, err := c.Spool.PauseWaits(c.Owners.ListenerUID, func(cmd, approver string) string { return e.allowCommandOn(c.Name, cmd, approver) })
		if ok || err != nil {
			return ok, err
		}
	}
	return false, nil
}

// resumeRequest acts on /resume: it lifts only a pause that /pause wrote
// (code6x/pullgate#33). A pause by pullgate itself (a cut-off apply) or by
// root stays: a compromised listener must not undo a safety stop.
func (e *Env) resumeRequest(st *state.State) {
	var text string
	switch {
	case !e.Dir.Paused():
		text = e.Cfg.Name + " is not paused."
	default:
		lifted, err := e.Dir.ResumeChannel(e.UID)
		if err != nil {
			e.Log.Error("remove the pause file", "err", err)
			text = "Error: " + e.Cfg.Name + " could not be resumed. " + seeLog
			break
		}
		if !lifted && st.InProgress.Booting() {
			// status --resume would end the wait for the reboot too.
			text = "⏸ " + e.Cfg.Name + " stays paused: this pause was not set from the channel (" + message.Code(e.Dir.PauseReason()) + "), so <code>/resume</code> does not lift it. pullgate waits for the reboot of " + code(bootSHA(st.InProgress)) + ". To keep that wait, run as root: <code>rm " + e.Dir.PauseFile() + "</code>, then, if the host rebooted already, <code>systemctl start pullgate-boot@" + e.Cfg.Name + ".service</code>"
			break
		}
		if !lifted {
			text = "⏸ " + e.Cfg.Name + " stays paused: this pause was not set from the channel (" + message.Code(e.Dir.PauseReason()) + "), so <code>/resume</code> does not lift it. Check the host, then run as root: <code>pullgate status " + e.Cfg.Name + " --resume</code>"
			break
		}
		e.Log.Info("resumed from the channel")
		// A /pause from now on is a new one: it gets its answer.
		st.PauseNote = time.Time{}
		if err := e.Dir.Save(st); err != nil {
			e.Log.Error("save the state", "err", err)
		}
		e.emit(sink.Resumed, sink.Data{})
		text = "▶ " + e.Cfg.Name + " goes on."
		if st.Broken != nil {
			text += " It is still broken: only a fix forward is asked."
		}
	}
	e.notice(text)
}

// askAgainRequest acts on /ask_again: it asks again only about a question
// that expired or was lost (an open one), never about a commit that was
// skipped, failed, held, refused or failed its check (code6x/pullgate#33).
func (e *Env) askAgainRequest(st *state.State) {
	tip := st.LastTip
	m := st.Marks[tip]
	switch {
	case e.Dir.Paused() || e.Cfg.Mode == config.ModeOff:
		e.notice("Not asked again: " + e.Cfg.Name + " is paused or off. Resume it first.")
	case tip == "" || tip == st.Applied:
		e.notice("Nothing to ask again: there is no new commit.")
	case st.Broken != nil && (tip == st.Broken.SHA || tip == st.Broken.OldSHA):
		e.notice("Not asked again: " + code(tip) + " is the failed commit of the broken state. Push a fix forward, or check the host and run as root: <code>pullgate status " + e.Cfg.Name + " --resume</code>")
	case tip == st.Held:
		e.notice("Not asked again: the apply of " + code(tip) + " failed and it is held. To try it again, run as root: <code>pullgate status " + e.Cfg.Name + " --ask-again</code>")
	case m != nil && m.Mark == state.MarkAsked:
		q := forgetOpen(st, tip)
		delete(st.Marks, tip)
		// Save first: the listener forgets the code only when root has.
		if err := e.Dir.Save(st); err != nil {
			e.Log.Error("save the state", "err", err)
			e.notice("Error: the question could not be closed. " + seeLog)
			return
		}
		if q != nil && !q.Auto {
			e.edit(q.ID, "This question for "+code(q.SHA)+" is closed: the owner sent <code>/ask_again</code>. The next question has a new code.")
		}
		e.Log.Info("ask again from the channel: open question", "sha", tip)
		e.notice("Asking again about " + code(tip) + ".")
	case m != nil && m.Mark == state.MarkExpired:
		delete(st.Marks, tip)
		e.Log.Info("ask again from the channel: expired question", "sha", tip)
		e.notice("Asking again about " + code(tip) + ".")
	case m == nil:
		e.notice("Nothing to ask again: " + code(tip) + " has no question that expired or was lost.")
	default:
		hint := ""
		if m.Mark == state.MarkSkipped && e.reaskOn() {
			hint = " It is asked once more " + e.Cfg.Limits.ReaskAfter.String() + " after the Skip (reask_after)."
		}
		e.notice("Not asked again: " + code(tip) + " was " + m.Mark + ". <code>/ask_again</code> asks only about a question that expired or was lost. To ask anyway, run as root: <code>pullgate status " + e.Cfg.Name + " --ask-again</code>" + hint)
	}
}

// statusRequest answers /status with the facts of "pullgate status",
// at most once a minute.
func (e *Env) statusRequest(st *state.State) {
	now := e.now()
	if d := now.Sub(st.StatusAt); d < CheckInterval && d > -CheckInterval {
		e.Log.Warn("status request dropped: the last one was less than a minute ago")
		return
	}
	st.StatusAt = now
	var b strings.Builder
	e.statusText(&b, st)
	e.notice("Status:\n" + message.Output(b.String(), 30))
}

// doctorRequest answers /doctor with the checks of pullgate doctor that
// need no secret, at most once a minute (code6x/pullgate#50). Root runs
// them; the request holds nothing from the message.
func (e *Env) doctorRequest(ctx context.Context, st *state.State) {
	now := e.now()
	if d := now.Sub(st.DoctorAt); d < CheckInterval && d > -CheckInterval {
		e.Log.Warn("doctor request dropped: the last one was less than a minute ago")
		return
	}
	st.DoctorAt = now
	if e.Doctor == nil {
		e.notice("Doctor of " + e.Cfg.Name + ": not available here. Run as root: <code>pullgate doctor " + e.Cfg.Name + "</code>")
		return
	}
	out := e.Doctor(ctx)
	e.Log.Info("doctor request answered")
	e.notice("Doctor of " + e.Cfg.Name + " (the checks that need no secret; for all, run as root <code>pullgate doctor " + e.Cfg.Name + "</code>):\n" + message.Output(out, 40))
}

// limitCheck enforces CheckInterval. It returns CheckLimited when the
// request must be dropped; else it records the time of this request. The
// drop gets one reply in each interval.
func (e *Env) limitCheck(st *state.State) Result {
	now := e.now()
	since := now.Sub(st.CheckAt)
	if since < CheckInterval && since > -CheckInterval {
		e.Log.Warn("check request dropped: the last one was less than a minute ago")
		if d := now.Sub(st.CheckNote); d >= CheckInterval || d <= -CheckInterval {
			st.CheckNote = now
			e.notice("A check ran less than a minute ago, so this <code>/check</code> was dropped. Try again in a minute.")
		}
		return CheckLimited
	}
	st.CheckAt = now
	return ""
}

// checkReply tells the owner what a run that a check request started found,
// when no other message says it already. limitSent is true when the run
// sent the questions_per_day notice.
func (e *Env) checkReply(st *state.State, res Result, err error, limitSent bool) {
	if err != nil {
		e.notice("The check failed. " + runLog(e.Cfg.Name))
		return
	}
	tip := st.LastTip
	if st.BranchTip != "" {
		// [repo] dir: the new commits do not change the folder.
		e.notice("The branch tip " + code(st.BranchTip) + " does not change the folder " + message.Code(e.Cfg.Repo.Dir) + " since " + code(tip) + ", so it changes nothing here.")
	}
	switch res {
	case NoFolder:
		e.notice("No question: " + code(tip) + " has no folder " + message.Code(e.Cfg.Repo.Dir) + " ([repo] dir) yet. It is asked when a commit adds it.")
	case Nothing:
		switch open := st.Open(); {
		case tip == st.Applied:
			e.notice("No new commit. The applied commit is " + code(tip) + ".")
		case open != nil && open.SHA == tip && !open.Auto:
			e.notice("No new commit. The question for " + code(tip) + " is still open.")
		case open != nil && open.SHA == tip:
			e.notice("No new commit. " + code(tip) + " is waiting for its auto apply.")
		case tip == st.Held:
			e.notice("No new question: the last apply of " + code(tip) + " failed and it is held. A newer commit is asked.")
		case st.Marks[tip] != nil && st.Marks[tip].Mark == state.MarkNothing:
			e.notice("No new question: the check said that " + code(tip) + " has nothing to apply on this host. The applied commit is still " + code(st.Applied) + ".")
		case st.Marks[tip] != nil && st.Marks[tip].Mark == state.MarkNoFolder:
			e.notice("No new question: " + code(tip) + " has no folder " + message.Code(e.Cfg.Repo.Dir) + " ([repo] dir), so it was refused. Commit the folder again, or change [repo] dir in the host config.")
		case st.Marks[tip] != nil && st.Marks[tip].Mark == state.MarkPromoFailed && e.Cfg.Promotion != nil:
			e.notice("No new question: " + message.Code(e.Cfg.Promotion.From) + " had a failure after the success of " + code(tip) + " there, so its question was closed ([promotion]). Only a newer commit with a success there is asked.")
		case st.Marks[tip] != nil && st.Marks[tip].Mark == state.MarkRefused:
			e.notice("No new question: " + code(tip) + " is not a descendant of the applied commit " + code(st.Applied) + ", so it was refused. To allow it, set <code>allow_older = true</code> in [limits] of the host config.")
		default:
			mark := ""
			if m := st.Marks[tip]; m != nil {
				mark = " (" + m.Mark + ")"
			}
			hint := ""
			if m := st.Marks[tip]; m != nil && (m.Mark == state.MarkSkipped || m.Mark == state.MarkExpired) && e.reaskOn() {
				hint = " It is asked once more " + e.Cfg.Limits.ReaskAfter.String() + " after the mark (reask_after)."
			}
			e.notice("No new question: " + code(tip) + " was handled before" + mark + ". To ask again, run as root: <code>pullgate status " + e.Cfg.Name + " --ask-again</code>" + hint)
		}
	case Settling:
		until, _ := e.settling(st, e.now())
		e.notice("New commit " + code(tip) + ". It is settling: it is asked when the branch has not changed until " + until.UTC().Format("2006-01-02 15:04 MST") + " ([limits] settle).")
	case Promoting:
		if p := st.Promotion; p != nil && p.SHA == tip {
			e.notice("New commit " + code(tip) + ". It waits for promotion ([promotion]): " + message.Code(e.promoText(p)) + ". It is asked when it has had success in " + message.Code(e.Cfg.Promotion.From) + ".")
		}
	case NothingToDo:
		e.notice("New commit " + code(tip) + ". The check says it has nothing to apply on this host, so nothing is asked. The applied commit is still " + code(st.Applied) + ".")
	case AutoQueued:
		e.notice("New commit " + code(tip) + ". The mode is auto (mode = \"auto\"), so it is applied now, without a tap.")
	case LimitReached:
		if !limitSent {
			e.notice("No new question for " + code(tip) + ": the limit questions_per_day is reached.")
		}
	case Asked, Refused, CheckFailed:
		// The question or a notice says it already.
	}
}
