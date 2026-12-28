package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config/configtest"
	"github.com/code6x/pullgate/internal/owned"
	"github.com/code6x/pullgate/internal/spool"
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
	t.Cleanup(configtest.ConfigInstance())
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

// TestConfigInstanceIsOff: a normal build refuses [config] and every command
// of the config instance, each with what to do. It changes nothing, and it
// makes no journal.
func TestConfigInstanceIsOff(t *testing.T) {
	inst, err := os.ReadFile("../../internal/config/testdata/host-config.toml")
	if err != nil {
		t.Fatal(err)
	}
	base := testgit.PrivateDir(t)
	etc, st, sp := filepath.Join(base, "etc"), filepath.Join(base, "state"), filepath.Join(base, "spool")
	old, folder := filepath.Join(base, "old"), filepath.Join(base, "folder")
	err = errors.Join(os.Mkdir(etc, 0o700), os.Mkdir(st, 0o700), os.Mkdir(sp, 0o700))
	for _, d := range []string{old, folder} {
		err = errors.Join(err, os.CopyFS(d, os.DirFS("../../contrib/examples/host-folder/pullgate")))
	}
	l, lerr := os.ReadFile(filepath.Join(folder, "listener.toml"))
	list := strings.Replace(string(l), "instances = [", `instances = ["host-config", `, 1)
	if err = errors.Join(err, lerr, os.WriteFile(filepath.Join(etc, "host-config.toml"), inst, 0o600), os.WriteFile(filepath.Join(folder, "host-config.toml"), inst, 0o600),
		os.WriteFile(filepath.Join(folder, "listener.toml"), []byte(list), 0o600)); err != nil || list == string(l) {
		t.Fatal(err, list)
	}
	// Exactly as the config instance and its units call them.
	t.Setenv("PULLGATE_CONFIG_FILE", filepath.Join(base, "view.json"))
	t.Setenv("PULLGATE_CONFIG_SHA256", strings.Repeat("a", 64))
	t.Setenv("PULLGATE_INSTANCE", "host-config")
	host := []string{"--config-dir", etc, "--state-dir", st, "--spool-dir", sp}
	for _, args := range [][]string{
		{"run", "host-config"}, {"apply", "host-config"}, {"status", "host-config"}, {"status", "host-config", "--ask-again"},
		{"host-config"}, {"host-config", "check"}, {"host-config", "summary"}, {"host-config", "apply"}, {"host-config", "health"},
		{"host-config", "pair", "--commit", strings.Repeat("a", 40)},
		{"config", "check", folder}, {"config", "diff", old, folder}, {"config", "diff", folder, old},
	} {
		if args[0] != "config" {
			args = append(slices.Clone(host), args...)
		}
		var out, errOut bytes.Buffer
		code, all := run(args, &out, &errOut), ""
		if all = out.String() + errOut.String(); code == 0 || !strings.Contains(all, "is not in this version of pullgate") || !strings.Contains(all, "Fix: remove the [config] block") {
			t.Errorf("%v: exit %d\n%s", args, code, all)
		}
	}
	for _, d := range []string{st, sp} {
		if es, err := os.ReadDir(d); err != nil || len(es) != 0 {
			t.Errorf("%s: %v %v", d, es, err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(etc, "host-config.toml")); err != nil || !bytes.Equal(b, inst) {
		t.Errorf("the config changed: %v", err)
	}
}

// logBuf is a stderr that a test reads while the command runs.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// pullgate run waits for the lock of its instance, which the apply of the
// config instance holds, and the catalog of the plugins changes back in the
// meantime. The promotion rule asks the plugin of the catalog that is there
// under the lock, never the one that went away.
func TestPromotionReadsTheCatalogUnderTheLock(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	syscall.Umask(0o022) // as run does; git makes the remote before it
	r := testgit.New(t)
	r.Commit("one", map[string]string{"value": "one"})
	base := testgit.PrivateDir(t)
	etc, st, sp := filepath.Join(base, "etc"), filepath.Join(base, "state"), filepath.Join(base, "spool")
	put := func(p, body string, mode os.FileMode) {
		t.Helper()
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(body), mode)); err != nil {
			t.Fatal(err)
		}
	}
	put(filepath.Join(base, "apply.sh"), "#!/bin/sh\nexit 0\n", 0o700)
	put(filepath.Join(etc, "x.toml"), fmt.Sprintf(`[repo]
url = %q
[commands]
apply = [%q]
check_user = %q
[listener]
user = %q
[[sink]]
name = "deploys"
plugin = "example.tools/deploys"
[promotion]
from = "staging"
`, r.Bare, filepath.Join(base, "apply.sh"), u.Username, u.Username), 0o600)
	put(filepath.Join(etc, "listener.toml"), "owner_id = 1\nchat_id = 1\ninstances = [\"x\"]\n[updates]\nlistener_user = \""+u.Username+"\"\n", 0o600)
	catalog := func(which string) {
		var b strings.Builder
		for id, typ := range map[string]string{"code6x.pullgate/channel-telegram": "channel", "example.tools/deploys": "sink"} {
			p := filepath.Join(base, which, filepath.Base(id))
			body := "#!/bin/sh\necho " + which + " >> " + filepath.Join(base, "asked") + "\nexit 1\n"
			put(p, body, 0o700)
			fmt.Fprintf(&b, "[[plugin]]\nid = %q\ntype = %q\npath = %q\nversion = \"1.0.0\"\nsha256 = %q\nuser = %q\n", id, typ, p, owned.Hash([]byte(body)), u.Username)
		}
		put(filepath.Join(etc, "plugins.toml"), b.String(), 0o600)
	}
	catalog("new")
	d := state.Dir{Path: filepath.Join(st, "x")}
	if err := errors.Join(os.MkdirAll(d.Path, 0o700), os.MkdirAll(sp, 0o755)); err != nil {
		t.Fatal(err)
	}
	inbox := spool.Dirs{Base: sp, Name: "x"}
	if err := inbox.Ensure(uint32(os.Geteuid()), spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	if err := inbox.WriteCheck("1"); err != nil { // so the run waits for the lock
		t.Fatal(err)
	}
	lock, err := d.Lock(false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	var out bytes.Buffer
	log := &logBuf{}
	done := make(chan int, 1)
	go func() {
		done <- run([]string{"--config-dir", etc, "--state-dir", st, "--spool-dir", sp, "run", "x"}, &out, log)
	}()
	for !strings.Contains(log.String(), "a check request waits for the lock") {
		select {
		case code := <-done:
			t.Fatalf("the run ended: %d\n%s", code, log)
		case <-time.After(10 * time.Millisecond):
		}
	}
	catalog("old")
	_ = lock.Close()
	if code := <-done; code != 0 || !strings.Contains(log.String(), "waiting-for-promotion") {
		t.Fatalf("run: %d\n%s", code, log)
	}
	if b, _ := os.ReadFile(filepath.Join(base, "asked")); strings.TrimSpace(string(b)) != "old" {
		t.Fatalf("asked the plugin of the %q catalog\n%s", b, log)
	}
}
