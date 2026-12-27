package sinkgithub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/sink/sinkgithub/fakegh"
)

const testToken = "github_pat_SINKTEST0123456789"

// testClient is the client of the tests that run on all systems: the
// settings of the event, and testToken in place of a secret file.
func testClient(raw json.RawMessage, _ string) (*Client, error) {
	s, err := parseSettings(raw)
	if err != nil {
		return nil, err
	}
	return &Client{S: s, Token: testToken}, nil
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
	in := sink.PublishIn{Settings: settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL})}
	for _, c := range cases {
		srv.Reset()
		in.Event, in.RemoteID = ev(c.event, c.outcome, a), ""
		out := publish(context.Background(), in, testClient)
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
	in := sink.PublishIn{Settings: settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL})}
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
		out := publish(context.Background(), in, testClient)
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
	in := sink.PublishIn{Settings: settingsOf(t, set), Event: ev(sink.ApplyStarted, "", a)}
	o1 := publish(context.Background(), in, testClient)
	in.Event, in.RemoteID = ev(sink.Applied, "", a), o1.RemoteID
	o2 := publish(context.Background(), in, testClient)
	in.RemoteID = o2.RemoteID
	o3 := publish(context.Background(), in, testClient) // sent again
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
	if o := publish(context.Background(), in, testClient); o.Result != sink.Rejected || !strings.Contains(o.Reason, "settings changed") {
		t.Fatalf("%+v", o)
	}
	for _, bad := range []string{"12", "x@0123456789abcdef", "12@0123456789abcdef/done", "-1@0123456789abcdef"} {
		in.RemoteID = bad
		if o := publish(context.Background(), in, testClient); o.Result != sink.Rejected {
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
		in := sink.PublishIn{Settings: settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL}), Event: ev(sink.Applied, "", a)}
		o := publish(context.Background(), in, testClient)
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
	in := sink.PublishIn{Settings: settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL}), Event: ev(sink.Applied, "", a)}
	if o := publish(context.Background(), in, testClient); o.Result != sink.Retry || o.Alert != "" {
		t.Fatalf("%+v", o)
	}
	// No server: a retry, with no url in the reason.
	srv.Close()
	if o := publish(context.Background(), in, testClient); o.Result != sink.Retry || strings.Contains(o.Reason, "127.0.0.1") {
		t.Fatalf("%+v", o)
	}
}

func TestSettings(t *testing.T) {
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
		in := sink.PublishIn{Settings: settingsOf(t, s), Event: ev(sink.Applied, "", a)}
		if o := publish(context.Background(), in, testClient); o.Result != sink.Rejected || !strings.Contains(o.Reason, "Fix:") && !strings.Contains(o.Reason, "must be") {
			t.Fatalf("%s: %+v", name, o)
		}
		if o := check(context.Background(), sink.CheckIn{Settings: in.Settings}, testClient); o.OK || !strings.Contains(o.Reason, "Fix:") && !strings.Contains(o.Reason, "must be") {
			t.Fatalf("%s: check %+v", name, o)
		}
	}
}

// check: GET of the repo and one deployment, never a post.
func TestCheck(t *testing.T) {
	srv := fakegh.New(t)
	in := sink.CheckIn{Settings: settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL})}
	if o := check(context.Background(), in, testClient); !o.OK || !strings.Contains(o.Reason, "read the repo and its deployments") {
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
	o := check(context.Background(), in, testClient)
	if o.OK || !strings.Contains(o.Reason, "HTTP 401: the token is refused") || strings.Contains(o.Reason, "GITHUB-SAYS") || strings.Contains(o.Reason, testToken) {
		t.Fatalf("%+v", o)
	}
	for _, c := range srv.All() {
		if c.Method != "GET" {
			t.Fatalf("check must only GET: %+v", c)
		}
	}
}

