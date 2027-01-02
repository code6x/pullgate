package spool

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// The fuzz tests of this package (CONTRIBUTING.md, "Fuzz tests"). The user of
// the listener can write anything into the files that root reads here.

// A good question ID, and the content of good files of the listener.
const (
	fuzzCode     = "abcdefghijklmnopqrstuv"
	fuzzApproval = `{"question_id":"` + fuzzCode + `","action":"apply","approver":"111"}`
	fuzzPause    = `{"command":"pause","approvers":["111"]}` + "\n"
	fuzzCheck    = `{"command":"check","approvers":["111"]}` + "\n"
	fuzzResume   = `{"command":"resume","approvers":["333","111"]}` + "\n"
)

// fuzzContents are start inputs: what the listener writes, and what it
// never writes.
var fuzzContents = []string{
	fuzzApproval, fuzzCheck, fuzzPause, fuzzResume, ReceiptSent, ReceiptFailed, "", "{}", "null", "[]", "\xff\x00",
	`{"question_id":"` + fuzzCode + `","action":"skip","approver":"111","evidence":{"credential_id":"QQ","signature":"<&>"}}`,
	strings.Replace(fuzzApproval, `"apply"`, `"run"`, 1),
	strings.Replace(fuzzApproval, `"111"`, `"1 1"`, 1),
	strings.Replace(fuzzApproval, `"111"`, `"111","level":"signed"`, 1),
	strings.Replace(fuzzApproval, fuzzCode, "short", 1),
	fuzzApproval + fuzzApproval, fuzzApproval + "} x", fuzzApproval + "]",
	strings.Replace(fuzzApproval, "}", `,"evidence":"`+strings.Repeat("x", MaxApproval)+`"}`, 1),
	strings.Replace(fuzzCheck, "{", "{ ", 1),
	strings.Replace(fuzzCheck, "command", "Command", 1),
	strings.Replace(fuzzCheck, "check", "reboot", 1),
	strings.Replace(fuzzCheck, "check", "rm", 1),
	strings.Replace(fuzzCheck, `["111"]`, `["111","111"]`, 1),
	strings.Replace(fuzzCheck, `["111"]`, `[]`, 1),
	strings.Replace(fuzzCheck, `["111"]`, `["1\n1"]`, 1),
	`{"command":"check","approvers":["1"` + strings.Repeat(`,"1"`, 40) + `]}`,
	fuzzCheck + fuzzCheck,
	"sent\nsent\n", "sent",
}

// safeID says whether an approver ID is 1 to 128 characters that cannot
// break a log line.
func safeID(s string) bool {
	return s != "" && len(s) <= 128 && !strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r >= 0x7f })
}

// FuzzParse: what the parsers of root take has only the values of the fixed
// lists, and is taken again as it is when root writes it back.
func FuzzParse(f *testing.F) {
	for _, s := range fuzzContents {
		f.Add([]byte(s))
	}
	for _, s := range []string{fuzzCheck, fuzzPause, fuzzResume} {
		if _, err := ParseCommand([]byte(s)); err != nil {
			f.Fatalf("a good request is refused: %v", err)
		}
	}
	if _, err := ParseApproval([]byte(fuzzApproval)); err != nil {
		f.Fatalf("a good decision is refused: %v", err)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		if c, err := ParseCommand(b); err == nil {
			if !slices.Contains([]string{"check", "status", "pause", "resume", "ask_again", "update", "doctor", "reapply", "reboot", "add", "host"}, c.Command) {
				t.Errorf("an unknown command %q", c.Command)
			}
			seen := map[string]bool{}
			for _, a := range c.Approvers {
				if !safeID(a) || seen[a] {
					t.Errorf("a bad approver, or one twice: %q", c.Approvers)
				}
				seen[a] = true
			}
			if len(seen) == 0 || len(seen) > 32 {
				t.Errorf("%d approvers", len(seen))
			}
			if out, err := json.Marshal(c); err != nil || !bytes.Equal(bytes.TrimSuffix(b, []byte("\n")), out) {
				t.Errorf("%q was taken, but it is not the exact form %q (%v)", b, out, err)
			}
		}
		a, err := ParseApproval(b)
		if err != nil {
			return
		}
		if (a.Action != "apply" && a.Action != "skip") || len(a.QuestionID) != 22 || !safeID(a.Approver) {
			t.Errorf("a bad decision was taken: %+v", a)
		}
		if !json.Valid(b) {
			t.Errorf("a decision with more data after it was taken: %q", b)
		}
		out, err := json.Marshal(a)
		if err != nil {
			t.Fatalf("a decision that was taken cannot be written back: %v", err)
		}
		again, err := ParseApproval(out)
		if err != nil {
			t.Fatalf("a decision that was taken is refused when it is written back: %v", err)
		}
		if out2, err := json.Marshal(again); err != nil || !bytes.Equal(out, out2) {
			t.Errorf("a decision that was written back is another one: %q, %q", out, out2)
		}
	})
}
