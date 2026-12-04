package gate

import (
	"context"
	"time"

	"github.com/code6x/pullgate/internal/ghdeploy"
	"github.com/code6x/pullgate/internal/state"
)

// Promoting is the result of a run whose tip waits for promotion
// (DESIGN.md section 26).
const Promoting Result = "waiting-for-promotion"

// promoVerdict runs the promotion rule for sha once per process: a run
// that checks the open question and the tip asks GitHub only once.
func (e *Env) promoVerdict(ctx context.Context, sha string) ghdeploy.Verdict {
	if v, ok := e.promoSeen[sha]; ok {
		return v
	}
	h := e.GitHubHTTP
	if h == nil {
		h = ghdeploy.NewHTTPClient(nil)
	}
	g := e.Cfg.GitHub
	c := &ghdeploy.Client{API: g.API(), Repository: g.Repository, Environment: g.Environment, Token: e.ghToken, HTTP: h}
	v := c.Promotion(ctx, e.Cfg.Promotion.From, sha, e.now())
	if v.Refused {
		if e.ghOn() {
			ghdeploy.NoteRefused(e.gh.q, e.now(), e.Log, e.Cfg.Name, g.Repository, func(text string) { e.notice("⚠ " + text + ".") })
		} else {
			e.Log.Error(ghdeploy.RefusedText(e.Cfg.Name, g.Repository))
		}
	}
	if e.promoSeen == nil {
		e.promoSeen = map[string]ghdeploy.Verdict{}
	}
	e.promoSeen[sha] = v
	return v
}

// promoted runs the promotion rule for the tip, keeps what it found in
// the state for pullgate status, and says whether the tip may be asked.
// Without [promotion] every tip may be asked. GitHub not reachable, or
// an answer that pullgate cannot read, is a wait (fail closed).
func (e *Env) promoted(ctx context.Context, st *state.State, tip string) bool {
	p := e.Cfg.Promotion
	if p == nil {
		return true
	}
	v := e.promoVerdict(ctx, tip)
	now := e.now()
	rec := &state.Promotion{SHA: tip, Since: v.Since}
	switch v.Kind {
	case ghdeploy.PromoOK:
		if p.MinAge > 0 && now.Before(v.Since.Add(p.MinAge)) {
			rec.Status = state.PromoWaitAge
			break
		}
		rec.Status, rec.At = state.PromoPromoted, now
		if old := st.Promotion; old != nil && old.SHA == tip && old.Status == state.PromoPromoted && !old.At.IsZero() && !old.At.After(now) {
			rec.At = old.At // the first run that found it promoted
		}
	case ghdeploy.PromoFailure:
		rec.Status, rec.At = state.PromoWaitFailure, v.Failure
	case ghdeploy.PromoNoSuccess:
		rec.Status, rec.Since = state.PromoWaitSuccess, time.Time{}
	default:
		rec.Status, rec.Reason, rec.Since = state.PromoWaitGitHub, v.Reason, time.Time{}
	}
	st.Promotion = rec
	if rec.Status != state.PromoPromoted {
		e.Log.Info("waiting for promotion: nothing is asked", "sha", tip, "from", p.From, "promotion", e.promoText(rec))
		return false
	}
	e.Log.Info("promoted", "sha", tip, "from", p.From, "success_since", v.Since)
	return true
}

// promoRecheck checks rule 3 again for the open question (DESIGN.md
// section 26): a failure or an error in from after the success closes
// it, and its commit waits again. The question is removed, not only
// closed: a tap on it, also one written before, finds no question and
// applies nothing. GitHub not reachable changes nothing.
func (e *Env) promoRecheck(ctx context.Context, st *state.State) error {
	open := st.Open()
	if e.Cfg.Promotion == nil || open == nil || open.Reapply || open.SHA == st.Applied {
		return nil
	}
	v := e.promoVerdict(ctx, open.SHA)
	if v.Kind != ghdeploy.PromoFailure {
		return nil
	}
	from := e.Cfg.Promotion.From
	e.Log.Warn("promotion: a failure in the environment after the success; the question is closed", "sha", open.SHA, "from", from, "failure", v.Failure)
	st.Promotion = &state.Promotion{SHA: open.SHA, Status: state.PromoWaitFailure, Since: v.Since, At: v.Failure}
	q := forgetOpen(st, open.SHA)
	// Marked, so the same commit is not asked again when the failure is
	// gone from GitHub later: only a newer commit. --ask-again removes
	// the mark, and then the rule decides again.
	st.SetMark(q.SHA, state.MarkPromoFailed, e.now())
	if err := e.Dir.Save(st); err != nil {
		return err
	}
	if !q.Auto {
		// An auto approval of its code finds no question either.
		// After the save: the listener forgets the code only when root
		// has forgotten it too.
		e.edit(q.ID, "This question for "+code(q.SHA)+" is closed: "+from+" had a failure at "+promoTime(v.Failure)+", after the success of this commit there. A newer commit with a success in "+from+" is asked.")
	}
	return nil
}

func promoTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 MST") }

// promoText is the promotion line of pullgate status and /status: fixed
// text only, never GitHub's answer.
func (e *Env) promoText(p *state.Promotion) string {
	from := e.Cfg.Promotion.From
	switch p.Status {
	case state.PromoWaitSuccess:
		return "waiting: no success of " + p.SHA + " in " + from + " yet"
	case state.PromoWaitAge:
		return "waiting: success of " + p.SHA + " in " + from + " since " + promoTime(p.Since) + "; asks after " + promoTime(p.Since.Add(e.Cfg.Promotion.MinAge))
	case state.PromoWaitFailure:
		return "waiting: " + from + " had a failure at " + promoTime(p.At) + " after the success of " + p.SHA
	case state.PromoWaitGitHub:
		return "waiting: GitHub not reachable (" + p.Reason + ")"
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
