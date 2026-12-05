//go:build linux

package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/verify"
)

// RepoID is the stable numeric ID of Repo on GitHub. A repository that
// is deleted and made again under the same name gets another ID, so its
// builds do not count.
const RepoID = "1453931786"

// ReleasePolicy is the policy of a release of pullgate itself: the
// release workflow of Repo on main, on a runner that GitHub hosts
// (docs/releasing.md, "Verify a download"). It is built into the binary:
// a release, a bundle or a commit cannot change it.
var ReleasePolicy = verify.Policy{
	Profile: verify.ProfileGitHub, Repository: Repo, RepositoryID: RepoID,
	Workflow: ".github/workflows/release.yml", Ref: "refs/heads/main",
}

// releaseNameRE is the name of a Linux tarball of a release.
var releaseNameRE = regexp.MustCompile(`^pullgate_[0-9]+\.[0-9]+\.[0-9]+_linux_(amd64|arm64)\.tar\.gz$`)

var sumRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// VerifyRelease checks file, a tarball of a release of pullgate, and its
// Sigstore bundle with the verifier id through c, with ReleasePolicy
// (DESIGN.md sections 16 and 29). sum is the SHA-256 that the caller
// computed: the file must have it. The file and the bundle must be
// regular files of uid (or root) that no other user can change, in
// folders that no other user can change, so the verifier reads the bytes
// that the caller hashed and then installs. It fails closed: any doubt
// is an error that says what failed.
func VerifyRelease(ctx context.Context, c verify.Caller, id string, settings json.RawMessage, file, bundle, sum string, uid uint32) (verify.Claims, error) {
	for _, p := range []string{file, bundle} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return verify.Claims{}, fmt.Errorf("%q is not a clean absolute path. Fix: give the full path of the file", p)
		}
	}
	name := filepath.Base(file)
	if !releaseNameRE.MatchString(name) {
		return verify.Claims{}, fmt.Errorf("%s is not the name of a Linux tarball of a pullgate release (pullgate_X.Y.Z_linux_ARCH.tar.gz). Fix: keep the name of the release file", name)
	}
	if !sumRE.MatchString(sum) {
		return verify.Claims{}, fmt.Errorf("--sha256 must be 64 hex digits in lower case")
	}
	for _, p := range []string{file, bundle} {
		if err := safedir.CheckFile(p, uid, false); err != nil {
			if uid == 0 || safedir.CheckFile(p, 0, false) != nil {
				return verify.Claims{}, fmt.Errorf("the file to check: %w", err)
			}
		}
		if err := safedir.CheckParents(filepath.Dir(p), uid); err != nil {
			return verify.Claims{}, fmt.Errorf("the folder of the file to check: %w", err)
		}
	}
	got, err := hashFile(file)
	if err != nil {
		return verify.Claims{}, err
	}
	if got != sum {
		return verify.Claims{}, fmt.Errorf("the SHA-256 of %s is %s, not %s: the file changed after its check. Nothing was used. Fix: download the release again", name, got, sum)
	}
	in := verify.In{File: file, Name: name, SHA256: sum, Evidence: bundle, Policy: ReleasePolicy, Settings: settings}
	return verify.Verify(ctx, c, id, in)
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
