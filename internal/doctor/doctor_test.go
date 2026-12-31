package doctor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/config/configtest"
	"github.com/code6x/pullgate/internal/ghkeep/ghkeeptest"
	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/passkey/passkeytest"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/recipe/recipetest"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/telegram/faketg"
	"github.com/code6x/pullgate/internal/testgit"
	"github.com/code6x/pullgate/internal/verify/verifygh"
)

const (
	name  = "config-repo"
	token = "123:test-token"
)

// fix is a host where every check passes. The test user plays root, the
// listener user and the check user.
type fix struct {
	t       *testing.T
	o       *Options
	base    string
	remote  *testgit.Remote
	out     strings.Builder
	tg      *faketg.Server
	enabled map[string]string // systemctl is-enabled answers
	active  string
	// loadState answers systemctl show --property=LoadState.
	loadState string
	readErr   error
	// channelScript replaces the fake channel-telegram; noChannel
	// leaves it out of the catalog.
	channelScript string
	noChannel     bool
}

func TestMain(m *testing.M) {
	syscall.Umask(0o022)
	os.Exit(m.Run())
}

func newFix(t *testing.T) *fix {
	t.Helper()
	testgit.NeedGit(t)
	// The files of the tests are in /tmp, which the delivery unit hides.
	deliverHidden = []string{"/root", "/home", "/run/user"}
	t.Cleanup(func() { deliverHidden = DeliverHidden })
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	f := &fix{t: t, base: testgit.PrivateDir(t), tg: faketg.New(t, token), active: "active"}
	// The gh of the host of /update: missing unless a test makes it, so
	// the gh of the machine that runs the tests never counts.
	updatesHostGH = filepath.Join(f.base, "host-gh")
	t.Cleanup(func() { updatesHostGH = verifygh.DefaultGH })
	// No gh of the machine that runs the tests counts.
	oldRule := verifierRule
	verifierRule = ghkeeptest.Rule(t, testgit.PrivateDir(t))
	t.Cleanup(func() { verifierRule = oldRule })
	// Nor its systemd: it may be old, or not there.
	oldSystemd := systemdVersion
	systemdVersion = func(context.Context) (int, error) { return 255, nil }
	t.Cleanup(func() { systemdVersion = oldSystemd })
	r := testgit.New(t)
	f.remote = r
	r.Commit("first", map[string]string{"value": "1\n"})
	b := f.base
	for _, d := range []string{"etc", "units", "bin"} {
		if err := os.Mkdir(filepath.Join(b, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Chmod(filepath.Join(b, "etc"), 0o755)
	for _, d := range []string{"state", "spool"} {
		if err := os.Mkdir(filepath.Join(b, d), map[string]os.FileMode{"state": 0o711, "spool": 0o755}[d]); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Chmod(filepath.Join(b, "state"), 0o711)
	f.write("bin/apply.sh", "#!/bin/sh\nexit 0\n", 0o700)
	f.write("etc/"+plugin.File, "", 0o644)
	f.write("etc/bot-token", token+"\n", 0o600)
	f.write("etc/listener.toml", fmt.Sprintf(`token_file = %q
owner_id = 42
chat_id = 42
instances = [%q]
spool_dir = %q
state_file = %q
api_url = %q

[updates]
listener_user = %q
`, filepath.Join(b, "etc/bot-token"), name, filepath.Join(b, "spool"), filepath.Join(b, "listener.json"), f.tg.URL, u.Username), 0o600)
	f.write("etc/"+name+".toml", fmt.Sprintf(`[repo]
url = %q
branch = "main"

[commands]
apply = [%q]
check_user = %q

[listener]
user = %q
`, r.Bare, filepath.Join(b, "bin/apply.sh"), u.Username, u.Username), 0o600)
	f.write("units/pullgate-listen.service", "listen\n", 0o644)
	f.write("units/pullgate-run@.timer", "timer\n", 0o644)
	f.enabled = map[string]string{"pullgate-listen.service": "enabled", "pullgate-run@" + name + ".timer": "enabled", "pullgate-update.timer": "enabled"}
	uid := uint32(os.Geteuid())
	// What the first run makes.
	sp := spool.Dirs{Base: filepath.Join(b, "spool"), Name: name}
	if err := sp.Ensure(uid, spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	sd := state.Dir{Path: filepath.Join(b, "state", name)}
	if err := sd.Ensure(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []struct {
		p string
		m os.FileMode
	}{{sd.Repo(), 0o700}, {sd.Trees(), 0o711}} {
		if err := os.MkdirAll(d.p, d.m); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(d.p, d.m)
	}
	if err := sd.Save(&state.State{}); err != nil {
		t.Fatal(err)
	}
	f.o = &Options{
		Version: "1.2.3", ConfigDir: filepath.Join(b, "etc"), StateDir: filepath.Join(b, "state"), SpoolDir: filepath.Join(b, "spool"),
		UnitDir: filepath.Join(b, "units"), Listener: filepath.Join(b, "etc/listener.toml"), UID: uid,
		Units:  map[string]string{"pullgate-listen.service": "listen\n", "pullgate-run@.timer": "timer\n"},
		Enable: []string{"pullgate-listen.service", "pullgate-run@NAME.timer", "pullgate-update.timer"},
		Systemctl: func(_ context.Context, args ...string) (string, error) {
			switch args[0] {
			case "is-enabled":
				if s, ok := f.enabled[args[1]]; ok {
					return s, nil
				}
				return "disabled", errors.New("exit status 1")
			case "is-active":
				return f.active, nil
			case "show":
				if f.loadState != "" && args[1] == "--property=LoadState" {
					return f.loadState, nil
				}
			}
			return "", errors.New("unknown")
		},
		ReadAs: func(_ context.Context, uid int, gids []int, path string) error {
			if f.readErr != nil {
				return f.readErr
			}
			if uid != os.Geteuid() || len(gids) == 0 || gids[0] != os.Getegid() {
				return fmt.Errorf("wrong user %d %v", uid, gids)
			}
			return ReadOne(path)
		},
		Out: &f.out,
	}
	return f
}

// channelDescribe is what the fake channel-telegram of the tests says.
const channelDescribe = `{"id":"code6x.pullgate/channel-telegram","version":"1.0.0","contract":"channel","contract_version":1,"operations":["describe","serve"],"can":["question","decision","command","notice"]}`

// channelEntry writes the fake channel-telegram and returns its catalog
// entry: the builtin one is the pullgate binary in /usr/local/bin, which
// the tests do not have.
func (f *fix) channelEntry() string {
	f.t.Helper()
	p := filepath.Join(f.base, "etc", "channel-telegram")
	body := "#!/bin/sh\ncat >/dev/null\necho '" + channelDescribe + "'\n"
	if f.channelScript != "" {
		body = f.channelScript
	}
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		f.t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(body))
	u, err := user.Current()
	if err != nil {
		f.t.Fatal(err)
	}
	return fmt.Sprintf("[[plugin]]\nid = \"code6x.pullgate/channel-telegram\"\ntype = \"channel\"\npath = %q\nversion = \"1.0.0\"\nsha256 = %q\nuser = %q\n\n", p, hex.EncodeToString(sum[:]), u.Username)
}

func (f *fix) write(p, body string, mode os.FileMode) {
	f.t.Helper()
	if p == "etc/"+plugin.File && !strings.Contains(body, "channel-telegram") && !f.noChannel {
		// Every catalog of the tests has the channel of listener.toml.
		body = f.channelEntry() + body
	}
	p = filepath.Join(f.base, p)
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fix) run() int {
	f.t.Helper()
	f.out.Reset()
	return Run(context.Background(), f.o)
}

func TestAllOK(t *testing.T) {
	f := newFix(t)
	if n := f.run(); n != 0 {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	out := f.out.String()
	for _, w := range []string{"All checks passed", "the listener user can read the outbox", "git can read the branch main", "as read back, are right"} {
		if !strings.Contains(out, w) {
			t.Fatalf("no %q:\n%s", w, out)
		}
	}
	if strings.Contains(out, token) {
		t.Fatal("the output shows the token")
	}
	// The test file is gone again.
	if left, _ := os.ReadDir(filepath.Join(f.o.SpoolDir, name, "outbox")); len(left) != 0 {
		t.Fatalf("left in the outbox: %v", left)
	}
}

func TestTelegramOK(t *testing.T) {
	f := newFix(t)
	f.o.Telegram = true
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "the token works") || !strings.Contains(f.out.String(), "the bot can reach the chat") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
}

// Each failing check: a problem with the fix in its line, and exit != 0.
func TestEachProblem(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(f *fix)
		want string
	}{
		{"unit missing", func(f *fix) { _ = os.Remove(filepath.Join(f.o.UnitDir, "pullgate-run@.timer")) }, "pullgate-run@.timer: it is not installed"},
		{"required unit not enabled", func(f *fix) { delete(f.enabled, "pullgate-run@"+name+".timer") }, "systemctl enable --now pullgate-run@" + name + ".timer"},
		{"listener not active", func(f *fix) { f.active = "failed" }, "is-active says \"failed\""},
		{"listener config writable by others", func(f *fix) { _ = os.Chmod(f.o.Listener, 0o666) }, "PROBLEM  listener config"},
		{"listener config not valid", func(f *fix) { f.write("etc/listener.toml", "owner_id = 1\n", 0o600) }, "PROBLEM  listener config"},
		{"listener config without the instance", func(f *fix) { f.o.Name = "other" }, "does not list the instance other"},
		{"listener config with another spool", func(f *fix) {
			b, _ := os.ReadFile(f.o.Listener)
			f.write("etc/listener.toml", strings.Replace(string(b), filepath.Join(f.base, "spool"), filepath.Join(f.base, "other"), 1), 0o600)
		}, "spool_dir of"},
		{"token readable by others", func(f *fix) { _ = os.Chmod(filepath.Join(f.base, "etc/bot-token"), 0o644) }, "PROBLEM  bot token"},
		{"telegram token refused", func(f *fix) {
			f.o.Telegram = true
			f.write("etc/bot-token", "999:wrong\n", 0o600)
		}, "getMe failed"},
		{"telegram chat not found", func(f *fix) { f.o.Telegram = true; f.tg.NoChat = true }, "getChat failed"},
		{"instance config writable by others", func(f *fix) { _ = os.Chmod(filepath.Join(f.o.ConfigDir, name+".toml"), 0o666) }, "PROBLEM  instance " + name},
		{"command writable by others", func(f *fix) { _ = os.Chmod(filepath.Join(f.base, "bin/apply.sh"), 0o777) }, "PROBLEM  instance " + name},
		{"command missing", func(f *fix) { _ = os.Remove(filepath.Join(f.base, "bin/apply.sh")) }, "PROBLEM  instance " + name},
		{"check user missing", func(f *fix) {
			p := filepath.Join(f.o.ConfigDir, name+".toml")
			b, _ := os.ReadFile(p)
			u, _ := user.Current()
			f.write("etc/"+name+".toml", strings.Replace(string(b), "check_user = \""+u.Username+"\"", "check_user = \"no-such-user-x\"", 1), 0o600)
		}, "no-such-user-x"},
		{"outbox mode changed", func(f *fix) { _ = os.Chmod(filepath.Join(f.o.SpoolDir, name, "outbox"), os.ModeSetgid|0o770) }, "outbox has owner"},
		{"inbox mode changed", func(f *fix) { _ = os.Chmod(filepath.Join(f.o.SpoolDir, name, "inbox"), 0o755) }, "inbox has owner"},
		{"state dir mode changed", func(f *fix) { _ = os.Chmod(filepath.Join(f.o.StateDir, name), 0o755) }, "systemctl start pullgate-run@" + name + ".service"},
		{"listener cannot read the outbox", func(f *fix) { f.readErr = errors.New("permission denied") }, "the listener user cannot read a file in"},
		{"config dir writable by others", func(f *fix) { _ = os.Chmod(f.o.ConfigDir, 0o775) }, "PROBLEM  listener config"},
		{"before enable: no unit is checked", func(f *fix) {
			f.o.BeforeEnable = true
			_ = os.Remove(filepath.Join(f.o.UnitDir, "pullgate-run@.timer"))
		}, "pullgate-run@.timer: it is not installed"},
		{"check user is the listener user", func(f *fix) { f.o.asRoot = true }, "is the listener user or has its group"},
		{"listener cannot read its config", func(f *fix) { f.readErr = errors.New("permission denied") }, "cannot be read by the listener user"},
		{"state file is not a regular file", func(f *fix) {
			p := filepath.Join(f.o.StateDir, name, "state.json")
			_ = os.Remove(p)
			_ = syscall.Mkfifo(p, 0o600)
		}, "is a p"},
		{"git cannot read the repo", func(f *fix) {
			p := filepath.Join(f.o.ConfigDir, name+".toml")
			b, _ := os.ReadFile(p)
			f.write("etc/"+name+".toml", strings.Replace(string(b), "branch = \"main\"", "branch = \"nope\"", 1), 0o600)
		}, "git cannot read the branch nope"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFix(t)
			c.set(f)
			n := f.run()
			out := f.out.String()
			if n == 0 || !strings.Contains(out, c.want) || !strings.Contains(out, "problem(s)") {
				t.Fatalf("problems %d, want %q:\n%s", n, c.want, out)
			}
			for _, l := range strings.Split(out, "\n") {
				if strings.HasPrefix(l, "PROBLEM") && !strings.Contains(l, "Fix") {
					t.Fatalf("a problem without a fix: %s", l)
				}
			}
			if strings.Contains(out, "wrong\n") || strings.Contains(out, token) {
				t.Fatal("the output shows a token")
			}
		})
	}
}

// A note is not a problem: a changed unit, an optional unit that is not
// enabled, a directory that the first run has not made yet.
func TestNotesAreNotProblems(t *testing.T) {
	f := newFix(t)
	f.write("units/pullgate-listen.service", "changed\n", 0o644)
	delete(f.enabled, "pullgate-update.timer")
	_ = os.RemoveAll(filepath.Join(f.o.StateDir, name, "trees"))
	if n := f.run(); n != 0 {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	out := f.out.String()
	for _, w := range []string{"pullgate-listen.service: it differs", "pullgate-update.timer: not enabled (optional", "not made yet: " + filepath.Join(f.o.StateDir, name, "trees")} {
		if !strings.Contains(out, w) {
			t.Fatalf("no %q:\n%s", w, out)
		}
	}
}

// [add] telegram and test_server are notes, not problems: root turned
// them on by hand (DESIGN.md section 34).
func TestAddOptInIsANote(t *testing.T) {
	f := newFix(t)
	b, err := os.ReadFile(f.o.Listener)
	if err != nil {
		t.Fatal(err)
	}
	f.write("etc/listener.toml", string(b)+"\n[add]\ntest_server = true\ntelegram = true\ntelegram_allow = [{ repo = \"example-org/example-recipe\" }]\n", 0o600)
	if n := f.run(); n != 0 {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	out := f.out.String()
	for _, w := range []string{"[add] test_server is on", "[add] telegram is on", "example-org/example-recipe (.github/workflows/release.yml)"} {
		if !strings.Contains(out, w) {
			t.Fatalf("no %q:\n%s", w, out)
		}
	}
}

// [updates] test_server is a note, not a problem: it is for tests only.
func TestUpdatesTestServerIsANote(t *testing.T) {
	f := newFix(t)
	b, err := os.ReadFile(f.o.Listener)
	if err != nil {
		t.Fatal(err)
	}
	f.write("etc/listener.toml", string(b)+"test_server = \"http://127.0.0.1:8080\"\n", 0o600)
	if n := f.run(); n != 0 {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	if out := f.out.String(); !strings.Contains(out, "[updates] test_server is set") {
		t.Fatalf("no note:\n%s", out)
	}
}

// token_file outside the config dir: doctor checks that file, not
// ConfigDir/bot-token (no CREDENTIALS_DIRECTORY under sudo).
func TestTokenFileOfTheConfig(t *testing.T) {
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	f := newFix(t)
	f.o.Telegram = true
	other := filepath.Join(f.base, "token")
	f.write("token", token+"\n", 0o600)
	b, _ := os.ReadFile(f.o.Listener)
	f.write("etc/listener.toml", strings.Replace(string(b), filepath.Join(f.base, "etc/bot-token"), other, 1), 0o600)
	f.write("etc/bot-token", "999:old\n", 0o600) // an old file that the listener does not use
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "bot token: "+other) {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
}

// Before enable: the enabled and active checks are left out, with a note.
func TestBeforeEnable(t *testing.T) {
	f := newFix(t)
	f.o.BeforeEnable = true
	f.enabled = map[string]string{}
	f.active = "inactive"
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "bootstrap enables them") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
}

// Names checks only those instances and the listener: a broken instance
// that is not named is no problem then (bootstrap --add, code6x/pullgate#79).
func TestNamesChecksOnlyThoseInstances(t *testing.T) {
	f := newFix(t)
	b, err := os.ReadFile(filepath.Join(f.base, "etc/listener.toml"))
	if err != nil {
		t.Fatal(err)
	}
	f.write("etc/listener.toml", strings.Replace(string(b), fmt.Sprintf("instances = [%q]", name), fmt.Sprintf("instances = [%q, \"broken\"]", name), 1), 0o600)
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "broken") {
		t.Fatalf("every instance: %d problems, want some for broken:\n%s", n, f.out.String())
	}
	f.o.Names = []string{name}
	// The channel is the host's: with an instance of listener.toml that
	// cannot be read, it cannot run (its check users are not known).
	if n := f.run(); n != 1 || strings.Contains(f.out.String(), "instance broken") || !strings.Contains(f.out.String(), "channel telegram: plugin code6x.pullgate/channel-telegram: not run") {
		t.Fatalf("Names: %d problems:\n%s", n, f.out.String())
	}
	f.o.Names = []string{name, "missing"}
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "does not list the instance missing") {
		t.Fatalf("a name that listener.toml does not list: %d problems:\n%s", n, f.out.String())
	}
}

// A manager instance (code6x/pullgate#79): ask mode, on_failure pause and
// a good gh pass; auto mode, rollback, no gh or an old gh are problems.
func TestManager(t *testing.T) {
	rel := recipetest.New(t)
	old := filepath.Join(testgit.PrivateDir(t), "gh")
	if err := os.WriteFile(old, []byte("#!/bin/sh\necho 'gh version 2.40.0 (2023-12-01)'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		mode, onFailure, gh, want string
	}{
		"good":     {"ask", "pause", rel.GH, ""},
		"auto":     {"auto", "pause", rel.GH, "\"ask\" mode"},
		"rollback": {"ask", "rollback", rel.GH, "\"pause\""},
		"no gh":    {"ask", "pause", "/nonexistent/gh", "checks each recipe with gh"},
		"old gh":   {"ask", "pause", old, "is not gh 2.93.0 or newer"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFix(t)
			b, err := os.ReadFile(filepath.Join(f.base, "etc", "config-repo.toml"))
			if err != nil {
				t.Fatal(err)
			}
			text := fmt.Sprintf("mode = %q\non_failure = %q\n", tc.mode, tc.onFailure) +
				strings.Replace(string(b), "branch = \"main\"\n", "branch = \"main\"\ndir = \"manager\"\n", 1) +
				fmt.Sprintf("\n[instances]\ngh = %q\nallow = [{ repo = \"example-org/example-recipe\" }]\n", tc.gh)
			f.write("etc/config-repo.toml", text, 0o600)
			n := f.run()
			out := f.out.String()
			if tc.want == "" {
				if n != 0 || !strings.Contains(out, "a manager: it adds instances from manager/instances.toml") || !strings.Contains(out, "it may add recipes of example-org/example-recipe") || !strings.Contains(out, "through the verifier code6x.pullgate/verify-gh") {
					t.Fatalf("%d problems:\n%s", n, out)
				}
				return
			}
			if n == 0 || !strings.Contains(out, "PROBLEM") || !strings.Contains(out, tc.want) {
				t.Fatalf("%d problems, want %q:\n%s", n, tc.want, out)
			}
		})
	}
}

// Two managers on one host are a problem: both may add the same name.
func TestTwoManagersAreAProblem(t *testing.T) {
	rel := recipetest.New(t)
	f := newFix(t)
	b, err := os.ReadFile(filepath.Join(f.base, "etc", name+".toml"))
	if err != nil {
		t.Fatal(err)
	}
	mgr := strings.Replace(string(b), "branch = \"main\"\n", "branch = \"main\"\ndir = \"manager\"\n", 1) + fmt.Sprintf("\n[instances]\ngh = %q\n", rel.GH)
	f.write("etc/"+name+".toml", mgr, 0o600)
	f.write("etc/second.toml", mgr, 0o600)
	l, err := os.ReadFile(filepath.Join(f.base, "etc/listener.toml"))
	if err != nil {
		t.Fatal(err)
	}
	f.write("etc/listener.toml", strings.Replace(string(l), fmt.Sprintf("instances = [%q]", name), fmt.Sprintf("instances = [%q, \"second\"]", name), 1), 0o600)
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "are both managers") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
}

// Two config instances on one host are a problem, one is fine.
func TestConfigInstances(t *testing.T) {
	f := newFix(t)
	b, err := os.ReadFile("../config/testdata/host-config.toml")
	if err != nil {
		t.Fatal(err)
	}
	// The repo, the program and the users of the fixture.
	own, err := os.ReadFile(filepath.Join(f.base, "etc", name+".toml"))
	if err != nil {
		t.Fatal(err)
	}
	line := func(key string) string { return regexp.MustCompile(`(?m)^` + key + ` = .*$`).FindString(string(own)) }
	c := regexp.MustCompile(`(?m)^(deploy_key|known_hosts) = .*$`).ReplaceAllString(string(b), "")
	c = regexp.MustCompile(`(?m)^url = .*$`).ReplaceAllLiteralString(c, line("url"))
	c = regexp.MustCompile(`(?m)^check_user = .*$`).ReplaceAllLiteralString(c, line("check_user"))
	c = strings.Replace(c, "\n[config]\n", "\n[listener]\n"+line("user")+"\n[config]\n", 1)
	b = []byte(strings.ReplaceAll(c, "/usr/local/bin/pullgate", filepath.Join(f.base, "bin/apply.sh")))
	l, err := os.ReadFile(filepath.Join(f.base, "etc/listener.toml"))
	if err != nil {
		t.Fatal(err)
	}
	add := func(names string) {
		f.write("etc/listener.toml", strings.Replace(string(l), fmt.Sprintf("instances = [%q]", name), fmt.Sprintf("instances = [%q, %s]", name, names), 1), 0o600)
		f.out.Reset()
		f.run()
	}
	f.write("etc/host-config.toml", string(b), 0o600)
	add(`"host-config"`)
	if s := f.out.String(); !strings.Contains(s, "PROBLEM  instance host-config") || !strings.Contains(s, "is not in this version of pullgate") || strings.Contains(s, "the config instance: it changes") {
		t.Fatalf("switched off:\n%s", s)
	}
	t.Cleanup(configtest.ConfigInstance())
	add(`"host-config"`)
	if s := f.out.String(); !strings.Contains(s, "the config instance: it changes the config of this host from pullgate") || strings.Contains(s, "are both config instances") || strings.Contains(s, "PROBLEM  instance host-config") {
		t.Fatalf("one:\n%s", s)
	}
	f.write("etc/second.toml", string(b), 0o600)
	add(`"host-config", "second"`)
	if s := f.out.String(); !strings.Contains(s, "host-config and second are both config instances") {
		t.Fatalf("two:\n%s", s)
	}
}

// TestDrift: doctor notes a drift timer that does not match [commands]
// drift, the last drift result with its age, and a last run older than
// three timer periods (DESIGN.md section 25). None is a problem.
func TestDrift(t *testing.T) {
	f := newFix(t)
	timer := "pullgate-drift@" + name + ".timer"
	f.enabled[timer] = "enabled"
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), timer+" is enabled, but [commands] drift is not set") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	delete(f.enabled, timer)
	p := filepath.Join(f.base, "etc", name+".toml")
	b, _ := os.ReadFile(p)
	f.write("etc/"+name+".toml", strings.Replace(string(b), "[commands]\n", "[commands]\ndrift = ["+fmt.Sprintf("%q", filepath.Join(f.base, "bin/apply.sh"))+"]\n", 1), 0o600)
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "[commands] drift is set, but "+timer+" is not enabled") || !strings.Contains(f.out.String(), "drift: not checked yet") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	// No answer from systemctl (a timeout): the state is not known, so no
	// note about the timer.
	f.enabled[timer] = "no answer"
	if n := f.run(); n != 0 || strings.Contains(f.out.String(), "is not enabled") {
		t.Fatalf("no answer must give no timer note: %d problems:\n%s", n, f.out.String())
	}
	f.enabled[timer] = "enabled"
	now := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	f.o.Now = func() time.Time { return now }
	sd := state.Dir{Path: filepath.Join(f.o.StateDir, name)}
	if err := sd.SaveDrift(&state.Drift{RunAt: now.Add(-30 * time.Minute), Result: state.DriftNone, Applied: strings.Repeat("a", 40)}); err != nil {
		t.Fatal(err)
	}
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "drift: none (checked 2026-11-28 09:30 UTC on aaaaaaaaaaaa), 30m0s ago") || strings.Contains(f.out.String(), "is not enabled") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	now = now.Add(4 * time.Hour)
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "more than three timer periods") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
}

