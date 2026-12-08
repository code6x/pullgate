// Package verifytest is the conformance suite of the verifier contract
// (DESIGN.md section 29). Every verifier that pullgate ships passes it:
// a good fake bundle is accepted, and each bad one is refused, by the
// plugin or by the check of its claims in core.
package verifytest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/verify"
)

// Plugin is a verifier under test, with a way to make fake evidence.
type Plugin struct {
	ID       string
	Impl     verify.Impl
	Settings json.RawMessage
	// Evidence writes fake evidence into dir that signs c, and returns
	// its path. A fake signer is only trusted by the fake tool of the
	// test, never by a real one.
	Evidence func(t *testing.T, dir string, c verify.Claims) string
	// Broken writes evidence of c with a bad signature, which the tool
	// itself refuses, and returns its path.
	Broken func(t *testing.T, dir string, c verify.Claims) string
}

// Serve is an in-process caller: it runs verify.Serve on each call, as
// "pullgate plugin NAME OP" would.
type Serve struct{ Impl verify.Impl }

// Call encodes the request, serves it, and decodes the answer.
func (s Serve) Call(ctx context.Context, id, op string, in, out any) error {
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, _ := json.Marshal(plugin.Request{Contract: verify.Type, ContractVersion: verify.ContractVersion, Op: op, PluginID: id, Data: data})
	var stdout, stderr bytes.Buffer
	if code := verify.Serve(ctx, s.Impl, op, bytes.NewReader(req), &stdout, &stderr); code != 0 {
		return fmt.Errorf("exit %d: %s", code, plugin.CleanReason(stderr.String()))
	}
	return json.Unmarshal(stdout.Bytes(), out)
}

// DescribeCheck calls describe and checks the ID, the contract and its
// version, and the op verify, as the catalog's check does.
func (s Serve) DescribeCheck(ctx context.Context, id string) (*plugin.Description, error) {
	var d plugin.Description
	if err := s.Call(ctx, id, plugin.Describe, nil, &d); err != nil {
		return nil, err
	}
	if d.ID != id || d.Contract != verify.Type || d.ContractVersion != verify.ContractVersion || !d.Has(verify.OpVerify) {
		return nil, fmt.Errorf("plugin %s: describe does not match the catalog: %+v", id, d)
	}
	return &d, nil
}

// GitHubPolicy is the policy of the github-actions cases.
var GitHubPolicy = verify.Policy{
	Profile: verify.ProfileGitHub, Repository: "example-owner/example-recipes", RepositoryID: "4242",
	Workflow: ".github/workflows/release.yml", Ref: "refs/heads/main",
}

// GitHubClaims are the claims of a good build for p, name and sum.
func GitHubClaims(p verify.Policy, name, sum string) verify.Claims {
	return verify.Claims{
		SubjectName: name, SubjectSHA256: sum, Issuer: verify.GitHubIssuer,
		Identity: p.GitHubIdentity(), Repository: p.Repository, RepositoryID: p.RepositoryID,
		Workflow: p.GitHubIdentity(), Ref: p.Ref, Runner: verify.GitHubHosted,
		PredicateType: verify.SLSAProvenance,
	}
}

// KeylessPolicy is the policy of the keyless cases: a GitLab CI job.
var KeylessPolicy = verify.Policy{
	Profile: verify.ProfileKeyless, Issuer: "https://gitlab.example.com",
	Identity: "https://gitlab.example.com/example-group/example-recipes//.gitlab-ci.yml@refs/heads/main",
}

// KeylessClaims are the claims of a good keyless signature for p.
func KeylessClaims(p verify.Policy, name, sum string) verify.Claims {
	return verify.Claims{SubjectName: name, SubjectSHA256: sum, Issuer: p.Issuer, Identity: p.Identity}
}

type tcase struct {
	name   string
	change func(c *verify.Claims, other verify.Claims)
}

