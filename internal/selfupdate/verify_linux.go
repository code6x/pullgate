//go:build linux

package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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

// ReleaseRules is one set of rules for a release of pullgate: the policy
// of its build and the names of its Linux tarballs.
type ReleaseRules struct {
	Policy verify.Policy
	Name   *regexp.Regexp
}

// releaseRuleSets are the rules that this binary accepts for the next
// release of pullgate, built into the binary. A release passes when one
// set accepts it. Normally there is one set. A bridge release, made
// under the old rules when the rules change (another workflow or file
// names; a new repository or source needs more, DESIGN.md), has two: the
// old and the new (DESIGN.md section 15, "New release rules"). So each
// host takes the bridge with /update, and the bridge takes the first
// release under the new rules.
var releaseRuleSets = []ReleaseRules{{Policy: ReleasePolicy, Name: releaseNameRE}}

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
	return verifyWith(ctx, releaseRuleSets, c, id, settings, file, bundle, sum, uid)
}

// verifyWith is VerifyRelease with the rule sets rules: the first set
// whose names and policy accept the release counts.
func verifyWith(ctx context.Context, rules []ReleaseRules, c verify.Caller, id string, settings json.RawMessage, file, bundle, sum string, uid uint32) (verify.Claims, error) {
	if len(rules) == 0 {
		return verify.Claims{}, errors.New("this pullgate has no rules for a release of pullgate. This is a bug in pullgate; install a release by hand with install.sh")
	}
	for _, p := range []string{file, bundle} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return verify.Claims{}, fmt.Errorf("%q is not a clean absolute path. Fix: give the full path of the file", p)
		}
	}
	name := filepath.Base(file)
	var sets []ReleaseRules
	for _, r := range rules {
		if r.Name == nil || r.Policy.Repository == "" || r.Policy.RepositoryID == "" || r.Policy.Workflow == "" || r.Policy.Ref == "" {
			return verify.Claims{}, errors.New("a rule set for a release of pullgate has no name pattern or no policy. This is a bug in pullgate; install a release by hand with install.sh")
		}
		if r.Name.MatchString(name) {
			sets = append(sets, r)
		}
	}
	if len(sets) == 0 {
		pats := make([]string, len(rules))
		for i, r := range rules {
			pats[i] = r.Name.String()
		}
		return verify.Claims{}, fmt.Errorf("%s is not the name of a Linux tarball of a pullgate release (pullgate_X.Y.Z_linux_ARCH.tar.gz; this pullgate accepts %s). Fix: keep the name of the release file", name, strings.Join(pats, " or "))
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
	var errs []error
	for i, r := range sets {
		in := verify.In{File: file, Name: name, SHA256: sum, Evidence: bundle, Policy: r.Policy, Settings: settings}
		claims, err := verify.Verify(ctx, c, id, in)
		if err == nil {
			return claims, nil
		}
		if len(sets) > 1 {
			err = fmt.Errorf("rule set %d (%s, repository ID %s): %w", i+1, r.Policy.GitHubIdentity(), r.Policy.RepositoryID, err)
		}
		errs = append(errs, err)
	}
	if len(errs) == 1 {
		return verify.Claims{}, errs[0]
	}
	msgs := make([]string, len(errs))
	for i, e := range errs {
		msgs[i] = e.Error()
	}
	return verify.Claims{}, fmt.Errorf("no rule set of this pullgate accepts the release: %s", strings.Join(msgs, "; "))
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