// TestBoot: with [commands] reboot, pullgate-boot@NAME.service must be
// enabled (a problem), a note for mode auto, and a note for an enabled
// unit with no reboot (DESIGN.md section 10).
func TestBoot(t *testing.T) {
	f := newFix(t)
	unit := "pullgate-boot@" + name + ".service"
	if n := f.run(); n != 0 || strings.Contains(f.out.String(), unit) {
		t.Fatalf("no reboot, no unit: %d problems:\n%s", n, f.out.String())
	}
	f.enabled[unit] = "enabled"
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), unit+" is enabled, but [commands] reboot is not set, so it only ends") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	delete(f.enabled, unit)
	p := filepath.Join(f.base, "etc", name+".toml")
	b, _ := os.ReadFile(p)
	withReboot := strings.Replace(string(b), "[commands]\n", "[commands]\nreboot = ["+fmt.Sprintf("%q", filepath.Join(f.base, "bin/apply.sh"))+"]\n", 1)
	f.write("etc/"+name+".toml", withReboot, 0o600)
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "PROBLEM") || !strings.Contains(f.out.String(), "[commands] reboot is set, but "+unit+" is not enabled") || !strings.Contains(f.out.String(), "Fix: systemctl enable "+unit) {
		t.Fatalf("want one problem: %d problems:\n%s", n, f.out.String())
	}
	// Enabled only until the next boot is not enough.
	f.enabled[unit] = "enabled-runtime"
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "is not enabled") {
		t.Fatalf("enabled-runtime: %d problems:\n%s", n, f.out.String())
	}
	f.enabled[unit] = "enabled"
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), unit+" is enabled") || strings.Contains(f.out.String(), "a push can reboot") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	f.write("etc/"+name+".toml", "mode = \"auto\"\n"+withReboot, 0o600)
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "a push can reboot the host") {
		t.Fatalf("auto with reboot: %d problems:\n%s", n, f.out.String())
	}
}

