package state

import (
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
	want := ApplySummary{Version: 1, SHA: "abc", Deployment: "d", At: time.Unix(1, 0).UTC(), Summary: *s}
	if err := d.SaveApplySummary(want); err != nil {
		t.Fatal(err)
	}
	got, err := d.LastApplySummary()
	if err != nil || !reflect.DeepEqual(*got, want) {
		t.Fatalf("read again: %+v %v", got, err)
	}
	for _, bad := range []string{"{", `{"version":2}`, `{"version":1,"x":1}`, `{"version":1,"summary":{"ok":0,"changed":1,"failed":0,"skipped":0,"changed_steps":["a\nb"]}}`} {
		if err := os.WriteFile(d.ApplySummaryFile(), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if x, err := d.LastApplySummary(); err == nil || x != nil {
			t.Errorf("a broken record is taken: %s", bad)
		}
	}
	if err := d.DropApplySummary(); err != nil {
		t.Fatal(err)
	}
	if err := d.DropApplySummary(); err != nil {
		t.Fatalf("no record to remove is no error: %v", err)
	}
}
