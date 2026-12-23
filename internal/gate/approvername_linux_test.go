package gate

import (
	"bytes"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

var fullSHA = regexp.MustCompile(`\b[0-9a-f]{40}\b`)

// showsID says if text holds id outside of the commit SHAs, whose digits
// change in each run and can hold any ID.
func showsID(text, id string) bool {
	return strings.Contains(fullSHA.ReplaceAllString(text, "SHA"), id)
}

func TestShowsID(t *testing.T) {
	const sha = "52d9ffce5ccdd381b332a3d6ad7be111efc3a07e" // it holds 111
	for text, want := range map[string]bool{
		"apply of " + sha + ", by owner":                  false,
		"apply of " + sha + ", by 111":                    true,
		"apply of " + sha + ", by owner (id111)":          true,
		"apply of " + sha + ", by owner on telegram:111,": true,
	} {
		if got := showsID(text, "111"); got != want {
			t.Errorf("showsID(%q) = %v, want %v", text, got, want)
		}
	}
}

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
	// The record is its own file: state.json stays readable by an older
	// pullgate, which refuses unknown fields.
	raw, err := os.ReadFile(f.env.Dir.StateFile())
	if err != nil || strings.Contains(string(raw), "decision") || strings.Contains(string(raw), "owner") {
		t.Fatalf("state.json must not hold the decision: %s %v", raw, err)
	}
	d := f.decision()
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
	if showsID(b.String(), fixtureApprover) {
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
	if d := f.decision(); d == nil || d.Action != "skip" || d.Approver != "owner" {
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
	if d := f.decision(); d != nil {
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

// decision reads the record of the last decision.
func (f *fixture) decision() *state.Decision {
	f.t.Helper()
	d, err := f.env.Dir.LastDecision()
	if err != nil {
		f.t.Fatal(err)
	}
	return d
}

// TestABrokenDecisionRecordStopsNothing: the record is only a report. A
// broken decision.json is shown by status, names nobody, and the next
// decision writes it again.
func TestABrokenDecisionRecordStopsNothing(t *testing.T) {
	f := newFixture(t, ``, "")
	f.applyNew("one")
	if err := os.WriteFile(f.env.Dir.DecisionFile(), []byte(`{"action":"apply","x":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := f.env.Status(&b, StatusFlags{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "decision:    the record cannot be read") {
		t.Fatalf("status must say the record is broken:\n%s", b.String())
	}
	a := f.applyNew("two")
	if d := f.decision(); d == nil || d.SHA != a || d.Approver != "owner" {
		t.Fatalf("the next decision writes the record again: %+v", d)
	}
}

// TestAFailedRecordNamesNobody: when root cannot write the record of a
// decision, it removes what is there, so no older record names the
// approver of this decision.
func TestAFailedRecordNamesNobody(t *testing.T) {
	f := newFixture(t, ``, sinkBlock)
	a := f.commit("first", "one", nil)
	f.run()
	q := f.ask()
	// A folder in the place of the file: the write fails.
	if err := os.Mkdir(f.env.Dir.DecisionFile(), 0o700); err != nil {
		t.Fatal(err)
	}
	f.tap(q.Code, "apply")
	if r := f.apply(); r != Applied {
		t.Fatalf("a record that cannot be written stops nothing: %s", r)
	}
	if _, err := os.Stat(f.env.Dir.DecisionFile()); !os.IsNotExist(err) {
		t.Fatalf("the old record must be gone: %v", err)
	}
	if out := f.outbox(); !contains(out, "✅ Applied "+code(a)+".") {
		t.Fatalf("the reply names nobody: %+v", out)
	}
	for _, ev := range queuedEvents(t, f) {
		if ev.Data.Approver != "" {
			t.Fatalf("no event names an approver: %+v", ev.Data)
		}
	}
}

// TestRepliesNameTheApproversOfTheInstance: a reply, a notice and an
// edit carry the IDs of the instance's approvers on the channel, as a
// question does, so a channel with private_chats sends them only to
// those approvers (code6x/pullgate#164).
func TestRepliesNameTheApproversOfTheInstance(t *testing.T) {
	f := newFixture(t, ``, "")
	f.commit("first", "one", nil)
	f.run()
	f.tap(f.ask().Code, "apply")
	f.apply()
	kinds := map[string]bool{}
	for _, m := range f.outbox() {
		kinds[m.Kind] = true
		if len(m.Approvers) != 1 || m.Approvers[0] != fixtureApprover {
			t.Fatalf("%s must name the approvers of the instance: %+v", m.Kind, m)
		}
	}
	if !kinds[spool.KindReply] {
		t.Fatalf("no reply: %v", kinds)
	}
}
