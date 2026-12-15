package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
)

// The test contract: "read" reads the commit before the tap, "send" does
// not, "probe" is optional.
func init() {
	Register("testkind", Contract{Version: 3, Ops: map[string]Op{
		"read":  {ReadsCommit: true},
		"send":  {},
		"probe": {Optional: true},
	}})
}

type fixture struct {
	dir string
	uid uint32
	me  string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := strconv.Atoi(u.Uid)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return &fixture{dir: dir, uid: uint32(uid), me: u.Username}
}

// script writes an executable plugin and returns its path and SHA-256.
func (f *fixture) script(t *testing.T, name, body string) (string, string) {
	t.Helper()
	p := filepath.Join(f.dir, name)
	b := []byte("#!/bin/sh\n" + body + "\n")
	if err := os.WriteFile(p, b, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o755); err != nil {
		t.Fatal(err)
	}
	s := sha256.Sum256(b)
	return p, hex.EncodeToString(s[:])
}

// catalog writes plugins.toml and loads it.
func (f *fixture) catalog(t *testing.T, text string) (*Catalog, error) {
	t.Helper()
	p := filepath.Join(f.dir, File)
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	return Load(p, f.uid, nil)
}

func (f *fixture) entry(id, path, sum string, extra string) string {
	return fmt.Sprintf("[[plugin]]\nid = %q\ntype = \"testkind\"\npath = %q\nversion = \"1.2.3\"\nsha256 = %q\nuser = %q\n%s\n", id, path, sum, f.me, extra)
}

func (f *fixture) mustCaller(t *testing.T, text string) *Caller {
	t.Helper()
	c, err := f.catalog(t, text)
	if err != nil {
		t.Fatal(err)
	}
	return &Caller{Catalog: c, UID: f.uid, Version: "9.9.9"}
}

const echoDescribe = `cat > "$(dirname "$0")/stdin.json"
for op; do :; done
case "$op" in
describe) echo '{"id":"example.tools/test-one","version":"1.2.3","contract":"testkind","contract_version":3,"operations":["describe","read","send"]}' ;;
send) echo '{"result":"ok"}' ;;
esac`

func TestCallSendsOneJSONAndReadsOne(t *testing.T) {
	f := newFixture(t)
	p, sum := f.script(t, "plug", echoDescribe)
	c := f.mustCaller(t, f.entry("example.tools/test-one", p, sum, `args = ["--mode", "x"]`))
	var out struct{ Result string }
	if err := c.Call(context.Background(), "example.tools/test-one", "send", map[string]string{"k": "v"}, &out); err != nil {
		t.Fatal(err)
	}
	if out.Result != "ok" {
		t.Fatalf("result %q", out.Result)
	}
	b, err := os.ReadFile(filepath.Join(f.dir, "stdin.json"))
	if err != nil {
		t.Fatal(err)
	}
	var req Request
	if err := json.Unmarshal(b, &req); err != nil {
		t.Fatal(err)
	}
	if req.Op != "send" || req.Contract != "testkind" || req.ContractVersion != 3 || req.PluginID != "example.tools/test-one" || string(req.Data) != `{"k":"v"}` {
		t.Fatalf("request %+v", req)
	}
	d, err := c.DescribeCheck(context.Background(), "example.tools/test-one")
	if err != nil {
		t.Fatal(err)
	}
	if !d.Has("read") || d.Has("probe") {
		t.Fatalf("describe %+v", d)
	}
}

func TestCallEnvironmentIsTheCatalogs(t *testing.T) {
	t.Setenv("PULLGATE_SECRET_OF_ROOT", "do-not-pass")
	f := newFixture(t)
	p, sum := f.script(t, "plug", `env | sort > "$(dirname "$0")/env.txt"; echo '{}'`)
	c := f.mustCaller(t, f.entry("example.tools/test-one", p, sum, `env = ["EXAMPLE_ONE=1"]`))
	var out map[string]any
	if err := c.Call(context.Background(), "example.tools/test-one", "send", nil, &out); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(f.dir, "env.txt"))
	env := string(b)
	for _, want := range []string{"EXAMPLE_ONE=1", "PULLGATE_PLUGIN_ID=example.tools/test-one", "PULLGATE_PLUGIN_OP=send"} {
		if !strings.Contains(env, want) {
			t.Errorf("env lacks %s:\n%s", want, env)
		}
	}
	if strings.Contains(env, "do-not-pass") || strings.Contains(env, "HOME=") {
		t.Errorf("env holds root's environment:\n%s", env)
	}
}

