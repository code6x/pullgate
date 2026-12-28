//go:build unix

package state

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A journal that nobody can read: the error of the lock names the file that
// root must remove. An apply cannot put anything back.
func TestLockUpdatesWithABadJournal(t *testing.T) {
	base := t.TempDir()
	p := ConfigJournalFile(base)
	for _, d := range []string{filepath.Dir(p), filepath.Join(base, UpdateLock)} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	d := Dir{Path: filepath.Join(base, UpdateLock)}
	for text, want := range map[string]string{
		"{":                          "then remove this file",
		`{"instance":"host-config"}`: "systemctl start pullgate-apply@host-config.service",
	} {
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := d.Lock(false)
		if err == nil {
			_ = f.Close()
			t.Fatalf("%s: the lock was given", text)
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", text, err, want)
		}
	}
}
