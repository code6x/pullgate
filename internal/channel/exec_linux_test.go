package channel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/testgit"
)

type execFix struct {
	t    *testing.T
	dir  string
	e    *Exec
	plug string
	user string
}

const describeOK = `{"id":"code6x.pullgate/channel-telegram","version":"1.0.0","contract":"channel","contract_version":1,"operations":["describe","serve"],"can":["question","decision","command","notice"]}`

func (f *execFix) write(rel, body string, mode os.FileMode) string {
	f.t.Helper()
	p := filepath.Join(f.dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		f.t.Fatal(err)
	}
	return p
}

// plugin writes the channel plugin (a script whose describe prints
// describe) and the catalog that pins it.
func (f *execFix) plugin(describe string) {
	f.t.Helper()
	f.plug = f.write("lib/channel", "#!/bin/sh\ncat >/dev/null\necho '"+describe+"'\n", 0o755)
	f.catalog(f.plug, f.sum(f.plug), "channel", Telegram, f.user)
}

// listener changes one key of listener.toml (state_file, spool_dir) or
// sets secret_file of the channel.
func (f *execFix) listener(key, value string) {
	f.t.Helper()
	p := filepath.Join(f.dir, "etc", "listener.toml")
	b, err := os.ReadFile(p)
	if err != nil {
		f.t.Fatal(err)
	}
	lines := strings.Split(string(b), "\n")
	for i, l := range lines {
		switch {
		case key != "secret_file" && strings.HasPrefix(l, key+" = "):
			lines[i] = fmt.Sprintf("%s = %q", key, value)
		case key == "secret_file" && l == `plugin = "code6x.pullgate/channel-telegram"`:
			lines[i] = l + fmt.Sprintf("\nsecret_file = %q", value)
		}
	}
	f.write("etc/listener.toml", strings.Join(lines, "\n"), 0o600)
}