// The checks of the plugin file run before each call: a changed file, a
// file that others can write, or a symlink is never run.
func TestCallChecksTheFileBeforeEachCall(t *testing.T) {
	f := newFixture(t)
	marker := filepath.Join(f.dir, "ran")
	p, sum := f.script(t, "plug", `touch `+marker+`; echo '{}'`)
	c := f.mustCaller(t, f.entry("example.tools/test-one", p, sum, ""))
	var out map[string]any
	if err := c.Call(context.Background(), "example.tools/test-one", "send", nil, &out); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(marker)

	// Changed after the catalog was written: the SHA-256 differs.
	if err := os.WriteFile(p, []byte("#!/bin/sh\ntouch "+marker+"\necho '{}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := c.Call(context.Background(), "example.tools/test-one", "send", nil, &out)
	if err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("a changed plugin ran: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the changed plugin ran")
	}

	// Writable by others.
	p2, sum2 := f.script(t, "plug2", `touch `+marker+`; echo '{}'`)
	if err := os.Chmod(p2, 0o757); err != nil {
		t.Fatal(err)
	}
	c = f.mustCaller(t, f.entry("example.tools/test-one", p2, sum2, ""))
	if err := c.Call(context.Background(), "example.tools/test-one", "send", nil, &out); err == nil {
		t.Fatal("a plugin that others can write ran")
	}

	// A symlink.
	link := filepath.Join(f.dir, "link")
	if err := os.Symlink(p, link); err != nil {
		t.Fatal(err)
	}
	c = f.mustCaller(t, f.entry("example.tools/test-one", link, sum, ""))
	if err := c.Call(context.Background(), "example.tools/test-one", "send", nil, &out); err == nil {
		t.Fatal("a symlink plugin ran")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a refused plugin ran")
	}

	// Not in the catalog.
	if err := c.Call(context.Background(), "example.tools/other", "send", nil, &out); err == nil || !strings.Contains(err.Error(), "not in the catalog") {
		t.Fatalf("unknown id: %v", err)
	}
}

func TestCallFailures(t *testing.T) {
	cases := []struct{ name, body, extra, want string }{
		{"exit", `echo 'token refused: make a new one' >&2; exit 3`, "", "token refused: make a new one"},
		{"timeout", `sleep 30; echo '{}'`, `timeout = "1s"`, "timed out after 1s"},
		{"output", `head -c 5000 /dev/zero | tr '\0' 'a'`, `output_limit = 1024`, "more than 1024 bytes"},
		{"bad json", `echo 'not json'`, "", "not one JSON object"},
		{"two values", `echo '{} {}'`, "", "more than one JSON value"},
		{"stderr lines", `printf 'first line\nsecond line\n' >&2; exit 1`, "", "first line"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p, sum := f.script(t, "plug", tc.body)
			c := f.mustCaller(t, f.entry("example.tools/test-one", p, sum, tc.extra))
			var out map[string]any
			start := time.Now()
			err := c.Call(context.Background(), "example.tools/test-one", "send", nil, &out)
			var pe *Error
			if !errors.As(err, &pe) || !strings.Contains(pe.Reason, tc.want) {
				t.Fatalf("err %v, want a reason with %q", err, tc.want)
			}
			if strings.Contains(pe.Reason, "second line") || strings.ContainsAny(pe.Reason, "\n\r") {
				t.Fatalf("reason is not one line: %q", pe.Reason)
			}
			if time.Since(start) > 10*time.Second {
				t.Fatal("the timeout did not stop the plugin")
			}
		})
	}
}

