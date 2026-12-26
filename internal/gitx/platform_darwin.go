package gitx

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/code6x/pullgate/internal/gitx/gitpath"
	"github.com/code6x/pullgate/internal/safedir"
)

// toolPath is the PATH of a git command: only folders of macOS.
func toolPath() string { return gitpath.Tools }

// lookGit returns the first git in gitpath.Path that no other user can
// change, or "" when there is none, with the reason why one there does not
// count. Other than on Linux, the system does not own all these folders,
// so the program and each folder above it are checked. It is never
// /usr/bin/git: without the command line tools, that is a stub that opens
// a dialog, and nobody may be there to close it.
func lookGit() (string, error) {
	uid := uint32(os.Geteuid()) //nolint:gosec // a uid fits in uint32
	var unsafe error
	for d := range strings.SplitSeq(gitpath.Path, ":") {
		p, err := exec.LookPath(filepath.Join(d, "git"))
		if err != nil {
			continue
		}
		if err = safedir.CheckParents(d, uid); err == nil {
			// Root's own file, or (tests) one of this user. No symlink.
			if err = safedir.CheckFile(p, 0, false); err != nil && uid != 0 {
				err = safedir.CheckFile(p, uid, false)
			}
		}
		if err == nil {
			return p, nil
		}
		if unsafe == nil {
			unsafe = fmt.Errorf("git %s is not safe for root: %w", p, err)
		}
	}
	return "", unsafe
}

// find is the git of a command. It checks the program each time. When it
// is no longer the one whose version was checked, there is no git: another
// one in the list can be too old.
func (g *Git) find() string {
	p, _ := lookGit()
	if g.checked != "" && p != g.checked {
		return ""
	}
	return p
}

func (g *Git) checkCommand() error {
	p, err := lookGit()
	if p == "" && err == nil {
		err = fmt.Errorf("git does not run: there is no git in %s (/usr/bin/git is a stub; Homebrew's does not count). Fix: install git %s or newer (run xcode-select --install, or use MacPorts)", gitpath.Path, MinVersion)
	}
	return err
}
