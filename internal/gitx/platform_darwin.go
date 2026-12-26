package gitx

import (
	"fmt"
	"path/filepath"

	"github.com/code6x/pullgate/internal/gitx/gitpath"
	"github.com/code6x/pullgate/internal/safedir"
)

// toolPath is the PATH of a git command: only folders of macOS.
func toolPath() string { return gitpath.Tools }

// checkCommand checks that there is a git, and that no other user can
// change it: other than on Linux, the folders of git are not all folders
// that only the system writes.
func (g *Git) checkCommand() error {
	p := findGit()
	if p == "" {
		return fmt.Errorf("git does not run: this Mac has no git in %s (/usr/bin/git is only a stub, and Homebrew's git is not used). pullgate needs git %s or newer. Fix: run \"xcode-select --install\", or install git from MacPorts", gitpath.Path, MinVersion)
	}
	real, err := filepath.EvalSymlinks(p)
	if err == nil {
		err = safedir.CheckParents(filepath.Dir(p), g.UID)
	}
	if err == nil && real != p {
		err = safedir.CheckParents(filepath.Dir(real), g.UID)
	}
	if err == nil {
		// Root's own file, or (tests) one of this user.
		if err = safedir.CheckFile(real, 0, false); err != nil && g.UID != 0 {
			err = safedir.CheckFile(real, g.UID, false)
		}
	}
	if err != nil {
		return fmt.Errorf("git %s is not safe for root: %w", p, err)
	}
	return nil
}
