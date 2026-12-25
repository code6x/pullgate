package sinkgithub

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/sink/sinkgithub/fakegh"
	"github.com/code6x/pullgate/internal/sink/sinktest"
)

// The test binary is the plugin too: "plugin sink-github OP", as
// pullgate runs it.
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == "plugin" && os.Args[2] == "sink-github" {
		Version = "test"
		os.Exit(sink.Serve(context.Background(), &Impl{}, os.Args[3], os.Stdin, os.Stdout, os.Stderr)) //nolint:forbidigo // the test binary is the plugin
	}
	os.Exit(m.Run())
}

const testToken = "github_pat_SINKTEST0123456789"

func tokenFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "x.github-token")
	if err := os.WriteFile(p, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// remote is fakegh as a sinktest.Remote: it records the statuses that
// GitHub took ("STATE SHA DESCRIPTION").
type remote struct {
	srv  *fakegh.Server
	mu   sync.Mutex
	mode string
	stop chan struct{}
}

func newRemote(t *testing.T) *remote {
	r := &remote{srv: fakegh.New(t), stop: make(chan struct{}), mode: sinktest.OK}
	r.srv.Answer = func(fakegh.Call) (int, string) {
		r.mu.Lock()
		m := r.mode
		r.mu.Unlock()
		switch m {
		case sinktest.Fail:
			return 503, ""
		case sinktest.Reject:
			return 422, ""
		case sinktest.Hang:
			select {
			case <-r.stop:
			case <-time.After(4 * time.Second):
			}
			return 503, ""
		}
		return 0, ""
	}
	t.Cleanup(func() { close(r.stop) })
	return r
}

func (r *remote) Mode(m string) {
	r.mu.Lock()
	r.mode = m
	r.mu.Unlock()
}

func (r *remote) Accepted() []string {
	var l []string
	for _, s := range r.srv.Steps() {
		if !strings.HasPrefix(s, "create ") {
			l = append(l, s)
		}
	}
	return l
}

func TestConformance(t *testing.T) {
	r := newRemote(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sinktest.Run(t, sinktest.Harness{
		ID: ID, Program: exe, Args: []string{"plugin", "sink-github"},
		Settings:   map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": r.srv.URL},
		SecretFile: tokenFile(t),
		Remote:     r,
		Data:       sink.Data{SHA: strings.Repeat("2", 40), OldSHA: strings.Repeat("1", 40)},
		Key: func(ev sink.Event) string {
			st, desc, _ := StepOf(ev.Data)
			return st + " " + ev.Data.SHA + " " + desc
		},
	})
	for _, c := range r.srv.All() {
		if c.Auth != "Bearer "+testToken {
			t.Fatalf("auth: %+v", c)
		}
	}
}

func settingsOf(t *testing.T, m map[string]any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func ev(name, outcome, sha string) sink.Event {
	return sink.Event{ID: sink.NewID(), Data: sink.Data{Event: name, Outcome: outcome, SHA: sha, Instance: "config-repo"}}
}

// Each event posts what DESIGN.md section 22 says, on one deployment.
func TestEventMap(t *testing.T) {
	a := strings.Repeat("a", 40)
	cases := []struct {
		event, outcome string
		want           string // "" posts nothing
	}{
		{sink.ApplyStarted, "", "in_progress " + a + " " + DescApplyStarted},
		{sink.RollbackStarted, "", "in_progress " + a + " " + DescRollbackStarted},
		{sink.Applied, "", "success " + a + " " + DescApplied},
		{sink.Applied, sink.OutcomeFixForward, "success " + a + " " + DescFixedForward},
		{sink.Failed, sink.OutcomeRollingBack, "failure " + a + " " + DescRollbackStarts},
		{sink.Failed, sink.OutcomeHeld, "failure " + a + " " + DescHeld},
		{sink.Failed, sink.OutcomeBroken, ""},
		{sink.RolledBack, "", "success " + a + " " + DescRolledBack},
		{sink.Broken, sink.OutcomeRollbackFails, "error " + a + " " + DescBroken},
		{sink.Broken, sink.OutcomeFixForward, "error " + a + " " + DescFixForwardFailed},
		{sink.CutOff, sink.OutcomeStopped, "error " + a + " " + DescCutOff},
		{sink.QuestionSent, "", ""},
		{sink.Approved, "", ""},
		{sink.Skipped, "", ""},
		{sink.Paused, "", ""},
		{sink.Resumed, "", ""},
	}
	srv := fakegh.New(t)
	in := sink.PublishIn{Settings: settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL}), SecretFile: tokenFile(t)}
	for _, c := range cases {
		srv.Reset()
		in.Event, in.RemoteID = ev(c.event, c.outcome, a), ""
		out := (&Impl{}).Publish(context.Background(), in)
		if out.Result != sink.Accepted {
			t.Fatalf("%s(%s): %+v", c.event, c.outcome, out)
		}
		want := []string{}
		if c.want != "" {
			want = []string{"create " + a, c.want}
		}
		if got := srv.Steps(); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("%s(%s): %v, want %v", c.event, c.outcome, got, want)
		}
	}
	for _, d := range Descriptions {
		if len(d) > 140 {
			t.Fatalf("too long for GitHub: %q", d)
		}
	}
}

