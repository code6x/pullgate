//go:build e2e

package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/listener"
	"github.com/code6x/pullgate/internal/macos"
	"github.com/code6x/pullgate/internal/selfupdate"
	"github.com/code6x/pullgate/internal/telegram/faketg"
	"github.com/code6x/pullgate/internal/testgit"
	"github.com/code6x/pullgate/internal/verify"
	"github.com/code6x/pullgate/internal/verify/verifytest"
)

// mac is a real setup in /Library/pullgate with the real launchd job, and
// a fake Telegram.
type mac struct {
	t     *testing.T
	gh    string // a fake gh
	bin   string
	tg    *faketg.Server
	token string
}

const macOwner = 4242

// pg runs a command of the installed pullgate, and returns its output.
func (m *mac) pg(args ...string) (string, error) {
	m.t.Helper()
	out, err := exec.Command(m.bin, args...).CombinedOutput()
	if bytes.Contains(out, []byte(m.token)) {
		m.t.Fatalf("pullgate %s printed the token", args[0])
	}
	return string(out), err
}

func (m *mac) must(args ...string) string {
	m.t.Helper()
	out, err := m.pg(args...)
	if err != nil {
		m.t.Fatalf("pullgate %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// setup runs pullgate setup in a terminal, and types typed at its prompt.
func (m *mac) setup(typed string, args ...string) (string, error) {
	m.t.Helper()
	script := `set timeout 60
spawn -noecho {*}$argv
expect {
  "it is not shown" { sleep 1; send -- "$env(TYPED)\r"; exp_continue }
  eof
}
exit [lindex [wait] 3]`
	file := filepath.Join(m.t.TempDir(), "setup.exp")
	writeFile(m.t, file, script, 0o644)
	cmd := exec.Command("/usr/bin/expect", append([]string{"-f", file, m.bin, "setup"}, args...)...)
	cmd.Env = append(os.Environ(), "TYPED="+typed)
	var shown syncBuffer
	cmd.Stdout, cmd.Stderr = &shown, &shown
	done := make(chan struct{})
	go func() { // the owner sends the pairing code
		for {
			if code := regexp.MustCompile(`\s([0-9]{4} [0-9]{4})\s`).FindStringSubmatch(shown.String()); code != nil {
				m.tg.Say(macOwner, macOwner, code[1], false)
				return
			}
			select {
			case <-done:
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
	}()
	err := cmd.Run()
	close(done)
	out := []byte(shown.String())
	if typed != "" && bytes.Contains(out, []byte(typed)) {
		m.t.Fatal("setup showed what was typed at the prompt of the token")
	}
	return string(out), err
}

// syncBuffer is a buffer that can be read while a program writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (m *mac) wait(what string, ready func() bool) {
	m.t.Helper()
	for end := time.Now().Add(90 * time.Second); !ready(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			m.t.Fatalf("timed out: %s", what)
		}
	}
}

// question waits for the question about the commit sha.
func (m *mac) question(sha string) faketg.Sent {
	m.t.Helper()
	var q faketg.Sent
	m.wait("the question for "+sha, func() bool {
		for _, s := range m.tg.Messages() {
			if len(s.Buttons) == 2 && strings.Contains(s.Text, "Full: <code>"+sha+"</code>") {
				q = s
				return true
			}
		}
		return false
	})
	return q
}

func (m *mac) message(what string, parts ...string) {
	m.t.Helper()
	m.wait("the message "+what, func() bool {
		for _, s := range m.tg.Messages() {
			ok := true
			for _, p := range parts {
				ok = ok && strings.Contains(s.Text, p)
			}
			if ok {
				return true
			}
		}
		return false
	})
}

// processes are the processes whose command matches re, as "user pid".
func processes(t *testing.T, re string) [][2]string {
	t.Helper()
	out, err := exec.Command("/bin/ps", "-axo", "user=,pid=,command=").Output()
	if err != nil {
		t.Fatal(err)
	}
	var found [][2]string
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) > 2 && regexp.MustCompile(re).MatchString(strings.Join(f[2:], " ")) {
			found = append(found, [2]string{f[0], f[1]})
		}
	}
	return found
}

const (
	agentRE  = `^/Library/pullgate/bin/pullgate agent$`
	listenRE = `^/Library/pullgate/bin/pullgate listen$`
)

func newMac(t *testing.T) *mac {
	t.Helper()
	if os.Geteuid() != 0 || os.Getenv("CI") == "" {
		t.Skip("needs root, and changes the Mac: only on CI, with sudo")
	}
	if os.Getenv("PULLGATE_DIST") == "" {
		t.Fatal("PULLGATE_DIST names no folder with the archives 0.0.1 and 0.0.2 of contrib/macos/build.sh")
	}
	var b [24]byte
	_, _ = rand.Read(b[:])
	m := &mac{t: t, bin: binFile(macRoot), token: "123:" + hex.EncodeToString(b[:])}
	m.tg = faketg.New(t, m.token)
	clean := func() {
		_ = updateJob(macRoot).Stop(context.Background())
		_ = agentJob(macRoot).Stop(context.Background())
		if err := os.RemoveAll(macRoot); err != nil {
			t.Error(err)
		}
	}
	for _, p := range []string{macRoot, agentJob(macRoot).Path(), updateJob(macRoot).Path()} {
		if _, err := os.Lstat(p); err == nil {
			t.Fatalf("%s is there: this test would remove a real install", p)
		}
	}
	t.Cleanup(func() {
		log, _ := os.ReadFile(logFile(macRoot))
		if bytes.Contains(log, []byte(m.token)) {
			t.Error("the log holds the token")
		}
		if t.Failed() {
			t.Logf("agent.log:\n%s", bytes.ReplaceAll(log, []byte(m.token), []byte("[token]")))
			for _, s := range m.tg.Messages() {
				t.Logf("%s: %s", s.Method, s.Text)
			}
		}
		clean()
	})
	// In a folder that only root can change, up to /: the installer checks.
	ghDir, err := os.MkdirTemp("/private/var/root", "pullgate-e2e")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(ghDir) })
	m.gh = filepath.Join(ghDir, "gh")
	writeFile(t, m.gh, `#!/bin/sh
if [ "$1" = --version ]; then echo "gh version 2.102.0 (2026-09-30)"; exit 0; fi
while [ $# -gt 0 ]; do
  if [ "$1" = --bundle ]; then b=$2; fi
  shift
done
if grep -q BROKEN "$b"; then echo "signature does not verify" >&2; exit 1; fi
cat "$b"
`, 0o755)
	return m
}

