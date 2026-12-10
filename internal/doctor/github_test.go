package doctor

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
)

const ghToken = "github_pat_DOCTORTEST0123456789"

// withGitHub adds a [github] block, its token file, and a catalog entry
// for sink-github: a script that answers describe and check, and writes
// the operations it got to a file.
func withGitHub(f *fix, apiURL string) string {
	f.t.Helper()
	me, err := user.Current()
	if err != nil {
		f.t.Fatal(err)
	}
	f.write("etc/"+name+".github-token", ghToken+"\n", 0o600)
	calls := filepath.Join(f.base, "calls")
	body := "#!/bin/sh\necho \"$1\" >> " + calls + "\ncase \"$1\" in\n" +
		"describe) echo '{\"id\":\"code6x.pullgate/sink-github\",\"version\":\"1.0.0\",\"contract\":\"sink\",\"contract_version\":1,\"operations\":[\"describe\",\"publish\",\"check\"],\"can\":[\"deployment\"]}' ;;\n" +
		"check) if [ -f " + filepath.Join(f.base, "refuse") + " ]; then echo '{\"ok\":false,\"reason\":\"HTTP 401: the token is refused\"}'; else echo '{\"ok\":true,\"reason\":\"the token can read the repo and its deployments\"}'; fi ;;\nesac\n"
	f.write("etc/sink-github", body, 0o755)
	sum := sha256.Sum256([]byte(body))
	f.write("etc/"+plugin.File, "[[plugin]]\nid = \"code6x.pullgate/sink-github\"\ntype = \"sink\"\npath = \""+filepath.Join(f.base, "etc", "sink-github")+"\"\nversion = \"1.0.0\"\nuser = \""+me.Username+"\"\nsha256 = \""+hex.EncodeToString(sum[:])+"\"\n", 0o644)
	p := filepath.Join(f.base, "etc", name+".toml")
	b, err := os.ReadFile(p)
	if err != nil {
		f.t.Fatal(err)
	}
	f.write("etc/"+name+".toml", string(b)+"\n[github]\nrepository = \"owner/config-repo\"\nenvironment = \"example-host\"\ntoken_file = \""+filepath.Join(f.base, "etc", name+".github-token")+"\"\napi_url = \""+apiURL+"\"\n", 0o600)
	return calls
}

// doctor names the old block and prints the [[sink]] that replaces it.
func TestGitHubOldBlockPrintsTheNewConfig(t *testing.T) {
	f := newFix(t)
	calls := withGitHub(f, "http://127.0.0.1:9")
	if n := f.run(); n != 0 {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	out := f.out.String()
	tf := filepath.Join(f.base, "etc", name+".github-token")
	for _, w := range []string{
		"[github] is the old form", "until " + LegacyGitHubUntil, "  [[sink]]", `  name = "github"`, `  plugin = "code6x.pullgate/sink-github"`,
		`  secret_file = "` + NewGitHubTokenFile(name) + `"`, `  settings = { repository = "owner/config-repo", environment = "example-host", api_url = "http://127.0.0.1:9" }`,
		"useradd --system", "{ test ! -e '" + NewGitHubTokenFile(name) + "' && install -o pullgate-sink -g pullgate-sink -m 0600 -- '" + tf + "' '" + NewGitHubTokenFile(name) + "'", "this instance does not use the old token file " + tf + ": remove it when no other instance names it", "sink github: 0 waiting", "run pullgate doctor --github",
	} {
		if !strings.Contains(out, w) {
			t.Fatalf("no %q:\n%s", w, out)
		}
	}
	if b, _ := os.ReadFile(calls); strings.Contains(string(b), "check") {
		t.Fatal("without --github doctor runs no check")
	}
	f.o.GitHub = true
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "the token can read the repo and its deployments") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	f.write("refuse", "", 0o600)
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "HTTP 401: the token is refused") || strings.Contains(f.out.String(), ghToken) {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	if b, _ := os.ReadFile(calls); strings.Contains(string(b), "publish") {
		t.Fatal("doctor must never publish")
	}
}

func TestGitHubBadTokenFileIsAProblem(t *testing.T) {
	f := newFix(t)
	withGitHub(f, "http://127.0.0.1:9")
	f.write("etc/"+name+".github-token", ghToken+"\n", 0o644)
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "secret_file") || strings.Contains(f.out.String(), ghToken) {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
}

// /doctor from Telegram: no check of the sink, even with --github.
func TestGitHubPublicCallsNoGitHub(t *testing.T) {
	f := newFix(t)
	calls := withGitHub(f, "http://127.0.0.1:9")
	f.o.GitHub, f.o.Public, f.o.Name = true, true, name
	f.run()
	if b, _ := os.ReadFile(calls); len(b) != 0 || strings.Contains(f.out.String(), ghToken) {
		t.Fatalf("calls %q:\n%s", b, f.out.String())
	}
}

