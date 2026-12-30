//go:build e2e

package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/code6x/pullgate/internal/channel"
	"github.com/code6x/pullgate/internal/channel/channeltest/room"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/telegram/faketg"
	"github.com/code6x/pullgate/internal/testgit"
)

// The test binary is also the plugin channel-room: "plugin channel-room
// OP".
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == "plugin" && os.Args[2] == "channel-room" {
		os.Exit(room.Serve(context.Background(), os.Args[3], os.Stdin, os.Stdout, os.Stderr)) //nolint:forbidigo // the test binary is the plugin
	}
	os.Exit(m.Run())
}

const (
	roomOwner = "@owner:chat.example.com"
	roomKey   = "room-key-made-by-the-test"
)

// channelHost is one host: the binary, the config folder, the remote and
// the folder that apply writes.
type channelHost struct {
	t                                  *testing.T
	base, bin, etc, state, spool, live string
	user                               string
	remote                             *testgit.Remote
}

func newChannelHost(t *testing.T) *channelHost {
	t.Helper()
	syscall.Umask(0o077)
	testgit.NeedGit(t)
	base := testgit.PrivateDir(t)
	h := &channelHost{t: t, base: base, bin: filepath.Join(base, "pullgate"), etc: filepath.Join(base, "etc"),
		state: filepath.Join(base, "state"), spool: filepath.Join(base, "spool"), live: filepath.Join(base, "live"), remote: testgit.New(t)}
	build := exec.Command("go", "build", "-o", h.bin, "github.com/code6x/pullgate/cmd/pullgate")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	h.user = u.Username
	for _, d := range []string{h.etc, h.state, h.spool, h.live, filepath.Join(base, "lib"), filepath.Join(base, "listener")} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	apply := filepath.Join(base, "lib", "apply.sh")
	write(t, apply, "#!/bin/sh\nset -e\necho \"$PULLGATE_SHA\" > "+h.live+"/sha\n", 0o700)
	write(t, filepath.Join(h.etc, "config-repo.toml"), fmt.Sprintf("host = \"example-host\"\n[repo]\nurl = %q\n[commands]\napply = [%q]\ncheck_user = %q\n[listener]\nuser = %q\n",
		h.remote.Bare, apply, h.user, h.user), 0o600)
	return h
}

// pullgate runs the binary, and returns its output and its error.
func (h *channelHost) pullgate(args ...string) (string, error) {
	out, err := exec.Command(h.bin, append([]string{"--config-dir", h.etc, "--state-dir", h.state, "--spool-dir", h.spool}, args...)...).CombinedOutput()
	return string(out), err
}

func (h *channelHost) must(want string, args ...string) {
	h.t.Helper()
	if out, err := h.pullgate(args...); err != nil || !strings.Contains(out, want) {
		h.t.Fatalf("pullgate %v: %v, want %q\n%s", args, err, want, out)
	}
}

