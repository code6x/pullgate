package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/testgit"
)

func withSystemd(t *testing.T, v int, err error) {
	t.Helper()
	old := systemdVersion
	systemdVersion = func(context.Context) (int, error) { return v, err }
	t.Cleanup(func() { systemdVersion = old })
}

// untouched fails when bootstrap wrote a file or a folder, made a user or
// ran systemctl or doctor.
func (f *setupFx) untouched() {
	f.t.Helper()
	f.nothingWritten()
	for _, d := range []string{f.o.Setup.StateDir, f.o.Setup.SpoolDir} {
		if _, err := os.Lstat(d); err == nil {
			f.t.Fatalf("%s was made", d)
		}
	}
	if left, _ := os.ReadDir(f.etc); len(left) != 0 {
		f.t.Fatalf("written to %s: %v", f.etc, left)
	}
	if left, _ := filepath.Glob(filepath.Join(f.o.Setup.UnitDir, "pullgate-*.*")); len(left) != 0 {
		for _, p := range left {
			if !strings.HasSuffix(p, ".d") {
				f.t.Fatalf("a unit was written: %s", p)
			}
		}
	}
	if len(f.added)+len(f.calls)+len(f.doctors) != 0 {
		f.t.Fatalf("users %v, systemctl %v, doctor %v", f.added, f.calls, f.doctors)
	}
	if strings.Contains(f.out.String(), "Pairing:") {
		f.t.Fatal("bootstrap asked for the pairing")
	}
}

// A git that pullgate refuses stops bootstrap before it writes anything
// or asks for the token.
func TestBadGitWritesNothing(t *testing.T) {
	for _, c := range []struct{ name, version, want string }{
		{"too old", "echo 'git version 2.25.1'", "git 2.25.1 is too old"},
		{"no version", "echo junk", "the version of git cannot be read"},
		{"does not run", "exit 1", "git does not run"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newSetupFx(t)
			git := testgit.NewFakeGit(t, c.version)
			err := Run(context.Background(), f.o)
			if err == nil {
				t.Fatal("a bad git was not refused")
			}
			for _, w := range []string{c.want, "git 2.32 or newer", "Fix: install git", "Nothing was written"} {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("no %q in: %v", w, err)
				}
			}
			f.untouched()
			if len(git.Calls()) != git.Asked() {
				t.Fatalf("a bad git ran: %q", git.Calls())
			}
		})
	}
}

// The checks of pullgate add refuse it too, before the question.
func TestPreflightRefusesABadGit(t *testing.T) {
	f := newRecipeFx(t, recipeFiles())
	testgit.NewFakeGit(t, "echo 'git version 2.31.0'")
	if _, err := Preflight(context.Background(), f.o); err == nil || !strings.Contains(err.Error(), "git 2.31.0 is too old") {
		t.Fatalf("preflight: %v", err)
	}
	f.nothingWritten()
	if _, err := os.Lstat(f.versionDir()); err == nil {
		t.Fatal("the recipe was fetched")
	}
}

// On systemd before 239 the drop-ins must be there before bootstrap
// writes the units. It never writes them itself.
func TestOldSystemdNeedsTheDropins(t *testing.T) {
	f := newSetupFx(t)
	f.o.Setup.Units["pullgate-run@.service"] = "[Service]\nSystemCallFilter=@system-service\nSystemCallFilter=~@resources\n"
	withSystemd(t, 237, nil)
	err := Run(context.Background(), f.o)
	if err == nil {
		t.Fatal("systemd 237 with no drop-in was not refused")
	}
	for _, w := range []string{"systemd 237 is older than 239", "log nothing: pullgate-run@.service. Fix: ", "weaker sandbox", "Nothing was written"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("no %q in: %v", w, err)
		}
	}
	f.untouched()

	// With the drop-in it goes on, and leaves the drop-in and the unit as
	// they are.
	d := filepath.Join(f.o.Setup.UnitDir, "pullgate-run@.service.d")
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "[Service]\nSystemCallFilter=\nSystemCallFilter=~@resources\n"
	if err := os.WriteFile(filepath.Join(d, "50-old-systemd.conf"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.pair(); err != nil {
		t.Fatalf("bootstrap: %v\n%s", err, f.out.String())
	}
	if !f.enabled() {
		t.Fatal("the units were not enabled")
	}
	if b, _ := os.ReadFile(filepath.Join(d, "50-old-systemd.conf")); string(b) != body {
		t.Fatalf("the drop-in was changed: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(f.o.Setup.UnitDir, "pullgate-run@.service")); string(b) != f.o.Setup.Units["pullgate-run@.service"] {
		t.Fatalf("the unit was changed: %q", b)
	}
	dirs, _ := filepath.Glob(filepath.Join(f.o.Setup.UnitDir, "*.d", "*"))
	if len(dirs) != 1 {
		t.Fatalf("bootstrap wrote a drop-in: %v", dirs)
	}
}

// A systemd version that cannot be read is left to doctor: when doctor
// calls it a problem, nothing is enabled.
func TestUnknownSystemdIsLeftToDoctor(t *testing.T) {
	f := newSetupFx(t)
	f.problem[true] = 1
	withSystemd(t, 0, errors.New("no answer"))
	if err := f.pair(); err == nil || !strings.Contains(err.Error(), "no unit was enabled") {
		t.Fatalf("bootstrap: %v", err)
	}
	if f.enabled() {
		t.Fatal("a unit was enabled")
	}
}