// The [[sink]] lines are TOML that the config takes.
func TestLegacyGitHubSinkLines(t *testing.T) {
	f := newFix(t)
	withGitHub(f, "https://ghe.example.com/api/v3")
	p := filepath.Join(f.base, "etc", name+".toml")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	old := string(b)
	i := strings.Index(old, "\n[github]")
	f.run()
	var lines []string
	for _, l := range strings.Split(f.out.String(), "\n") {
		if _, rest, ok := strings.Cut(l, "github "+name+":   "); ok {
			lines = append(lines, rest)
		}
	}
	// The test's token file stands for the copy.
	text := strings.ReplaceAll(strings.Join(lines, "\n"), NewGitHubTokenFile(name), filepath.Join(f.base, "etc", name+".github-token"))
	f.write("etc/"+name+".toml", old[:i]+"\n"+text+"\n", 0o600)
	f.out.Reset()
	f.run()
	out := f.out.String()
	if len(lines) != 5 || strings.Contains(out, "[github] is the old form") || !strings.Contains(out, "sink github: plugin code6x.pullgate/sink-github") {
		t.Fatalf("%q\n%s", lines, out)
	}
}

// The printed commands and lines quote what they name, so a path with a
// space, a quote or a shell character stays one word and one string.
func TestLegacyGitHubQuoting(t *testing.T) {
	odd := `/etc/pullgate/a b'c"d$(x)\e.github-token`
	if got, want := shellQuote(odd), `'/etc/pullgate/a b'\''c"d$(x)\e.github-token'`; got != want {
		t.Fatalf("%s\nwant %s", got, want)
	}
	lines := LegacyGitHubSink(&config.GitHub{Repository: "owner/config-repo", Environment: "example-host", TokenFile: "/etc/pullgate/x", APIURL: "https://ghe.example.com/api/v3"}, odd)
	var got struct {
		Sink []config.Sink `toml:"sink"`
	}
	if _, err := toml.Decode(strings.Join(lines, "\n"), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Sink) != 1 || got.Sink[0].SecretFile != odd || got.Sink[0].Settings["api_url"] != "https://ghe.example.com/api/v3" {
		t.Fatalf("%+v", got.Sink)
	}
	if q := tomlQuote("a\x01\n"); q != `"a\u0001\u000A"` {
		t.Fatal(q)
	}
}

// Plain doctor (no --github, no call) names bad settings and a missing
// token file of a sink-github [[sink]].
func TestGitHubSinkSettingsWithoutACall(t *testing.T) {
	for name, block := range map[string]string{
		"misspelled key": "secret_file = \"/etc/pullgate/x.github-token\"\nsettings = { repository = \"owner/config-repo\", env = \"example-host\" }\n",
		"no secret_file": "settings = { repository = \"owner/config-repo\", environment = \"example-host\" }\n",
	} {
		f := newFix(t)
		calls := withGitHub(f, "http://127.0.0.1:9")
		cfgPath := filepath.Join(f.base, "etc", "config-repo.toml")
		b, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		cfg := string(b)
		cfg = cfg[:strings.Index(cfg, "\n[github]")]
		f.write("etc/config-repo.toml", cfg+"\n[[sink]]\nname = \"github\"\nplugin = \"code6x.pullgate/sink-github\"\n"+block, 0o600)
		if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "sink github") {
			t.Fatalf("%s: %d problems:\n%s", name, n, f.out.String())
		}
		if b, _ := os.ReadFile(calls); strings.Contains(string(b), "check") || strings.Contains(string(b), "publish") {
			t.Fatalf("%s: doctor called the plugin: %s", name, b)
		}
	}
}

// Fail closed: while the config of another instance cannot be read, no
// sink plugin runs, not even the old block's as root with --github.
func TestGitHubUnknownUsersRunNoPlugin(t *testing.T) {
	f := newFix(t)
	calls := withGitHub(f, "http://127.0.0.1:9")
	f.write("etc/other.toml", "this is not toml", 0o600)
	f.o.GitHub = true
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "not checked: the listener config or the config of an instance cannot be read") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	if b, _ := os.ReadFile(calls); len(b) != 0 {
		t.Fatalf("a plugin ran: %q", b)
	}
}

