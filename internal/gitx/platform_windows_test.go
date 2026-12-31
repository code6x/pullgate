package gitx

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/testgit"
	"github.com/code6x/pullgate/internal/winsecure"
)

// TestMain lets a copy of this test program be a fake git: a program with
// the name git.exe runs no test. It writes its arguments to "calls" next to
// it, and "git version" prints the file "version" next to it, or exits
// with 1 when there is none.
func TestMain(m *testing.M) {
	exe, err := os.Executable()
	if err != nil || !strings.EqualFold(filepath.Base(exe), "git.exe") {
		os.Exit(m.Run())
	}
	args := strings.Join(os.Args[1:], " ")
	calls, err := os.OpenFile(filepath.Join(filepath.Dir(exe), "calls"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		os.Exit(2)
	}
	_, _ = calls.WriteString(args + "\n")
	_ = calls.Close()
	if args == "version" {
		v, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "version"))
		if err != nil {
			os.Exit(1)
		}
		_, _ = os.Stdout.Write(v) //nolint:forbidigo // this process is the fake git
	}
	os.Exit(0)
}

// Every way into git refuses a git.exe that is too old, that says no
// version or that fails, before any other git command runs. When git is
// good, the same clone works.
func TestWindowsRefusesABadGit(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, c := range []struct{ name, version, want string }{
		{"too old", "git version 2.31.1.windows.1\r\n", "git 2.31.1.windows.1 is too old"},
		{"no version", "junk\r\n", "the version of git cannot be read"},
		{"fails", "", "git does not run"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			git, version := filepath.Join(dir, "git.exe"), filepath.Join(dir, "version")
			if err := os.WriteFile(git, program, 0o700); err != nil {
				t.Fatal(err)
			}
			if c.version != "" {
				if err := os.WriteFile(version, []byte(c.version), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			base := filepath.Join(t.TempDir(), "protected")
			if err := winsecure.Mkdir(base); err != nil {
				t.Fatal(err)
			}
			g := &Git{WindowsRoot: base, WindowsGit: git, Home: base, Dir: filepath.Join(base, "local.git")}
			check := func(what string, err error) {
				t.Helper()
				if err == nil {
					t.Fatalf("%s: a bad git was not refused", what)
				}
				for _, w := range []string{c.want, git, "git " + MinVersion + " or newer", "Fix: "} {
					if !strings.Contains(err.Error(), w) {
						t.Errorf("%s: no %q in: %v", what, w, err)
					}
				}
			}
			_, err := g.CheckVersion(ctx)
			check("version", err)
			check("init", g.Init(ctx))
			if _, err := os.Lstat(g.Dir); err == nil {
				t.Fatal("init made the clone with a bad git")
			}
			// Also when the clone is there already.
			if err := winsecure.Mkdir(g.Dir); err != nil {
				t.Fatal(err)
			}
			check("init, the clone exists", g.Init(ctx))
			_, err = g.Run(ctx, "rev-parse", "HEAD")
			check("run", err)
			_, err = g.HasCommit(ctx, strings.Repeat("a", 40))
			check("has commit", err)
			calls, err := os.ReadFile(filepath.Join(dir, "calls"))
			if err != nil || strings.ReplaceAll(string(calls), "version\n", "") != "" {
				t.Fatalf("a bad git ran more than \"git version\": %q %v", calls, err)
			}

			if err := os.WriteFile(version, []byte("git version 2.32.0.windows.1\r\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if v, err := g.CheckVersion(ctx); err != nil || v != "2.32.0.windows.1 ("+git+")" {
				t.Fatalf("a good git: %q %v", v, err)
			}
			if _, err := g.Run(ctx, "rev-parse", "HEAD"); err != nil {
				t.Fatalf("a good git: %v", err)
			}
		})
	}
}

func TestWindowsExportPath(t *testing.T) {
	for _, path := range []string{"dir/file.txt", "normal name.ps1"} {
		if err := checkExportPath(path, "100644"); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"../escape", "dir/../escape", `dir\escape`, "file:stream", "NUL.txt", ".git", "git~1", "dir./file", "invalid\xff"} {
		if err := checkExportPath(path, "100644"); err == nil {
			t.Fatalf("accepted %q", path)
		}
	}
	if err := checkExportPath("a/"+strings.Repeat("x", 256), "100644"); err == nil || !strings.HasPrefix(err.Error(), "a name is too long") {
		t.Fatalf("a long name: %v", err)
	}
	if err := checkExportPath("a/"+strings.Repeat("x", 255), "100644"); err != nil {
		t.Fatalf("a name of the most length: %v", err)
	}
	if err := checkExportPath("link", "120000"); err == nil {
		t.Fatal("accepted a symlink")
	}
}

func TestWindowsFetchAndExport(t *testing.T) {
	testgit.NeedGit(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(t.TempDir(), "protected")
	if err := winsecure.Mkdir(base); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	remote := &Git{WindowsRoot: base, WindowsGit: git, Home: base, Dir: filepath.Join(base, "remote.git")}
	if err := remote.Init(ctx); err != nil {
		t.Fatal(err)
	}
	run := func(stdin string, args ...string) string {
		t.Helper()
		cmd := remote.command(ctx, args...)
		cmd.Env = append(cmd.Env,
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	blob := run("expected file contents\n", "hash-object", "-w", "--stdin")
	tree := run("100644 blob "+blob+"\tnote.txt\n", "mktree")
	sha := run("", "commit-tree", tree, "-m", "test commit")
	run("", "update-ref", "refs/heads/main", sha)
	local := &Git{WindowsRoot: base, WindowsGit: git, Home: base, Dir: filepath.Join(base, "local.git")}
	if err := local.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if v, err := local.CheckVersion(ctx); err != nil || !strings.Contains(v, git) {
		t.Fatalf("the version of Git for Windows: %q %v", v, err)
	}
	if tip, err := local.Fetch(ctx, remote.Dir, "main"); err != nil || tip != sha {
		t.Fatalf("wrong fetched commit %q: %v", tip, err)
	}
	dest := filepath.Join(base, "export")
	if _, err := local.Export(ctx, sha, dest, Limits{MaxFiles: 2, MaxBytes: 128}, -1); err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(filepath.Join(dest, "note.txt")); err != nil || string(content) != "expected file contents\n" {
		t.Fatalf("wrong exported file: %v", err)
	}
	// Two names that are one file here: the commit is refused as bad.
	file, dir := "100644 blob "+blob+"\t", "040000 tree "+tree+"\t"
	for _, two := range []string{file + "README.md\n" + file + "readme.md\n", dir + "Gate\n" + dir + "gate\n", dir + "Gate\n" + file + "gate\n", file + "Gate\n" + dir + "gate\n"} {
		sha := run("", "commit-tree", run(two, "mktree"), "-m", "two names")
		var h *HostileError
		if _, err := remote.Export(ctx, sha, filepath.Join(base, "two"), Limits{}, -1); !errors.As(err, &h) || !strings.Contains(h.Msg, "same file on this host") {
			t.Errorf("two names for one file: %v\n%s", err, two)
		}
	}
}

func TestWindowsSSHConfig(t *testing.T) {
	g := &Git{WindowsGit: `C:\Program Files\Git\cmd\git.exe`, Key: `C:\ProgramData\pullgate\key`, KnownHosts: `C:\ProgramData\pullgate\known hosts`}
	if !g.sshAllowed() || !strings.Contains(g.sshCommand(), `'UserKnownHostsFile="C:/ProgramData/pullgate/known hosts"'`) {
		t.Fatal("known hosts path was not preserved")
	}
	for _, o := range []string{"-F /dev/null", "IdentitiesOnly=yes", "IdentityAgent=none", "GlobalKnownHostsFile=/dev/null", "StrictHostKeyChecking=yes", "CheckHostIP=no", "BatchMode=yes"} {
		if !strings.Contains(g.sshCommand(), o+" ") && !strings.HasSuffix(g.sshCommand(), o) {
			t.Errorf("the ssh command has no %s: %s", o, g.sshCommand())
		}
	}
	g.Key += "%h"
	if g.sshAllowed() {
		t.Fatal("accepted an SSH key path with token expansion")
	}
	if _, err := LocalPath("ssh://example@example-host/config-repo.git"); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{"ssh://example:placeholder@example-host/config-repo.git", "ssh://example%3Aplaceholder@example-host/config-repo.git", "ssh://example-host/config-repo.git?q=example"} {
		if _, err := LocalPath(url); err == nil {
			t.Fatal("accepted credentials or a query in the repo URL")
		}
	}
}
