package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/ghkeep/ghkeeptest"
	"github.com/code6x/pullgate/internal/recipe/recipetest"
	"github.com/code6x/pullgate/internal/testgit"
)

// managerFx is bootstrap --manager of the instance "manager" on the test
// repo, with a fake gh that passes the checks.
func managerFx(t *testing.T, extra ...string) *setupFx {
	t.Helper()
	f := newSetupFx(t)
	rel := recipetest.New(t)
	args := append([]string{"--token-stdin", "--api-url", f.tg.URL, "--manager", "--gh", rel.GH, "--allow", "example-org/example-recipe",
		"--instance", "manager", "--repo", f.r.Bare}, extra...)
	o, err := Parse(args)
	if err != nil {
		t.Fatal(err)
	}
	o.EtcDir, o.ListenerGroup, o.Stdin, o.Out, o.Setup = f.o.EtcDir, f.o.ListenerGroup, f.o.Stdin, f.o.Out, f.o.Setup
	o.PairTTL, o.PollSeconds, o.RemoteWait, o.RemoteEvery = f.o.PairTTL, f.o.PollSeconds, f.o.RemoteWait, f.o.RemoteEvery
	o.Fetcher.UID = uint32(os.Geteuid())
	o.PullgateBin = "/usr/local/bin/pullgate"
	f.o = o
	return f
}

func (f *setupFx) wantManager(t *testing.T) *config.Instance {
	t.Helper()
	c, err := config.Load(f.etc, "manager", uint32(os.Geteuid()))
	if err != nil {
		t.Fatalf("the manager config: %v", err)
	}
	s := f.o.Setup
	apply := []string{"/usr/local/bin/pullgate", "--config-dir", f.etc, "--state-dir", s.StateDir, "--spool-dir", s.SpoolDir, "instances", "apply"}
	switch {
	case c.Mode != config.ModeAsk, c.OnFailure != config.OnFailurePause:
		t.Fatalf("mode %q, on_failure %q", c.Mode, c.OnFailure)
	case c.Commands.ApplyTimeout.String() != "1h0m0s":
		t.Fatalf("apply_timeout %s", c.Commands.ApplyTimeout)
	case c.Repo.Dir != "manager":
		t.Fatalf("dir %q", c.Repo.Dir)
	case !slices.Equal(c.Commands.Apply, apply):
		t.Fatalf("apply %v, want %v", c.Commands.Apply, apply)
	case len(c.Commands.Check) == 0 || c.Commands.Check[len(c.Commands.Check)-1] != "check" || c.Commands.Health[len(c.Commands.Health)-1] != "health" || c.Commands.Summary[len(c.Commands.Summary)-1] != "summary":
		t.Fatalf("commands %+v", c.Commands)
	case c.Commands.CheckUser != "pullgate-check-manager":
		t.Fatalf("check_user %q", c.Commands.CheckUser)
	case c.Instances == nil || c.Instances.GH != f.o.Fetcher.GH || len(c.Instances.Allow) != 1 || c.Instances.Allow[0].Repo != "example-org/example-recipe" || c.Instances.Allow[0].SignerWorkflow != config.DefaultSignerWorkflow || c.Instances.TestServer:
		t.Fatalf("[instances] %+v", c.Instances)
	}
	return c
}

// A new host: bootstrap --manager pairs, and writes the manager config.
func TestBootstrapManagerOnANewHost(t *testing.T) {
	f := managerFx(t)
	if err := f.pair(); err != nil {
		t.Fatalf("bootstrap --manager: %v\n%s", err, f.out.String())
	}
	f.wantManager(t)
	if got := f.listener().Instances; !slices.Equal(got, []string{"manager"}) {
		t.Fatalf("listener instances %v", got)
	}
	if !f.enabled() {
		t.Fatal("no unit was enabled")
	}
}

// A paired host: bootstrap --manager --add keeps the pairing and the
// other instances.
func TestBootstrapManagerOnAPairedHost(t *testing.T) {
	f := managerFx(t, "--add")
	f.o.TokenStdin, f.o.APIURL = false, DefaultAPI
	f.paired()
	if err := Run(context.Background(), f.o); err != nil {
		t.Fatalf("bootstrap --manager --add: %v\n%s", err, f.out.String())
	}
	f.wantManager(t)
	l := f.listener()
	if !slices.Equal(l.Instances, []string{"other", "manager"}) || l.OwnerID != 4242 {
		t.Fatalf("listener.toml %+v", l)
	}
	if strings.Contains(f.out.String(), "Pairing") {
		t.Fatalf("it paired again:\n%s", f.out.String())
	}
	// Again: the config is kept.
	if err := Run(context.Background(), f.o); err != nil {
		t.Fatalf("again: %v\n%s", err, f.out.String())
	}
	f.wantManager(t)
}

func TestBootstrapManagerRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(f *setupFx)
		want string
	}{
		"with --recipe": {func(f *setupFx) { f.o.Recipe = "https://github.com/a/b/releases/download/v1.0.0/b_1.0.0_recipe.tar.gz" }, "takes no --recipe"},
		"two instances": {func(f *setupFx) {
			f.o.Instances = append(f.o.Instances, Instance{Name: "second", URL: f.r.Bare, Branch: "main"})
		}, "exactly one"},
		"with --apply":        {func(f *setupFx) { f.o.Instances[0].Apply = "/usr/local/sbin/x" }, "leave --apply out"},
		"a bad --allow":       {func(f *setupFx) { f.o.Allow = []string{"not a repo"} }, "not OWNER/REPO"},
		"no gh":               {func(f *setupFx) { f.o.Fetcher.GH = filepath.Join(f.etc, "missing-gh") }, "Nothing was written"},
		"--allow, no manager": {func(f *setupFx) { f.o.Manager, f.o.Fetcher.GH = false, "" }, "go with --manager"},
		"a second manager": {func(f *setupFx) {
			_ = os.WriteFile(filepath.Join(f.etc, "other.toml"), []byte("[repo]\nurl = \""+f.r.Bare+"\"\ndir = \"other\"\n[commands]\napply = [\"/bin/true\"]\n[instances]\n"), 0o600)
		}, "a host has one manager"},
		"a second manager that does not load": {func(f *setupFx) {
			_ = os.WriteFile(filepath.Join(f.etc, "other.toml"), []byte("[instances]\n"), 0o644)
		}, "a host has one manager"},
		"named listener": {func(f *setupFx) { f.o.Instances[0].Name = "listener" }, "no instance may be named listener"},
		"a config that is no manager": {func(f *setupFx) {
			_ = os.WriteFile(filepath.Join(f.etc, "manager.toml"), []byte("[repo]\nurl = \""+f.r.Bare+"\"\n[commands]\napply = [\"/bin/true\"]\n"), 0o600)
		}, "is no manager"},
	} {
		t.Run(name, func(t *testing.T) {
			f := managerFx(t)
			tc.edit(f)
			err := Run(context.Background(), f.o)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "Fix") && name != "no gh" {
				t.Fatalf("bootstrap: %v, want %q", err, tc.want)
			}
			if _, err := os.Lstat(filepath.Join(f.etc, "listener.toml")); err == nil {
				t.Fatal("listener.toml was written")
			}
		})
	}
}

func TestParseManager(t *testing.T) {
	o, err := Parse([]string{"--manager", "--allow", "a/b", "--allow", "c/d", "--allow-test-server", "--gh", "/opt/gh", "--instance", "m", "--repo", "/srv/host.git"})
	if err != nil {
		t.Fatal(err)
	}
	if !o.Manager || !o.AllowTestServer || !slices.Equal(o.Allow, []string{"a/b", "c/d"}) || o.Fetcher.GH != "/opt/gh" {
		t.Fatalf("options %+v", o)
	}
}

// With no --gh, bootstrap --recipe and --manager leave gh empty: the
// fetch picks the host's gh, else the kept pinned gh (DESIGN.md section
// 19), and the manager config gets no gh key.
func TestParseNoGHIsTheRule(t *testing.T) {
	for _, args := range [][]string{
		{"--manager", "--allow", "a/b", "--instance", "m", "--repo", "/srv/host.git"},
		{"--recipe", "https://github.com/a/b/releases/download/v1.0.0/b_1.0.0_recipe.tar.gz"},
	} {
		o, err := Parse(args)
		if err != nil {
			t.Fatal(err)
		}
		if o.Fetcher.GH != "" {
			t.Errorf("%q: gh %q, want none", args, o.Fetcher.GH)
		}
	}
}

// bootstrap --manager with no --gh, on a host with no host gh: the check
// uses the kept pinned gh, and the config gets no gh key, so each add
// picks gh again by the rule, with the check of the kept copy's SHA-256.
func TestBootstrapManagerNoGHWritesNoGH(t *testing.T) {
	f := managerFx(t)
	rule := ghkeeptest.Rule(t, testgit.PrivateDir(t))
	ghkeeptest.Keep(t, rule, ghkeeptest.Script("2.102.0", ""))
	f.o.Fetcher.GH, f.o.Fetcher.GHRule = "", rule
	if err := f.pair(); err != nil {
		t.Fatalf("bootstrap --manager: %v\n%s", err, f.out.String())
	}
	if c := f.wantManager(t); c.Instances.GH != "" {
		t.Fatalf("[instances] gh %q, want none", c.Instances.GH)
	}
	b, err := os.ReadFile(filepath.Join(f.etc, "manager.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "gh =") {
		t.Fatalf("the manager config names a gh:\n%s", b)
	}
}
