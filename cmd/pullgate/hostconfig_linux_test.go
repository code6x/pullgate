package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/testgit"
)

// TestEndConfigChange: a run starts the unit of the config instance when a
// change was cut off, and goes on only when the journal is gone.
func TestEndConfigChange(t *testing.T) {
	st := testgit.PrivateDir(t)
	j := state.ConfigJournalFile(st)
	if err := os.Mkdir(filepath.Dir(j), 0o700); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	var units []string
	end := func(cmd, name string, start func() error) error {
		units = nil
		return endConfigChange(context.Background(), log, cmd, name, "/nonexistent", st, uint32(os.Geteuid()), func(_ context.Context, u string) error {
			units = append(units, u)
			return start()
		})
	}
	nothing := func() error { return nil }
	if err := end("run", "example-app", nothing); err != nil || len(units) != 0 {
		t.Fatalf("no journal: %v %v", err, units)
	}
	put := func(s string) {
		if err := os.WriteFile(j, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const good = `{"instance":"host-config","files":[],"baseline":{},"units":[]}`
	put(good)
	for _, c := range [][2]string{{"run", "example-app"}, {"run", "host-config"}, {"apply", "example-app"}, {"drift", "host-config"}} {
		if err := end(c[0], c[1], nothing); err == nil || !strings.Contains(err.Error(), "the journal is still there") {
			t.Fatalf("%v: %v", c, err)
		}
		if len(units) != 1 || units[0] != "pullgate-apply@host-config.service" {
			t.Fatalf("%v: units %q", c, units)
		}
	}
	// The unit put the files back, and then failed for another reason.
	if err := end("run", "example-app", func() error { _ = os.Remove(j); return errors.New("exit 1") }); err != nil {
		t.Fatal(err)
	}
	// The apply of the config instance does it itself.
	put(good)
	if err := end("apply", "host-config", nothing); err != nil || len(units) != 0 {
		t.Fatalf("%v %v", err, units)
	}
	if _, err := os.Lstat(j); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the journal is still there")
	}
	// An apply that is alive holds the lock of its instance until its health
	// ended the change: a second one does not put the old files back.
	put(`{"instance":"host-config","files":[{"name":"listener.toml","old":"eA==","had":true,"mode":384,"gid":-1,"new":""}],"baseline":{},"units":[]}`)
	alive, err := state.Dir{Path: filepath.Join(st, "host-config")}.Lock(false)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() { done <- end("apply", "host-config", nothing) }()
	select {
	case err := <-done:
		t.Fatalf("it did not wait: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := errors.Join(os.Remove(j), alive.Close(), <-done); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"{", `{"instance":""}`, `{"instance":"../x"}`} {
		put(bad)
		if err := end("run", "example-app", nothing); err == nil || len(units) != 0 {
			t.Fatalf("%s: %v %v", bad, err, units)
		}
	}
}

func TestHostConfigCommand(t *testing.T) {
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"nothing":       {nil, "give pullgate host-config"},
		"unknown":       {[]string{"x"}, "give pullgate host-config"},
		"one more":      {[]string{"apply", "--force"}, "give pullgate host-config"},
		"check by hand": {[]string{"check"}, "PULLGATE_CONFIG_FILE is not set"},
		"apply as user": {[]string{"apply"}, "must run as root"},
		"pair as user":  {[]string{"pair", "--commit", strings.Repeat("a", 40)}, "must run as root"},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			log := slog.New(slog.NewTextHandler(&out, nil))
			if n := hostConfigCmd(context.Background(), log, c.args, t.TempDir(), t.TempDir(), t.TempDir(), 1000, &out, &out); n == 0 || !strings.Contains(out.String(), c.want) {
				t.Fatalf("exit %d\n%s", n, out.String())
			}
		})
	}
	var out bytes.Buffer
	log := slog.New(slog.DiscardHandler)
	for _, args := range [][]string{{"pair"}, {"pair", "--commit", "abc"}, {"pair", "--commit", strings.Repeat("a", 40), "x"}} {
		out.Reset()
		if n := hostConfigCmd(context.Background(), log, args, t.TempDir(), t.TempDir(), t.TempDir(), 0, &out, &out); n == 0 || !strings.Contains(out.String(), "the full commit ID") {
			t.Fatalf("%v: exit %d\n%s", args, n, out.String())
		}
	}
}
