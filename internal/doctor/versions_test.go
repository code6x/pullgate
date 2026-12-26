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

	"github.com/code6x/pullgate/internal/hostcheck"
	"github.com/code6x/pullgate/internal/message"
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

// dropin writes the drop-in file of a unit.
func (f *fix) dropin(unit, file, body string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Join(f.o.UnitDir, unit+".d"), 0o755); err != nil {
		f.t.Fatal(err)
	}
	f.write("units/"+unit+".d/"+file, body, 0o644)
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

	dropin := f.dropin
	good := "[Service]\nSystemCallFilter=\nSystemCallFilter=~@resources\n"
	dropin("pullgate-listen.service", "50-old-systemd.conf", good)
	problem("pullgate-run@.service")
	// Drop-ins that do not help.
	for _, body := range []string{
		"[Service]\n#SystemCallFilter=\nSystemCallFilter=~@resources\n",
		"[Service]\nSystemCallErrorNumber=\n",
		"[Service]\nSystemCallFilter=\nSystemCallFilter=@system-service\n",
		"SystemCallFilter=\nSystemCallFilter=~@resources\n",
		"[Unit]\nSystemCallFilter=\n[Install]\nSystemCallFilter=~@resources\n",
	} {
		dropin("pullgate-run@.service", "50-old-systemd.conf", body)
		problem("pullgate-run@.service")
	}
	// Not a .conf file, so systemd does not read it.
	_ = os.Remove(filepath.Join(f.o.UnitDir, "pullgate-run@.service.d", "50-old-systemd.conf"))
	dropin("pullgate-run@.service", "old-systemd", good)
	problem("pullgate-run@.service")
	// A later drop-in that makes a new list of allowed calls with the group.
	dropin("pullgate-run@.service", "50-old-systemd.conf", good)
	dropin("pullgate-run@.service", "60-mine.conf", "[Service]\nSystemCallFilter=\nSystemCallFilter=@system-service\n")
	problem("pullgate-run@.service")
	_ = os.Remove(filepath.Join(f.o.UnitDir, "pullgate-run@.service.d", "60-mine.conf"))

	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "note     systemd: systemd 238 is older than 239") || !strings.Contains(f.out.String(), "weaker sandbox") {
		t.Fatalf("with every drop-in: %d problems:\n%s", n, f.out.String())
	}
}

// withFiltered gives the host only two units with the filter.
func (f *fix) withFiltered() {
	f.t.Helper()
	f.o.Units = map[string]string{"pullgate-listen.service": filtered, "pullgate-run@.service": filtered}
	for n, text := range f.o.Units {
		f.write("units/"+n, text, 0o644)
	}
}

// On systemd 239 or newer, the drop-ins that still remove the list get one
// note that names each unit and its file: the units work, but with a
// weaker sandbox.
func TestLeftoverDropins(t *testing.T) {
	f := newFix(t)
	f.withFiltered()
	withSystemd(t, 239, nil)
	const weaker = "note     systemd: drop-ins for a systemd older than 239 are still there and make the sandbox of these units weaker for nothing: "
	fix := ". Fix: remove each file from the folder UNIT.d in " + f.o.UnitDir + ", then run systemctl daemon-reload\n"
	f.dropin("pullgate-listen.service", "50-old-systemd.conf", "[Service]\nSystemCallFilter=\nSystemCallFilter=~@resources\n")
	f.dropin("pullgate-run@.service", "50-old-systemd.conf", "[Service]\nSystemCallFilter=\n")
	n := f.run()
	out := f.out.String()
	if n != 0 || !strings.Contains(out, "ok       systemd: 239: ") || !strings.Contains(out, weaker+"pullgate-listen.service (50-old-systemd.conf), pullgate-run@.service (50-old-systemd.conf: blocks nothing at all)"+fix) {
		t.Fatalf("%d problems, want a note:\n%s", n, out)
	}
	if pub := RunPublic(context.Background(), f.o); !strings.Contains(pub, "pullgate-listen.service (50-old-systemd.conf), pullgate-run@.service (50-old-systemd.conf: blocks nothing at all)") {
		t.Fatalf("/doctor:\n%s", pub)
	}

	// The owner removes one; the other keeps its note.
	if err := os.Remove(filepath.Join(f.o.UnitDir, "pullgate-run@.service.d", "50-old-systemd.conf")); err != nil {
		t.Fatal(err)
	}
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), weaker+"pullgate-listen.service (50-old-systemd.conf)"+fix) || strings.Contains(f.out.String(), "at all") {
		t.Fatalf("%d problems, want one note:\n%s", n, f.out.String())
	}
	// A second drop-in that names the group without a reset does not give
	// the list back.
	f.dropin("pullgate-listen.service", "60-back.conf", "[Service]\nSystemCallFilter=@system-service @mount\n")
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), weaker+"pullgate-listen.service (50-old-systemd.conf)"+fix) {
		t.Fatalf("%d problems, want one note:\n%s", n, f.out.String())
	}
	// These are fine: a list of allowed calls that is there again, one of
	// the owner, and a drop-in that keeps the list.
	for _, body := range []string{
		"[Service]\nSystemCallFilter=\nSystemCallFilter=@system-service @mount\n",
		"[Service]\nSystemCallFilter=\nSystemCallFilter=@basic-io @network-io\n",
	} {
		f.dropin("pullgate-listen.service", "60-back.conf", body)
		f.dropin("pullgate-run@.service", "mine.conf", "[Service]\nEnvironment=A=b\nSystemCallFilter=~@debug\n")
		if n := f.run(); n != 0 || strings.Contains(f.out.String(), "note     systemd") {
			t.Fatalf("%d problems, want no note:\n%s", n, f.out.String())
		}
	}
}

