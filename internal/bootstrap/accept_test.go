package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/owned"
)

// acceptFx is a host that bootstrap paired, with an Accept that answers
// "yes" on a terminal.
type acceptFx struct {
	*setupFx
	a    *Accept
	said *bytes.Buffer
	path string
}

func newAcceptFx(t *testing.T) *acceptFx {
	t.Helper()
	f := &acceptFx{setupFx: newSetupFx(t), said: &bytes.Buffer{}}
	if err := f.pair(); err != nil {
		t.Fatal(err)
	}
	s := f.o.Setup
	f.path = f.o.listenerPath()
	f.a = &Accept{EtcDir: f.etc, StateDir: s.StateDir, UID: s.UID, Terminal: true, In: strings.NewReader("yes\n"), Out: f.said}
	return f
}

func (f *acceptFx) text() string {
	f.t.Helper()
	b, err := os.ReadFile(f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

func (f *acceptFx) write(text string) {
	f.t.Helper()
	if err := os.WriteFile(f.path, []byte(text), 0o640); err != nil {
		f.t.Fatal(err)
	}
}

// toPrivate is the edit of the README: chat_id becomes private_chats.
func (f *acceptFx) toPrivate() {
	f.t.Helper()
	lines := strings.Split(f.text(), "\n")
	n := 0
	for i, l := range lines {
		if k, _, _ := strings.Cut(strings.TrimSpace(l), " "); k == "chat_id" {
			lines[i] = "private_chats = true"
			n++
		}
	}
	if n != 1 {
		f.t.Fatalf("want one chat_id:\n%s", f.text())
	}
	f.write(strings.Join(lines, "\n"))
}

func (f *acceptFx) entries() map[string]string {
	f.t.Helper()
	e, err := owned.Load(f.a.StateDir, f.a.UID)
	if err != nil {
		f.t.Fatal(err)
	}
	return e
}

func (f *acceptFx) add(name string) error {
	f.t.Helper()
	gid, err := f.o.listenerGID()
	if err != nil {
		f.t.Fatal(err)
	}
	f.o.Instances = []Instance{{Name: name}}
	f.o.Add = true
	if err := f.o.checkBaseline(context.Background()); err != nil {
		return err
	}
	return f.o.withUpdateLock(context.Background(), func() error { return f.o.addInstances(gid) })
}

// TestAcceptPrivateChats: the switch from chat_id to private_chats on a
// bootstrapped host needs no new pairing (code6x/pullgate#202).
func TestAcceptPrivateChats(t *testing.T) {
	f := newAcceptFx(t)
	f.toPrivate()
	before := f.entries()
	err := f.add("example-app")
	if err == nil || !strings.Contains(err.Error(), AcceptCommand) {
		t.Fatalf("--add refuses the edit and names the command: %v", err)
	}
	edited := f.text()
	if err := f.a.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.text() != edited {
		t.Fatal("listener.toml was changed")
	}
	for _, want := range []string{"private_chats = true", "[[approver]]", `name = "owner"`, "Type yes"} {
		if !strings.Contains(f.said.String(), want) {
			t.Fatalf("%q is not shown:\n%s", want, f.said.String())
		}
	}
	after := f.entries()
	if after["listener.toml"] == before["listener.toml"] {
		t.Fatal("not recorded")
	}
	delete(before, "listener.toml")
	delete(after, "listener.toml")
	if !maps.Equal(before, after) {
		t.Fatal("another entry of the baseline changed")
	}
	if err := f.add("example-app"); err != nil {
		t.Fatalf("--add after the accept: %v", err)
	}
	l, err := config.LoadListenerForUpdate(f.path, f.a.UID)
	if err != nil || !l.PrivateChats || len(l.Instances) != 2 {
		t.Fatalf("the edit and the new instance: %+v %v", l, err)
	}
	// Now nothing differs: no question.
	f.said.Reset()
	f.a.In = strings.NewReader("")
	if err := f.a.Run(context.Background()); err != nil || !strings.Contains(f.said.String(), "nothing to accept") {
		t.Fatalf("%v\n%s", err, f.said.String())
	}
}

// TestAcceptAnotherChannel: after the switch from Telegram to another
// channel, bot-token holds a secret that bootstrap did not write. The
// accept takes it out of the baseline and says so; without a yes, and for
// Telegram, it stays.
func TestAcceptAnotherChannel(t *testing.T) {
	f := newAcceptFx(t)
	if f.entries()["bot-token"] == "" {
		t.Fatal("bootstrap must record the bot token")
	}
	f.write("instances = [\"config-repo\"]\n[[channel]]\nname = \"room\"\nplugin = \"example.chat/channel-room\"\n[[approver]]\nname = \"owner\"\nchannel = \"room\"\nid = \"@owner:chat.example.com\"\nupdate = true\n")
	if err := os.WriteFile(filepath.Join(f.etc, "bot-token"), []byte("room-key-of-the-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.a.In = strings.NewReader("no\n")
	if err := f.a.Run(context.Background()); err == nil || f.entries()["bot-token"] == "" {
		t.Fatalf("with no yes, the baseline must stay: %v", err)
	}
	f.a.In = strings.NewReader("yes\n")
	if err := f.a.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.entries()["bot-token"]; ok || !strings.Contains(f.said.String(), "does not compare that file any more") {
		t.Fatalf("bot-token must leave the baseline, and be named:\n%s", f.said.String())
	}
	if strings.Contains(f.said.String(), "room-key-of-the-test") {
		t.Fatal("the secret is shown")
	}
	if err := f.add("example-app"); err != nil {
		t.Fatalf("--add after the accept: %v", err)
	}
}

// changeOnRead changes the file when the answer is read: after the
// settings were shown.
type changeOnRead struct {
	do func()
	r  io.Reader
}

func (c *changeOnRead) Read(p []byte) (int, error) {
	if c.do != nil {
		c.do()
		c.do = nil
	}
	return c.r.Read(p)
}

// TestAcceptRefuses: each case records nothing.
func TestAcceptRefuses(t *testing.T) {
	answer := func(s string) func(*acceptFx) {
		return func(f *acceptFx) { f.a.In = strings.NewReader(s) }
	}
	for name, tt := range map[string]struct {
		do   func(*acceptFx)
		want string
	}{
		"no":           {answer("no\n"), "not yes"},
		"y":            {answer("y\n"), "not yes"},
		"no answer":    {answer(""), "not yes"},
		"a cut answer": {answer("yes"), "not yes"},
		"no terminal":  {func(f *acceptFx) { f.a.Terminal = false }, "needs a terminal"},
		"not root's":   {func(f *acceptFx) { f.a.UID++ }, "is not accepted"},
		"unknown key":  {func(f *acceptFx) { f.write("x_outside = 1\n" + f.text()) }, "unknown key"},
		"loader refuses": {func(f *acceptFx) {
			f.write(strings.Replace(f.text(), "private_chats = true", "private_chats = true\nchat_id = 1", 1))
		}, "is not accepted"},
		"not TOML": {func(f *acceptFx) { f.write("= =") }, "is not accepted"},
		"others can write": {func(f *acceptFx) {
			if err := os.Chmod(f.path, 0o666); err != nil {
				f.t.Fatal(err)
			}
		}, "is not accepted"},
		"a link": {func(f *acceptFx) {
			to := filepath.Join(f.etc, "other.toml")
			if err := errors.Join(os.Rename(f.path, to), os.Symlink(to, f.path)); err != nil {
				f.t.Fatal(err)
			}
		}, "is not accepted"},
		"missing": {func(f *acceptFx) {
			if err := os.Remove(f.path); err != nil {
				f.t.Fatal(err)
			}
		}, "is not accepted"},
		"changed after it was shown": {func(f *acceptFx) {
			f.a.In = &changeOnRead{r: strings.NewReader("yes\n"), do: func() { f.write(f.text() + "\n# later\n") }}
		}, "changed after it was shown"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAcceptFx(t)
			f.toPrivate()
			before := f.entries()
			tt.do(f)
			if err := f.a.Run(context.Background()); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("want %q, got %v", tt.want, err)
			}
			f.a.UID = f.o.Setup.UID
			if !maps.Equal(before, f.entries()) {
				t.Fatal("the baseline changed")
			}
		})
	}
}

// TestAcceptWithoutABaseline: a host whose listener.toml bootstrap did not
// record gets no baseline from this command.
func TestAcceptWithoutABaseline(t *testing.T) {
	f := newAcceptFx(t)
	if err := os.Remove(filepath.Join(f.a.StateDir, owned.Filename)); err != nil {
		t.Fatal(err)
	}
	if err := f.a.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "nothing to accept") {
		t.Fatalf("got %v", err)
	}
	if len(f.entries()) != 0 {
		t.Fatal("a baseline was made")
	}
}

// TestAcceptStops: Ctrl-C at the question ends it, with nothing recorded.
func TestAcceptStops(t *testing.T) {
	f := newAcceptFx(t)
	f.toPrivate()
	before := f.entries()
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	f.a.In = pr
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := f.a.Run(ctx); err == nil || !maps.Equal(before, f.entries()) {
		t.Fatalf("got %v", err)
	}
}

func TestVisible(t *testing.T) {
	if got := visible("a = \"b\u202e\"\n\x1b[2J"); got != "a = \"b\\u202E\"\n\\u001B[2J" {
		t.Fatalf("got %q", got)
	}
}

// TestAcceptErrorsNameTheCommand: an error after the question must not
// send root to pullgate bootstrap, which would write the file new.
func TestAcceptErrorsNameTheCommand(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write everywhere")
	}
	f := newAcceptFx(t)
	f.toPrivate()
	before := f.entries()
	if err := os.Chmod(f.a.StateDir, 0o500); err != nil {
		t.Fatal(err)
	}
	err := f.a.Run(context.Background())
	if cerr := os.Chmod(f.a.StateDir, 0o700); cerr != nil {
		t.Fatal(cerr)
	}
	if err == nil || !strings.Contains(err.Error(), AcceptCommand+" again") || strings.Contains(err.Error(), "bootstrap again") {
		t.Fatalf("got %v", err)
	}
	if !maps.Equal(before, f.entries()) {
		t.Fatal("the baseline changed")
	}
}