// TestUpdatesGH: doctor says which gh /update gives install.sh, by the
// rule of install.sh (DESIGN.md sections 15 and 18).
func TestUpdatesGH(t *testing.T) {
	f := newFix(t)
	line := func() string {
		for _, l := range strings.Split(f.out.String(), "\n") {
			if strings.Contains(l, " updates gh: ") {
				return l
			}
		}
		return ""
	}
	// No gh on the host: the pinned gh.
	if n := f.run(); n != 0 || !strings.HasPrefix(line(), "ok       updates gh: /update checks each release with the pinned gh of install.sh") {
		t.Fatalf("no gh: %d problems, line %q\n%s", n, line(), f.out.String())
	}
	// A good gh of the host.
	f.write("host-gh", "#!/bin/sh\necho 'gh version 2.106.1 (2026-12-04)'\n", 0o755)
	if n := f.run(); n != 0 || line() != "ok       updates gh: /update checks each release with the host's gh "+updatesHostGH {
		t.Fatalf("a good gh: %d problems, line %q", n, line())
	}
	// Too old: a note, the pinned gh.
	f.write("host-gh", "#!/bin/sh\necho 'gh version 2.45.0 (2024-01-01)'\n", 0o755)
	if n := f.run(); n != 0 || !strings.Contains(line(), "the pinned gh of install.sh, downloaded on the next check and then kept, because the host's gh cannot be used") {
		t.Fatalf("an old gh: %d problems, line %q", n, line())
	}
	// With a kept copy of the pinned gh: no download.
	kept := ghkeeptest.Keep(t, verifierRule, "#!/bin/sh\necho 'gh version 2.102.0 (2026-09-30)'\n")
	if n := f.run(); n != 0 || !strings.Contains(line(), "the pinned gh that install.sh keeps at "+kept+" (no download), because the host's gh cannot be used") {
		t.Fatalf("a kept gh: %d problems, line %q", n, line())
	}
	if err := os.RemoveAll(verifierRule.Dir); err != nil {
		t.Fatal(err)
	}
	// Others can change it: a problem, as install.sh stops.
	f.write("host-gh", "#!/bin/sh\necho 'gh version 2.106.1 (2026-12-04)'\n", 0o755)
	if err := os.Chmod(updatesHostGH, 0o777); err != nil {
		t.Fatal(err)
	}
	if n := f.run(); n != 1 || !strings.Contains(line(), "PROBLEM  updates gh: /update stops, because install.sh refuses the host's gh") {
		t.Fatalf("a gh others can change: %d problems, line %q", n, line())
	}
	// A parent folder that others can change, a link, and a folder: a
	// problem too.
	hostGH := updatesHostGH
	if err := os.Mkdir(filepath.Join(f.base, "hg"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.write("hg/gh", "#!/bin/sh\necho 'gh version 2.106.1 (2026-12-04)'\n", 0o755)
	if err := os.Chmod(filepath.Join(f.base, "hg"), 0o777); err != nil {
		t.Fatal(err)
	}
	updatesHostGH = filepath.Join(f.base, "hg", "gh")
	if n := f.run(); n != 1 || !strings.Contains(line(), "PROBLEM  updates gh: /update stops") {
		t.Fatalf("a folder others can change: %d problems, line %q", n, line())
	}
	updatesHostGH = hostGH
	for name, make := range map[string]func() error{
		"a link":   func() error { return os.Symlink("/bin/sh", updatesHostGH) },
		"a folder": func() error { return os.Mkdir(updatesHostGH, 0o755) },
	} {
		if err := os.RemoveAll(updatesHostGH); err != nil {
			t.Fatal(err)
		}
		if err := make(); err != nil {
			t.Fatal(err)
		}
		if n := f.run(); n != 1 || !strings.Contains(line(), "PROBLEM  updates gh: /update stops, because install.sh refuses the host's gh") {
			t.Fatalf("%s: %d problems, line %q", name, n, line())
		}
	}
	if err := os.RemoveAll(updatesHostGH); err != nil {
		t.Fatal(err)
	}
	// [updates] gh wins.
	b, err := os.ReadFile(f.o.Listener)
	if err != nil {
		t.Fatal(err)
	}
	f.write("gh", "#!/bin/sh\necho 'gh version 2.100.0 (2026-01-01)'\n", 0o755)
	gh := filepath.Join(f.base, "gh")
	f.write("etc/listener.toml", strings.Replace(string(b), "[updates]\n", "[updates]\ngh = \""+gh+"\"\n", 1), 0o600)
	if n := f.run(); n != 0 || line() != "ok       updates gh: /update checks each release with [updates] gh "+gh {
		t.Fatalf("[updates] gh: %d problems, line %q\n%s", n, line(), f.out.String())
	}
	f.write("gh", "#!/bin/sh\necho 'gh version 2.0.0 (2020-01-01)'\n", 0o755)
	if n := f.run(); n != 1 || !strings.Contains(line(), "PROBLEM  updates gh: /update checks each release with [updates] gh "+gh+", but it cannot use it") {
		t.Fatalf("an old [updates] gh: %d problems, line %q", n, line())
	}
}

// TestOldListenerKeysPrintTheNewForm: the old keys of listener.toml
// keep working, and doctor prints the [[channel]] and [[approver]] that
// replace them, with the date (DESIGN.md section 30). The printed form
// works as it is.
func TestOldListenerKeysPrintTheNewForm(t *testing.T) {
	f := newFix(t)
	if n := f.run(); n != 0 {
		t.Fatalf("the old keys keep working: %d problems:\n%s", n, f.out.String())
	}
	out := f.out.String()
	for _, w := range []string{"old form of [[channel]] and [[approver]]", config.LegacyUntil, `plugin = "code6x.pullgate/channel-telegram"`, `id = "42"`, "update = true", "chat_id = 42"} {
		if !strings.Contains(out, w) {
			t.Fatalf("no %q:\n%s", w, out)
		}
	}
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if s, ok := strings.CutPrefix(l, "note     listener config:   "); ok {
			lines = append(lines, s)
		}
	}
	b, err := os.ReadFile(f.o.Listener)
	if err != nil {
		t.Fatal(err)
	}
	var keep []string
	for _, l := range strings.Split(string(b), "\n") {
		if k, _, _ := strings.Cut(l, " ="); k == "owner_id" || k == "chat_id" || k == "api_url" || k == "token_file" {
			continue
		}
		keep = append(keep, l)
	}
	f.write("etc/listener.toml", strings.Join(keep, "\n")+"\n"+strings.Join(lines, "\n")+"\n", 0o600)
	f.o.Telegram = false
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	n := f.run()
	if strings.Contains(f.out.String(), "old form") || strings.Contains(f.out.String(), "listener config is not valid") || !strings.Contains(f.out.String(), "approvals: level chat, on the channels telegram") {
		t.Fatalf("the printed form must be valid (%d problems):\n%s", n, f.out.String())
	}
}

// TestInstanceThatNobodyCanApprove: an instance whose approvers name no
// [[approver]] is a problem, as root refuses to run it.
func TestInstanceThatNobodyCanApprove(t *testing.T) {
	f := newFix(t)
	b, err := os.ReadFile(filepath.Join(f.base, "etc", name+".toml"))
	if err != nil {
		t.Fatal(err)
	}
	f.write("etc/"+name+".toml", "approvers = [\"nobody\"]\n"+string(b), 0o600)
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "\"nobody\" is not the name of an [[approver]]") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
}

