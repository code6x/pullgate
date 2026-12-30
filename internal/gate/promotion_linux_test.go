package gate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/sink/sinkgithub"
	"github.com/code6x/pullgate/internal/sink/sinkgithub/fakegh"
	"github.com/code6x/pullgate/internal/sink/sinkgithub/promo"
	"github.com/code6x/pullgate/internal/sink/sinkhttp"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// newPromo is a fixture with [github] and [promotion] from = "test-host".
func newPromo(t *testing.T, top, more string) *ghFix {
	t.Helper()
	return newGH(t, top, "\n[promotion]\nfrom = \"test-host\"\n"+more)
}

// promote posts a success of sha in test-host, ago before now.
func (f *ghFix) promote(sha string, ago time.Duration) int64 {
	id := f.srv.AddRemote("test-host", sha, "deploy", f.now.Add(-ago-time.Minute))
	f.srv.AddRemoteStatus(id, "in_progress", f.now.Add(-ago-time.Minute))
	f.srv.AddRemoteStatus(id, "success", f.now.Add(-ago))
	return id
}

func (f *ghFix) status() string {
	f.t.Helper()
	var w strings.Builder
	if err := f.env.Status(&w, StatusFlags{}); err != nil {
		f.t.Fatal(err)
	}
	return w.String()
}

// waits checks that a run waits for promotion and does nothing else: no
// check, no summary, no message.
func (f *ghFix) waits() {
	f.t.Helper()
	_ = os.Remove(filepath.Join(f.ctrl, "check-count"))
	_ = os.Remove(filepath.Join(f.ctrl, "summary-uid"))
	if r := f.run(); r != Promoting {
		f.t.Fatalf("run: %s, want %s", r, Promoting)
	}
	if f.read("check-count") != "" || f.read("summary-uid") != "" {
		f.t.Fatal("check and summary must not run while the tip waits for promotion")
	}
	if out := f.outbox(); len(out) != 0 {
		f.t.Fatalf("nothing is sent while the tip waits: %+v", out)
	}
}

func TestPromotionAsksAfterTheSuccess(t *testing.T) {
	f := newPromo(t, "", "")
	a := f.commit("one", "one", nil)
	f.waits()
	if !strings.Contains(f.status(), "promotion:   waiting: no success of "+a+" in test-host yet") {
		t.Fatalf("status:\n%s", f.status())
	}
	if !strings.Contains(f.log.String(), "waiting for promotion") {
		t.Fatalf("log:\n%s", f.log.String())
	}
	// A deployment that has not ended yet is no success.
	id := f.srv.AddRemote("test-host", a, "deploy", f.now.Add(-time.Minute))
	f.srv.AddRemoteStatus(id, "in_progress", f.now.Add(-time.Minute))
	f.waits()
	// With the default min_age of 0, the next run after the success asks.
	f.srv.AddRemoteStatus(id, "success", f.now.Add(-time.Second))
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	if f.read("check-count") == "" || f.read("summary-uid") == "" {
		t.Fatal("check and summary run for a promoted tip")
	}
	q := f.ask()
	if !strings.Contains(q.Text, "Promoted from test-host: success since 2026-11-11 11:59 UTC.\nApply this commit?") {
		t.Fatalf("the question head:\n%s", q.Text)
	}
	if s := f.status(); !strings.Contains(s, "promotion:   promoted at 2026-11-11 12:00 UTC: "+a+", success in test-host since 2026-11-11 11:59 UTC") {
		t.Fatalf("status:\n%s", s)
	}
	// apply makes no promotion call: the fake GitHub sees only its posts.
	f.srv.Reset()
	f.tap(q.Code, "apply")
	if r := f.apply(); r != Applied {
		t.Fatalf("apply: %s", r)
	}
	if g := f.srv.Gets(); len(g) != 0 {
		t.Fatalf("apply must make no GET: %+v", g)
	}
	f.want(create(a), started(a), post("success", a, sinkgithub.DescApplied))
	for _, c := range f.srv.All() {
		if c.Auth != "Bearer "+f.token {
			t.Fatalf("%+v", c)
		}
	}
	if strings.Contains(f.log.String(), f.token) {
		t.Fatal("the token must never be logged")
	}
}