// The reply to /doctor keeps only the last lines. The notes of five
// drop-ins that are still there must not push out the problem of git: a
// host that went from Ubuntu 18.04 to 20.04 has both.
func TestLeftoverDropinsDoNotHideTheGitProblem(t *testing.T) {
	f := newFix(t)
	f.o.Units = map[string]string{}
	for _, n := range []string{"pullgate-channel-wake.service", "pullgate-channel@.service", "pullgate-deliver@.service", "pullgate-listen.service", "pullgate-run@.service"} {
		f.o.Units[n] = filtered
		f.write("units/"+n, filtered, 0o644)
		f.dropin(n, "50-old-systemd.conf", "[Service]\nSystemCallFilter=\n")
	}
	withSystemd(t, 245, nil)
	testgit.NewFakeGit(t, "echo 'git version 2.25.1'")
	pub := message.Output(RunPublic(context.Background(), f.o), 40)
	for _, w := range []string{"PROBLEM  git: git 2.25.1 is too old", "drop-ins for a systemd older than 239", "1 problem(s)"} {
		if !strings.Contains(pub, w) {
			t.Errorf("/doctor has no %q:\n%s", w, pub)
		}
	}
}

// On an old systemd, a drop-in with only the empty line lets the unit
// start, but blocks nothing: doctor says it for that unit.
func TestDropinThatRemovesTheWholeFilter(t *testing.T) {
	f := newFix(t)
	f.withFiltered()
	withSystemd(t, 237, nil)
	f.dropin("pullgate-listen.service", "50-old-systemd.conf", "[Service]\nSystemCallFilter=\nSystemCallFilter=~@resources\n")
	f.dropin("pullgate-run@.service", "50-old-systemd.conf", "[Service]\nSystemCallFilter=\n#SystemCallFilter=~@resources\n")
	const whole = "note     systemd: with no line SystemCallFilter=~ after the empty one, the drop-ins of these units block no system call at all: pullgate-run@.service (50-old-systemd.conf). Fix: "
	n := f.run()
	out := f.out.String()
	if n != 0 || !strings.Contains(out, whole) || !strings.Contains(out, "note     systemd: systemd 237 is older than 239") || strings.Contains(out, "for nothing") {
		t.Fatalf("%d problems, want a note for the run unit:\n%s", n, out)
	}
	// It does not hide a unit that has no drop-in.
	if err := os.Remove(filepath.Join(f.o.UnitDir, "pullgate-listen.service.d", "50-old-systemd.conf")); err != nil {
		t.Fatal(err)
	}
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), whole) || !strings.Contains(f.out.String(), "log nothing: pullgate-listen.service. Fix: ") {
		t.Fatalf("%d problems, want 1 and the note:\n%s", n, f.out.String())
	}
}

