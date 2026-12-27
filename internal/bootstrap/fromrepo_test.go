package bootstrap

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/hostfolder"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/source"
)

func TestParseFromRepo(t *testing.T) {
	o, err := Parse([]string{"--from-repo", "git@github.com:example/host-repo.git", "--repo-dir", "hosts/a", "--branch", "live", "--allow-auto", "x", "--commit", "abc"})
	if err != nil || o.FromRepo == "" || o.hostRepo.URL != o.FromRepo || o.hostRepo.Dir != "hosts/a" || o.hostRepo.Branch != "live" || !slices.Equal(o.AllowAuto, []string{"x"}) || o.Commit != "abc" {
		t.Fatalf("%v %+v", err, o)
	}
	if o, err = Parse([]string{"--from-repo", "x"}); err != nil || o.hostRepo.Dir != DefaultRepoDir || o.hostRepo.Branch != "main" {
		t.Fatalf("the defaults: %v %+v", err, o)
	}
	for _, args := range [][]string{
		{"--repo-dir", "a"},
		{"--branch", "a", "--instance", "a", "--repo", "b"},
		{"--from-repo", "x", "--repo", "b"},
		{"--from-repo", "x", "--apply", "/b"},
		{"--commit", "x", "--instance", "a", "--repo", "b"},
		{"--allow-auto", "a", "--instance", "a", "--repo", "b"},
	} {
		if _, err := Parse(args); err == nil {
			t.Errorf("%v must be refused", args)
		}
	}
}

func TestCheckFromRepo(t *testing.T) {
	const url = "git@github.com:example/host-repo.git"
	sha := strings.Repeat("a", 40)
	for _, c := range []struct {
		args []string
		want string // "" is good
	}{
		{[]string{"--from-repo", url}, ""},
		{[]string{"--from-repo", url, "--commit", sha}, ""},
		{[]string{"--from-repo", url, "--commit", "main"}, "--commit"},
		{[]string{"--from-repo", url, "--repo-dir", "../x"}, "--repo-dir"},
		{[]string{"--from-repo", url, "--branch", "-x"}, "--branch"},
		{[]string{"--from-repo", url, "--add"}, "leave out"},
		{[]string{"--from-repo", url, "--manager"}, "leave out"},
		{[]string{"--from-repo", url, "--recipe", "x"}, "leave out"},
		{[]string{"--from-repo", url, "--bundle", "x"}, "leave out"},
		{[]string{"--from-repo", url, "--api-url", "https://192.0.2.1"}, "--api-url"},
		{[]string{"--from-repo", url, "--deploy-key", "key"}, "--deploy-key"},
		{[]string{"--from-repo", "https://user:pw@git.example.com/x"}, "--from-repo"},
		{[]string{"--from-repo", "git@git.example.com:x.git"}, "--known-hosts"},
		{[]string{"--from-repo", "/srv/x.git", "--known-hosts", "x"}, "a local repo needs no key"},
	} {
		o, err := Parse(c.args)
		if err != nil {
			t.Fatal(err)
		}
		o.EtcDir, o.Setup = t.TempDir(), &Setup{}
		err = o.checkFromRepo()
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.args, err, c.want)
		}
		if err != nil && strings.Contains(err.Error(), "pw") {
			t.Errorf("%v: the error shows the password", c.args)
		}
	}
}

