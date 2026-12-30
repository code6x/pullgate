package manager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/bootstrap"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/instances"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/recipe/recipetest"
	"github.com/code6x/pullgate/internal/source"
	"github.com/code6x/pullgate/internal/source/sourcetest"
	"github.com/code6x/pullgate/internal/testgit"
)

func TestMain(m *testing.M) {
	syscall.Umask(0o022)
	os.Exit(m.Run())
}

const hostRepo = "ssh://git@git.example.com/owner/host-repo.git"

const manifest = `format = 1
version = "%s"

[[instance]]
name = "example"
config = "example.toml.in"
requires = ["sh"]
setup = ["setup.sh"]
`

const template = `host = "@HOST@"
on_failure = "pause"

[repo]
url = "@REPO_URL@"
branch = "@BRANCH@"

[commands]
apply = ["@RECIPE_DIR@/apply.sh"]
`

// fx is a paired host with a manager instance, a fake release server, a
// fake gh, and fakes for root, systemd and doctor. The test user plays
// root and the listener.
type fx struct {
	t        *testing.T
	etc      string
	rel      *recipetest.Release
	mu       sync.Mutex
	calls    [][]string
	users    map[string]bool
	cmd      *Cmd
	env      map[string]string
	out      *bytes.Buffer
	newTree  string
	oldTree  string
	key, kh  string
	ranWith  []*bootstrap.Options
	keyCalls []string
}

func newFx(t *testing.T) *fx {
	t.Helper()
	testgit.NeedGit(t)
	f := &fx{t: t, etc: testgit.PrivateDir(t), rel: recipetest.New(t), users: map[string]bool{}, out: &bytes.Buffer{}}
	base := testgit.PrivateDir(t)
	_ = os.Chmod(f.etc, 0o755)
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	g, err := user.LookupGroupId(strconv.Itoa(os.Getgid()))
	if err != nil {
		t.Fatal(err)
	}
	f.users[u.Username] = true
	f.write("listener.toml", "owner_id = 4242\nchat_id = 4343\ninstances = [\"manager\", \"by-hand\"]\n", 0o640)
	f.write("bot-token", "123:a-token-made-by-the-test\n", 0o600)
	f.key, f.kh = filepath.Join(f.etc, "manager.key"), filepath.Join(f.etc, "manager.known_hosts")
	f.write("manager.key", "a key made by the test\n", 0o600)
	f.write("manager.known_hosts", bootstrap.GitHubKnownHosts, 0o644)
	f.write("by-hand.toml", "[repo]\nurl = \"/srv/other.git\"\n[commands]\napply = [\"/bin/true\"]\n", 0o600)
	f.manager("ask", "pause")
	for _, d := range []string{"units", "lib", "state", "spool"} {
		if err := os.Mkdir(filepath.Join(base, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	o, err := bootstrap.Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	o.EtcDir, o.ListenerGroup, o.Host, o.Out = f.etc, g.Name, "example-host", f.out
	o.RemoteWait, o.RemoteEvery = 0, 10*time.Millisecond
	o.Fetcher.Dir, o.Fetcher.UID = filepath.Join(base, "lib", "recipes"), uint32(os.Geteuid())
	o.Fetcher.Look = func(n string) (string, error) {
		if n == "sh" {
			return "/bin/sh", nil
		}
		return "", errors.New("not found")
	}
	// The git host knows only the manager's key.
	o.Probe = func(_ context.Context, url, _, key, _ string) error {
		f.keyCalls = append(f.keyCalls, key)
		if url != hostRepo || key != f.key {
			return errors.New("Permission denied (publickey)")
		}
		return nil
	}
	o.Setup = &bootstrap.Setup{
		StateDir: filepath.Join(base, "state"), SpoolDir: filepath.Join(base, "spool"), UnitDir: filepath.Join(base, "units"),
		UID:          uint32(os.Geteuid()),
		Units:        map[string]string{"pullgate-listen.service": "listen\n", "pullgate-run@.timer": "timer\n"},
		Enable:       []string{"pullgate-listen.service", "pullgate-run@NAME.timer"},
		ListenerUser: u.Username,
		UserExists: func(n string) bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.users[n]
		},
		AddUser: func(_ context.Context, n string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.users[n] = true
			return nil
		},
		Systemctl: f.systemctl,
		Doctor:    func(context.Context, bool, []string) int { return 0 },
	}
	f.newTree, f.oldTree = filepath.Join(base, "new"), filepath.Join(base, "old")
	for _, d := range []string{f.newTree, f.oldTree} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.env = map[string]string{"PULLGATE_INSTANCE": "manager", "PULLGATE_TREE": f.newTree, "PULLGATE_OLD_TREE": f.oldTree}
	f.cmd = &Cmd{
		EtcDir: f.etc, StateDir: o.Setup.StateDir, SpoolDir: o.Setup.SpoolDir, UID: uint32(os.Geteuid()), Out: f.out, Bootstrap: o, Systemctl: f.systemctl,
		Getenv: func(k string) string { return f.env[k] },
	}
	return f
}

func (f *fx) systemctl(_ context.Context, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, args)
	return "", nil
}

func (f *fx) write(n, body string, mode os.FileMode) {
	f.t.Helper()
	p := filepath.Join(f.etc, n)
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		f.t.Fatal(err)
	}
}

