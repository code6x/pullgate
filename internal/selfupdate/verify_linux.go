//go:build linux

package selfupdate

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/code6x/pullgate/internal/safedir"
)

// releaseNameRE is the name of a Linux tarball of a release.
var releaseNameRE = regexp.MustCompile(`^pullgate_[0-9]+\.[0-9]+\.[0-9]+_linux_(amd64|arm64)\.tar\.gz$`)

// releaseKind and releaseForm name the archives of releaseNameRE in an
// error.
const (
	releaseKind = "a Linux tarball"
	releaseForm = "pullgate_X.Y.Z_linux_ARCH.tar.gz"
)

// checkReleaseFile checks that p is a regular file of uid (or root) that
// no other user can change, in folders that no other user can change.
func checkReleaseFile(p string, uid uint32) error {
	if err := safedir.CheckFile(p, uid, false); err != nil {
		if uid == 0 || safedir.CheckFile(p, 0, false) != nil {
			return fmt.Errorf("the file to check: %w", err)
		}
	}
	if err := safedir.CheckParents(filepath.Dir(p), uid); err != nil {
		return fmt.Errorf("the folder of the file to check: %w", err)
	}
	return nil
}

// hashFile is the SHA-256 of the regular file p, opened without
// following a link.
func hashFile(p string) (string, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0) //nolint:gosec // checked above: a file that only its owner or root can change
	if err != nil {
		return "", fmt.Errorf("cannot open %s: %w", p, err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file. Fix: download the release again", p)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("cannot read %s: %w", p, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