func githubCases() []tcase {
	return []tcase{
		{"wrong digest", func(c *verify.Claims, _ verify.Claims) { c.SubjectSHA256 = strings.Repeat("0", 64) }},
		{"wrong file name", func(c *verify.Claims, _ verify.Claims) { c.SubjectName = "other.tar.gz" }},
		{"bundle of another file", func(c *verify.Claims, o verify.Claims) {
			c.SubjectName, c.SubjectSHA256 = o.SubjectName, o.SubjectSHA256
		}},
		{"wrong workflow", func(c *verify.Claims, _ verify.Claims) {
			c.Workflow = strings.Replace(c.Workflow, "release.yml", "evil.yml", 1)
			c.Identity = c.Workflow
		}},
		{"wrong ref", func(c *verify.Claims, _ verify.Claims) {
			c.Ref = "refs/heads/evil"
			c.Workflow = strings.Replace(c.Workflow, "@refs/heads/main", "@refs/heads/evil", 1)
			c.Identity = c.Workflow
		}},
		{"workflow of another ref only", func(c *verify.Claims, _ verify.Claims) { c.Ref = "refs/heads/evil" }},
		{"another signer identity", func(c *verify.Claims, _ verify.Claims) {
			c.Identity = strings.Replace(c.Identity, "release.yml", "evil.yml", 1)
		}},
		{"not a build provenance", func(c *verify.Claims, _ verify.Claims) { c.PredicateType = "https://spdx.dev/Document/v2.3" }},
		{"self-hosted runner", func(c *verify.Claims, _ verify.Claims) { c.Runner = "self-hosted" }},
		{"no runner", func(c *verify.Claims, _ verify.Claims) { c.Runner = "" }},
		{"unknown issuer", func(c *verify.Claims, _ verify.Claims) { c.Issuer = "https://issuer.example.com" }},
		{"another repository", func(c *verify.Claims, _ verify.Claims) { c.Repository = "example-owner/evil" }},
		{"repository made again", func(c *verify.Claims, _ verify.Claims) { c.RepositoryID = "4343" }},
		{"no repository ID", func(c *verify.Claims, _ verify.Claims) { c.RepositoryID = "" }},
	}
}

func keylessCases() []tcase {
	return []tcase{
		{"wrong digest", func(c *verify.Claims, _ verify.Claims) { c.SubjectSHA256 = strings.Repeat("0", 64) }},
		{"wrong file name", func(c *verify.Claims, _ verify.Claims) { c.SubjectName = "other.tar.gz" }},
		{"bundle of another file", func(c *verify.Claims, o verify.Claims) {
			c.SubjectName, c.SubjectSHA256 = o.SubjectName, o.SubjectSHA256
		}},
		{"unknown issuer", func(c *verify.Claims, _ verify.Claims) { c.Issuer = "https://issuer.example.com" }},
		{"another signer", func(c *verify.Claims, _ verify.Claims) {
			c.Identity = strings.Replace(c.Identity, "example-recipes", "evil", 1)
		}},
		{"a GitHub build", func(c *verify.Claims, _ verify.Claims) {
			*c = GitHubClaims(GitHubPolicy, c.SubjectName, c.SubjectSHA256)
		}},
	}
}

// file writes a file with content into dir and returns its path and
// SHA-256.
func file(t *testing.T, dir, name, content string) (string, string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	s := sha256.Sum256([]byte(content))
	return p, hex.EncodeToString(s[:])
}

