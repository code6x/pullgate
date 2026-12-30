package testgit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/gitx/gitpath"
)

// FakeGit is a git, first in the folders where pullgate looks for git,
// that tells another version (Linux only: it is a shell script). Every
// command but "git version" goes to the real git.
type FakeGit struct {
	t    testing.TB
	Path string
	real string
}

// NewFakeGit makes a git whose "git version" runs the shell code version,
// and puts its folder first in gitpath.Path until the test ends.
func NewFakeGit(t testing.TB, version string) *FakeGit {
	t.Helper()
	NeedGit(t)
	path, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	d := t.TempDir()
	f := &FakeGit{t: t, Path: filepath.Join(d, "git"), real: path}
	f.Set(version)
	old := gitpath.Path
	gitpath.Path = d + ":" + old
	t.Cleanup(func() { gitpath.Path = old })
	return f
}

func (f *FakeGit) log() string { return f.Path + ".calls" }

// Set replaces the git by one whose "git version" runs the shell code
// version.
func (f *FakeGit) Set(version string) {
	f.t.Helper()
	body := "#!/bin/sh\necho \"$*\" >>'" + f.log() + "'\nif [ \"$*\" = version ]; then\n" + version + "\nexit\nfi\nexec '" + f.real + "' \"$@\"\n"
	if err := os.WriteFile(f.Path, []byte(body), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

// Calls are the command lines that this git got.
func (f *FakeGit) Calls() []string {
	b, _ := os.ReadFile(f.log())
	return strings.FieldsFunc(string(b), func(r rune) bool { return r == '\n' })
}

// Asked is how many times "git version" ran.
func (f *FakeGit) Asked() int {
	n := 0
	for _, c := range f.Calls() {
		if c == "version" {
			n++
		}
	}
	return n
}
