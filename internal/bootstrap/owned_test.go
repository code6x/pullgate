package bootstrap

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/owned"
	"github.com/code6x/pullgate/internal/testgit"
)

func TestBootstrapRecordsOwnedFiles(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen required")
	}
	f := newSetupFx(t)
	hosts := filepath.Join(f.etc, "example-host-keys")
	fixture := base64.StdEncoding.EncodeToString([]byte("host key fixture"))
	if err := os.WriteFile(hosts, []byte("git.example.com ssh-ed25519 "+fixture+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.o.Instances[0].URL = "git@git.example.com:example/config-repo.git"
	f.o.Instances[0].KnownHosts = hosts
	f.o.Probe = func(context.Context, string, string, string, string) error { return nil }
	if err := f.pair(); err != nil {
		t.Fatal(err)
	}
	s := f.o.Setup
	entries, err := owned.Load(s.StateDir, s.UID)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"listener.toml", "bot-token", "config-repo.key", "config-repo.known_hosts"} {
		hashFile := owned.FileHash
		if name == "listener.toml" {
			hashFile = owned.ListenerFileHash
		}
		hash, err := hashFile(filepath.Join(f.etc, name), s.UID)
		if err != nil || hash != entries[name] {
			t.Fatalf("incorrect baseline for %s: %v", name, err)
		}
	}
	if len(entries) != 5 || entries["config-repo.toml"] != config.ModeAsk {
		t.Fatal("baseline does not contain only the expected files and mode")
	}
	path := filepath.Join(s.StateDir, owned.Filename)
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("baseline must be private: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil || bytes.Contains(b, []byte(token)) || bytes.Contains(b, []byte("PRIVATE KEY")) {
		t.Fatal("could not read baseline safely")
	}
}

