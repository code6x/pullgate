package gitx

import (
	"fmt"
	"os"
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
		return fmt.Errorf("git does not run: there is no git in %s (/usr/bin/git is a stub; Homebrew's does not count). Fix: install git %s or newer (run xcode-select --install, or use MacPorts)", gitpath.Path, MinVersion)
	}
	uid := uint32(os.Geteuid()) //nolint:gosec // a uid fits in uint32
	real, err := filepath.EvalSymlinks(p)
	if err == nil {
		err = safedir.CheckParents(filepath.Dir(p), uid)
	}
	if err == nil && real != p {
		err = safedir.CheckParents(filepath.Dir(real), uid)
	}
	if err == nil {
		// Root's own file, or (tests) one of this user.
		if err = safedir.CheckFile(real, 0, false); err != nil && uid != 0 {
			err = safedir.CheckFile(real, uid, false)
		}
	}
	if err != nil {
		return fmt.Errorf("git %s is not safe for root: %w", p, err)
	}
	return nil
}