func archiveName(version string) string {
	return "pullgate_" + version + "_darwin_" + runtime.GOARCH + ".tar.gz"
}

// release makes a folder with the three files of a release: the archive b
// (nil: the one that contrib/macos/build.sh made, downloaded with curl), its
// SHA256SUMS, and a bundle that the fake gh accepts.
func (m *mac) release(version string, b []byte) string {
	m.t.Helper()
	dir, name := m.t.TempDir(), archiveName(version)
	file := filepath.Join(dir, name)
	if b == nil {
		srv := httptest.NewServer(http.FileServer(http.Dir(os.Getenv("PULLGATE_DIST"))))
		defer srv.Close()
		if out, err := exec.Command("/usr/bin/curl", "-fsS", "-o", file, srv.URL+"/"+name).CombinedOutput(); err != nil {
			m.t.Fatalf("curl: %v\n%s", err, out)
		}
		var err error
		if b, err = os.ReadFile(file); err != nil {
			m.t.Fatal(err)
		}
	}
	h := sha256.Sum256(b)
	sum := hex.EncodeToString(h[:])
	id := selfupdate.ReleasePolicy.GitHubIdentity()
	writeFile(m.t, file, string(b), 0o644)
	writeFile(m.t, filepath.Join(dir, "SHA256SUMS"), sum+"  "+name+"\n", 0o644)
	writeFile(m.t, filepath.Join(dir, "pullgate_"+version+".sigstore.json"), string(verifytest.GHOutput(verify.Claims{
		SubjectName: name, SubjectSHA256: sum, Issuer: verify.GitHubIssuer, Identity: id,
		Repository: selfupdate.Repo, RepositoryID: selfupdate.RepoID, Workflow: id,
		Ref: selfupdate.ReleasePolicy.Ref, Runner: verify.GitHubHosted, PredicateType: verify.SLSAProvenance,
	})), 0o644)
	return dir
}