func TestPromotionMinAge(t *testing.T) {
	f := newPromo(t, "", "min_age = \"2h\"\n")
	a := f.commit("one", "one", nil)
	f.promote(a, time.Hour)
	f.waits()
	if s := f.status(); !strings.Contains(s, "promotion:   waiting: success of "+a+" in test-host since 2026-11-11 11:00 UTC; asks after 2026-11-11 13:00 UTC") {
		t.Fatalf("status:\n%s", s)
	}
	f.now = f.now.Add(59 * time.Minute)
	f.load()
	f.waits()
	f.now = f.now.Add(time.Minute)
	f.load()
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	if q := f.ask(); !strings.Contains(q.Text, "Promoted from test-host: success since 2026-11-11 11:00 UTC.") {
		t.Fatal(q.Text)
	}
}

// A success that GitHub dates more than 5 minutes in the future does not
// count; the rule tests of sinkgithub/promo have the other cases.
func TestPromotionFutureSuccess(t *testing.T) {
	f := newPromo(t, "", "")
	a := f.commit("one", "one", nil)
	f.promote(a, -10*time.Minute)
	f.waits()
}

func TestPromotionWaitsForGitHub(t *testing.T) {
	for _, c := range []struct {
		name, body, line string
		code             int
	}{
		{"down", "", "no verdict from the sink github (HTTP 503: an error of GitHub)", 503},
		{"rate limit", "", "no verdict from the sink github (HTTP 429: the rate limit of GitHub)", 429},
		{"redirect", "", "no verdict from the sink github (HTTP 301: a redirect", 301},
		{"a bad answer", `{"message": "<b>x</b>"}`, "no verdict from the sink github (HTTP 200: an answer that pullgate cannot read)", 200},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newPromo(t, "", "")
			a := f.commit("one", "one", nil)
			f.promote(a, time.Hour)
			f.srv.Answer = func(fakegh.Call) (int, string) { return c.code, c.body }
			f.waits()
			if s := f.status(); !strings.Contains(s, "promotion:   waiting: "+c.line) || strings.Contains(s, "<b>") {
				t.Fatalf("status:\n%s", s)
			}
			f.up()
			if r := f.run(); r != Sent {
				t.Fatalf("run when GitHub is back: %s", r)
			}
		})
	}
	t.Run("a timeout", func(t *testing.T) {
		f := newPromo(t, "", "")
		f.commit("one", "one", nil)
		f.srv.Hang(t)
		f.waits()
		if s := f.status(); !strings.Contains(s, "no verdict from the sink github (no answer from GitHub") {
			t.Fatalf("status:\n%s", s)
		}
	})
}

func TestPromotionRefusedTokenNoticeOnceADay(t *testing.T) {
	f := newPromo(t, "", "")
	a := f.commit("one", "one", nil)
	f.promote(a, time.Hour)
	f.srv.Answer = func(fakegh.Call) (int, string) { return 401, "" }
	if r := f.run(); r != Promoting {
		t.Fatalf("run: %s", r)
	}
	out := f.outbox()
	if len(out) != 1 || !strings.Contains(out[0].Text, promo.RefusedText("owner/config-repo")) || strings.Contains(out[0].Text, f.token) {
		t.Fatalf("one token-refused notice: %+v", out)
	}
	f.now = f.now.Add(time.Hour)
	f.load()
	f.waits()
	f.now = f.now.Add(24 * time.Hour)
	f.load()
	if f.run(); len(f.outbox()) != 1 {
		t.Fatal("the notice comes again after a day")
	}
	if strings.Contains(f.log.String(), f.token) {
		t.Fatal("the token must never be logged")
	}
}

