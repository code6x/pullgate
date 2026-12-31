package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/hostcheck"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/testgit"
)

func runArgs(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestVersionForms(t *testing.T) {
	old := version
	version = "1.2.3"
	t.Cleanup(func() { version = old })
	cases := [][]string{
		{"version"},
		{"--version"},
		{"-version"},
		{"--config-dir", "/x", "--version"},
		{"--config-dir=/x", "--state-dir", "/y", "--spool-dir", "/z", "-version"},
		// --version wins over a command: it reads no config.
		{"--version", "run", "example"},
	}
	for _, args := range cases {
		code, out, errOut := runArgs(t, args...)
		if code != 0 || out != "pullgate 1.2.3\n" || errOut != "" {
			t.Errorf("pullgate %v: exit %d, stdout %q, stderr %q; want exit 0, stdout %q, no stderr",
				args, code, out, errOut, "pullgate 1.2.3\n")
		}
	}
}

func TestVersionDeny(t *testing.T) {
	cases := [][]string{
		{"--version=maybe"},           // not a bool
		{"--versions"},                // unknown flag
		{"--config-dir", "--version"}, // --version is the value of --config-dir, no command
		// --version is a global flag: after a command it is an unknown argument.
		{"run", "example", "--version"},
		{"status", "example", "--version"},
		{"listen", "--version"},
	}
	for _, args := range cases {
		code, out, errOut := runArgs(t, args...)
		if code != 64 || out != "" || !strings.Contains(errOut, "pullgate --help") {
			t.Errorf("pullgate %v: exit %d, stdout %q, stderr %q; want exit 64, no stdout, a hint", args, code, out, errOut)
		}
	}
	// --version=false is no version request: a command is still needed.
	code, out, _ := runArgs(t, "--version=false")
	if code != 64 || out != "" {
		t.Errorf("pullgate --version=false: exit %d, stdout %q; want exit 64, no stdout", code, out)
	}
}

func TestHelpListsVersion(t *testing.T) {
	for _, h := range []string{"--help", "-h"} {
		code, out, _ := runArgs(t, h)
		if code != 0 {
			t.Fatalf("pullgate %s: exit %d, want 0", h, code)
		}
		if !strings.Contains(out, "--version") || !strings.Contains(out, "\n  version") {
			t.Errorf("pullgate %s does not list --version and version:\n%s", h, out)
		}
	}
}

func TestDoctorArgs(t *testing.T) {
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"doctor", "Bad_Name"}, 64, "not an instance name"},
		{[]string{"doctor", "--nope"}, 64, "unknown arguments"},
		{[]string{"doctor", "a", "b"}, 64, "unknown arguments"},
		{[]string{"_doctor-read"}, 64, "takes one path"},
	} {
		code, _, errOut := runArgs(t, c.args...)
		if code != c.code || !strings.Contains(errOut, c.want) {
			t.Errorf("pullgate %v: exit %d, stderr %q; want %d and %q", c.args, code, errOut, c.code, c.want)
		}
	}
	if os.Geteuid() != 0 {
		code, _, errOut := runArgs(t, "doctor", "config-repo", "--telegram")
		if code != 1 || !strings.Contains(errOut, "must run as root") {
			t.Errorf("doctor as a user: exit %d, stderr %q", code, errOut)
		}
	}
}