// install runs install-macos.sh.
func (m *mac) install(args ...string) (string, error) {
	m.t.Helper()
	out, err := exec.Command("/bin/sh", append([]string{"../../install-macos.sh"}, args...)...).CombinedOutput()
	return string(out), err
}

// installLost runs install-macos.sh, and reads its output no more from the
// moment when the installed pullgate said that the release is good, as after
// a lost connection. The swap comes next.
func (m *mac) installLost(args ...string) error {
	m.t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		m.t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", append([]string{"../../install-macos.sh"}, args...)...)
	cmd.Stdout, cmd.Stderr = w, w
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		m.t.Fatal(err)
	}
	var out strings.Builder
	for lines := bufio.NewScanner(r); !strings.HasPrefix(out.String(), "verified") && !strings.Contains(out.String(), "\nverified"); {
		if !lines.Scan() {
			_ = cmd.Wait()
			m.t.Fatalf("the installer ended before the swap:\n%s", out.String())
		}
		out.WriteString(lines.Text() + "\n")
	}
	_ = r.Close()
	return cmd.Wait()
}

// firstInstall installs 0.0.1, after each kind of bad release was refused.
func (m *mac) firstInstall() {
	m.t.Helper()
	dir := m.release("0.0.1", nil)
	args := []string{"--version", "0.0.1", "--from-dir", dir, "--gh", m.gh}
	read := func(n string) string {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			m.t.Fatal(err)
		}
		return string(b)
	}
	refuse := func(what, want string, args ...string) {
		m.t.Helper()
		out, err := m.install(args...)
		if err == nil || !strings.Contains(out, want) {
			m.t.Fatalf("%s: %v\n%s", what, err, out)
		}
		if _, err := os.Lstat(m.bin); err == nil {
			m.t.Fatalf("%s: pullgate was installed", what)
		}
	}
	const bundle = "pullgate_0.0.1.sigstore.json"
	good := read(bundle)
	writeFile(m.t, filepath.Join(dir, bundle), "BROKEN", 0o644)
	refuse("a bad attestation", "attestation of the release is not valid", args...)
	writeFile(m.t, filepath.Join(dir, bundle), good, 0o644)
	sums := read("SHA256SUMS")
	writeFile(m.t, filepath.Join(dir, "SHA256SUMS"), strings.Repeat("0", 64)+"  "+archiveName("0.0.1")+"\n", 0o644)
	refuse("a wrong SHA-256", "is not the one line of SHA256SUMS", args...)
	writeFile(m.t, filepath.Join(dir, "SHA256SUMS"), sums, 0o644)
	refuse("another --sha256", "not the one of --sha256", "--version", "0.0.1", "--from-dir", dir, "--sha256", strings.Repeat("0", 64))
	refuse("an old build with a new name", `says "pullgate 0.0.1"`, "--version", "0.0.9", "--from-dir", m.release("0.0.9", []byte(read(archiveName("0.0.1")))), "--gh", m.gh)
	other := filepath.Join(testgit.PrivateDir(m.t), "gh")
	writeFile(m.t, other, "#!/bin/sh\ntouch "+other+".ran\n", 0o777)
	refuse("a gh that others can change", "other users can write", "--version", "0.0.1", "--from-dir", dir, "--gh", other)
	if _, err := os.Lstat(other + ".ran"); err == nil {
		m.t.Fatal("a gh that others can change ran as root")
	}
	oldGh := filepath.Join(filepath.Dir(m.gh), "old-gh")
	writeFile(m.t, oldGh, "#!/bin/sh\necho 'gh version 2.92.9 (2026-01-01)'\n", 0o755)
	refuse("an old gh", "is not gh 2.93.0 or newer", "--version", "0.0.1", "--from-dir", dir, "--gh", oldGh)
	writeFile(m.t, filepath.Join(dir, "SHA256SUMS"), strings.Repeat("0", 64)+"  pullgate_0.0.1_linux_amd64.tar.gz\n", 0o644)
	refuse("a release with no macOS file", "has no file "+archiveName("0.0.1"), args...)
	writeFile(m.t, filepath.Join(dir, "SHA256SUMS"), sums, 0o644)
	refuse("an empty --sha256", "needs a value", "--version", "0.0.1", "--from-dir", dir, "--sha256", "")
	if err := exec.Command("/bin/chmod", "+a", "everyone allow add_file", macRoot).Run(); err != nil {
		m.t.Fatal(err)
	}
	refuse("a folder with an ACL", "has an ACL", args...)
	if err := exec.Command("/bin/chmod", "-N", macRoot).Run(); err != nil {
		m.t.Fatal(err)
	}
	// The rest of a run that a power loss ended goes, and one of today stays.
	left, today := filepath.Join(macRoot, "tmp", "install.left"), filepath.Join(macRoot, "tmp", "install.today")
	for _, d := range []string{left, today} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			m.t.Fatal(err)
		}
	}
	if err := os.Chtimes(left, time.Time{}, time.Now().Add(-25*time.Hour)); err != nil {
		m.t.Fatal(err)
	}
	if out, err := m.install(args...); err != nil || !strings.Contains(out, "Installed pullgate 0.0.1") {
		m.t.Fatalf("install: %v\n%s", err, out)
	}
	if _, err := os.Lstat(left); err == nil {
		m.t.Fatal("the rest of an old run is still there")
	}
	if err := os.Remove(today); err != nil {
		m.t.Fatalf("the folder of another run: %v", err)
	}
	if out := m.must("version"); out != "pullgate 0.0.1\n" {
		m.t.Fatalf("installed %q", out)
	}
	if runtime.GOARCH == "arm64" {
		if out, err := exec.Command("/usr/bin/codesign", "--verify", "--strict", m.bin).CombinedOutput(); err != nil {
			m.t.Fatalf("codesign: %v\n%s", err, out)
		}
	}
	// With the SHA-256 of the owner instead of gh, as on macOS 10.15.
	if out, err := m.install("--version", "0.0.1", "--from-dir", dir, "--sha256", sums[:64]); err != nil {
		m.t.Fatalf("install with --sha256: %v\n%s", err, out)
	}
}