// manager writes the manager's config, as bootstrap --manager does.
func (f *fx) manager(mode, onFailure string) {
	f.write("manager.toml", fmt.Sprintf(`mode = %q
on_failure = %q
[repo]
url = %q
deploy_key = %q
known_hosts = %q
dir = "manager"
[commands]
apply = ["/usr/local/bin/pullgate", "instances", "apply"]
apply_timeout = "60m"
[instances]
gh = %q
test_server = true
allow = [{ repo = "example-org/example-recipe" }]
`, mode, onFailure, hostRepo, f.key, f.kh, f.rel.GH), 0o600)
}

// publish puts version v of the recipe on the fake release server, with
// a setup that fails when fail is set, and returns its URL and SHA-256.
func (f *fx) publish(v string, fail bool) (string, string) {
	f.t.Helper()
	setup := "#!/bin/sh\nexit 0\n"
	if fail {
		setup = "#!/bin/sh\necho 'setup failed on purpose' >&2\nexit 1\n"
	}
	tb := recipetest.Tarball(f.t, map[string]string{
		recipe.ManifestName: fmt.Sprintf(manifest, v), "example.toml.in": template,
		"apply.sh": "#!/bin/sh\necho applied\n", "setup.sh": setup,
	})
	sum := sha256.Sum256(tb)
	return f.rel.Publish(v, "example_"+v+"_recipe.tar.gz", tb), hex.EncodeToString(sum[:])
}

func entry(name, url, sum string) string {
	return fmt.Sprintf("[[instance]]\nname = %q\nrecipe = %q\nsha256 = %q\n\n", name, url, sum)
}

// trees writes instances.toml of the applied commit and of the new one.
func (f *fx) trees(old, cur string) {
	f.t.Helper()
	for d, text := range map[string]string{f.oldTree: old, f.newTree: cur} {
		p := filepath.Join(d, instances.FileName)
		_ = os.Remove(p)
		if err := os.WriteFile(p, []byte(text), 0o444); err != nil {
			f.t.Fatal(err)
		}
	}
}

// view writes the view file that root writes for check and summary.
func (f *fx) view(edit func(*instances.View)) {
	f.t.Helper()
	cfg, err := config.Load(f.etc, "manager", uint32(os.Geteuid()))
	if err != nil {
		f.t.Fatal(err)
	}
	v, err := instances.HostView(instances.Host{Etc: f.etc, State: f.cmd.StateDir, Spool: f.cmd.SpoolDir}, cfg, uint32(os.Geteuid()))
	if err != nil {
		f.t.Fatal(err)
	}
	if edit != nil {
		edit(v)
	}
	p := filepath.Join(f.newTree, "..", "view.json")
	_ = os.Remove(p)
	if err := os.WriteFile(p, v.Encode(), 0o444); err != nil {
		f.t.Fatal(err)
	}
	f.env["PULLGATE_INSTANCES_FILE"] = p
}

func (f *fx) listenerInstances() []string {
	f.t.Helper()
	l, err := config.LoadListenerForUpdate(filepath.Join(f.etc, "listener.toml"), uint32(os.Geteuid()))
	if err != nil {
		f.t.Fatal(err)
	}
	return l.Instances
}

func (f *fx) restarted() bool {
	for _, c := range f.calls {
		if slices.Equal(c, []string{"restart", "pullgate-listen.service"}) {
			return true
		}
	}
	return false
}

