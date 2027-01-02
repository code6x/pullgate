//go:build unix

package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/testgit"
)

func TestMain(m *testing.M) {
	syscall.Umask(0o077)
	os.Exit(m.Run())
}

const good = `
[repo]
url = "ssh://git@git.example.com/owner/config-repo.git"
deploy_key = "/etc/pullgate/x.key"
known_hosts = "/etc/pullgate/x.known_hosts"
[commands]
apply = ["/usr/local/sbin/install-config"]
`

func write(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	d := testgit.PrivateDir(t)
	if err := os.WriteFile(filepath.Join(d, "x.toml"), []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(d, "x.toml"), mode); err != nil {
		t.Fatal(err)
	}
	return d
}

func uid() uint32 { return uint32(os.Geteuid()) }

func TestDefaults(t *testing.T) {
	c, err := Load(write(t, good, 0o600), "x", uid())
	if err != nil {
		t.Fatal(err)
	}
	if c.Mode != "ask" || c.OnFailure != "pause" || c.Limits.QuestionsPerDay != 10 || c.Limits.MaxFailedTries != 1 ||
		c.Limits.ApprovalTTL.Hours() != 12 || c.Limits.AllowOlder || c.Limits.Settle.Duration != 0 || c.Limits.ReaskAfter.Duration != 0 || c.Commands.CheckUser != DefaultCheckUser {
		t.Fatalf("defaults: %+v", c)
	}
}

func TestRefused(t *testing.T) {
	cases := map[string]string{
		"unknown key":                      good + "\n[limits]\nquestions = 3\n",
		"bad mode":                         `mode = "yes"` + good,
		"bad on_failure":                   `on_failure = "retry"` + good,
		"relative program":                 strings.Replace(good, "/usr/local/sbin/install-config", "install-config", 1),
		"no apply":                         strings.Replace(good, `apply = ["/usr/local/sbin/install-config"]`, "", 1),
		"check_user root":                  good + "check_user = \"root\"\n",
		"summary_required with no summary": good + "summary_required = true\n",
		"https url":                        strings.Replace(good, "ssh://", "https://", 1),
		"url as option":                    strings.Replace(good, "ssh://git@git.example.com/owner/config-repo.git", "--upload-pack=x", 1),
		"branch option":                    good + "[repo]\n",
		"ttl too long":                     good + "[limits]\napproval_ttl = \"200h\"\n",
		"settle too long":                  good + "[limits]\nsettle = \"200h\"\n",
		"settle below 0":                   good + "[limits]\nsettle = \"-1m\"\n",
		"reask below 0":                    good + "[limits]\nreask_after = \"-1h\"\n",
		"absolute watch path":              good + "[watch]\npaths = [\"/etc/x\"]\n",
		"host html":                        `host = "<b>"` + good,
		"key in upper case":                `Mode = "auto"` + "\n" + good,
		"table in upper case":              good + "[Limits]\nsettle = \"0\"\n",
		"dir absolute":                     strings.Replace(good, "[commands]", "dir = \"/srv/app\"\n[commands]", 1),
		"dir with ..":                      strings.Replace(good, "[commands]", "dir = \"app/../etc\"\n[commands]", 1),
		"dir with .git":                    strings.Replace(good, "[commands]", "dir = \"app/.git\"\n[commands]", 1),
		"dir with .GIT":                    strings.Replace(good, "[commands]", "dir = \".GIT\"\n[commands]", 1),
		"dir empty part":                   strings.Replace(good, "[commands]", "dir = \"app//x\"\n[commands]", 1),
		"dir ends in /":                    strings.Replace(good, "[commands]", "dir = \"app/\"\n[commands]", 1),
		"dir is .":                         strings.Replace(good, "[commands]", "dir = \".\"\n[commands]", 1),
		"dir as option":                    strings.Replace(good, "[commands]", "dir = \"-x\"\n[commands]", 1),
		"dir pathspec magic":               strings.Replace(good, "[commands]", "dir = \":(glob)*\"\n[commands]", 1),
	}
	for n, body := range cases {
		t.Run(n, func(t *testing.T) {
			if _, err := Load(write(t, body, 0o600), "x", uid()); err == nil {
				t.Fatal("must be refused")
			}
		})
	}
}

