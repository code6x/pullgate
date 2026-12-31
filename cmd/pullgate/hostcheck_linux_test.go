package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/hostcheck"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/testgit"
)

// TestHostAnswerWithABrokenConfig: when listener.toml cannot be read, the
// request of /host is removed with no answer: a request that stays would
// start the unit again and again, until systemd stops its path unit.
func TestHostAnswerWithABrokenConfig(t *testing.T) {
	base := testgit.PrivateDir(t)
	etc, st, sp := filepath.Join(base, "etc"), filepath.Join(base, "state"), filepath.Join(base, "spool")
	for _, d := range []string{etc, st, sp} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(etc, "listener.toml"), []byte("owner_id = \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := spool.Dirs{Base: sp, Name: spool.HostName}
	euid := uint32(os.Geteuid())
	if err := d.Ensure(euid, spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteCheck("111"); err != nil {
		t.Fatal(err)
	}
	var logs, errOut bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if code := hostCheckCmd(context.Background(), log, []string{"--answer"}, etc, st, sp, euid, &errOut); code != 78 {
		t.Fatalf("exit %d: %s", code, &logs)
	}
	if d.HasCheck() {
		t.Fatal("the request is left")
	}
	if fs, err := d.ReadOutbox(); err != nil || len(fs) != 0 {
		t.Fatalf("an answer with nobody checked: %v %v", fs, err)
	}
	if !strings.Contains(logs.String(), "send /host again") {
		t.Fatalf("log %s", &logs)
	}
	// spool_dir is not the folder that the path unit watches: the request
	// must not stay there.
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	owner := "owner_id = 111\nchat_id = 111\ninstances = [\"config-repo\"]\nspool_dir = \"" + filepath.Join(base, "other") + "\"\n[updates]\nlistener_user = \"" + u.Username + "\"\n"
	if err := os.WriteFile(filepath.Join(etc, "listener.toml"), []byte(owner), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteCheck("111"); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	if code := hostCheckCmd(context.Background(), log, []string{"--answer"}, etc, st, sp, euid, &errOut); code != 78 {
		t.Fatalf("exit %d: %s", code, &logs)
	}
	if d.HasCheck() || !strings.Contains(logs.String(), "spool_dir of listener.toml") {
		t.Fatalf("the request is left, or no reason: %s", &logs)
	}
	for _, args := range [][]string{{"--answer", "--prepare"}, {"--answer", "--after-apply", "x"}, {"--answer", "x"}} {
		if code := hostCheckCmd(context.Background(), log, args, etc, st, sp, euid, &errOut); code != 64 {
			t.Errorf("%v: exit %d, want a usage error", args, code)
		}
	}
}

// A timer run holds the lock of every instance config of the host, also of one
// that listener.toml does not list: that one may apply too.
func TestHostCheckLocksEveryConfig(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	base := testgit.PrivateDir(t)
	etc, st, sp := filepath.Join(base, "etc"), filepath.Join(base, "state"), filepath.Join(base, "spool")
	ran := filepath.Join(base, "ran")
	list := "owner_id = 111\nchat_id = 111\ninstances = [\"config-repo\"]\nspool_dir = \"" + sp + "\"\nstate_file = \"" + st + "/listener.json\"\n[updates]\nlistener_user = \"" + u.Username + "\"\n[host_check]\ncommand = [\"" + base + "/check\"]\n"
	if err := errors.Join(os.Mkdir(etc, 0o700), os.Mkdir(st, 0o700), os.Mkdir(sp, 0o700),
		os.WriteFile(filepath.Join(base, "check"), []byte("#!/bin/sh\ntouch "+ran+"\n"), 0o700),
		os.WriteFile(filepath.Join(etc, "listener.toml"), []byte(list), 0o600),
		os.WriteFile(filepath.Join(etc, "web.toml"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	t.Setenv(hostcheck.UnitEnv, "1")
	var logs bytes.Buffer
	hostCheck := func(args ...string) {
		t.Helper()
		if code := hostCheckCmd(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), args, etc, st, sp, uint32(os.Geteuid()), &logs); code != 0 {
			t.Fatalf("exit %d: %s", code, &logs)
		}
	}
	hostCheck("--prepare")
	lock, err := (state.Dir{Path: filepath.Join(st, "web")}).LockReadOnly()
	if err != nil {
		t.Fatalf("the first step of the unit made no lock file: %v", err)
	}
	hostCheck()
	if _, err := os.Stat(ran); err == nil || !strings.Contains(logs.String(), "a run or an apply of instance web holds its lock") {
		t.Fatalf("the host check ran during an apply of web: %s", &logs)
	}
	_ = lock.Close()
	hostCheck()
	if _, err := os.Stat(ran); err != nil {
		t.Fatalf("the host check did not run: %s", &logs)
	}
}