func TestCatalogChecks(t *testing.T) {
	f := newFixture(t)
	p, sum := f.script(t, "plug", "echo '{}'")
	ok := func(extra string) string { return f.entry("example.tools/test-one", p, sum, extra) }
	cases := []struct{ name, text, want string }{
		{"short id", strings.Replace(ok(""), "example.tools/test-one", "sink-one", 1), "full plugin ID"},
		{"type", strings.Replace(ok(""), `"testkind"`, `"nothing"`, 1), "not a plugin type"},
		{"relative path", strings.Replace(ok(""), p, "plug", 1), "absolute path"},
		{"sha", strings.Replace(ok(""), sum, "abc", 1), "64 lower-case hex"},
		{"self without version", strings.Replace(ok(""), sum, SelfSHA, 1), `version = "pullgate"`},
		{"no user", strings.Replace(ok(""), `user = "`+f.me+`"`, "", 1), "no user for the operation"},
		{"unknown op user", ok("[plugin.users]\nfly = \"x\""), "not an operation"},
		{"env PATH", ok(`env = ["PATH=/tmp"]`), "cannot be set"},
		{"env LD", ok(`env = ["LD_PRELOAD=/tmp/x.so"]`), "cannot be set"},
		{"env no =", ok(`env = ["TOKENVALUE-do-not-print"]`), "an entry has no '='"},
		{"timeout", ok(`timeout = "1h"`), "out of range"},
		{"output", ok(`output_limit = 10`), "out of range"},
		{"twice", ok("") + ok(""), "listed twice"},
		{"unknown key", ok(`color = "red"`), "unknown key"},
		{"upper key", ok(`Timeout = "5s"`), "lower case"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.catalog(t, tc.text)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "do-not-print") {
				t.Fatal("the error prints the value of an env entry")
			}
		})
	}
}

func TestCatalogFileMustBeRoots(t *testing.T) {
	f := newFixture(t)
	p := filepath.Join(f.dir, File)
	if err := os.WriteFile(p, []byte(""), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p, f.uid, nil); err == nil {
		t.Fatal("a catalog that others can write was used")
	}
}