// TestDoctorShowsThePasskeys: doctor shows [signing] and the fingerprint
// of each enrolled passkey; an instance at the level signed is fine.
func TestDoctorShowsThePasskeys(t *testing.T) {
	f := newFix(t)
	k := passkeytest.NewKey(t, passkey.AlgES256)
	c := k.Credential()
	pub, err := c.PublicKeyText()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(f.o.Listener)
	if err != nil {
		t.Fatal(err)
	}
	f.write("etc/listener.toml", string(b)+"\n[signing]\nrp_id = \"example.com\"\norigin = \"https://approve.example.com\"\npage = \"https://approve.example.com/sign.html\"\n"+
		"\n[[passkey]]\napprover = \"owner\"\nchannel = \"telegram\"\ncredential_id = \""+passkey.B64(c.ID)+"\"\nalg = \"ES256\"\npublic_key = \""+pub+"\"\n", 0o600)
	if n := f.run(); n != 0 {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	out := f.out.String()
	for _, w := range []string{"signing page https://approve.example.com/sign.html", "owner on telegram: ES256 " + c.Fingerprint()} {
		if !strings.Contains(out, w) {
			t.Fatalf("no %q:\n%s", w, out)
		}
	}
}

// TestDoctorChecksEveryChannel: a channel after the first needs its
// user and its own unit, enabled and active (DESIGN.md section 30).
func TestDoctorChecksEveryChannel(t *testing.T) {
	f := newFix(t)
	f.o.LookupUser = func(n string) error {
		if n == "pullgate-tg2" {
			return nil
		}
		return errors.New("unknown user")
	}
	b, err := os.ReadFile(f.o.Listener)
	if err != nil {
		t.Fatal(err)
	}
	var keep []string
	for _, l := range strings.Split(string(b), "\n") {
		if k, _, _ := strings.Cut(l, " ="); k == "owner_id" || k == "chat_id" || k == "api_url" || k == "token_file" {
			continue
		}
		keep = append(keep, l)
	}
	with := func(name string) string {
		return strings.Join(keep, "\n") + fmt.Sprintf(`
[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
secret_file = %q
settings = { chat_id = 42 }

[[channel]]
name = %q
plugin = "code6x.pullgate/channel-telegram"
settings = { chat_id = 77 }

[[approver]]
name = "owner"
channel = "telegram"
id = "42"
update = true
`, filepath.Join(f.base, "etc/bot-token"), name)
	}
	f.o.Telegram = false
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	f.write("etc/channel-tg2.secret", token+"\n", 0o600)
	f.write("etc/channel-tg3.secret", token+"\n", 0o600)
	f.write("etc/listener.toml", with("tg2"), 0o600)
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "PROBLEM  unit pullgate-channel@tg2.service") {
		t.Fatalf("a disabled channel unit must be a problem:\n%s", f.out.String())
	}
	f.enabled["pullgate-channel@tg2.service"] = "enabled"
	f.out.Reset()
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "the channel tg2 runs as pullgate-tg2") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	f.write("etc/listener.toml", with("tg3"), 0o600)
	f.out.Reset()
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "useradd --system --no-create-home pullgate-tg3") {
		t.Fatalf("a missing channel user must be a problem:\n%s", f.out.String())
	}
}

