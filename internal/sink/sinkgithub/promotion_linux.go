//go:build linux

package sinkgithub

import (
	"context"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/sink/sinkgithub/promo"
)

var _ sink.Promoter = (*Impl)(nil)

// Promotion answers the promotion rule (DESIGN.md section 26): has the
// SHA had success in the environment From of the repository of the
// settings, and nothing failed there since. It reads GitHub with the
// sink's token, as the sink's user; it gets only the SHA, never the
// commit. Every problem is a wait.
func (i *Impl) Promotion(ctx context.Context, in sink.PromotionIn) sink.PromotionOut {
	wait := func(reason string) sink.PromotionOut {
		return sink.PromotionOut{Verdict: sink.PromoWait, Reason: plugin.CleanReason(reason)}
	}
	if !config.ValidName(in.From) || !shaRE.MatchString(in.SHA) || in.Now.IsZero() {
		return wait("bad request: from, sha or now")
	}
	c, err := i.client(in.Settings, in.SecretFile)
	if err != nil {
		return wait(err.Error())
	}
	if in.From == c.S.Environment {
		return wait("from is the environment of this sink")
	}
	h := i.HTTP
	if h == nil {
		h = promo.NewHTTPClient(nil)
	}
	pc := &promo.Client{API: c.S.API(), Repository: c.S.Repository, Environment: c.S.Environment, Token: c.Token, HTTP: h}
	v := pc.Promotion(ctx, in.From, in.SHA, in.Now)
	out := sink.PromotionOut{Since: v.Since, Failure: v.Failure, Reason: plugin.CleanReason(v.Reason)}
	switch v.Kind {
	case promo.PromoOK:
		out.Verdict = sink.PromoOK
	case promo.PromoNoSuccess:
		out.Verdict = sink.PromoNoSuccess
	case promo.PromoFailure:
		out.Verdict = sink.PromoFailure
	default:
		out.Verdict = sink.PromoWait
	}
	if v.Refused {
		out.Alert = promo.RefusedText(c.S.Repository)
	}
	return out
}
