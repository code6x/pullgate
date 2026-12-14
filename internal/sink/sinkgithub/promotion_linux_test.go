package sinkgithub

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/sink/sinkgithub/fakegh"
)

// The promotion operation (DESIGN.md section 26, code6x/pullgate#131):
// the rule of sinkgithub/promo, read with the sink's own token. Every
// problem is a wait.
func TestPromotion(t *testing.T) {
	srv := fakegh.New(t)
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	sha := strings.Repeat("a", 40)
	id := srv.AddRemote("test-host", sha, "deploy", now.Add(-2*time.Hour))
	srv.AddRemoteStatus(id, "success", now.Add(-time.Hour))
	tf := tokenFile(t)
	settings := settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL})
	in := sink.PromotionIn{Settings: settings, SecretFile: tf, From: "test-host", SHA: sha, Now: now}
	ctx := context.Background()
	if o := (&Impl{}).Promotion(ctx, in); o.Verdict != sink.PromoOK || !o.Since.Equal(now.Add(-time.Hour)) || o.Alert != "" {
		t.Fatalf("ok: %+v", o)
	}
	other := in
	other.SHA = strings.Repeat("b", 40)
	if o := (&Impl{}).Promotion(ctx, other); o.Verdict != sink.PromoNoSuccess {
		t.Fatalf("no success: %+v", o)
	}
	for _, c := range srv.All() {
		if c.Method != "GET" || c.Auth != "Bearer "+testToken {
			t.Fatalf("promotion must only GET, with the sink's token: %+v", c)
		}
	}
	srv.AddRemoteStatus(id, "failure", now.Add(-time.Minute))
	if o := (&Impl{}).Promotion(ctx, in); o.Verdict != sink.PromoFailure || o.Failure.IsZero() {
		t.Fatalf("failure: %+v", o)
	}

	deny := map[string]func(*sinkPromotionIn){
		"bad from":        func(p *sinkPromotionIn) { p.From = "Test Host" },
		"from is own env": func(p *sinkPromotionIn) { p.From = "example-host" },
		"short sha":       func(p *sinkPromotionIn) { p.SHA = "abc" },
		"no now":          func(p *sinkPromotionIn) { p.Now = time.Time{} },
		"no secret file":  func(p *sinkPromotionIn) { p.SecretFile = tf + ".missing" },
		"bad settings":    func(p *sinkPromotionIn) { p.Settings = json.RawMessage(`{"repository": "x"}`) },
	}
	for name, change := range deny {
		p := in
		change(&p)
		if o := (&Impl{}).Promotion(ctx, p); o.Verdict != sink.PromoWait || o.Reason == "" {
			t.Errorf("%s: %+v", name, o)
		}
	}

	srv.Answer = func(fakegh.Call) (int, string) { return 401, `{"message": "GITHUB-SAYS"}` }
	o := (&Impl{}).Promotion(ctx, in)
	if o.Verdict != sink.PromoWait || !strings.Contains(o.Alert, "owner/config-repo") || strings.Contains(o.Alert+o.Reason, testToken) || strings.Contains(o.Alert+o.Reason, "GITHUB-SAYS") {
		t.Fatalf("refused: %+v", o)
	}
	srv.Answer = func(fakegh.Call) (int, string) { return 503, "" }
	if o := (&Impl{}).Promotion(ctx, in); o.Verdict != sink.PromoWait || o.Alert != "" {
		t.Fatalf("down: %+v", o)
	}
}

type sinkPromotionIn = sink.PromotionIn

// promotion goes through Serve as one JSON request and one JSON answer.
func TestPromotionServe(t *testing.T) {
	srv := fakegh.New(t)
	in := sink.PromotionIn{Settings: settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL}),
		SecretFile: tokenFile(t), From: "test-host", SHA: strings.Repeat("a", 40), Now: time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)}
	data, _ := json.Marshal(in)
	req, _ := json.Marshal(plugin.Request{Contract: sink.Type, ContractVersion: sink.ContractVersion, Op: sink.OpPromotion, PluginID: ID, Data: data})
	var stdout, stderr bytes.Buffer
	if code := sink.Serve(context.Background(), &Impl{}, sink.OpPromotion, bytes.NewReader(req), &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	var out sink.PromotionOut
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || out.Verdict != sink.PromoNoSuccess {
		t.Fatalf("%s %v", stdout.String(), err)
	}
	if d := (&Impl{}).Describe(); !strings.Contains(strings.Join(d.Operations, " "), sink.OpPromotion) || !strings.Contains(strings.Join(d.Can, " "), sink.CanPromotion) {
		t.Fatalf("%+v", d)
	}
}