func TestPromotionFailureClosesTheOpenQuestion(t *testing.T) {
	f := newPromo(t, "", "")
	a := f.commit("one", "one", nil)
	id := f.promote(a, time.Hour)
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	q := f.ask()
	// GitHub not reachable while the question is open: it stays open.
	f.down()
	if r := f.run(); r != Nothing {
		t.Fatalf("run: %s", r)
	}
	if st := f.state(); st.Open() == nil || st.Open().SHA != a || len(f.outbox()) != 0 {
		t.Fatalf("the question must stay open: %+v", st.Open())
	}
	f.up()
	// A failure of another commit in test-host, after the success.
	other := strings.Repeat("3", 40)
	d := f.srv.AddRemote("test-host", other, "deploy", f.now.Add(-30*time.Minute))
	f.srv.AddRemoteStatus(d, "failure", f.now.Add(-10*time.Minute))
	if r := f.run(); r != Nothing {
		t.Fatalf("run: %s", r)
	}
	out := f.outbox()
	if len(out) != 1 || out[0].Kind != spool.KindEdit || out[0].Question != q.Question ||
		!strings.Contains(out[0].Text, "is closed: test-host had a failure at 2026-11-11 11:50 UTC, after the success of this commit there") {
		t.Fatalf("the question is closed: %+v", out)
	}
	if st := f.state(); st.Open() != nil {
		t.Fatal("no open question")
	}
	if s := f.status(); !strings.Contains(s, "promotion:   waiting: test-host had a failure at 2026-11-11 11:50 UTC after the success of "+a) {
		t.Fatalf("status:\n%s", s)
	}
	// A tap on the closed question applies nothing.
	f.tap(q.Code, "apply")
	if r := f.apply(); r == Applied {
		t.Fatal("a closed question must not apply")
	}
	f.outbox()
	if m := f.state().Marks[a]; m == nil || m.Mark != state.MarkPromoFailed {
		t.Fatalf("mark: %+v", m)
	}
	// The same commit is not asked again, also with a newer success of it
	// in test-host. A newer commit with a success is.
	f.srv.AddRemoteStatus(id, "success", f.now.Add(-time.Minute))
	if r := f.run(); r != Nothing || len(f.outbox()) != 0 {
		t.Fatalf("run: %s", r)
	}
	b := f.commit("two", "two", nil)
	f.promote(b, time.Minute)
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
}

func TestPromotionAutoMode(t *testing.T) {
	f := newPromo(t, `mode = "auto"`, "")
	a := f.commit("one", "one", nil)
	f.waits()
	if _, err := os.Stat(f.env.Dir.AutoFile()); err == nil {
		t.Fatal("no auto apply before promotion")
	}
	f.promote(a, time.Minute)
	if r := f.run(); r != AutoQueued {
		t.Fatalf("run: %s", r)
	}
}

func TestPromotionFixForwardAndAskAgain(t *testing.T) {
	f := newPromo(t, `on_failure = "rollback"`, "")
	a := f.commit("one", "one", nil)
	f.promote(a, time.Hour)
	f.run()
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r != Applied {
		t.Fatalf("apply: %s", r)
	}
	b := f.commit("bad", "two", map[string]string{"fail-health": "1"})
	f.promote(b, time.Hour)
	f.outbox()
	f.run()
	f.tap(f.ask().Code, "apply")
	f.touch("fail-rollback")
	if r := f.apply(); r != RollbackError {
		t.Fatalf("apply: %s", r)
	}
	if f.state().Broken == nil {
		t.Fatal("want broken")
	}
	f.outbox()
	// A fix forward waits for promotion too.
	f.r.Git("rm", "--quiet", "fail-health")
	c := f.commit("fix", "three", nil)
	f.waits()
	// --ask-again does not skip the rule.
	var w strings.Builder
	if err := f.env.Status(&w, StatusFlags{AskAgain: true}); err != nil {
		t.Fatal(err)
	}
	f.waits()
	f.promote(c, time.Minute)
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	if q := f.ask(); !strings.Contains(q.Text, "fix forward") || !strings.Contains(q.Text, "Promoted from test-host") {
		t.Fatal(q.Text)
	}
}

