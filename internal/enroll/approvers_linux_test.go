package enroll

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/passkey/passkeytest"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/telegram/faketg"
	"github.com/code6x/pullgate/internal/testgit"
)

const testToken = "123:test-token-made-by-the-test-abcdef"

// syncBuf is a buffer that the command writes while the test reads.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// units is a fake systemctl: it records the calls.
type units struct {
	mu     sync.Mutex
	calls  []string
	fail   string // a verb that fails
	active bool
}

func (u *units) systemctl(_ context.Context, args ...string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls = append(u.calls, strings.Join(args, " "))
	if len(args) > 0 && args[0] == u.fail {
		return errors.New("failed by the test")
	}
	return nil
}

func (u *units) list() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.calls)
}

// pairFx is a host with one Telegram channel on a fake Telegram.
type pairFx struct {
	t    *testing.T
	dir  string
	path string
	tg   *faketg.Server
	u    *units
	out  *syncBuf
}

func newPairFx(t *testing.T, settings string) *pairFx {
	t.Helper()
	dir := testgit.PrivateDir(t)
	f := &pairFx{t: t, dir: dir, path: filepath.Join(dir, "listener.toml"), tg: faketg.New(t, testToken), u: &units{active: true}, out: &syncBuf{}}
	if err := os.WriteFile(filepath.Join(dir, "bot-token"), []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if settings == "" {
		settings = "chat_id = 42"
	}
	body := fmt.Sprintf(`# The owner's comment stays.
instances = ["a"]

[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
secret_file = %q
[channel.settings]
%s
api_url = %q

[[approver]]
name = "owner"
channel = "telegram"
id = "111"
update = true
`, filepath.Join(dir, "bot-token"), settings, f.tg.URL)
	f.write(body)
	if err := os.WriteFile(filepath.Join(dir, "a.toml"), []byte("approvers = [\"owner\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *pairFx) write(body string) {
	f.t.Helper()
	if err := os.WriteFile(f.path, []byte(body), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *pairFx) read() string {
	f.t.Helper()
	b, err := os.ReadFile(f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

func (f *pairFx) load() *config.Listener {
	f.t.Helper()
	l, err := config.LoadListenerForUpdate(f.path, uint32(os.Geteuid()))
	if err != nil {
		f.t.Fatal(err)
	}
	return l
}

func (f *pairFx) pair(name string, update bool) *Pair {
	return &Pair{Path: f.path, ConfigDir: f.dir, Name: name, Update: update, UID: uint32(os.Geteuid()), Out: f.out,
		Systemctl: f.u.systemctl, Active: func(context.Context, string) bool { return f.u.active },
		TTL: 20 * time.Second, Poll: 1}
}

var pairCodeRE = regexp.MustCompile(`\n    (\d{4}) (\d{4})\n`)

// start runs the pairing and returns the code that it prints.
func (f *pairFx) start(p *Pair) (string, <-chan error) {
	f.t.Helper()
	done := make(chan error, 1)
	go func() { done <- p.Run(context.Background()) }()
	for range 200 {
		if m := pairCodeRE.FindStringSubmatch(f.out.String()); m != nil {
			return m[1] + m[2], done
		}
		select {
		case err := <-done:
			f.t.Fatalf("the pairing ended before the code: %v\n%s", err, f.out.String())
		case <-time.After(50 * time.Millisecond):
		}
	}
	f.t.Fatalf("no code printed:\n%s", f.out.String())
	return "", nil
}

func (f *pairFx) wait(done <-chan error) error {
	f.t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		f.t.Fatal("the pairing did not end")
		return nil
	}
}

// TestApproverPair: the code from a private chat adds the [[approver]]
// with the sender's ID, appended at the end; the owner's text stays; the
// unit of the channel stops while the code is read, and starts again.
func TestApproverPair(t *testing.T) {
	for _, update := range []bool{false, true} {
		t.Run(fmt.Sprint("update ", update), func(t *testing.T) {
			f := newPairFx(t, "private_chats = true")
			before := f.read()
			code, done := f.start(f.pair("second-admin", update))
			f.tg.Say(444, 444, "/start", false) // not a code
			f.tg.Say(444, 444, code[:4]+" "+code[4:], false)
			if err := f.wait(done); err != nil {
				t.Fatalf("pair: %v\n%s", err, f.out.String())
			}
			if !strings.HasPrefix(f.read(), before) {
				t.Fatal("the owner's text must stay as it is")
			}
			l := f.load()
			a, ok := l.ApproverFor("telegram", "444")
			if !ok || a.Name != "second-admin" || a.Update != update || a.Reboot {
				t.Fatalf("the new approver: %+v %v", a, ok)
			}
			if got := f.u.list(); !slices.Equal(got, []string{"stop " + FirstUnit, "start " + FirstUnit}) {
				t.Fatalf("systemctl: %v", got)
			}
			if strings.Contains(f.out.String(), testToken) {
				t.Fatal("the token was printed")
			}
		})
	}
}

// TestPairRecord: pullgate host-config pair proves the account, and
// changes no config.
func TestPairRecord(t *testing.T) {
	f := newPairFx(t, "private_chats = true")
	before := f.read()
	p := f.pair("", false)
	var got []string
	p.Command = "pullgate host-config pair --commit abc"
	p.Record = func(channel, id string) error { got = append(got, channel+" "+id); return nil }
	code, done := f.start(p)
	f.tg.Say(444, 444, code, false)
	if err := f.wait(done); err != nil {
		t.Fatalf("pair: %v\n%s", err, f.out.String())
	}
	if !slices.Equal(got, []string{"telegram 444"}) || f.read() != before {
		t.Fatalf("recorded %q, listener.toml:\n%s", got, f.read())
	}
	p.Record = func(string, string) error { return errors.New("no disk") }
	f.out = &syncBuf{}
	p.Out = f.out
	code, done = f.start(p)
	f.tg.Say(444, 444, code, false)
	if err := f.wait(done); err == nil || !strings.Contains(err.Error(), "no disk") {
		t.Fatalf("got %v", err)
	}
	if err := (&Pair{Path: f.path, ConfigDir: f.dir, UID: uint32(os.Geteuid()), Out: f.out}).Run(context.Background()); err == nil {
		t.Fatal("no name and no Record")
	}
}

// TestApproverPairWritesNothing: a code from a group, wrong codes, a
// timeout, a person who is an approver already, and a name that is taken
// write nothing, and the unit starts again.
func TestApproverPairWritesNothing(t *testing.T) {
	cases := map[string]func(f *pairFx, code string){
		"group": func(f *pairFx, code string) { f.tg.Say(444, -100, code, false) },
		"wrong codes": func(f *pairFx, _ string) {
			for range 5 {
				f.tg.Say(444, 444, "00000000", false)
			}
		},
		"approver already": func(f *pairFx, code string) {
			f.tg.Say(111, 111, code, false)
		},
		"timeout": func(*pairFx, string) {},
	}
	for name, send := range cases {
		t.Run(name, func(t *testing.T) {
			f := newPairFx(t, "")
			before := f.read()
			p := f.pair("second-admin", false)
			if name == "timeout" {
				p.TTL = 2 * time.Second
			}
			code, done := f.start(p)
			if code == "00000000" {
				t.Skip("the random code is the wrong code of the test")
			}
			send(f, code)
			if err := f.wait(done); err == nil || !strings.Contains(err.Error(), "othing was written") {
				t.Fatalf("must fail with nothing written: %v", err)
			}
			if f.read() != before {
				t.Fatal("listener.toml changed")
			}
			if got := f.u.list(); !slices.Equal(got, []string{"stop " + FirstUnit, "start " + FirstUnit}) {
				t.Fatalf("the unit must start again: %v", got)
			}
		})
	}
	t.Run("name taken", func(t *testing.T) {
		f := newPairFx(t, "")
		err := f.pair("owner", false).Run(context.Background())
		if err == nil || !strings.Contains(err.Error(), "already") || len(f.u.list()) != 0 {
			t.Fatalf("a taken name: %v, %v", err, f.u.list())
		}
	})
	t.Run("bad name", func(t *testing.T) {
		f := newPairFx(t, "")
		if err := f.pair("Second Admin", false).Run(context.Background()); err == nil {
			t.Fatal("a bad name must be refused")
		}
	})
}

// TestApproverPairInactiveUnit: a unit that does not run is stopped (it
// may be starting again) and not started.
func TestApproverPairInactiveUnit(t *testing.T) {
	f := newPairFx(t, "")
	f.u.active = false
	code, done := f.start(f.pair("second-admin", false))
	f.tg.Say(444, 444, code, false)
	if err := f.wait(done); err != nil {
		t.Fatal(err)
	}
	if got := f.u.list(); !slices.Equal(got, []string{"stop " + FirstUnit}) {
		t.Fatalf("systemctl: %v", got)
	}
	if !strings.Contains(f.out.String(), "taps in the chat of the channel") {
		t.Fatalf("with chat_id, a note says where the approver taps:\n%s", f.out.String())
	}
}

const secondAdmin = `
# Paired by pullgate approver pair on 2026-12-18.
[[approver]]
name = "second-admin"
channel = "telegram"
id = "444"

# Enrolled by pullgate approver add. Fingerprint x.
[[passkey]]
approver = "second-admin"
channel = "telegram"
credential_id = %q
alg = %q
public_key = %q
`

const signingTable = `
[signing]
rp_id = "example.com"
origin = "https://approve.example.com"
page = "https://approve.example.com/sign.html"
`

func (f *pairFx) withSecondAdmin() string {
	f.t.Helper()
	c := passkeytest.NewKey(f.t, "ES256").Credential()
	pub, err := c.PublicKeyText()
	if err != nil {
		f.t.Fatal(err)
	}
	if !strings.Contains(f.read(), "[signing]") {
		f.write(f.read() + signingTable)
	}
	body := f.read() + fmt.Sprintf(secondAdmin, passkey.B64(c.ID), c.Alg, pub) + "\n# A comment of the owner at the end.\n"
	f.write(body)
	f.load()
	return body
}

func (f *pairFx) remove(name, channel string) error {
	r := &Remove{Path: f.path, ConfigDir: f.dir, Name: name, Channel: channel, UID: uint32(os.Geteuid()), Out: f.out, Systemctl: f.u.systemctl}
	return r.Run(context.Background())
}

// TestApproverRemove: the [[approver]] and its [[passkey]] go, with the
// comment lines that pullgate wrote for them; every other line stays; the
// running channel units restart. After it, root and the channel know the
// ID no more (code6x/pullgate#164).
func TestApproverRemove(t *testing.T) {
	f := newPairFx(t, "")
	f.write(f.read() + signingTable)
	before := f.read()
	f.withSecondAdmin()
	if err := f.remove("second-admin", ""); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if got, want := f.read(), before+"\n\n\n# A comment of the owner at the end.\n"; got != want {
		t.Fatalf("listener.toml:\n%s\nwant:\n%s", got, want)
	}
	l := f.load()
	if _, ok := l.ApproverFor("telegram", "444"); ok || len(l.Passkeys) != 0 {
		t.Fatalf("the approver must be gone: %+v", l)
	}
	if _, ok := l.ApproverFor("telegram", "111"); !ok {
		t.Fatal("the owner stays")
	}
	if got := f.u.list(); !slices.Equal(got, []string{"try-restart " + FirstUnit}) {
		t.Fatalf("systemctl: %v", got)
	}
}

// TestRemoveKeepsAdd: remove keeps the [add] table of root as it is,
// before and after the tables that it cuts.
func TestRemoveKeepsAdd(t *testing.T) {
	const add = "\n[add]\ntelegram = true\ntelegram_allow = [{ repo = \"example-org/example-recipe\" }]\n"
	for _, first := range []bool{true, false} {
		f := newPairFx(t, "")
		if first {
			f.write(f.read() + add)
		}
		f.withSecondAdmin()
		if !first {
			f.write(f.read() + add)
		}
		want := f.load().Add
		if !want.Telegram || len(want.TelegramAllow) != 1 {
			t.Fatalf("the test needs the opt-in on: %+v", want)
		}
		if err := f.remove("second-admin", ""); err != nil {
			t.Fatal(err)
		}
		if got := f.load().Add; !reflect.DeepEqual(got, want) || !strings.Contains(f.read(), add) {
			t.Fatalf("[add] changed: %+v\n%s", got, f.read())
		}
	}
}

// TestApproverRemoveRefuses: a person whom an instance names, a name that
// is not there, and tables that the command cannot cut write nothing and
// restart nothing.
func TestApproverRemoveRefuses(t *testing.T) {
	t.Run("named by an instance", func(t *testing.T) {
		f := newPairFx(t, "")
		body := f.withSecondAdmin()
		if err := os.WriteFile(filepath.Join(f.dir, "a.toml"), []byte("approvers = [\"second-admin\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := f.remove("second-admin", "")
		if err == nil || !strings.Contains(err.Error(), filepath.Join(f.dir, "a.toml")) {
			t.Fatalf("must say which file: %v", err)
		}
		if f.read() != body || len(f.u.list()) != 0 {
			t.Fatal("nothing may change")
		}
	})
	t.Run("not there", func(t *testing.T) {
		f := newPairFx(t, "")
		if err := f.remove("second-admin", ""); err == nil {
			t.Fatal("an unknown name must be refused")
		}
	})
	t.Run("inline table", func(t *testing.T) {
		f := newPairFx(t, "")
		// All approvers as one inline array: no [[approver]] header to cut.
		body := strings.Replace(f.read(), "[[approver]]\nname = \"owner\"\nchannel = \"telegram\"\nid = \"111\"\nupdate = true\n", "", 1)
		body = strings.Replace(body, "instances = [\"a\"]\n",
			"instances = [\"a\"]\napprover = [\n  { name = \"owner\", channel = \"telegram\", id = \"111\", update = true },\n  { name = \"second-admin\", channel = \"telegram\", id = \"444\" },\n]\n", 1)
		f.write(body)
		f.load()
		if err := f.remove("second-admin", ""); err == nil || f.read() != body {
			t.Fatalf("a table that is not [[approver]] must be refused: %v", err)
		}
	})
	t.Run("restart fails", func(t *testing.T) {
		f := newPairFx(t, "")
		f.withSecondAdmin()
		f.u.fail = "try-restart"
		if err := f.remove("second-admin", ""); err == nil || !strings.Contains(err.Error(), "systemctl restart "+FirstUnit) {
			t.Fatalf("a failed restart is an error with the fix: %v", err)
		}
	})
}

// TestApproverPairRefusesTheTokenFile: root reads the token only from a
// regular file of mode 0600, not through a link, with a token in it.
// Otherwise nothing is stopped or written, and the token is not printed.
func TestApproverPairRefusesTheTokenFile(t *testing.T) {
	cases := map[string]func(f *pairFx, tok string){
		"a symlink": func(f *pairFx, tok string) {
			real := filepath.Join(f.dir, "real-token")
			if err := os.Rename(tok, real); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, tok); err != nil {
				t.Fatal(err)
			}
		},
		"mode 0640": func(_ *pairFx, tok string) {
			if err := os.Chmod(tok, 0o640); err != nil {
				t.Fatal(err)
			}
		},
		"a FIFO": func(_ *pairFx, tok string) {
			if err := os.Remove(tok); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(tok, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a folder that others can write": func(f *pairFx, tok string) {
			open := filepath.Join(f.dir, "open")
			if err := os.Mkdir(open, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(open, 0o777); err != nil {
				t.Fatal(err)
			}
			moved := filepath.Join(open, "bot-token")
			if err := os.Rename(tok, moved); err != nil {
				t.Fatal(err)
			}
			f.write(strings.Replace(f.read(), strconv.Quote(tok), strconv.Quote(moved), 1))
		},
		"no token": func(_ *pairFx, tok string) {
			if err := os.WriteFile(tok, []byte("not a token\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			f := newPairFx(t, "")
			spoil(f, filepath.Join(f.dir, "bot-token"))
			before := f.read()
			err := f.pair("second-admin", false).Run(context.Background())
			if err == nil || !strings.Contains(err.Error(), "Fix:") {
				t.Fatalf("must be refused with a fix: %v", err)
			}
			if strings.Contains(err.Error(), testToken) || strings.Contains(f.out.String(), testToken) {
				t.Fatal("the token must never be printed")
			}
			if f.read() != before || len(f.u.list()) != 0 {
				t.Fatal("nothing may be written or stopped")
			}
		})
	}
}

// TestApproverPairStopFails: when the unit cannot be stopped, nothing is
// written and nothing is started.
func TestApproverPairStopFails(t *testing.T) {
	f := newPairFx(t, "")
	f.u.fail = "stop"
	before := f.read()
	if err := f.pair("second-admin", false).Run(context.Background()); err == nil {
		t.Fatal("a failed stop must be an error")
	}
	if f.read() != before || !slices.Equal(f.u.list(), []string{"stop " + FirstUnit}) {
		t.Fatalf("nothing may be written or started: %v", f.u.list())
	}
}

// TestApproverCommandsRefuseTheOldKeys: a listener.toml with the old keys
// at the top gets no [[approver]] and loses none.
func TestApproverCommandsRefuseTheOldKeys(t *testing.T) {
	f := newPairFx(t, "")
	body := fmt.Sprintf("owner_id = 111\nchat_id = 42\ntoken_file = %q\ninstances = [\"a\"]\n", filepath.Join(f.dir, "bot-token"))
	f.write(body)
	if err := f.pair("second-admin", false).Run(context.Background()); err == nil || !strings.Contains(err.Error(), "old keys") {
		t.Fatalf("pair: %v", err)
	}
	if err := f.remove("owner", ""); err == nil || !strings.Contains(err.Error(), "old keys") {
		t.Fatalf("remove: %v", err)
	}
	if f.read() != body || len(f.u.list()) != 0 {
		t.Fatal("nothing may change")
	}
}

// instanceConfig is a valid instance config with extra keys on top.
func instanceConfig(extra string) string {
	return extra + `
[repo]
url = "ssh://git@git.example.com/owner/config-repo.git"
deploy_key = "/etc/pullgate/x.key"
known_hosts = "/etc/pullgate/x.known_hosts"
[commands]
apply = ["/usr/local/sbin/install-config"]
`
}

// TestApproverRemoveKeepsEveryInstanceApprovable: the removal is refused
// when an instance could no longer be approved, also an instance that
// listener.toml does not list, and also when the person stays on another
// channel.
func TestApproverRemoveKeepsEveryInstanceApprovable(t *testing.T) {
	t.Run("not listed", func(t *testing.T) {
		f := newPairFx(t, "")
		body := f.withSecondAdmin()
		p := filepath.Join(f.dir, "b.toml")
		if err := os.WriteFile(p, []byte(instanceConfig("approvers = [\"second-admin\"]\n")), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := f.remove("second-admin", ""); err == nil || !strings.Contains(err.Error(), p) {
			t.Fatalf("must name the file: %v", err)
		}
		if f.read() != body || len(f.u.list()) != 0 {
			t.Fatal("nothing may change")
		}
	})
	t.Run("the only passkey", func(t *testing.T) {
		f := newPairFx(t, "")
		body := f.withSecondAdmin()
		p := filepath.Join(f.dir, "a.toml")
		if err := os.WriteFile(p, []byte(instanceConfig("approval_level = \"signed\"\n")), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := f.remove("second-admin", ""); err == nil || !strings.Contains(err.Error(), p) || !strings.Contains(err.Error(), "nobody could approve") {
			t.Fatalf("must name the file: %v", err)
		}
		if f.read() != body || len(f.u.list()) != 0 {
			t.Fatal("nothing may change")
		}
	})
}

// TestApproverRemoveRefusesMore: the reboot flag goes with the table, and
// a channel that does not exist is refused.
func TestApproverRemoveRefusesMore(t *testing.T) {
	t.Run("the reboot flag", func(t *testing.T) {
		f := newPairFx(t, "")
		body := f.withSecondAdmin()
		body = strings.Replace(body, "id = \"444\"\n", "id = \"444\"\nreboot = true\n", 1)
		f.write(body)
		f.load()
		if err := f.remove("second-admin", ""); err != nil {
			t.Fatalf("reboot is a known key: %v", err)
		}
	})
	t.Run("no such channel", func(t *testing.T) {
		f := newPairFx(t, "")
		body := f.withSecondAdmin()
		if err := f.remove("second-admin", "backup"); err == nil || f.read() != body {
			t.Fatalf("an unknown channel must be refused: %v", err)
		}
	})
}

// TestApproverRemoveWarnsOfTheFlags: the last approver with update = true
// (or reboot = true) is removed (a lost phone must be easy to remove),
// with a warning that nobody can approve /update (or /reboot) now.
func TestApproverRemoveWarnsOfTheFlags(t *testing.T) {
	for _, key := range []string{"update", "reboot"} {
		t.Run(key, func(t *testing.T) {
			f := newPairFx(t, "")
			body := f.withSecondAdmin()
			body = strings.Replace(body, "id = \"111\"\nupdate = true\n", "id = \"111\"\n", 1)
			body = strings.Replace(body, "id = \"444\"\n", "id = \"444\"\n"+key+" = true\n", 1)
			if key == "reboot" {
				body = strings.Replace(body, "id = \"111\"\n", "id = \"111\"\nupdate = true\n", 1)
			}
			f.write(body)
			f.load()
			if err := f.remove("second-admin", ""); err != nil {
				t.Fatal(err)
			}
			what := map[string]string{"update": "/update or /add.", "reboot": "/reboot."}[key]
			if !strings.Contains(f.out.String(), "WARNING: no approver has "+key+" = true any more, so nobody can approve "+what) {
				t.Fatalf("a warning:\n%s", f.out.String())
			}
			if _, ok := f.load().ApproverFor("telegram", "444"); ok {
				t.Fatal("the approver must be gone")
			}
		})
	}
}

// An update replaced the program while the person made the passkey or sent the
// code: the old version writes nothing. It is asked under the lock of the
// updates, so no update can come after the answer.
func TestNothingAfterAnUpdate(t *testing.T) {
	old := errors.New("an update replaced it")
	for _, what := range []string{"add", "pair", "record", "remove"} {
		t.Run(what, func(t *testing.T) {
			f := newPairFx(t, "private_chats = true")
			st, asked := testgit.PrivateDir(t), 0
			still := func() error {
				asked++
				if l, err := (state.Dir{Path: filepath.Join(st, state.UpdateLock)}).Lock(false); !errors.Is(err, state.ErrBusy) {
					_ = l.Close()
					t.Errorf("asked without the lock: %v", err)
				}
				return old
			}
			before := f.withSecondAdmin()
			var err error
			switch what {
			case "add":
				pr, pw := io.Pipe()
				p := &page{t: t, k: passkeytest.NewKey(t, passkey.AlgES256), origin: "https://approve.example.com", flags: passkeytest.UP | passkeytest.UV | passkeytest.AT, pr: pr, pw: pw}
				err = (&Add{Path: f.path, StateDir: st, Host: "example-host", Name: "owner", Channel: "telegram", ID: "111", UID: uint32(os.Geteuid()), In: pr, Out: p, Still: still}).Run()
				_ = pw.Close()
			case "pair", "record":
				p := f.pair("third-admin", false)
				p.StateDir, p.Still = st, still
				if what == "record" {
					p.Command = "pullgate host-config pair --commit abc"
					p.Record = func(string, string) error { t.Error("recorded"); return nil }
				}
				code, done := f.start(p)
				f.tg.Say(555, 555, code, false)
				err = f.wait(done)
			case "remove":
				err = (&Remove{Path: f.path, ConfigDir: f.dir, StateDir: st, Name: "second-admin", UID: uint32(os.Geteuid()), Out: f.out, Systemctl: f.u.systemctl, Still: still}).Run(context.Background())
			}
			if !errors.Is(err, old) || asked != 1 {
				t.Errorf("%v, asked %d times", err, asked)
			}
			if f.read() != before {
				t.Errorf("listener.toml changed:\n%s", f.read())
			}
		})
	}
}
