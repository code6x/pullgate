//go:build linux

package verifysigstore

import (
	"os"
	"path/filepath"
	"syscall"

	"github.com/code6x/pullgate/internal/safedir"
)

// oNoFollow opens a file without following a link at its last part.
const oNoFollow = syscall.O_NOFOLLOW

// checkRootFile checks that only the plugin's user or root can change
// the file p and its folders.
func checkRootFile(p string) error {
	uid := uint32(os.Getuid()) //nolint:gosec // a uid fits
	if err := safedir.CheckFile(p, 0, false); err != nil {
		if uid == 0 || safedir.CheckFile(p, uid, false) != nil {
			return err
		}
	}
	return safedir.CheckParents(filepath.Dir(p), uid)
}
