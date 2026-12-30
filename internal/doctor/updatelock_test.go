package doctor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/state"
)

// TestUpdateLock: doctor says what keeps the lock of the updates from
// everybody, with the fix, also in the reply to /doctor
// (code6x/pullgate#285).
func TestUpdateLock(t *testing.T) {
	journal := func(f *fix, text string) {
		f.t.Helper()
		p := state.ConfigJournalFile(f.o.StateDir)
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, []byte(text), 0o600)); err != nil {
			f.t.Fatal(err)
		}
	}
	updates := func(f *fix) string {
		f.t.Helper()
		d := filepath.Join(f.o.StateDir, state.UpdateLock)
		if err := os.MkdirAll(d, 0o700); err != nil {
			f.t.Fatal(err)
		}
		return d
	}
	for what, c := range map[string]struct {
		do   func(f *fix)
		n    int
		want []string
	}{
		"no folder yet": {func(*fix) {}, 0, []string{"no change of the config of this host was cut off"}},
		"a good folder": {func(f *fix) { updates(f) }, 0, []string{"its folder is safe"}},
		"others can write the folder": {func(f *fix) {
			if err := os.Chmod(updates(f), 0o777); err != nil {
				t.Fatal(err)
			}
		}, 1, []string{"_update is not a folder of root that only root can write. Fix: ", "chmod 700", "an add, a reboot from the chat and a bootstrap do nothing"}},
		"the folder is a link": {func(f *fix) {
			if err := os.Symlink(t.TempDir(), filepath.Join(f.o.StateDir, state.UpdateLock)); err != nil {
				t.Fatal(err)
			}
		}, 1, []string{"_update is not a folder. Fix: ", "remove it"}},
		"the lock is a link": {func(f *fix) {
			if err := os.Symlink("/dev/null", filepath.Join(updates(f), "lock")); err != nil {
				t.Fatal(err)
			}
		}, 1, []string{"lock is not a file", "Fix: "}},
		"a change was cut off": {func(f *fix) { journal(f, `{"instance": "`+name+`"}`) }, 1,
			[]string{"was cut off, and its old files are not back yet", "Fix: run systemctl start pullgate-apply@" + name + ".service"}},
		"a change that runs": {func(f *fix) {
			journal(f, `{"instance": "`+name+`"}`)
			d := state.Dir{Path: filepath.Join(f.o.StateDir, name)}
			if err := d.Ensure(); err != nil {
				t.Fatal(err)
			}
			l, err := d.Lock(false)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = l.Close() })
		}, 0, []string{"a change of the config of this host by " + name + " runs now"}},
		"a command holds the lock": {func(f *fix) {
			l, err := state.Dir{Path: updates(f)}.Lock(false)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = l.Close() })
		}, 0, []string{"note     lock of the updates: a command of pullgate holds it now", "systemctl status pullgate-update.service"}},
		"the folder of the journal is a file": {func(f *fix) {
			if err := os.WriteFile(filepath.Dir(state.ConfigJournalFile(f.o.StateDir)), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, 1, []string{"not a directory. Fix: check the disk"}},
		"a broken journal": {func(f *fix) { journal(f, `{`) }, 1, []string{"cannot be read", "Fix: "}},
	} {
		t.Run(what, func(t *testing.T) {
			f := newFix(t)
			c.do(f)
			if n := f.run(); n != c.n {
				t.Fatalf("%d problems, want %d:\n%s", n, c.n, f.out.String())
			}
			for _, w := range c.want {
				if !strings.Contains(f.out.String(), w) {
					t.Errorf("%q is not in:\n%s", w, f.out.String())
				}
			}
			public := RunPublic(context.Background(), f.o)
			if strings.HasPrefix(c.want[0], "note ") && !strings.Contains(public, c.want[0]) {
				t.Errorf("the note is not in the reply to /doctor:\n%s", public)
			}
			if c.n > 0 && (!strings.Contains(public, "PROBLEM  lock of the updates: ") || !strings.Contains(public, "Until then an add, a reboot from the chat and a bootstrap do nothing")) {
				t.Errorf("the reply to /doctor:\n%s", public)
			}
		})
	}
}