// updates updates the running pullgate to 0.0.2, after an update that the
// old version refused, and one whose agent does not start.
func (m *mac) updates() {
	m.t.Helper()
	bad := m.release("0.0.2", nil)
	writeFile(m.t, filepath.Join(bad, "pullgate_0.0.2.sigstore.json"), "BROKEN", 0o644)
	if out, err := m.install("--version", "0.0.2", "--from-dir", bad, "--gh", m.gh); err == nil || !strings.Contains(out, "the installed pullgate refused the release") {
		m.t.Fatalf("an update that the old version refuses: %v\n%s", err, out)
	}
	swapped := filepath.Join(macRoot, "tmp", "swapped") // one line for each install of 0.0.3
	// fake is a release with a shell script as its pullgate. Each install
	// writes a line to swapped.
	fake := func(v, cases string) []string {
		text := "#!/bin/sh\ncase $1 in\nversion) echo pullgate " + v + " ;;\ninstall-binary) cp \"$0\" " + m.bin + ".new; chmod 755 " + m.bin + ".new; mv " + m.bin + ".new " + m.bin + "; echo >>" + swapped + " ;;\n" + cases + "*) echo broken >&2; exit 1 ;;\nesac\n"
		var b bytes.Buffer
		gz := gzip.NewWriter(&b)
		tw := tar.NewWriter(gz)
		if err := errors.Join(tw.WriteHeader(&tar.Header{Name: "pullgate", Mode: 0o755, Size: int64(len(text))}), func() error { _, err := io.WriteString(tw, text); return err }(), tw.Close(), gz.Close()); err != nil {
			m.t.Fatal(err)
		}
		return []string{"--version", v, "--from-dir", m.release(v, b.Bytes()), "--gh", m.gh}
	}
	broken := fake("0.0.3", "")
	if out, err := m.install(broken...); err == nil || !strings.Contains(out, "the old version runs") {
		m.t.Fatalf("an update that does not start: %v\n%s", err, out)
	}
	if out := m.must("version"); out != "pullgate 0.0.1\n" || len(processes(m.t, agentRE)) != 1 {
		m.t.Fatalf("after an update that failed: %q, %v", out, processes(m.t, agentRE))
	}
	if err := m.installLost(broken...); err == nil {
		m.t.Fatal("an update that does not start passed, with a lost connection")
	}
	if b, err := os.ReadFile(swapped); err != nil || string(b) != "\n\n" {
		m.t.Fatalf("the broken version was not installed twice: %q, %v", b, err)
	}
	if out := m.must("version"); out != "pullgate 0.0.1\n" || len(processes(m.t, agentRE)) != 1 {
		m.t.Fatalf("after an update that failed with a lost connection: %q, %v", out, processes(m.t, agentRE))
	}
	// The agent of this one runs, but its listener ends again and again.
	deaf := fake("0.0.4", "start) /bin/launchctl kickstart -k system/"+macos.AgentLabel+" ;;\nagent) while :; do \"$0\" listen; sleep 5; done ;;\nlisten) sleep 3; exit 1 ;;\n")
	if out, err := m.install(deaf...); err == nil || !strings.Contains(out, "its listener did not stay up") || !strings.Contains(out, "the old version runs") {
		m.t.Fatalf("an update whose listener does not stay up: %v\n%s", err, out)
	}
	if b, err := os.ReadFile(swapped); err != nil || string(b) != "\n\n\n" {
		m.t.Fatalf("the version without a listener was not installed: %q, %v", b, err)
	}
	if out := m.must("version"); out != "pullgate 0.0.1\n" || len(processes(m.t, listenRE)) != 1 {
		m.t.Fatalf("after an update without a listener: %q, %v", out, processes(m.t, listenRE))
	}
	old := processes(m.t, agentRE)[0]
	good := []string{"--version", "0.0.2", "--from-dir", m.release("0.0.2", nil), "--gh", m.gh}
	if out, err := m.install(good...); err != nil || !strings.Contains(out, "Updated pullgate to 0.0.2, and it runs") {
		m.t.Fatalf("update: %v\n%s", err, out)
	}
	if a := processes(m.t, agentRE); m.must("version") != "pullgate 0.0.2\n" || len(a) != 1 || a[0] == old {
		m.t.Fatalf("after the update: %v", a)
	}
	if err := m.installLost(good...); err != nil || len(processes(m.t, agentRE)) != 1 {
		m.t.Fatalf("a good install with a lost connection: %v, %v", err, processes(m.t, agentRE))
	}
	down := []string{"--version", "0.0.1", "--from-dir", m.release("0.0.1", nil), "--gh", m.gh}
	if out, err := m.install(down...); err != nil || !strings.Contains(out, "This is a downgrade: replacing pullgate 0.0.2") {
		m.t.Fatalf("a downgrade: %v\n%s", err, out)
	}
	if out, err := m.install(good...); err != nil || strings.Contains(out, "downgrade") {
		m.t.Fatalf("the update after the downgrade: %v\n%s", err, out)
	}
	// An installed program that does not run cannot check a release.
	writeFile(m.t, m.bin+".broken", "#!/bin/sh\nexit 126\n", 0o755)
	if err := errors.Join(os.Rename(m.bin, m.bin+".good"), os.Rename(m.bin+".broken", m.bin)); err != nil {
		m.t.Fatal(err)
	}
	out, err := m.install(good...)
	if rerr := os.Rename(m.bin+".good", m.bin); rerr != nil {
		m.t.Fatal(rerr)
	}
	if err == nil || !strings.Contains(out, "the installed pullgate does not run") || !strings.Contains(out, "--sha256") {
		m.t.Fatalf("an update of a program that does not run: %v\n%s", err, out)
	}
}

