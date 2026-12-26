//go:build unix

package state

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoadDriftRefusesTrailingData: a drift record with anything after
// the one JSON object is broken, so status and doctor do not show it.
func TestLoadDriftRefusesTrailingData(t *testing.T) {
	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}
	d := Dir{Path: filepath.Join(base, "x")}
	for _, p := range []string{d.Path, d.DriftDir()} {
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.SaveDrift(&Drift{Result: DriftNone, Applied: strings.Repeat("a", 40)}); err != nil {
		t.Fatal(err)
	}
	good, err := os.ReadFile(d.DriftFile())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.LoadDrift(); err != nil {
		t.Fatalf("a good record: %v", err)
	}
	for _, tail := range []string{"]", "}", "{}", "x"} {
		if err := os.WriteFile(d.DriftFile(), append(append([]byte{}, good...), tail...), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := d.LoadDrift(); err == nil || !strings.Contains(err.Error(), "Fix") {
			t.Errorf("a record followed by %q must be refused with a fix: %v", tail, err)
		}
	}
}
