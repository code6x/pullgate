//go:build linux

package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/source/sourcetest"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/testgit"
	"github.com/code6x/pullgate/internal/verify"
	"github.com/code6x/pullgate/internal/verify/verifygh"
)

// The new rules of the example: another release workflow.
var (
	newPolicy = verify.Policy{
		Profile: verify.ProfileGitHub, Repository: Repo, RepositoryID: RepoID,
		Workflow: ".github/workflows/release-v2.yml", Ref: "refs/heads/main",
	}
	oldRules    = []ReleaseRules{{Policy: ReleasePolicy, Name: releaseNameRE}}
	newRule     = ReleaseRules{Policy: newPolicy, Name: releaseNameRE}
	bridgeRules = []ReleaseRules{oldRules[0], newRule}
)

// publishSigned puts a release on the fake server: its tarball named
// name, and a bundle that the fake gh prints, signed by the workflow of
// p.
func publishSigned(t *testing.T, srv *sourcetest.Server, version, name string, p verify.Policy) {
	t.Helper()
	body := []byte("pullgate " + version)
	h := sha256.Sum256(body)
	id := p.GitHubIdentity()
	js, _ := json.Marshal([]any{ghResult(name, hex.EncodeToString(h[:]), func(c map[string]string) {
		c["subjectAlternativeName"], c["buildSignerURI"] = id, id
	})})
	srv.Publish(version, map[string][]byte{name: body, strings.TrimSuffix(name, ".tar.gz") + ".sigstore.json": js})
}

