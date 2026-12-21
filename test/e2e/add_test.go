//go:build e2e

package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/code6x/pullgate/internal/add"
	"github.com/code6x/pullgate/internal/bootstrap"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gate"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/recipe/recipetest"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/telegram/faketg"
	"github.com/code6x/pullgate/internal/testgit"
)

const addManifest = `format = 1
version = "1.2.3"

[[instance]]
name = "example"
config = "example.toml.in"
requires = ["sh"]
setup = ["setup.sh"]
`

const addTemplate = `host = "@HOST@"

[repo]
url = "@REPO_URL@"
branch = "@BRANCH@"

[commands]
apply = ["@RECIPE_DIR@/apply.sh"]
`

// rootFakes are the root actions of bootstrap: users, systemctl, doctor
// and the probe of the git host. pullgate add runs only as root, so the
// test runs its code in the test, with these fakes, against the real
// listener binary, a fake Telegram, and the fake release server and gh.
// test/units/full-loop.sh runs the same add as root under the real units.
type rootFakes struct {
	mu      sync.Mutex
	users   map[string]bool
	enabled []string
	doctors [][]string
	probes  []string
}

// TestAddWithATap runs /add as a host runs it (DESIGN.md section 34): a
// request of root, the recipe checked with the fake gh before the
// question, the question in the fake Telegram with the recipe, its
// SHA-256, the verifier result and the deploy key line, a tap through the
// real listener, and the new instance enabled and checked by doctor.
// Then the opt-in: /add with fields from the chat is refused while it is
// off, and asked with the Telegram line when it is on.
func TestAddWithATap(t *testing.T) {
	syscall.Umask(0o077)
	testgit.NeedGit(t)
	keygen := "/usr/bin/ssh-keygen"
	if _, err := os.Stat(keygen); err != nil {
		t.Skip("no /usr/bin/ssh-keygen")
	}
	base := testgit.PrivateDir(t)
	bin := filepath.Join(base, "pullgate")
	build := exec.Command("go", "build", "-o", bin, "github.com/code6x/pullgate/cmd/pullgate")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	g, err := user.LookupGroupId(strconv.Itoa(os.Getgid()))
	if err != nil {
		t.Fatal(err)
	}
	etc, state, spoolDir, lib, units := filepath.Join(base, "etc"), filepath.Join(base, "state"), filepath.Join(base, "spool"), filepath.Join(base, "lib"), filepath.Join(base, "units")
	for _, d := range []string{etc, state, spoolDir, lib, units, filepath.Join(etc, add.DirName)} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	rel := recipetest.New(t)
	tarball := recipetest.Tarball(t, map[string]string{
		recipe.ManifestName: addManifest,
		"example.toml.in":   addTemplate,
		"apply.sh":          "#!/bin/sh\necho applied\n",
		"setup.sh":          "#!/bin/sh\necho set up\n",
	}, "apply.sh", "setup.sh")
	recipeURL := rel.Publish("1.2.3", "example_1.2.3_recipe.tar.gz", tarball)
	s256 := sha256.Sum256(tarball)
	sum := hex.EncodeToString(s256[:])

	tg := faketg.New(t, token)
	listenerToml := filepath.Join(etc, "listener.toml")
	listenerText := fmt.Sprintf(`token_file = %q
owner_id = %d
chat_id = %d
instances = ["config-repo"]
spool_dir = %q
state_file = %q
api_url = %q

[updates]
listener_user = %q
`, filepath.Join(etc, "bot-token"), owner, chat, spoolDir, filepath.Join(base, "listener.json"), tg.URL, u.Username)
	write(t, filepath.Join(etc, "bot-token"), token+"\n", 0o600)
	write(t, listenerToml, listenerText+"\n[add]\ntest_server = true\n", 0o640)

	fakes := &rootFakes{users: map[string]bool{u.Username: true}}
	o, err := bootstrap.Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	var bout strings.Builder
	o.EtcDir, o.Out, o.Err, o.ListenerGroup, o.Host = etc, &bout, &bout, g.Name, "example-host"
	o.Fetcher.Dir, o.Fetcher.UID, o.Fetcher.GH = filepath.Join(lib, "recipes"), uint32(os.Geteuid()), rel.GH
	o.Fetcher.Look = func(n string) (string, error) {
		if n == "sh" {
			return "/bin/sh", nil
		}
		return "", errors.New("not found")
	}
	o.Probe = func(_ context.Context, url, branch, key, _ string) error {
		fakes.mu.Lock()
		defer fakes.mu.Unlock()
		// The git host has the key that the question showed.
		if strings.HasPrefix(url, "git@") {
			if _, err := os.Stat(key + ".pub"); err != nil {
				return fmt.Errorf("no key %s: %w", key, err)
			}
		}
		fakes.probes = append(fakes.probes, url+" "+branch)
		return nil
	}
	o.Setup = &bootstrap.Setup{
		StateDir: state, SpoolDir: spoolDir, UnitDir: units, UID: uint32(os.Geteuid()),
		Units:        map[string]string{"pullgate-run@.timer": "timer\n"},
		Enable:       []string{"pullgate-run@NAME.timer"},
		ListenerUser: u.Username,
		UserExists: func(n string) bool {
			fakes.mu.Lock()
			defer fakes.mu.Unlock()
			return fakes.users[n]
		},
		AddUser: func(_ context.Context, n string) error {
			fakes.mu.Lock()
			defer fakes.mu.Unlock()
			fakes.users[n] = true
			return nil
		},
		Systemctl: func(_ context.Context, args ...string) (string, error) {
			fakes.mu.Lock()
			defer fakes.mu.Unlock()
			if len(args) > 0 && args[0] == "enable" {
				fakes.enabled = append(fakes.enabled, args[1:]...)
			}
			return "", nil
		},
		Doctor: func(_ context.Context, before bool, names []string) int {
			fakes.mu.Lock()
			defer fakes.mu.Unlock()
			if !before {
				fakes.doctors = append(fakes.doctors, slices.Clone(names))
			}
			return 0
		},
	}
	euid := uint32(os.Geteuid())
	owners, err := gate.ResolveOwners(u.Username)
	if err != nil {
		t.Fatal(err)
	}
	reload := func() (*config.Listener, string) {
		lc, err := config.LoadListenerForUpdate(listenerToml, euid)
		if err != nil {
			t.Errorf("listener.toml: %v", err)
			return nil, config.LevelSigned
		}
		return lc, config.LevelChat
	}
	cfg, _ := reload()
	adder := &add.Adder{
		Cfg: cfg, Reload: reload, Level: config.LevelChat, StateBase: state, SpoolBase: spoolDir, ConfigDir: etc, UID: euid,
		Host: "example-host", Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Bootstrap: o, SSHKeygen: keygen,
		Channels: []add.Channel{{Name: cfg.Channels[0].Name, Spool: spool.Dirs{Base: spoolDir, Name: spool.AddName}, Owners: owners}},
	}
	// pullgate-add.service: one start, as the path unit or the timer starts it.
	runAdd := func(want add.Result) {
		t.Helper()
		res, err := adder.Run(context.Background())
		if err != nil || res != want {
			t.Fatalf("pullgate add: %q %v, want %q\n%s", res, err, want, bout.String())
		}
	}
	// The first start makes the spool of /add, before the listener.
	runAdd(add.ResNothing)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listen := exec.CommandContext(ctx, bin, "listen", "--config", listenerToml, "--trust-own-config")
	var logs strings.Builder
	listen.Stdout, listen.Stderr = &logs, &logs
	listen.Cancel = func() error { return listen.Process.Signal(syscall.SIGTERM) }
	if err := listen.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			cancel()
			_ = listen.Wait()
		}
	}
	defer stop()

	questions := func() []faketg.Sent {
		var qs []faketg.Sent
		for _, m := range tg.Messages() {
			if m.Method == "sendMessage" && len(m.Buttons) == 2 {
				qs = append(qs, m)
			}
		}
		return qs
	}
	sent := func(part string) bool {
		for _, m := range tg.Messages() {
			if strings.Contains(m.Text, part) {
				return true
			}
		}
		return false
	}
	inboxFull := func() bool {
		es, _ := os.ReadDir(filepath.Join(spoolDir, spool.AddName, "inbox"))
		for _, e := range es {
			if !strings.HasPrefix(e.Name(), ".") {
				return true
			}
		}
		return false
	}
	// tapApply taps Apply on question q as the owner, and pullgate add
	// adds the instance.
	tapApply := func(q faketg.Sent, name string) {
		t.Helper()
		// A tap from someone else does nothing.
		tg.Tap(owner+1, chat, q.ID, q.Buttons[0].CallbackData)
		tg.Tap(owner, chat, q.ID, q.Buttons[0].CallbackData)
		wait(t, "the approval of the add", inboxFull)
		runAdd(add.ResAdded)
		wait(t, "the report of the add", func() bool { return sent("✅ <b>" + name + "</b> is added") })
		fakes.mu.Lock()
		defer fakes.mu.Unlock()
		if !slices.Contains(fakes.enabled, "pullgate-run@"+name+".timer") {
			t.Fatalf("the units of %s are not enabled: %v", name, fakes.enabled)
		}
		if len(fakes.doctors) == 0 || !slices.Contains(fakes.doctors[len(fakes.doctors)-1], name) {
			t.Fatalf("doctor did not check %s: %v", name, fakes.doctors)
		}
		lc, err := config.LoadListenerForUpdate(listenerToml, euid)
		if err != nil || !slices.Contains(lc.Instances, name) {
			t.Fatalf("listener.toml does not list %s: %v", name, err)
		}
		if _, err := os.Stat(recipe.RecordPath(etc, name)); err != nil {
			t.Fatalf("no recipe record of %s: %v", name, err)
		}
	}

	// 1. A request of root: an ssh repo, so root makes the deploy key
	// before the question.
	req := filepath.Join(etc, add.DirName, "example-app.toml")
	write(t, req, fmt.Sprintf("name = \"example-app\"\nrecipe = %q\nsha256 = %q\nrecipe_instance = \"example\"\nrepo = \"git@github.com:example-org/example-app-config.git\"\n", recipeURL, sum), 0o600)
	runAdd(add.ResAsked)
	wait(t, "the add question", func() bool { return len(questions()) == 1 })
	q := questions()[0]
	pub, err := os.ReadFile(filepath.Join(etc, "example-app.key.pub"))
	if err != nil {
		t.Fatalf("no deploy key made for the question: %v", err)
	}
	for _, part := range []string{
		"⚠ add <b>example-app</b>: example-org/example-recipe v1.2.3 (its setup and apply run as root)",
		"SHA-256 <code>" + sum + "</code>",
		"verify-gh passed: repo <code>example-org/example-recipe</code>, signer workflow <code>.github/workflows/release.yml</code>, ref <code>refs/heads/main</code>",
		"<code>" + strings.TrimSpace(string(pub)) + "</code>",
		"read-only: do not tick Allow write access",
		"https://github.com/example-org/example-app-config/settings/keys/new",
		req,
	} {
		if !strings.Contains(q.Text, part) {
			t.Fatalf("the question has no %q:\n%s", part, q.Text)
		}
	}
	if strings.Contains(q.Text, add.TelegramLine) || strings.Contains(q.Text, "PRIVATE KEY") {
		t.Fatalf("the question of a file shows the Telegram line or a private key:\n%s", q.Text)
	}
	if strings.Contains(q.Buttons[0].CallbackData, sum[:10]) {
		t.Fatal("the button must carry a code")
	}
	tapApply(q, "example-app")
	if _, err := os.Stat(req + add.DoneSuffix); err != nil {
		t.Fatalf("the request is not marked done: %v", err)
	}
	if len(fakes.probes) != 1 || fakes.probes[0] != "git@github.com:example-org/example-app-config.git main" {
		t.Fatalf("the git host was not probed with the key: %v", fakes.probes)
	}

	// 2. /add with fields while the opt-in is off: the fixed line, and
	// root asks nothing.
	fields := fmt.Sprintf("/add\nname = \"example-chat\"\nrecipe = %q\nsha256 = %q\nrecipe_instance = \"example\"\nrepo = %q\n", recipeURL, sum, testgit.New(t).Bare)
	tg.Say(owner, chat, fields, false)
	wait(t, "the refusal", func() bool { return sent("<code>[add] telegram</code> is off") })
	if _, err := os.Lstat(filepath.Join(spoolDir, spool.AddName, "check", spool.AddRequestFile)); err == nil {
		t.Fatal("the listener wrote an add request with the opt-in off")
	}

	// 3. The opt-in on, in root's config: the listener reads it at its
	// start. /add with fields is asked with the Telegram line.
	stop()
	lt, err := os.ReadFile(listenerToml)
	if err != nil {
		t.Fatal(err)
	}
	// bootstrap --add wrote listener.toml again: append to what it wrote.
	text := strings.Replace(string(lt), "[add]\n", "[add]\ntelegram = true\ntelegram_allow = [{ repo = \"example-org/example-recipe\" }]\n", 1)
	if text == string(lt) {
		t.Fatalf("listener.toml lost its [add] table:\n%s", lt)
	}
	write(t, listenerToml, text, 0o640)
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	listen = exec.CommandContext(ctx, bin, "listen", "--config", listenerToml, "--trust-own-config")
	listen.Stdout, listen.Stderr = &logs, &logs
	listen.Cancel = func() error { return listen.Process.Signal(syscall.SIGTERM) }
	if err := listen.Start(); err != nil {
		t.Fatal(err)
	}
	stopped = false
	tg.Say(owner, chat, fields, false)
	wait(t, "the add request from the chat", func() bool {
		_, err := os.Lstat(filepath.Join(spoolDir, spool.AddName, "check", spool.AddRequestFile))
		return err == nil
	})
	runAdd(add.ResAsked)
	wait(t, "the add question from the chat", func() bool { return len(questions()) == 2 })
	q = questions()[1]
	if !strings.Contains(q.Text, add.TelegramLine+": the fields came from a message of <b>owner</b>") ||
		!strings.Contains(q.Text, "⚠ add <b>example-chat</b>: example-org/example-recipe v1.2.3") ||
		!strings.Contains(q.Text, "A local repo: no deploy key.") {
		t.Fatalf("the question from the chat:\n%s", q.Text)
	}
	tapApply(q, "example-chat")
	stop()
	if strings.Contains(logs.String(), "example-chat") || strings.Contains(logs.String(), sum) {
		t.Fatal("the listener must not log the text of a message")
	}
	if strings.Contains(logs.String(), token) {
		t.Fatal("the listener logged the token")
	}
}
