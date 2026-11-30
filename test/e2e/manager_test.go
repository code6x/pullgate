//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/code6x/pullgate/internal/recipe/recipetest"
	"github.com/code6x/pullgate/internal/telegram/faketg"
	"github.com/code6x/pullgate/internal/testgit"
)

// TestManagerAsksOnlyForAGoodAdd runs a manager instance as a host runs
// it (code6x/pullgate#79): the real binary, pullgate run, and pullgate
// instances check and summary as its commands. A refused instances.toml
// asks no question; a good add is asked with its warning line; a commit
// to another folder asks nothing.
func TestManagerAsksOnlyForAGoodAdd(t *testing.T) {
	syscall.Umask(0o077)
	testgit.NeedGit(t)
	base := testgit.PrivateDir(t)
	bin := filepath.Join(base, "pullgate")
	build := exec.Command("go", "build", "-o", bin, "github.com/code6x/pullgate/cmd/pullgate")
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
	rel := recipetest.New(t)
	r := testgit.New(t)
	flags := fmt.Sprintf("%q, %q, %q, %q, %q, %q, %q", bin, "--config-dir", etc, "--state-dir", state, "--spool-dir", spool)
	write(t, filepath.Join(etc, "manager.toml"), fmt.Sprintf(`host = "example-host"
mode = "ask"
on_failure = "pause"
[repo]
url = %q
dir = "manager"
[commands]
check = [%s, "instances", "check"]
summary = [%s, "instances", "summary"]
apply = [%s, "instances", "apply"]
health = [%s, "instances", "health"]
check_user = %q
apply_timeout = "60m"
[listener]
user = %q
[instances]
gh = %q
test_server = true
allow = [{ repo = "example-org/example-recipe" }]
`, r.Bare, flags, flags, flags, flags, u.Username, u.Username, rel.GH), 0o600)
	tg := faketg.New(t, token)
	write(t, filepath.Join(etc, "token"), token+"\n", 0o600)
	write(t, filepath.Join(etc, "listener.toml"), fmt.Sprintf(`token_file = %q
owner_id = %d
chat_id = %d
instances = ["manager"]
spool_dir = %q
state_file = %q
api_url = %q
`, filepath.Join(etc, "token"), owner, chat, spool, filepath.Join(base, "listener.json"), tg.URL), 0o600)

	pg := func(args ...string) string {
		t.Helper()
		all := append([]string{"--config-dir", etc, "--state-dir", state, "--spool-dir", spool}, args...)
		out, err := exec.Command(bin, all...).CombinedOutput()
		if err != nil {
			t.Fatalf("pullgate %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listen := exec.CommandContext(ctx, bin, "listen", "--config", filepath.Join(etc, "listener.toml"), "--trust-own-config")
	var logs strings.Builder
	listen.Stdout, listen.Stderr = &logs, &logs
	listen.Cancel = func() error { return listen.Process.Signal(syscall.SIGTERM) }
	if err := listen.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = listen.Wait() }()

	questions := func() []faketg.Sent {
		var qs []faketg.Sent
		for _, m := range tg.Messages() {
			if m.Method == "sendMessage" && len(m.Buttons) == 2 {
				qs = append(qs, m)
			}
		}
		return qs
	}
	url := "http://127.0.0.1:9/example-org/example-recipe/releases/download/v1.2.3/example_1.2.3_recipe.tar.gz"
	other := strings.ReplaceAll(url, "example-org/example-recipe", "other-org/other-recipe")
	sum := strings.Repeat("ab", 32)
	entry := func(u string) string {
		return fmt.Sprintf("[[instance]]\nname = \"example-app\"\nrecipe = %q\nsha256 = %q\n", u, sum)
	}

	// 1. A recipe of a project that root does not allow: no question, a
	// notice with the reason.
	r.Commit("add example-app from another project", map[string]string{"manager/instances.toml": entry(other), "example-app/policy.toml": "a = 1\n"})
	if out := pg("run", "manager"); !strings.Contains(out, "check failed") {
		t.Fatalf("run: %s", out)
	}
	wait(t, "the notice", func() bool {
		for _, m := range tg.Messages() {
			if strings.Contains(m.Text, "failed, so it is not asked") && strings.Contains(m.Text, "may not add") {
				return true
			}
		}
		return false
	})
	if len(questions()) != 0 {
		t.Fatal("a refused add was asked")
	}

	// 2. An allowed recipe: the question, with the add at the top.
	good := r.Commit("add example-app", map[string]string{"manager/instances.toml": entry(url)})
	if out := pg("run", "manager"); !strings.Contains(out, "result=asked") {
		t.Fatalf("run: %s", out)
	}
	wait(t, "the question", func() bool { return len(questions()) == 1 })
	q := questions()[0]
	if !strings.Contains(q.Text, "⚠ <code>add example-app: example-org/example-recipe v1.2.3 (its setup and apply run as root)</code>") || !strings.Contains(q.Text, "Full: <code>"+good+"</code>") {
		t.Fatalf("the question:\n%s", q.Text)
	}

	// 3. A commit to the data folder of the instance: nothing new.
	r.Commit("more data", map[string]string{"example-app/policy.toml": "a = 2\n"})
	pg("run", "manager")
	if n := len(questions()); n != 1 {
		t.Fatalf("%d questions after a commit to another folder", n)
	}
	if out := pg("status", "manager"); !strings.Contains(out, "manager:") || !strings.Contains(out, "example-org/example-recipe") {
		t.Fatalf("status: %s", out)
	}
	// apply and health need root.
	if out, err := exec.Command(bin, "instances", "apply").CombinedOutput(); err == nil || !strings.Contains(string(out), "must run as root") {
		t.Fatalf("instances apply as a user: %v\n%s", err, out)
	}
}
