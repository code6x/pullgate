//go:build e2e

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/selfupdate"
	"github.com/code6x/pullgate/internal/source/sourcetest"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/telegram/faketg"
	"github.com/code6x/pullgate/internal/testgit"
	"github.com/code6x/pullgate/internal/verify/verifytest"
)

const updateRE = `^/Library/pullgate/state/_update/pullgate-update update-install$`

// macUpdate is a running pullgate 0.0.1 with a fake release server.
type macUpdate struct {
	*mac
	web  *sourcetest.Server
	seen int // the messages before the last step
}

// publish puts the release version on the fake server. b is its archive
// (nil: the one of contrib/macos/build.sh). With good false, its bundle is
// for another file.
func (m *macUpdate) publish(version string, b []byte, good bool) {
	m.t.Helper()
	name := archiveName(version)
	// The server adds a bundle with no use for an archive that has none of
	// its own name.
	bundle := strings.TrimSuffix(name, ".tar.gz") + ".sigstore.json"
	if b == nil {
		var err error
		if b, err = os.ReadFile(filepath.Join(os.Getenv("PULLGATE_DIST"), name)); err != nil {
			m.t.Fatal(err)
		}
	}
	sum := strings.Repeat("0", 64)
	if good {
		h := sha256.Sum256(b)
		sum = hex.EncodeToString(h[:])
	}
	m.web.Publish(version, map[string][]byte{
		name:   b,
		bundle: verifytest.GHOutput(verifytest.GitHubClaims(selfupdate.ReleasePolicy, name, sum)),
	})
}

