//go:build e2e

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/selfupdate"
	"github.com/code6x/pullgate/internal/source/sourcetest"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/telegram/faketg"
	"github.com/code6x/pullgate/internal/testgit"
	"github.com/code6x/pullgate/internal/verify/verifytest"
	"github.com/code6x/pullgate/internal/winsecure"
)

// registerTask registers the boot task with the function of install.ps1.
const registerTask = `param($Installer, $Executable, $Directory)
$ErrorActionPreference = 'Stop'
$ast = [System.Management.Automation.Language.Parser]::ParseFile($Installer, [ref]$null, [ref]$null)
$f = $ast.Find({ param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq 'Register-PullgateTask' }, $true)
. ([scriptblock]::Create($f.Extent.Text))
Register-PullgateTask -Executable $Executable -Directory $Directory -Name 'pullgate'
`

const updateOwner = 4242

type updateRig struct {
	t      *testing.T
	root   string
	exe    string
	tg     *faketg.Server
	web    *sourcetest.Server
	remote *testgit.Remote
	seen   int // the messages before the last step
	// checked is when commit sent the last /check.
	checked time.Time
	// installer is install.ps1.
	installer string
}

// TestWindowsUpdate runs /update for real: the agent as SYSTEM in its
// task of Task Scheduler, a fake Telegram, a fake release server and a
// fake gh. It uses the real %ProgramData%\pullgate, so it runs only on CI.
//
// PULLGATE_UPDATE_FROM and PULLGATE_UPDATE_FROM_VERSION are a published
// pullgate.exe that starts the test instead of a build of this commit.
func TestWindowsUpdate(t *testing.T) {
	if os.Getenv("CI") == "" {
		t.Skip("it installs pullgate on this PC, so it runs only on CI")
	}
	bins := t.TempDir()
	build := func(pkg, version string) string {
		t.Helper()
		out := filepath.Join(bins, "pullgate-"+version+".exe")
		if b, err := exec.Command("go", "build", "-ldflags", "-X main.version="+version, "-o", out, pkg).CombinedOutput(); err != nil {
			t.Fatalf("go build: %v: %s", err, b)
		}
		return out
	}
	from, first := os.Getenv("PULLGATE_UPDATE_FROM"), os.Getenv("PULLGATE_UPDATE_FROM_VERSION")
	if from == "" {
		first = "900.0.0"
		from = build(".", first)
	}
	good, broken := build(".", "900.0.1"), build("./testdata/brokenagent", "900.0.2")
	changed := build("./testdata/brokenagent", "900.0.4")

	r := newUpdateRig(t, from, nil)
	r.publish("900.0.1", good, true)

	r.say("/update")
	ask := r.wait("the update question", "Update pullgate to <code>900.0.1</code>?")
	if len(ask.Buttons) != 2 || !strings.Contains(ask.Text, "Installed now: <code>"+first+"</code>") || !strings.Contains(ask.Text, "a new thing") {
		t.Fatalf("the question is not complete (%d buttons): %s", len(ask.Buttons), ask.Text)
	}
	// The tap of another user does nothing.
	r.tg.Tap(updateOwner+1, updateOwner, ask.ID, ask.Buttons[0].CallbackData)
	r.until("the refused tap", 30*time.Second, func() bool { return len(r.tg.CallbackAnswers()) > 0 })
	r.version(first)
	r.tg.Tap(updateOwner, updateOwner, ask.ID, ask.Buttons[0].CallbackData)
	r.wait("the good update", "✅ pullgate is updated: <code>"+first+"</code> → <code>900.0.1</code>")
	r.version("900.0.1")
	r.updateTaskGone()

	// The new agent answers /help, with /update.
	r.say("/help")
	if h := r.wait("/help of the new agent", "commands:"); !strings.Contains(h.Text, "/update") || strings.Contains(h.Text, "<code>/reboot</code>") {
		t.Fatalf("/help is wrong on Windows: %s", h.Text)
	}

	// An older release is never offered.
	r.resetGap()
	r.publish("900.0.0", good, true)
	r.say("/update")
	r.wait("no older release", "is the newest release")

	// A release that fails its check is never offered.
	r.resetGap()
	r.publish("900.0.3", good, false)
	r.say("/update")
	r.wait("the release with a bad attestation", "so it is not offered")

	// The files change between the question and the tap.
	r.resetGap()
	r.publish("900.0.4", good, true)
	r.say("/update")
	ask = r.wait("the second question", "Update pullgate to <code>900.0.4</code>?")
	r.publish("900.0.4", changed, true) // it says the right version and has a good bundle
	r.tg.Tap(updateOwner, updateOwner, ask.ID, ask.Buttons[0].CallbackData)
	if m := r.wait("the changed release", "Nothing was installed"); !strings.Contains(m.Text, "of the question") {
		t.Fatalf("the changed release was refused for another reason: %s", m.Text)
	}
	r.version("900.0.1")

	// A new version whose agent does not start: the old one comes back.
	r.resetGap()
	r.publish("900.0.2", broken, true)
	r.say("/update")
	ask = r.wait("the question about the broken release", "Update pullgate to <code>900.0.2</code>?")
	r.tg.Tap(updateOwner, updateOwner, ask.ID, ask.Buttons[0].CallbackData)
	back := r.wait("the rollback", "❌ The update to <code>900.0.2</code> failed")
	if !strings.Contains(back.Text, "pullgate <code>900.0.1</code> is back.") {
		t.Fatalf("the rollback had problems: %s", back.Text)
	}
	r.version("900.0.1")
	r.updateTaskGone()
	r.say("/check")
	r.wait("the old agent answers again", "Checking <b>config-repo</b>")

	// install.ps1 -Remove also takes the update task away.
	b, err := os.ReadFile(broken)
	if err != nil {
		t.Fatal(err)
	}
	stuck := filepath.Join(r.root, "state", "_update", "stuck.exe") // it ends at once and leaves its task
	if err := state.WriteFileAtomic(stuck, b, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := (selfupdate.Schtasks{}).StartUpdate(context.Background(), stuck); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", r.installer, "-Remove").CombinedOutput(); err != nil {
		t.Fatalf("install.ps1 -Remove: %v: %s", err, out)
	}
	for _, task := range []string{selfupdate.UpdateTask, selfupdate.AgentTask} {
		if exec.Command("schtasks", "/Query", "/TN", task).Run() == nil {
			t.Fatalf("the task %s is still there", task)
		}
	}
}

