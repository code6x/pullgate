package gitx

import (
	"fmt"

	"github.com/code6x/pullgate/internal/gitx/gitpath"
)

// toolPath is the PATH of a git command.
func toolPath() string { return gitpath.Path }

func (g *Git) checkCommand() error {
	if findGit() == "" {
		return fmt.Errorf("git does not run: there is no git in %s, and pullgate looks only there. pullgate needs git %s or newer. %s", gitpath.Path, MinVersion, fixVersion)
	}
	return nil
}
