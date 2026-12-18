package gate

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/sink/sinkgithub"
	"github.com/code6x/pullgate/internal/sink/sinkgithub/fakegh"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/testgit"
)

// The tests of the old [github] block (DESIGN.md section 22): root
// queues the events, pullgate deliver hands them to sink-github, and
// sink-github posts to a fake GitHub. Here sink-github runs in the test
// process (inproc); the plugin protocol has its own tests.

type ghFix struct {
	*fixture
	srv   *fakegh.Server
	token string
	log   *syncBuf
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// inproc runs sink-github in the test process, through JSON, as the
// plugin would.
type inproc struct{ impl *sinkgithub.Impl }

func (p inproc) Call(ctx context.Context, _, op string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	var res any
	switch op {
	case sink.OpPublish:
		var pin sink.PublishIn
		if err := json.Unmarshal(b, &pin); err != nil {
			return err
		}
		res = p.impl.Publish(ctx, pin)
	case sink.OpPromotion:
		var pin sink.PromotionIn
		if err := json.Unmarshal(b, &pin); err != nil {
			return err
		}
		res = p.impl.Promotion(ctx, pin)
	default:
		return fmt.Errorf("op %s", op)
	}
	b, err = json.Marshal(res)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// newGH is a fixture with a [github] block, a fake GitHub server and a
// token made by the test.
func newGH(t *testing.T, top, sections string) *ghFix {
	t.Helper()
	srv := fakegh.New(t)
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	tok := "github_pat_TEST" + hex.EncodeToString(b)
	tf := filepath.Join(testgit.PrivateDir(t), "config-repo.github-token")
	if err := os.WriteFile(tf, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	block := fmt.Sprintf("\n[github]\nrepository = \"owner/config-repo\"\nenvironment = \"example-host\"\ntoken_file = %q\napi_url = %q\n", tf, srv.URL)
	f := &ghFix{fixture: newFixture(t, top, sections+block), srv: srv, token: tok, log: &syncBuf{}}
	f.setup = func(e *Env) {
		e.Log = slog.New(slog.NewTextHandler(f.log, nil))
		e.Plugins = inproc{impl: &sinkgithub.Impl{HTTP: sinkgithub.NewHTTPClient(nil)}}
	}
	f.load()
	return f
}

// deliver is one pullgate deliver.
func (f *ghFix) deliver() {
	f.t.Helper()
	d := &sink.Deliverer{Cfg: f.env.Cfg, Dir: sink.Dir(f.env.Dir.Path), UID: uint32(os.Geteuid()), Log: f.env.Log,
		Plugin: inproc{impl: &sinkgithub.Impl{HTTP: sinkgithub.NewHTTPClient(nil)}}, Now: func() time.Time { return f.now }, Budget: 20 * time.Second}
	if err := d.Run(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func create(sha string) string { return "create " + sha }

func post(st, sha, desc string) string { return st + " " + sha + " " + desc }

// started is the first status of an apply that the fixture's approver
// "owner" tapped: the description names the approver, never the ID.
func started(sha string) string {
	return post(sinkgithub.InProgress, sha, sinkgithub.DescApplyStarted+", approved by owner")
}

// startedAuto is the first status of an apply of mode = "auto": no
// approver.
func startedAuto(sha string) string {
	return post(sinkgithub.InProgress, sha, sinkgithub.DescApplyStarted)
}

// want delivers what waits, then compares the posts.
func (f *ghFix) want(want ...string) {
	f.t.Helper()
	f.deliver()
	if got := f.srv.Steps(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		f.t.Fatalf("GitHub got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// waiting is the number of events that wait for the sink github.
func (f *ghFix) waiting() int {
	ents, _ := os.ReadDir(filepath.Join(sink.Dir(f.env.Dir.Path), config.LegacyGitHubSink))
	n := 0
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".json") && e.Name() != "status.json" {
			n++
		}
	}
	return n
}

// down makes the fake GitHub answer 503 until up.
func (f *ghFix) down() { f.srv.Answer = func(fakegh.Call) (int, string) { return 503, "" } }
func (f *ghFix) up()   { f.srv.Answer = nil }

func (f *fixture) stateDir() string { return f.env.Dir.Path }

func TestGitHubOffRunsNoGitHubCode(t *testing.T) {
	f := newFixture(t, `on_failure = "rollback"`, "")
	f.applyNew("one")
	if len(f.env.Cfg.Sinks) != 0 {
		t.Fatal("without [github] there is no sink")
	}
	if _, err := os.Lstat(sink.Dir(f.stateDir())); err == nil {
		t.Fatal("without [github] no events folder is made")
	}
	var out bytes.Buffer
	if err := f.env.Status(&out, StatusFlags{}); err != nil || strings.Contains(out.String(), "github") {
		t.Fatalf("status: %v\n%s", err, out.String())
	}
}

// The old block is the sink github of sink-github, marked legacy.
func TestGitHubBlockIsALegacySink(t *testing.T) {
	f := newGH(t, "", "")
	s := f.env.Cfg.Sinks
	if len(s) != 1 || !s[0].Legacy || s[0].Name != "github" || s[0].Plugin != config.LegacyGitHubPlugin || sink.GitHub != config.LegacyGitHubPlugin ||
		s[0].Settings["repository"] != "owner/config-repo" || s[0].Settings["environment"] != "example-host" || s[0].Settings["api_url"] != f.srv.URL {
		t.Fatalf("%+v", s)
	}
}

func TestGitHubApplyPosts(t *testing.T) {
	f := newGH(t, "", "")
	a := f.applyNew("one")
	f.want(create(a), started(a), post("success", a, sinkgithub.DescApplied))
	for _, c := range f.srv.Calls() {
		if c.Auth != "Bearer "+f.token || c.Method != "POST" || !strings.HasPrefix(c.Path, "/repos/owner/config-repo/deployments") {
			t.Fatalf("%+v", c)
		}
	}
	if c := f.srv.Calls()[0]; c.Body["ref"] != a || len(a) != 40 || c.Body["environment"] != "example-host" || c.Body["auto_merge"] != false ||
		c.Body["production_environment"] != false || c.Body["transient_environment"] != false || c.Body["payload"] != nil || fmt.Sprint(c.Body["required_contexts"]) != "[]" ||
		c.Body["description"] != "pullgate apply, approved by owner" {
		t.Fatalf("create: %v", c.Body)
	}
	// Nothing more on the next runs: no false cut-off.
	f.run()
	f.apply()
	f.want(create(a), started(a), post("success", a, sinkgithub.DescApplied))
}

func TestGitHubAutoModePostsTheSame(t *testing.T) {
	f := newGH(t, `mode = "auto"`, "")
	a := f.commit("first", "one", nil)
	if r := f.run(); r != AutoQueued {
		t.Fatal(r)
	}
	f.want()
	if r := f.apply(); r != Applied {
		t.Fatal(r)
	}
	f.want(create(a), startedAuto(a), post("success", a, sinkgithub.DescApplied))
	if c := f.srv.Calls()[0]; c.Body["description"] != "pullgate apply" {
		t.Fatalf("an auto apply names no approver: %v", c.Body["description"])
	}
	if d := f.state().Decision; d == nil || d.Approver != "" || d.Channel != "" || d.Action != "apply" || d.SHA != a {
		t.Fatalf("the decision of mode auto: %+v", d)
	}
}

func TestGitHubRollbackPosts(t *testing.T) {
	f := newGH(t, `on_failure = "rollback"`, "")
	a := f.applyNew("one")
	f.deliver()
	f.srv.Reset()
	b := f.commit("bad", "two", map[string]string{"fail-health": "1"})
	f.run()
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r != RolledBack {
		t.Fatal(r)
	}
	all := []string{create(b), started(b), post("failure", b, sinkgithub.DescRollbackStarts),
		create(a), post("in_progress", a, sinkgithub.DescRollbackStarted), post("success", a, sinkgithub.DescRolledBack)}
	f.want(all...)
	f.run()
	f.apply()
	f.want(all...)
}

func TestGitHubBrokenAndFixForwardPosts(t *testing.T) {
	f := newGH(t, `on_failure = "rollback"`, "")
	a, b := breakIt(t, f.fixture)
	broken := []string{create(a), started(a), post("success", a, sinkgithub.DescApplied),
		create(b), started(b), post("failure", b, sinkgithub.DescRollbackStarts),
		create(a), post("in_progress", a, sinkgithub.DescRollbackStarted), post("error", a, sinkgithub.DescBroken)}
	f.want(broken...)
	f.outbox()
	// A failed fix forward: error, no rollback.
	c := f.commit("fix", "three", map[string]string{"fail-health": "1"})
	f.run()
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r != StillBroken {
		t.Fatal(r)
	}
	broken = append(broken, create(c), started(c), post("error", c, sinkgithub.DescFixForwardFailed))
	f.want(broken...)
	d := f.commit("fix 2", "four", map[string]string{"fail-health": ""})
	f.run()
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r != Applied {
		t.Fatal(r)
	}
	broken = append(broken, create(d), started(d), post("success", d, sinkgithub.DescFixedForward))
	f.want(broken...)
	f.run()
	f.want(broken...)
}

func TestGitHubHeldPosts(t *testing.T) {
	for _, top := range []string{``, `on_failure = "rollback"`} {
		f := newGH(t, top, "")
		if top == "" {
			f.applyNew("one")
			f.deliver()
		}
		f.srv.Reset()
		b := f.commit("bad", "two", map[string]string{"fail-health": "1"})
		f.run()
		f.tap(f.ask().Code, "apply")
		if r := f.apply(); r != Held {
			t.Fatalf("%s: %s", top, r)
		}
		f.want(create(b), started(b), post("failure", b, sinkgithub.DescHeld))
	}
}

// Steps that post nothing: a skip, an expired tap, a refused tap, a tap
// of the applied commit, a failed check, a check that found nothing, and
// a tip that still settles.
func TestGitHubStepsThatPostNothing(t *testing.T) {
	f := newGH(t, "", "")
	a := f.applyNew("one")
	b := f.applyNew("two")
	f.deliver()
	f.srv.Reset()
	f.commit("two", "two again", nil)
	f.run()
	f.tap(f.ask().Code, "skip")
	if r := f.apply(); r != Skipped {
		t.Fatal(r)
	}
	f.commit("three", "three", nil)
	f.run()
	c := f.ask().Code
	f.now = f.now.Add(13 * time.Hour)
	f.tap(c, "apply")
	if r := f.apply(); r != Ignored {
		t.Fatal(r)
	}
	f.commit("docs", "four", map[string]string{"nothing-here": "1"})
	if r := f.run(); r != NothingToDo {
		t.Fatal(r)
	}
	f.commit("bad check", "five", map[string]string{"fail-check": "1"})
	if r := f.run(); r != CheckFailed {
		t.Fatal(r)
	}
	st := f.state()
	st.Questions = append(st.Questions,
		state.Question{ID: 90, Code: "appliedcodexxxxxxxxxxx", SHA: b, Base: b, Asked: f.now, Expires: f.now.Add(time.Hour)},
		state.Question{ID: 91, Code: "refusedcodexxxxxxxxxxx", SHA: a, Base: b, Asked: f.now, Expires: f.now.Add(time.Hour)})
	if err := f.env.Dir.Save(st); err != nil {
		t.Fatal(err)
	}
	f.tap("appliedcodexxxxxxxxxxx", "apply")
	if r := f.apply(); r != Ignored {
		t.Fatal(r)
	}
	f.tap("refusedcodexxxxxxxxxxx", "apply")
	if r := f.apply(); r != Refused {
		t.Fatal(r)
	}
	f.deliver()
	if len(f.srv.All()) != 0 {
		t.Fatalf("nothing must be posted: %v", f.srv.Steps())
	}
	g := newGH(t, "", "\n[limits]\nsettle = \"1h\"\n")
	g.commit("first", "one", nil)
	if r := g.run(); r != Settling {
		t.Fatal(r)
	}
	g.deliver()
	if len(g.srv.All()) != 0 {
		t.Fatal(g.srv.Steps())
	}
}

// A stop during the apply command: the next run's cut-off is an error on
// the same deployment.
func TestGitHubStopDuringTheApplyIsCutOff(t *testing.T) {
	f := newGH(t, `on_failure = "rollback"`, "")
	f.applyNew("one")
	f.deliver()
	f.srv.Reset()
	b := f.commit("second", "two", nil)
	f.run()
	f.tap(f.ask().Code, "apply")
	f.script("apply.sh", "sleep 30\n")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(500*time.Millisecond, cancel)
	if _, err := f.env.Apply(ctx); err == nil {
		t.Fatal("a stop must be an error")
	}
	f.want(create(b), started(b))
	if r := f.run(); r != CutOff {
		t.Fatal(r)
	}
	f.want(create(b), started(b), post("error", b, sinkgithub.DescCutOff))
	_ = f.env.Dir.Resume()
	f.run()
	f.want(create(b), started(b), post("error", b, sinkgithub.DescCutOff))
}

// status --resume clears an in_progress that no run found: the same error.
func TestGitHubResumePostsCutOff(t *testing.T) {
	f := newGH(t, "", "")
	f.applyNew("one")
	b := f.commit("second", "two", nil)
	f.run()
	f.tap(f.ask().Code, "apply")
	f.script("apply.sh", "sleep 30\n")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(500*time.Millisecond, cancel)
	_, _ = f.env.Apply(ctx)
	f.deliver()
	f.srv.Reset()
	var out bytes.Buffer
	if err := f.env.Status(&out, StatusFlags{Resume: true}); err != nil {
		t.Fatal(err)
	}
	f.want(post("error", b, sinkgithub.DescCutOff))
}

// A create that GitHub did not take (it was down) is made with the next
// status of the same deployment, after the retry.
func TestGitHubDownThenUpPostsInOrder(t *testing.T) {
	f := newGH(t, "", "")
	f.down()
	a := f.applyNew("one")
	f.deliver()
	// question_sent and approved post nothing; apply_started waits.
	if f.waiting() != 2 {
		t.Fatalf("waiting %d", f.waiting())
	}
	f.up()
	f.now = f.now.Add(time.Minute)
	f.want(create(a), started(a), post("success", a, sinkgithub.DescApplied))
}

// prepend puts a line at the top of a test script.
func (f *fixture) prepend(n, line string) {
	f.t.Helper()
	p := filepath.Join(f.base, "bin", n)
	b, err := os.ReadFile(p)
	if err != nil {
		f.t.Fatal(err)
	}
	f.script(n, line+"\n"+strings.TrimPrefix(string(b), "#!/bin/sh\n"))
}

var shaRE = regexp.MustCompile(`[0-9a-f]{7,40}`)

// scenario is an apply, a failed apply and a fix, with a delivery after
// each step when deliver is set.
func scenario(t *testing.T, f *fixture, deliver func()) (string, string, []string) {
	t.Helper()
	var res []string
	var msgs []spool.Message
	for _, c := range []struct{ subject, value, file string }{{"one", "one", ""}, {"bad", "two", "fail-health"}, {"good", "three", "fail-health"}} {
		more := map[string]string{}
		if c.file != "" {
			more[c.file] = "1"
			if c.subject == "good" {
				more[c.file] = ""
			}
		}
		f.commit(c.subject, c.value, more)
		res = append(res, string(f.run()))
		out := f.outbox()
		msgs = append(msgs, out...)
		for _, m := range out {
			if m.Kind == spool.KindAsk {
				f.tap(m.Code, "apply")
			}
		}
		r, err := f.env.Apply(context.Background())
		res = append(res, string(r), fmt.Sprint(err))
		msgs = append(msgs, f.outbox()...)
		if deliver != nil {
			deliver()
		}
	}
	var texts []string
	for _, m := range msgs {
		texts = append(texts, m.Kind+" "+shaRE.ReplaceAllString(m.Text, "SHA"))
	}
	b, _ := json.Marshal(f.state())
	return strings.Join(res, " "), shaRE.ReplaceAllString(string(b), "SHA"), texts
}

// No answer of GitHub changes a result, the state or a message; a
// refused token gives one notice, on the next run, and not again that
// day.
func TestGitHubProblemsNeverChangeTheDeploy(t *testing.T) {
	base := newFixture(t, `on_failure = "rollback"`, "")
	wantRes, wantState, wantMsgs := scenario(t, base, nil)
	if len(wantMsgs) < 4 || !strings.Contains(wantRes, "applied") {
		t.Fatalf("the scenario did too little: %s %q", wantRes, wantMsgs)
	}
	for _, c := range []string{"down", "timeout", "401", "403", "404", "409", "422", "429", "500"} {
		t.Run(c, func(t *testing.T) {
			f := newGH(t, `on_failure = "rollback"`, "")
			switch c {
			case "down":
				f.srv.Close()
			case "timeout":
				f.srv.Hang(t)
			default:
				var code int
				_, _ = fmt.Sscan(c, &code)
				f.srv.Answer = func(fakegh.Call) (int, string) { return code, `{"message": "GITHUB-SAYS"}` }
			}
			// The first message is the question of the first run, made
			// before any delivery: the scenario starts after it.
			res, st, msgs := scenario(t, f.fixture, f.deliver)
			var notices []string
			kept := msgs[:0]
			for _, m := range msgs {
				if strings.Contains(m, "GitHub token") {
					notices = append(notices, m)
					continue
				}
				kept = append(kept, m)
			}
			if res != wantRes || st != wantState || strings.Join(kept, "\n") != strings.Join(wantMsgs, "\n") {
				t.Fatalf("not the same as without [github]:\n%s\n%s\n%s\nwant:\n%s\n%s\n%s", res, st, kept, wantRes, wantState, wantMsgs)
			}
			refused := c == "401" || c == "403" || c == "404"
			if refused != (len(notices) == 1) || len(notices) > 1 {
				t.Fatalf("token-refused notices: %q", notices)
			}
			if refused && !strings.Contains(notices[0], sinkgithub.RefusedText(name, "owner/config-repo")) {
				t.Fatal(notices[0])
			}
			if strings.Contains(strings.Join(msgs, "\n"), "GITHUB-SAYS") {
				t.Fatal("a message shows GitHub's text")
			}
		})
	}
}

// The refused-token notice comes again after a day, while the token is
// still refused, and not after an accepted post.
func TestGitHubRefusedNoticeOnceADay(t *testing.T) {
	f := newGH(t, "", "")
	f.srv.Answer = func(fakegh.Call) (int, string) { return 401, "" }
	f.applyNew("one")
	f.outbox()
	f.deliver()
	notices := func() int {
		f.run()
		n := 0
		for _, m := range f.outbox() {
			if m.Kind == spool.KindNotice && strings.Contains(m.Text, sinkgithub.RefusedText(name, "owner/config-repo")) {
				n++
			}
		}
		return n
	}
	if n := notices(); n != 1 {
		t.Fatalf("first: %d", n)
	}
	f.now = f.now.Add(time.Hour)
	f.deliver()
	if n := notices(); n != 0 {
		t.Fatalf("again within a day: %d", n)
	}
	f.now = f.now.Add(25 * time.Hour)
	if n := notices(); n != 1 {
		t.Fatalf("after a day: %d", n)
	}
	f.up()
	f.now = f.now.Add(2 * time.Hour)
	f.deliver()
	f.now = f.now.Add(25 * time.Hour)
	if n := notices(); n != 0 {
		t.Fatal("an accepted post clears the alert")
	}
}

// The fake token never shows in the spool, the state, the events, the
// log, pullgate status, or the environment of the commands. With
// [promotion], the GETs of the promotion rule run too (DESIGN.md
// section 26): first refused, then with a success of every commit.
func TestGitHubTokenNeverShows(t *testing.T) {
	t.Run("posts", func(t *testing.T) { tokenNeverShows(t, "") })
	t.Run("promotion", func(t *testing.T) { tokenNeverShows(t, "\n[promotion]\nfrom = \"test-host\"\n") })
}

func tokenNeverShows(t *testing.T, sections string) {
	f := newGH(t, `on_failure = "rollback"`, sections)
	for _, s := range []string{"check.sh", "summary.sh", "apply.sh", "health.sh"} {
		f.prepend(s, "env >> "+f.ctrl+"/envdump")
	}
	promo := sections != ""
	if promo {
		// Refused, with the token in the answer text.
		f.srv.Answer = func(fakegh.Call) (int, string) { return 401, `{"message": "` + f.token + `"}` }
		f.commit("first", "first", nil)
		if r := f.run(); r != Promoting {
			t.Fatalf("run: %s", r)
		}
		f.outbox()
	}
	f.srv.Answer = func(c fakegh.Call) (int, string) {
		if promo && c.Method == http.MethodGet {
			// A success of every commit in test-host, at once.
			if strings.Contains(c.Path, "/statuses") {
				return 200, `[{"state": "success", "created_at": "2026-11-11T11:00:00Z", "description": "` + f.token + `"}]`
			}
			sha := "0123456789012345678901234567890123456789"
			if _, q, ok := strings.Cut(c.Path, "sha="); ok {
				sha, _, _ = strings.Cut(q, "&")
			}
			return 200, `[{"id": 7, "sha": "` + sha + `", "task": "deploy", "environment": "test-host", "created_at": "2026-11-11T10:00:00Z", "description": "` + f.token + `"}]`
		}
		if strings.HasSuffix(c.Path, "/statuses") {
			return 422, ""
		}
		return 401, ""
	}
	scenario(t, f.fixture, f.deliver)
	if promo && f.state().Applied == "" {
		t.Fatal("the scenario must apply its promoted commits")
	}
	var out bytes.Buffer
	if err := f.env.Status(&out, StatusFlags{}); err != nil {
		t.Fatal(err)
	}
	f.srv.Answer = nil
	f.run()
	f.deliver()
	if err := f.env.Status(&out, StatusFlags{}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(f.ctrl, "envdump")); len(b) == 0 || strings.Contains(string(b), f.token) {
		t.Fatal("the environment of the commands shows the token, or was not dumped")
	}
	if strings.Contains(out.String(), f.token) || strings.Contains(f.log.String(), f.token) {
		t.Fatal("status or the log shows the token")
	}
	for _, d := range []string{filepath.Join(f.base, "spool"), f.stateDir()} {
		_ = filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() || strings.HasPrefix(p, f.env.Dir.Repo()) {
				return nil
			}
			if b, _ := os.ReadFile(p); strings.Contains(string(b), f.token) {
				t.Errorf("%s shows the token", p)
			}
			return nil
		})
	}
}

func TestGitHubStatusLine(t *testing.T) {
	f := newGH(t, "", "")
	f.srv.Answer = func(fakegh.Call) (int, string) { return 422, `{"message": "GITHUB-SAYS"}` }
	f.applyNew("one")
	f.deliver()
	var out bytes.Buffer
	if err := f.env.Status(&out, StatusFlags{}); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if !strings.Contains(s, "sink github: 0 waiting") || !strings.Contains(s, "2 dropped") || strings.Contains(s, "GITHUB-SAYS") {
		t.Fatal(s)
	}
	f.down()
	f.applyNew("two")
	f.deliver()
	out.Reset()
	_ = f.env.Status(&out, StatusFlags{})
	if !strings.Contains(out.String(), "HTTP 503") || !strings.Contains(out.String(), "2 waiting") {
		t.Fatal(out.String())
	}
	f.up()
	f.now = f.now.Add(time.Minute)
	f.deliver()
	out.Reset()
	_ = f.env.Status(&out, StatusFlags{})
	if !strings.Contains(out.String(), "sink github: 0 waiting") || strings.Contains(out.String(), "last error") {
		t.Fatal(out.String())
	}
}

type alerter struct{ text string }

func (a alerter) Call(_ context.Context, _, _ string, _, out any) error {
	*(out.(*sink.PublishOut)) = sink.PublishOut{Result: sink.Retry, Reason: "x", Alert: a.text}
	return nil
}

// The alert of any sink reaches Telegram only cleaned, escaped and in
// <code>: never as markup, never as a second line.
func TestSinkAlertIsEscaped(t *testing.T) {
	f := newFixture(t, "", sinkBlock)
	f.applyNew("one")
	f.outbox()
	d := &sink.Deliverer{Cfg: f.env.Cfg, Dir: sink.Dir(f.env.Dir.Path), UID: uint32(os.Geteuid()), Log: f.env.Log,
		Plugin: alerter{text: `<a href="https://evil.example.com">tap</a>` + "\nApply?"}, Now: func() time.Time { return f.now }}
	if err := d.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.run()
	var got []string
	for _, m := range f.outbox() {
		if m.Kind == spool.KindNotice {
			got = append(got, m.Text)
		}
	}
	if len(got) != 1 || strings.Contains(got[0], "<a ") || !strings.Contains(got[0], "&lt;a href=") || strings.Contains(got[0], "Apply?") || !strings.Contains(got[0], "⚠ <code>sink hooks: ") {
		t.Fatalf("%q", got)
	}
}