// newUpdateRig installs the pullgate.exe from, with one instance, and starts
// its task. scripts are the PowerShell scripts of [commands], by key.
func newUpdateRig(t *testing.T, from string, scripts map[string]string) *updateRig {
	t.Helper()
	root, err := winsecure.ProgramRoot()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s is there already; this test needs a clean PC", root)
	}
	r := &updateRig{t: t, root: root, exe: filepath.Join(root, "pullgate.exe")}
	t.Cleanup(func() {
		for _, task := range []string{selfupdate.UpdateTask, selfupdate.AgentTask} {
			_ = exec.Command("schtasks", "/End", "/TN", task).Run()
			_ = exec.Command("schtasks", "/Delete", "/F", "/TN", task).Run()
		}
		if t.Failed() {
			// Never the whole state: it holds the code of an open question.
			var st struct {
				InProgress map[string]any `json:"in_progress"`
			}
			if b, err := os.ReadFile(filepath.Join(root, "state", "_update", "state.json")); err == nil && json.Unmarshal(b, &st) == nil {
				t.Logf("the update in progress: %v", st.InProgress)
			}
			out, _ := exec.Command("schtasks", "/Query", "/V", "/FO", "LIST", "/TN", selfupdate.AgentTask).CombinedOutput()
			t.Logf("the task: %s", out)
			for _, m := range r.tg.Messages() {
				t.Logf("message %d: %s", m.ID, m.Text)
			}
		}
		// The process can hold its file for a moment.
		for range 20 {
			if os.RemoveAll(root) == nil {
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
		t.Errorf("%s cannot be removed", root)
	})
	if err := initialize(root); err != nil {
		t.Fatal(err)
	}
	remote := testgit.NewAt(t, root)
	remote.Commit("first", map[string]string{"policy.txt": "first\n"})
	protectRemoteOwner(t, remote.Bare)
	r.remote = remote
	gh, _ := verifytest.FakeGH(t, "2.102.0")
	r.web = sourcetest.NewServer(t, sourcetest.GitHub, selfupdate.Repo)
	var key [24]byte
	rand.Read(key[:])
	token := "123:" + hex.EncodeToString(key[:])
	r.tg = faketg.New(t, token)
	protected, err := winsecure.ProtectToken([]byte(token))
	if err != nil {
		t.Fatal(err)
	}
	commands, files := map[string]any{}, map[string][]byte{}
	if scripts["apply"] == "" {
		scripts = map[string]string{"apply": "exit 0\r\n"}
	}
	for key, text := range scripts {
		p := filepath.Join(root, key+".ps1")
		commands[key], files[p] = []string{p}, []byte(text)
		if key == "check" {
			commands["check_timeout"] = "45s"
		}
	}
	instance, err := encodeWindowsConfig(map[string]any{
		"host": "example-host", "repo": map[string]any{"url": remote.Bare}, "commands": commands,
	})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := encodeWindowsConfig(map[string]any{
		"owner_id": updateOwner, "chat_id": updateOwner, "api_url": r.tg.URL, "instances": []string{"config-repo"},
		"updates": map[string]any{"check": false, "gh": gh, "test_server": r.web.URL()},
	})
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	files[r.exe], files[filepath.Join(root, "bot-token.dpapi")] = exe, protected
	files[filepath.Join(root, "config-repo.toml")], files[filepath.Join(root, "listener.toml")] = instance, listener
	for p, b := range files {
		if err := state.WriteFileAtomic(p, b, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	driver := filepath.Join(t.TempDir(), "register.ps1")
	if err := os.WriteFile(driver, []byte(registerTask), 0o600); err != nil {
		t.Fatal(err)
	}
	installer, err := filepath.Abs(filepath.Join("..", "..", "install.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	r.installer = installer
	if out, err := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", driver,
		"-Installer", installer, "-Executable", r.exe, "-Directory", root).CombinedOutput(); err != nil {
		t.Fatalf("register the task: %v: %s", err, out)
	}
	if err := (selfupdate.Schtasks{}).StartAgent(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.wait("the question of the first agent", "policy.txt")
	return r
}

// publish makes the release version with the binary exe, as release.yml
// packs it. With good false, its bundle is for another file.
func (r *updateRig) publish(version, exe string, good bool) {
	r.t.Helper()
	b, err := os.ReadFile(exe)
	if err != nil {
		r.t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range []struct {
		name string
		body []byte
	}{{"pullgate.exe", b}, {"CHANGELOG.md", []byte("# Changelog\n\n## [" + version + "](https://example.com) (2026-12-25)\n\n### Features\n\n* a new thing\n")}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o755, Size: int64(len(f.body)), Typeflag: tar.TypeReg}); err != nil {
			r.t.Fatal(err)
		}
		if _, err := tw.Write(f.body); err != nil {
			r.t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		r.t.Fatal(err)
	}
	h := sha256.Sum256(buf.Bytes())
	sum := hex.EncodeToString(h[:])
	if !good {
		sum = strings.Repeat("0", 64)
	}
	name := "pullgate_" + version + "_windows_amd64"
	r.web.Publish(version, map[string][]byte{
		name + ".tar.gz":        buf.Bytes(),
		name + ".sigstore.json": verifytest.GHOutput(verifytest.GitHubClaims(selfupdate.ReleasePolicy, name+".tar.gz", sum)),
	})
}

func (r *updateRig) say(text string) {
	r.seen = len(r.tg.Messages())
	r.tg.Say(updateOwner, updateOwner, text, false)
}

func (r *updateRig) until(what string, max time.Duration, ready func() bool) {
	r.t.Helper()
	for end := time.Now().Add(max); !ready(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// wait waits for a new message with text.
func (r *updateRig) wait(what, text string) faketg.Sent {
	r.t.Helper()
	var got faketg.Sent
	r.until(what, 3*time.Minute, func() bool {
		for _, m := range r.tg.Messages()[r.seen:] {
			if strings.Contains(m.Text, text) {
				got = m
				return true
			}
		}
		return false
	})
	return got
}

func (r *updateRig) version(want string) {
	r.t.Helper()
	out, err := exec.Command(r.exe, "version").Output()
	if err != nil || strings.TrimSpace(string(out)) != "pullgate "+want {
		r.t.Fatalf("pullgate.exe is %q (%v), want %s", out, err, want)
	}
}

func (r *updateRig) updateTaskGone() {
	r.t.Helper()
	r.until("the end of the update task", time.Minute, func() bool {
		return exec.Command("schtasks", "/Query", "/TN", selfupdate.UpdateTask).Run() != nil
	})
}

// resetGap lets the next /update through: the agent takes only one a
// minute, and the listener one in 10 seconds.
func (r *updateRig) resetGap() {
	r.t.Helper()
	time.Sleep(10 * time.Second)
	r.forgetCheck("_update")
}

// forgetCheck removes the time of the last check from the state of name,
// so the agent takes the next one now.
func (r *updateRig) forgetCheck(name string) {
	r.t.Helper()
	dir := state.Dir{Path: filepath.Join(r.root, "state", name)}
	var lock *os.File
	r.until("the lock of "+name, time.Minute, func() bool {
		var err error
		lock, err = dir.Lock(false)
		return err == nil
	})
	defer func() { _ = lock.Close() }()
	p := filepath.Join(dir.Path, "state.json")
	b, err := os.ReadFile(p)
	if err != nil {
		r.t.Fatal(err)
	}
	st := map[string]json.RawMessage{} // the other values stay as they are
	if err := json.Unmarshal(b, &st); err != nil {
		r.t.Fatal(err)
	}
	delete(st, "check_at")
	if b, err = json.Marshal(st); err != nil {
		r.t.Fatal(err)
	}
	if err := state.WriteFileAtomic(p, b, 0o600); err != nil {
		r.t.Fatal(err)
	}
}