// nothingAdded: no config, no record, no recipe folder, listener.toml as
// it was.
func (f *fx) nothingAdded(name string) {
	f.t.Helper()
	for _, p := range []string{name + ".toml", name + ".recipe"} {
		if _, err := os.Lstat(filepath.Join(f.etc, p)); err == nil {
			f.t.Fatalf("%s was written", p)
		}
	}
	if slices.Contains(f.listenerInstances(), name) {
		f.t.Fatal("listener.toml lists the instance")
	}
}

// The add: the new instance has its folder, the manager's key file,
// managed_by; listener.toml lists it; the listener was restarted. Then
// health passes.
func TestApplyAddsAnInstance(t *testing.T) {
	f := newFx(t)
	url, sum := f.publish("1.2.3", false)
	f.trees("", entry("example-app", url, sum)+"recipe_instance = \"example\"\n")
	if n := f.cmd.Apply(context.Background()); n != ExitOK {
		t.Fatalf("apply: %d\n%s", n, f.out.String())
	}
	c, err := config.Load(f.etc, "example-app", uint32(os.Geteuid()))
	if err != nil {
		t.Fatal(err)
	}
	if c.Repo.Dir != "example-app" || c.Repo.URL != hostRepo || c.Repo.DeployKey != f.key || c.Mode != config.ModeAsk || c.Instances != nil {
		t.Fatalf("config: %+v", c.Repo)
	}
	r, err := recipe.ReadInstanceRecord(recipe.RecordPath(f.etc, "example-app"))
	if err != nil || r.ManagedBy != "manager" || r.SHA256 != sum {
		t.Fatalf("record: %+v %v", r, err)
	}
	if !slices.Contains(f.listenerInstances(), "example-app") || !slices.Contains(f.listenerInstances(), "by-hand") {
		t.Fatalf("listener.toml: %v", f.listenerInstances())
	}
	if !f.restarted() {
		t.Fatalf("the listener was not restarted: %v", f.calls)
	}
	if strings.Contains(f.out.String(), "add this public key") {
		t.Fatalf("a new deploy key was shown:\n%s", f.out.String())
	}
	if !slices.Equal(f.keyCalls, []string{f.key}) {
		t.Fatalf("git ls-remote with the keys %v, want the manager's key once", f.keyCalls)
	}
	f.calls = nil
	if n := f.cmd.Health(context.Background()); n != ExitOK {
		t.Fatalf("health: %d\n%s", n, f.out.String())
	}
	want := [][]string{{"is-enabled", "pullgate-run@example-app.timer"}, {"is-active", "pullgate-run@example-app.timer"}, {"is-enabled", "pullgate-apply@example-app.path"}, {"is-active", "pullgate-apply@example-app.path"}}
	if !slices.EqualFunc(f.calls, want, slices.Equal[[]string]) {
		t.Fatalf("health asked systemctl: %v", f.calls)
	}
}

// A tarball with another SHA-256 than the pinned one: refused, nothing
// written.
func TestApplyRefusesAnotherSHA256(t *testing.T) {
	f := newFx(t)
	url, _ := f.publish("1.2.3", false)
	f.trees("", entry("example-app", url, strings.Repeat("ab", 32)))
	if n := f.cmd.Apply(context.Background()); n != ExitFailed || !strings.Contains(f.out.String(), "not the pinned") {
		t.Fatalf("apply: %d\n%s", n, f.out.String())
	}
	f.nothingAdded("example-app")
	if ents, _ := os.ReadDir(f.cmd.Bootstrap.Fetcher.Dir); len(ents) != 0 {
		t.Fatalf("a recipe folder was written: %v", ents)
	}
}

