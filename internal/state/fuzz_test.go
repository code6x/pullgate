package state

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// The fuzz tests of this package (CONTRIBUTING.md, "Fuzz tests"). A command
// of the owner writes these files, and it may hold text of a commit.

// A text and a number of a file that no error may show. The JSON decoder
// quotes a number that is too large.
const (
	fuzzMarker = "example-secret"
	fuzzNumber = "98765432109876543210"
)

var fuzzSummaries = []string{
	`{"version":1,"ok":5,"changed":2,"failed":0,"skipped":1}`,
	`{"version":1,"ok":5,"changed":2,"failed":1,"skipped":1,"changed_steps":["Write the config <&>"],"failed_steps":["Start example.service"]}`,
	``, `{}`, `null`, `[]`, `{"version":1`, "\xff",
	`{"version":2,"ok":5,"changed":2,"failed":0,"skipped":1}`,
	`{"version":1,"ok":-1,"changed":2,"failed":0,"skipped":1}`,
	`{"version":1,"ok":1e9,"changed":2,"failed":0,"skipped":1}`,
	`{"version":1,"ok":5,"changed":2,"failed":0}`,
	`{"version":1,"OK":5,"changed":2,"failed":0,"skipped":1}`,
	`{"version":1,"ok":5,"changed":0,"failed":0,"skipped":1,"changed_steps":["a"]}`,
	`{"version":1,"ok":5,"changed":1,"failed":0,"skipped":1,"changed_steps":["a\nFull: b"]}`,
	`{"version":1,"ok":5,"changed":1,"failed":0,"skipped":1,"changed_steps":["a\u202eb"]}`,
	`{"version":1,"ok":5,"changed":1,"failed":0,"skipped":1,"changed_steps":[" "]}`,
	`{"version":1,"ok":5,"changed":1,"failed":0,"skipped":1,"changed_steps":["` + strings.Repeat("x", 101) + `"]}`,
	`{"version":1,"ok":5,"changed":1,"failed":0,"skipped":1,"changed_steps":["a"` + strings.Repeat(`,"a"`, 20) + `]}`,
	`{"version":1,"ok":5,"changed":2,"failed":0,"skipped":1}{}`,
	`{"version":1,"ok":5,"changed":2,"failed":0,"skipped":1}]`,
	`{"version":1,"ok":5,"changed":2,"failed":0,"skipped":1}` + strings.Repeat(" ", MaxSummaryFile),
	`{"version":1,"ok":5,"changed":2,"failed":0,"skipped":1,"` + fuzzMarker + `":1}`,
	`{"version":1,"ok":"` + fuzzMarker + `","changed":2,"failed":0,"skipped":1}`,
	`{"version":1,"ok":` + fuzzNumber + `,"changed":2,"failed":0,"skipped":1}`,
}

// checkSummary checks the rules of a summary that was taken (DESIGN.md
// section 11).
func checkSummary(t *testing.T, s *Summary) {
	t.Helper()
	for _, n := range []int{s.OK, s.Changed, s.Failed, s.Skipped} {
		if n < 0 || n > 1_000_000 {
			t.Errorf("a count is %d", n)
		}
	}
	if len(s.ChangedSteps) > 20 || len(s.FailedSteps) > 20 {
		t.Errorf("%d and %d names", len(s.ChangedSteps), len(s.FailedSteps))
	}
	for _, n := range append(append([]string{}, s.ChangedSteps...), s.FailedSteps...) {
		if strings.TrimSpace(n) == "" || utf8.RuneCountInString(n) > 100 || strings.ContainsFunc(n, func(r rune) bool { return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) }) {
			t.Errorf("the name %q is not plain text of one line", n)
		}
	}
}

// FuzzApplySummary: a summary file that is taken has only counts and short
// plain names, and its record gives the same summary again. No error shows
// text of the file.
func FuzzApplySummary(f *testing.F) {
	for _, s := range fuzzSummaries {
		f.Add([]byte(s))
	}
	for _, s := range fuzzSummaries[:2] {
		if _, err := ParseSummary([]byte(s)); err != nil {
			f.Fatalf("a good summary is refused: %v", err)
		}
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		s, err := ParseSummary(b)
		if err != nil {
			if strings.Contains(err.Error(), fuzzMarker) || strings.Contains(err.Error(), fuzzNumber) {
				t.Errorf("the error shows text of the file: %v", err)
			}
			return
		}
		if len(b) > 4<<10 || !json.Valid(b) {
			t.Errorf("a file of %d bytes was taken that is too large or not one JSON value", len(b))
		}
		checkSummary(t, s)
		rec, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if len(rec) > maxSummaryRecord-1024 {
			t.Errorf("the record of the summary has %d bytes, more than are read", len(rec))
		}
		again, err := parseSummary(rec)
		if err != nil {
			t.Fatalf("a summary that was taken is refused when it is written again: %v", err)
		}
		norm := func(l []string) []string { return append([]string{}, l...) } // an empty list is no list
		if !reflect.DeepEqual(norm(s.ChangedSteps), norm(again.ChangedSteps)) || !reflect.DeepEqual(norm(s.FailedSteps), norm(again.FailedSteps)) || s.Counts() != again.Counts() {
			t.Errorf("the record gives %+v, want %+v", again, s)
		}
	})
}
