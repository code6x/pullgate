package ghdeploy

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/ghdeploy/fakegh"
)

const (
	promoSHA   = "1111111111111111111111111111111111111111"
	promoOther = "2222222222222222222222222222222222222222"
	promoToken = "github_pat_TESTpromotion"
)

type promoFix struct {
	t   *testing.T
	srv *fakegh.Server
	now time.Time
}

func newPromo(t *testing.T) *promoFix {
	return &promoFix{t: t, srv: fakegh.New(t), now: time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)}
}

func (f *promoFix) client() *Client {
	return &Client{API: f.srv.URL, Repository: "owner/config-repo", Environment: "example-host", Token: promoToken, HTTP: NewHTTPClient(nil)}
}

func (f *promoFix) check() Verdict {
	f.t.Helper()
	v := f.client().Promotion(context.Background(), "test-host", promoSHA, f.now)
	for _, c := range f.srv.All() {
		if c.Method != http.MethodGet || c.Auth != "Bearer "+promoToken || !strings.HasPrefix(c.Path, "/repos/owner/config-repo/deployments") {
			f.t.Fatalf("a call that the rule must not make: %+v", c)
		}
	}
	if strings.Contains(v.Reason, promoToken) {
		f.t.Fatal("the reason must never hold the token")
	}
	return v
}

// dep adds a deployment of test-host with its statuses, each at the
// given age before now.
func (f *promoFix) dep(sha, task string, age time.Duration, statuses ...any) int64 {
	id := f.srv.AddRemote("test-host", sha, task, f.now.Add(-age))
	for i := 0; i+1 < len(statuses); i += 2 {
		f.srv.AddRemoteStatus(id, statuses[i].(string), f.now.Add(-statuses[i+1].(time.Duration)))
	}
	return id
}