func TestRecipeArgs(t *testing.T) {
	u := "https://github.com/o/r/releases/download/v1.2.3/f.tar.gz"
	for _, args := range [][]string{{"recipe"}, {"recipe", "use", "x"}, {"recipe", "fetch", u, "--nope"},
		{"recipe", "fetch", u, "--verifier="}, {"recipe", "fetch", u, "--verifier", "not an id"},
		{"recipe", "fetch", u, "--verifier", "code6x.pullgate/verify-gh", "--gh", "/usr/bin/gh"},
		{"recipe", "fetch", u, "--source", "not an id"},
		{"recipe", "fetch", "https://git.example.com/o/r/releases/download/v1.2.3/f.tar.gz"},
		{"recipe", "fetch", "f.tar.gz", "--base", "https://git.example.com", "--project", "o/r", "--version", "1.2.3"},
		{"recipe", "fetch", "f.tar.gz", "--source", "example.tools/source-x", "--base", "https://git.example.com", "--project", "o/r"},
		{"recipe", "fetch", "f.tar.gz", "--source", "example.tools/source-x", "--base", "http://git.example.com", "--project", "o/r", "--version", "1.2.3"},
		{"recipe", "fetch", "f.tar.gz", "--source", "example.tools/source-x", "--base", "https://git.example.com", "--project", "o", "--version", "1.2.3"},
		{"recipe", "fetch", "../f.tar.gz", "--source", "example.tools/source-x", "--base", "https://git.example.com", "--project", "o/r", "--version", "1.2.3"}} {
		if code, _, _ := runArgs(t, args...); code != 64 {
			t.Errorf("pullgate %v: exit %d, want 64", args, code)
		}
	}
	if os.Geteuid() != 0 {
		code, _, errOut := runArgs(t, "recipe", "fetch", "https://github.com/o/r/releases/download/v1.2.3/f.tar.gz")
		if code != 1 || !strings.Contains(errOut, "must run as root") {
			t.Errorf("recipe fetch as a user: exit %d, stderr %q", code, errOut)
		}
	}
}