// Run runs the suite on p, for each profile its describe lists.
func Run(t *testing.T, p Plugin) {
	t.Helper()
	d := p.Impl.Describe()
	if d.ID != p.ID || d.Contract != verify.Type || d.ContractVersion != verify.ContractVersion || !slices.Contains(d.Operations, verify.OpVerify) {
		t.Fatalf("describe = %+v; want the ID %s, the %s contract version %d, and the op verify", d, p.ID, verify.Type, verify.ContractVersion)
	}
	if len(d.Can) == 0 {
		t.Fatal("describe lists no profile in can")
	}
	for _, prof := range d.Can {
		switch prof {
		case verify.ProfileGitHub:
			t.Run(prof, func(t *testing.T) { run(t, p, GitHubPolicy, GitHubClaims, githubCases()) })
		case verify.ProfileKeyless:
			t.Run(prof, func(t *testing.T) { run(t, p, KeylessPolicy, KeylessClaims, keylessCases()) })
		default:
			t.Fatalf("describe lists the profile %q, which this contract does not know", prof)
		}
	}
	// A profile the plugin does not list is refused.
	for _, pol := range []verify.Policy{GitHubPolicy, KeylessPolicy} {
		if slices.Contains(d.Can, pol.Profile) {
			continue
		}
		t.Run("not "+pol.Profile, func(t *testing.T) {
			dir := t.TempDir()
			f, sum := file(t, dir, "recipe.tar.gz", "the recipe")
			ev := p.Evidence(t, dir, KeylessClaims(KeylessPolicy, "recipe.tar.gz", sum))
			if pol.Profile == verify.ProfileGitHub {
				ev = p.Evidence(t, dir, GitHubClaims(GitHubPolicy, "recipe.tar.gz", sum))
			}
			// The plugin itself must refuse: its answer is read, not only
			// the check of core.
			in := verify.In{File: f, Name: "recipe.tar.gz", SHA256: sum, Evidence: ev, Policy: pol, Settings: p.Settings}
			var out verify.Out
			if err := (Serve{p.Impl}).Call(context.Background(), p.ID, verify.OpVerify, in, &out); err == nil && out.OK {
				t.Fatalf("a policy of profile %s was accepted by a plugin that does not list it", pol.Profile)
			}
		})
	}
}

func run(t *testing.T, p Plugin, pol verify.Policy, good func(verify.Policy, string, string) verify.Claims, cases []tcase) {
	t.Helper()
	dir := t.TempDir()
	f, sum := file(t, dir, "recipe.tar.gz", "the recipe")
	_, otherSum := file(t, dir, "other.tar.gz", "another file")
	other := good(pol, "other.tar.gz", otherSum)
	call := func(ev string) (verify.Claims, error) {
		in := verify.In{File: f, Name: "recipe.tar.gz", SHA256: sum, Evidence: ev, Policy: pol, Settings: p.Settings}
		return verify.Verify(context.Background(), Serve{p.Impl}, p.ID, in)
	}
	t.Run("accept", func(t *testing.T) {
		want := good(pol, "recipe.tar.gz", sum)
		got, err := call(p.Evidence(t, t.TempDir(), want))
		if err != nil {
			t.Fatalf("a good bundle was refused: %v", err)
		}
		if got.SubjectName != want.SubjectName || got.SubjectSHA256 != want.SubjectSHA256 || got.Issuer != want.Issuer {
			t.Fatalf("claims = %+v, want %+v", got, want)
		}
	})
	for _, tc := range cases {
		t.Run("refuse "+tc.name, func(t *testing.T) {
			c := good(pol, "recipe.tar.gz", sum)
			tc.change(&c, other)
			if _, err := call(p.Evidence(t, t.TempDir(), c)); err == nil {
				t.Fatalf("a bundle with %s was accepted", tc.name)
			}
		})
	}
	t.Run("refuse a bad signature", func(t *testing.T) {
		if _, err := call(p.Broken(t, t.TempDir(), good(pol, "recipe.tar.gz", sum))); err == nil {
			t.Fatal("a bundle that the tool refuses was accepted")
		}
	})
	t.Run("refuse no evidence", func(t *testing.T) {
		if _, err := call(filepath.Join(t.TempDir(), "missing.json")); err == nil {
			t.Fatal("a missing bundle was accepted")
		}
	})
}
