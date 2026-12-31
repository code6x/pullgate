package gate

import (
	"fmt"
	"io"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/state"
)

// StatusFlags are the flags of "pullgate status".
type StatusFlags struct {
	AskAgain, Pause, Resume bool
}

// Status prints the state, and does what the flags ask (DESIGN.md
// section 13).
func (e *Env) Status(w io.Writer, f StatusFlags) error {
	if err := e.Dir.Ensure(); err != nil {
		return err
	}
	if f.Pause {
		// The pause file needs no lock, so it works while an apply runs.
		if err := e.Dir.Pause("paused by the owner"); err != nil {
			return err
		}
	}
	if f.Resume || f.AskAgain {
		lock, err := e.Dir.Lock(true)
		if err != nil {
			return err
		}
		defer func() { _ = lock.Close() }()
	}
	st, err := e.Dir.Load()
	if err != nil {
		return err
	}
	// What --resume and --ask-again say. A run of an instance that asks, and
	// that no channel serves, stops before it asks (Run).
	resumed, again := "A new commit, or --ask-again, asks again.", "The next run asks again."
	if e.unserved && e.Cfg.Mode == config.ModeAsk {
		again = "It is not asked again now: " + e.notListed() + "."
		resumed = "Nothing is asked now: " + e.notListed() + "."
	}
	changed := false
	var closed *state.Question
	var cut *state.InProgress
	if f.Resume {
		if err := e.Dir.Resume(); err != nil {
			return err
		}
		if !st.PauseNote.IsZero() {
			// The next /pause gets its answer, also within a minute.
			st.PauseNote = time.Time{}
			changed = true
		}
		if st.InProgress != nil {
			cut = st.InProgress
			st.InProgress = nil
			changed = true
		}
		if st.Broken != nil {
			// Root checked the host: the broken state ends here.
			st.Broken = nil
			changed = true
			if e.Cfg.Mode == config.ModeAuto {
				_, _ = fmt.Fprintln(w, "The broken state is ended. The instance is in auto mode, so a new commit is applied with no question.")
			} else {
				_, _ = fmt.Fprintln(w, "The broken state is ended. "+resumed)
			}
		}
	}
	if f.AskAgain && st.LastTip != "" {
		delete(st.Marks, st.LastTip)
		if st.Held == st.LastTip {
			st.Held = ""
		}
		closed = forgetOpen(st, st.LastTip)
		changed = true
	}
	if changed {
		if err := e.Dir.Save(st); err != nil {
			return err
		}
	}
	if cut != nil {
		e.emitCutOff(cut)
	}
	if f.Resume {
		e.emit(sink.Resumed, sink.Data{})
	}
	if closed != nil && !closed.Auto {
		// After the save: the listener forgets the code only when root
		// has forgotten it too.
		e.edit(closed.ID, "This question for "+code(closed.SHA)+" is closed: the owner ran --ask-again. "+again)
		_, _ = fmt.Fprintf(w, "The open question %d for %s is closed. %s\n", closed.ID, closed.SHA, again)
	}
	summarySteps(w, e.statusText(w, st))
	return nil
}

