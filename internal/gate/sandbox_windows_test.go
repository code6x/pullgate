package gate

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
)

// The sandbox itself needs SYSTEM: TestWindowsCheckAndSummary tests it in
// the agent.

// TestNotEnded: a run with a process that still runs is a failed run, also
// when the command exited 3 ("nothing to do") or 0.
func TestNotEnded(t *testing.T) {
	still := errors.New("1 processes still run")
	for _, err := range []error{nil, psExit(3)} {
		got := notEnded(still, err)
		if got == nil || exitCode(got) == CheckExitNothing || !strings.Contains(got.Error(), "still run") {
			t.Fatalf("notEnded(%v) = %v", err, got)
		}
	}
	if exitCode(psExit(3)) != CheckExitNothing {
		t.Fatal("exit 3 is not seen")
	}
}

// TestWaitOutput: an output that somebody keeps open ends the wait.
func TestWaitOutput(t *testing.T) {
	drained := make(chan error, 1)
	if err := waitOutput(drained, 20*time.Millisecond); !errors.Is(err, errOutputOpen) {
		t.Fatalf("an open output: %v", err)
	}
	drained <- io.ErrUnexpectedEOF
	if err := waitOutput(drained, time.Minute); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("a closed output: %v", err)
	}
}

// TestSandboxNeedsToken: without a token the command would run as the
// agent, so it does not run.
func TestSandboxNeedsToken(t *testing.T) {
	for _, sb := range []*sandbox{{}, {end: func() error { return nil }}} {
		if err := runInJob(context.Background(), "none.exe", nil, nil, t.TempDir(), io.Discard, sb); err == nil || !strings.Contains(err.Error(), "no token") {
			t.Fatalf("runInJob without a token: %v", err)
		}
	}
	// This test does not run as SYSTEM, so there is no account.
	e := &Env{WindowsRoot: t.TempDir(), Cfg: &config.Instance{Name: "example"}}
	if _, _, err := e.runSandboxed(context.Background(), []string{`C:\none.ps1`}, cmdEnv{}); err == nil {
		t.Fatal("a script outside the protected folder ran")
	}
}
