package gitx

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/code6x/pullgate/internal/gitx/gitpath"
)

// toolPath is the PATH of a git command.
func toolPath() string { return gitpath.Path }

// find returns the first git in gitpath.Path, or "" when there is none.
func (g *Git) find() string {
	for d := range strings.SplitSeq(gitpath.Path, ":") {
		// With a slash in the name, LookPath looks at this file only.
		if p, err := exec.LookPath(filepath.Join(d, "git")); err == nil {
			return p
		}
	}
	return ""
}

func (g *Git) checkCommand() error {
	if g.find() == "" {
		return fmt.Errorf("git does not run: there is no git in %s, and pullgate looks only there. pullgate needs git %s or newer. %s", gitpath.Path, MinVersion, fixVersion)
	}
	return nil
}
