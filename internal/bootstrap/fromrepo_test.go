package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/hostfolder"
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
apply = ["/usr/local/sbin/apply-a"]
[[sink]]
name = "web"
plugin = "code6x.pullgate/sink-http"
secret_file = "/etc/pullgate/a.hooks-secret"
[sink.settings]
url = "https://hooks.example.com/x"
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
	o.Setup = &Setup{ListenerUser: "pullgate"}
	names, err := o.userNames()
	if err != nil || !slices.Contains(names, "pullgate") || !slices.Contains(names, "pullgate-second") || !slices.Contains(names, "pullgate-sink") || slices.Contains(names, "root") {
		t.Fatalf("the users: %v %v", names, err)
	}
	if got := o.folderChannels(); !slices.Equal(got, []string{"pullgate-channel@second.service"}) {
		t.Fatalf("the channel units: %v", got)
	}
	err = o.missingFiles()
	if err == nil {
		t.Fatal("the missing files must stop the run")
	}
	for _, p := range []string{"/etc/pullgate/second.token", "/etc/pullgate/heartbeat", "/etc/pullgate/a.hooks-secret", "/usr/local/sbin/apply-a", "/usr/local/sbin/host-check"} {
		if !strings.Contains(f.out.String(), "MISSING  "+p+" (") {
			t.Errorf("%s is not named:\n%s", p, f.out.String())
		}
	}
	o.plan()
	for _, w := range []string{`host check, on a timer with no tap: ["/usr/local/sbin/host-check"]`, "owner: ID 42 on the channel telegram, may update pullgate"} {
		if !strings.Contains(f.out.String(), w) {
			t.Errorf("the plan has no %q:\n%s", w, f.out.String())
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
	err := o.writeFolderConfig(context.Background(), &o.folder.Instances[0])
	if err == nil || !strings.Contains(err.Error(), "another program") {
		t.Fatalf("%v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != "other\n" {
		t.Fatalf("the file changed: %s", b)
	}
}
