package gate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/code6x/pullgate/internal/ghpromo"
	"github.com/code6x/pullgate/internal/state"
)

// Promoting is the result of a run whose tip waits for promotion
// (DESIGN.md section 26).
const Promoting Result = "waiting-for-promotion"

// promoVerdict runs the promotion rule for sha once per process: a run
// that checks the open question and the tip asks GitHub only once.
func (e *Env) promoVerdict(ctx context.Context, sha string) ghpromo.Verdict {
	if v, ok := e.promoSeen[sha]; ok {
		return v
	}
	h := e.GitHubHTTP
	if h == nil {
		h = ghpromo.NewHTTPClient(nil)
	}
	g := e.Cfg.GitHub
	// The token is read for each check, as root, and only here: the posts
	// of section 22 are sink-github's. A bad token file is a wait (fail
	// closed), not a stop of the instance.
	tok, err := e.Cfg.ReadGitHubToken(e.UID)
	var v ghpromo.Verdict
	if err != nil {
		e.Log.Error("promotion: the GitHub token cannot be read", "err", err)
		v = ghpromo.Verdict{Kind: ghpromo.PromoWait, Reason: "the token file of [github] cannot be read; see the journal"}
	} else {
		c := &ghpromo.Client{API: g.API(), Repository: g.Repository, Environment: g.Environment, Token: tok, HTTP: h}
		v = c.Promotion(ctx, e.Cfg.Promotion.From, sha, e.now())
	}
	if v.Refused {
		e.promoRefused(ghpromo.RefusedText(e.Cfg.Name, g.Repository))
	}
	if e.promoSeen == nil {
		e.promoSeen = map[string]ghpromo.Verdict{}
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
	case ghpromo.PromoOK:
		if p.MinAge > 0 && now.Before(v.Since.Add(p.MinAge)) {
			rec.Status = state.PromoWaitAge
			break
		}
		rec.Status, rec.At = state.PromoPromoted, now
		if old := st.Promotion; old != nil && old.SHA == tip && old.Status == state.PromoPromoted && !old.At.IsZero() && !old.At.After(now) {
			rec.At = old.At // the first run that found it promoted
		}
	case ghpromo.PromoFailure:
		rec.Status, rec.At = state.PromoWaitFailure, v.Failure
	case ghpromo.PromoNoSuccess:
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

// promoRecheck checks rule 3 again for each question that can still be
// applied (DESIGN.md section 26): the open one, and the ones that a
// newer commit replaced, whose taps still count (section 9). A failure or
// an error in from after the success removes the question, not only
// closes it: a tap on it, also one written before, and an auto approval
// find no question and apply nothing. Its commit is marked, so it is not
// asked again. GitHub not reachable changes nothing.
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
		if v.Kind != ghpromo.PromoFailure {
			i++
			continue
		}
		e.Log.Warn("promotion: a failure in the environment after the success; the question is removed", "sha", q.SHA, "question", q.ID, "from", from, "failure", v.Failure)
		if q.Open {
			st.Promotion = &state.Promotion{SHA: q.SHA, Status: state.PromoWaitFailure, Since: v.Since, At: v.Failure}
		}
		st.Remove(i)
		// Marked, so the same commit is not asked again when the failure
		// is gone from GitHub later: only a newer commit. --ask-again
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

// promoRefusedFile keeps the time of the last "token refused" notice of
// the promotion rule, so the owner gets at most one a day.
const promoRefusedFile = "promotion-refused"

// promoRefused logs that GitHub refused the token of [github], and sends
// it as a notice at most once a day. The time is written before the
// notice, so a crash never repeats it the same day.
func (e *Env) promoRefused(text string) {
	e.Log.Error(text)
	p := filepath.Join(e.Dir.Path, promoRefusedFile)
	now := e.now()
	if b, err := os.ReadFile(p); err == nil { //nolint:gosec // root's own file in the state directory, which only root can write
		if last, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(b))); err == nil && !last.After(now) && now.Sub(last) < 24*time.Hour {
			return
		}
	}
	if err := os.WriteFile(p, []byte(now.UTC().Format(time.RFC3339Nano)+"\n"), 0o600); err != nil {
		e.Log.Error("save the time of the token-refused notice; the notice waits", "err", err)
		return
	}
	e.notice("⚠ " + text + ".")
}
