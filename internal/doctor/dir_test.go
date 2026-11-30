package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// Two instances on one repo, each with its own folder, share one deploy
// key (code6x/pullgate#78): doctor passes for both, and notes the key.
func TestTwoInstancesShareOneKey(t *testing.T) {
	f := newFix(t)
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	b := f.base
	key := filepath.Join(b, "etc/shared.key")
	f.write("etc/shared.key", "x\n", 0o600)
	const url = "git@github.com:example-org/config-repo.git"
	for _, n := range []string{name, "app-b"} {
		f.write("etc/"+n+".known_hosts", "github.com ssh-ed25519 AAAA\n", 0o600)
		f.write("etc/"+n+".toml", fmt.Sprintf(`[repo]
url = %q
branch = "main"
dir = %q
deploy_key = %q
known_hosts = %q

[commands]
apply = [%q]
check_user = %q

[listener]
user = %q
`, url, n, key, filepath.Join(b, "etc/"+n+".known_hosts"), filepath.Join(b, "bin/apply.sh"), u.Username, u.Username), 0o600)
	}
	lt, err := os.ReadFile(filepath.Join(b, "etc/listener.toml"))
	if err != nil {
		t.Fatal(err)
	}
	f.write("etc/listener.toml", strings.Replace(string(lt), fmt.Sprintf("instances = [%q]", name), fmt.Sprintf("instances = [%q, \"app-b\"]", name), 1), 0o600)
	f.enabled["pullgate-run@app-b.timer"] = "enabled"
	// What the first run of app-b makes.
	sp := spool.Dirs{Base: filepath.Join(b, "spool"), Name: "app-b"}
	if err := sp.Ensure(f.o.UID, spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	sd := state.Dir{Path: filepath.Join(b, "state", "app-b")}
	if err := sd.Ensure(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{sd.Repo(), sd.Trees()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Chmod(sd.Trees(), 0o711)
	if err := sd.Save(&state.State{}); err != nil {
		t.Fatal(err)
	}
	var probed []string
	f.o.Remote = func(_ context.Context, cfg *config.Instance, _ uint32) error {
		probed = append(probed, cfg.Name)
		if cfg.Repo.DeployKey != key || cfg.Repo.URL != url {
			return errors.New("Permission denied (publickey)")
		}
		return nil
	}
	if n := f.run(); n != 0 {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	out := f.out.String()
	for _, w := range []string{
		"ok       instance " + name + ": it acts only on the folder " + name + " of the repo",
		"ok       instance app-b: it acts only on the folder app-b of the repo",
		"note     deploy key: " + key + " is shared by the instances " + name + ", app-b",
		"All checks passed",
	} {
		if !strings.Contains(out, w) {
			t.Errorf("no %q:\n%s", w, out)
		}
	}
	if len(probed) != 2 {
		t.Fatalf("git is checked for both instances: %v", probed)
	}
}