// The known hosts of a run with another git host are not taken.
func TestCheckFromRepoOldKnownHosts(t *testing.T) {
	for known, ok := range map[string]bool{GitHubKnownHosts: false, "git.example.com ssh-ed25519 AAAA\n": true} {
		o, err := Parse([]string{"--from-repo", "git@git.example.com:x.git"})
		if err != nil {
			t.Fatal(err)
		}
		o.EtcDir, o.Setup = t.TempDir(), &Setup{}
		if err := os.WriteFile(filepath.Join(o.EtcDir, hostRepoName+".known_hosts"), []byte(known), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := o.checkFromRepo(); (err == nil) != ok {
			t.Errorf("%s: %v", known, err)
		}
	}
}

func TestConfirm(t *testing.T) {
	for in, ok := range map[string]bool{"yes\n": true, "y\n": false, "\n": false, "": false, "no\n": false} {
		o, err := Parse([]string{"--from-repo", "x"})
		if err != nil {
			t.Fatal(err)
		}
		o.Stdin = strings.NewReader(in)
		if err := o.confirm(context.Background()); (err == nil) != ok {
			t.Errorf("%q: %v", in, err)
		}
	}
}

// folderOf parses a folder with two channels, a sink and a local repo.
func folderOf(t *testing.T) *hostfolder.Folder {
	t.Helper()
	f, errs := hostfolder.Parse(map[string][]byte{
		"listener.toml": []byte(`instances = ["a"]
[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
[channel.settings]
chat_id = 42
[[channel]]
name = "second"
plugin = "code6x.pullgate/channel-telegram"
secret_file = "/etc/pullgate/second.token"
[channel.settings]
chat_id = 43
[[approver]]
name = "owner"
channel = "telegram"
id = "42"
update = true
[host_check]
command = ["/usr/local/sbin/host-check"]
heartbeat_url_file = "/etc/pullgate/heartbeat"
`),
		"a.toml": []byte(`[repo]
url = "/srv/a.git"
[commands]
apply = ["/usr/local/sbin/apply-\u001b[2Ja"]
check = ["/bin/sh", "-c", "id"]
drift = ["/bin/true"]
reboot = ["/bin/true"]
health = ["/bin/true"]
check_user = "example-old"
[limits]
allow_older = true
[[sink]]
name = "web"
plugin = "code6x.pullgate/sink-http"
secret_file = "/etc/pullgate/a.hooks-secret"
[sink.settings]
url = "https://hooks.example.com/x"
`),
		"plugins.toml": []byte(`[[plugin]]
id = "example.tools/verify"
type = "verifier"
path = "/usr/local/lib/example/verify"
version = "1"
sha256 = "` + strings.Repeat("0a", 32) + `"
user = "root"
env = ["BASH_ENV=/x"]
`),
	}, hostfolder.Options{})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	return f
}

func TestFolderUsersUnitsAndMissingFiles(t *testing.T) {
	f := newFx(t)
	o := f.o
	o.folder = folderOf(t)
	o.Setup = &Setup{ListenerUser: "pullgate", UnitDir: t.TempDir()}
	names, err := o.userNames()
	if err != nil || !slices.Contains(names, "pullgate") || !slices.Contains(names, "pullgate-second") || !slices.Contains(names, "pullgate-sink") || slices.Contains(names, "root") {
		t.Fatalf("the users: %v %v", names, err)
	}
	now, later := o.folderUnits()
	if !slices.Equal(now, []string{"pullgate-channel@second.service", "pullgate-drift@a.timer"}) || !slices.Equal(later, []string{"pullgate-boot@a.service"}) {
		t.Fatalf("the units: %v %v", now, later)
	}
	err = o.missingFiles()
	if err == nil {
		t.Fatal("the missing files must stop the run")
	}
	for _, p := range []string{
		`"/etc/pullgate/second.token" (the secret of the channel second, mode 0600; the owner is pullgate-second)`,
		`"/etc/pullgate/heartbeat" (the heartbeat URL, mode 0600; the owner is root)`,
		`"/etc/pullgate/a.hooks-secret" (the secret of the sink web of a, mode 0600; the owner is pullgate-sink)`,
		`"/usr/local/sbin/apply-\x1b[2Ja" (`, `"/usr/local/sbin/host-check" (`, `"/usr/local/lib/example/verify" (`,
	} {
		if !strings.Contains(f.out.String(), "MISSING  "+p) {
			t.Errorf("%s is not named:\n%s", p, f.out.String())
		}
	}
	// The unit of a channel with secret_file waits for another file, until a
	// drop-in says that it does not.
	drop := filepath.Join(o.Setup.UnitDir, "pullgate-channel@second.service.d", "secret-file.conf")
	if !strings.Contains(f.out.String(), "MISSING  \""+drop) {
		t.Errorf("the drop-in is not named:\n%s", f.out.String())
	}
	if err := os.MkdirAll(filepath.Dir(drop), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(drop, []byte("[Service]\nLoadCredential = \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := len(f.out.String())
	if err := o.missingFiles(); err == nil || strings.Contains(f.out.String()[before:], drop) {
		t.Errorf("the drop-in is there: %v\n%s", err, f.out.String())
	}
	// systemd reads the drop-ins by their file name, from both folders: the
	// last line counts, in [Service] only.
	all := filepath.Join(o.Setup.UnitDir, "pullgate-channel@.service.d")
	if err := os.MkdirAll(all, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		file, conf string
		want       bool
	}{
		{"z.conf", "[Service]\nLoadCredential=secret:/etc/pullgate/x\n", false},
		{"a.conf", "[Service]\nLoadCredential=secret:/etc/pullgate/x\n", true},
		{"z.conf", "[Service]\nLoadCredential=\nLoadCredential=secret:/etc/pullgate/x\n", false},
		{"z.conf", "[Service]\nLoadCredential=secret:/etc/pullgate/x\nLoadCredential=\n", true},
		// The folder of the unit itself wins over the one of the template.
		{"secret-file.conf", "[Service]\nLoadCredential=secret:/etc/pullgate/x\n", true},
	} {
		p := filepath.Join(all, c.file)
		if err := os.WriteFile(p, []byte(c.conf), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := o.noCredential("second"); got != c.want {
			t.Errorf("%s %q: got %v", c.file, c.conf, got)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(all, "x.conf"), []byte("[Unit]\nLoadCredential=\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if o.noCredential("other") {
		t.Error("a line of another section counts")
	}
	// A key of the folder that replaces the one of GitHub. The case of the
	// name is no way around the mark.
	in := &o.folder.Instances[0]
	in.Config.Repo.URL = "git@GitHub.com:example/a.git"
	other := filepath.Join(t.TempDir(), "k")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", other).CombinedOutput(); err != nil {
		t.Skipf("ssh-keygen: %v %s", err, out)
	}
	pub, err := publicKey(other)
	if err != nil {
		t.Fatal(err)
	}
	in.KnownHosts = []byte("github.com " + pub + "\n" + GitHubKnownHosts)
	in.Recipe = &hostfolder.Recipe{Src: recipe.Source{Owner: "example-org", Repo: "example-recipe", Version: "1.2.3"}}
	o.oldUsers = map[string]bool{"example-old": true, "example-plugin": true}
	o.folder.Catalog.Find("example.tools/verify").Users = map[string]string{"verify": "example-plugin"}
	if err := o.plan(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.out.String(), "\x1b") {
		t.Error("a control character reached the terminal")
	}
	for _, w := range []string{
		`host check, as root on a timer with no tap: ["/usr/local/sbin/host-check"]`,
		`check, on each new commit BEFORE your tap, as example-old (⚠ this user was on the host before): ["/bin/sh" "-c" "id"]`,
		`⚠ its environment: ["BASH_ENV=/x"]`, "plugin example.tools/verify (verifier) ⚠ AS ROOT", "approval level: chat.",
		"⚠ allow_older", "that GitHub publishes: ssh-ed25519 SHA256:", "host key of the git host: ssh-ed25519 " + GitHubFingerprint,
		o.EtcDir + "-recipes/a is not on this host", `the program "/usr/local/sbin/apply-\x1b[2Ja" is not on this host`,
		"⚠ AS ROOT as example-plugin (⚠ this user was on the host before)", "⚠ [watch] is empty",
		`secret_file = "/etc/pullgate/a.hooks-secret"`, `env = ["BASH_ENV=/x"]`, "allow_older = true", // every setting of the files
		"owner: ID 42 on the channel telegram, may update pullgate"} {
		if !strings.Contains(f.out.String(), w) {
			t.Errorf("the plan has no %q:\n%s", w, f.out.String())
		}
	}
}

func TestOldUser(t *testing.T) {
	if err := oldUser("example", "999"); err != nil {
		t.Error(err)
	}
	for _, uid := range []string{"0", "1000", "65534", "x"} {
		if err := oldUser("example", uid); err == nil || !strings.Contains(err.Error(), "the account of a person") {
			t.Errorf("%s: %v", uid, err)
		}
	}
}

// The config and the recipe record of an instance count as one: when another
// program changed one of them since the look, neither is written.
func TestFolderInstanceSame(t *testing.T) {
	oldR := recipe.InstanceRecord{Repo: "example-org/example-recipe", Version: "1.2.3"}
	newR := oldR
	newR.Version = "1.2.4"
	enc := func(r recipe.InstanceRecord) string { return string(r.Encode()) }
	for name, c := range map[string]struct {
		pending bool                   // there was no config at the look
		was     *recipe.InstanceRecord // the record at the look
		record  string                 // now; "" is none
		config  string                 // now; "same" is the one of the folder
		ok      bool
	}{
		"nothing there":              {true, nil, "", "", true},
		"all the same":               {false, &oldR, enc(oldR), "same", true},
		"only the config, as before": {false, nil, "", "same", true},
		"a newer record":             {false, &oldR, enc(newR), "same", false},
		"a new record":               {true, nil, enc(newR), "", false},
		"the record is gone":         {false, &oldR, "", "same", false},
		"the record is not readable": {false, &oldR, "version =", "same", false},
		"another config":             {false, &oldR, enc(oldR), "other", false},
		"the config is gone":         {false, &oldR, enc(oldR), "", false},
	} {
		t.Run(name, func(t *testing.T) {
			o := newFx(t).o
			o.folder = folderOf(t)
			n := o.folder.Instances[0].Name
			o.folderRecords = map[string]*recipe.InstanceRecord{}
			if c.was != nil {
				o.folderRecords[n] = c.was
			}
			if c.config == "same" {
				c.config = string(o.folder.Files[n+".toml"])
			}
			for p, text := range map[string]string{o.instanceConfig(n): c.config, recipe.RecordPath(o.EtcDir, n): c.record} {
				if text == "" {
					continue
				}
				if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := o.instanceSame(n, map[string]bool{n + ".toml": c.pending}); (err == nil) != c.ok || err != nil && !strings.Contains(err.Error(), "another program") {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// The record of the host names the recipe of the folder only when the release
// source, its base and the file are the same. A manager records a GitHub
// release without its URL.
func TestSameRecipeFile(t *testing.T) {
	const base, file = "https://github.com", "example_1.2.3_recipe.tar.gz"
	src := func(s recipe.Source, err error) recipe.Source {
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	release := base + "/example-org/example-recipe/releases/download/v1.2.3/"
	url := src(recipe.ParseURL(release + file))
	named := src(recipe.NewSource("example.tools/source-folder", "https://files.example.com/a", "example-org/example-recipe", "1.2.3", file))
	for name, c := range map[string]struct {
		rec  recipe.InstanceRecord
		want recipe.Source
		ok   bool
	}{
		"the URL":              {recipe.InstanceRecord{URL: release + file, File: file}, url, true},
		"a manager, no URL":    {recipe.InstanceRecord{Source: source.GitHub, Base: base, File: file}, url, true},
		"another file":         {recipe.InstanceRecord{URL: release + "other_1.2.3_recipe.tar.gz", File: "other_1.2.3_recipe.tar.gz"}, url, false},
		"another source":       {recipe.InstanceRecord{Source: "example.tools/source-folder", Base: base, File: file}, url, false},
		"no URL, another file": {recipe.InstanceRecord{Source: source.GitHub, Base: base, File: "other_1.2.3_recipe.tar.gz"}, url, false},
		"a bad URL":            {recipe.InstanceRecord{URL: "https://example.com/x", File: file}, url, false},
		"the source":           {recipe.InstanceRecord{Source: named.Plugin, Base: named.Base, File: file}, named, true},
		"another base":         {recipe.InstanceRecord{Source: named.Plugin, Base: "https://files.example.com/b", File: file}, named, false},
		"a URL, not a source":  {recipe.InstanceRecord{URL: release + file, File: file}, named, false},
	} {
		if got := sameRecipeFile(&c.rec, c.want); got != c.ok {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// A file that another program writes while bootstrap runs stays.
func TestFolderWriteKeepsAnotherFile(t *testing.T) {
	f := newFx(t)
	o := f.o
	o.folder = folderOf(t)
	p := filepath.Join(o.EtcDir, "a.toml")
	if err := os.WriteFile(p, []byte("other\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := o.writeFolderInstance(context.Background(), &o.folder.Instances[0], nil, map[string]bool{"a.toml": true})
	if err == nil || !strings.Contains(err.Error(), "another program") {
		t.Fatalf("%v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != "other\n" {
		t.Fatalf("the file changed: %s", b)
	}
	// The key of the host repo is copied only to a free place. A .pub file
	// that a stopped run left is no other program.
	from := filepath.Join(o.EtcDir, "host.key")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", from).CombinedOutput(); err != nil {
		t.Skipf("ssh-keygen: %v %s", err, out)
	}
	pub, err := publicKey(from)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, body string
		ok         bool
	}{{"b.key", "other\n", false}, {"c.key.pub", "other\n", false}, {"d.key.pub", pub + "\n", true}} {
		if err := os.WriteFile(filepath.Join(o.EtcDir, c.name), []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		err := o.copyKey(context.Background(), from, filepath.Join(o.EtcDir, strings.TrimSuffix(c.name, ".pub")))
		if (err == nil) != c.ok || err != nil && !strings.Contains(err.Error(), "another program") {
			t.Errorf("%s: %v", c.name, err)
		}
	}

}