func (f *execFix) sum(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		f.t.Fatal(err)
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func (f *execFix) catalog(path, sum, typ, id, u string) {
	f.t.Helper()
	f.write("etc/plugins.toml", fmt.Sprintf("[[plugin]]\nid = %q\ntype = %q\npath = %q\nversion = \"1.0.0\"\nsha256 = %q\nuser = %q\n", id, typ, path, sum, u), 0o600)
}

func newExec(t *testing.T) *execFix {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	f := &execFix{t: t, dir: testgit.PrivateDir(t), user: u.Username}
	for _, d := range []string{"etc", "state", "lib"} {
		if err := os.Mkdir(filepath.Join(f.dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.write("etc/listener.toml", fmt.Sprintf(`instances = ["config-repo"]
spool_dir = %q
state_file = %q

[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
[channel.settings]
chat_id = 222

[[approver]]
name = "owner"
channel = "telegram"
id = "111"
update = true

[updates]
listener_user = %q
`, filepath.Join(f.dir, "spool"), filepath.Join(f.dir, "listener-state", "state.json"), f.user), 0o600)
	f.write("etc/config-repo.toml", fmt.Sprintf(`[repo]
url = "ssh://git@git.example.com/owner/config-repo.git"
branch = "main"

[commands]
apply = ["/bin/true"]
check_user = %q

[listener]
user = %q
`, f.user, f.user), 0o600)
	f.plugin(describeOK)
	f.e = &Exec{ConfigDir: filepath.Join(f.dir, "etc"), StateDir: filepath.Join(f.dir, "state"), SpoolDir: filepath.Join(f.dir, "spool"),
		Version: "test", Log: slog.New(slog.DiscardHandler), UID: uint32(os.Geteuid())}
	return f
}

func TestExecPrepare(t *testing.T) {
	f := newExec(t)
	p, err := f.e.Prepare(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.File.Close() }()
	if !slices.Equal(p.Argv, []string{f.plug, OpServe}) {
		t.Fatalf("argv %v", p.Argv)
	}
	in, err := ReadServeIn(bytes.NewReader(p.Request))
	if err != nil {
		t.Fatal(err)
	}
	if in.Channel != "telegram" || len(in.Approvers) != 1 || in.Approvers[0].ID != "111" || !slices.Equal(in.Instances, []string{"config-repo"}) || string(in.Settings) != `{"chat_id":222}` {
		t.Fatalf("serve data %+v", in)
	}
	for _, e := range p.Env {
		k, _, _ := strings.Cut(e, "=")
		if !slices.Contains([]string{"PATH", "LC_ALL", "PULLGATE_PLUGIN_ID", "PULLGATE_PLUGIN_OP"}, k) {
			t.Errorf("the channel gets %s from root's environment", k)
		}
	}
	// The open file is the checked plugin.
	if _, err := p.File.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(p.File)
	if s := sha256.Sum256(b); hex.EncodeToString(s[:]) != f.sum(f.plug) {
		t.Fatal("the open file is not the plugin")
	}
	// Root made the channel's spool folders, also of the updates.
	for _, n := range []string{"config-repo", spool.SelfName, spool.RebootName, spool.AddName} {
		if _, err := os.Stat(filepath.Join(f.dir, "spool", n, "inbox")); err != nil {
			t.Errorf("the spool of %s: %v", n, err)
		}
	}
	if !slices.Contains(p.Writable, filepath.Join(f.dir, "listener-state")) || slices.Contains(p.Writable, f.e.ConfigDir) {
		t.Fatalf("writable %v", p.Writable)
	}
	if !slices.Contains(f.e.Hidden(), f.e.ConfigDir) || !slices.Contains(f.e.Hidden(), f.e.StateDir) || !slices.Contains(f.e.Hidden(), f.e.SpoolDir) {
		t.Fatalf("hidden %v", f.e.Hidden())
	}
}

// With a [host_check] table, the channel is told so and gets the spool
// folder _host of the host check's notices (DESIGN.md section 32);
// without one, it gets neither.
func TestExecPrepareHostCheck(t *testing.T) {
	for _, on := range []bool{false, true} {
		f := newExec(t)
		if on {
			b, err := os.ReadFile(filepath.Join(f.dir, "etc", "listener.toml"))
			if err != nil {
				t.Fatal(err)
			}
			f.write("etc/listener.toml", string(b)+"\n[host_check]\ncommand = [\"/usr/local/sbin/host-check\"]\n", 0o600)
		}
		p, err := f.e.Prepare(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		_ = p.File.Close()
		in, err := ReadServeIn(bytes.NewReader(p.Request))
		if err != nil {
			t.Fatal(err)
		}
		host := filepath.Join(f.dir, "spool", spool.HostName)
		_, statErr := os.Stat(filepath.Join(host, "outbox"))
		if in.HostCheck != on || slices.Contains(p.Spool, host) != on || slices.Contains(p.Writable, host) != on || (statErr == nil) != on {
			t.Fatalf("host_check %v: serve data %v, spool %v, writable %v, outbox %v", on, in.HostCheck, p.Spool, p.Writable, statErr)
		}
	}
}

// Every check of channel-exec refuses before the channel runs.
func TestExecRefuses(t *testing.T) {
	cases := map[string]struct {
		change func(f *execFix)
		want   string
	}{
		"a changed plugin file": {func(f *execFix) {
			f.write("lib/channel", "#!/bin/sh\necho changed\n", 0o755)
		}, "SHA-256"},
		"a plugin file others can write": {func(f *execFix) {
			if err := os.Chmod(f.plug, 0o757); err != nil {
				t.Fatal(err)
			}
		}, "writable"},
		"no catalog entry": {func(f *execFix) {
			f.catalog(f.plug, f.sum(f.plug), "channel", "example.tools/channel-other", f.user)
			// The builtin entry is there, but its file is not the
			// running test binary.
		}, "channel-telegram"},
		"a plugin of another type": {func(f *execFix) {
			plugin.Register("testsink", plugin.Contract{Version: 1})
			f.catalog(f.plug, f.sum(f.plug), "testsink", Telegram, f.user)
		}, "not \"channel\""},
		"describe of another id": {func(f *execFix) {
			f.plugin(strings.Replace(describeOK, "channel-telegram", "channel-evil", 1))
		}, "describe says its id"},
		"describe of a channel that cannot approve": {func(f *execFix) {
			f.plugin(strings.Replace(describeOK, `"question","decision",`, "", 1))
		}, "cannot show a question"},
		"describe with question but no decision": {func(f *execFix) {
			f.plugin(strings.Replace(describeOK, `"decision",`, "", 1))
		}, "go together"},
		"an unknown channel name": {func(f *execFix) { f.e.Name = "matrix" }, "no [[channel]] named"},
		"a state file in root's state": {func(f *execFix) {
			f.listener("state_file", filepath.Join(f.dir, "state", "listener.json"))
		}, "state_file"},
		"a state file in the config folder": {func(f *execFix) {
			f.listener("state_file", filepath.Join(f.dir, "etc", "sub", "listener.json"))
		}, "inside"},
		"a state folder above root's folders": {func(f *execFix) {
			f.listener("state_file", filepath.Join(f.dir, "listener.json"))
		}, "would show"},
		"a state file at the top": {func(f *execFix) { f.listener("state_file", "/listener.json") }, "would show"},
		"a secret folder above the config": {func(f *execFix) {
			f.listener("secret_file", f.dir)
		}, "would show"},
		"another spool": {func(f *execFix) {
			f.listener("spool_dir", filepath.Join(f.dir, "other-spool"))
		}, "spool_dir"},
		"a broken instance config": {func(f *execFix) {
			f.write("etc/config-repo.toml", "not toml [", 0o600)
		}, "config-repo"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newExec(t)
			tc.change(f)
			p, err := f.e.Prepare(context.Background())
			if err == nil {
				_ = p.File.Close()
				t.Fatal("prepared")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
		})
	}
}

// Run refuses at once when it is not root.
func TestExecNeedsRoot(t *testing.T) {
	f := newExec(t)
	if os.Geteuid() == 0 {
		t.Skip("runs as root")
	}
	if err := f.e.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "must run as root") {
		t.Fatalf("err %v", err)
	}
}

// A builtin channel runs from the running binary, wherever it is; an
// entry of the catalog file keeps its path.
func TestUseRunningBinary(t *testing.T) {
	cat := &plugin.Catalog{Plugins: []plugin.Entry{
		{ID: Telegram, Type: Type, Path: "/usr/local/bin/pullgate", SHA256: plugin.SelfSHA, Builtin: true},
		{ID: "example.tools/channel-two", Type: Type, Path: "/opt/channel-two", SHA256: plugin.SelfSHA},
		{ID: "example.tools/sink-one", Type: "sink", Path: "/usr/local/bin/pullgate", SHA256: plugin.SelfSHA, Builtin: true},
	}}
	UseRunningBinary(cat)
	exe, _ := os.Executable()
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	if cat.Plugins[0].Path != exe || cat.Plugins[1].Path != "/opt/channel-two" || cat.Plugins[2].Path != "/usr/local/bin/pullgate" {
		t.Fatalf("%+v", cat.Plugins)
	}
}

// TestExecSecondChannel: channel-exec NAME of a channel after the first
// runs it as that channel's user, with its own spool, state and secret,
// never the first channel's (DESIGN.md section 30, "More than one
// channel").
func TestExecSecondChannel(t *testing.T) {
	f := newExec(t)
	p := filepath.Join(f.dir, "etc", "listener.toml")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(string(b), "[updates]", `[[channel]]
name = "tg2"
plugin = "code6x.pullgate/channel-telegram"
settings = { chat_id = 333 }

[[approver]]
name = "second"
channel = "tg2"
id = "444"

[updates]`, 1) + "\n[host_check]\ncommand = [\"/usr/local/sbin/host-check\"]\n"
	f.write("etc/listener.toml", body, 0o600)
	f.e.Name = "tg2"
	if os.Geteuid() != 0 {
		// Not root: the run as another user is refused, and the error
		// shows that channel-exec runs the channel as its own user, not
		// as the user of the catalog. ServeInFor's test checks the rest.
		if _, err := f.e.Prepare(context.Background()); err == nil || !strings.Contains(err.Error(), `"pullgate-tg2"`) {
			t.Fatalf("the second channel must run as its own user: %v", err)
		}
		return
	}
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	pr, err := f.e.Prepare(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pr.File.Close() }()
	in, err := ReadServeIn(bytes.NewReader(pr.Request))
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(f.dir, "spool", "_channels", "2")
	if in.Channel != "tg2" || len(in.Approvers) != 1 || in.Approvers[0].ID != "444" || in.SpoolDir != base ||
		in.StateFile != filepath.Join(f.dir, "pullgate-channel-tg2", "state.json") || in.SecretFile != "" {
		t.Fatalf("serve data %+v", in)
	}
	if own, err := user.Lookup("pullgate-tg2"); err == nil && fmt.Sprint(pr.Cred.UID) != own.Uid {
		t.Fatalf("the channel must run as its own user: uid %d", pr.Cred.UID)
	}
	for _, n := range []string{"config-repo", spool.SelfName, spool.RebootName, spool.AddName} {
		if _, err := os.Stat(filepath.Join(base, n, "inbox")); err != nil {
			t.Errorf("the spool of %s: %v", n, err)
		}
		if !slices.Contains(pr.Writable, filepath.Join(base, n)) || slices.Contains(pr.Writable, filepath.Join(f.dir, "spool", n)) {
			t.Fatalf("the channel may write only its own spool: %v", pr.Writable)
		}
	}
	// The notices of the host check go only to the first channel.
	host := filepath.Join(base, spool.HostName)
	if _, err := os.Stat(host); in.HostCheck || err == nil || slices.Contains(pr.Spool, host) || slices.Contains(pr.Writable, host) {
		t.Fatalf("a second channel got the host check: serve data %v, folder %v, spool %v, writable %v", in.HostCheck, err, pr.Spool, pr.Writable)
	}
}
