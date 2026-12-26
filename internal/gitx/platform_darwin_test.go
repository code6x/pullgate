package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