// A token file that fails its checks gets no chown or chmod advice; one
// that the delivery unit cannot see is a problem.
func TestGitHubBadTokenPathAdvice(t *testing.T) {
	f := newFix(t)
	withGitHub(f, "http://127.0.0.1:9")
	tf := filepath.Join(f.base, "etc", name+".github-token")
	real := filepath.Join(f.base, "etc", "real-token")
	f.write("etc/real-token", ghToken+"\n", 0o600)
	if err := os.Remove(tf); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, tf); err != nil {
		t.Fatal(err)
	}
	if n := f.run(); n == 0 || strings.Contains(f.out.String(), "chown") || strings.Contains(f.out.String(), "chmod") || !strings.Contains(f.out.String(), "fails its checks") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	h := func(p string) bool { return hiddenIn(DeliverHidden, p) }
	if !h("/root/x.github-token") || !h("/home/u/t") || !h("/run/user/0/t") || !h("/var/tmp/pg/t") || !h("/tmp/t") || h("/etc/pullgate/t") || h("/homes/t") {
		t.Fatal("hiddenByDeliver")
	}
}

// A legacy token under /root gets no migration: delivery cannot see it.
func TestGitHubTokenUnderRootGetsNoMigration(t *testing.T) {
	f := newFix(t)
	withGitHub(f, "http://127.0.0.1:9")
	p := filepath.Join(f.base, "etc", name+".toml")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	f.write("etc/"+name+".toml", strings.Replace(string(b), filepath.Join(f.base, "etc", name+".github-token"), "/root/"+name+".github-token", 1), 0o600)
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "ProtectHome=yes") || strings.Contains(f.out.String(), "chown") || strings.Contains(f.out.String(), "[[sink]]") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
}

// With [promotion], doctor prints the migration too: the promotion rule
// asks the sink of sink-github, also the [[sink]] that replaces the block
// (code6x/pullgate#131).
func TestGitHubOldBlockMigratesWithPromotion(t *testing.T) {
	f := newFix(t)
	withGitHub(f, "http://127.0.0.1:9")
	p := filepath.Join(f.base, "etc", name+".toml")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	old := string(b)
	f.write("etc/"+name+".toml", old+"\n[promotion]\nfrom = \"test-host\"\n", 0o600)
	if n := f.run(); n != 0 {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	out := f.out.String()
	if strings.Contains(out, "Keep it") || !strings.Contains(out, "  [[sink]]") || !strings.Contains(out, "useradd") {
		t.Fatal(out)
	}
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if _, rest, ok := strings.Cut(l, "github "+name+":   "); ok {
			lines = append(lines, rest)
		}
	}
	i := strings.Index(old, "\n[github]")
	text := strings.ReplaceAll(strings.Join(lines, "\n"), NewGitHubTokenFile(name), filepath.Join(f.base, "etc", name+".github-token"))
	f.write("etc/"+name+".toml", old[:i]+"\n[promotion]\nfrom = \"test-host\"\n"+text+"\n", 0o600)
	cfg, err := config.Load(filepath.Join(f.base, "etc"), name, f.o.UID)
	if err != nil || cfg.GitHub != nil || cfg.PromotionSink() == nil || cfg.PromotionSink().Legacy {
		t.Fatalf("the printed lines with [promotion]: %v", err)
	}
}

// An old token file at the path of the new one: the migration never
// copies a file onto itself, and never says to remove the live token.
func TestGitHubMigrationPathDiffers(t *testing.T) {
	if got := migrationTokenFile(name, "/etc/pullgate/x.github-token"); got != NewGitHubTokenFile(name) {
		t.Fatal(got)
	}
	for _, old := range []string{NewGitHubTokenFile(name), "/etc/pullgate/./" + name + ".sink-github-token"} {
		if got := migrationTokenFile(name, old); got == NewGitHubTokenFile(name) || got != NewGitHubTokenFile(name)+"-new" {
			t.Fatalf("%s: %s", old, got)
		}
	}
}

// doctor --github runs sink-github's check only as the user of publish:
// as another user it would not read the token that the delivery reads.
func TestGitHubCheckOnlyAsThePublishUser(t *testing.T) {
	f := newFix(t)
	calls := withGitHub(f, "http://127.0.0.1:9")
	p := filepath.Join(f.base, "etc", plugin.File)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	f.write("etc/"+plugin.File, string(b)+"[plugin.users]\ncheck = \"nobody\"\n", 0o644)
	f.o.GitHub = true
	f.run()
	if !strings.Contains(f.out.String(), "the catalog sets another user for check than for publish") {
		t.Fatal(f.out.String())
	}
	if b, _ := os.ReadFile(calls); strings.Contains(string(b), "check") {
		t.Fatal("check ran as another user than publish")
	}
}

// The printed first step is one shell line that sh can parse.
func TestGitHubMigrationStepParses(t *testing.T) {
	f := newFix(t)
	withGitHub(f, "http://127.0.0.1:9")
	f.run()
	var line string
	for _, l := range strings.Split(f.out.String(), "\n") {
		if _, after, ok := strings.Cut(l, "Fix: first run: "); ok {
			line = after
		}
	}
	if line == "" {
		t.Fatal(f.out.String())
	}
	cmd := exec.Command("sh", "-n", "-c", line)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%q does not parse: %v %s", line, err, out)
	}
}