// TestTelegramPrivateChats: with private_chats = true, --telegram checks
// the private chat of each approver of the channel (code6x/pullgate#164).
func TestTelegramPrivateChats(t *testing.T) {
	f := newFix(t)
	b, err := os.ReadFile(f.o.Listener)
	if err != nil {
		t.Fatal(err)
	}
	var keep []string
	for _, l := range strings.Split(string(b), "\n") {
		if k, _, _ := strings.Cut(l, " ="); k == "owner_id" || k == "chat_id" || k == "api_url" || k == "token_file" {
			continue
		}
		keep = append(keep, l)
	}
	f.write("etc/listener.toml", strings.Join(keep, "\n")+fmt.Sprintf(`
[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
secret_file = %q
settings = { private_chats = true, api_url = %q }

[[approver]]
name = "owner"
channel = "telegram"
id = "42"
update = true

[[approver]]
name = "second-admin"
channel = "telegram"
id = "123456789"
`, filepath.Join(f.base, "etc/bot-token"), f.tg.URL), 0o600)
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	f.o.Telegram = true
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "the bot can reach the private chat of the approver owner") || !strings.Contains(f.out.String(), "the bot can reach the private chat of the approver second-admin") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	f.out.Reset()
	f.tg.NoChat = true
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "getChat failed for the private chat of the approver second-admin") {
		t.Fatalf("a chat the bot cannot reach is a problem:\n%s", f.out.String())
	}
}