func TestPromotionRule(t *testing.T) {
	h := time.Hour
	cases := []struct {
		name  string
		setup func(f *promoFix)
		kind  string
		since time.Duration // the age of S
	}{
		{"no deployment", func(*promoFix) {}, PromoNoSuccess, 0},
		{"a deployment with no success", func(f *promoFix) { f.dep(promoSHA, "deploy", 2*h, "in_progress", 2*h) }, PromoNoSuccess, 0},
		{"a failed deployment", func(f *promoFix) { f.dep(promoSHA, "deploy", 2*h, "in_progress", 2*h, "failure", h) }, PromoNoSuccess, 0},
		{"a success", func(f *promoFix) { f.dep(promoSHA, "deploy", 2*h, "in_progress", 2*h, "success", h) }, PromoOK, h},
		{"the first success counts", func(f *promoFix) {
			f.dep(promoSHA, "deploy", 5*h, "in_progress", 5*h, "success", 4*h)
			f.dep(promoSHA, "deploy", 2*h, "in_progress", 2*h, "success", h)
		}, PromoOK, 4 * h},
		{"a success of another commit", func(f *promoFix) { f.dep(promoOther, "deploy", 2*h, "success", h) }, PromoNoSuccess, 0},
		{"a success of another task", func(f *promoFix) { f.dep(promoSHA, "deploy:migrate", 2*h, "success", h) }, PromoNoSuccess, 0},
		{"a success in another environment", func(f *promoFix) {
			id := f.srv.AddRemote("other-host", promoSHA, "deploy", f.now.Add(-2*h))
			f.srv.AddRemoteStatus(id, "success", f.now.Add(-h))
		}, PromoNoSuccess, 0},
		{"a success in the future", func(f *promoFix) { f.dep(promoSHA, "deploy", 0, "success", -10*time.Minute) }, PromoNoSuccess, 0},
		{"a success a little in the future", func(f *promoFix) { f.dep(promoSHA, "deploy", 0, "success", -3*time.Minute) }, PromoOK, -3 * time.Minute},
		{"a failure after S, same commit", func(f *promoFix) { f.dep(promoSHA, "deploy", 2*h, "success", h, "failure", 30*time.Minute) }, PromoFailure, h},
		{"an error after S, another commit", func(f *promoFix) {
			f.dep(promoSHA, "deploy", 3*h, "success", 2*h)
			f.dep(promoOther, "deploy", h, "in_progress", h, "error", 30*time.Minute)
		}, PromoFailure, 2 * h},
		{"a failure of another task after S", func(f *promoFix) {
			f.dep(promoSHA, "deploy", 3*h, "success", 2*h)
			f.dep(promoOther, "deploy:check", h, "failure", 30*time.Minute)
		}, PromoFailure, 2 * h},
		{"a failure in the future", func(f *promoFix) { f.dep(promoSHA, "deploy", 2*h, "success", h, "failure", -h) }, PromoFailure, h},
		{"a failure before S", func(f *promoFix) {
			f.dep(promoOther, "deploy", 5*h, "failure", 4*h)
			f.dep(promoSHA, "deploy", 3*h, "success", 2*h)
		}, PromoOK, 2 * h},
		{"inactive after S", func(f *promoFix) {
			f.dep(promoSHA, "deploy", 3*h, "success", 2*h, "inactive", h)
			f.dep(promoOther, "deploy", h, "success", 30*time.Minute)
		}, PromoOK, 2 * h},
		{"a failure in another environment", func(f *promoFix) {
			f.dep(promoSHA, "deploy", 3*h, "success", 2*h)
			id := f.srv.AddRemote("other-host", promoOther, "deploy", f.now.Add(-h))
			f.srv.AddRemoteStatus(id, "failure", f.now.Add(-30*time.Minute))
		}, PromoOK, 2 * h},
		{"a failure on page 3 of the environment", func(f *promoFix) {
			f.dep(promoOther, "deploy", 10*h, "failure", 30*time.Minute)
			f.dep(promoSHA, "deploy", 9*h, "success", 8*h)
			for i := range 45 {
				f.dep(promoOther, "deploy", time.Duration(i)*time.Minute, "success", time.Duration(0))
			}
		}, PromoFailure, 8 * h},
		{"a success on page 2 of the statuses", func(f *promoFix) {
			s := []any{"success", 30 * h}
			for range 30 {
				s = append(s, "in_progress", 20*h)
			}
			f.dep(promoSHA, "deploy", 40*h, s...)
		}, PromoOK, 30 * h},
		{"a success on page 2 of the deployments of the commit", func(f *promoFix) {
			f.dep(promoSHA, "deploy", 50*h, "success", 49*h)
			for i := range 25 {
				f.dep(promoSHA, "deploy", time.Duration(i)*time.Minute, "in_progress", time.Duration(0))
			}
		}, PromoOK, 49 * h},
		{"a failure of a deployment made more than 24 hours before S is not read", func(f *promoFix) {
			f.dep(promoOther, "deploy", 30*h, "failure", time.Minute)
			f.dep(promoSHA, "deploy", 3*h, "success", 2*h)
		}, PromoOK, 2 * h},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newPromo(t)
			c.setup(f)
			v := f.check()
			if v.Kind != c.kind {
				t.Fatalf("kind %s (%s), want %s", v.Kind, v.Reason, c.kind)
			}
			if c.kind != PromoNoSuccess && !v.Since.Equal(f.now.Add(-c.since)) {
				t.Fatalf("since %s, want %s", v.Since, f.now.Add(-c.since))
			}
			if c.kind == PromoFailure && !v.Failure.After(v.Since) {
				t.Fatalf("failure %s must be after %s", v.Failure, v.Since)
			}
		})
	}
}

func TestPromotionCalls(t *testing.T) {
	f := newPromo(t)
	f.dep(promoSHA, "deploy", 2*time.Hour, "success", time.Hour)
	if v := f.check(); v.Kind != PromoOK {
		t.Fatalf("%+v", v)
	}
	g := f.srv.Gets()
	if len(g) != 3 {
		t.Fatalf("want 3 calls, got %d: %+v", len(g), g)
	}
	for _, w := range []string{"sha=" + promoSHA, "environment=test-host", "task=deploy", "per_page=20", "page=1"} {
		if !strings.Contains(g[0].Path, w) {
			t.Fatalf("the first call must have %s: %s", w, g[0].Path)
		}
	}
	if !strings.HasSuffix(strings.SplitN(g[1].Path, "?", 2)[0], "/statuses") {
		t.Fatalf("the second call reads the statuses: %s", g[1].Path)
	}
	if strings.Contains(g[2].Path, "sha=") || !strings.Contains(g[2].Path, "environment=test-host") {
		t.Fatalf("the third call lists the environment: %s", g[2].Path)
	}
	if v := f.client().Promotion(context.Background(), "test-host", "abc", f.now); v.Kind != PromoWait {
		t.Fatalf("a short SHA must wait: %+v", v)
	}
}

