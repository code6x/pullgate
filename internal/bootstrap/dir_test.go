package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/testgit"
)

// Tests of --repo-dir and --deploy-key (code6x/pullgate#78).

const sharedURL = "git@github.com:example-org/config-repo.git"

// fakeHost is a git host that knows one deploy key: probe accepts it
// and refuses every other key.
type fakeHost struct {
	mu    sync.Mutex
	key   string
	tries []string // the key of each try
}

func (h *fakeHost) probe(_ context.Context, url, branch, key, _ string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.tries = append(h.tries, key)
	if url != sharedURL || branch != "main" || key != h.key {
		return errors.New("Permission denied (publickey)")
	}
	return nil
}

func keygen(t *testing.T) (string, string) {
	t.Helper()
	bin := testgit.PrivateDir(t)
	return script(t, bin, "ssh-keygen", `for a; do f=$a; done
echo private > "$f"; chmod 600 "$f"; echo "ssh-ed25519 AAAAexample pullgate" > "$f.pub"
`), filepath.Join(bin, "log")
}

// firstOfTwo sets up app-a with a new key on folder app-a, and returns
// the fixture, the fake host and the log of ssh-keygen.
func firstOfTwo(t *testing.T) (*fx, *fakeHost, string) {
	t.Helper()
	f := newFx(t)
	h := &fakeHost{key: filepath.Join(f.etc, "app-a.key")}
	kg, log := keygen(t)
	f.o.SSHKeygen, f.o.Probe = kg, h.probe
	f.o.Instances = []Instance{{Name: "app-a", URL: sharedURL, Branch: "main", Dir: "app-a", Apply: "/usr/local/lib/example-apply"}}
	code, done := f.start()
	f.tg.Say(owner, owner, code, false)
	if err := wait(t, done); err != nil {
		t.Fatalf("bootstrap app-a: %v\n%s", err, f.out.String())
	}
	return f, h, log
}

// addB runs "bootstrap --add" for app-b with --repo-dir and --deploy-key.
func addB(t *testing.T, f *fx, h *fakeHost, key string) (string, error) {
	t.Helper()
	o, err := Parse([]string{"--add", "--instance", "app-b", "--repo", sharedURL, "--repo-dir", "app-b", "--deploy-key", key, "--apply", "/usr/local/lib/example-apply"})
	if err != nil {
		t.Fatal(err)
	}
	out := &syncBuf{}
	o.EtcDir, o.ListenerGroup, o.Out, o.Now = f.etc, f.o.ListenerGroup, out, time.Now
	o.SSHKeygen = "/nonexistent/ssh-keygen" // no key may be made
	o.RemoteWait, o.RemoteEvery, o.Probe = 20*time.Second, 100*time.Millisecond, h.probe
	err = Run(context.Background(), o)
	return out.String(), err
}

func TestBootstrapRepoDirAndSharedDeployKey(t *testing.T) {
	f, h, log := firstOfTwo(t)
	key := filepath.Join(f.etc, "app-a.key")
	out, err := addB(t, f, h, key)
	if err != nil {
		t.Fatalf("bootstrap app-b: %v\n%s", err, out)
	}
	uid := uint32(os.Geteuid())
	a, err := config.Load(f.etc, "app-a", uid)
	if err != nil {
		t.Fatal(err)
	}
	b, err := config.Load(f.etc, "app-b", uid)
	if err != nil {
		t.Fatal(err)
	}
	if a.Repo.Dir != "app-a" || b.Repo.Dir != "app-b" || a.Repo.DeployKey != key || b.Repo.DeployKey != key || a.Repo.URL != b.Repo.URL {
		t.Fatalf("configs: a %+v, b %+v", a.Repo, b.Repo)
	}
	if b.Repo.KnownHosts != filepath.Join(f.etc, "app-b.known_hosts") {
		t.Fatalf("each instance has its own known hosts file: %s", b.Repo.KnownHosts)
	}
	if strings.Contains(out, "READ-ONLY") || strings.Contains(out, "ssh-ed25519 AAAAexample") || !strings.Contains(out, "it shares the deploy key "+key) {
		t.Fatalf("no new key may be shown:\n%s", out)
	}
	if _, err := os.Lstat(filepath.Join(f.etc, "app-b.key")); err == nil {
		t.Fatal("no key app-b.key may be made")
	}
	l, _ := os.ReadFile(log)
	if strings.Count(string(l), "args: -q -t ed25519") != 1 {
		t.Fatalf("ssh-keygen must run once, for app-a only:\n%s", l)
	}
	if got := f.listener().Instances; len(got) != 2 || got[1] != "app-b" {
		t.Fatalf("listener instances %v", got)
	}
}