// /status shows the promotion line, and a /check reply says why nothing
// was asked.
func TestPromotionStatusAndCheckReplies(t *testing.T) {
	f := newPromo(t, "", "")
	a := f.commit("one", "one", nil)
	if s := f.status(); !strings.Contains(s, "promotion:   not checked yet (from test-host)") {
		t.Fatalf("status:\n%s", s)
	}
	f.waits()
	st := f.state()
	f.env.statusRequest(st)
	out := f.outbox()
	if len(out) != 1 || !strings.Contains(out[0].Text, "promotion:   waiting: no success of "+a+" in test-host yet") {
		t.Fatalf("/status: %+v", out)
	}
	f.env.checkReply(st, Promoting, nil, false)
	out = f.outbox()
	if len(out) != 1 || !strings.Contains(out[0].Text, "It waits for promotion ([promotion])") || !strings.Contains(out[0].Text, "success in <code>test-host</code>") {
		t.Fatalf("/check reply: %+v", out)
	}
	if st.Promotion == nil || st.Promotion.Status != state.PromoWaitSuccess {
		t.Fatalf("%+v", st.Promotion)
	}
}

// Without [promotion] no GET is made.
func TestNoPromotionNoGet(t *testing.T) {
	f := newGH(t, "", "")
	f.commit("one", "one", nil)
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	if g := f.srv.Gets(); len(g) != 0 {
		t.Fatalf("%+v", g)
	}
	if strings.Contains(f.status(), "promotion") {
		t.Fatal(f.status())
	}
}

// In auto mode, a failure in from before the apply took the auto
// approval removes it: the apply finds no question.
func TestPromotionFailureDropsTheAutoApproval(t *testing.T) {
	f := newPromo(t, `mode = "auto"`, "")
	a := f.commit("one", "one", nil)
	f.promote(a, time.Hour)
	if r := f.run(); r != AutoQueued {
		t.Fatalf("run: %s", r)
	}
	d := f.srv.AddRemote("test-host", strings.Repeat("3", 40), "deploy", f.now.Add(-30*time.Minute))
	f.srv.AddRemoteStatus(d, "error", f.now.Add(-10*time.Minute))
	if r := f.run(); r != Nothing {
		t.Fatalf("run: %s", r)
	}
	if r := f.apply(); r == Applied || f.state().Applied != "" {
		t.Fatalf("apply: %s", r)
	}
}

