package state

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/testgit"
)

// TestApplySummaryRecord: every summary that ParseSummary takes can be
// written and read again, also the longest one of "<", which JSON escapes.
func TestApplySummaryRecord(t *testing.T) {
	d := Dir{Path: filepath.Join(testgit.PrivateDir(t), "x")}
	if err := d.Ensure(); err != nil {
		t.Fatal(err)
	}
	if x, err := d.LastApplySummary(); x != nil || err != nil {
		t.Fatalf("no record: %v %v", x, err)
	}
	names := func(n int) string {
		return strings.TrimSuffix(strings.Repeat(`"`+strings.Repeat("<", 90)+`",`, n), ",")
	}
	in := "{" + goodCounts + `,"changed_steps":[` + names(20) + `],"failed_steps":[` + names(20) + `]}`
	s, err := ParseSummary([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	want := ApplySummary{Version: 1, SHA: strings.Repeat("a", 40), Deployment: "d", At: time.Unix(1, 0).UTC(), Summary: *s}
	if err := d.SaveApplySummary(want); err != nil {
		t.Fatal(err)
	}
	got, err := d.LastApplySummary()
	if err != nil || !reflect.DeepEqual(*got, want) {
		t.Fatalf("read again: %+v %v", got, err)
	}
	// A broken record is refused, and the error never quotes it: /status
	// sends the error.
	good, err := os.ReadFile(d.ApplySummaryFile())
	if err != nil {
		t.Fatal(err)
	}
	const secret = "hunter2"
	for old, bad := range map[string]string{
		string(good):                         "{" + secret,
		"}}\n":                               "}}" + secret,
		`"at":"1970`:                         `"at":"` + secret,
		`"version":1,"sha"`:                  `"version":2,"sha"`,
		strings.Repeat("a", 40):              secret,
		`"summary":{"version":1,`:            `"summary":{"version":1,"` + secret + `":1,`,
		`"ok":5,`:                            "",
		`"skipped":0`:                        `"skipped":-1`,
		strings.Repeat(`\u003c`, 90) + `"]}`: `a\n` + secret + `"]}`,
	} {
		b := strings.Replace(string(good), old, bad, 1)
		if b == string(good) {
			t.Fatalf("%q is not in the record", old)
		}
		if err := os.WriteFile(d.ApplySummaryFile(), []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
		if x, err := d.LastApplySummary(); err == nil || x != nil || strings.Contains(err.Error(), secret) {
			t.Errorf("%q instead of %.40q: %+v %v", bad, old, x, err)
		}
	}
	if err := os.WriteFile(d.ApplySummaryFile(), append(good, bytes.Repeat([]byte(" "), maxSummaryRecord)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.LastApplySummary(); err == nil {
		t.Error("a record that is too large is read")
	}
	if err := d.DropApplySummary(); err != nil {
		t.Fatal(err)
	}
	if err := d.DropApplySummary(); err != nil {
		t.Fatalf("no record to remove is no error: %v", err)
	}
}
