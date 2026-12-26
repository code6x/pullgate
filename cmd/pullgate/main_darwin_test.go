package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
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

func TestAsleep(t *testing.T) {
	now := time.Now()
	if slept(now, now.Add(time.Hour)) {
		t.Error("an hour awake, with a long apply, is not a sleep")
	}
	if !asleep(9*time.Hour, time.Second) || asleep(time.Minute, time.Second) {
		t.Error("asleep")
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
	for _, c := range []string{"install-binary", "setup", "start", "stop", "doctor", "status", "agent"} {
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
	if _, err := promptToken(r, &out); err == nil || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("got %v", err)
	}
}