// start runs a channel until stop.
func (h *channelHost) start(cmd *exec.Cmd) (stop func()) {
	h.t.Helper()
	log, err := os.CreateTemp(h.base, "log-")
	if err != nil {
		h.t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	done := false
	stop = func() {
		if done {
			return
		}
		done = true
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = log.Close()
		if b, _ := os.ReadFile(log.Name()); h.t.Failed() {
			h.t.Logf("the log of the channel:\n%s", b)
		} else if strings.Contains(string(b), roomKey) || strings.Contains(string(b), token) {
			h.t.Error("the channel logged its secret")
		}
	}
	h.t.Cleanup(stop)
	return stop
}

func (h *channelHost) listener(channels string) {
	h.t.Helper()
	write(h.t, filepath.Join(h.etc, "listener.toml"), fmt.Sprintf("instances = [\"config-repo\"]\nspool_dir = %q\nstate_file = %q\n%s\n[updates]\nlistener_user = %q\n",
		h.spool, filepath.Join(h.base, "listener", "state.json"), channels, h.user), 0o600)
}

// room changes the host config, and nothing else, so that the first
// channel is channel-room: the plugin in the catalog, its secret, and
// listener.toml. It returns the people's side of the room.
func (h *channelHost) room() *room.Chat {
	h.t.Helper()
	self, err := os.Executable()
	if err != nil {
		h.t.Fatal(err)
	}
	b, err := os.ReadFile(self)
	if err != nil {
		h.t.Fatal(err)
	}
	plug := filepath.Join(h.base, "lib", "channel-room")
	if err := os.WriteFile(plug, b, 0o700); err != nil {
		h.t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	write(h.t, filepath.Join(h.etc, "plugins.toml"), fmt.Sprintf("[[plugin]]\nid = %q\ntype = \"channel\"\npath = %q\nargs = [\"plugin\", \"channel-room\"]\nversion = %q\nsha256 = %q\nuser = %q\n",
		room.ID, plug, room.Version, hex.EncodeToString(sum[:]), h.user), 0o600)
	write(h.t, filepath.Join(h.etc, "room-key"), roomKey+"\n", 0o600)
	c := &room.Chat{T: h.t, Folder: filepath.Join(h.base, "listener", "room"), Key: roomKey}
	h.listener(fmt.Sprintf("[[channel]]\nname = \"room\"\nplugin = %q\nsecret_file = %q\nsettings = { folder = %q }\n\n[[approver]]\nname = \"owner\"\nchannel = \"room\"\nid = %q\nupdate = true\n",
		room.ID, filepath.Join(h.etc, "room-key"), c.Folder, roomOwner))
	return c
}

// exec is the channel as pullgate channel-exec starts it: after the same
// checks, with the same arguments, environment and stdin. The namespace
// and the drop to the channel's user need root; test/units/full-loop.sh
// tests them.
func (h *channelHost) exec() (*exec.Cmd, error) {
	e := &channel.Exec{ConfigDir: h.etc, StateDir: h.state, SpoolDir: h.spool, Version: "dev", Log: slog.New(slog.DiscardHandler), UID: uint32(os.Geteuid())}
	p, err := e.Prepare(context.Background())
	if err != nil {
		return nil, err
	}
	defer func() { _ = p.File.Close() }()
	cmd := exec.Command(p.Argv[0], p.Argv[1:]...)
	cmd.Env, cmd.Stdin = p.Env, strings.NewReader(string(p.Request))
	return cmd, nil
}

func (h *channelHost) applied() string {
	b, _ := os.ReadFile(filepath.Join(h.live, "sha"))
	return strings.TrimSpace(string(b))
}

// inbox waits until the decision of the instance is published. The
// channel writes a hidden temporary file first, which does not count.
func (h *channelHost) inbox() {
	h.t.Helper()
	wait(h.t, "the decision to be published", func() bool {
		es, _ := os.ReadDir(filepath.Join(h.spool, "config-repo", "inbox"))
		for _, e := range es {
			if !strings.HasPrefix(e.Name(), ".") {
				return true
			}
		}
		return false
	})
}

// TestAnotherChannelFromTheHostConfig: a host goes from Telegram to a
// channel that is not Telegram, and only files of its config folder
// change (DESIGN.md section 30). The question, the choice and the result
// go through the new channel, and Telegram gets nothing more.
func TestAnotherChannelFromTheHostConfig(t *testing.T) {
	h := newChannelHost(t)
	tg := faketg.New(t, token)
	write(t, filepath.Join(h.etc, "token"), token+"\n", 0o600)
	h.listener(fmt.Sprintf("[[channel]]\nname = \"telegram\"\nplugin = \"code6x.pullgate/channel-telegram\"\nsecret_file = %q\nsettings = { chat_id = %d, api_url = %q }\n\n[[approver]]\nname = \"owner\"\nchannel = \"telegram\"\nid = \"%d\"\nupdate = true\n",
		filepath.Join(h.etc, "token"), chat, tg.URL, owner))
	first := h.remote.Commit("first policy", map[string]string{"policy.toml": "allow = 1\n"})

	// The first commit goes through Telegram.
	stop := h.start(exec.Command(h.bin, "listen", "--config", filepath.Join(h.etc, "listener.toml"), "--trust-own-config"))
	h.must("result=asked", "run", "config-repo")
	var q faketg.Sent
	wait(t, "the question on Telegram", func() bool {
		for _, m := range tg.Messages() {
			if m.Method == "sendMessage" && len(m.Buttons) == 2 {
				q = m
				return true
			}
		}
		return false
	})
	tg.Tap(owner, chat, q.ID, q.Buttons[0].CallbackData)
	h.inbox()
	h.must("result=applied", "apply", "config-repo")
	wait(t, "the report on Telegram", func() bool {
		for _, m := range tg.Messages() {
			if strings.Contains(m.Text, "Applied <code>"+first[:12]) {
				return true
			}
		}
		return false
	})
	if h.applied() != first {
		t.Fatalf("applied %q, want %s", h.applied(), first)
	}
	stop()
	before := len(tg.Messages())
	instance, err := os.ReadFile(filepath.Join(h.etc, "config-repo.toml"))
	if err != nil {
		t.Fatal(err)
	}

	// The second one through the room.
	c := h.room()
	cmd, err := h.exec()
	if err != nil {
		t.Fatal(err)
	}
	stop = h.start(cmd)
	second := h.remote.Commit("second policy", map[string]string{"policy.toml": "allow = 2\n"})
	h.must("result=asked", "run", "config-repo")
	var ref string
	wait(t, "the question in the room", func() bool {
		var ok bool
		ref, ok = c.Question(second, []string{"apply", "skip"})
		return ok
	})
	// A choice of a stranger, or without the key of the room, does
	// nothing.
	c.Choose(ref, "apply", "@stranger:chat.example.com")
	forged := &room.Chat{T: t, Folder: c.Folder, Key: "another key"}
	forged.Choose(ref, "apply", roomOwner)
	wait(t, "the room to refuse both", func() bool { return c.Handled() == 2 })
	if out, _ := h.pullgate("apply", "config-repo"); strings.Contains(out, "result=applied") || h.applied() != first {
		t.Fatalf("a refused choice was applied: %s", out)
	}
	c.Choose(ref, "apply", roomOwner)
	h.inbox()
	h.must("result=applied", "apply", "config-repo")
	if h.applied() != second {
		t.Fatalf("applied %q, want %s", h.applied(), second)
	}
	wait(t, "the report in the room", func() bool { return c.Shows("Applied <code>" + second[:12]) })
	h.must("applied:     "+second, "status", "config-repo")

	// A command of the room.
	c.Command(roomOwner, "check", "config-repo")
	wait(t, "the check request", func() bool {
		_, err := os.Stat(filepath.Join(h.spool, "config-repo", "check", spool.CheckFile))
		return err == nil
	})
	h.must("result=nothing", "run", "config-repo")
	wait(t, "the reply in the room", func() bool { return c.Shows("No new commit") })

	if n := len(tg.Messages()); n != before {
		t.Errorf("Telegram got %d more messages after the change", n-before)
	}
	if now, err := os.ReadFile(filepath.Join(h.etc, "config-repo.toml")); err != nil || string(now) != string(instance) {
		t.Errorf("the instance config changed: %v", err)
	}
	stop()
}

// TestAnotherChannelRefused: a channel plugin that is not in the
// catalog, is not of the type channel, or is another file than the
// catalog pins does not start. Root asks nothing and takes no decision,
// also not one that the channel wrote before; and with the good catalog,
// the channel that still runs cannot answer the old question.
func TestAnotherChannelRefused(t *testing.T) {
	h := newChannelHost(t)
	c := h.room()
	cmd, err := h.exec()
	if err != nil {
		t.Fatal(err)
	}
	h.start(cmd)
	tip := h.remote.Commit("a policy", map[string]string{"policy.toml": "allow = 1\n"})
	h.must("result=asked", "run", "config-repo")
	var ref string
	wait(t, "the question in the room", func() bool {
		var ok bool
		ref, ok = c.Question(tip, []string{"apply", "skip"})
		return ok
	})
	c.Choose(ref, "apply", roomOwner)
	h.inbox()
	old := h.decision()

	catalog := filepath.Join(h.etc, "plugins.toml")
	good, err := os.ReadFile(catalog)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, catalog, want string }{
		{"not in the catalog", "", "not in the catalog"},
		{"another type", strings.Replace(string(good), `type = "channel"`, `type = "sink"`, 1), "of the type"},
		{"another SHA-256", strings.Replace(string(good), `sha256 = "`+line(string(good), "sha256"), `sha256 = "`+strings.Repeat("0", 64), 1), "SHA-256"},
	} {
		write(t, catalog, tc.catalog, 0o600)
		// The channel that still runs writes its decision again.
		write(t, filepath.Join(h.spool, "config-repo", "inbox", "again.json"), old, 0o600)
		if _, err := h.exec(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: the channel must not start: %v", tc.name, err)
		}
		for _, step := range [][]string{{"apply", "config-repo"}, {"run", "config-repo"}, {"update", "--config", filepath.Join(h.etc, "listener.toml")}} {
			var xe *exec.ExitError
			if out, err := h.pullgate(step...); !errors.As(err, &xe) || xe.ExitCode() != 78 || !strings.Contains(out, tc.want) || !strings.Contains(out, "Fix: ") {
				t.Errorf("%s: %s must fail and say how to fix it: %v\n%s", tc.name, step, err, out)
			}
		}
		if h.applied() != "" || h.decision() != "" {
			t.Fatalf("%s: a commit was applied, or the decision stays", tc.name)
		}
	}
	// With the good catalog the old decision does not count; the commit is
	// asked again, and a new decision counts.
	write(t, catalog, string(good), 0o600)
	write(t, filepath.Join(h.spool, "config-repo", "inbox", "again.json"), old, 0o600)
	if out, _ := h.pullgate("apply", "config-repo"); strings.Contains(out, "result=applied") || h.applied() != "" {
		t.Fatalf("a decision for the closed question was applied:\n%s", out)
	}
	h.must("result=asked", "run", "config-repo")
	wait(t, "the new question in the room", func() bool {
		now, ok := c.Question(tip, []string{"apply", "skip"})
		if !ok || now == ref {
			return false
		}
		ref = now
		return true
	})
	c.Choose(ref, "apply", roomOwner)
	h.inbox()
	h.must("result=applied", "apply", "config-repo")
	if h.applied() != tip {
		t.Fatalf("applied %q, want %s", h.applied(), tip)
	}
}

// decision is the content of the decision in the inbox, or "".
func (h *channelHost) decision() string {
	h.t.Helper()
	files, err := filepath.Glob(filepath.Join(h.spool, "config-repo", "inbox", "*.json"))
	if err != nil {
		h.t.Fatal(err)
	}
	if len(files) == 0 {
		return ""
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		h.t.Fatal(err)
	}
	return string(b)
}

// line is the string value of key in a TOML text.
func line(text, key string) string {
	for _, l := range strings.Split(text, "\n") {
		if v, ok := strings.CutPrefix(l, key+` = "`); ok {
			return strings.TrimSuffix(v, `"`)
		}
	}
	return ""
}