func TestMissingCatalogHasOnlyTheDefaults(t *testing.T) {
	f := newFixture(t)
	def := Entry{ID: "example.tools/test-one", Type: "testkind", Path: "/usr/local/bin/pullgate", Args: []string{"plugin", "x"}, Version: SelfSHA, SHA256: SelfSHA, User: "nobody"}
	c, err := Load(filepath.Join(f.dir, File), f.uid, []Entry{def})
	if err != nil {
		t.Fatal(err)
	}
	e := c.Find(def.ID)
	if e == nil || !e.Builtin || e.Timeout.Duration != DefaultTimeout {
		t.Fatalf("defaults %+v", c.Plugins)
	}
	// A catalog entry with the same ID replaces the default.
	p, sum := f.script(t, "plug", "echo '{}'")
	c, err = func() (*Catalog, error) {
		pp := filepath.Join(f.dir, File)
		if err := os.WriteFile(pp, []byte(f.entry(def.ID, p, sum, "")), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(pp, f.uid, []Entry{def})
	}()
	if err != nil {
		t.Fatal(err)
	}
	if e := c.Find(def.ID); e.Builtin || e.Path != p || len(c.Plugins) != 1 {
		t.Fatalf("the catalog did not replace the default: %+v", c.Plugins)
	}
}

// A plugin pinned to the running pullgate runs only when its file is the
// same bytes as the running binary.
func TestSelfPin(t *testing.T) {
	f := newFixture(t)
	p, _ := f.script(t, "plug", `echo '{"id":"example.tools/test-one","version":"9.9.9","contract":"testkind","contract_version":3,"operations":["describe","read","send"]}'`)
	text := f.entry("example.tools/test-one", p, SelfSHA, "")
	text = strings.Replace(text, `version = "1.2.3"`, `version = "pullgate"`, 1)
	c := f.mustCaller(t, text)
	c.Self = p
	if _, err := c.DescribeCheck(context.Background(), "example.tools/test-one"); err != nil {
		t.Fatal(err)
	}
	other, _ := f.script(t, "other", "echo other")
	c = f.mustCaller(t, text)
	c.Self = other
	var out map[string]any
	if err := c.Call(context.Background(), "example.tools/test-one", "send", nil, &out); err == nil || !strings.Contains(err.Error(), "not the running pullgate") {
		t.Fatalf("a plugin that is not the running binary ran: %v", err)
	}
}

func TestDescribeMustMatchTheCatalog(t *testing.T) {
	cases := []struct{ name, answer, want string }{
		{"id", `{"id":"example.tools/other","version":"1.2.3","contract":"testkind","contract_version":3,"operations":["describe","read","send"]}`, "its id is"},
		{"version", `{"id":"example.tools/test-one","version":"1.2.4","contract":"testkind","contract_version":3,"operations":["describe","read","send"]}`, "the catalog says"},
		{"contract", `{"id":"example.tools/test-one","version":"1.2.3","contract":"testkind","contract_version":2,"operations":["describe","read","send"]}`, "contract"},
		{"op", `{"id":"example.tools/test-one","version":"1.2.3","contract":"testkind","contract_version":3,"operations":["describe","read"]}`, "operation send"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p, sum := f.script(t, "plug", "echo '"+tc.answer+"'")
			c := f.mustCaller(t, f.entry("example.tools/test-one", p, sum, ""))
			if _, err := c.DescribeCheck(context.Background(), "example.tools/test-one"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
		})
	}
}

// An operation that reads the commit before the tap never runs as root
// or as the listener user; no operation runs as the listener user.
func TestUserRules(t *testing.T) {
	users := map[string][2]int{"root": {0, 0}, "rootgroup": {1001, 0}, "pullgate": {998, 998}, "pullgate-sink": {997, 997}, "sharesgroup": {996, 998}}
	r := Rules{ListenerUser: "pullgate", Lookup: func(n string) (int, int, error) {
		u, ok := users[n]
		if !ok {
			return 0, 0, errors.New("unknown user")
		}
		return u[0], u[1], nil
	}}
	e := &Entry{ID: "example.tools/test-one", Type: "testkind", User: "pullgate-sink"}
	cases := []struct {
		user, op string
		ok       bool
	}{
		{"pullgate-sink", "read", true},
		{"pullgate-sink", "send", true},
		{"root", "read", false},
		{"rootgroup", "read", false},
		{"root", "send", true}, // the host config may choose root for an operation that does not read the commit
		{"pullgate", "read", false},
		{"pullgate", "send", false},
		{"sharesgroup", "send", false},
		{"nobody-here", "send", false},
	}
	for _, tc := range cases {
		e.Users = map[string]string{tc.op: tc.user}
		_, err := e.UserFor(tc.op, r)
		if (err == nil) != tc.ok {
			t.Errorf("%s as %s: err %v, want ok=%v", tc.op, tc.user, err, tc.ok)
		}
	}
	// Call checks the user too, before it runs anything.
	f := newFixture(t)
	marker := filepath.Join(f.dir, "ran")
	p, sum := f.script(t, "plug", `touch `+marker+`; echo '{}'`)
	c := f.mustCaller(t, f.entry("example.tools/test-one", p, sum, "[plugin.users]\nread = \"root\""))
	c.Rules = r
	var out map[string]any
	if err := c.Call(context.Background(), "example.tools/test-one", "read", nil, &out); err == nil || !strings.Contains(err.Error(), "never run as root") {
		t.Fatalf("a commit-reading operation as root: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the plugin ran")
	}
}

func TestCleanReason(t *testing.T) {
	long := strings.Repeat("x", 500)
	if r := CleanReason(long); len([]rune(r)) != MaxReason {
		t.Fatalf("len %d", len([]rune(r)))
	}
	if r := CleanReason("a\x1b[31mb\tc`d\nsecond"); r != "a [31mb c d" {
		t.Fatalf("%q", r)
	}
	if CleanReason("") == "" {
		t.Fatal("empty reason")
	}
}

// No operation runs as a check user (it runs commit code before the
// tap), and a user that cannot be looked up is a refusal.
func TestUserRulesOthers(t *testing.T) {
	users := map[string][2]int{"pullgate": {998, 998}, "pullgate-check": {995, 995}, "pullgate-sink": {997, 997}}
	r := Rules{ListenerUser: "pullgate", Others: []string{"pullgate-check"}, Lookup: func(n string) (int, int, error) {
		u, ok := users[n]
		if !ok {
			return 0, 0, errors.New("unknown user")
		}
		return u[0], u[1], nil
	}}
	e := &Entry{ID: "example.tools/test-one", Type: "testkind", User: "pullgate-check"}
	if _, err := e.UserFor("send", r); err == nil || !strings.Contains(err.Error(), "check user") {
		t.Fatalf("a plugin as the check user: %v", err)
	}
	e.User = "pullgate-sink"
	if _, err := e.UserFor("send", r); err != nil {
		t.Fatal(err)
	}
	r.Others = []string{"no-such-user"}
	if _, err := e.UserFor("send", r); err == nil || !strings.Contains(err.Error(), "cannot be looked up") {
		t.Fatalf("an unknown other user: %v", err)
	}
	r.Others, r.ListenerUser = nil, "no-such-listener"
	if _, err := e.UserFor("send", r); err == nil {
		t.Fatal("an unknown listener user passed")
	}
}

func TestOutputMustBeOneObject(t *testing.T) {
	for _, body := range []string{`echo '{"result":"accepted"}}'`, `echo '[1]'`, `echo '"x"'`} {
		f := newFixture(t)
		p, sum := f.script(t, "plug", body)
		c := f.mustCaller(t, f.entry("example.tools/test-one", p, sum, ""))
		var out map[string]any
		if err := c.Call(context.Background(), "example.tools/test-one", "send", nil, &out); err == nil {
			t.Fatalf("%s: accepted", body)
		}
	}
}

// The self pin works with the real /proc/self/exe, a symlink.
func TestSelfPinProcSelfExe(t *testing.T) {
	c := &Caller{}
	if _, err := c.self(); err != nil {
		t.Fatal(err)
	}
}

// Without the listener config, or with a broken instance config, the
// users that no plugin may run as are not known: an error.
func TestHostUsersFailClosed(t *testing.T) {
	f := newFixture(t)
	if _, err := HostUsers(f.dir, f.uid); err == nil {
		t.Fatal("no listener.toml, but no error")
	}
	b, err := os.ReadFile("../../contrib/examples/listener.toml")
	if err != nil {
		t.Fatal(err)
	}
	for n, body := range map[string]string{"listener.toml": string(b), "example-app.toml": "not toml ["} {
		p := filepath.Join(f.dir, n)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := HostUsers(f.dir, f.uid); err == nil || !strings.Contains(err.Error(), "instance example-app") {
		t.Fatalf("a broken instance config: %v", err)
	}
	if _, err := HostCheckUsers(f.dir, f.uid); err == nil || !strings.Contains(err.Error(), "instance example-app") {
		t.Fatalf("a broken instance config: %v", err)
	}
	if _, err := HostCheckUsers(t.TempDir(), f.uid); err == nil {
		t.Fatal("no listener.toml, but no error")
	}
}

// A channel runs as the listener user of listener.toml and never as
// root or a user that shares a group with a check user; every other
// plugin is refused the listener user, so no other plugin runs as a
// channel's user (DESIGN.md section 30, "Trust").
func TestChannelUserRules(t *testing.T) {
	Register(ChannelType, Contract{Version: 1, Ops: map[string]Op{"serve": {}}})
	users := map[string][2]int{
		"pullgate": {998, 998}, "pullgate-alias": {998, 998}, "pullgate-check": {995, 995},
		"pullgate-sink": {997, 997}, "root": {0, 0}, "rootgroup": {990, 0}, "checkgroup": {994, 998},
		"listenergroup": {993, 998},
	}
	r := Rules{ListenerUser: "pullgate", Others: []string{"pullgate", "pullgate-alias", "pullgate-check"}, CheckUsers: []string{"pullgate-check"}, Channel: "example.tools/channel-one", Lookup: func(n string) (int, int, error) {
		u, ok := users[n]
		if !ok {
			return 0, 0, errors.New("unknown user")
		}
		return u[0], u[1], nil
	}}
	ch := &Entry{ID: "example.tools/channel-one", Type: ChannelType}
	for _, tc := range []struct {
		user string
		ok   bool
		why  string
	}{
		{"pullgate", true, ""},
		{"root", false, "never runs as root"},
		{"rootgroup", false, "never runs as root"},
		{"pullgate-sink", false, "runs as the listener user"},
		{"listenergroup", false, "runs as the listener user"},
		{"pullgate-check", false, "runs as the listener user"},
		{"pullgate-alias", true, ""},
		{"no-such-user", false, "no-such-user"},
	} {
		ch.User = tc.user
		_, err := ch.UserFor(Describe, r)
		if (err == nil) != tc.ok || (err != nil && !strings.Contains(err.Error(), tc.why)) {
			t.Errorf("a channel as %s: err %v, want ok=%v", tc.user, err, tc.ok)
		}
	}
	// A check user that shares the listener user's group, or that is
	// the listener user (under its own name or another one).
	ch.User = "pullgate"
	for _, cu := range []string{"checkgroup", "pullgate", "pullgate-alias"} {
		r2 := r
		r2.CheckUsers = []string{"pullgate-check", cu}
		r2.Others = append(slices.Clone(r.Others), cu)
		if _, err := ch.UserFor("serve", r2); err == nil || !strings.Contains(err.Error(), "check user") {
			t.Errorf("a channel with the check user %s: %v", cu, err)
		}
	}
	// Only the channel of listener.toml runs as the listener user.
	other := &Entry{ID: "example.tools/channel-two", Type: ChannelType, User: "pullgate"}
	if _, err := other.UserFor(Describe, r); err == nil || !strings.Contains(err.Error(), "not the channel of listener.toml") {
		t.Fatalf("another channel of the catalog: %v", err)
	}
	r5 := r
	r5.Channel = ""
	if _, err := ch.UserFor("serve", r5); err == nil {
		t.Fatal("a channel ran with no channel in listener.toml")
	}
	// Without the check users, no channel runs.
	r4 := r
	r4.CheckUsers = nil
	if _, err := ch.UserFor("serve", r4); err == nil {
		t.Fatal("a channel ran with no known check users")
	}
	// Without the listener user, no channel runs.
	r3 := r
	r3.ListenerUser = ""
	if _, err := ch.UserFor("serve", r3); err == nil {
		t.Fatal("a channel ran with no known listener user")
	}
	// No other plugin runs as the channel's user, or in its group.
	sk := &Entry{ID: "example.tools/test-one", Type: "testkind"}
	for _, u := range []string{"pullgate", "pullgate-alias", "listenergroup"} {
		sk.User = u
		if _, err := sk.UserFor("send", r); err == nil {
			t.Errorf("a plugin of another type ran as %s, the channel's user", u)
		}
	}
}

// TestHostUsersHoldsEveryChannelUser: the user of each channel after the
// first is a user that no other plugin may run as (DESIGN.md section 30).
func TestHostUsersHoldsEveryChannelUser(t *testing.T) {
	f := newFixture(t)
	body := `instances = ["example-app"]

[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
settings = { chat_id = 42 }

[[channel]]
name = "tg2"
user = "pullgate-tg2"
plugin = "code6x.pullgate/channel-telegram"
settings = { chat_id = 43 }

[[approver]]
name = "owner"
channel = "telegram"
id = "111"
`
	if err := os.WriteFile(filepath.Join(f.dir, "listener.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	inst := "[repo]\nurl = \"ssh://git@git.example.com/owner/config-repo.git\"\nbranch = \"main\"\n\n[commands]\napply = [\"/bin/true\"]\ncheck_user = \"pullgate-check\"\n"
	if err := os.WriteFile(filepath.Join(f.dir, "example-app.toml"), []byte(inst), 0o600); err != nil {
		t.Fatal(err)
	}
	users, err := HostUsers(f.dir, f.uid)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(users, "pullgate-tg2") || !slices.Contains(users, "pullgate") {
		t.Fatalf("every channel's user must be in the host users: %v", users)
	}
}

// TestDistinctChannels: no two channels share a uid or a group, and no
// channel is, or shares a uid or group with, a check user.
func TestDistinctChannels(t *testing.T) {
	l := &config.Listener{Path: "listener.toml", Channels: []config.Channel{{Name: "telegram"}, {Name: "tg2"}}}
	l.Updates.ListenerUser = "pullgate"
	users := map[string][2]int{"pullgate": {100, 100}, "pullgate-tg2": {101, 101}, "pullgate-check": {102, 102}}
	lookup := func(n string) (int, int, error) {
		if u, ok := users[n]; ok {
			return u[0], u[1], nil
		}
		return 0, 0, errors.New("unknown user")
	}
	if err := DistinctChannels(l, []string{"pullgate-check"}, lookup); err != nil {
		t.Fatal(err)
	}
	for n, c := range map[string]struct {
		u      [2]int
		checks []string
	}{
		"same uid":           {u: [2]int{100, 101}},
		"same group":         {u: [2]int{101, 100}},
		"the check user's":   {u: [2]int{102, 101}, checks: []string{"pullgate-check"}},
		"the check's group":  {u: [2]int{101, 102}, checks: []string{"pullgate-check"}},
		"unknown check user": {u: [2]int{101, 101}, checks: []string{"nobody-here"}},
	} {
		t.Run(n, func(t *testing.T) {
			users["pullgate-tg2"] = c.u
			if err := DistinctChannels(l, c.checks, lookup); err == nil {
				t.Fatal("must be refused")
			}
		})
	}
	users["pullgate-tg2"] = [2]int{101, 101}
	delete(users, "pullgate-tg2")
	if err := DistinctChannels(l, nil, lookup); err == nil {
		t.Fatal("a channel user that does not exist must be refused")
	}
}