// Every answer that pullgate cannot use makes the tip wait (fail closed).
func TestPromotionWaits(t *testing.T) {
	big := "[" + strings.Repeat(`{"id": 1, "sha": "`+promoSHA+`", "task": "deploy", "environment": "test-host", "created_at": "2026-11-11T10:00:00Z", "pad": "`+strings.Repeat("x", 1000)+`"},`, 70) + `{}]`
	cases := []struct {
		name, body, reason string
		code               int
		refused            bool
	}{
		{"503", "", "HTTP 503: an error of GitHub", 503, false},
		{"500", "token " + promoToken, "HTTP 500", 500, false},
		{"429", "", "HTTP 429: the rate limit", 429, false},
		{"403 rate limit", `{"message": "API rate limit exceeded"}`, "HTTP 403: the rate limit", 403, false},
		{"401", "", "HTTP 401: the token is refused", 401, true},
		{"403", `{"message": "Resource not accessible"}`, "HTTP 403: the token is refused", 403, true},
		{"404", "", "HTTP 404: the token is refused", 404, true},
		{"redirect", "", "HTTP 301: a redirect", 301, false},
		{"bad JSON", "{not json", "cannot read", 200, false},
		{"an object", `{"id": 1}`, "cannot read", 200, false},
		{"a bad SHA", `[{"id": 1, "sha": "main", "task": "deploy", "environment": "test-host", "created_at": "2026-11-11T10:00:00Z"}]`, "a deployment that pullgate cannot read", 200, false},
		{"no id", `[{"sha": "` + promoSHA + `", "task": "deploy", "environment": "test-host", "created_at": "2026-11-11T10:00:00Z"}]`, "a deployment that pullgate cannot read", 200, false},
		{"a bad time", `[{"id": 1, "sha": "` + promoSHA + `", "task": "deploy", "environment": "test-host", "created_at": "yesterday"}]`, "cannot read", 200, false},
		{"too large", big, "larger than 64 KiB", 200, false},
		{"418", "", "HTTP 418", 418, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newPromo(t)
			f.dep(promoSHA, "deploy", 2*time.Hour, "success", time.Hour)
			f.srv.Answer = func(fakegh.Call) (int, string) { return c.code, c.body }
			v := f.check()
			if v.Kind != PromoWait || !strings.Contains(v.Reason, c.reason) || v.Refused != c.refused {
				t.Fatalf("%+v, want wait with %q, refused %v", v, c.reason, c.refused)
			}
			if strings.Contains(v.Reason, "rate limit exceeded") || strings.Contains(v.Reason, "not accessible") {
				t.Fatalf("GitHub's text must never be shown: %q", v.Reason)
			}
		})
	}
	t.Run("an error on the statuses", func(t *testing.T) {
		f := newPromo(t)
		f.dep(promoSHA, "deploy", 2*time.Hour, "success", time.Hour)
		f.srv.Answer = func(c fakegh.Call) (int, string) {
			if strings.Contains(c.Path, "/statuses") {
				return 502, ""
			}
			return 0, ""
		}
		if v := f.check(); v.Kind != PromoWait {
			t.Fatalf("%+v", v)
		}
	})
	t.Run("an error on the list of the environment", func(t *testing.T) {
		f := newPromo(t)
		f.dep(promoSHA, "deploy", 2*time.Hour, "success", time.Hour)
		f.srv.Answer = func(c fakegh.Call) (int, string) {
			if !strings.Contains(c.Path, "sha=") && !strings.Contains(c.Path, "/statuses") {
				return 503, ""
			}
			return 0, ""
		}
		if v := f.check(); v.Kind != PromoWait {
			t.Fatalf("a success with an unknown rule 3 must wait: %+v", v)
		}
	})
	t.Run("too many deployments of the commit", func(t *testing.T) {
		f := newPromo(t)
		for i := range 101 {
			f.dep(promoSHA, "deploy", time.Duration(i)*time.Minute, "in_progress", time.Duration(0))
		}
		if v := f.check(); v.Kind != PromoWait || !strings.Contains(v.Reason, "more deployments than pullgate reads") {
			t.Fatalf("%+v", v)
		}
	})
	t.Run("a timeout", func(t *testing.T) {
		f := newPromo(t)
		f.srv.Hang(t)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		if v := f.client().Promotion(ctx, "test-host", promoSHA, f.now); v.Kind != PromoWait || !strings.Contains(v.Reason, "no answer") {
			t.Fatalf("%+v", v)
		}
	})
}
