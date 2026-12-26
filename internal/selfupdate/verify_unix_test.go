//go:build unix

package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/testgit"
	"github.com/code6x/pullgate/internal/verify"
	"github.com/code6x/pullgate/internal/verify/verifygh"
)

// releaseGH writes a fake gh into a private folder: --version prints
// 2.102.0, and attestation verify prints the bundle file, which is the
// JSON output of gh. A bundle that starts with BROKEN is a bad
// signature: gh exits 1.
func releaseGH(t *testing.T) string {
	t.Helper()
	dir := testgit.PrivateDir(t)
	gh := filepath.Join(dir, "gh")
	script := `#!/bin/sh
if [ "$1" = --version ]; then echo "gh version 2.102.0 (2026-09-30)"; exit 0; fi
b=
while [ $# -gt 0 ]; do
  if [ "$1" = --bundle ]; then b=$2; fi
  shift
done
case "$(head -c 6 "$b")" in BROKEN) echo "signature does not verify" >&2; exit 1;; esac
cat "$b"
`
	if err := os.WriteFile(gh, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return gh
}

// ghResult is one result of gh's JSON output.
func ghResult(name, sum string, edit func(cert map[string]string)) map[string]any {
	id := ReleasePolicy.GitHubIdentity()
	cert := map[string]string{
		"issuer": verify.GitHubIssuer, "subjectAlternativeName": id,
		"sourceRepositoryURI": "https://github.com/" + Repo, "sourceRepositoryIdentifier": RepoID,
		"buildSignerURI": id, "sourceRepositoryRef": "refs/heads/main", "runnerEnvironment": verify.GitHubHosted,
	}
	if edit != nil {
		edit(cert)
	}
	return map[string]any{"verificationResult": map[string]any{
		"statement": map[string]any{"predicateType": verify.SLSAProvenance,
			"subject": []map[string]any{{"name": name, "digest": map[string]string{"sha256": sum}}}},
		"signature": map[string]any{"certificate": cert},
	}}
}

type releaseCase struct {
	name      string
	file      string // the name of the tarball; default a good one
	signed    string // the name in the statement; default file
	bundle    string // a prefix of the bundle, such as BROKEN
	sum       string // the SHA-256 given; default the real one
	mode      os.FileMode
	link      bool // the file is a symlink to the tarball
	relative  bool
	edit      func(cert map[string]string)
	wantError string
}

func (tc releaseCase) run(t *testing.T, gh string) (verify.Claims, error) {
	t.Helper()
	dir := testgit.PrivateDir(t)
	name := tc.file
	if name == "" {
		name = "pullgate_0.9.0_" + runtime.GOOS + "_amd64.tar.gz"
	}
	file := filepath.Join(dir, name)
	body := []byte("a tarball of pullgate")
	real := file
	if tc.link {
		real = filepath.Join(dir, "real.tar.gz")
	}
	mode := tc.mode
	if mode == 0 {
		mode = 0o600
	}
	if err := os.WriteFile(real, body, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(real, mode); err != nil {
		t.Fatal(err)
	}
	if tc.link {
		if err := os.Symlink(real, file); err != nil {
			t.Fatal(err)
		}
	}
	h := sha256.Sum256(body)
	sum := hex.EncodeToString(h[:])
	signed := tc.signed
	if signed == "" {
		signed = name
	}
	js, _ := json.Marshal([]any{ghResult(signed, sum, tc.edit)})
	bundle := filepath.Join(dir, "pullgate_0.9.0.sigstore.json")
	if err := os.WriteFile(bundle, append([]byte(tc.bundle), js...), 0o600); err != nil {
		t.Fatal(err)
	}
	given := tc.sum
	if given == "" {
		given = sum
	}
	if tc.relative {
		file = name
	}
	settings, _ := json.Marshal(verifygh.Settings{GH: gh})
	c := verify.Local{ID: verify.GH, Impl: &verifygh.Impl{OwnGroup: true}}
	return VerifyRelease(context.Background(), c, verify.GH, settings, file, bundle, given, uint32(os.Geteuid()))
}

func TestVerifyRelease(t *testing.T) {
	gh := releaseGH(t)
	c, err := releaseCase{}.run(t, gh)
	if err != nil {
		t.Fatal(err)
	}
	if c.SubjectName != "pullgate_0.9.0_"+runtime.GOOS+"_amd64.tar.gz" || c.RepositoryID != RepoID || c.Runner != verify.GitHubHosted {
		t.Fatalf("claims: %+v", c)
	}
}

// TestVerifyReleaseDenies: every case is a refusal, and nothing is used.
func TestVerifyReleaseDenies(t *testing.T) {
	gh := releaseGH(t)
	for _, tc := range []releaseCase{
		{name: "the file changed after its check", sum: strings.Repeat("0", 64), wantError: "the file changed after its check"},
		{name: "a SHA-256 that is not hex", sum: "XYZ", wantError: "64 hex digits"},
		{name: "not a release name", file: "recipe.tar.gz", wantError: "not the name of " + releaseKind},
		{name: "a Windows tarball", file: "pullgate_0.9.0_windows_amd64.tar.gz", wantError: "not the name of " + releaseKind},
		{name: "a relative path", relative: true, wantError: "not a clean absolute path"},
		{name: "a file that others can change", mode: 0o666, wantError: "which other users can change"},
		{name: "a symlink", link: true, wantError: "not a regular file"},
		{name: "the statement names another file", signed: "pullgate_0.9.0_" + runtime.GOOS + "_arm64.tar.gz", wantError: "no verified statement names the file"},
		{name: "a bad signature", bundle: "BROKEN", wantError: "refused"},
		{name: "another repository ID", edit: func(c map[string]string) { c["sourceRepositoryIdentifier"] = "1" }, wantError: "refused"},
		{name: "another workflow", edit: func(c map[string]string) {
			w := "https://github.com/" + Repo + "/.github/workflows/other.yml@refs/heads/main"
			c["buildSignerURI"], c["subjectAlternativeName"] = w, w
		}, wantError: "refused"},
		{name: "another ref", edit: func(c map[string]string) { c["sourceRepositoryRef"] = "refs/heads/dev" }, wantError: "refused"},
		{name: "a self-hosted runner", edit: func(c map[string]string) { c["runnerEnvironment"] = "self-hosted" }, wantError: "refused"},
		{name: "another issuer", edit: func(c map[string]string) { c["issuer"] = "https://issuer.example.com" }, wantError: "refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.run(t, gh)
			if err == nil {
				t.Fatal("accepted")
			}
			ok := false
			for _, w := range strings.Split(tc.wantError, "|") {
				ok = ok || strings.Contains(err.Error(), w)
			}
			if !ok {
				t.Fatalf("error %q, want %q", err, tc.wantError)
			}
		})
	}
}

// TestReleasePolicy: the built-in policy pins the repository, its ID,
// the workflow and the ref, and is valid.
func TestReleasePolicy(t *testing.T) {
	p, err := ReleasePolicy.Normal()
	if err != nil {
		t.Fatal(err)
	}
	if p.GitHubIdentity() != "https://github.com/code6x/pullgate/.github/workflows/release.yml@refs/heads/main" || p.RepositoryID == "" {
		t.Fatalf("policy: %+v", p)
	}
}