// TestTheApproverInTheDescription: the deployment of an apply and its
// first status name the approver of the event (code6x/pullgate#164); a
// name that is not of the form of listener.toml, or an approver on
// another event, is left out.
func TestTheApproverInTheDescription(t *testing.T) {
	a := strings.Repeat("a", 40)
	srv := fakegh.New(t)
	in := sink.PublishIn{Settings: settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL}), SecretFile: tokenFile(t)}
	long := strings.Repeat("x", 32)
	cases := []struct {
		event, approver, create, status string
	}{
		{sink.ApplyStarted, "second-admin", "pullgate apply, approved by second-admin", DescApplyStarted + ", approved by second-admin"},
		{sink.ApplyStarted, long, "pullgate apply, approved by " + long, DescApplyStarted + ", approved by " + long},
		{sink.ApplyStarted, "", "pullgate apply", DescApplyStarted},
		{sink.ApplyStarted, "Second Admin", "pullgate apply", DescApplyStarted},
		{sink.ApplyStarted, "123456789\n<b>", "pullgate apply", DescApplyStarted},
		{sink.ApplyStarted, long + "x", "pullgate apply", DescApplyStarted},
		{sink.Applied, "second-admin", "pullgate apply", DescApplied},
		{sink.RollbackStarted, "second-admin", "pullgate rollback", DescRollbackStarted},
	}
	for _, c := range cases {
		srv.Reset()
		in.Event, in.RemoteID = ev(c.event, "", a), ""
		in.Event.Data.Approver = c.approver
		out := (&Impl{}).Publish(context.Background(), in)
		if out.Result != sink.Accepted {
			t.Fatalf("%s %q: %+v", c.event, c.approver, out)
		}
		calls := srv.Calls()
		if len(calls) != 2 || calls[0].Body["description"] != c.create || calls[1].Body["description"] != c.status {
			t.Fatalf("%s %q: %+v", c.event, c.approver, calls)
		}
		if len(c.status) > 140 || len(c.create) > 140 {
			t.Fatalf("too long for GitHub: %q", c.status)
		}
	}
}

// The remote id: a status of a known deployment goes to it; a status
// taken before is not posted again; an id of other settings, or a bad
// one, is rejected and sends nothing.
func TestRemoteID(t *testing.T) {
	a := strings.Repeat("a", 40)
	srv := fakegh.New(t)
	set := map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL}
	in := sink.PublishIn{Settings: settingsOf(t, set), SecretFile: tokenFile(t), Event: ev(sink.ApplyStarted, "", a)}
	o1 := (&Impl{}).Publish(context.Background(), in)
	in.Event, in.RemoteID = ev(sink.Applied, "", a), o1.RemoteID
	o2 := (&Impl{}).Publish(context.Background(), in)
	in.RemoteID = o2.RemoteID
	o3 := (&Impl{}).Publish(context.Background(), in) // sent again
	if o1.Result != sink.Accepted || o2.Result != sink.Accepted || o3.Result != sink.Accepted || o3.RemoteID != o2.RemoteID || !strings.HasSuffix(o2.RemoteID, "/success") {
		t.Fatalf("%+v %+v %+v", o1, o2, o3)
	}
	want := "[create " + a + " in_progress " + a + " " + DescApplyStarted + " success " + a + " " + DescApplied + "]"
	if fmt.Sprint(srv.Steps()) != want {
		t.Fatal(srv.Steps())
	}
	n := len(srv.All())
	set["environment"] = "other-host"
	in.Settings = settingsOf(t, set)
	in.Event = ev(sink.CutOff, sink.OutcomeStopped, a)
	if o := (&Impl{}).Publish(context.Background(), in); o.Result != sink.Rejected || !strings.Contains(o.Reason, "settings changed") {
		t.Fatalf("%+v", o)
	}
	for _, bad := range []string{"12", "x@0123456789abcdef", "12@0123456789abcdef/done", "-1@0123456789abcdef"} {
		in.RemoteID = bad
		if o := (&Impl{}).Publish(context.Background(), in); o.Result != sink.Rejected {
			t.Fatalf("%s: %+v", bad, o)
		}
	}
	if len(srv.All()) != n {
		t.Fatal("a rejected remote id sent something")
	}
}