// look is what /update does for a host whose binary has the rule sets
// rules and the version version: the release source finds the newest
// release and gets its files (getRelease), and the installed pullgate
// checks the tarball (verify-release). It returns the version that the
// host would ask about, or the error.
func look(t *testing.T, srv *sourcetest.Server, rules []ReleaseRules, version string) (string, error) {
	t.Helper()
	u := &Updater{StateDir: filepath.Join(testgit.PrivateDir(t), "state"), Base: srv.URL(), Version: version, Arch: "amd64", UID: uint32(os.Geteuid())}
	if err := os.MkdirAll(u.tmpDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	ver, dir, err := u.getRelease(context.Background(), "latest")
	if err != nil || dir == "" {
		return ver, err
	}
	file := filepath.Join(dir, u.tarball(ver))
	sum, err := hashFile(file)
	if err != nil {
		return ver, err
	}
	settings, _ := json.Marshal(verifygh.Settings{GH: releaseGH(t)})
	c := verify.Local{ID: verify.GH, Impl: &verifygh.Impl{OwnGroup: true}}
	_, err = verifyWith(context.Background(), rules, c, verify.GH, settings, file, filepath.Join(dir, "pullgate_"+ver+".sigstore.json"), sum, u.UID)
	return ver, err
}

// TestBridgeRelease: the move to new release rules (DESIGN.md section
// 15). An old host takes the bridge, made under the old rules, with
// /update; it refuses a release under the new rules; the bridge takes
// it.
func TestBridgeRelease(t *testing.T) {
	srv := sourcetest.NewServer(t, sourcetest.GitHub, Repo)

	// The bridge 0.10.0, under the old rules: the old host 0.9.0 takes it.
	publishSigned(t, srv, "0.10.0", "pullgate_0.10.0_linux_amd64.tar.gz", ReleasePolicy)
	if v, err := look(t, srv, oldRules, "0.9.0"); err != nil || v != "0.10.0" {
		t.Fatalf("the old host and the bridge: %s %v", v, err)
	}

	// 0.11.0, under the new rules only. A host older than the bridge
	// refuses it, and installs nothing.
	publishSigned(t, srv, "0.11.0", "pullgate_0.11.0_linux_amd64.tar.gz", newPolicy)
	if _, err := look(t, srv, oldRules, "0.9.0"); err == nil || !strings.Contains(err.Error(), `the workflow is "https://github.com/code6x/pullgate/.github/workflows/release-v2.yml`) {
		t.Fatalf("the old host took a release under the new rules: %v", err)
	}
	// The bridge takes it.
	if v, err := look(t, srv, bridgeRules, "0.10.0"); err != nil || v != "0.11.0" {
		t.Fatalf("the bridge and the new rules: %s %v", v, err)
	}
	// The bridge still takes a release under the old rules, and refuses
	// one that neither rule set accepts.
	publishSigned(t, srv, "0.11.0", "pullgate_0.11.0_linux_amd64.tar.gz", ReleasePolicy)
	if v, err := look(t, srv, bridgeRules, "0.10.0"); err != nil || v != "0.11.0" {
		t.Fatalf("the bridge and the old rules: %s %v", v, err)
	}
	publishSigned(t, srv, "0.11.0", "pullgate_0.11.0_linux_amd64.tar.gz", verify.Policy{
		Profile: verify.ProfileGitHub, Repository: Repo, RepositoryID: RepoID, Workflow: ".github/workflows/other.yml", Ref: "refs/heads/main",
	})
	_, err := look(t, srv, bridgeRules, "0.10.0")
	if err == nil || !strings.Contains(err.Error(), "no rule set of this pullgate accepts the release") || strings.Count(err.Error(), `the workflow is "https://github.com/code6x/pullgate/.github/workflows/other.yml`) != 2 {
		t.Fatalf("the bridge took a release of another workflow: %v", err)
	}
}

// noCall is a verifier caller that fails the test when it is called.
type noCall struct{ t *testing.T }

func (n noCall) Call(context.Context, string, string, any, any) error {
	n.t.Fatal("the verifier was called")
	return nil
}

func (n noCall) DescribeCheck(context.Context, string) (*plugin.Description, error) {
	n.t.Fatal("the verifier was called")
	return nil, nil
}

// A binary with no rule set refuses every release, and calls no
// verifier.
func TestNoRuleSet(t *testing.T) {
	if _, err := verifyWith(context.Background(), nil, noCall{t}, verify.GH, nil, "/x/pullgate_0.9.0_linux_amd64.tar.gz", "/x/b", strings.Repeat("0", 64), 0); err == nil || !strings.Contains(err.Error(), "no rules for a release of pullgate") {
		t.Fatal("accepted with no rules")
	}
}

// Every built-in rule set has a name pattern and a policy; a set
// without them is an error, never a crash or a pass.
func TestRuleSetsAreWhole(t *testing.T) {
	for i, r := range releaseRuleSets {
		if r.Name == nil || r.Policy.Repository == "" || r.Policy.RepositoryID == "" || r.Policy.Workflow == "" || r.Policy.Ref == "" {
			t.Fatalf("rule set %d is not whole: %+v", i+1, r)
		}
	}
	_, err := verifyWith(context.Background(), []ReleaseRules{{Policy: ReleasePolicy}}, noCall{t}, verify.GH, nil, "/x/pullgate_0.9.0_linux_amd64.tar.gz", "/x/b", strings.Repeat("0", 64), 0)
	if err == nil || !strings.Contains(err.Error(), "no name pattern") {
		t.Fatalf("a set without a name pattern: %v", err)
	}
}

// With two rule sets: a name that no set has is refused before any
// verifier call; a name that only one set has is checked only with that
// set's policy.
func TestRuleSetsByName(t *testing.T) {
	other := ReleaseRules{Policy: newPolicy, Name: regexp.MustCompile(`^pullgate-[0-9]+\.[0-9]+\.[0-9]+-linux-(amd64|arm64)\.tar\.gz$`)}
	dir := testgit.PrivateDir(t)
	file := filepath.Join(dir, "recipe.tar.gz")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := verifyWith(context.Background(), []ReleaseRules{oldRules[0], other}, noCall{t}, verify.GH, nil, file, file, strings.Repeat("0", 64), uint32(os.Geteuid()))
	if err == nil || !strings.Contains(err.Error(), "not the name of a Linux tarball") {
		t.Fatalf("a name of no set: %v", err)
	}
	// pullgate_0.10.0_linux_amd64.tar.gz matches only the old set; the
	// release is signed by the workflow of the other set: refused, with
	// the one error of the old set.
	srv := sourcetest.NewServer(t, sourcetest.GitHub, Repo)
	publishSigned(t, srv, "0.10.0", "pullgate_0.10.0_linux_amd64.tar.gz", newPolicy)
	_, err = look(t, srv, []ReleaseRules{oldRules[0], other}, "0.9.0")
	if err == nil || !strings.Contains(err.Error(), `the workflow is "https://github.com/code6x/pullgate/.github/workflows/release-v2.yml`) || strings.Contains(err.Error(), "no rule set") {
		t.Fatalf("a name of one set, the policy of the other: %v", err)
	}
}

func init() { fakeVerify = runFakeVerify }

// runFakeVerify is "pullgate verify-release" of a fake pullgate whose
// binary has the rule sets of PULLGATE_FAKE_VERIFY: the real check
// (verifyWith with verify-gh), as cmd/pullgate runs it.
func runFakeVerify() int {
	stderr := os.NewFile(2, "stderr")
	rules := map[string][]ReleaseRules{"old": oldRules, "bridge": bridgeRules}[os.Getenv("PULLGATE_FAKE_VERIFY")]
	args := os.Args[1:]
	if len(args) == 0 || args[0] != "verify-release" || rules == nil {
		_, _ = fmt.Fprintln(stderr, "fake verify-release: bad call")
		return 2
	}
	vf := flag.NewFlagSet("verify-release", flag.ContinueOnError)
	file, bundle, sum, gh := vf.String("file", "", ""), vf.String("bundle", "", ""), vf.String("sha256", "", ""), vf.String("gh", "", "")
	if err := vf.Parse(args[1:]); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	settings, _ := json.Marshal(verifygh.Settings{GH: *gh})
	c := verify.Local{ID: verify.GH, Impl: &verifygh.Impl{OwnGroup: true}}
	if _, err := verifyWith(context.Background(), rules, c, verify.GH, settings, *file, *bundle, *sum, uint32(os.Geteuid())); err != nil {
		_, _ = fmt.Fprintln(stderr, "pullgate verify-release:", err)
		if f, ferr := os.OpenFile(os.Getenv("PULLGATE_FAKE_VERIFY_LOG"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600); ferr == nil {
			_, _ = fmt.Fprintln(f, err)
			_ = f.Close()
		}
		return 1
	}
	return 0
}

// signedBy is the bundle of a release built by the workflow of p: the
// output of the fake gh of releaseGH.
func signedBy(p verify.Policy) func(name, sum string) string {
	return func(name, sum string) string {
		id := p.GitHubIdentity()
		js, _ := json.Marshal([]any{ghResult(name, sum, func(c map[string]string) {
			c["subjectAlternativeName"], c["buildSignerURI"] = id, id
		})})
		return string(js)
	}
}

// TestBridgeReleaseThroughUpdate: the move to new release rules with
// /update, end to end (the real install.sh, the question, the tap, the
// install). The host runs 0.2.0 with the old rules. It takes the bridge
// 0.3.0 (made under the old rules, with the old and the new rule set),
// and the bridge takes 0.4.0, made only under the new rules. A host
// older than the bridge refuses 0.4.0 and installs nothing.
func TestBridgeReleaseThroughUpdate(t *testing.T) {
	setup := func(t *testing.T) *rig {
		r := newRig(t)
		r.u.Cfg.Updates.GH = releaseGH(t)
		write(t, r.bin, string(fakeBinRules("pullgate "+installed, r.unitsV, "old")), 0o755)
		return r
	}
	t.Run("old host, bridge, new rules", func(t *testing.T) {
		r := setup(t)
		q := r.ask(release{version: "0.3.0", rules: "bridge", bundle: signedBy(ReleasePolicy)})
		if res, ms := r.tap(q.Code, "apply"); res != ResInstalled || r.binSays() != "pullgate 0.3.0" {
			t.Fatalf("the old host and the bridge: %q %+v", res, ms)
		}
		r.u.Version = "0.3.0" // the bridge runs now
		q = r.ask(release{version: "0.4.0", rules: "bridge", bundle: signedBy(newPolicy)})
		if res, ms := r.tap(q.Code, "apply"); res != ResInstalled || r.binSays() != "pullgate 0.4.0" {
			t.Fatalf("the bridge and the new rules: %q %+v", res, ms)
		}
	})
	t.Run("a host older than the bridge", func(t *testing.T) {
		r := setup(t)
		r.publish(release{version: "0.4.0", rules: "bridge", bundle: signedBy(newPolicy)})
		res, ms := r.update()
		if res == ResAsked || r.binSays() != "pullgate "+installed {
			t.Fatalf("the old host took a release under the new rules: %q %+v", res, ms)
		}
		one(t, ms, spool.KindNotice, "0.4.0", "failed a check")
		// The refusal is the old rule set's: the workflow of the release.
		got, _ := os.ReadFile(filepath.Join(r.web, "verify-errors"))
		t.Log(string(got))
		if !strings.Contains(string(got), "release-v2.yml") {
			t.Fatalf("the check refused it for another reason: %s", got)
		}
	})
}