// TestVerifyReleaseArgs: wrong arguments are a usage error, and a file
// that is not a release tarball is refused before gh runs.
func TestVerifyReleaseArgs(t *testing.T) {
	for _, args := range [][]string{{"verify-release"}, {"verify-release", "--file", "/x"},
		{"verify-release", "--file", "/x", "--bundle", "/y"}, {"verify-release", "--file", "/x", "--bundle", "/y", "--sha256", "z", "extra"},
		{"verify-release", "--nope"}} {
		if code, _, _ := runArgs(t, args...); code != 64 {
			t.Errorf("pullgate %v: exit %d, want 64", args, code)
		}
	}
	code, out, errOut := runArgs(t, "verify-release", "--file", "/nonexistent/recipe.tar.gz", "--bundle", "/nonexistent/b.json",
		"--sha256", strings.Repeat("0", 64), "--gh", "/nonexistent/gh")
	if code != 1 || out != "" || !strings.Contains(errOut, "not the name of a Linux tarball") {
		t.Errorf("verify-release of another file: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}

// TestPauseWithoutApprovers: a config that nobody can approve stops run
// and apply (exit 78), but the brake, status --pause, still works
// (DESIGN.md section 30).
func TestPauseWithoutApprovers(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	base := testgit.PrivateDir(t)
	etc, st, sp := filepath.Join(base, "etc"), filepath.Join(base, "state"), filepath.Join(base, "spool")
	for _, d := range []string{etc, st, sp} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	apply := filepath.Join(base, "apply.sh")
	if err := os.WriteFile(apply, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := "[repo]\nurl = \"/srv/git/config-repo.git\"\n\n[commands]\napply = [\"" + apply + "\"]\ncheck_user = \"" + u.Username + "\"\n\n[listener]\nuser = \"" + u.Username + "\"\n"
	if err := os.WriteFile(filepath.Join(etc, "x.toml"), []byte("approvers = [\"nobody\"]\n"+cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(etc, "listener.toml"), []byte("owner_id = 1\nchat_id = 1\ninstances = [\"x\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	flags := []string{"--config-dir", etc, "--state-dir", st, "--spool-dir", sp}
	if code, _, errOut := runArgs(t, append(flags, "status", "x", "--pause")...); code != 0 {
		t.Fatalf("status --pause must work without approvers: %d %s", code, errOut)
	}
	for _, cmd := range []string{"run", "apply"} {
		if code, _, errOut := runArgs(t, append(flags, cmd, "x")...); code != 78 || !strings.Contains(errOut, "nobody can approve") {
			t.Fatalf("%s must refuse an instance that nobody can approve: %d %s", cmd, code, errOut)
		}
	}
}

// TestAutoWithoutListener: a host with no listener.toml has no bot. An
// instance in auto mode asks nothing, so it fetches and applies there
// (DESIGN.md section 13). Everything else that has no approver still stops
// with exit 78, and applies nothing.
func TestAutoWithoutListener(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	syscall.Umask(0o022) // as run does; git makes the remote before it
	base := testgit.PrivateDir(t)
	etc, st, sp := filepath.Join(base, "etc"), filepath.Join(base, "state"), filepath.Join(base, "spool")
	for d, m := range map[string]os.FileMode{etc: 0o755, st: 0o711, sp: 0o755} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, m); err != nil {
			t.Fatal(err)
		}
	}
	r := testgit.New(t)
	applied := filepath.Join(base, "applied")
	script := filepath.Join(base, "apply.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"$PULLGATE_SHA\" >> \""+applied+"\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, text string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(etc, name), []byte(text), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(etc, name), mode); err != nil {
			t.Fatal(err)
		}
	}
	instance := func(top string) {
		t.Helper()
		write("x.toml", top+"[repo]\nurl = \""+r.Bare+"\"\n\n[commands]\napply = [\""+script+"\"]\ncheck_user = \""+u.Username+"\"\n\n[listener]\nuser = \""+u.Username+"\"\n", 0o600)
	}
	pullgate := func(cmd ...string) (int, string, string) {
		return runArgs(t, append([]string{"--config-dir", etc, "--state-dir", st, "--spool-dir", sp}, cmd...)...)
	}
	shas := func() string {
		b, err := os.ReadFile(applied)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		return string(b)
	}

	const auto = "mode = \"auto\"\n"
	instance(auto)
	want := ""
	for _, subject := range []string{"first", "second"} {
		sha := r.Commit(subject, map[string]string{"value": subject})
		want += sha + "\n"
		for _, cmd := range []string{"run", "apply"} {
			if code, _, errOut := pullgate(cmd, "x"); code != 0 {
				t.Fatalf("%s of the %s commit without listener.toml: exit %d\n%s", cmd, subject, code, errOut)
			}
		}
		if shas() != want {
			t.Fatalf("applied %q, want %q", shas(), want)
		}
		if code, out, errOut := pullgate("status", "x"); code != 0 || !strings.Contains(out, sha) || strings.Contains(errOut, "nobody can approve") {
			t.Fatalf("status after the %s commit: exit %d\n%s%s", subject, code, out, errOut)
		}
	}
	// No bot reads messages, so none waits there for a later one.
	if err := filepath.WalkDir(sp, func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			t.Errorf("a file in the spool of a host with no bot: %s", p)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// The brake works there too, and a resume in the inbox does not lift it:
	// nobody may send one. Not even the pause of a chat, which a bot could.
	r.Commit("while it is paused", map[string]string{"value": "3"})
	dir := state.Dir{Path: filepath.Join(st, "x")}
	for name, pause := range map[string]func() error{
		"root": func() error { return dir.Pause("by root") },
		"chat": func() error { return dir.Pause(state.ChannelPause + "2026-11-11 12:00 UTC") },
	} {
		if err := pause(); err != nil {
			t.Fatal(err)
		}
		if dir.ChannelPaused(uint32(os.Geteuid())) != (name == "chat") {
			t.Fatalf("%s: not the pause this test needs", name)
		}
		if err := (spool.Dirs{Base: sp, Name: "x"}).WriteRequest(spool.RequestResume, "1"); err != nil {
			t.Fatal(err)
		}
		for _, cmd := range []string{"run", "apply"} {
			if code, _, errOut := pullgate(cmd, "x"); code != 0 {
				t.Fatalf("%s: %s of a paused instance: exit %d\n%s", name, cmd, code, errOut)
			}
		}
		if shas() != want || dir.PauseReason() == "" {
			t.Fatalf("%s: a paused instance went on: applied %q, want %q", name, shas(), want)
		}
		if code, _, errOut := pullgate("status", "x", "--resume"); code != 0 {
			t.Fatalf("status --resume: exit %d\n%s", code, errOut)
		}
	}

	// Off works with no file too: nothing is applied.
	instance("mode = \"off\"\n")
	for _, cmd := range []string{"run", "apply"} {
		if code, _, errOut := pullgate(cmd, "x"); code != 0 || shas() != want {
			t.Fatalf("%s in off mode: exit %d, applied %q\n%s", cmd, code, shas(), errOut)
		}
	}
	// A commit waits, approved by auto mode, and nobody may apply it in any
	// of these.
	good := "owner_id = 1\nchat_id = 1\ninstances = [\"x\"]\n"
	listener := filepath.Join(etc, "listener.toml")
	noBot := func() {
		t.Helper()
		for _, p := range []string{listener, filepath.Join(etc, "bot-token"), st + "-listener", filepath.Join(st, "bootstrap-owned.json")} {
			if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
		}
	}
	for _, c := range []struct {
		name, instance string
		listener       func()
		want           string
	}{
		{"ask", "", nil, `mode = "ask"`},
		{"approvers", auto + "approvers = [\"owner\"]\n", nil, "approvers"},
		{"the level signed", auto + "approval_level = \"signed\"\n", nil, `approval_level = "signed"`},
		{"a sink", auto + "[[sink]]\nname = \"hooks\"\nplugin = \"code6x.pullgate/sink-http\"\n[sink.settings]\nurl = \"https://hooks.example.com/x\"\n", nil, "needs it for [[sink]]"},
		{"the token of a bot is left", auto, func() { write("bot-token", "", 0o600) }, "bot-token is there"},
		{"the state of a listener is left", auto, func() { _ = os.Mkdir(st+"-listener", 0o700) }, "state-listener is there"},
		{"the record of bootstrap is left", auto, func() { _ = os.WriteFile(filepath.Join(st, "bootstrap-owned.json"), nil, 0o600) }, "bootstrap-owned.json is there"},
		{"a broken file", auto, func() { write("listener.toml", "owner_id", 0o600) }, "TOML"},
		{"an empty file", auto, func() { write("listener.toml", "", 0o600) }, "listener.toml"},
		{"a file that all can write", auto, func() { write("listener.toml", good, 0o666) }, "listener.toml"},
		{"an unknown key", auto, func() { write("listener.toml", good+"nope = 1\n", 0o600) }, "nope"},
		{"a folder", auto, func() { _ = os.Mkdir(listener, 0o700) }, "listener.toml"},
		{"a link to nowhere", auto, func() { _ = os.Symlink(filepath.Join(etc, "gone"), listener) }, "listener.toml"},
		{"a link to a good file", auto, func() {
			write("real", good, 0o600)
			_ = os.Symlink(filepath.Join(etc, "real"), listener)
		}, "listener.toml"},
	} {
		t.Run(c.name, func(t *testing.T) {
			noBot()
			_ = os.Remove(applied)
			instance(auto)
			if code, _, errOut := pullgate("run", "x"); code != 0 {
				t.Fatalf("run before the change: exit %d\n%s", code, errOut)
			}
			// The state holds codes, so it is never printed.
			if s, err := dir.Load(); err != nil || s.Open() == nil || !s.Open().Auto {
				t.Fatalf("no automatic apply waits before the change: %v", err)
			}
			instance(c.instance)
			if c.listener != nil {
				c.listener()
			}
			for _, cmd := range []string{"apply", "run"} {
				if code, _, errOut := pullgate(cmd, "x"); code != 78 || !strings.Contains(strings.ReplaceAll(errOut, `\"`, `"`), c.want) {
					t.Errorf("%s: exit %d, want 78 and %q\n%s", cmd, code, c.want, errOut)
				}
			}
			if shas() != "" {
				t.Errorf("applied %q", shas())
			}
		})
	}
	// The same approval works when the host is as before.
	noBot()
	instance(auto)
	if code, _, errOut := pullgate("apply", "x"); code != 0 || strings.Count(shas(), "\n") != 1 {
		t.Errorf("apply after all of these: exit %d, applied %q\n%s", code, shas(), errOut)
	}
}

// TestNotInInstances: no channel serves an instance that a good listener.toml
// does not list (DESIGN.md section 13). In auto mode it works, and its
// messages are in the journal; an instance that asks stops with the fix. A
// listener.toml that is broken or away is never read as "not in the list".
func TestNotInInstances(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	syscall.Umask(0o022) // as run does; git makes the remote before it
	base := testgit.PrivateDir(t)
	etc, st, sp := filepath.Join(base, "etc"), filepath.Join(base, "state"), filepath.Join(base, "spool")
	for d, m := range map[string]os.FileMode{etc: 0o755, st: 0o711, sp: 0o755} {
		if err := errors.Join(os.Mkdir(d, 0o700), os.Chmod(d, m)); err != nil {
			t.Fatal(err)
		}
	}
	r := testgit.New(t)
	applied, script, drift := filepath.Join(base, "applied"), filepath.Join(base, "apply.sh"), filepath.Join(base, "drift.sh")
	write := func(p, text string, mode os.FileMode) {
		t.Helper()
		if err := errors.Join(os.WriteFile(p, []byte(text), mode), os.Chmod(p, mode)); err != nil {
			t.Fatal(err)
		}
	}
	write(script, "#!/bin/sh\necho \"$PULLGATE_SHA\" >> \""+applied+"\"\n", 0o700)
	write(drift, "#!/bin/sh\necho 'PLAY a / TASK b'\nexit 1\n", 0o700)
	instance := func(top string) {
		t.Helper()
		write(filepath.Join(etc, "x.toml"), top+"[repo]\nurl = \""+r.Bare+"\"\n\n[commands]\napply = [\""+script+"\"]\ndrift = [\""+drift+"\"]\ncheck_user = \""+u.Username+"\"\n\n[listener]\nuser = \""+u.Username+"\"\n", 0o600)
	}
	listener := func(text string) { t.Helper(); write(filepath.Join(etc, "listener.toml"), text, 0o600) }
	pullgate := func(cmd string, want int, words ...string) {
		t.Helper()
		code, _, errOut := runArgs(t, "--config-dir", etc, "--state-dir", st, "--spool-dir", sp, cmd, "x")
		if code != want {
			t.Fatalf("%s: exit %d, want %d\n%s", cmd, code, want, errOut)
		}
		for _, w := range words {
			if !strings.Contains(errOut, w) {
				t.Errorf("%s: no %q in\n%s", cmd, w, errOut)
			}
		}
	}
	waiting := func() int {
		t.Helper()
		files, err := (spool.Dirs{Base: sp, Name: "x"}).ReadOutbox()
		if err != nil {
			t.Fatal(err)
		}
		return len(files)
	}
	const auto, unlisted = "mode = \"auto\"\n", "owner_id = 1\nchat_id = 1\ninstances = [\"other\"]\n"
	instance(auto)
	listener(unlisted)
	sha := r.Commit("first", map[string]string{"value": "1"})
	pullgate("run", 0)
	pullgate("apply", 0, "listener.toml does not list this instance", "Applied "+sha[:7])
	// Drift goes on also with bad approvers, and leaves no message there.
	instance(auto + "approvers = [\"nobody\"]\n")
	pullgate("drift", 0, "nobody can approve", "listener.toml does not list this instance", "PLAY a / TASK b")
	if b, err := os.ReadFile(applied); err != nil || string(b) != sha+"\n" {
		t.Fatalf("applied %q: %v", b, err)
	}
	if n := waiting(); n != 0 {
		t.Fatalf("%d files in the outbox", n)
	}

	// An old message waits, and a commit that nobody applied.
	if _, err := (spool.Dirs{Base: sp, Name: "x"}).Send(os.Getegid(), spool.Message{Kind: spool.KindNotice, Text: "old"}); err != nil {
		t.Fatal(err)
	}
	r.Commit("second", map[string]string{"value": "2"})
	for name, c := range map[string]struct{ instance, listener, want string }{
		"a broken file":  {auto, "owner_id", "TOML"},
		"an empty list":  {auto, "owner_id = 1\nchat_id = 1\ninstances = []\n", "the list is empty"},
		"bad approvers":  {auto + "approvers = [\"nobody\"]\n", unlisted, "nobody can approve"},
		"no file, a bot": {auto, "", "bot-token is there"},
	} {
		instance(c.instance)
		listener(c.listener)
		if c.listener == "" {
			write(filepath.Join(etc, "bot-token"), "", 0o600)
			if err := os.Remove(filepath.Join(etc, "listener.toml")); err != nil {
				t.Fatal(err)
			}
		}
		pullgate("run", 78, c.want)
		pullgate("apply", 78, c.want)
		if n := waiting(); n != 1 {
			t.Fatalf("%s: %d files in the outbox, want the old one", name, n)
		}
	}

	instance("")
	listener(unlisted)
	pullgate("run", 1, "does not list x in instances", "Fix: add it there")
	pullgate("apply", 0)
	if b, _ := os.ReadFile(applied); string(b) != sha+"\n" {
		t.Fatalf("an instance that asks applied with no tap: %q", b)
	}
	if n := waiting(); n != 0 {
		t.Fatalf("%d files in the outbox", n)
	}
}

// TestRunningState: pullgate approver pair starts a unit again unless it
// was inactive or failed, so also a unit that waits to restart.
func TestRunningState(t *testing.T) {
	d := t.TempDir()
	old := hostcheck.SystemctlPaths
	t.Cleanup(func() { hostcheck.SystemctlPaths = old })
	// Only the second path has a systemctl, as on Ubuntu 18.04.
	prog := filepath.Join(d, "systemctl")
	hostcheck.SystemctlPaths = []string{filepath.Join(d, "usr", "systemctl"), prog}
	if !unitRunning(context.Background(), "x.service") {
		t.Error("a systemctl that does not run must count as running")
	}
	for out, want := range map[string]bool{"active": true, "activating": true, "reloading": true, "deactivating": true, "": true, "inactive": false, "failed": false} {
		body := "#!/bin/sh\n[ \"$*\" = 'show --property=ActiveState x.service' ] || exit 1\necho 'ActiveState=" + out + "'\n"
		if err := os.WriteFile(prog, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		if got := unitRunning(context.Background(), "x.service"); got != want {
			t.Errorf("ActiveState=%s: %v, want %v", out, got, want)
		}
	}
}

// TestIsTerminal: a device that is no terminal (a unit has /dev/null as
// its stdin) is not one. pullgate listener accept needs one.
func TestIsTerminal(t *testing.T) {
	for path, want := range map[string]bool{"/dev/null": false, "/dev/ptmx": true} {
		f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOCTTY, 0)
		if err != nil {
			t.Skip(err)
		}
		if got := isTerminal(f); got != want {
			t.Errorf("%s: %v, want %v", path, got, want)
		}
		_ = f.Close()
	}
}

func TestListenerAcceptUsage(t *testing.T) {
	for _, args := range [][]string{{"listener"}, {"listener", "x"}, {"listener", "accept", "--yes"}} {
		if code, _, _ := runArgs(t, args...); code != 2 && code != 64 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}

// TestListenOnlyForTelegram: pullgate listen, of the units from before
// channel-exec, is the Telegram listener: it does not start for another
// first channel, whose secret and settings it would not know.
func TestListenOnlyForTelegram(t *testing.T) {
	dir := testgit.PrivateDir(t)
	p := filepath.Join(dir, "listener.toml")
	if err := os.WriteFile(p, []byte("instances = [\"config-repo\"]\n[[channel]]\nname = \"room\"\nplugin = \"example.chat/channel-room\"\nsecret_file = \"/etc/pullgate/room-key\"\n[[approver]]\nname = \"owner\"\nchannel = \"room\"\nid = \"@owner:chat.example.com\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := runArgs(t, "listen", "--config", p, "--trust-own-config")
	if code != 78 || !strings.Contains(errOut, "example.chat/channel-room") || !strings.Contains(errOut, "Fix: ") {
		t.Fatalf("exit %d, %s", code, errOut)
	}
}

// TestEveryCommandChecksThePlugins: reboot and add get the check of the
// channel plugins (with none, a refused channel would count), and it
// reads the catalog of this host's config folder. The end-to-end test
// covers run, apply and update.
func TestEveryCommandChecksThePlugins(t *testing.T) {
	dir := testgit.PrivateDir(t)
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "listener.toml"), []byte("instances = [\"config-repo\"]\n[[channel]]\nname = \"room\"\nplugin = \"example.chat/channel-room\"\n[[approver]]\nname = \"owner\"\nchannel = \"room\"\nid = \"@owner:chat.example.com\"\n[updates]\nlistener_user = \""+u.Username+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	log, euid := slog.New(slog.DiscardHandler), uint32(os.Geteuid())
	r, err := rebooter(log, dir, dir, dir, euid)
	if err != nil {
		t.Fatal(err)
	}
	a, err := adder(log, dir, dir, dir, euid, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if r.Still == nil {
		t.Error("reboot does not ask if an update replaced it")
	}
	for name, bad := range map[string]func(*config.Listener) map[string]error{"reboot": r.BadChannels, "add": a.BadChannels} {
		if bad == nil {
			t.Fatalf("%s does not check the plugins of the channels", name)
		}
		if err := bad(r.Cfg)["room"]; err == nil || !strings.Contains(err.Error(), "not in the catalog") {
			t.Fatalf("%s: %v", name, err)
		}
	}
	h, err := hostRunner(log, dir, dir, euid)
	if err != nil || h.Refused == nil {
		t.Fatalf("host-check: %v, refused %v", err, h.Refused)
	}
}

// TestCheckConfigsCommand: what the installed pullgate asks the new one
// before an update (DESIGN.md section 15).
func TestCheckConfigsCommand(t *testing.T) {
	dir := testgit.PrivateDir(t)
	for n, c := range map[string]string{
		"good.toml": "[repo]\nurl = \"/srv/repo.git\"\nbranch = \"main\"\n[commands]\napply = [\"/usr/local/sbin/x\"]\n",
		"bad.toml":  "wach = 1\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if code, out, errOut := runArgs(t, "check-configs", "--config-dir", dir, "--files", "good.toml"); code != 0 || out != "ok\n" {
		t.Errorf("a good config: %d, %q, %q", code, out, errOut)
	}
	if code, out, errOut := runArgs(t, "check-configs", "--config-dir", dir, "--files", "good.toml,bad.toml"); code != 0 || !strings.HasPrefix(out, "refused: ") || !strings.Contains(out, "bad.toml") || !strings.Contains(out, "wach") {
		t.Errorf("a bad config: %d, %q, %q", code, out, errOut)
	}
	if code, out, _ := runArgs(t, "check-configs", "--files", "good.toml"); code != 64 || out != "" {
		t.Errorf("no folder: %d, %q", code, out)
	}
}
