//go:build windows

package selfupdate

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"regexp"

	"github.com/code6x/pullgate/internal/winsecure"
)

// releaseNameRE is the name of the Windows archive of a release.
var releaseNameRE = regexp.MustCompile(`^pullgate_[0-9]+\.[0-9]+\.[0-9]+_windows_amd64\.tar\.gz$`)

// releaseKind and releaseForm name the archive of releaseNameRE in an
// error.
const (
	releaseKind = "the Windows archive"
	releaseForm = "pullgate_X.Y.Z_windows_amd64.tar.gz"
)

// checkReleaseFile checks that p is a regular file of the current user,
// SYSTEM or Administrators that no other user can change, in folders that
// no other user can change, with no reparse point (winsecure.CheckUserPath).
// uid is not used on Windows.
func checkReleaseFile(p string, _ uint32) error {
	if err := winsecure.CheckUserPath(p, false); err != nil {
		return fmt.Errorf("the file to check: %w", err)
	}
	return nil
}

// hashFile is the SHA-256 of the regular file p, which checkReleaseFile
// checked: no other user can change it or swap it.
func hashFile(p string) (string, error) {
	f, err := os.Open(p) //nolint:gosec // checked above: no other user can change the file or its folders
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