// A redirect is never followed, so the token goes to no other server.
func TestRedirectIsNotFollowed(t *testing.T) {
	other := fakegh.New(t)
	for _, code := range []int{301, 302, 303, 307, 308} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			http.Redirect(w, r, other.URL+r.URL.Path, code)
		}))
		t.Cleanup(srv.Close)
		set := settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL})
		want := fmt.Sprintf("HTTP %d: the repo moved", code)
		o := publish(context.Background(), sink.PublishIn{Settings: set, Event: ev(sink.Applied, "", strings.Repeat("a", 40))}, testClient)
		if o.Result != sink.Rejected || o.RemoteID != "" || !strings.Contains(o.Reason, want) {
			t.Fatalf("%d: %+v", code, o)
		}
		if o := check(context.Background(), sink.CheckIn{Settings: set}, testClient); o.OK || !strings.Contains(o.Reason, want) {
			t.Fatalf("%d: check %+v", code, o)
		}
	}
	if l := other.All(); len(l) != 0 {
		t.Fatalf("a redirect was followed: %+v", l)
	}
}

// An answer that holds the token, in each part that an error of the HTTP
// client could quote: the token never shows. AUTH is the token that the
// server got.
func TestAnswerWithTheToken(t *testing.T) {
	for _, c := range []struct {
		name, raw, result, reason string
	}{
		{"an error", "HTTP/1.1 500 AUTH\r\nX-Echo: AUTH\r\nContent-Length: 0\r\n\r\n", sink.Retry, "HTTP 500"},
		{"a refusal", "HTTP/1.1 422 AUTH\r\nConnection: close\r\n\r\n{\"message\": \"AUTH\"}", sink.Rejected, "HTTP 422"},
		{"in the id", "HTTP/1.1 201 Created\r\nConnection: close\r\n\r\n{\"id\": \"AUTH\"}", sink.Rejected, "no deployment id"},
		{"a bad Location", "HTTP/1.1 302 Found\r\nLocation: http://127.0.0.1/%zz?AUTH\r\nContent-Length: 0\r\n\r\n", sink.Retry, "no answer from GitHub"},
		{"no HTTP", "AUTH\r\n\r\n", sink.Retry, "no answer from GitHub"},
		{"a bad header", "HTTP/1.1 201 Created\r\nAUTH\r\n\r\n", sink.Retry, "no answer from GitHub"},
		{"cut off", "HTTP/1.1 201 Created\r\nContent-Length: 1000\r\n\r\n{\"id\": 7, \"x\": \"AUTH", sink.Retry, "the answer was cut off"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.WriteString(conn, strings.ReplaceAll(c.raw, "AUTH", r.Header.Get("Authorization")))
			_ = conn.Close()
		}))
		t.Cleanup(srv.Close)
		set := settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL})
		o := publish(context.Background(), sink.PublishIn{Settings: set, Event: ev(sink.Applied, "", strings.Repeat("a", 40))}, testClient)
		k := check(context.Background(), sink.CheckIn{Settings: set}, testClient)
		if strings.Contains(fmt.Sprintf("%+v %+v", o, k), testToken) {
			t.Fatalf("%s: the answer shows the token", c.name)
		}
		if o.Result != c.result || o.RemoteID != "" || !strings.Contains(o.Reason, c.reason) || k.OK {
			t.Fatalf("%s: %+v, check %+v", c.name, o, k)
		}
	}
}

// An answer is read up to 64 KiB: the id of a longer one is not taken,
// and no status is sent.
func TestAnswerThatIsTooLong(t *testing.T) {
	for _, size := range []int{maxAnswer, maxAnswer + 1, 1 << 20} {
		srv := fakegh.New(t)
		srv.Answer = func(c fakegh.Call) (int, string) {
			if strings.HasSuffix(c.Path, "/statuses") {
				return 0, ""
			}
			return 201, `{"id": 7}` + strings.Repeat(" ", size-len(`{"id": 7}`))
		}
		in := sink.PublishIn{Settings: settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL}), Event: ev(sink.Applied, "", strings.Repeat("a", 40))}
		o, n := publish(context.Background(), in, testClient), len(srv.All())
		if size <= maxAnswer {
			if o.Result != sink.Accepted || !strings.HasPrefix(o.RemoteID, "7@") || n != 2 {
				t.Fatalf("%d bytes: %+v after %d calls", size, o, n)
			}
			continue
		}
		if o.Result != sink.Rejected || o.RemoteID != "" || !strings.Contains(o.Reason, "too large") || n != 1 {
			t.Fatalf("%d bytes: %+v after %d calls", size, o, n)
		}
	}
}
