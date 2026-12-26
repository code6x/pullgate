//go:build unix

package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/gitx/gitpath"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/testgit"
)

// Every way into git refuses a git that is too old, that says no version
// or that does not start, before any other git command runs. The error
// says what is there, what is needed, and how to fix it.
func TestBadGitIsRefused(t *testing.T) {
	ctx := context.Background()
	sha := strings.Repeat("a", 40)
	for _, c := range []struct{ name, version, want string }{
		{"too old", "echo 'git version 2.25.1'", "git 2.25.1"},
		{"no version", "echo junk", `"junk"`},
		{"empty", "true", "cannot be read"},
		{"fails", "echo 'no developer tools were found' >&2; exit 1", "no developer tools were found"},
		{"fails after a good version", "echo 'git version 2.43.0'; exit 3", "exit status 3"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fake := testgit.NewFakeGit(t, c.version)
			d := testgit.PrivateDir(t)
			g := &Git{Dir: filepath.Join(d, "repo.git"), Home: d, UID: uint32(os.Geteuid())}
			check := func(what string, err error) {
				t.Helper()
				if err == nil {
					t.Fatalf("%s: a bad git was not refused", what)
				}
				for _, w := range []string{c.want, fake.Path, "git 2.32 or newer", "Fix: "} {
					if !strings.Contains(err.Error(), w) {
						t.Errorf("%s: no %q in: %v", what, w, err)
					}
				}
				if strings.Contains(err.Error(), "\n") {
					t.Errorf("%s: more than one line: %v", what, err)
				}
			}
			check("init", g.Init(ctx))
			if _, err := os.Lstat(g.Dir); err == nil {
				t.Fatal("init made the clone with a bad git; the next init would take it as good")
			}
			// Also when the clone is there already.
			if err := os.Mkdir(g.Dir, 0o700); err != nil {
				t.Fatal(err)
			}
			check("init, the clone exists", g.Init(ctx))
			_, err := g.Fetch(ctx, "ssh://git@git.example.com/x.git", "main")
			if err == nil {
				t.Fatal("no key: want an error")
			}
			g.Key, g.KnownHosts = "/k", "/kh"
			_, err = g.Fetch(ctx, "ssh://git@git.example.com/x.git", "main")
			check("fetch", err)
			_, err = g.Run(ctx, "rev-parse", "HEAD")
			check("run", err)
			_, err = g.IsAncestor(ctx, sha, sha)
			check("is-ancestor", err)
			_, err = g.HasCommit(ctx, sha)
			check("has commit", err)
			_, err = g.Export(ctx, sha, filepath.Join(d, "t"), Limits{}, -1)
			check("export", err)
			_, err = g.writeBlobs(ctx, d, []entry{{oid: sha}})
			check("write blobs", err)
			if calls := fake.Calls(); len(calls) != fake.Asked() || len(calls) == 0 {
				t.Fatalf("a bad git ran more than \"git version\": %q", calls)
			}
		})
	}
}

// A message on the phone shows the fix, and not only what is wrong.
func TestTheFixFitsInAMessage(t *testing.T) {
	long := strings.Repeat("a library is not there ", 20)
	for name, script := range map[string]string{
		"too old": "echo 'git version 2.25.1'",
		"fails":   "echo '" + long + "' >&2; exit 127",
	} {
		fake := testgit.NewFakeGit(t, script)
		_, err := (&Git{Home: "/"}).CheckVersion(context.Background())
		if err == nil {
			t.Fatalf("%s: not refused", name)
		}
		shown := message.Reason(strings.ReplaceAll(err.Error(), fake.Path, "/usr/bin/git"))
		if !strings.Contains(shown, "Fix: install git 2.32 or newer") {
			t.Errorf("%s: the fix is cut off: %s", name, shown)
		}
	}
}

// No git in the fixed folders: the same kind of error, also when the PATH
// of the process has a good one.
func TestNoGitIsRefused(t *testing.T) {
	testgit.NeedGit(t)
	d := testgit.PrivateDir(t)
	old := gitpath.Path
	gitpath.Path = d
	t.Cleanup(func() { gitpath.Path = old })
	g := &Git{Dir: filepath.Join(d, "repo.git"), Home: d, UID: uint32(os.Geteuid())}
	for what, err := range map[string]error{
		"version": func() error { _, err := g.CheckVersion(context.Background()); return err }(),
		"init":    g.Init(context.Background()),
	} {
		if err == nil || !strings.Contains(err.Error(), "does not run: there is no git in "+d) || !strings.Contains(err.Error(), "Fix: install git 2.32 or newer") {
			t.Errorf("%s: no git: %v", what, err)
		}
	}
	// A git command that did not check first does not start either.
	if out, err := g.program(context.Background(), "version").CombinedOutput(); err == nil {
		t.Errorf("a git outside the fixed folders ran: %s", out)
	}
}

