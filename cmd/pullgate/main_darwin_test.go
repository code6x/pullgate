package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDue(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		next time.Time
		want bool
	}{
		{"the first time", time.Time{}, true},
		{"not yet", now.Add(30 * time.Second), false},
		{"now", now, true},
		{"after a long sleep", now.Add(-8 * time.Hour), true},
		{"the clock was set back", now.Add(3 * time.Hour), true},
	} {
		if got := due(now, tc.next, time.Minute); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
	// A time of the clock only: the other one stands still in a sleep.
	if strings.Contains(clock().String(), "m=") {
		t.Error("clock() has the monotonic time")
	}
}

// TestSleeps: an hour awake, with a long apply, is not a sleep. The rest
// needs a clock that goes on while the measured time stands still: a real
// sleep, so only the lookup is tested.
func TestSleeps(t *testing.T) {
	var s sleeps
	now := time.Now()
	s.look(now)
	s.look(now.Add(time.Hour))
	if len(s.spans) != 0 {
		t.Errorf("an hour awake counts as a sleep: %v", s.spans)
	}
	s.last = time.Now()
	from := s.last.Add(-9 * time.Hour)
	s.add(from, from.Add(8*time.Hour))
	if !s.at(from.Add(time.Hour)) || s.at(from.Add(-time.Minute)) || s.at(from.Add(8*time.Hour+time.Minute)) {
		t.Error("the wrong times count as asleep")
	}
}

// TestNeedsRoot: no command that changes or reads root's files runs as
// another user, and the listener does not run as root.
func TestNeedsRoot(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	if os.Geteuid() == 0 {
		if err := listen(context.Background(), t.TempDir(), strings.NewReader("1:x\n"), log); err == nil || !strings.Contains(err.Error(), "must not run as root") {
			t.Fatalf("listen as root: %v", err)
		}
		return
	}
	for _, c := range []string{"install-binary", "setup", "start", "stop", "doctor", "status", "agent", "update-install"} {
		if err := runMacOS(context.Background(), []string{c}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "sudo") {
			t.Errorf("%s: %v", c, err)
		}
	}
	if err := runMacOS(context.Background(), []string{"reboot"}, io.Discard, io.Discard); err == nil {
		t.Error("an unknown command was accepted")
	}
}

// TestTokenNeedsTerminal: the token is never read from a pipe, where it
// could be in the history of a shell.
func TestTokenNeedsTerminal(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = r.Close(), w.Close() }()
	var out bytes.Buffer
	if _, err := promptToken(context.Background(), r, &out); err == nil || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("got %v", err)
	}
}

// TestSetupRefuses: setup stops before it asks for the token.
func TestSetupRefuses(t *testing.T) {
	ok := []string{"--instance", "example", "--repo", "/srv/repo", "--apply", "/srv/apply"}
	for want, extra := range map[string][]string{
		"--api-url takes only": {"--api-url", "https://bot.example.com"},
		"needs --deploy-key":   {"--repo", "ssh://git@git.example.com/example/config.git"},
		"are not complete":     {"--owner-id", "11"},
		"not an ssh url":       {"--repo", "config.git"},
	} {
		err := setup(context.Background(), t.TempDir(), append(slices.Clone(ok), extra...), os.Stdin, io.Discard)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v", extra, err)
		}
	}
	p := t.TempDir() + "/apply"
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readScript(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(p, p+"2"); err != nil {
		t.Fatal(err)
	}
	if _, err := readScript(p + "2"); err == nil {
		t.Error("a link is read")
	}
	if out, err := exec.Command("/bin/chmod", "+a", "everyone allow write", p).CombinedOutput(); err != nil {
		t.Fatalf("chmod: %v %s", err, out)
	}
	if _, err := readScript(p); err == nil {
		t.Error("a script with an ACL is read")
	}
	if out, err := exec.Command("/bin/chmod", "-N", p).CombinedOutput(); err != nil {
		t.Fatalf("chmod: %v %s", err, out)
	}
	if err := os.Chmod(p, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := readScript(p); err == nil {
		t.Error("a script that others can change is read")
	}
}

// TestListenerPID: only the listener of the agent that launchd started.
func TestListenerPID(t *testing.T) {
	const bin = "/Library/pullgate/bin/pullgate"
	const agent, child = "  10     1     0 03:00 " + bin + " agent\n", "  11    10   400 02:00 " + bin + " listen\n"
	for _, c := range []struct{ name, ps, want string }{
		{"both run", "   1     0     0 01-00:00:00 /sbin/launchd\n" + agent + child, "11"},
		{"in another order", child + agent, "11"},
		{"no listener", agent, ""},
		{"no agent", child, ""},
		{"nothing", "", ""},
		{"a listener of another process", agent + "  12     1   501 02:00 " + bin + " listen\n", ""},
		{"an agent of another user", "  10     1   501 02:00 " + bin + " agent\n" + child, ""},
		{"another program", agent + "  11    10   400 02:00 /tmp/pullgate listen\n", ""},
	} {
		got, age := listenerPID(c.ps, bin)
		if got != c.want || (got != "") != (age == "02:00") {
			t.Errorf("%s: %q %q, want %q", c.name, got, age, c.want)
		}
	}
}

func TestCheckAlive(t *testing.T) {
	p := filepath.Join(t.TempDir(), "alive")
	now := time.Now()
	if err := checkAlive(p, now); err == nil {
		t.Error("a listener that never got an answer passed")
	}
	writeAt := func(at time.Time) {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	writeAt(now.Add(-6 * time.Minute))
	if err := checkAlive(p, now); err == nil {
		t.Error("an old answer passed")
	}
	writeAt(now.Add(-2 * time.Minute))
	if err := checkAlive(p, now); err != nil {
		t.Error(err)
	}
}

// TestListenerSettles: a new version counts only when its listener starts
// and is the same process a bit later.
func TestListenerSettles(t *testing.T) {
	for _, tc := range []struct {
		name string
		pids []string // of each look; the last one stays
		err  error
		ok   bool
	}{
		{name: "it runs", pids: []string{"11"}, ok: true},
		{name: "it starts a bit later", pids: []string{"", "", "11"}, ok: true},
		{name: "it never starts", pids: []string{""}},
		{name: "it ends", pids: []string{"11", ""}},
		{name: "it ends and starts again", pids: []string{"11", "12"}},
		{name: "no list of the processes", pids: []string{"11"}, err: errors.New("ps failed")},
	} {
		n := 0
		now := func(context.Context) (string, error) {
			pid := tc.pids[min(n, len(tc.pids)-1)]
			n++
			return pid, tc.err
		}
		if err := listenerSettles(context.Background(), now, 100*time.Millisecond); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := listenerSettles(ctx, func(context.Context) (string, error) { return "11", nil }, time.Minute); !errors.Is(err, context.Canceled) {
		t.Errorf("a shutdown: %v", err)
	}
}
