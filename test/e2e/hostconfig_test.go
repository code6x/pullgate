//go:build e2e

package e2e

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/code6x/pullgate/internal/telegram/faketg"
	"github.com/code6x/pullgate/internal/testgit"
)

// TestReleaseHasNoConfigInstance: a program that is built as a release is
// (.github/workflows/release.yml) refuses [config] and its commands.
func TestReleaseHasNoConfigInstance(t *testing.T) {
	base := testgit.PrivateDir(t)
	bin := filepath.Join(base, "pullgate")
	build := exec.Command("go", "build", "-trimpath", "-ldflags", "-w -X main.version=1.2.3", "-o", bin, "github.com/code6x/pullgate/cmd/pullgate")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	etc := filepath.Join(base, "etc")
	if err := os.Mkdir(etc, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(etc, "host-config.toml"), "[repo]\nurl = \"git@github.com:example-org/host-repo.git\"\n[config]\n", 0o600)
	for _, args := range [][]string{{"run", "host-config"}, {"host-config", "apply"}, {"host-config", "pair", "--commit", strings.Repeat("a", 40)}, {"config", "check", etc}} {
		if args[0] != "config" {
			args = append([]string{"--config-dir", etc, "--state-dir", base, "--spool-dir", base}, args...)
		}
		out, err := exec.Command(bin, args...).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "is not in this version of pullgate") {
			t.Errorf("%v: %v\n%s", args, err, out)
		}
	}
}

// TestConfigInstanceAsks runs a config instance as a host runs it
// (code6x/pullgate#162): the real binary, pullgate run, and pullgate
// host-config check and summary as its commands. The folder as the host is
// asks nothing, a refused change asks nothing, and a good one is asked with
// a line for each key. apply needs root: internal/gate tests the rest.
func TestConfigInstanceAsks(t *testing.T) {
	syscall.Umask(0o077)
	testgit.NeedGit(t)
	base := testgit.PlainDir(t)
	bin := filepath.Join(base, "pullgate")
	build := exec.Command("go", "build", "-tags", "pullgate_config_instance", "-o", bin, "github.com/code6x/pullgate/cmd/pullgate")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	if err := os.Chmod(base, 0o755); err != nil { // the binary must be reachable as a program of root
		t.Fatal(err)
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	etc, state, spool := filepath.Join(base, "etc"), filepath.Join(base, "state"), filepath.Join(base, "spool")
	for _, d := range []string{etc, state, spool} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r := testgit.NewAt(t, testgit.PlainDir(t))
	files := map[string]string{
		"listener.toml": fmt.Sprintf(`instances = ["host-config", "example-app"]
[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
secret_file = %q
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
`, filepath.Join(etc, "token"), chat, "@API@", owner, u.Username),
		"host-config.toml": fmt.Sprintf(`host = "example-host"
mode = "ask"
on_failure = "pause"
[repo]
url = %q
dir = "pullgate"
[commands]
check = [%[2]q, "host-config", "check"]
summary = [%[2]q, "host-config", "summary"]
summary_required = true
apply = [%[2]q, "host-config", "apply"]
health = [%[2]q, "host-config", "health"]
check_user = %[3]q
[listener]
user = %[3]q
[config]
`, r.Bare, bin, u.Username),
		"example-app.toml": fmt.Sprintf(`host = "example-host"
mode = "ask"
on_failure = "pause"
[repo]
url = %q
dir = "example-app"
[commands]
apply = ["/usr/bin/true"]
check_user = %q
[listener]
user = %q
[watch]
paths = ["policy.toml"]
`, r.Bare, u.Username, u.Username),
	}
	// The channel runs as the test user, so it is not the builtin plugin.
	ch := "#!/bin/sh\nexit 0\n"
	write(t, filepath.Join(base, "channel-telegram"), ch, 0o755)
	sum := sha256.Sum256([]byte(ch))
	files["plugins.toml"] = fmt.Sprintf("[[plugin]]\nid = \"code6x.pullgate/channel-telegram\"\ntype = \"channel\"\npath = %q\nversion = \"1.0.0\"\nsha256 = %q\nuser = %q\n", filepath.Join(base, "channel-telegram"), hex.EncodeToString(sum[:]), u.Username)
	tg := faketg.New(t, token)
	files["listener.toml"] = strings.Replace(files["listener.toml"], "@API@", tg.URL, 1)
	write(t, filepath.Join(etc, "token"), token+"\n", 0o600)
	folder := map[string]string{}
	for n, s := range files {
		write(t, filepath.Join(etc, n), s, 0o600)
		folder["pullgate/"+n] = s
	}
	pg := func(args ...string) string {
		t.Helper()
		all := append([]string{"--config-dir", etc, "--state-dir", state, "--spool-dir", spool}, args...)
		out, err := exec.Command(bin, all...).CombinedOutput()
		if err != nil {
			t.Fatalf("pullgate %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	outbox := func() string {
		t.Helper()
		var all strings.Builder
		_ = filepath.WalkDir(spool, func(p string, e os.DirEntry, err error) error {
			if err == nil && e.Type().IsRegular() && strings.Contains(p, "outbox") {
				b, _ := os.ReadFile(p)
				all.Write(b)
			}
			return nil
		})
		return all.String()
	}
	r.Commit("the folder of the host", folder)
	if out := pg("run", "host-config"); strings.Contains(out, "result=sent") || strings.Contains(out, "result=asked") {
		t.Fatalf("nothing differs, and it asks: %s\n%s", out, outbox())
	}
	edit := func(subject, old, repl string) {
		t.Helper()
		s := folder["pullgate/example-app.toml"]
		if !strings.Contains(s, old) {
			t.Fatalf("no %q", old)
		}
		folder["pullgate/example-app.toml"] = strings.Replace(s, old, repl, 1)
		r.Commit(subject, folder)
	}
	edit("auto", `mode = "ask"`, `mode = "auto"`)
	if out := pg("run", "host-config"); !strings.Contains(out, "result=\"check failed\"") && !strings.Contains(out, "check failed") {
		t.Fatalf("run: %s", out)
	}
	if s := outbox(); !strings.Contains(s, "no tap") {
		t.Fatalf("no reason:\n%s", s)
	}
	edit("another command", `mode = "auto"`, `mode = "ask"`)
	edit("another command", `/usr/bin/true`, `/usr/bin/false`)
	out := pg("run", "host-config")
	if s := outbox(); !strings.Contains(s, "GATE example-app.toml: commands.apply") {
		t.Fatalf("no question with the change:\n%s\n%s", out, s)
	}
	if b, err := os.ReadFile(filepath.Join(etc, "example-app.toml")); err != nil || string(b) != files["example-app.toml"] {
		t.Fatalf("the host changed with no tap: %v\n%s", err, b)
	}
}