// scriptRelease is the archive of a release whose pullgate is a shell
// script that says its version; agent is what its agent does.
func scriptRelease(t *testing.T, version, agent string, configs ...string) []byte {
	t.Helper()
	answer := "ok"
	if len(configs) > 0 {
		answer = configs[0]
	}
	text := "#!/bin/sh\ncase $1 in\nversion) echo pullgate " + version + " ;;\ncheck-configs) echo '" + answer + "' ;;\nagent) " + agent + " ;;\n*) exit 1 ;;\nesac\n"
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	err := tw.WriteHeader(&tar.Header{Name: "pullgate", Mode: 0o755, Size: int64(len(text)), Typeflag: tar.TypeReg})
	if err == nil {
		_, err = io.WriteString(tw, text)
	}
	if err := errors.Join(err, tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func (m *macUpdate) say(text string) {
	m.seen = len(m.tg.Messages())
	m.tg.Say(macOwner, macOwner, text, false)
}

// answer waits for a message with text after the last say.
func (m *macUpdate) answer(what, text string, max time.Duration) faketg.Sent {
	m.t.Helper()
	for end := time.Now().Add(max); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		for _, s := range m.tg.Messages()[m.seen:] {
			if strings.Contains(s.Text, text) {
				return s
			}
		}
	}
	m.t.Fatalf("timed out: %s", what)
	return faketg.Sent{}
}

// ask sends /update and waits for the question about version.
func (m *macUpdate) ask(version string) faketg.Sent {
	m.t.Helper()
	m.resetGap()
	m.say("/update")
	q := m.answer("the question about "+version, "Update pullgate to <code>"+version+"</code>?", 90*time.Second)
	if len(q.Buttons) != 2 {
		m.t.Fatalf("the question has %d buttons", len(q.Buttons))
	}
	return q
}

// resetGap lets the next /update through: the agent takes one a minute,
// the listener one in 10 seconds.
func (m *macUpdate) resetGap() {
	m.t.Helper()
	time.Sleep(10 * time.Second)
	dir := state.Dir{Path: filepath.Join(macRoot, "state", spool.SelfName)}
	var lock *os.File
	m.wait("the lock of the updates", func() bool {
		var err error
		lock, err = dir.Lock(false)
		return err == nil
	})
	defer func() { _ = lock.Close() }()
	p := filepath.Join(dir.Path, "state.json")
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	st := map[string]json.RawMessage{} // the other values stay as they are
	if err := errors.Join(err, json.Unmarshal(b, &st)); err != nil {
		m.t.Fatal(err)
	}
	delete(st, "check_at")
	if b, err = json.Marshal(st); err != nil {
		m.t.Fatal(err)
	}
	if err := state.WriteFileAtomic(p, b, 0o600); err != nil {
		m.t.Fatal(err)
	}
}

// over checks that version runs, and that nothing of the update is left.
func (m *macUpdate) over(version string) {
	m.t.Helper()
	job := updateJob(macRoot)
	m.wait("the end of the update job", func() bool {
		loaded, err := job.Loaded(context.Background())
		_, ferr := os.Lstat(job.Path())
		return err == nil && !loaded && errors.Is(ferr, os.ErrNotExist)
	})
	if out := m.must("version"); out != "pullgate "+version+"\n" {
		m.t.Fatalf("installed %q, want %s", out, version)
	}
	m.wait("one agent and one listener", func() bool {
		return len(processes(m.t, agentRE)) == 1 && len(processes(m.t, listenRE)) == 1
	})
}

// TestMacOSUpdate runs /update for real: the launchd job of the agent, the
// one of the update, a fake Telegram, a fake release server and a fake gh.
func TestMacOSUpdate(t *testing.T) {
	m := &macUpdate{mac: newMac(t)}
	at := func(p string) string { return filepath.Join(macRoot, p) }
	if out, err := m.install("--version", "0.0.1", "--from-dir", m.release("0.0.1", nil), "--gh", m.gh); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	if b, err := os.ReadFile(at("bin/gh")); err != nil || !bytes.Contains(b, []byte("gh version")) {
		t.Fatalf("the installer did not keep the gh: %v", err)
	}
	if err := os.Mkdir(at("repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	remote := testgit.NewAt(t, at("repo"))
	first := remote.Commit("first", map[string]string{"policy.txt": "one\n"})
	script := filepath.Join(t.TempDir(), "apply.sh")
	log := at("applied.txt")
	writeFile(t, script, "#!/bin/sh\nset -eu\necho start >>'"+log+"'\nsleep 45\necho end >>'"+log+"'\n", 0o755)
	if out, err := m.setup(m.token, "--instance", "config-repo", "--repo", remote.Bare, "--apply", script, "--api-url", m.tg.URL); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	m.web = sourcetest.NewServer(t, sourcetest.GitHub, selfupdate.Repo)
	cfg, err := os.ReadFile(at("listener.toml"))
	if err != nil {
		t.Fatal(err)
	}
	// The gh is the one that the installer kept.
	writeFile(t, at("listener.toml"), string(cfg)+"\n[updates]\ncheck = false\ntest_server = \""+m.web.URL()+"\"\n", 0o644)
	m.publish("0.0.2", nil, true)
	m.must("start")
	question := m.question(first)
	if out := m.must("doctor"); strings.Contains(out, "FAIL") || !strings.Contains(out, "OK the GitHub CLI for the check of /update") || !strings.Contains(out, "WARN the release server of /update") {
		t.Fatalf("doctor:\n%s", out)
	}

	// A good update, sent while an apply runs: it waits for the end.
	ask := m.ask("0.0.2")
	if !strings.Contains(ask.Text, "Installed now: <code>0.0.1</code>") {
		t.Fatalf("the question: %s", ask.Text)
	}
	m.tg.Tap(macOwner+1, macOwner, ask.ID, ask.Buttons[0].CallbackData)
	m.wait("the refused tap", func() bool { return len(m.tg.CallbackAnswers()) > 0 })
	m.tg.Tap(macOwner, macOwner, question.ID, question.Buttons[0].CallbackData)
	m.wait("the start of the apply", func() bool {
		b, _ := os.ReadFile(log)
		return string(b) == "start\n"
	})
	m.tg.Tap(macOwner, macOwner, ask.ID, ask.Buttons[0].CallbackData)
	m.wait("the update job", func() bool { return len(processes(t, updateRE)) == 1 })
	if b, _ := os.ReadFile(log); string(b) != "start\n" {
		t.Fatalf("the update job started only after the apply, so this proves nothing: %q", b)
	}
	m.answer("the good update", "✅ pullgate is updated: <code>0.0.1</code> → <code>0.0.2</code>", 3*time.Minute)
	if b, _ := os.ReadFile(log); string(b) != "start\nend\n" {
		t.Fatalf("the update cut off the apply: %q", b)
	}
	if out := m.must("status", "config-repo"); !strings.Contains(out, "applied:     "+first) {
		t.Fatalf("the apply does not count:\n%s", out)
	}
	m.over("0.0.2")
	if out := m.must("doctor"); strings.Contains(out, "FAIL") {
		t.Fatalf("doctor after the update:\n%s", out)
	}

	// A release that fails its check is never offered.
	m.publish("0.0.3", scriptRelease(t, "0.0.3", "exit 1"), false)
	m.resetGap()
	m.say("/update")
	if s := m.answer("the release with a bad attestation", "so it is not offered", 90*time.Second); !strings.Contains(s.Text, "no verified statement names the file") {
		t.Fatalf("the release was refused for another reason: %s", s.Text)
	}

	// The files change between the question and the tap.
	m.publish("0.0.4", scriptRelease(t, "0.0.4", "exit 1"), true)
	ask = m.ask("0.0.4")
	m.publish("0.0.4", scriptRelease(t, "0.0.4", "exit 2"), true)
	m.tg.Tap(macOwner, macOwner, ask.ID, ask.Buttons[0].CallbackData)
	if s := m.answer("the changed release", "Nothing was installed", 90*time.Second); !strings.Contains(s.Text, "of the question") {
		t.Fatalf("the changed release was refused for another reason: %s", s.Text)
	}
	m.over("0.0.2")

	// A release that would refuse a config of this Mac.
	m.publish("0.0.4", scriptRelease(t, "0.0.4", "exit 1", "refused: config-repo.toml: [watch] paths: Fix: use gate/**"), true)
	ask = m.ask("0.0.4")
	m.tg.Tap(macOwner, macOwner, ask.ID, ask.Buttons[0].CallbackData)
	if s := m.answer("the release that refuses a config", "Nothing was installed", 90*time.Second); !strings.Contains(s.Text, "pullgate 0.0.4 refuses a config of this host: config-repo.toml: [watch] paths: Fix: use gate/**") {
		t.Fatalf("the reason is another one: %s", s.Text)
	}
	m.over("0.0.2")

	// A new version whose agent does not stay up, and a crash of the update
	// while it is in place: launchd starts the update again, and the old
	// version comes back. A reboot is the same start of the same job.
	m.publish("0.0.5", scriptRelease(t, "0.0.5", "sleep 2; exit 1"), true)
	ask = m.ask("0.0.5")
	m.tg.Tap(macOwner, macOwner, ask.ID, ask.Buttons[0].CallbackData)
	m.wait("the new version in its place", func() bool {
		out, err := m.pg("version")
		return err == nil && out == "pullgate 0.0.5\n"
	})
	job, err := os.ReadFile(updateJob(macRoot).Path())
	if err != nil || !bytes.Contains(job, []byte("<key>RunAtLoad</key><true/>")) {
		t.Fatalf("the update would not go on after a reboot: %v\n%s", err, job)
	}
	old := processes(t, updateRE)
	if len(old) != 1 {
		t.Fatalf("the update job: %v", old)
	}
	if out, err := exec.Command("/bin/kill", "-KILL", old[0][1]).CombinedOutput(); err != nil {
		t.Fatalf("kill: %v: %s", err, out)
	}
	m.wait("the update job again", func() bool {
		p := processes(t, updateRE)
		return len(p) == 1 && p[0] != old[0]
	})
	back := m.answer("the way back", "❌ The update to <code>0.0.5</code> failed", 4*time.Minute)
	if !strings.Contains(back.Text, "pullgate <code>0.0.2</code> is back.") {
		t.Fatalf("the way back had problems: %s", back.Text)
	}
	m.over("0.0.2")
	m.say("/status")
	m.answer("the old agent answers", "config-repo", 90*time.Second)

	// The installer ends an update that is not finished.
	stuck := updateJob(macRoot)
	stuck.Args = []string{"/bin/sleep", "1000"}
	if err := stuck.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if out, err := m.install("--version", "0.0.1", "--from-dir", m.release("0.0.1", nil), "--gh", m.gh); err != nil || !strings.Contains(out, "Updated pullgate to 0.0.1, and it runs") {
		t.Fatalf("the installer with an unfinished update: %v\n%s", err, out)
	}
	m.over("0.0.1")
	if err := stuck.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if out, err := m.install("--remove"); err != nil {
		t.Fatalf("remove: %v\n%s", err, out)
	}
	if loaded, err := stuck.Loaded(context.Background()); err != nil || loaded {
		t.Fatalf("the update job after the remove: %v, %v", loaded, err)
	}
}