// statusText writes the facts of the state, for "pullgate status" and
// /status. It returns the summary of the last apply that it showed, or nil.
func (e *Env) statusText(w io.Writer, st *state.State) *state.Summary {
	show := func(k, v string) { _, _ = fmt.Fprintf(w, "%-12s %s\n", k+":", v) }
	show("instance", e.Cfg.Name)
	show("mode", e.Cfg.Mode)
	show("on_failure", e.Cfg.OnFailure)
	e.showRecipe(show)
	if p := e.Cfg.Watch.ProblemText(); p != "" {
		show("watch", "⚠ a wrong pattern: "+p+". Run pullgate doctor to see the fix")
	}
	show("applied", orNone(st.Applied))
	if e.Cfg.Repo.Dir != "" {
		show("dir", e.Cfg.Repo.Dir)
		show("acted on", orNone(st.LastTip))
		if st.BranchTip != "" {
			show("branch tip", st.BranchTip+" (it does not change the folder)")
		}
	} else {
		show("last tip", orNone(st.LastTip))
	}
	if q := st.Open(); q != nil {
		show("question", fmt.Sprintf("%s, open until %s", q.SHA, q.Expires.Format("2006-01-02 15:04 MST")))
		if !q.Auto {
			show("delivery", e.delivery(q, e.now()))
		}
	} else {
		show("question", "none")
	}
	if d, err := e.Dir.LastDecision(); err != nil {
		show("decision", "the record cannot be read: "+err.Error())
	} else if d != nil {
		who := "mode auto"
		if d.Approver != "" {
			who = "by " + d.Approver + " on the channel " + d.Channel
		}
		show("decision", fmt.Sprintf("%s of %s, %s, at %s", d.Action, d.SHA, who, d.At.Format("2006-01-02 15:04 MST")))
	}
	if st.Held != "" {
		show("held", st.Held+" (the last apply failed)")
	}
	m := st.Marks[st.LastTip]
	switch {
	case st.LastTip == "":
	case m != nil && m.Mark == state.MarkNothing:
		show("tip mark", "nothing (the check found nothing to apply on this host)")
	case m != nil && m.Mark == state.MarkNoFolder:
		show("tip mark", "no-folder (the commit has no folder "+e.Cfg.Repo.Dir+")")
	case m != nil:
		show("tip mark", fmt.Sprintf("%s (tries %d)", m.Mark, m.Tries))
	}
	if e.settleShown(st, m) {
		if until, ok := e.settling(st, e.now()); ok && !st.TipSince.IsZero() {
			show("settle", "settling until "+until.Format("2006-01-02 15:04 MST"))
		}
	}
	if b := st.Broken; b != nil {
		show("broken", fmt.Sprintf("since %s, last error: %s", b.Since.Format("2006-01-02 15:04 MST"), b.Reason))
	}
	if e.Dir.Paused() {
		show("paused", "yes: "+e.Dir.PauseReason()+" ("+e.Dir.PauseFile()+")")
	} else {
		show("paused", "no")
	}
	if l := e.promoLine(st); l != "" {
		show("promotion", l)
	}
	for _, l := range e.sinkLines() {
		show("sink", l)
	}
	if l := e.DriftLine(); l != "" {
		show("drift", l)
	}
	// Near the end: the message of /status keeps the last lines.
	sum, err := e.Dir.LastApplySummary()
	if err != nil {
		show("summary", "the record cannot be read: "+err.Error())
	} else if sum != nil {
		show("summary", fmt.Sprintf("%s (the apply of %s, at %s)", sum.Summary.Counts(), sum.SHA, sum.At.Format("2006-01-02 15:04 MST")))
	}
	if ip := st.InProgress; ip.Booting() {
		show("in progress", ip.Phase+": "+e.bootState(ip))
	} else if ip != nil {
		show("in progress", fmt.Sprintf("%s of %s since %s", ip.Phase, ip.SHA, ip.Started.Format("2006-01-02 15:04 MST")))
	}
	if sum == nil {
		return nil
	}
	return &sum.Summary
}

// forgetOpen removes the open question for sha from the state and returns
// it, so that the next run asks again with a new question and a new code.
// Its message may never have reached the owner (a lost outbox file).
// Unlike a superseded question, it does not stay in the list: an approval
// for its code, even one written before this, finds no question and is
// ignored (fail closed).
func forgetOpen(st *state.State, sha string) *state.Question {
	for i := range st.Questions {
		if q := st.Questions[i]; q.Open && q.SHA == sha {
			st.Remove(i)
			return &q
		}
	}
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// settleShown says whether the last tip waits for settle: a tip that a
// run would check and ask, but for the settle time.
func (e *Env) settleShown(st *state.State, m *state.Mark) bool {
	tip, open := st.LastTip, st.Open()
	switch {
	case tip == "" || tip == st.Applied || tip == st.Held || m != nil || e.Cfg.Mode == config.ModeOff:
		return false
	case open != nil && open.SHA == tip:
		return false
	case st.Broken != nil && (tip == st.Broken.SHA || tip == st.Broken.OldSHA):
		return false
	}
	return true
}
