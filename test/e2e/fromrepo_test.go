//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/bootstrap"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/doctor"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/recipe/recipetest"
	"github.com/code6x/pullgate/internal/selfupdate"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/telegram/faketg"
	"github.com/code6x/pullgate/internal/testgit"
)

const repoDir = "hosts/example-host/pullgate"

// syncBuffer is an output that the test reads while bootstrap writes it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// fromRepoHost is a new host with the real doctor. Users, systemctl and
// the probe of the git host are fakes, because the test is not root.
type fromRepoHost struct {
	lockWait                  time.Duration // of bootstrap; 0 is its default
	t                         *testing.T
	base, etc, state, spool   string
	units, lib, user, group   string
	rel                       *recipetest.Release
	tg                        *faketg.Server
	remote                    *testgit.Remote
	files                     map[string]string // the folder, by name
	mu                        sync.Mutex
	users, enabled, probedKey map[string]bool
	calls                     []string // of systemctl, that change something
	bin                       string   // the installed program; "": none
	onProbe                   func()   // runs while the key of an instance is tried
}

func newFromRepoHost(t *testing.T) *fromRepoHost {
	t.Helper()
	syscall.Umask(0o077)
	testgit.NeedGit(t)
	if _, err := os.Stat("/usr/bin/ssh-keygen"); err != nil {
		t.Skip("no /usr/bin/ssh-keygen")
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	g, err := user.LookupGroupId(strconv.Itoa(os.Getgid()))
	if err != nil {
		t.Fatal(err)
	}
	// Not t.TempDir: the name of the test with its random digits looks like
	// a secret to the check of the folder.
	base, err := os.MkdirTemp("", "pullgate-host-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	remote := filepath.Join(base, "git")
	if err := os.Mkdir(remote, 0o700); err != nil {
		t.Fatal(err)
	}
	h := &fromRepoHost{t: t, base: base, etc: filepath.Join(base, "etc"), state: filepath.Join(base, "state"), spool: filepath.Join(base, "spool"),
		units: filepath.Join(base, "units"), lib: filepath.Join(base, "lib", "recipes"), user: u.Username, group: g.Name,
		rel: recipetest.New(t), tg: faketg.New(t, token), remote: testgit.NewAt(t, remote),
		users: map[string]bool{u.Username: true}, enabled: map[string]bool{}, probedKey: map[string]bool{}}
	for _, d := range []string{h.units, filepath.Join(base, "lib"), filepath.Join(base, "bin")} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The builtin channel-telegram is the binary in /usr/local/bin, which
	// a test host does not have.
	channelProgram := filepath.Join(base, "bin", "channel-telegram")
	describe := "#!/bin/sh\ncat >/dev/null\necho '" + `{"id":"code6x.pullgate/channel-telegram","version":"1.0.0","contract":"channel","contract_version":1,"operations":["describe","serve"],"can":["question","decision","command","notice"]}` + "'\n"
	write(t, channelProgram, describe, 0o755)
	write(t, filepath.Join(base, "bin", "apply.sh"), "#!/bin/sh\nexit 0\n", 0o755)
	tarball := h.recipe("1.2.3")
	h.files = map[string]string{
		"README.md": "# The config of pullgate on example-host\n",
		"plugins.toml": fmt.Sprintf("[[plugin]]\nid = \"code6x.pullgate/channel-telegram\"\ntype = \"channel\"\npath = %q\nversion = \"1.0.0\"\nsha256 = %q\nuser = %q\n",
			channelProgram, sum256(describe), u.Username),
		"listener.toml": fmt.Sprintf(`# The comments of the repo stay.
instances = ["config-repo", "example-app"]
spool_dir = %q
state_file = %q

[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
[channel.settings]
chat_id = %d
api_url = %q

[[approver]]
name = "owner"
channel = "telegram"
id = "%d"
update = true

[updates]
listener_user = %q
`, h.spool, filepath.Join(base, "listener.json"), owner, h.tg.URL, owner, u.Username),
		"config-repo.toml": fmt.Sprintf(`# An instance with its own script.
[repo]
url = %q
branch = "main"
dir = "app"

[commands]
apply = [%q]
check_user = %q

[watch]
paths = ["policy/**"]

[listener]
user = %q
`, h.remote.Bare, filepath.Join(base, "bin", "apply.sh"), u.Username, u.Username),
		"example-app.toml": fmt.Sprintf(`# An instance from a recipe.
[repo]
url = "git@github.com:example-org/example-app-config.git"
branch = "main"
deploy_key = %q
known_hosts = %q

[commands]
apply = [%q]
check_user = %q

[listener]
user = %q
`, filepath.Join(h.etc, "example-app.key"), filepath.Join(h.etc, "example-app.known_hosts"),
			filepath.Join(h.lib, recipetest.Owner, recipetest.Repo, "1.2.3", "apply.sh"), u.Username, u.Username),
		"example-app.recipe.toml": fmt.Sprintf("recipe = %q\nsha256 = %q\nrecipe_instance = \"example\"\n",
			h.rel.Publish("1.2.3", "example_1.2.3_recipe.tar.gz", tarball), sum256(string(tarball))),
	}
	h.commit("the config of example-host", nil)
	return h
}

// recipe is the recipe of example-app in a version. Its setup writes the name
// of the instance to the file setup-ran.
func (h *fromRepoHost) recipe(version string) []byte {
	return recipetest.Tarball(h.t, map[string]string{
		recipe.ManifestName: strings.Replace(addManifest, "1.2.3", version, 1),
		"example.toml.in":   addTemplate,
		"apply.sh":          "#!/bin/sh\necho applied\n",
		"setup.sh":          "#!/bin/sh\necho \"$PULLGATE_INSTANCE\" >>'" + filepath.Join(h.base, "setup-ran") + "'\n",
	}, "apply.sh", "setup.sh")
}

func sum256(s string) string {
	x := sha256.Sum256([]byte(s))
	return hex.EncodeToString(x[:])
}

// commit pushes the folder with some files changed, and returns the commit.
func (h *fromRepoHost) commit(subject string, change map[string]string) string {
	h.t.Helper()
	maps.Copy(h.files, change)
	files := map[string]string{"app/value": "1\n"}
	for n, b := range h.files {
		files[repoDir+"/"+n] = b
	}
	return h.remote.Commit(subject, files)
}

func (h *fromRepoHost) systemctl(_ context.Context, args ...string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch args[0] {
	case "is-enabled":
		if h.enabled[args[1]] {
			return "enabled", nil
		}
		return "disabled", errors.New("exit status 1")
	case "is-active":
		return "active", nil
	case "enable":
		for _, a := range args[1:] {
			h.enabled[a] = true
		}
	}
	h.calls = append(h.calls, strings.Join(args, " "))
	return "", nil
}

// run runs pullgate bootstrap --from-repo with more args. pair sends the
// code from that user.
func (h *fromRepoHost) run(pair int64, args ...string) (string, error) {
	h.t.Helper()
	o, err := bootstrap.Parse(append([]string{"--from-repo", h.remote.Bare, "--repo-dir", repoDir, "--token-stdin", "--api-url", h.tg.URL, "--gh", h.rel.GH, "--allow-test-server"}, args...))
	if err != nil {
		return "", err
	}
	out := &syncBuffer{}
	uid := uint32(os.Geteuid())
	o.EtcDir, o.Out, o.Err, o.ListenerGroup, o.Host, o.Version = h.etc, out, out, h.group, "example-host", "1.2.3"
	o.Stdin = strings.NewReader(token + "\n")
	o.SSHKeygen, o.PairTTL, o.PollSeconds = "/usr/bin/ssh-keygen", 30*time.Second, 1
	o.Fetcher.Dir, o.Fetcher.UID = h.lib, uid
	o.Fetcher.Look = func(n string) (string, error) {
		if n == "sh" {
			return "/bin/sh", nil
		}
		return "", errors.New("not found")
	}
	o.Probe = func(_ context.Context, url, _, key, kh string) error {
		if !strings.HasPrefix(url, "git@") {
			return nil
		}
		for _, p := range []string{key, key + ".pub", kh} {
			if _, err := os.Stat(p); err != nil {
				return err
			}
		}
		if h.onProbe != nil {
			h.onProbe()
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		h.probedKey[key] = true
		return nil
	}
	units := map[string]string{"pullgate-listen.service": "listen\n", "pullgate-run@.timer": "timer\n"}
	enable := []string{"pullgate-listen.service", "pullgate-run@NAME.timer"}
	o.Setup = &bootstrap.Setup{
		LockWait: h.lockWait,
		StateDir: h.state, SpoolDir: h.spool, UnitDir: h.units, UID: uid, Units: units, Enable: enable, ListenerUser: h.user,
		UserExists: func(n string) bool { return h.users[n] },
		AddUser:    func(_ context.Context, n string) error { h.users[n] = true; return nil },
		Systemctl:  h.systemctl,
		Doctor: func(ctx context.Context, before bool, names []string) int {
			return doctor.Run(ctx, &doctor.Options{
				Version: "1.2.3", ConfigDir: h.etc, StateDir: h.state, SpoolDir: h.spool, UnitDir: h.units,
				Listener: filepath.Join(h.etc, "listener.toml"), UID: uid, Names: names, Units: units, Enable: enable,
				BeforeEnable: before, Systemctl: h.systemctl, Out: out,
				ReadAs: func(_ context.Context, _ int, _ []int, path string) error { return doctor.ReadOne(path) },
				Remote: func(context.Context, *config.Instance, uint32) error { return nil },
			})
		},
	}
	if h.bin != "" {
		if o.Setup.Self, err = os.Stat(h.bin); err != nil {
			h.t.Fatal(err)
		}
		o.Setup.Binary = h.bin
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- bootstrap.Run(ctx, o) }()
	code := regexp.MustCompile(`\n    (\d{4}) (\d{4})\n`)
	for sent := false; ; {
		select {
		case err := <-done:
			if strings.Contains(out.String(), token) {
				h.t.Fatal("the output shows the token")
			}
			return out.String(), err
		case <-time.After(20 * time.Millisecond):
			if m := code.FindStringSubmatch(out.String()); m != nil && !sent {
				sent = true
				h.tg.Say(pair, pair, m[1]+m[2], false)
			}
		}
	}
}

// snapshot is every file of the host, with its mode, time and content.
func (h *fromRepoHost) snapshot() map[string]string {
	h.t.Helper()
	m := map[string]string{}
	for _, d := range []string{h.etc, h.units, h.state, h.spool, h.lib} {
		if err := filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			fi, err := e.Info()
			if err != nil {
				return err
			}
			if e.IsDir() {
				m[p] = fi.Mode().String() // doctor makes and removes a test file in a folder
				return nil
			}
			b, err := os.ReadFile(p)
			m[p] = fmt.Sprintf("%s %s %x", fi.Mode(), fi.ModTime(), sha256.Sum256(b))
			return err
		}); err != nil && !errors.Is(err, fs.ErrNotExist) {
			h.t.Fatal(err)
		}
	}
	return m
}

// configs are the config files of the host that came from the folder.
func (h *fromRepoHost) configs() []string {
	var got []string
	es, _ := os.ReadDir(h.etc)
	for _, e := range es {
		if !strings.HasPrefix(e.Name(), "_") {
			got = append(got, e.Name())
		}
	}
	return got
}

// TestBootstrapFromRepo makes a new host from one folder of a repo
// (DESIGN.md section 36): one instance with its own script, and one from a
// recipe of the fake release server. The real doctor passes. A second run
// changes nothing.
func TestBootstrapFromRepo(t *testing.T) {
	h := newFromRepoHost(t)
	out, err := h.run(owner)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, n := range []string{"listener.toml", "plugins.toml", "config-repo.toml", "example-app.toml"} {
		b, err := os.ReadFile(filepath.Join(h.etc, n))
		if err != nil || string(b) != h.files[n] {
			t.Errorf("%s is not the file of the folder: %v\n%s", n, err, b)
		}
	}
	for _, n := range []string{"README.md", "example-app.recipe.toml", "config-repo.key"} {
		if _, err := os.Lstat(filepath.Join(h.etc, n)); err == nil {
			t.Errorf("%s must not be on the host", n)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(h.etc, "bot-token")); string(b) != token+"\n" {
		t.Error("bot-token does not hold the token")
	}
	if b, _ := os.ReadFile(filepath.Join(h.base, "setup-ran")); string(b) != "example-app\n" {
		t.Errorf("the setup of the recipe ran for %q", b)
	}
	if !h.probedKey[filepath.Join(h.etc, "example-app.key")] {
		t.Error("git was not tried with the key of example-app")
	}
	for _, u := range []string{"pullgate-listen.service", "pullgate-run@config-repo.timer", "pullgate-run@example-app.timer"} {
		if !h.enabled[u] {
			t.Errorf("%s is not enabled", u)
		}
	}
	for _, w := range []string{
		"owner: ID 4242 on the channel telegram, may update pullgate",
		"instance example-app: mode ask, repo example-org/example-app-config, branch main",
		"recipe (root runs its setup): example-org/example-recipe v1.2.3",
		"All checks passed", "Done. The host is set up from " + repoDir,
	} {
		if !strings.Contains(out, w) {
			t.Errorf("the output has no %q", w)
		}
	}
	if t.Failed() {
		t.Fatalf("the output:\n%s", out)
	}

	before, calls, msgs := h.snapshot(), len(h.calls), len(h.tg.Messages())
	out, err = h.run(owner)
	if err != nil || !strings.Contains(out, "Nothing was changed.") {
		t.Fatalf("the second run: %v\n%s", err, out)
	}
	after := h.snapshot()
	for p := range after {
		if before[p] != after[p] {
			t.Errorf("the second run changed %s:\n%s\n%s", p, before[p], after[p])
		}
	}
	if len(before) != len(after) || len(h.calls) != calls || len(h.tg.Messages()) != msgs {
		t.Errorf("the second run did something: %d files, was %d; systemctl %v", len(after), len(before), h.calls[calls:])
	}

	// A folder that changed is no work of bootstrap: a gate change needs a
	// tap. It names the files, and writes nothing.
	h.commit("another owner", map[string]string{"listener.toml": strings.Replace(h.files["listener.toml"], fmt.Sprintf("id = \"%d\"", owner), "id = \"666\"", 1),
		"config-repo.toml": h.files["config-repo.toml"] + "# more\n"})
	out, err = h.run(owner)
	if err == nil || !strings.Contains(err.Error(), "config-repo.toml, listener.toml") || !strings.Contains(err.Error(), "never changes a config") {
		t.Fatalf("a changed folder: %v\n%s", err, out)
	}
	if !maps.Equal(after, h.snapshot()) {
		t.Fatal("a refused folder changed the host")
	}
}

// TestBootstrapFromRepoAnotherRecipeFile: a folder that names another file of
// the release, with the same version and SHA-256, is another recipe than the
// record of the host. It is not "the same", and nothing changes.
func TestBootstrapFromRepoAnotherRecipeFile(t *testing.T) {
	h := newFromRepoHost(t)
	if out, err := h.run(owner); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	before := h.snapshot()
	h.commit("another file", map[string]string{"example-app.recipe.toml": strings.Replace(h.files["example-app.recipe.toml"], "/example_1.2.3_", "/other_1.2.3_", 1)})
	out, err := h.run(owner)
	if err == nil || !strings.Contains(err.Error(), "another config than the folder: example-app.recipe in") {
		t.Errorf("got %v\n%s", err, out)
	}
	if !maps.Equal(before, h.snapshot()) {
		t.Error("the host changed")
	}
}

// TestBootstrapFromRepoGoesOn: a run that stops in the middle is finished
// by the next one, which needs a confirmation of the folder, but no new
// token.
func TestBootstrapFromRepoGoesOn(t *testing.T) {
	h := newFromRepoHost(t)
	good := h.rel.GH
	if err := os.WriteFile(good+"-bad", []byte("#!/bin/sh\n[ \"$1\" = --version ] && exec "+good+" --version\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := h.run(owner, "--gh", good+"-bad")
	if err == nil || !strings.Contains(err.Error(), "instance example-app") {
		t.Fatalf("a recipe that does not verify: %v\n%s", err, out)
	}
	if got := h.configs(); slices.Contains(got, "example-app.toml") || slices.Contains(got, "config-repo.toml") || len(h.enabled) != 0 {
		t.Fatalf("after the failure: %v, enabled %v", got, h.enabled)
	}
	// Without a terminal, only --commit confirms the folder.
	if out, err = h.run(owner); err == nil || !strings.Contains(err.Error(), "--commit") {
		t.Fatalf("no confirmation: %v\n%s", err, out)
	}
	old := h.remote.Git("rev-parse", "HEAD")
	sha := h.commit("a newer commit", map[string]string{"README.md": "# newer\n"})
	if out, err = h.run(owner, "--commit", strings.TrimSpace(old)); err == nil || !strings.Contains(err.Error(), "not at the --commit") {
		t.Fatalf("an old --commit: %v\n%s", err, out)
	}
	out, err = h.run(owner, "--commit", sha)
	if err != nil || strings.Contains(out, "Pairing:") {
		t.Fatalf("the run that goes on: %v\n%s", err, out)
	}
	if !h.enabled["pullgate-run@example-app.timer"] || !h.enabled["pullgate-run@config-repo.timer"] {
		t.Fatalf("not enabled: %v", h.enabled)
	}
}

// TestBootstrapFromRepoAfterAnUpdate: an update replaces the program while
// bootstrap waits for the deploy key. The old version writes no config of the
// folder, and the new one goes on.
func TestBootstrapFromRepoAfterAnUpdate(t *testing.T) {
	h := newFromRepoHost(t)
	h.bin = filepath.Join(h.base, "bin", "pullgate")
	write(t, h.bin, "#!/bin/sh\n", 0o755)
	h.onProbe = func() {
		h.onProbe = nil
		write(t, h.bin+".next", "#!/bin/sh\n", 0o755)
		if err := os.Rename(h.bin+".next", h.bin); err != nil {
			t.Error(err)
		}
	}
	out, err := h.run(owner)
	if err == nil || !strings.Contains(err.Error(), "an update replaced") || !strings.Contains(err.Error(), "Fix: ") {
		t.Errorf("got %v\n%s", err, out)
	}
	for _, n := range []string{"plugins.toml", "config-repo.toml", "example-app.toml", "example-app.recipe"} {
		if _, err := os.Lstat(filepath.Join(h.etc, n)); err == nil {
			t.Errorf("the old version wrote %s", n)
		}
	}
	if len(h.enabled) != 0 {
		t.Errorf("enabled: %v", h.enabled)
	}
	if t.Failed() {
		return
	}
	if out, err = h.run(owner, "--commit", strings.TrimSpace(h.remote.Git("rev-parse", "HEAD"))); err != nil || !h.enabled["pullgate-run@example-app.timer"] {
		t.Fatalf("the new version: %v\n%s", err, out)
	}
}

// TestBootstrapFromRepoKeepsANewerRecipe: the folder of a recipe is gone, so
// bootstrap fetches the version of the record again. Meanwhile pullgate recipe
// update moves the instance to a newer version: its config and its record
// stay, both, and the setup of the old version does not run.
func TestBootstrapFromRepoKeepsANewerRecipe(t *testing.T) {
	h := newFromRepoHost(t)
	if out, err := h.run(owner); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if err := os.RemoveAll(filepath.Join(h.lib, recipetest.Owner, recipetest.Repo, "1.2.3")); err != nil {
		t.Fatal(err)
	}
	h.rel.Publish("1.2.4", "example_1.2.4_recipe.tar.gz", h.recipe("1.2.4"))
	toml, record := filepath.Join(h.etc, "example-app.toml"), recipe.RecordPath(h.etc, "example-app")
	var newToml, newRecord []byte
	h.onProbe = func() { // after the fetch of 1.2.3, before its setup
		h.onProbe = nil
		if err := h.update("1.2.4").Run(context.Background()); err != nil {
			t.Errorf("recipe update: %v", err)
		}
		newToml, _ = os.ReadFile(toml)
		newRecord, _ = os.ReadFile(record)
	}
	setups, _ := os.ReadFile(filepath.Join(h.base, "setup-ran"))
	out, err := h.run(owner, "--commit", strings.TrimSpace(h.remote.Git("rev-parse", "HEAD")))
	if err == nil || !strings.Contains(err.Error(), "another program") || !strings.Contains(err.Error(), "Fix: ") {
		t.Errorf("got %v\n%s", err, out)
	}
	if !strings.Contains(string(newRecord), "1.2.4") || !strings.Contains(string(newToml), "/1.2.4/") {
		t.Fatalf("the update did not come in between:\n%s\n%s", newToml, newRecord)
	}
	for p, want := range map[string][]byte{toml: newToml, record: newRecord} {
		if b, _ := os.ReadFile(p); !bytes.Equal(b, want) {
			t.Errorf("%s is not the one of the update:\n%s", p, b)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(h.base, "setup-ran")); !bytes.Equal(b, setups) {
		t.Errorf("the setup of the old version ran: %s", b)
	}
}

// TestBootstrapFromRepoKeepsTheRecord: the folder of a recipe is gone, and the
// record of the host is of that recipe. bootstrap makes the folder again and
// keeps the record as it is: a manager finds its instances by it. The setup ran
// before the record was written, so it does not run again.
func TestBootstrapFromRepoKeepsTheRecord(t *testing.T) {
	h := newFromRepoHost(t)
	if out, err := h.run(owner); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	p := recipe.RecordPath(h.etc, "example-app")
	r, err := recipe.ReadInstanceRecord(p)
	if err != nil {
		t.Fatal(err)
	}
	r.ManagedBy, r.Host, r.Installed, r.Bundle = "config-repo", "another-host", "2026-11-11T10:00:00Z", "/srv/example.bundle"
	write(t, p, string(r.Encode()), 0o644)
	before := h.snapshot()
	setups, _ := os.ReadFile(filepath.Join(h.base, "setup-ran"))
	if err := os.RemoveAll(filepath.Join(h.lib, recipetest.Owner, recipetest.Repo, "1.2.3")); err != nil {
		t.Fatal(err)
	}
	out, err := h.run(owner, "--commit", strings.TrimSpace(h.remote.Git("rev-parse", "HEAD")))
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "example-app: the setup of its recipe ran on this host before") {
		t.Errorf("no word about the setup that does not run:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(h.lib, recipetest.Owner, recipetest.Repo, "1.2.3", "apply.sh")); err != nil {
		t.Error(err)
	}
	if b, _ := os.ReadFile(p); h.snapshot()[p] != before[p] {
		t.Errorf("the record was written again:\n%s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(h.base, "setup-ran")); !bytes.Equal(b, setups) {
		t.Errorf("the setup ran again: %s", b)
	}
}

// TestBootstrapFromRepoWaitsForTheRecipeLock: another program sets up the
// recipe of the instance now. The setup does not run next to it, and when the
// wait ends, the error says who it is.
func TestBootstrapFromRepoWaitsForTheRecipeLock(t *testing.T) {
	h := newFromRepoHost(t)
	h.lockWait = 300 * time.Millisecond
	var lock *os.File
	h.onProbe = func() { // after the fetch, before the setup
		h.onProbe = nil
		d := filepath.Join(h.state, "_recipe", "example-app")
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Error(err)
		}
		var err error
		if lock, err = (state.Dir{Path: d}).Lock(false); err != nil {
			t.Error(err)
			return
		}
		if _, err := lock.WriteString("pullgate bootstrap (process 1)"); err != nil {
			t.Error(err)
		}
	}
	out, err := h.run(owner)
	if !errors.Is(err, bootstrap.ErrRecipeBusy) || !strings.Contains(err.Error(), "pullgate bootstrap (process 1) holds") {
		t.Fatalf("got %v\n%s", err, out)
	}
	if b, err := os.ReadFile(filepath.Join(h.base, "setup-ran")); err == nil {
		t.Fatalf("the setup ran: %s", b)
	}
	if _, err := os.Lstat(recipe.RecordPath(h.etc, "example-app")); err == nil {
		t.Fatal("a record was written")
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
}

// update is pullgate recipe update of example-app. It fails at once when
// another program holds the lock of the updates.
func (h *fromRepoHost) update(version string) *bootstrap.Update {
	uid := uint32(os.Geteuid())
	return &bootstrap.Update{EtcDir: h.etc, Name: "example-app", Version: version, Out: io.Discard, Now: time.Now,
		Fetcher: &recipe.Fetcher{Dir: h.lib, UID: uid, GH: h.rel.GH, Out: io.Discard, Look: func(string) (string, error) { return "/bin/sh", nil }},
		Setup:   &bootstrap.Setup{StateDir: h.state, UID: uid, LockWait: time.Nanosecond}}
}

// TestRecipeWhileUpdateLooks: pullgate recipe update and recipe use, as an
// apply calls them, do not wait for the daily look of pullgate update, which
// holds the lock of the updates while it waits for the network: else the apply
// could run into its apply_timeout.
func TestRecipeWhileUpdateLooks(t *testing.T) {
	h := newFromRepoHost(t)
	if out, err := h.run(owner); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	h.rel.Publish("1.2.4", "example_1.2.4_recipe.tar.gz", h.recipe("1.2.4"))
	f := h.update("").Fetcher
	if _, err := f.Fetch(context.Background(), h.rel.Publish("1.2.5", "example_1.2.5_recipe.tar.gz", h.recipe("1.2.5"))); err != nil {
		t.Fatal(err)
	}
	asked := 0
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked++; asked == 1 {
			if err := h.update("1.2.4").Run(r.Context()); err != nil {
				t.Errorf("recipe update: %v", err)
			}
			use := h.update("1.2.5")
			use.Use = true
			if err := use.Run(r.Context()); err != nil {
				t.Errorf("recipe use: %v", err)
			}
		}
		http.NotFound(w, r)
	}))
	defer github.Close()
	lc, err := config.LoadListenerForUpdate(filepath.Join(h.etc, "listener.toml"), uint32(os.Geteuid()))
	if err != nil {
		t.Fatal(err)
	}
	u := &selfupdate.Updater{Cfg: lc, StateDir: filepath.Join(h.state, spool.SelfName), Spool: spool.Dirs{Base: h.spool, Name: spool.SelfName},
		Owners: spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}, UID: uint32(os.Geteuid()), Version: "0.2.0", Host: "example-host",
		Base: github.URL, Log: slog.New(slog.DiscardHandler), Out: io.Discard}
	if res, err := u.Run(context.Background()); err != nil || asked == 0 {
		t.Fatalf("the daily look: %q, %v, %d requests", res, err, asked)
	}
	if b, err := os.ReadFile(recipe.RecordPath(h.etc, "example-app")); err != nil || !strings.Contains(string(b), `version = "1.2.5"`) {
		t.Errorf("the record: %v\n%s", err, b)
	}
}

// TestBootstrapFromRepoRefuses: what the folder may not do. Nothing of the
// folder is written, no recipe runs, and no unit is enabled.
func TestBootstrapFromRepoRefuses(t *testing.T) {
	h := newFromRepoHost(t)
	refuse := func(what, want string, pair int64, change map[string]string, args ...string) {
		t.Helper()
		old := maps.Clone(h.files)
		h.commit(what, change)
		out, err := h.run(pair, args...)
		if err == nil || !strings.Contains(err.Error()+out, want) {
			t.Fatalf("%s: want %q, got %v\n%s", what, want, err, out)
		}
		if got := h.configs(); len(got) != 0 || len(h.enabled) != 0 {
			t.Fatalf("%s: left %v, enabled %v", what, got, h.enabled)
		}
		if _, err := os.Stat(filepath.Join(h.base, "setup-ran")); err == nil {
			t.Fatalf("%s: the setup of the recipe ran", what)
		}
		h.files = old
	}
	lt := h.files["listener.toml"]
	// Whoever pushes to the repo writes an ID of their own: the person at
	// the terminal is not that person.
	refuse("a planted owner", "is no [[approver]] with update = true", owner, map[string]string{"listener.toml": strings.Replace(lt, fmt.Sprintf("id = \"%d\"", owner), "id = \"666\"", 1)})
	refuse("a planted chat", "the private chat of somebody else", owner, map[string]string{"listener.toml": strings.Replace(lt, fmt.Sprintf("chat_id = %d", owner), "chat_id = 666", 1)})
	refuse("mode auto", "--allow-auto config-repo", owner, map[string]string{"config-repo.toml": "mode = \"auto\"\n" + h.files["config-repo.toml"]})
	refuse("an unknown key", "PROBLEM", owner, map[string]string{"config-repo.toml": "modus = \"ask\"\n" + h.files["config-repo.toml"]})
	refuse("the token in the folder", "PROBLEM", owner, map[string]string{"README.md": "123456789:" + strings.Repeat("Aa1_x", 7) + "\n"})
	refuse("a missing program", "MISSING", owner, map[string]string{"config-repo.toml": strings.Replace(h.files["config-repo.toml"], "apply.sh", "nothing.sh", 1)})
	refuse("a missing folder", "--repo-dir", owner, nil, "--repo-dir", "no/such/folder")
	refuse("an instance on the command line", "leave out --instance", owner, nil, "--instance", "example-x", "--repo", h.remote.Bare)
	// The last one: its file stays in the repo.
	refuse("a config instance", "is not in this version of pullgate", owner, map[string]string{
		"listener.toml":    strings.Replace(lt, "instances = [", "instances = [\"host-config\", ", 1),
		"host-config.toml": h.files["config-repo.toml"] + "\n[config]\n"})
}