// The lines count as systemd reads them.
func TestSyscallFilter(t *testing.T) {
	// service: a list of allowed calls names the group. open: nothing is
	// blocked. resets: the text has a reset.
	type want struct{ service, open, resets bool }
	for _, c := range []struct {
		name, text string
		want       want
	}{
		{"the shipped form", filtered, want{true, false, false}},
		{"no line", "[Service]\nExecStart=/x\n", want{false, true, false}},
		{"spaces", " [Service] \n\tSystemCallFilter = \t@mount\t@system-service \n", want{true, false, false}},
		{"no section", "SystemCallFilter=@system-service\n", want{false, true, false}},
		{"another section", "[Unit]\nSystemCallFilter=@system-service\n", want{false, true, false}},
		{"a section that ends", "[Service]\nType=exec\n[Install]\nSystemCallFilter=@system-service\n", want{false, true, false}},
		{"the section twice", "[Service]\n[Unit]\n[Service]\nSystemCallFilter=@system-service\n", want{true, false, false}},
		{"a comment", "[Service]\n#SystemCallFilter=@system-service\n ; SystemCallFilter=\n", want{false, true, false}},
		{"another key", "[Service]\nSystemCallFilters=@system-service\n", want{false, true, false}},
		{"double quotes", "[Service]\nSystemCallFilter=\"@system-service\" @mount\n", want{true, false, false}},
		{"single quotes", "[Service]\nSystemCallFilter='@system-service'\n", want{true, false, false}},
		{"an errno", "[Service]\nSystemCallFilter=@system-service:EPERM\n", want{true, false, false}},
		{"a longer name", "[Service]\nSystemCallFilter=@system-service2\n", want{false, false, false}},
		{"blocked, not allowed", "[Service]\nSystemCallFilter=~@system-service\n", want{false, false, false}},
		{"a continued value", "[Service]\nSystemCallFilter=@mount \\\n  @system-service\n", want{true, false, false}},
		{"a continued key", "[Service]\nSystemCallFilter\\\n=@system-service\n", want{true, false, false}},
		{"a continued value with a comment", "[Service]\nSystemCallFilter=@mount \\\n# why\n@system-service\n", want{true, false, false}},
		{"the next line is a part of this one", "[Service]\nExecStart=/x \\\nSystemCallFilter=@system-service\n", want{false, true, false}},
		{"two backslashes do not continue", "[Service]\nExecStart=/x \\\\\nSystemCallFilter=@system-service\n", want{true, false, false}},
		{"continued at the end of the file", "[Service]\nSystemCallFilter=@system-service \\", want{true, false, false}},
		{"a reset", filtered + "SystemCallFilter=\n", want{false, true, true}},
		{"a reset with spaces", filtered + "SystemCallFilter= \n", want{false, true, true}},
		{"a reset and a ~ line", filtered + "SystemCallFilter=\nSystemCallFilter=~@resources\n", want{false, false, true}},
		{"a reset and an empty ~ line", filtered + "SystemCallFilter=\nSystemCallFilter=~\n", want{false, true, true}},
		{"the first line after a reset sets the type", filtered + "SystemCallFilter=\nSystemCallFilter=~@resources\nSystemCallFilter=@system-service\n", want{false, false, true}},
		{"also an empty ~ line", filtered + "SystemCallFilter=\nSystemCallFilter=~\nSystemCallFilter=@system-service\n", want{false, true, true}},
		{"a block list with no reset", "[Service]\nSystemCallFilter=~@mount\nSystemCallFilter=@system-service\n", want{false, false, false}},
		{"another list of allowed calls", filtered + "SystemCallFilter=\nSystemCallFilter=@basic-io read\n", want{false, false, true}},
		{"a list that allows nothing", filtered + "SystemCallFilter=\nSystemCallFilter=\"\"\n", want{false, false, true}},
		{"a reset, then the group again", filtered + "SystemCallFilter=\nSystemCallFilter=@system-service\n", want{true, false, true}},
		{"a reset in another section", filtered + "[Install]\nSystemCallFilter=\n", want{true, false, false}},
		{"empty quotes are no reset", filtered + "SystemCallFilter=\"\"\n", want{true, false, false}},
		{"a continued line is no reset", filtered + "SystemCallFilter=\\\n~@resources\n", want{true, false, false}},
		{"a line that a backslash hides is no reset", filtered + "Environment=A=b \\\nSystemCallFilter=\n", want{true, false, false}},
	} {
		var f syscallFilter
		resets := f.read(c.text)
		if got := (want{f.service, f.open(), resets}); got != c.want {
			t.Errorf("%s: %+v, want %+v:\n%s", c.name, got, c.want, c.text)
		}
	}
	// A backslash at the end of one file does not reach the next file.
	var f syscallFilter
	f.read(filtered + `Environment=A=b \`)
	if !f.read("[Service]\nSystemCallFilter=\n") || !f.open() {
		t.Errorf("the next file must reset the filter: %+v", f)
	}
	// Nor does its section.
	f.read(filtered)
	if f.read("SystemCallFilter=\n") || !f.service {
		t.Errorf("a file with no section must not count: %+v", f)
	}
}

// TestSystemctlOnlyInBin: Ubuntu 18.04 has only /bin/systemctl. Doctor
// and bootstrap run it from there.
func TestSystemctlOnlyInBin(t *testing.T) {
	d := t.TempDir()
	old := hostcheck.SystemctlPaths
	t.Cleanup(func() { hostcheck.SystemctlPaths = old })
	hostcheck.SystemctlPaths = []string{filepath.Join(d, "usr-bin-systemctl"), filepath.Join(d, "systemctl")}
	if out, err := Systemctl(context.Background(), "is-enabled", "x"); err == nil || out != "no answer" {
		t.Fatalf("no systemctl: %q %v", out, err)
	}
	if err := os.WriteFile(filepath.Join(d, "systemctl"), []byte("#!/bin/sh\necho \"$*\"\necho more\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := Systemctl(context.Background(), "is-enabled", "x"); err != nil || out != "is-enabled x" {
		t.Fatalf("%q %v", out, err)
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