// TestTelegramEveryChannel: --telegram checks the bot and the chat of
// every Telegram channel. Two channels with one bot is a problem, and a
// group is a note (code6x/pullgate#164).
func TestTelegramEveryChannel(t *testing.T) {
	f := newFix(t)
	f.o.LookupUser = func(string) error { return nil }
	f.enabled["pullgate-channel@backup.service"] = "enabled"
	b, err := os.ReadFile(f.o.Listener)
	if err != nil {
		t.Fatal(err)
	}
	var keep []string
	for _, l := range strings.Split(string(b), "\n") {
		if k, _, _ := strings.Cut(l, " ="); k == "owner_id" || k == "chat_id" || k == "api_url" || k == "token_file" {
			continue
		}
		keep = append(keep, l)
	}
	second := faketg.New(t, token)
	second.BotID = 2
	with := func(api string) string {
		return strings.Join(keep, "\n") + fmt.Sprintf(`
[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
secret_file = %q
settings = { chat_id = -100123, api_url = %q }

[[channel]]
name = "backup"
plugin = "code6x.pullgate/channel-telegram"
settings = { chat_id = 77, api_url = %q }

[[approver]]
name = "owner"
channel = "telegram"
id = "42"
update = true

[[approver]]
name = "owner"
channel = "backup"
id = "42"
`, filepath.Join(f.base, "etc/bot-token"), f.tg.URL, api)
	}
	f.write("etc/channel-backup.secret", token+"\n", 0o600)
	f.o.Telegram = true
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	f.tg.ChatTypes = map[int64]string{-100123: "supergroup"}

	// One bot for both channels: a problem.
	f.write("etc/listener.toml", with(f.tg.URL), 0o600)
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "the channels telegram and backup use the same bot") {
		t.Fatalf("one bot for two channels must be a problem:\n%s", f.out.String())
	}
	if strings.Contains(f.out.String(), token) {
		t.Fatal("the token must never be printed")
	}

	// A bot of its own: its chat is checked; the group gets a note.
	f.write("etc/listener.toml", with(second.URL), 0o600)
	f.out.Reset()
	n := f.run()
	out := f.out.String()
	if n != 0 || !strings.Contains(out, "the bot can reach the chat of the channel backup (private)") {
		t.Fatalf("%d problems:\n%s", n, out)
	}
	if !strings.Contains(out, "the chat of the channel telegram is a supergroup") || strings.Contains(out, "the chat of the channel backup is a") {
		t.Fatalf("a group gets a note, a private chat none:\n%s", out)
	}

	// The second channel's chat cannot be reached: a problem.
	second.NoChat = true
	f.out.Reset()
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "getChat failed for chat_id of the channel backup") {
		t.Fatalf("a chat the second bot cannot reach is a problem:\n%s", f.out.String())
	}

	// Its token file is open to others: a problem, with the fix.
	second.NoChat = false
	if err := os.Chmod(filepath.Join(f.base, "etc/channel-backup.secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.out.Reset()
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "pullgate-channel@backup.service reads it as a systemd credential") {
		t.Fatalf("a token file open to others must be a problem:\n%s", f.out.String())
	}

	// Without --telegram: the file is still checked, Telegram is not.
	f.o.Telegram = false
	f.out.Reset()
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "pullgate-channel@backup.service reads it as a systemd credential") {
		t.Fatalf("the token file is checked also without --telegram:\n%s", f.out.String())
	}

	// A secret_file of a channel whose user does not exist: a problem.
	f.o.Telegram = true
	f.write("etc/listener.toml", strings.Replace(with(second.URL), "name = \"backup\"\nplugin = \"code6x.pullgate/channel-telegram\"\n", "name = \"backup\"\nplugin = \"code6x.pullgate/channel-telegram\"\nsecret_file = \"/nonexistent/backup-token\"\n", 1), 0o600)
	f.out.Reset()
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "useradd --system --no-create-home pullgate-backup") {
		t.Fatalf("a missing channel user must be a problem:\n%s", f.out.String())
	}

	// The first bot is not known: the second channel is still checked.
	if err := os.Chmod(filepath.Join(f.base, "etc/channel-backup.secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.write("etc/listener.toml", with(second.URL), 0o600)
	if err := os.Chmod(filepath.Join(f.base, "etc/bot-token"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.out.Reset()
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "the bot can reach the chat of the channel backup") || !strings.Contains(f.out.String(), "not compared with it") {
		t.Fatalf("the other channels are checked when the first fails:\n%s", f.out.String())
	}
}

// TestNotInInstances: doctor says where the messages of an instance go that
// listener.toml does not list. One that asks can never apply: a problem when
// doctor is asked about it.
func TestNotInInstances(t *testing.T) {
	const journal = "does not list the instance other, so no channel serves it. Its messages go to the journal"
	for _, c := range []struct {
		name, top     string
		named, broken bool
		problems      int
		want          string
	}{
		{"auto", "mode = \"auto\"\n", false, false, 0, "It is in auto mode, so it works without a channel"},
		{"auto, named", "mode = \"auto\"\n", true, false, 0, "It is in auto mode, so it works without a channel"},
		{"off", "mode = \"off\"\n", false, false, 0, "It is off"},
		{"ask", "", false, false, 0, "nobody can approve, so it applies nothing. If it should run: add it to instances"},
		{"ask, named", "", true, false, 1, "nobody can approve, so it applies nothing. Fix: add it to instances"},
		{"broken", "", false, true, 1, "Its config is not valid: pullgate doctor other says why"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFix(t)
			b, err := os.ReadFile(filepath.Join(f.base, "etc", name+".toml"))
			if err != nil {
				t.Fatal(err)
			}
			if c.broken {
				b = []byte("mode")
			}
			f.write("etc/other.toml", c.top+string(b), 0o600)
			f.enabled["pullgate-run@other.timer"] = "enabled"
			if c.named {
				f.o.Name = "other"
			}
			n := f.run()
			out := f.out.String()
			if n != c.problems || !strings.Contains(out, journal) || !strings.Contains(out, c.want) {
				t.Errorf("%d problems, want %d and %q:\n%s", n, c.problems, c.want, out)
			}
			if strings.Contains(out, "instance other: approvals") {
				t.Errorf("doctor names channels for it:\n%s", out)
			}
			// It applies as root, so the last line says that it was not checked.
			end := "Not checked: other, in auto mode and not in " + f.o.Listener + ". To check them: pullgate doctor other.\n"
			if skipped := strings.HasSuffix(out, end); skipped != (c.name == "auto") {
				t.Errorf("the last line says that other was not checked: %v\n%s", skipped, out)
			}
		})
	}
	f := newFix(t)
	if f.run(); strings.Contains(f.out.String(), "no channel serves it") {
		t.Errorf("every instance is in the list:\n%s", f.out.String())
	}
}

// TestNoBot: a host with no listener.toml has no bot, and doctor finds no
// problem there. When something of a bot is left, or an instance needs the
// file, the missing file is a problem, also when no name is given.
func TestNoBot(t *testing.T) {
	const auto, note = "mode = \"auto\"\n", "so this host has no bot"
	set := func(t *testing.T, top string) *fix {
		f := newFix(t)
		b, err := os.ReadFile(filepath.Join(f.base, "etc", name+".toml"))
		if err != nil {
			t.Fatal(err)
		}
		f.write("etc/"+name+".toml", top+string(b), 0o600)
		for _, p := range []string{"etc/listener.toml", "etc/bot-token", "units/pullgate-listen.service"} {
			if err := os.Remove(filepath.Join(f.base, p)); err != nil {
				t.Fatal(err)
			}
		}
		delete(f.enabled, "pullgate-listen.service")
		f.active = "inactive"
		return f
	}
	t.Run("good", func(t *testing.T) {
		f := set(t, auto)
		// An old systemctl has no answer for a unit that is not there.
		f.enabled["pullgate-listen.service"], f.loadState = "no answer", "LoadState=not-found"
		for _, names := range [][]string{nil, {name}} {
			f.o.Names = names
			n := f.run()
			out := f.out.String()
			if strings.Contains(out, "To use it: systemctl enable") {
				t.Errorf("names %v: doctor advises a unit that needs a bot:\n%s", names, out)
			}
			if n != 0 || !strings.Contains(out, note) || !strings.Contains(out, "All checks passed") {
				t.Errorf("names %v: %d problems:\n%s", names, n, out)
			}
			if !strings.Contains(out, name+".toml is valid") {
				t.Errorf("names %v: the instance was not checked:\n%s", names, out)
			}
		}
	})
	t.Run("a plugin of the catalog does not run", func(t *testing.T) {
		f := set(t, auto)
		ran := filepath.Join(f.base, "plugin-ran")
		body := "#!/bin/sh\necho x > '" + ran + "'\necho '{\"id\":\"example.tools/doctor-one\",\"version\":\"1.0.0\",\"contract\":\"doctortest\",\"contract_version\":1,\"operations\":[\"describe\",\"send\"]}'\n"
		f.write("etc/doctor-one", body, 0o755)
		me, err := user.Current()
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(body))
		f.write("etc/"+plugin.File, "[[plugin]]\nid = \"example.tools/doctor-one\"\ntype = \"doctortest\"\npath = \""+filepath.Join(f.base, "etc", "doctor-one")+"\"\nversion = \"1.0.0\"\nuser = \""+me.Username+"\"\nsha256 = \""+hex.EncodeToString(sum[:])+"\"\n", 0o644)
		n := f.run()
		if out := f.out.String(); n != 0 || !strings.Contains(out, "plugin example.tools/doctor-one: not run") {
			t.Errorf("%d problems:\n%s", n, out)
		}
		if _, err := os.Lstat(ran); err == nil {
			t.Error("the plugin ran, but doctor does not know which users it may not run as")
		}
	})
	for _, c := range []struct {
		name, top string
		change    func(f *fix)
		want      string
	}{
		{"ask", "", nil, `needs it for mode = "ask"`},
		{"approvers", auto + "approvers = [\"owner\"]\n", nil, "needs it for approvers"},
		{"another instance asks", auto, func(f *fix) {
			b, _ := os.ReadFile(filepath.Join(f.base, "etc", name+".toml"))
			f.write("etc/other.toml", strings.TrimPrefix(string(b), auto), 0o600)
		}, "the instance other needs it"},
		{"the token is there", auto, func(f *fix) { f.write("etc/bot-token", token+"\n", 0o600) }, "bot-token is there"},
		{"the token is there, and the instance is broken", auto, func(f *fix) {
			f.write("etc/bot-token", token+"\n", 0o600)
			f.write("etc/"+name+".toml", "mode", 0o600)
		}, "bot-token is there"},
		{"the listener runs", auto, func(f *fix) { f.active = "active" }, "is not off"},
		{"the listener starts", auto, func(f *fix) { f.active = "activating" }, "is not off"},
		{"the listener is enabled", auto, func(f *fix) { f.enabled["pullgate-listen.service"] = "enabled" }, "is not off"},
		{"the listener is enabled until the next boot", auto, func(f *fix) { f.enabled["pullgate-listen.service"] = "enabled-runtime" }, "is not off"},
		{"systemctl gives no answer", auto, func(f *fix) {
			f.enabled["pullgate-listen.service"] = "no answer"
			f.loadState = "LoadState=loaded"
		}, "is not off"},
		{"the state of the listener is left", auto, func(f *fix) { _ = os.Mkdir(f.o.StateDir+"-listener", 0o700) }, "-listener is there"},
		{"no instance", auto, func(f *fix) { _ = os.Remove(filepath.Join(f.base, "etc", name+".toml")) }, "pullgate is not set up here"},
		{"a wrong --config", auto, func(f *fix) { f.o.Listener += ".typo" }, "with --config"},
		{"a broken file", auto, func(f *fix) { f.write("etc/listener.toml", "owner_id", 0o600) }, "correct the TOML"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := set(t, c.top)
			if c.change != nil {
				c.change(f)
			}
			n := f.run()
			out := f.out.String()
			if n == 0 || strings.Contains(out, note) || !strings.Contains(out, c.want) {
				t.Errorf("%d problems, want %q and not %q:\n%s", n, c.want, note, out)
			}
			if strings.Contains(out, token) {
				t.Error("the token is in the output")
			}
		})
	}
}
