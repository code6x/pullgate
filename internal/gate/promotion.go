package gate

import (
	"context"
	"encoding/json"
	"time"

	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/state"
)

// Promoting is the result of a run whose tip waits for promotion
// (DESIGN.md section 26).
const Promoting Result = "waiting-for-promotion"

// PluginCaller calls one operation of a plugin; *plugin.Caller is one.
type PluginCaller interface {
	Call(ctx context.Context, id, op string, in, out any) error
}

// PromotionTimeout bounds one promotion call, on top of the timeout of
// the catalog.
const PromotionTimeout = 2 * time.Minute

// promoVerdict runs the promotion rule for sha once per process: a run
// that checks the open question and the tip asks the sink only once.
// The sink asks its service, as its own user with its own secret
// (DESIGN.md section 26); root sends it the SHA and reads only its
// verdict. Every failure of the call, and every answer that is not one of
// the four verdicts, is a wait (fail closed).
func (e *Env) promoVerdict(ctx context.Context, sha string) sink.PromotionOut {
	if v, ok := e.promoSeen[sha]; ok {
		return v
	}
	v := e.askPromotion(ctx, sha)
	if v.Alert != "" {
		e.promoRefused(plugin.CleanReason(v.Alert))
	}
	if e.promoSeen == nil {
		e.promoSeen = map[string]sink.PromotionOut{}
	}
	e.promoSeen[sha] = v
	return v
}

func (e *Env) askPromotion(ctx context.Context, sha string) sink.PromotionOut {
	wait := func(reason string) sink.PromotionOut {
		return sink.PromotionOut{Verdict: sink.PromoWait, Reason: reason}
	}
	// A bad answer still carries its alert (a refused token).
	bad := func(reason, alert string) sink.PromotionOut {
		return sink.PromotionOut{Verdict: sink.PromoWait, Reason: reason, Alert: alert}
	}
	s := e.Cfg.PromotionSink()
	if s == nil || e.Plugins == nil {
		e.Log.Error("promotion: no sink to ask")
		return wait("no sink to ask; see the journal")
	}
	settings, err := json.Marshal(s.Settings)
	if err != nil {
		e.Log.Error("promotion: the settings of the sink", "sink", s.Name, "err", err)
		return wait("the settings of sink " + s.Name + "; see the journal")
	}
	in := sink.PromotionIn{Settings: settings, SecretFile: s.SecretFile, From: e.Cfg.Promotion.From, SHA: sha, Now: e.now().UTC()}
	ctx, cancel := context.WithTimeout(ctx, PromotionTimeout)
	defer cancel()
	var out sink.PromotionOut
	if err := e.Plugins.Call(ctx, s.Plugin, sink.OpPromotion, in, &out); err != nil {
		e.Log.Error("promotion: the sink failed", "sink", s.Name, "plugin", s.Plugin, "err", err)
		return wait("sink " + s.Name + " failed; see the journal")
	}
	out.Reason = plugin.CleanReason(out.Reason)
	switch out.Verdict {
	case sink.PromoOK:
		if out.Since.IsZero() || out.Since.After(in.Now.Add(sink.PromoFuture)) {
			return bad("sink "+s.Name+" gave a success with no time, or one more than 5 minutes in the future", out.Alert)
		}
		out.Failure = time.Time{}
	case sink.PromoFailure:
		// The failure comes after the success S (rule 3): it removes
		// questions, so a half answer is a wait too.
		if out.Failure.IsZero() || out.Since.IsZero() || out.Failure.Before(out.Since) {
			return bad("sink "+s.Name+" gave a failure with no time, or one before the success", out.Alert)
		}
	case sink.PromoNoSuccess:
		out.Since, out.Failure = time.Time{}, time.Time{}
	case sink.PromoWait:
		out.Since, out.Failure = time.Time{}, time.Time{}
	default:
		return bad("sink "+s.Name+" gave an unknown verdict", out.Alert)
	}
	return out
}

// promoted runs the promotion rule for the tip, keeps what it found in
// the state for pullgate status, and says whether the tip may be asked.
// Without [promotion] every tip may be asked. No answer from the sink, or
// an answer that pullgate cannot read, is a wait (fail closed).
func (e *Env) promoted(ctx context.Context, st *state.State, tip string) bool {
	p := e.Cfg.Promotion
	if p == nil {
		return true
	}
	v := e.promoVerdict(ctx, tip)
	now := e.now()
	rec := &state.Promotion{SHA: tip, Since: v.Since}
	switch v.Verdict {
	case sink.PromoOK:
		if p.MinAge > 0 && now.Before(v.Since.Add(p.MinAge)) {
			rec.Status = state.PromoWaitAge
			break
		}
		rec.Status, rec.At = state.PromoPromoted, now
		if old := st.Promotion; old != nil && old.SHA == tip && old.Status == state.PromoPromoted && !old.At.IsZero() && !old.At.After(now) {
			rec.At = old.At // the first run that found it promoted
		}
	case sink.PromoFailure:
		rec.Status, rec.At = state.PromoWaitFailure, v.Failure
	case sink.PromoNoSuccess:
		rec.Status, rec.Since = state.PromoWaitSuccess, time.Time{}
	default:
		rec.Status, rec.Reason, rec.Since = state.PromoWaitSink, v.Reason, time.Time{}
	}
	st.Promotion = rec
	if rec.Status != state.PromoPromoted {
		e.Log.Info("waiting for promotion: nothing is asked", "sha", tip, "from", p.From, "sink", e.promoSink(), "promotion", e.promoText(rec))
		return false
	}
	e.Log.Info("promoted", "sha", tip, "from", p.From, "sink", e.promoSink(), "success_since", v.Since)
	return true
}

