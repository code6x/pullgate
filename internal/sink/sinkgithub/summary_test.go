package sinkgithub

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/sink/sinkgithub/fakegh"
	"github.com/code6x/pullgate/internal/state"
)

// Tests of code6x/pullgate#153: the summary of an apply in the
// description of its last status.

func TestSummaryInTheDescription(t *testing.T) {
	a := strings.Repeat("a", 40)
	good := func() *state.Summary {
		return &state.Summary{Version: 1, OK: 10, Changed: 2, Skipped: 3, ChangedSteps: []string{"CHANGED-NAME"}}
	}
	failed := func(names ...string) *state.Summary {
		s := good()
		s.Failed, s.FailedSteps = len(names), names
		return s
	}
	many := make([]string, state.MaxSummarySteps)
	for i := range many {
		many[i] = fmt.Sprintf("%02d %s", i, strings.Repeat("\u00e9", 90))
	}
	srv := fakegh.New(t)
	in := sink.PublishIn{Settings: settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL})}
	cases := []struct {
		name, event, outcome string
		s                    *state.Summary
		want                 string
	}{
		{"off", sink.Applied, "", nil, DescApplied},
		{"applied", sink.Applied, "", good(), DescApplied + "; " + good().Counts()},
		{"failed", sink.Failed, sink.OutcomeHeld, failed("db : start"), DescHeld + "; " + failed("x").Counts() + ": db : start"},
		{"a fix forward", sink.Broken, sink.OutcomeFixForward, failed("one", "two"), DescFixForwardFailed + "; " + failed("x", "y").Counts() + ": one, two"},
		{"mentions and links", sink.Failed, sink.OutcomeHeld, failed("ask @owner #12 https://x"), DescHeld + "; " + failed("x").Counts() + ": ask _owner _12 https_x"},
		{"a name of two lines", sink.Failed, sink.OutcomeHeld, failed("one\nS3CRET"), DescHeld},
		{"a bad count", sink.Applied, "", &state.Summary{Version: 1, OK: -5}, DescApplied},
		{"another version", sink.Applied, "", &state.Summary{Version: 9, OK: 5}, DescApplied},
		{"too many names", sink.Failed, sink.OutcomeHeld, failed(append(many, "x")...), DescHeld},
		{"another event", sink.RolledBack, "", good(), DescRolledBack},
		{"the start", sink.ApplyStarted, "", good(), DescApplyStarted},
	}
	for _, c := range cases {
		srv.Reset()
		in.Event, in.RemoteID = ev(c.event, c.outcome, a), ""
		in.Event.Data.Summary = c.s
		if out := publish(context.Background(), in, testClient); out.Result != sink.Accepted {
			t.Fatalf("%s: %+v", c.name, out)
		}
		calls := srv.Calls()
		if len(calls) != 2 || calls[1].Body["description"] != c.want {
			t.Errorf("%s: got %+v\nwant %q", c.name, calls, c.want)
		}
		if strings.Contains(fmt.Sprint(calls), "CHANGED-NAME") {
			t.Errorf("%s: a changed name goes to GitHub", c.name)
		}
		for _, k := range calls {
			if k.Auth != "Bearer "+testToken { // fmt.Sprint leaves Auth out
				t.Errorf("%s: another Authorization header than the token", c.name)
			}
		}
	}
	// The longest one is cut to what GitHub takes, for each fixed text.
	for _, d := range Descriptions {
		s := failed(many...)
		s.OK, s.Changed, s.Skipped = 1000000, 1000000, 1000000
		got := withSummary(d, sink.Data{Event: sink.Failed, Summary: s})
		if n := utf8.RuneCountInString(got); n > MaxDescription || !strings.HasPrefix(got, d) || !utf8.ValidString(got) {
			t.Errorf("%d characters: %q", n, got)
		}
	}
}

// TestSummaryThatGitHubRefuses: GitHub refuses the text (422): the status
// goes out with the fixed text. Without a summary, a 422 is one try.
func TestSummaryThatGitHubRefuses(t *testing.T) {
	a := strings.Repeat("a", 40)
	srv := fakegh.New(t)
	in := sink.PublishIn{Settings: settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL})}
	srv.Answer = func(c fakegh.Call) (int, string) {
		if d, _ := c.Body["description"].(string); strings.Contains(d, "; ") {
			return 422, ""
		}
		return 0, ""
	}
	in.Event = ev(sink.Applied, "", a)
	in.Event.Data.Summary = &state.Summary{Version: 1, OK: 1}
	out := publish(context.Background(), in, testClient)
	if got := srv.Steps(); out.Result != sink.Accepted || fmt.Sprint(got) != fmt.Sprint([]string{"create " + a, "success " + a + " " + DescApplied}) {
		t.Fatalf("%+v %q", out, got)
	}
	srv.Reset()
	tries := 0
	srv.Answer = func(c fakegh.Call) (int, string) {
		if c.Body["state"] != nil {
			tries++
			return 422, ""
		}
		return 0, ""
	}
	in.Event = ev(sink.Applied, "", a)
	if out := publish(context.Background(), in, testClient); out.Result != sink.Rejected || tries != 1 {
		t.Fatalf("%+v after %d tries", out, tries)
	}
}