// The HTTP answers: what is a retry, what is final, and which are a
// refused token (an alert). GitHub's own text never shows.
func TestAnswers(t *testing.T) {
	a := strings.Repeat("a", 40)
	cases := []struct {
		code   int
		on     string // "create" or "status": where the code comes
		result string
		alert  bool
	}{
		{500, "create", sink.Retry, false}, {503, "status", sink.Retry, false}, {429, "create", sink.Retry, false},
		{401, "create", sink.Retry, true}, {403, "status", sink.Retry, true}, {404, "create", sink.Retry, true},
		{404, "status", sink.Rejected, false}, {409, "create", sink.Rejected, false}, {422, "status", sink.Rejected, false},
		{301, "create", sink.Rejected, false}, {418, "create", sink.Rejected, false},
	}
	for _, c := range cases {
		srv := fakegh.New(t)
		srv.Answer = func(call fakegh.Call) (int, string) {
			if strings.HasSuffix(call.Path, "/statuses") == (c.on == "status") {
				return c.code, `{"message": "GITHUB-SAYS"}`
			}
			return 0, ""
		}
		in := sink.PublishIn{Settings: settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL}), SecretFile: tokenFile(t), Event: ev(sink.Applied, "", a)}
		o := (&Impl{}).Publish(context.Background(), in)
		if o.Result != c.result || (o.Alert != "") != c.alert || strings.Contains(o.Reason+o.Alert, "GITHUB-SAYS") || strings.Contains(o.Reason, testToken) || !strings.Contains(o.Reason, fmt.Sprint(c.code)) {
			t.Fatalf("%d on %s: %+v", c.code, c.on, o)
		}
		if c.on == "status" && !strings.Contains(o.RemoteID, "@") {
			t.Fatalf("%d on status: the deployment id must be kept: %+v", c.code, o)
		}
		if c.alert && o.Alert != RefusedText("config-repo", "owner/config-repo") {
			t.Fatal(o.Alert)
		}
	}
	// A 403 that is a rate limit is a retry, not a refused token.
	srv := fakegh.New(t)
	srv.Answer = func(fakegh.Call) (int, string) { return 403, `{"message": "API rate limit exceeded"}` }
	in := sink.PublishIn{Settings: settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL}), SecretFile: tokenFile(t), Event: ev(sink.Applied, "", a)}
	if o := (&Impl{}).Publish(context.Background(), in); o.Result != sink.Retry || o.Alert != "" {
		t.Fatalf("%+v", o)
	}
	// No server: a retry, with no url in the reason.
	srv.Close()
	if o := (&Impl{}).Publish(context.Background(), in); o.Result != sink.Retry || strings.Contains(o.Reason, "127.0.0.1") {
		t.Fatalf("%+v", o)
	}
}