// A failed setup: the apply fails (the gate holds the commit), nothing is
// added; the next commit adds it.
func TestApplyFailedSetupThenTheNextCommitAdds(t *testing.T) {
	f := newFx(t)
	url, sum := f.publish("1.2.3", true)
	f.env["PULLGATE_REPORT_FILE"] = filepath.Join(t.TempDir(), "report")
	if err := os.WriteFile(f.env["PULLGATE_REPORT_FILE"], nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.trees("", entry("example-app", url, sum))
	if n := f.cmd.Apply(context.Background()); n != ExitFailed || !strings.Contains(f.out.String(), "setup failed on purpose") {
		t.Fatalf("apply: %d\n%s", n, f.out.String())
	}
	f.nothingAdded("example-app")
	if b, _ := os.ReadFile(f.env["PULLGATE_REPORT_FILE"]); !strings.Contains(string(b), "The add of example-app failed") {
		t.Fatalf("report: %q", b)
	}
	// The fix: a new release with a good setup. The applied commit has
	// no entry yet, so the entry is still new.
	url, sum = f.publish("1.2.4", false)
	f.trees("", entry("example-app", url, sum))
	if n := f.cmd.Apply(context.Background()); n != ExitOK {
		t.Fatalf("apply of the fix: %d\n%s", n, f.out.String())
	}
	if !slices.Contains(f.listenerInstances(), "example-app") {
		t.Fatal("not added")
	}
}

// Root decides again with its own files: a refusal of the check is a
// refusal of apply too, also when the view file (the check's input) says
// otherwise. Nothing runs.
func TestApplyRefusesAsRoot(t *testing.T) {
	url, sum := "https://github.com/example-org/example-recipe/releases/download/v1.2.3/example_1.2.3_recipe.tar.gz", strings.Repeat("ab", 32)
	other := "https://github.com/other-org/other-recipe/releases/download/v1.2.3/other_1.2.3_recipe.tar.gz"
	for name, tc := range map[string]struct {
		mode, onFailure string
		old, cur        string
		want            string
	}{
		"auto mode":           {"auto", "pause", "", entry("example-app", url, sum), "\"ask\" mode"},
		"rollback":            {"ask", "rollback", "", entry("example-app", url, sum), "\"pause\""},
		"another repo":        {"ask", "pause", "", entry("example-app", other, sum), "may not add"},
		"two new entries":     {"ask", "pause", "", entry("example-app", url, sum) + entry("second-app", url, sum), "2 new entries"},
		"a changed entry":     {"ask", "pause", entry("example-app", url, sum), entry("example-app", url, strings.Repeat("cd", 32)), "changed"},
		"made by hand":        {"ask", "pause", "", entry("by-hand", url, sum), "did not add"},
		"an allow key":        {"ask", "pause", "", "allow = []\n" + entry("example-app", url, sum), "unknown key"},
		"the manager's name":  {"ask", "pause", "", entry("manager", url, sum), "name of the manager"},
		"a removed entry":     {"ask", "pause", entry("by-hand", url, sum), "", "still on this host"},
		"no instances.toml":   {"ask", "pause", "", "-", "has no good"},
		"a recipe not signed": {"ask", "pause", "", entry("example-app", "https://example.com/x.tar.gz", sum), "recipe"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFx(t)
			f.manager(tc.mode, tc.onFailure)
			f.trees(tc.old, tc.cur)
			if tc.cur == "-" {
				_ = os.Remove(filepath.Join(f.newTree, instances.FileName))
			}
			// A forged view that allows everything: apply does not read it.
			f.view(func(v *instances.View) {
				v.Allow = append(v.Allow, config.Allow{Repo: "other-org/other-recipe", SignerWorkflow: config.DefaultSignerWorkflow})
				v.Managed = append(v.Managed, "by-hand")
				v.Instances = nil
			})
			f.cmd.Run = func(_ context.Context, o *bootstrap.Options) error {
				f.ranWith = append(f.ranWith, o)
				return nil
			}
			f.env["PULLGATE_REPORT_FILE"] = filepath.Join(t.TempDir(), "report")
			if err := os.WriteFile(f.env["PULLGATE_REPORT_FILE"], nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if n := f.cmd.Apply(context.Background()); n != ExitFailed || !strings.Contains(f.out.String(), tc.want) || !strings.Contains(f.out.String(), "Fix") {
				t.Fatalf("apply: %d, want %q\n%s", n, tc.want, f.out.String())
			}
			if len(f.ranWith) != 0 {
				t.Fatal("bootstrap ran")
			}
			if b, _ := os.ReadFile(f.env["PULLGATE_REPORT_FILE"]); !strings.HasPrefix(string(b), "Nothing was added: ") {
				t.Fatalf("report: %q", b)
			}
			if n := f.cmd.Health(context.Background()); n != ExitFailed {
				t.Fatalf("health: %d", n)
			}
		})
	}
}

// The check user of the new instance would be the user of a channel: a
// check could write its decisions. Refused, and nothing is written.
func TestApplyRefusesTheUserOfAChannel(t *testing.T) {
	f := newFx(t)
	f.write("listener.toml", `instances = ["manager", "by-hand"]

[[channel]]
name = "telegram"
plugin = "`+config.ChannelTelegram+`"
settings = { chat_id = 4343 }

[[channel]]
name = "check-example-app"
plugin = "`+config.ChannelTelegram+`"
secret_file = "/etc/pullgate/second-token"
settings = { chat_id = 4344 }

[[approver]]
name = "owner"
channel = "telegram"
id = "4242"
`, 0o640)
	url, sum := f.publish("1.2.3", false)
	f.trees("", entry("example-app", url, sum)+"recipe_instance = \"example\"\n")
	if n := f.cmd.Apply(context.Background()); n != ExitFailed || !strings.Contains(f.out.String(), "is the user of the channel check-example-app") || !strings.Contains(f.out.String(), "Fix: ") {
		t.Fatalf("apply: %d\n%s", n, f.out.String())
	}
	f.nothingAdded("example-app")
	if f.users["pullgate-check-example-app"] || len(f.calls) != 0 {
		t.Fatalf("the setup ran: users %v, systemctl %v", f.users, f.calls)
	}
	for _, d := range []string{f.cmd.Bootstrap.Fetcher.Dir, filepath.Join(f.cmd.StateDir, "example-app"), filepath.Join(f.cmd.SpoolDir, "example-app")} {
		if _, err := os.Lstat(d); err == nil {
			t.Fatalf("%s was made", d)
		}
	}
}

// Apply acts only on the entry that is new since the applied commit, with
// the host repo, its folder, the manager's key, root's signer workflow
// and the pinned SHA-256.
func TestApplyOnlyTheNewEntry(t *testing.T) {
	f := newFx(t)
	f.write("managed-app.toml", "[repo]\nurl = \"/srv/x.git\"\n[commands]\napply = [\"/bin/true\"]\n", 0o600)
	url := "https://github.com/example-org/example-recipe/releases/download/v1.2.3/example_1.2.3_recipe.tar.gz"
	sum := strings.Repeat("ab", 32)
	f.trees(entry("managed-app", url, sum), entry("managed-app", url, sum)+entry("example-app", url, sum)+"recipe_instance = \"example\"\n")
	f.cmd.Run = func(_ context.Context, o *bootstrap.Options) error {
		f.ranWith = append(f.ranWith, o)
		return nil
	}
	if n := f.cmd.Apply(context.Background()); n != ExitOK {
		t.Fatalf("apply: %d\n%s", n, f.out.String())
	}
	if len(f.ranWith) != 1 {
		t.Fatalf("bootstrap ran %d times", len(f.ranWith))
	}
	o := f.ranWith[0]
	in := o.Instances
	if len(in) != 1 || in[0].Name != "example-app" || in[0].Dir != "example-app" || in[0].URL != hostRepo || in[0].DeployKey != f.key || in[0].KnownHosts != f.kh || in[0].From != "example" {
		t.Fatalf("instances: %+v", in)
	}
	if !o.Add || o.Recipe != url || o.ManagedBy != "manager" || o.Fetcher.WantSHA256 != sum || o.Fetcher.Workflow != config.DefaultSignerWorkflow || o.Fetcher.GH != f.rel.GH || o.Setup == nil {
		t.Fatalf("options: %+v %+v", o, o.Fetcher)
	}
	// The same entries again (a comment): no bootstrap.
	f.ranWith = nil
	f.trees(entry("managed-app", url, sum), "# a comment\n"+entry("managed-app", url, sum))
	if n := f.cmd.Apply(context.Background()); n != ExitOK || len(f.ranWith) != 0 {
		t.Fatalf("apply with no new entry: %d, %d runs", n, len(f.ranWith))
	}
}

func TestCheckAndSummary(t *testing.T) {
	f := newFx(t)
	url, sum := f.publish("1.2.3", false)
	f.trees("", entry("example-app", url, sum))
	f.view(nil)
	if n := f.cmd.Check(); n != ExitOK || !strings.Contains(f.out.String(), "WARN: add example-app: example-org/example-recipe v1.2.3 (its setup and apply run as root)") {
		t.Fatalf("check: %d\n%s", n, f.out.String())
	}
	f.out.Reset()
	if n := f.cmd.Summary(); n != ExitOK || !strings.HasPrefix(f.out.String(), "WARN: add example-app: example-org/example-recipe v1.2.3 (its setup and apply run as root)\n") || !strings.Contains(f.out.String(), "SHA-256 (pinned): "+sum) {
		t.Fatalf("summary: %d\n%s", n, f.out.String())
	}
	// Nothing changed: exit 3, no question.
	f.out.Reset()
	f.trees(entry("example-app", url, sum), "# a comment\n"+entry("example-app", url, sum))
	if n := f.cmd.Check(); n != ExitNothing {
		t.Fatalf("check with no change: %d\n%s", n, f.out.String())
	}
	// A refusal: exit 1, the reason on the last line.
	f.out.Reset()
	f.trees("", entry("example-app", strings.ReplaceAll(url, "example-org/example-recipe", "other-org/other-recipe"), sum))
	if n := f.cmd.Check(); n != ExitFailed || !strings.Contains(f.out.String(), "may not add") {
		t.Fatalf("check of another repo: %d\n%s", n, f.out.String())
	}
	// A view of another manager, or none: refused.
	f.view(func(v *instances.View) { v.Manager = "other" })
	if n := f.cmd.Check(); n != ExitFailed {
		t.Fatalf("check with the view of another manager: %d", n)
	}
	delete(f.env, "PULLGATE_INSTANCES_FILE")
	if n := f.cmd.Summary(); n != ExitFailed {
		t.Fatalf("summary with no view: %d", n)
	}
}

func TestHealthChecksOnlyTheAddedInstance(t *testing.T) {
	f := newFx(t)
	url, sum := f.publish("1.2.3", false)
	// No add in this commit: nothing to check, no systemctl.
	f.trees(entry("example-app", url, sum), entry("example-app", url, sum))
	if n := f.cmd.Health(context.Background()); n != ExitOK || len(f.calls) != 0 {
		t.Fatalf("health with no add: %d %v", n, f.calls)
	}
	f.trees("", entry("example-app", url, sum))
	if n := f.cmd.Apply(context.Background()); n != ExitOK {
		t.Fatalf("apply: %d\n%s", n, f.out.String())
	}
	f.cmd.Systemctl = func(_ context.Context, args ...string) (string, error) {
		if args[0] == "is-active" {
			return "failed", errors.New("exit status 3")
		}
		return "", nil
	}
	if n := f.cmd.Health(context.Background()); n != ExitFailed || !strings.Contains(f.out.String(), "is-active pullgate-run@example-app.timer") {
		t.Fatalf("health with a unit that does not run: %d\n%s", n, f.out.String())
	}
	f.cmd.Systemctl = f.systemctl
	// A record that names another manager.
	p := recipe.RecordPath(f.etc, "example-app")
	r, err := recipe.ReadInstanceRecord(p)
	if err != nil {
		t.Fatal(err)
	}
	r.ManagedBy = "other"
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(r); err != nil {
		t.Fatal(err)
	}
	f.write("example-app.recipe", b.String(), 0o644)
	if n := f.cmd.Health(context.Background()); n != ExitFailed {
		t.Fatalf("health with another manager: %d", n)
	}
}

// A name whose state or spool folder is left from an instance removed by
// hand, or a name that is the folder of another instance, is refused.
func TestApplyRefusesLeftoversAndTakenFolders(t *testing.T) {
	f := newFx(t)
	url, sum := f.publish("1.2.3", false)
	if err := os.MkdirAll(filepath.Join(f.cmd.StateDir, "gone-app"), 0o711); err != nil {
		t.Fatal(err)
	}
	f.trees("", entry("gone-app", url, sum))
	if n := f.cmd.Apply(context.Background()); n != ExitFailed || !strings.Contains(f.out.String(), "move /var/lib/pullgate/gone-app") {
		t.Fatalf("apply of a leftover name: %d\n%s", n, f.out.String())
	}
	f.out.Reset()
	f.write("web.toml", "[repo]\nurl = \"/srv/other.git\"\ndir = \"app/web\"\n[commands]\napply = [\"/bin/true\"]\n", 0o600)
	f.trees("", entry("app", url, sum))
	if n := f.cmd.Apply(context.Background()); n != ExitFailed || !strings.Contains(f.out.String(), "acts on app/web/ already") {
		t.Fatalf("apply of a taken folder: %d\n%s", n, f.out.String())
	}
	f.nothingAdded("app")
}

// folderSource puts version v of the recipe on a second release source
// (a plain folder with SHA256SUMS, sourcetest), and lets the manager get
// the recipes of example-org/example-recipe only from there. It returns
// the entry of instances.toml and the SHA-256.
func (f *fx) folderSource(v string) (string, string) {
	f.t.Helper()
	srv := sourcetest.NewServer(f.t, sourcetest.Folder, recipetest.Owner+"/"+recipetest.Repo)
	tb := recipetest.Tarball(f.t, map[string]string{
		recipe.ManifestName: fmt.Sprintf(manifest, v), "example.toml.in": template,
		"apply.sh": "#!/bin/sh\necho applied\n", "setup.sh": "#!/bin/sh\nexit 0\n",
	})
	file := "example_" + v + "_recipe.tar.gz"
	srv.Publish(v, map[string][]byte{file: tb})
	b, err := os.ReadFile(filepath.Join(f.etc, "manager.toml"))
	if err != nil {
		f.t.Fatal(err)
	}
	f.write("manager.toml", strings.Replace(string(b), `allow = [{ repo = "example-org/example-recipe" }]`,
		fmt.Sprintf(`allow = [{ repo = "example-org/example-recipe", source = %q, base = %q }]`, sourcetest.FolderID, srv.Ref().Base), 1), 0o600)
	sum := sha256.Sum256(tb)
	e := fmt.Sprintf("[[instance]]\nname = \"example-app\"\nproject = \"example-org/example-recipe\"\nversion = %q\nfile = %q\nsha256 = %q\nrecipe_instance = \"example\"\n", v, file, hex.EncodeToString(sum[:]))
	return e, hex.EncodeToString(sum[:])
}

// The add through another release source (DESIGN.md sections 23 and
// 31): the entry names project, version and file; the source and its
// base come from root's allow entry; the recipe is checked by the
// verifier as before (gh, the signer workflow, the pinned SHA-256).
func TestApplyThroughAnotherSource(t *testing.T) {
	f := newFx(t)
	e, sum := f.folderSource("1.2.3")
	asked := ""
	f.cmd.SourceFor = func(id string) (source.Caller, error) {
		asked = id
		return source.Local{ID: sourcetest.FolderID, Impl: &sourcetest.FolderImpl{}}, nil
	}
	f.trees("", e)
	f.view(nil)
	if n := f.cmd.Summary(); n != ExitOK || !strings.Contains(f.out.String(), "Release source: "+sourcetest.FolderID) {
		t.Fatalf("summary: %d\n%s", n, f.out.String())
	}
	if n := f.cmd.Apply(context.Background()); n != ExitOK {
		t.Fatalf("apply: %d\n%s", n, f.out.String())
	}
	if asked != sourcetest.FolderID {
		t.Fatalf("the source of the catalog asked: %q", asked)
	}
	r, err := recipe.ReadInstanceRecord(recipe.RecordPath(f.etc, "example-app"))
	if err != nil || r.ManagedBy != "manager" || r.SHA256 != sum || r.URL != "" || r.Source != sourcetest.FolderID || !strings.HasPrefix(r.Base, "http://127.0.0.1:") {
		t.Fatalf("record: %+v %v", r, err)
	}
	if !slices.Contains(f.listenerInstances(), "example-app") {
		t.Fatalf("listener.toml: %v", f.listenerInstances())
	}
	if n := f.cmd.Health(context.Background()); n != ExitOK {
		t.Fatalf("health: %d\n%s", n, f.out.String())
	}
}

// Without the source in the catalog (or when its checks fail), nothing
// is added.
func TestApplyThroughAnotherSourceDenies(t *testing.T) {
	wants := map[string]string{"no catalog": "is not available here", "a failed check": "the plugin file changed", "a changed release": "not the pinned"}
	for name, sf := range map[string]func(string) (source.Caller, error){
		"no catalog": nil,
		"a failed check": func(string) (source.Caller, error) {
			return nil, errors.New("the plugin file changed. Fix: run pullgate doctor")
		},
		"a changed release": func(string) (source.Caller, error) {
			return source.Local{ID: sourcetest.FolderID, Impl: &sourcetest.FolderImpl{}}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFx(t)
			e, sum := f.folderSource("1.2.3")
			if name == "a changed release" {
				e = strings.Replace(e, sum, strings.Repeat("0", 64), 1)
			}
			f.cmd.SourceFor = sf
			f.trees("", e)
			if n := f.cmd.Apply(context.Background()); n == ExitOK || !strings.Contains(f.out.String(), wants[name]) {
				t.Fatalf("apply: %d, want %q:\n%s", n, wants[name], f.out.String())
			}
			f.nothingAdded("example-app")
		})
	}
}