// A tap written before the run that removes the question applies
// nothing, and a failure is found also when the git server is down.
func TestPromotionFailureBeatsAnEarlierTap(t *testing.T) {
	f := newPromo(t, "", "")
	a := f.commit("one", "one", nil)
	f.promote(a, time.Hour)
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	q := f.ask()
	f.tap(q.Code, "apply")
	d := f.srv.AddRemote("test-host", strings.Repeat("3", 40), "deploy", f.now.Add(-30*time.Minute))
	f.srv.AddRemoteStatus(d, "failure", f.now.Add(-10*time.Minute))
	// The git server is down: the fetch fails, but the question goes.
	if err := os.Rename(f.r.Bare, f.r.Bare+".away"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.env.Run(context.Background()); err == nil {
		t.Fatal("the fetch must fail")
	}
	if st := f.state(); st.Open() != nil || len(st.Questions) != 0 {
		t.Fatalf("the question must be gone: %+v", st.Questions)
	}
	if r := f.apply(); r == Applied {
		t.Fatal("an earlier tap must not apply")
	}
	if st := f.state(); st.Applied != "" || st.Marks[a] == nil || st.Marks[a].Mark != state.MarkPromoFailed {
		t.Fatalf("state: %+v", st)
	}
}

// Without the block, the promotion record is dropped from the state, so
// an older pullgate can read it.
func TestPromotionRecordDroppedWithTheBlock(t *testing.T) {
	f := newPromo(t, "", "")
	f.commit("one", "one", nil)
	f.waits()
	if f.state().Promotion == nil {
		t.Fatal("want a record")
	}
	cfg := filepath.Join(f.cfg, f.name+".toml")
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte(strings.Replace(string(b), "[promotion]\nfrom = \"test-host\"\n", "", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	f.load()
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	if f.state().Promotion != nil {
		t.Fatal("the record must go with the block")
	}
}

// A question that a newer commit replaced still applies on a tap
// (section 9): a failure in from removes it too.
func TestPromotionFailureRemovesReplacedQuestions(t *testing.T) {
	f := newPromo(t, "", "")
	a := f.commit("one", "one", nil)
	f.promote(a, 2*time.Hour)
	f.run()
	q1 := f.ask()
	b := f.commit("two", "two", nil)
	f.promote(b, time.Hour)
	f.run()
	f.outbox()
	if st := f.state(); len(st.Questions) != 2 || st.Open().SHA != b {
		t.Fatalf("want the replaced and the open question: %+v", st.Questions)
	}
	d := f.srv.AddRemote("test-host", strings.Repeat("3", 40), "deploy", f.now.Add(-30*time.Minute))
	f.srv.AddRemoteStatus(d, "failure", f.now.Add(-10*time.Minute))
	f.tap(q1.Code, "apply")
	f.run()
	if st := f.state(); len(st.Questions) != 0 || st.Marks[a].Mark != state.MarkPromoFailed || st.Marks[b].Mark != state.MarkPromoFailed {
		t.Fatalf("both questions must be gone: %+v %+v", st.Questions, st.Marks)
	}
	if n := len(f.outbox()); n != 2 {
		t.Fatalf("two edits, got %d", n)
	}
	if r := f.apply(); r == Applied || f.state().Applied != "" {
		t.Fatalf("a tap on the replaced question must not apply: %s", r)
	}
}

// A failure between two successes removes only the question of the older
// commit; the open question of the newer one stays.
func TestPromotionFailureBetweenTwoSuccesses(t *testing.T) {
	f := newPromo(t, "", "")
	a := f.commit("one", "one", nil)
	f.promote(a, 3*time.Hour)
	f.run()
	b := f.commit("two", "two", nil)
	f.promote(b, time.Hour)
	f.run()
	f.outbox()
	d := f.srv.AddRemote("test-host", strings.Repeat("3", 40), "deploy", f.now.Add(-150*time.Minute))
	f.srv.AddRemoteStatus(d, "failure", f.now.Add(-2*time.Hour))
	if r := f.run(); r != Nothing {
		t.Fatalf("run: %s", r)
	}
	st := f.state()
	if len(st.Questions) != 1 || st.Open() == nil || st.Open().SHA != b || st.Marks[a].Mark != state.MarkPromoFailed {
		t.Fatalf("only the older question goes: %+v %+v", st.Questions, st.Marks)
	}
	if st.Promotion == nil || st.Promotion.SHA != b || st.Promotion.Status == state.PromoWaitFailure {
		t.Fatalf("the record of the tip stays: %+v", st.Promotion)
	}
}

// A token file that cannot be read (a bad mode) is a wait, with a line in
// the journal: the instance still runs, and nothing is asked.
func TestPromotionBadTokenFileWaits(t *testing.T) {
	f := newPromo(t, "", "")
	a := f.commit("one", "one", nil)
	f.promote(a, time.Hour)
	if err := os.Chmod(f.env.Cfg.GitHub.TokenFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if r := f.run(); r != Promoting {
		t.Fatalf("run: %s", r)
	}
	if strings.Contains(f.log.String(), f.token) {
		t.Fatal(f.log.String())
	}
	if s := f.status(); !strings.Contains(s, "no verdict from the sink github (the secret_file ") {
		t.Fatalf("status:\n%s", s)
	}
	if err := os.Chmod(f.env.Cfg.GitHub.TokenFile, 0o600); err != nil {
		t.Fatal(err)
	}
	if r := f.run(); r != Sent {
		t.Fatalf("run with a good token file: %s", r)
	}
}

// fakeSink answers promotion with what the test gives (code6x/pullgate#131).
type fakeSink struct {
	out   sink.PromotionOut
	err   error
	calls *int
	in    *sink.PromotionIn
}

func (p fakeSink) Call(_ context.Context, id, op string, in, out any) error {
	*p.calls++
	if id != "code6x.pullgate/sink-github" || op != sink.OpPromotion {
		return fmt.Errorf("plugin %s op %s", id, op)
	}
	*p.in = in.(sink.PromotionIn)
	if p.err != nil {
		return p.err
	}
	*out.(*sink.PromotionOut) = p.out
	return nil
}

// Root asks the sink with the SHA and its settings, and every failure of
// the call or bad answer is a wait: nothing is asked.
func TestPromotionSinkAnswersThatWait(t *testing.T) {
	cases := map[string]struct {
		out  sink.PromotionOut
		err  error
		line string
	}{
		"call failed":      {err: errors.New("plugin x: timed out"), line: "no verdict from the sink github (sink github failed; see the journal)"},
		"unknown verdict":  {out: sink.PromotionOut{Verdict: "yes"}, line: "gave an unknown verdict"},
		"empty verdict":    {out: sink.PromotionOut{}, line: "gave an unknown verdict"},
		"ok, no time":      {out: sink.PromotionOut{Verdict: sink.PromoOK}, line: "a success with no time"},
		"ok, future":       {out: sink.PromotionOut{Verdict: sink.PromoOK, Since: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}, line: "more than 5 minutes in the future"},
		"failure no time":  {out: sink.PromotionOut{Verdict: sink.PromoFailure}, line: "a failure with no time"},
		"failure, no S":    {out: sink.PromotionOut{Verdict: sink.PromoFailure, Failure: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}, line: "one before the success"},
		"failure before S": {out: sink.PromotionOut{Verdict: sink.PromoFailure, Since: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), Failure: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}, line: "one before the success"},
		"no success":       {out: sink.PromotionOut{Verdict: sink.PromoNoSuccess, Since: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}, line: "waiting: no success of"},
		"unreachable":      {out: sink.PromotionOut{Verdict: sink.PromoWait, Reason: "down\nsecond line `x`"}, line: "no verdict from the sink github (down)"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newPromo(t, "", "")
			a := f.commit("one", "one", nil)
			n := 0
			var in sink.PromotionIn
			fs := fakeSink{out: c.out, err: c.err, calls: &n, in: &in}
			f.also(func(e *Env) { e.Plugins = fs })
			f.load()
			f.waits()
			if n != 1 || in.SHA != a || in.From != "test-host" || in.SecretFile != f.env.Cfg.GitHub.TokenFile || !strings.Contains(string(in.Settings), "owner/config-repo") || !in.Now.Equal(f.now) {
				t.Fatalf("%d calls, in %+v", n, in)
			}
			if s := f.status(); !strings.Contains(s, c.line) || strings.Contains(s, "second line") {
				t.Fatalf("status:\n%s", s)
			}
		})
	}
	t.Run("ok", func(t *testing.T) {
		f := newPromo(t, "", "")
		f.commit("one", "one", nil)
		n := 0
		var in sink.PromotionIn
		fs := fakeSink{out: sink.PromotionOut{Verdict: sink.PromoOK, Since: f.now.Add(-time.Hour)}, calls: &n, in: &in}
		f.also(func(e *Env) { e.Plugins = fs })
		f.load()
		if r := f.run(); r != Sent {
			t.Fatalf("run: %s", r)
		}
	})
	// The clocks of two hosts differ a little: a success up to 5 minutes
	// after root's clock counts, as in rule 1; 6 minutes does not.
	for _, ahead := range []time.Duration{3 * time.Minute, 6 * time.Minute} {
		t.Run("ok, ahead "+ahead.String(), func(t *testing.T) {
			f := newPromo(t, "", "")
			f.commit("one", "one", nil)
			n := 0
			var in sink.PromotionIn
			fs := fakeSink{out: sink.PromotionOut{Verdict: sink.PromoOK, Since: f.now.Add(ahead)}, calls: &n, in: &in}
			f.also(func(e *Env) { e.Plugins = fs })
			f.load()
			want := Sent
			if ahead > sink.PromoFuture {
				want = Promoting
			}
			if r := f.run(); r != want {
				t.Fatalf("run: %s, want %s", r, want)
			}
		})
	}
	t.Run("no caller", func(t *testing.T) {
		f := newPromo(t, "", "")
		f.commit("one", "one", nil)
		f.also(func(e *Env) { e.Plugins = nil })
		f.load()
		f.waits()
		if s := f.status(); !strings.Contains(s, "no sink to ask") {
			t.Fatalf("status:\n%s", s)
		}
	})
}

// An alert of the sink is a notice; the text is cleaned.
func TestPromotionSinkAlert(t *testing.T) {
	f := newPromo(t, "", "")
	f.commit("one", "one", nil)
	n := 0
	var in sink.PromotionIn
	fs := fakeSink{out: sink.PromotionOut{Verdict: sink.PromoWait, Alert: "the token is refused <a href=\"https://x.example\">here</a> & more\nsecond"}, calls: &n, in: &in}
	f.also(func(e *Env) { e.Plugins = fs })
	f.load()
	if r := f.run(); r != Promoting {
		t.Fatalf("run: %s", r)
	}
	out := f.outbox()
	if len(out) != 1 || !strings.Contains(out[0].Text, "the token is refused &lt;a href=") || !strings.Contains(out[0].Text, "&amp; more") || strings.Contains(out[0].Text, "<a ") || strings.Contains(out[0].Text, "second") {
		t.Fatalf("%+v", out)
	}
}

// A bad answer with an alert still sends the notice.
func TestPromotionBadAnswerKeepsItsAlert(t *testing.T) {
	f := newPromo(t, "", "")
	f.commit("one", "one", nil)
	n := 0
	var in sink.PromotionIn
	fs := fakeSink{out: sink.PromotionOut{Verdict: sink.PromoOK, Alert: "the token is refused"}, calls: &n, in: &in}
	f.also(func(e *Env) { e.Plugins = fs })
	f.load()
	if r := f.run(); r != Promoting {
		t.Fatalf("run: %s", r)
	}
	if out := f.outbox(); len(out) != 1 || !strings.Contains(out[0].Text, "the token is refused") {
		t.Fatalf("%+v", out)
	}
}

// A [[sink]] of sink-github with no [github] block answers the rule.
func TestPromotionThroughASinkBlock(t *testing.T) {
	f := newPromo(t, "", "")
	a := f.commit("one", "one", nil)
	f.promote(a, time.Hour)
	g := f.env.Cfg.GitHub
	p := filepath.Join(f.cfg, f.name+".toml")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	i := strings.Index(text, "\n[github]")
	j := strings.Index(text, "\n[promotion]")
	if i < 0 || j < 0 {
		t.Fatal(text)
	}
	i = min(i, j)
	block := fmt.Sprintf("\n[[sink]]\nname = \"deploys\"\nplugin = \"code6x.pullgate/sink-github\"\nsecret_file = %q\n[sink.settings]\nrepository = \"owner/config-repo\"\nenvironment = \"example-host\"\napi_url = %q\n", g.TokenFile, g.APIURL)
	if err := os.WriteFile(p, []byte(text[:i]+"\n[promotion]\nfrom = \"test-host\"\n"+block), 0o600); err != nil {
		t.Fatal(err)
	}
	f.load()
	if f.env.Cfg.GitHub != nil || f.env.Cfg.PromotionSink() == nil || f.env.Cfg.PromotionSink().Name != "deploys" {
		t.Fatalf("%+v", f.env.Cfg)
	}
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s\n%s", r, f.log.String())
	}
}

// served runs a shipped sink as pullgate runs a plugin, with no process:
// one request into sink.Serve, one answer out.
type served struct {
	impl  sink.Impl
	calls *int
}

func (p served) Call(ctx context.Context, id, op string, in, out any) error {
	*p.calls++
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := json.Marshal(plugin.Request{Contract: sink.Type, ContractVersion: sink.ContractVersion, Op: op, PluginID: id, Data: data})
	if err != nil {
		return err
	}
	var stdout, stderr bytes.Buffer
	if code := sink.Serve(ctx, p.impl, op, bytes.NewReader(req), &stdout, &stderr); code != 0 {
		return fmt.Errorf("plugin %s: exit %d: %s", id, code, stderr.String())
	}
	return json.Unmarshal(stdout.Bytes(), out)
}

// Without [promotion] sink, the one sink that is not sink-http is taken.
// When it cannot answer promotion, the call fails and the tip waits: the
// status names that sink (code6x/pullgate#239).
func TestPromotionDefaultSinkThatCannotAnswerWaits(t *testing.T) {
	f := &ghFix{fixture: newFixture(t, "", "\n[[sink]]\nname = \"hooks\"\nplugin = \"code6x.pullgate/sink-http\"\n"+
		"\n[[sink]]\nname = \"mine\"\nplugin = \"example.org/sink-mine\"\n\n[promotion]\nfrom = \"test-host\"\n"), log: &syncBuf{}}
	n := 0
	f.setup = func(e *Env) {
		e.Log = slog.New(slog.NewTextHandler(f.log, nil))
		// A plugin that answers no promotion: sink-http stands for it.
		e.Plugins = served{impl: &sinkhttp.Impl{}, calls: &n}
	}
	f.load()
	if s := f.env.Cfg.PromotionSink(); s == nil || s.Name != "mine" {
		t.Fatalf("sink: %+v", s)
	}
	f.commit("one", "one", nil)
	f.waits()
	if n != 1 {
		t.Fatalf("%d calls", n)
	}
	if s := f.status(); !strings.Contains(s, "promotion:   waiting: no verdict from the sink mine (sink mine failed; see the journal)") {
		t.Fatalf("status:\n%s", s)
	}
	if !strings.Contains(f.log.String(), "from=test-host sink=mine") {
		t.Fatalf("the log does not name the sink:\n%s", f.log.String())
	}
	if !strings.Contains(f.log.String(), "unknown operation") {
		t.Fatalf("log:\n%s", f.log.String())
	}
}

// A state file of an older version holds the status "waiting-github". It
// still reads, and the line names the sink of the config.
func TestPromotionStoredWaitStatus(t *testing.T) {
	if state.PromoWaitSink != "waiting-github" {
		t.Fatal("the stored status must not change:", state.PromoWaitSink)
	}
	f := newPromo(t, "", "")
	got := f.env.promoText(&state.Promotion{Status: "waiting-github", Reason: "down"})
	if got != "waiting: no verdict from the sink github (down)" {
		t.Fatal(got)
	}
}

// also adds a change to each new Env, after the fixture's own.
func (f *ghFix) also(more func(*Env)) {
	old := f.setup
	f.setup = func(e *Env) {
		if old != nil {
			old(e)
		}
		more(e)
	}
}