func TestSummaryRequiredKey(t *testing.T) {
	c, err := Load(write(t, good+"summary = [\"/usr/local/bin/x\"]\nsummary_required = true\n", 0o600), "x", uid())
	if err != nil || !c.Commands.SummaryRequired {
		t.Fatalf("summary_required: %+v %v", c.Commands, err)
	}
	if c, err := Load(write(t, good, 0o600), "x", uid()); err != nil || c.Commands.SummaryRequired {
		t.Fatalf("the default is false: %v", err)
	}
	_, err = Load(write(t, good+"summary_required = true\n", 0o600), "x", uid())
	if err == nil || !strings.Contains(err.Error(), "summary_required") || !strings.Contains(err.Error(), "Fix:") {
		t.Fatalf("the error names the key and the fix: %v", err)
	}
}

func TestRepoDir(t *testing.T) {
	for _, d := range []string{"app", "apps/example-app", "a.b_c-d"} {
		c, err := Load(write(t, strings.Replace(good, "[commands]", "dir = \""+d+"\"\n[commands]", 1), 0o600), "x", uid())
		if err != nil || c.Repo.Dir != d {
			t.Fatalf("dir %q: %v", d, err)
		}
	}
	_, err := Load(write(t, strings.Replace(good, "[commands]", "dir = \"app/../x\"\n[commands]", 1), 0o600), "x", uid())
	if err == nil || !strings.Contains(err.Error(), "[repo] dir") || !strings.Contains(err.Error(), "Fix:") {
		t.Fatalf("the error names the key and the fix: %v", err)
	}
}

func TestFileChecks(t *testing.T) {
	d := write(t, good, 0o666)
	if _, err := Load(d, "x", uid()); err == nil {
		t.Fatal("a config that others can write must be refused")
	}
	d = write(t, good, 0o600)
	if _, err := Load(d, "x", uid()+1); err == nil {
		t.Fatal("a config of another user must be refused")
	}
	if _, err := Load(d, "../x", uid()); err == nil {
		t.Fatal("a bad name must be refused")
	}
}