func writeFile(t *testing.T, p, text string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(p, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

// TestMacOSEndToEnd: the setup with the token typed in a terminal, the
// real launchd job, a question, a tap, an apply, a health check that
// fails with its rollback, and the end of every process.
func TestMacOSEndToEnd(t *testing.T) {
	m := newMac(t)
	m.firstInstall()
	const name = "config-repo"
	at := func(p string) string { return filepath.Join(macRoot, p) }
	if err := os.Mkdir(at("repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	remote := testgit.NewAt(t, at("repo"))
	first := remote.Commit("first", map[string]string{"policy.txt": "good one\n"})
	applied := at("applied.txt")
	script := filepath.Join(t.TempDir(), "apply.sh")
	// It leaves a process in its group behind.
	writeFile(t, script, `#!/bin/sh
set -eu
sleep 98765 >/dev/null 2>&1 &
cat "$PULLGATE_TREE/policy.txt" >'`+applied+`'
`, 0o755)
	args := []string{"--instance", name, "--repo", remote.Bare, "--apply", script,
		"--api-url", m.tg.URL}

	// Nothing is written after a bad token, and none is shown.
	if out, err := m.setup("not a token at all", args...); err == nil || !strings.Contains(out, "not a bot token") {
		t.Fatalf("setup with a bad token: %v\n%s", err, out)
	}
	if out, err := m.setup("124:"+strings.Repeat("x", 30), args...); err == nil || !strings.Contains(out, "the token does not work") {
		t.Fatalf("setup with the token of no bot: %v\n%s", err, out)
	}
	for _, p := range []string{"bot-token", "listener.toml", name + ".toml", name + "-apply"} {
		if _, err := os.Lstat(at(p)); err == nil {
			t.Fatalf("%s was written by a setup that failed", p)
		}
	}
	if out, err := m.pg("start"); err == nil {
		t.Fatalf("start with no setup: %s", out)
	}
	if out, err := m.setup(m.token, args...); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	if fi, err := os.Stat(at("bot-token")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the token file: %v %v", fi, err)
	}
	if out, err := m.setup(m.token, args...); err == nil || !strings.Contains(out, "is there already") {
		t.Fatalf("a second setup: %v\n%s", err, out)
	}

	// check, summary and health, added by hand as the README says.
	who := at("tmp") // a folder that the check must not read
	writeFile(t, at("check.sh"), `#!/bin/sh
set -eu
if ls '`+who+`' 2>/dev/null || cat '`+at("bot-token")+`' 2>/dev/null; then echo "the check can read files of root"; exit 1; fi
test -r "$PULLGATE_TREE/policy.txt"
sleep 87654 >/dev/null 2>&1 &
/usr/bin/perl -e 'use POSIX; exit if fork; POSIX::setsid(); exec "sleep", "76543"' >/dev/null 2>&1
`, 0o755)
	writeFile(t, at("summary.sh"), "#!/bin/sh\necho \"summary by $(id -un), groups $(id -G)\"\n", 0o755)
	writeFile(t, at("health.sh"), "#!/bin/sh\ngrep -q good '"+applied+"'\n", 0o755)
	cfg, err := os.ReadFile(at(name + ".toml"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace("on_failure = \"rollback\"\nhost = \"example-host\"\n"+string(cfg), "[commands]\n",
		fmt.Sprintf("[commands]\ncheck = [%q]\nsummary = [%q]\nhealth = [%q]\n", at("check.sh"), at("summary.sh"), at("health.sh")), 1)
	writeFile(t, at(name+".toml"), text, 0o644)

	if out := m.must("doctor"); !strings.Contains(out, "WARN the launchd job") || strings.Contains(out, "FAIL") {
		t.Fatalf("doctor before the start:\n%s", out)
	}
	m.must("start")
	m.wait("the agent and the listener", func() bool {
		return len(processes(t, agentRE)) == 1 && len(processes(t, listenRE)) == 1
	})
	if p := processes(t, listenRE)[0]; p[0] != "_pullgate" {
		t.Fatalf("the listener runs as %s", p[0])
	}
	if out := m.must("doctor"); strings.Contains(out, "FAIL") || strings.Contains(out, "WARN") || !strings.Contains(out, "OK the listener\n") {
		t.Fatalf("doctor after the start:\n%s", out)
	}

	// The tap of the owner counts, and no other one.
	q := m.question(first)
	u, err := user.Lookup("_pullgatecheck")
	if err != nil {
		t.Fatal(err)
	}
	l, err := user.Lookup("_pullgate")
	if err != nil {
		t.Fatal(err)
	}
	// macOS counts every local user in some groups of its own (everyone,
	// localaccounts); none of root, of the admins or of the listener.
	got := regexp.MustCompile(`summary by _pullgatecheck, groups ([0-9 ]+)`).FindStringSubmatch(q.Text)
	if got == nil || strings.Fields(got[1])[0] != u.Gid {
		t.Fatalf("the summary did not run as _pullgatecheck with its group %s:\n%s", u.Gid, q.Text)
	}
	for _, g := range strings.Fields(got[1]) {
		if g == "0" || g == "20" || g == "80" || g == l.Gid {
			t.Fatalf("the summary ran with the group %s", g)
		}
	}
	if left := processes(t, `^sleep (87654|76543)$`); len(left) != 0 {
		t.Fatalf("the check left processes: %v", left)
	}
	m.tg.Tap(macOwner+1, macOwner, q.ID, q.Buttons[0].CallbackData)
	m.wait("the answer to the wrong user", func() bool { return len(m.tg.CallbackAnswers()) > 0 })
	if m.tg.CallbackAnswers()[0] != listener.Closed {
		t.Fatalf("the wrong user got %q", m.tg.CallbackAnswers()[0])
	}
	if _, err := os.Lstat(applied); err == nil {
		t.Fatal("apply ran before the tap of the owner")
	}
	m.tg.Tap(macOwner, macOwner, q.ID, q.Buttons[0].CallbackData)
	m.wait("the status of the first commit", func() bool {
		return strings.Contains(m.must("status", name), "applied:     "+first)
	})
	if b, err := os.ReadFile(applied); err != nil || string(b) != "good one\n" {
		t.Fatalf("applied %q, %v", b, err)
	}
	if left := processes(t, `^sleep 98765$`); len(left) != 0 {
		t.Fatalf("the apply left processes: %v", left)
	}

	// A health check that fails brings the first commit back.
	bad := remote.Commit("second", map[string]string{"policy.txt": "bad\n"})
	m.tg.Say(macOwner, macOwner, "/check", false)
	q = m.question(bad)
	m.tg.Tap(macOwner, macOwner, q.ID, q.Buttons[0].CallbackData)
	m.message("about the rollback", "❌", bad[:7])
	m.wait("the rollback", func() bool {
		b, err := os.ReadFile(applied)
		return err == nil && string(b) == "good one\n"
	})
	if out := m.must("status", name); !strings.Contains(out, "applied:     "+first) {
		t.Fatalf("after the rollback:\n%s", out)
	}

	m.tg.Say(macOwner, macOwner, "/doctor", false)
	m.message("of /doctor", "every check of the setup passed")
	m.tg.Say(macOwner, macOwner, "/help", false)
	m.message("of /help", "Not on macOS")

	// launchd starts the agent again after a crash, with a new listener:
	// the old one ends with its pipe.
	oldAgent, oldListener := processes(t, agentRE)[0], processes(t, listenRE)[0]
	if out, err := exec.Command("/bin/kill", "-KILL", oldAgent[1]).CombinedOutput(); err != nil {
		t.Fatalf("kill: %v: %s", err, out)
	}
	m.wait("a new agent and a new listener", func() bool {
		a, l := processes(t, agentRE), processes(t, listenRE)
		return len(a) == 1 && len(l) == 1 && a[0] != oldAgent && l[0] != oldListener
	})

	// A second start is a restart.
	oldAgent = processes(t, agentRE)[0]
	m.must("start")
	m.wait("the agent after a restart", func() bool {
		a, l := processes(t, agentRE), processes(t, listenRE)
		return len(a) == 1 && len(l) == 1 && a[0] != oldAgent
	})

	m.updates()
	n := len(m.tg.Messages())
	m.wait("an answer of the new version", func() bool {
		m.tg.Say(macOwner, macOwner, "/status", false)
		return len(m.tg.Messages()) > n
	})

	if out, err := m.install("--remove"); err != nil || !strings.Contains(out, "The files are still in") {
		t.Fatalf("remove: %v\n%s", err, out)
	}
	if a, l := processes(t, agentRE), processes(t, listenRE); len(a)+len(l) != 0 {
		t.Fatalf("after the stop: %v %v", a, l)
	}
	if _, err := os.Lstat(agentJob(macRoot).Path()); err == nil {
		t.Fatal("the launchd job is still there")
	}
	if _, err := os.Lstat(filepath.Join(macos.JobsDir, macos.AgentLabel+".plist")); err == nil {
		t.Fatal("the file of the job is still there")
	}
	if _, err := os.Lstat(at("bot-token")); err != nil {
		t.Fatal("the stop removed the data")
	}
}
