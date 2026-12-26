package doctor

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/testgit"
)

// A good git and a good systemd: one ok line each.
func TestVersionLines(t *testing.T) {
	f := newFix(t)
	git := testgit.NewFakeGit(t, "echo 'git version 2.32.0'")
	if n := f.run(); n != 0 {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	for _, w := range []string{"ok       git: 2.32.0 (" + git.Path + "): pullgate needs 2.32 or newer\n", "ok       systemd: 255: the units need 239 or newer\n"} {
		if !strings.Contains(f.out.String(), w) {
			t.Fatalf("no %q:\n%s", w, f.out.String())
		}
	}
	// The probe of the repo uses the same answer.
	if n := git.Asked(); n != 1 {
		t.Fatalf("git version ran %d times, want once: %q", n, git.Calls())
	}
}

// A git that is too old, tells no version or does not run: one problem
// with the fix, and no second problem that blames the deploy key.
// /doctor names it too.
func TestBadGit(t *testing.T) {
	for _, c := range []struct{ name, version, want string }{
		{"too old", "echo 'git version 2.25.1'", "PROBLEM  git: git 2.25.1 is too old"},
		{"no version", "echo junk", "PROBLEM  git: the version of git cannot be read"},
		{"does not run", "exit 1", "PROBLEM  git: git does not run"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFix(t)
			git := testgit.NewFakeGit(t, c.version)
			n := f.run()
			out := f.out.String()
			if n != 1 || !strings.Contains(out, c.want) || !strings.Contains(out, "git 2.32 or newer") || !strings.Contains(out, "Fix: install git") {
				t.Fatalf("%d problems, want 1 with %q:\n%s", n, c.want, out)
			}
			if strings.Contains(out, "git cannot read the branch") || !strings.Contains(out, "git and the deploy key not checked: see the problem of git above") {
				t.Fatalf("the repo must not get the blame:\n%s", out)
			}
			if len(git.Calls()) != git.Asked() {
				t.Fatalf("a bad git ran: %q", git.Calls())
			}
			pub := RunPublic(context.Background(), f.o)
			if !strings.Contains(pub, c.want) || strings.Contains(pub, git.Path) {
				t.Fatalf("/doctor:\n%s", pub)
			}
		})
	}
}

const filtered = "[Service]\nExecStart=/x\nSystemCallFilter=@system-service @mount\nSystemCallFilter=~@resources\n"

// On systemd before 239 each unit with @system-service needs the drop-in.
func TestOldSystemd(t *testing.T) {
	f := newFix(t)
	// Only the units of this version count, with their drop-ins.
	f.o.Units = map[string]string{"pullgate-listen.service": filtered, "pullgate-run@.service": filtered, "pullgate-run@.timer": "timer\n"}
	for n, text := range f.o.Units {
		f.write("units/"+n, text, 0o644)
	}
	if n := f.run(); n != 0 || strings.Contains(f.out.String(), "drop-in") {
		t.Fatalf("systemd 255 needs no drop-in: %d problems:\n%s", n, f.out.String())
	}
	withSystemd(t, 239, nil)
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "ok       systemd: 239: ") {
		t.Fatalf("systemd 239: %d problems:\n%s", n, f.out.String())
	}

	withSystemd(t, 238, nil)
	problem := func(units string) {
		t.Helper()
		n := f.run()
		out := f.out.String()
		if n != 1 || !strings.Contains(out, "PROBLEM  systemd: systemd 238 is older than 239 and does not know SystemCallFilter=@system-service") ||
			!strings.Contains(out, "log nothing: "+units+". Fix: ") {
			t.Fatalf("%d problems, want 1 for %s:\n%s", n, units, out)
		}
		if pub := RunPublic(context.Background(), f.o); !strings.Contains(pub, "PROBLEM  systemd: systemd 238") {
			t.Fatalf("/doctor:\n%s", pub)
		}
	}
	problem("pullgate-listen.service, pullgate-run@.service")

	dropin := func(unit, file, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(f.o.UnitDir, unit+".d"), 0o755); err != nil {
			t.Fatal(err)
		}
		f.write("units/"+unit+".d/"+file, body, 0o644)
	}
	good := "[Service]\nSystemCallFilter=\nSystemCallFilter=~@resources\n"
	dropin("pullgate-listen.service", "50-old-systemd.conf", good)
	problem("pullgate-run@.service")
	// Drop-ins that do not help.
	for _, body := range []string{
		"[Service]\n#SystemCallFilter=\nSystemCallFilter=~@resources\n",
		"[Service]\nSystemCallErrorNumber=\n",
		"[Service]\nSystemCallFilter=\nSystemCallFilter=@system-service\n",
	} {
		dropin("pullgate-run@.service", "50-old-systemd.conf", body)
		problem("pullgate-run@.service")
	}
	// Not a .conf file, so systemd does not read it.
	_ = os.Remove(filepath.Join(f.o.UnitDir, "pullgate-run@.service.d", "50-old-systemd.conf"))
	dropin("pullgate-run@.service", "old-systemd", good)
	problem("pullgate-run@.service")
	// A later drop-in that names the group again.
	dropin("pullgate-run@.service", "50-old-systemd.conf", good)
	dropin("pullgate-run@.service", "60-mine.conf", "[Service]\nSystemCallFilter=@system-service\n")
	problem("pullgate-run@.service")
	_ = os.Remove(filepath.Join(f.o.UnitDir, "pullgate-run@.service.d", "60-mine.conf"))

	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "note     systemd: systemd 238 is older than 239") || !strings.Contains(f.out.String(), "weaker sandbox") {
		t.Fatalf("with every drop-in: %d problems:\n%s", n, f.out.String())
	}
}

// A systemd that tells no version is a problem.
func TestSystemdVersionUnknown(t *testing.T) {
	f := newFix(t)
	withSystemd(t, 0, errors.New("no answer"))
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "PROBLEM  systemd: its version cannot be read (no answer)") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
}

// NeedDropin finds every shipped unit with the filter, and only those.
func TestNeedDropinFindsTheShippedUnits(t *testing.T) {
	units := map[string]string{}
	files, err := filepath.Glob("../../contrib/systemd/*")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	want := []string{}
	for _, p := range files {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		units[filepath.Base(p)] = string(b)
		if strings.Contains(string(b), "\nSystemCallFilter=@system-service") {
			want = append(want, filepath.Base(p))
		}
	}
	slices.Sort(want)
	if got := NeedDropin(t.TempDir(), units); !slices.Equal(got, want) || len(got) != 5 {
		t.Fatalf("%q, want %q of %d units", got, want, len(slices.Collect(maps.Keys(units))))
	}
}