func TestGateFiles(t *testing.T) {
	d := testgit.PrivateDir(t)
	key := filepath.Join(d, "k")
	kh := filepath.Join(d, "kh")
	prog := filepath.Join(d, "apply")
	for _, p := range []string{key, kh, prog} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c := &Instance{Path: "x.toml", Repo: Repo{URL: "ssh://h/x", DeployKey: key, KnownHosts: kh}, Commands: Commands{Apply: []string{prog}}}
	if err := c.CheckGateFiles(uid()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(key, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := c.CheckGateFiles(uid()); err == nil {
		t.Fatal("a deploy key readable by group must be refused")
	}
	_ = os.Chmod(key, 0o600)
	if err := os.Chmod(prog, 0o722); err != nil {
		t.Fatal(err)
	}
	if err := c.CheckGateFiles(uid()); err == nil {
		t.Fatal("a program that others can write must be refused")
	}
	_ = os.Chmod(prog, 0o700)
	if err := os.Chmod(d, 0o777); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(d, 0o700) }()
	if err := c.CheckGateFiles(uid()); err == nil {
		t.Fatal("a directory above that others can write must be refused")
	}
}

// The paths of the two files for git: the rule of the fetch, and no more. A
// path that worked must not stop a gate after an update.
func TestGitFilePaths(t *testing.T) {
	d := testgit.PrivateDir(t)
	for _, n := range []string{"k", "kh", "a b"} {
		if err := os.WriteFile(filepath.Join(d, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	k, kh := d+"/k", d+"/kh"
	for _, c := range []struct {
		name, url, key, hosts string
		want                  string // in the error; "" is no error
	}{
		{"good", "ssh://h/x", k, kh, ""},
		{"two slashes", "ssh://h/x", d + "//k", d + "/./kh", ""},
		{"a local repo uses neither", "/srv/x.git", "pasted-secret", "pasted-secret", ""},
		{"no key", "ssh://h/x", "", kh, "needs deploy_key and known_hosts"},
		{"no known hosts", "ssh://h/x", k, "", "needs deploy_key and known_hosts"},
		{"a secret for the key", "ssh://h/x", "pasted-secret", kh, "[repo] deploy_key"},
		{"a secret for the known hosts", "ssh://h/x", k, "pasted-secret", "[repo] known_hosts"},
		{"a key with a space", "ssh://h/x", d + "/a b", kh, "no space"},
		{"known hosts with a space", "ssh://h/x", k, d + "/a b", "no space"},
		{"a key that is not there", "ssh://h/x", d + "/none", kh, "no such file"},
		{"known hosts that are not there", "ssh://h/x", k, d + "/none", "no such file"},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := &Instance{Name: "x", Path: "x.toml", Repo: Repo{URL: c.url, DeployKey: c.key, KnownHosts: c.hosts}}
			err := in.CheckGitFiles(uid())
			switch {
			case c.want == "" && err != nil:
				t.Fatal(err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("got %v, want %q", err, c.want)
			case err != nil && strings.Contains(err.Error(), "pasted-secret"):
				t.Fatal("the error shows the value")
			}
		})
	}
}

func TestListener(t *testing.T) {
	d := testgit.PrivateDir(t)
	tok := filepath.Join(d, "token")
	p := filepath.Join(d, "listener.toml")
	body := "token_file = \"" + tok + "\"\nowner_id = 1\nchat_id = 1\ninstances = [\"a\"]\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tok, []byte("1:abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadListener(p, uid())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.ReadToken(uid()); err != nil || got != "1:abc" {
		t.Fatalf("token: %v", err)
	}
	if err := os.Chmod(tok, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadToken(uid()); err == nil {
		t.Fatal("a token file that others can read must be refused")
	}
	if err := os.WriteFile(p, []byte(body+"api_url = \"http://api.example.com\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadListener(p, uid()); err == nil {
		t.Fatal("a plain http api_url must be refused")
	}
	// The token in the wrong place: no error quotes it.
	for _, v := range []string{"1234567:madeup", "madeup", "http://madeup/", "https:madeup", "//madeup"} {
		if err := os.WriteFile(p, []byte(body+"api_url = \""+v+"\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadListener(p, uid()); err == nil || strings.Contains(err.Error(), "madeup") || !strings.Contains(err.Error(), "api_url") || !strings.Contains(err.Error(), "Fix: ") {
			t.Fatalf("api_url = %q: want an error that does not quote it, got %v", v, err)
		}
	}
	if err := os.WriteFile(p, []byte("owner_id = 1\nchat_id = 1\ninstances = [\"a\"]\nowner = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadListener(p, uid()); err == nil {
		t.Fatal("an unknown key must be refused")
	}
}

// TestExamples checks that each example config is valid and sets
// on_failure itself: rollback for the config file, pause for ansible.
func TestExamples(t *testing.T) {
	for file, want := range map[string]string{
		"../../contrib/examples/config-file/config-repo.toml": OnFailureRollback,
		"../../contrib/examples/ansible/playbooks.toml":       OnFailurePause,
		"../../contrib/examples/manager/manager.toml":         OnFailurePause,
	} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "\non_failure = \""+want+"\"") {
			t.Errorf("%s must set on_failure = %q", file, want)
		}
		c := &Instance{Path: file}
		if err := decodeFile(file, c); err != nil {
			t.Fatal(err)
		}
		c.defaults()
		if err := c.validate(); err != nil {
			t.Errorf("%s: %v", file, err)
		}
		if c.OnFailure != want {
			t.Errorf("%s: on_failure %q", file, c.OnFailure)
		}
	}
	l := &Listener{Path: "listener.toml"}
	if err := decodeFile("../../contrib/examples/listener.toml", l); err != nil {
		t.Fatal(err)
	}
	if err := l.normalizeChannels(); err != nil || l.Legacy || l.ChatID != 123456789 {
		t.Fatalf("the example listener.toml must be the new form and valid: %v", err)
	}
}

// TestListenerUpdates: the [updates] table (DESIGN.md section 15). Root
// reads the file without a token; bad values are refused.
func TestListenerUpdates(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "listener.toml")
	body := "owner_id = 1\nchat_id = 1\ninstances = [\"a\"]\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	if _, err := LoadListener(p, uid()); err == nil && runtime.GOOS == "linux" { // macOS has a default file
		t.Fatal("the listener needs a token")
	}
	c, err := LoadListenerForUpdate(p, uid())
	if err != nil {
		t.Fatalf("root needs no token: %v", err)
	}
	if !c.Updates.Notices() || c.Updates.ListenerUser != DefaultListenerUser || c.Updates.GH != "" {
		t.Fatalf("the defaults: %+v", c.Updates)
	}
	if runtime.GOOS != "linux" {
		return // TestMacOSListenerKeys has the keys of macOS
	}
	if err := os.WriteFile(p, []byte(body+"[updates]\ncheck = false\nlistener_user = \"pg-listen\"\ngh = \"/usr/bin/gh\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err = LoadListenerForUpdate(p, uid()); err != nil || c.Updates.Notices() || c.Updates.ListenerUser != "pg-listen" || c.Updates.GH != "/usr/bin/gh" {
		t.Fatalf("got %+v, %v", c, err)
	}
	for _, bad := range []string{
		"listener_user = \"root;x\"", "listener_user = \"-x\"", "gh = \"gh\"", "gh = \"/usr/bin/../bin/gh\"",
		"skip_attestation = true", "check = \"no\"", "test_server = \"https://github.com\"",
		"test_server = \"http://127.0.0.1\"", "test_server = \"http://127.0.0.1:80@example.com\"", "test_server = \"http://127.0.0.1:99999\"",
		"test_server = \"http://user:secret-pass@127.0.0.1:8080\"",
	} {
		if err := os.WriteFile(p, []byte(body+"[updates]\n"+bad+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadListenerForUpdate(p, uid()); err == nil {
			t.Errorf("%s must be refused", bad)
		} else if strings.Contains(err.Error(), "secret-pass") {
			t.Errorf("the error shows the value: %v", err)
		}
	}
}

func TestCheckAPIURL(t *testing.T) {
	for _, u := range []string{"https://api.telegram.org", "http://127.0.0.1:8081"} {
		if err := CheckAPIURL(u, "https://api.telegram.org"); err != nil {
			t.Fatalf("%s: %v", u, err)
		}
	}
	for _, u := range []string{"http://127.0.0.1:80@evil.example", "http://127.0.0.1", "http://api.telegram.org", "https://u:p@api.telegram.org", "https://", "ftp://x"} {
		if err := CheckAPIURL(u, "https://api.telegram.org"); err == nil {
			t.Fatalf("%s must be refused", u)
		}
	}
}

func TestSettleAndReask(t *testing.T) {
	c, err := Load(write(t, good+"[limits]\nsettle = \"30m\"\nreask_after = \"24h\"\n", 0o600), "x", uid())
	if err != nil {
		t.Fatal(err)
	}
	if c.Limits.Settle.Minutes() != 30 || c.Limits.ReaskAfter.Hours() != 24 {
		t.Fatalf("settle %s, reask_after %s", c.Limits.Settle.Duration, c.Limits.ReaskAfter.Duration)
	}
}

// readSmall follows no symlink and does not wait on a FIFO: a token file
// swapped after its check cannot make root read another file or hang.
func TestReadSmallRefusesLinksAndFIFOs(t *testing.T) {
	d := t.TempDir()
	ok := filepath.Join(d, "ok")
	if err := os.WriteFile(ok, []byte("123:abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := readSmall(ok, 4096, -1); err != nil || string(b) != "123:abc\n" {
		t.Fatalf("readSmall = %q, %v", b, err)
	}
	link := filepath.Join(d, "link")
	if err := os.Symlink(ok, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readSmall(link, 4096, -1); err == nil {
		t.Fatal("readSmall followed a symlink")
	}
	fifo := filepath.Join(d, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readSmall(fifo, 4096, -1); err == nil {
		t.Fatal("readSmall read a FIFO")
	}
	if _, err := readSmall(ok, 3, -1); err == nil {
		t.Fatal("readSmall read a file larger than max")
	}
	if _, err := readSmall(ok, 4096, int64(os.Geteuid()+1)); err == nil {
		t.Fatal("readSmall read a file of another owner")
	}
	if err := os.Chmod(ok, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := readSmall(ok, 4096, int64(os.Geteuid())); err == nil {
		t.Fatal("readSmall read a file that others can read")
	}
}

// The [instances] block of a manager (code6x/pullgate#79).
func TestInstancesBlock(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux has this")
	}
	mgr := strings.Replace(good, "[commands]", "dir = \"manager\"\n[commands]", 1)
	c, err := Load(write(t, mgr+"[instances]\nallow = [{ repo = \"example-org/example-recipe\", min_version = \"1.2.0\" }]\n", 0o600), "x", uid())
	if err != nil {
		t.Fatal(err)
	}
	if c.Instances.GH != "" || c.Instances.Allow[0].SignerWorkflow != DefaultSignerWorkflow || c.Instances.Allow[0].MinVersion != "1.2.0" || c.Instances.TestServer {
		t.Fatalf("defaults: %+v", c.Instances)
	}
	// gh = "/usr/bin/gh", which an older bootstrap --manager wrote, is
	// read as no gh: the rule of the host. Another path keeps its meaning.
	for gh, want := range map[string]string{OldManagerGH: "", "/opt/gh/bin/gh": "/opt/gh/bin/gh"} {
		c, err := Load(write(t, mgr+"[instances]\ngh = \""+gh+"\"\n", 0o600), "x", uid())
		if err != nil || c.Instances.GH != want {
			t.Fatalf("gh = %q: %v, %+v, want %q", gh, err, c, want)
		}
	}
	for name, body := range map[string]string{
		"no dir":             good + "[instances]\n",
		"relative gh":        mgr + "[instances]\ngh = \"gh\"\n",
		"bad repo":           mgr + "[instances]\nallow = [{ repo = \"example-org\" }]\n",
		"repo twice":         mgr + "[instances]\nallow = [{ repo = \"a/b\" }, { repo = \"a/b\" }]\n",
		"bad workflow":       mgr + "[instances]\nallow = [{ repo = \"a/b\", signer_workflow = \"release.yml\" }]\n",
		"bad version":        mgr + "[instances]\nallow = [{ repo = \"a/b\", min_version = \"v1.2\" }]\n",
		"unknown key":        mgr + "[instances]\nallow_all = true\n",
		"unknown in one":     mgr + "[instances]\nallow = [{ repo = \"a/b\", any = true }]\n",
		"bad source":         mgr + "[instances]\nallow = [{ repo = \"a/b\", source = \"Source Folder\" }]\n",
		"http base":          mgr + "[instances]\nallow = [{ repo = \"a/b\", base = \"http://git.example.com\" }]\n",
		"base with user":     mgr + "[instances]\nallow = [{ repo = \"a/b\", base = \"https://u:secret-pw@git.example.com\" }]\n",
		"base query":         mgr + "[instances]\nallow = [{ repo = \"a/b\", base = \"https://git.example.com/?x=1\" }]\n",
		"base dot-dot":       mgr + "[instances]\nallow = [{ repo = \"a/b\", base = \"https://git.example.com/..\" }]\n",
		"base dot":           mgr + "[instances]\nallow = [{ repo = \"a/b\", base = \"https://git.example.com/./x\" }]\n",
		"base slash":         mgr + "[instances]\nallow = [{ repo = \"a/b\", base = \"https://git.example.com/\" }]\n",
		"github, other base": mgr + "[instances]\nallow = [{ repo = \"a/b\", base = \"https://git.example.com\" }]\n",
		"test base":          mgr + "[instances]\nallow = [{ repo = \"a/b\", base = \"http://127.0.0.1:8080\" }]\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Load(write(t, body, 0o600), "x", uid())
			if err == nil || !strings.Contains(err.Error(), "Fix") || strings.Contains(err.Error(), "secret-pw") {
				t.Fatalf("err = %v", err)
			}
		})
	}
	// Another source and base; a test base only with test_server.
	c, err = Load(write(t, mgr+"[instances]\ntest_server = true\nallow = [{ repo = \"a/b\", source = \"example.tools/source-folder\", base = \"https://files.example.com/releases\" }, { repo = \"a/c\", base = \"http://127.0.0.1:8080/files\" }]\n", 0o600), "x", uid())
	if err != nil {
		t.Fatal(err)
	}
	if a := c.Instances.Allow; a[0].SourceID() != "example.tools/source-folder" || a[0].SourceBase() != "https://files.example.com/releases" || a[1].SourceID() != DefaultSource || a[1].SourceBase() != "http://127.0.0.1:8080/files" {
		t.Fatalf("sources: %+v", a)
	}
	if a := (Allow{}); a.SourceID() != DefaultSource || a.SourceBase() != DefaultSourceBase {
		t.Fatalf("defaults: %+v", a)
	}
}

func TestCheckSandbox(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux has this")
	}
	c, err := Load(write(t, good, 0o600), "x", uid())
	if err != nil {
		t.Fatal(err)
	}
	if c.Commands.Systemd() || c.Commands.CheckSandbox != "" || c.Commands.CheckNetwork != nil || c.Commands.CheckMemory != "" || c.Commands.CheckTasks != nil {
		t.Fatalf("default sandbox: %+v", c.Commands)
	}
	if c, err = Load(write(t, good+"check_sandbox = \"default\"\n", 0o600), "x", uid()); err != nil || c.Commands.Systemd() {
		t.Fatalf("\"default\": %v", err)
	}
	c, err = Load(write(t, good+"check_sandbox = \"systemd\"\n", 0o600), "x", uid())
	if err != nil {
		t.Fatal(err)
	}
	k := c.Commands
	if !k.Systemd() || k.SandboxNetwork || k.SandboxMemoryText != "1G" || k.SandboxMemory != 1<<30 || k.SandboxTasks != 256 || k.CheckMemory != "" || k.CheckTasks != nil {
		t.Fatalf("systemd defaults: %+v", k)
	}
	c, err = Load(write(t, good+"check_sandbox = \"systemd\"\ncheck_network = true\ncheck_memory = \"32M\"\ncheck_tasks = 8\n", 0o600), "x", uid())
	if err != nil {
		t.Fatal(err)
	}
	if k := c.Commands; !k.SandboxNetwork || k.SandboxMemory != 32<<20 || k.SandboxTasks != 8 {
		t.Fatalf("systemd keys: %+v", k)
	}
	for _, ok := range []string{"64G", "65536M", "68719476736", "512K", "1T", "17179869185G"} {
		_, err := Load(write(t, good+"check_sandbox = \"systemd\"\ncheck_memory = \""+ok+"\"\n", 0o600), "x", uid())
		if (ok == "64G" || ok == "65536M") != (err == nil) {
			t.Errorf("check_memory %q: %v", ok, err)
		}
	}
	refused := map[string]string{
		"unknown sandbox":         "check_sandbox = \"bwrap\"\n",
		"upper case sandbox":      "check_sandbox = \"Systemd\"\n",
		"network without systemd": "check_network = true\n",
		"memory without systemd":  "check_sandbox = \"default\"\ncheck_memory = \"1G\"\n",
		"tasks without systemd":   "check_tasks = 10\n",
		"false network, default":  "check_network = false\n",
		"tasks 0":                 "check_sandbox = \"systemd\"\ncheck_tasks = 0\n",
		"memory too small":        "check_sandbox = \"systemd\"\ncheck_memory = \"31M\"\n",
		"memory too big":          "check_sandbox = \"systemd\"\ncheck_memory = \"65G\"\n",
		"memory not a size":       "check_sandbox = \"systemd\"\ncheck_memory = \"1 G\"\n",
		"memory negative":         "check_sandbox = \"systemd\"\ncheck_memory = \"-1G\"\n",
		"memory unit only":        "check_sandbox = \"systemd\"\ncheck_memory = \"G\"\n",
		"memory huge number":      "check_sandbox = \"systemd\"\ncheck_memory = \"99999999999999999999\"\n",
		"tasks too few":           "check_sandbox = \"systemd\"\ncheck_tasks = 7\n",
		"tasks negative":          "check_sandbox = \"systemd\"\ncheck_tasks = -1\n",
		"tasks too many":          "check_sandbox = \"systemd\"\ncheck_tasks = 65537\n",
		"network not a bool":      "check_sandbox = \"systemd\"\ncheck_network = \"yes\"\n",
		"$ in check":              "check_sandbox = \"systemd\"\ncheck = [\"/usr/local/bin/x\", \"${HOME}\"]\n",
		"= in the program":        "check_sandbox = \"systemd\"\ncheck = [\"/usr/local/bin/a=b\"]\n",
		"$ in summary":            "check_sandbox = \"systemd\"\nsummary = [\"/usr/local/bin/x\", \"$HOME\"]\n",
	}
	for name, extra := range refused {
		if _, err := Load(write(t, good+extra, 0o600), "x", uid()); err == nil || !strings.Contains(err.Error(), "check_") {
			t.Errorf("%s: accepted or no key in the error: %v", name, err)
		} else if !strings.Contains(err.Error(), "Fix") && name != "network not a bool" {
			t.Errorf("%s: the error says no fix: %v", name, err)
		}
	}
}

// TestDrift: drift and drift_timeout are read and checked like the other
// commands (DESIGN.md section 25).
func TestDrift(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux has this")
	}
	c, err := Load(write(t, good, 0o600), "x", uid())
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Commands.Drift) != 0 || c.Commands.DriftTimeout.Duration != 15*time.Minute || c.Limits.DriftNoticesPerDay != 3 {
		t.Fatalf("drift defaults: %+v %+v", c.Commands, c.Limits)
	}
	body := strings.Replace(good, "[commands]", "[commands]\ndrift = [\"/usr/local/sbin/config-drift\", \"--check\"]\ndrift_timeout = \"2m\"", 1) + "[limits]\ndrift_notices_per_day = 5\n"
	c, err = Load(write(t, body, 0o600), "x", uid())
	if err != nil {
		t.Fatal(err)
	}
	if c.Drift.Reapply != "off" {
		t.Fatalf("reapply defaults to off: %q", c.Drift.Reapply)
	}
	if strings.Join(c.Commands.Drift, " ") != "/usr/local/sbin/config-drift --check" || c.Commands.DriftTimeout.Duration != 2*time.Minute || c.Limits.DriftNoticesPerDay != 5 {
		t.Fatalf("drift: %+v %+v", c.Commands, c.Limits)
	}
	for n, b := range map[string]string{
		"relative drift":         strings.Replace(good, "[commands]", "[commands]\ndrift = [\"config-drift\"]", 1),
		"drift with a NUL":       strings.Replace(good, "[commands]", "[commands]\ndrift = [\"/x\", \"a\\u0000b\"]", 1),
		"drift_timeout below 0":  strings.Replace(good, "[commands]", "[commands]\ndrift_timeout = \"-1m\"", 1),
		"notices below 0":        good + "[limits]\ndrift_notices_per_day = -1\n",
		"drift_timeout too long": strings.Replace(good, "[commands]", "[commands]\ndrift_timeout = \"26m\"", 1),
		"reapply unknown":        strings.Replace(good, "[commands]", "[commands]\ndrift = [\"/x\"]", 1) + "[drift]\nreapply = \"yes\"\n",
		"reapply ask, no drift":  good + "[drift]\nreapply = \"ask\"\n",
		"drift not a list":       strings.Replace(good, "[commands]", "[commands]\ndrift = \"/x\"", 1),
	} {
		if _, err := Load(write(t, b, 0o600), "x", uid()); err == nil {
			t.Errorf("%s: must be refused", n)
		} else if n == "relative drift" && !strings.Contains(err.Error(), "[commands] drift") {
			t.Errorf("the error names the key: %v", err)
		}
	}
	// The program of drift is a gate file, like apply.
	d := testgit.PrivateDir(t)
	prog := filepath.Join(d, "drift")
	if err := os.WriteFile(prog, []byte("x"), 0o722); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(prog, 0o722)
	apply := filepath.Join(d, "apply")
	if err := os.WriteFile(apply, []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	ic := &Instance{Path: "x.toml", Repo: Repo{URL: d}, Commands: Commands{Apply: []string{apply}, Drift: []string{prog}}}
	if err := ic.CheckGateFiles(uid()); err == nil || !strings.Contains(err.Error(), "[commands] drift") {
		t.Fatalf("a drift program that others can write must be refused: %v", err)
	}
}

// TestReboot: reboot and boot_timeout, an apply that ends with a reboot
// (DESIGN.md section 10).
func TestReboot(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux has this")
	}
	c, err := Load(write(t, good, 0o600), "x", uid())
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Commands.Reboot) != 0 || c.Commands.BootTimeout.Duration != 30*time.Minute {
		t.Fatalf("reboot defaults: %+v", c.Commands)
	}
	body := strings.Replace(good, "[commands]", "[commands]\nreboot = [\"/usr/bin/systemctl\", \"reboot\"]\nboot_timeout = \"45m\"", 1)
	c, err = Load(write(t, body, 0o600), "x", uid())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(c.Commands.Reboot, " ") != "/usr/bin/systemctl reboot" || c.Commands.BootTimeout.Duration != 45*time.Minute {
		t.Fatalf("reboot: %+v", c.Commands)
	}
	for n, b := range map[string]string{
		"relative reboot":      strings.Replace(good, "[commands]", "[commands]\nreboot = [\"systemctl\", \"reboot\"]", 1),
		"reboot with a NUL":    strings.Replace(good, "[commands]", "[commands]\nreboot = [\"/x\", \"a\\u0000b\"]", 1),
		"boot_timeout below 0": strings.Replace(good, "[commands]", "[commands]\nreboot = [\"/x\"]\nboot_timeout = \"-1m\"", 1),
		"reboot not a list":    strings.Replace(good, "[commands]", "[commands]\nreboot = \"/x\"", 1),
	} {
		if _, err := Load(write(t, b, 0o600), "x", uid()); err == nil {
			t.Errorf("%s: must be refused", n)
		} else if n == "relative reboot" && !strings.Contains(err.Error(), "[commands] reboot") {
			t.Errorf("the error names the key: %v", err)
		}
	}
	// The program of reboot is a gate file, like apply.
	d := testgit.PrivateDir(t)
	prog := filepath.Join(d, "reboot")
	if err := os.WriteFile(prog, []byte("x"), 0o722); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(prog, 0o722)
	apply := filepath.Join(d, "apply")
	if err := os.WriteFile(apply, []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	ic := &Instance{Path: "x.toml", Repo: Repo{URL: d}, Commands: Commands{Apply: []string{apply}, Reboot: []string{prog}}}
	if err := ic.CheckGateFiles(uid()); err == nil || !strings.Contains(err.Error(), "[commands] reboot") {
		t.Fatalf("a reboot program that others can write must be refused: %v", err)
	}
}
