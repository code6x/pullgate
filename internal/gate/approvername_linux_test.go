package gate

import (
	"bytes"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/spool"
)

// TestTheApproverIsNamed: after a tap, root's "Applied" reply, the
// status, and the events approved and apply_started name the approver
// by the name of its [[approver]], never by its ID (code6x/pullgate#164).
func TestTheApproverIsNamed(t *testing.T) {
	f := newFixture(t, ``, sinkBlock)
	a := f.commit("first", "one", nil)
	f.run()
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r != Applied {
		t.Fatalf("apply: %s", r)
	}
	if out := f.outbox(); !contains(out, "✅ Applied "+code(a)+" by owner.") {
		t.Fatalf("the reply must name the approver: %+v", out)
	}
	d := f.state().Decision
	if d == nil || d.Action != "apply" || d.SHA != a || d.Approver != "owner" || d.Channel == "" || d.At.IsZero() {
		t.Fatalf("the decision in the state: %+v", d)
	}
	var b bytes.Buffer
	if err := f.env.Status(&b, StatusFlags{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "decision:    apply of "+a+", by owner on the channel "+d.Channel+", at ") {
		t.Fatalf("status must show the last decision:\n%s", b.String())
	}
	if strings.Contains(b.String(), fixtureApprover) {
		t.Fatalf("status must not show the ID of the approver:\n%s", b.String())
	}
	seen := 0
	for _, ev := range queuedEvents(t, f) {
		switch ev.Data.Event {
		case sink.Approved, sink.ApplyStarted:
			seen++
			if ev.Data.Approver != "owner" {
				t.Fatalf("%s must name the approver: %+v", ev.Data.Event, ev.Data)
			}
		default:
			if ev.Data.Approver != "" {
				t.Fatalf("%s names an approver: %+v", ev.Data.Event, ev.Data)
			}
		}
	}
	if seen != 2 {
		t.Fatalf("approved and apply_started: %d", seen)
	}
}

// TestASkipIsNamed: the "Skipped" reply, the status and the event skipped
// name the approver.
func TestASkipIsNamed(t *testing.T) {
	f := newFixture(t, ``, sinkBlock)
	a := f.commit("first", "one", nil)
	f.run()
	f.tap(f.ask().Code, "skip")
	if r := f.apply(); r != Skipped {
		t.Fatalf("apply: %s", r)
	}
	if out := f.outbox(); !contains(out, "Skipped "+code(a)+" by owner.") {
		t.Fatalf("the reply must name the approver: %+v", out)
	}
	if d := f.state().Decision; d == nil || d.Action != "skip" || d.Approver != "owner" {
		t.Fatalf("the decision in the state: %+v", d)
	}
	var b bytes.Buffer
	if err := f.env.Status(&b, StatusFlags{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "decision:    skip of "+a+", by owner") {
		t.Fatalf("status must show the last decision:\n%s", b.String())
	}
	evs := queuedEvents(t, f)
	last := evs[len(evs)-1]
	if last.Data.Event != sink.Skipped || last.Data.Approver != "owner" {
		t.Fatalf("skipped must name the approver: %+v", last.Data)
	}
}

// TestARefusedDecisionNamesNobody: a decision of an ID that is no
// [[approver]] writes no decision, and names nobody.
func TestARefusedDecisionNamesNobody(t *testing.T) {
	f := newFixture(t, ``, sinkBlock)
	f.commit("first", "one", nil)
	f.run()
	q := f.ask()
	if err := f.env.Spool.WriteApproval(spool.Approval{QuestionID: q.Code, Action: "apply", Approver: "999"}); err != nil {
		t.Fatal(err)
	}
	f.apply()
	if d := f.state().Decision; d != nil {
		t.Fatalf("a refused decision must not be recorded: %+v", d)
	}
	var b bytes.Buffer
	if err := f.env.Status(&b, StatusFlags{}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "decision:") {
		t.Fatalf("no decision yet:\n%s", b.String())
	}
	for _, ev := range queuedEvents(t, f) {
		if ev.Data.Event == sink.Approved || ev.Data.Approver != "" {
			t.Fatalf("a refused decision sends no approver: %+v", ev.Data)
		}
	}
}