func TestAddDoesNotAcceptListenerDrift(t *testing.T) {
	f := newSetupFx(t)
	if err := f.pair(); err != nil {
		t.Fatal(err)
	}
	s := f.o.Setup
	ctx := context.Background()
	gid, err := f.o.listenerGID()
	if err != nil {
		t.Fatal(err)
	}
	add := func() error {
		return f.o.withUpdateLock(ctx, func() error { return f.o.addInstances(gid) })
	}
	f.o.Instances = []Instance{{Name: "example-app"}}
	if err := add(); err != nil {
		t.Fatal(err)
	}
	entries, err := owned.Load(s.StateDir, s.UID)
	if err != nil {
		t.Fatal(err)
	}
	path := f.o.listenerPath()
	b, err := os.ReadFile(path)
	if h, herr := owned.ListenerHash(b); err != nil || herr != nil || h != entries["listener.toml"] {
		t.Fatal("--add did not update the listener baseline")
	}
	// The owner may edit [updates] by hand: --add keeps working.
	b = append(b, "\n[updates]\ncheck = false\n"...)
	if err := os.WriteFile(path, b, 0o640); err != nil {
		t.Fatal(err)
	}
	f.o.Instances = []Instance{{Name: "example-web"}}
	if err := add(); err != nil {
		t.Fatalf("--add refused an [updates] edit: %v", err)
	}
	if b, err = os.ReadFile(path); err != nil || !bytes.Contains(b, []byte("check = false")) {
		t.Fatal("--add lost the [updates] edit")
	}
	if entries, err = owned.Load(s.StateDir, s.UID); err != nil {
		t.Fatal(err)
	}
	f.o.Instances = []Instance{{Name: "example-api"}}
	if err := os.WriteFile(path, append([]byte("x_outside = 1\n"), b...), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := add(); err == nil || !strings.Contains(err.Error(), "Fix:") {
		t.Fatal("--add accepted a changed listener config")
	}
	after, err := owned.Load(s.StateDir, s.UID)
	if err != nil || after["listener.toml"] != entries["listener.toml"] ||
		after["bot-token"] != entries["bot-token"] {
		t.Fatal("--add changed the baseline after refusing drift")
	}
}

// TestKeyMadeIsRecorded: a key that is there is recorded only when
// pullgate add made it for its question (KeyMade).
func TestKeyMadeIsRecorded(t *testing.T) {
	for _, made := range []bool{false, true} {
		f := newSetupFx(t)
		key := filepath.Join(f.etc, "config-repo.key")
		if err := os.WriteFile(key, []byte("PRIVATE\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(key+".pub", []byte("ssh-ed25519 AAAA pullgate-config-repo\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.o.KeyMade = made
		if err := os.MkdirAll(f.o.Setup.StateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := f.o.deployKey(context.Background(), Instance{Name: "config-repo"}, key); err != nil {
			t.Fatal(err)
		}
		s := f.o.Setup
		entries, err := owned.Load(s.StateDir, s.UID)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := entries["config-repo.key"]; ok != made {
			t.Fatalf("KeyMade %v: recorded %v", made, ok)
		}
		// No message is tried for a key that this run did not make.
		if strings.Contains(f.out.String(), "Telegram") {
			t.Fatalf("KeyMade %v: the key was sent\n%s", made, f.out.String())
		}
	}
}

// TestAddDriftStopsBeforeTheSetup: a listener.toml that differs from the
// baseline stops the checks before the question of pullgate add, and a
// bootstrap --add, before the recipe's setup runs.
func TestAddDriftStopsBeforeTheSetup(t *testing.T) {
	for name, run := range map[string]func(*Options) error{
		"preflight": func(o *Options) error { _, err := Preflight(context.Background(), o); return err },
		"run":       func(o *Options) error { return Run(context.Background(), o) },
	} {
		f := newRecipeFx(t, recipeFiles(), "--add")
		f.o.TokenStdin, f.o.APIURL = false, DefaultAPI
		f.paired()
		dir := f.o.Setup.StateDir
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := owned.Save(dir, map[string]string{"listener.toml": strings.Repeat("0", 64)}); err != nil {
			t.Fatal(err)
		}
		if err := run(f.o); err == nil || !strings.Contains(err.Error(), "differs from what bootstrap recorded") {
			t.Fatalf("%s: %v", name, err)
		}
		for _, p := range []string{filepath.Join(f.etc, "config-repo.toml"), filepath.Join(f.o.Fetcher.Dir, "..", "setup.out"), f.versionDir()} {
			if _, err := os.Lstat(p); err == nil {
				t.Fatalf("%s: %s was written", name, p)
			}
		}
	}
}

// TestAddRefusesALinkedStateFolder: the check of the baseline writes
// nothing behind a state folder that is a link.
func TestAddRefusesALinkedStateFolder(t *testing.T) {
	f := newRecipeFx(t, recipeFiles(), "--add")
	f.o.TokenStdin, f.o.APIURL = false, DefaultAPI
	f.paired()
	target := t.TempDir()
	link := filepath.Join(testgit.PrivateDir(t), "state")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	f.o.Setup.StateDir = link
	if _, err := Preflight(context.Background(), f.o); err == nil {
		t.Fatal("a linked state folder must be refused")
	}
	if es, err := os.ReadDir(target); err != nil || len(es) != 0 {
		t.Fatalf("something was written behind the link: %v %v", es, err)
	}
}

// The group owns listener.toml: 4294967296 would be root's group.
func TestTheListenerGroupIsInRange(t *testing.T) {
	old := lookupGroup
	t.Cleanup(func() { lookupGroup = old })
	for gid, good := range map[string]bool{"1000": true, "4294967296": false, "4294967295": false, "-1": false} {
		lookupGroup = func(name string) (*user.Group, error) { return &user.Group{Name: name, Gid: gid}, nil }
		o := &Options{ListenerGroup: "pullgate"}
		if n, err := o.listenerGID(); (err == nil) != good || (!good && (n != 0 || !strings.Contains(err.Error(), config.FixID))) {
			t.Errorf("gid %s: %d %v", gid, n, err)
		}
	}
}