// promoRecheck checks rule 3 again for each question that can still be
// applied (DESIGN.md section 26): the open one, and the ones that a
// newer commit replaced, whose taps still count (section 9). A failure or
// an error in from after the success removes the question, not only
// closes it: a tap on it, also one written before, and an auto approval
// find no question and apply nothing. Its commit is marked, so it is not
// asked again. No answer from the sink changes nothing.
func (e *Env) promoRecheck(ctx context.Context, st *state.State) error {
	if e.Cfg.Promotion == nil {
		return nil
	}
	from := e.Cfg.Promotion.From
	var removed []state.Question
	for i := 0; i < len(st.Questions); {
		q := st.Questions[i]
		if q.Reapply || q.SHA == st.Applied {
			i++
			continue
		}
		v := e.promoVerdict(ctx, q.SHA)
		if v.Verdict != sink.PromoFailure {
			i++
			continue
		}
		e.Log.Warn("promotion: a failure in the environment after the success; the question is removed", "sha", q.SHA, "question", q.ID, "from", from, "failure", v.Failure)
		if q.Open {
			st.Promotion = &state.Promotion{SHA: q.SHA, Status: state.PromoWaitFailure, Since: v.Since, At: v.Failure}
		}
		st.Remove(i)
		// Marked, so the same commit is not asked again when the failure
		// is gone from the sink later: only a newer commit. --ask-again
		// removes the mark, and then the rule decides again.
		st.SetMark(q.SHA, state.MarkPromoFailed, e.now())
		removed = append(removed, q)
	}
	if len(removed) == 0 {
		return nil
	}
	if err := e.Dir.Save(st); err != nil {
		return err
	}
	for _, q := range removed {
		if q.Auto {
			continue // an auto approval of its code finds no question either
		}
		v := e.promoSeen[q.SHA]
		// After the save: the listener forgets the code only when root
		// has forgotten it too.
		e.edit(q.ID, "This question for "+code(q.SHA)+" is closed: "+from+" had a failure at "+promoTime(v.Failure)+", after the success of this commit there. A newer commit with a success in "+from+" is asked.")
	}
	return nil
}

func promoTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 MST") }

// promoSink is the name of the sink that answers the rule, for the log
// and the status: without [promotion] sink, a change of the [[sink]]
// blocks can change it.
func (e *Env) promoSink() string {
	if s := e.Cfg.PromotionSink(); s != nil {
		return s.Name
	}
	return "(none)"
}

// promoText is the promotion line of pullgate status and /status: fixed
// text and the cleaned reason of the sink, never an answer of its service.
func (e *Env) promoText(p *state.Promotion) string {
	from := e.Cfg.Promotion.From
	switch p.Status {
	case state.PromoWaitSuccess:
		return "waiting: no success of " + p.SHA + " in " + from + " yet"
	case state.PromoWaitAge:
		return "waiting: success of " + p.SHA + " in " + from + " since " + promoTime(p.Since) + "; asks after " + promoTime(p.Since.Add(e.Cfg.Promotion.MinAge))
	case state.PromoWaitFailure:
		return "waiting: " + from + " had a failure at " + promoTime(p.At) + " after the success of " + p.SHA
	case state.PromoWaitSink:
		// Only the status is stored, so the name is the one of the config now.
		return "waiting: no verdict from the sink " + e.promoSink() + " (" + p.Reason + ")"
	case state.PromoPromoted:
		return "promoted at " + promoTime(p.At) + ": " + p.SHA + ", success in " + from + " since " + promoTime(p.Since)
	}
	return "unknown"
}

// promoLine is the line of pullgate status, or "" without [promotion].
func (e *Env) promoLine(st *state.State) string {
	if e.Cfg.Promotion == nil {
		return ""
	}
	if st.Promotion == nil {
		return "not checked yet (from " + e.Cfg.Promotion.From + ")"
	}
	return e.promoText(st.Promotion)
}

// promoHead is the head line of the question for tip.
func (e *Env) promoHead(st *state.State, tip string) string {
	if e.Cfg.Promotion == nil || st.Promotion == nil || st.Promotion.SHA != tip || st.Promotion.Status != state.PromoPromoted {
		return ""
	}
	return "Promoted from " + e.Cfg.Promotion.From + ": success since " + promoTime(st.Promotion.Since) + "."
}

// promoRefusedFile keeps the time of the last "token refused" notice of
// the promotion rule, so the owner gets at most one a day.
const promoRefusedFile = "promotion-refused"

// promoRefused logs the alert of the promotion sink (like a refused
// token), and sends it as a notice, both at most once a day.
func (e *Env) promoRefused(text string) {
	if !e.onceADay(promoRefusedFile, text) {
		return
	}
	e.Log.Error(text)
	e.notice("⚠ " + message.Reason(text) + ".")
}

// onceADay is true when the notice about reason, whose last time is in
// file, may be sent now. The time is written before the notice, so a
// crash never repeats it the same day.
func (e *Env) onceADay(file, reason string) bool {
	now := e.now()
	if last, err := e.Dir.ReadTime(file); err == nil && !last.After(now) && now.Sub(last) < 24*time.Hour {
		return false
	}
	if err := e.Dir.WriteTime(file, now); err != nil {
		e.Log.Error("save the time of a notice; the notice waits", "file", file, "err", err, "reason", reason)
		return false
	}
	return true
}