// An update replaced the program while the person read the settings: the old
// version records nothing.
func TestAcceptAfterAnUpdate(t *testing.T) {
	for name, atStart := range map[string]bool{"while it asks": false, "at the start": true} {
		t.Run(name, func(t *testing.T) { acceptAfterAnUpdate(t, atStart) })
	}
}

// atStart: the update came after the process started, and before it looked at
// its file for the first time.
func acceptAfterAnUpdate(t *testing.T, atStart bool) {
	f := newAcceptFx(t)
	f.toPrivate()
	dir := t.TempDir()
	installed, next := filepath.Join(dir, "pullgate"), filepath.Join(dir, ".next")
	for _, p := range []string{installed, next} {
		if err := os.WriteFile(p, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.Stat(installed)
	if err != nil {
		t.Fatal(err)
	}
	f.a.Binary, f.a.Self = installed, self
	update := func() {
		if err := os.Rename(next, installed); err != nil {
			t.Error(err)
		}
	}
	f.a.In = &changeOnRead{do: update, r: strings.NewReader("yes\n")}
	if atStart {
		update()
		f.a.In, f.a.WasInstalled = strings.NewReader("yes\n"), true
	}
	before := f.entries()["listener.toml"]
	if err := f.a.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "an update replaced") || !strings.Contains(err.Error(), "run "+AcceptCommand+" again") {
		t.Fatalf("got %v", err)
	}
	if f.entries()["listener.toml"] != before {
		t.Fatal("recorded")
	}
}
