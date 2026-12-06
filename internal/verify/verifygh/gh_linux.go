package verifygh

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/code6x/pullgate/internal/safedir"
)

// DefaultGH is the path of gh when the settings name none.
const DefaultGH = "/usr/bin/gh"

// checkGHFile checks that gh is a regular file of root or of the plugin's
// user, that no other user can change, in safe folders.
func checkGHFile(gh string) error {
	uid := uint32(os.Getuid()) //nolint:gosec // a uid fits
	if err := safedir.CheckFile(gh, 0, false); err != nil {
		if uid == 0 || safedir.CheckFile(gh, uid, false) != nil {
			return err
		}
	}
	return safedir.CheckParents(filepath.Dir(gh), uid)
}

// makeHome makes the empty home of one run of gh: a new folder of mode
// 0700 in the temporary folder.
func makeHome() (string, error) {
	return os.MkdirTemp("", "pullgate-gh-")
}

// ghEnv is the environment of gh, with home as its home.
func ghEnv(home string) []string {
	return []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "HOME=" + home}
}

// setGroup: with own, the whole process group of gh is killed at the
// time limit; else gh stays in the group of the plugin, which the catalog
// kills. A child that keeps a pipe open does not hold the call.
func setGroup(cmd *exec.Cmd, own bool) {
	if own {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	}
}