func TestSettings(t *testing.T) {
	tf := tokenFile(t)
	a := strings.Repeat("a", 40)
	for name, s := range map[string]map[string]any{
		"no repository":  {"environment": "example-host"},
		"bad repository": {"repository": "owner/config-repo.git", "environment": "example-host"},
		"dots":           {"repository": "owner/..", "environment": "example-host"},
		"no environment": {"repository": "owner/config-repo"},
		"bad env":        {"repository": "owner/config-repo", "environment": "Example Host"},
		"http api":       {"repository": "owner/config-repo", "environment": "example-host", "api_url": "http://ghe.example.com/api/v3"},
		"user info":      {"repository": "owner/config-repo", "environment": "example-host", "api_url": "https://u:p@ghe.example.com/api/v3"},
		"unknown key":    {"repository": "owner/config-repo", "environment": "example-host", "token": "x"},
	} {
		in := sink.PublishIn{Settings: settingsOf(t, s), SecretFile: tf, Event: ev(sink.Applied, "", a)}
		if o := (&Impl{}).Publish(context.Background(), in); o.Result != sink.Rejected || !strings.Contains(o.Reason, "Fix:") && !strings.Contains(o.Reason, "must be") {
			t.Fatalf("%s: %+v", name, o)
		}
		if o := (&Impl{}).Check(context.Background(), sink.CheckIn{Settings: in.Settings, SecretFile: tf}); o.OK {
			t.Fatalf("%s: check %+v", name, o)
		}
	}
	// A token file that others can read, or with a wrong mode: a retry
	// (the owner can fix it), and nothing is sent.
	for _, mode := range []os.FileMode{0o644, 0o700, 0o640} {
		srv := fakegh.New(t)
		if err := os.Chmod(tf, mode); err != nil {
			t.Fatal(err)
		}
		in := sink.PublishIn{Settings: settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL}), SecretFile: tf, Event: ev(sink.Applied, "", a)}
		if o := (&Impl{}).Publish(context.Background(), in); o.Result != sink.Retry || len(srv.All()) != 0 || strings.Contains(o.Reason, testToken) {
			t.Fatalf("%o: %+v", mode, o)
		}
	}
}

// check: GET of the repo and one deployment, never a post.
func TestCheck(t *testing.T) {
	srv := fakegh.New(t)
	in := sink.CheckIn{Settings: settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL}), SecretFile: tokenFile(t)}
	if o := (&Impl{}).Check(context.Background(), in); !o.OK || !strings.Contains(o.Reason, "read the repo and its deployments") {
		t.Fatalf("%+v", o)
	}
	calls := srv.All()
	if len(calls) != 2 || calls[0].Path != "/repos/owner/config-repo" || calls[1].Path != "/repos/owner/config-repo/deployments?per_page=1" {
		t.Fatalf("%+v", calls)
	}
	for _, c := range calls {
		if c.Method != "GET" || c.Auth != "Bearer "+testToken {
			t.Fatalf("%+v", c)
		}
	}
	srv.Answer = func(fakegh.Call) (int, string) { return 401, `{"message": "GITHUB-SAYS"}` }
	o := (&Impl{}).Check(context.Background(), in)
	if o.OK || !strings.Contains(o.Reason, "HTTP 401: the token is refused") || strings.Contains(o.Reason, "GITHUB-SAYS") || strings.Contains(o.Reason, testToken) {
		t.Fatalf("%+v", o)
	}
	for _, c := range srv.All() {
		if c.Method != "GET" {
			t.Fatalf("check must only GET: %+v", c)
		}
	}
}

// The check of a token file that root reads: owner, mode, not a link, and
// safe folders. Here the test user stands for root.
func TestCheckRootSecret(t *testing.T) {
	me := uint32(os.Geteuid())
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(dir, "x.github-token")
	if err := os.WriteFile(good, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckRootSecret(good, me); err != nil {
		t.Fatal(err)
	}
	open := filepath.Join(dir, "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	inOpen := filepath.Join(open, "x.github-token")
	if err := os.WriteFile(inOpen, []byte(testToken), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	wide := filepath.Join(dir, "wide")
	if err := os.WriteFile(wide, []byte(testToken), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wide, 0o644); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]string{"open folder": inOpen, "link": link, "mode 0644": wide, "relative": "x.github-token", "missing": filepath.Join(dir, "none")} {
		err := CheckRootSecret(p, me)
		if err == nil || !strings.Contains(err.Error(), "Fix:") || strings.Contains(err.Error(), testToken) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := CheckRootSecret(good, me+1); err == nil {
		t.Fatal("a file of another user must be refused")
	}
}
