package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/gitx/gitpath"
	"github.com/code6x/pullgate/internal/testgit"
)

// TestGitOfOthersIsRefused: root does not run a git that another user can
// change: a file or a folder with the right to write for others, or with
// an ACL.
func TestGitOfOthersIsRefused(t *testing.T) {
	for name, change := range map[string]func(git string) error{
		"the file has the mode 0775": func(git string) error { return os.Chmod(git, 0o775) },
		"the folder is 0777":         func(git string) error { return os.Chmod(filepath.Dir(git), 0o777) },
		"the file has an ACL": func(git string) error {
			return exec.Command("/bin/chmod", "+a", "everyone allow write", git).Run()
		},
	} {
		fake := testgit.NewFakeGit(t, "echo 'git version 2.50.0'")
		old := gitpath.Path
		gitpath.Path = filepath.Dir(fake.Path)
		t.Cleanup(func() { gitpath.Path = old })
		g := &Git{Home: "/", UID: uint32(os.Geteuid())}
		if _, err := g.CheckVersion(context.Background()); err != nil {
			t.Fatalf("%s: before the change: %v", name, err)
		}
		if err := change(fake.Path); err != nil {
			t.Fatal(err)
		}
		if _, err := g.CheckVersion(context.Background()); err == nil || !strings.Contains(err.Error(), "not safe for root") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestUnsafeGitIsSkipped: a git that another user can change never runs,
// also not when a safe one comes after it. And when the git that was
// checked is gone, the next one in the list does not take its place.
func TestUnsafeGitIsSkipped(t *testing.T) {
	good := testgit.NewFakeGit(t, "echo 'git version 2.50.0'")
	bad := testgit.NewFakeGit(t, "echo 'git version 2.51.0'")
	if err := os.Chmod(bad.Path, 0o777); err != nil {
		t.Fatal(err)
	}
	g := &Git{Home: "/", UID: uint32(os.Geteuid())}
	if _, err := g.CheckVersion(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p := g.program(context.Background(), "version").Path; p != good.Path {
		t.Errorf("runs %s, not %s", p, good.Path)
	}
	if err := os.Chmod(bad.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	if p := g.program(context.Background(), "version").Path; p != "" {
		t.Errorf("runs %s, whose version was not checked", p)
	}
}