// Only the fixed folders count, not the PATH of the process: pullgate
// doctor in the shell of root must check the git that the units run.
func TestThePathOfTheProcessDoesNotCount(t *testing.T) {
	ctx := context.Background()
	want := "/usr/local/bin:/usr/bin:/bin"
	if runtime.GOOS == "darwin" {
		// Never /usr/bin, whose git is a stub (DESIGN.md, "macOS").
		want = "/opt/local/bin:/usr/local/git/bin:/Library/Developer/CommandLineTools/usr/bin"
	}
	if gitpath.Path != want {
		t.Fatalf("the folders of git: %s; also change the README and DESIGN.md section 6", gitpath.Path)
	}
	fixed := gitpath.Path
	other := testgit.NewFakeGit(t, "echo 'git version 99.0.0'")
	gitpath.Path = fixed // so other is only in the PATH below
	t.Setenv("PATH", filepath.Dir(other.Path)+":"+os.Getenv("PATH"))
	if p, err := exec.LookPath("git"); err != nil || p != other.Path {
		t.Fatalf("the test needs the other git first in PATH: %s %v", p, err)
	}
	d := testgit.PrivateDir(t)
	g := &Git{Dir: filepath.Join(d, "repo.git"), Home: d, UID: uint32(os.Geteuid())}
	v, err := g.CheckVersion(ctx)
	if err != nil || strings.Contains(v, "99.0.0") {
		t.Fatalf("%q %v", v, err)
	}
	if err := g.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if c := other.Calls(); len(c) != 0 {
		t.Fatalf("the git of the PATH of the process ran: %q", c)
	}

	// The other way round: the units would run an old git, and PATH has a
	// good one. It is refused.
	old := testgit.NewFakeGit(t, "echo 'git version 2.25.1'")
	if _, err := g.CheckVersion(ctx); err == nil || !strings.Contains(err.Error(), "git 2.25.1 is too old ("+old.Path+")") {
		t.Fatalf("the old git of the units: %v", err)
	}
	// Every git command has the same folders as its PATH.
	if env := g.env(); env[0] != "PATH="+gitpath.Path {
		t.Fatalf("env %q", env)
	}
}

// A git that hangs is stopped, and refused.
func TestGitVersionHangs(t *testing.T) {
	old := versionTimeout
	versionTimeout = 200 * time.Millisecond
	t.Cleanup(func() { versionTimeout = old })
	testgit.NewFakeGit(t, "sleep 60")
	start := time.Now()
	_, err := (&Git{Home: "/"}).CheckVersion(context.Background())
	if err == nil || !strings.Contains(err.Error(), "deadline exceeded") || !strings.Contains(err.Error(), "Fix: ") {
		t.Fatalf("a git that hangs: %v", err)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("it took %s", d)
	}
}

// Many git commands of one process ask for the version once. A bad answer
// is not kept, so a git that was fixed works at once; a git that was
// replaced is asked again.
func TestVersionIsAskedOnce(t *testing.T) {
	ctx := context.Background()
	r := testgit.New(t)
	r.Commit("one", map[string]string{"a": "1"})
	fake := testgit.NewFakeGit(t, "echo 'git version 2.25.1'")
	d := testgit.PrivateDir(t)
	g := &Git{Dir: filepath.Join(d, "repo.git"), Home: d, UID: uint32(os.Geteuid())}
	for range 2 {
		if err := g.Init(ctx); err == nil {
			t.Fatal("git 2.25.1 was not refused")
		}
	}
	if n := fake.Asked(); n != 2 {
		t.Fatalf("a bad git must be asked each time, asked %d times", n)
	}

	// The owner installs a newer git: the same clone works.
	fake.Set("echo 'git version 2.32.0'")
	if err := g.Init(ctx); err != nil {
		t.Fatal(err)
	}
	tip, err := g.Fetch(ctx, r.Bare, "main")
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(d, "tree")
	t.Cleanup(func() { _ = RemoveTree(dest) })
	if _, err := g.Export(ctx, tip, dest, Limits{}, -1); err != nil {
		t.Fatal(err)
	}
	// Another Git of the same process, as doctor has one per instance.
	if v, err := (&Git{Home: "/"}).CheckVersion(ctx); err != nil || v != "2.32.0 ("+fake.Path+")" {
		t.Fatalf("version %q %v", v, err)
	}
	if n := fake.Asked(); n != 3 {
		t.Fatalf("a good git must be asked once, asked %d times: %q", n-2, fake.Calls())
	}

	// A long-running process sees that git was replaced by an old one.
	fake.Set("echo 'git version 2.31.0'")
	if _, err := g.Run(ctx, "rev-parse", "--git-dir"); err == nil || !strings.Contains(err.Error(), "git 2.31.0") {
		t.Fatalf("a git that was replaced by an old one: %v", err)
	}
}

// The git of this machine passes, and the text names it.
func TestRealGitPasses(t *testing.T) {
	testgit.NeedGit(t)
	v, err := (&Git{Home: "/"}).CheckVersion(context.Background())
	if err != nil || !strings.Contains(v, " (/") {
		t.Fatalf("%q %v", v, err)
	}
}