func TestBootstrapSharedKeyThatTheHostRefusesFailsAtOnce(t *testing.T) {
	f, h, _ := firstOfTwo(t)
	h.key = "/nonexistent/other.key" // the git host does not know app-a.key
	start := time.Now()
	out, err := addB(t, f, h, filepath.Join(f.etc, "app-a.key"))
	if err == nil || !strings.Contains(err.Error(), "git cannot read the repo with the shared deploy key") || !strings.Contains(err.Error(), "Fix:") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if d := time.Since(start); d > 5*time.Second || len(h.tries) != 2 {
		t.Fatalf("one try and no wait: %s, %d tries", d, len(h.tries))
	}
	if strings.Contains(out, "waiting until git can read") {
		t.Fatalf("no waiting:\n%s", out)
	}
}

func TestBootstrapDeployKeyChecks(t *testing.T) {
	f := newFx(t)
	good := filepath.Join(f.etc, "shared.key")
	if err := os.WriteFile(good, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	open := filepath.Join(f.etc, "open.key")
	if err := os.WriteFile(open, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(open, 0o640)
	link := filepath.Join(f.etc, "link.key")
	_ = os.Symlink(good, link)
	for _, c := range []struct{ url, dir, key, want string }{
		{sharedURL, "", "hunter2.key", "not an absolute path"},
		{sharedURL, "", filepath.Join(f.etc, "missing.key"), "no such file"},
		{sharedURL, "", open, "chmod 600"},
		{sharedURL, "", link, "a symlink is refused"},
		{f.r.Bare, "", good, "a local repo needs no key"},
		{sharedURL, "../x", good, "--repo-dir"},
		{sharedURL, "/abs", good, "--repo-dir"},
		{sharedURL, "a/.git", good, "--repo-dir"},
	} {
		f.o.Instances = []Instance{{Name: "app-b", URL: c.url, Branch: "main", Dir: c.dir, DeployKey: c.key, Apply: "/usr/local/lib/example-apply"}}
		if err := f.o.check(); err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%+v: err = %v", c, err)
		}
	}
	f.o.Instances = []Instance{{Name: "app-b", URL: sharedURL, Branch: "main", Dir: "apps/app-b", DeployKey: good, Apply: "/usr/local/lib/example-apply"}}
	if err := f.o.check(); err != nil {
		t.Fatalf("good: %v", err)
	}
}

func TestBootstrapKeptConfigKeepsItsDirAndKey(t *testing.T) {
	f, h, _ := firstOfTwo(t)
	key := filepath.Join(f.etc, "app-a.key")
	if out, err := addB(t, f, h, key); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	o, _ := Parse([]string{"--add", "--instance", "app-b", "--repo", sharedURL, "--repo-dir", "other", "--apply", "/usr/local/lib/example-apply"})
	o.EtcDir, o.ListenerGroup, o.Out, o.Probe = f.etc, f.o.ListenerGroup, &syncBuf{}, h.probe
	if err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), "keeps its folder") {
		t.Fatalf("another --repo-dir for a kept config: %v", err)
	}
	// The key of the config may be a pasted key: it is not in the text.
	c := &config.Instance{Path: "/etc/pullgate/app-b.toml"}
	c.Repo.DeployKey = "QQQQ-made-up"
	if err := keptMatches(Instance{Name: "app-b", DeployKey: key}, c); err == nil || !strings.Contains(err.Error(), "another deploy key") || strings.Contains(err.Error(), "QQQQ") {
		t.Fatalf("another --deploy-key for a kept config: %v", err)
	}
}

func TestParseRepoDirAndDeployKey(t *testing.T) {
	o, err := Parse([]string{"--instance", "app-b", "--repo", sharedURL, "--repo-dir", "app-b", "--deploy-key", "/etc/pullgate/app-a.key"})
	if err != nil || o.Instances[0].Dir != "app-b" || o.Instances[0].DeployKey != "/etc/pullgate/app-a.key" {
		t.Fatalf("%+v %v", o, err)
	}
	if _, err := Parse([]string{"--repo-dir", "x"}); err == nil {
		t.Fatal("--repo-dir before --instance")
	}
	if !strings.Contains(Usage, "--repo-dir DIR") || !strings.Contains(Usage, "--deploy-key FILE") {
		t.Fatal(Usage)
	}
}
