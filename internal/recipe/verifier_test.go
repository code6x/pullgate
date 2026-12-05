package recipe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/verify"
)

const testVerifier = "example.tools/verify-test"

// fakeVerifier answers verify with out, and keeps what it got.
type fakeVerifier struct {
	out    func(in verify.In) verify.Out
	got    verify.In
	sum    string // the SHA-256 of the file it read
	folder os.FileMode
}

func (v *fakeVerifier) Describe() plugin.Description {
	return plugin.Description{ID: testVerifier, Version: "1.0.0", Contract: verify.Type, ContractVersion: verify.ContractVersion,
		Operations: []string{plugin.Describe, verify.OpVerify}, Can: []string{verify.ProfileGitHub}}
}

func (v *fakeVerifier) Verify(_ context.Context, in verify.In) verify.Out {
	v.got = in
	if b, err := os.ReadFile(in.File); err == nil {
		s := sha256.Sum256(b)
		v.sum = hex.EncodeToString(s[:])
	}
	if fi, err := os.Stat(strings.TrimSuffix(in.File, "/"+in.Name)); err == nil {
		v.folder = fi.Mode().Perm()
	}
	return v.out(in)
}

// goodClaims are the claims of a good build of the file of in.
func goodClaims(in verify.In) verify.Claims {
	p := in.Policy
	return verify.Claims{SubjectName: in.Name, SubjectSHA256: in.SHA256, Issuer: verify.GitHubIssuer,
		Identity: p.GitHubIdentity(), Repository: p.Repository, Workflow: p.GitHubIdentity(), Ref: p.Ref,
		Runner: verify.GitHubHosted, PredicateType: verify.SLSAProvenance}
}

func withVerifier(r *rel, v *fakeVerifier) {
	r.f.Verifier = verify.Local{ID: testVerifier, Impl: v}
	r.f.VerifierID = testVerifier
	// gh is not used with a verifier of the catalog.
	r.f.GH = "/nonexistent/gh"
}

func TestFetchWithACatalogVerifier(t *testing.T) {
	r := newRel(t, tarball(t, good()))
	v := &fakeVerifier{out: func(in verify.In) verify.Out { return verify.Out{OK: true, Claims: goodClaims(in)} }}
	withVerifier(r, v)
	if _, err := r.fetch(); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	sum := sha256.Sum256(r.files[r.path(file)])
	want := hex.EncodeToString(sum[:])
	p := v.got.Policy
	if v.got.Name != file || v.got.SHA256 != want || v.sum != want || v.folder != 0o700 {
		t.Fatalf("the verifier got %+v; it read SHA-256 %s in a folder of mode %o", v.got, v.sum, v.folder)
	}
	if p.Profile != verify.ProfileGitHub || p.Repository != "example-org/example-recipe" || p.Workflow != DefaultWorkflow || p.Ref != "refs/heads/main" {
		t.Fatalf("policy = %+v", p)
	}
	if !strings.Contains(r.out.String(), "Verifier: "+testVerifier) {
		t.Fatalf("the output does not name the verifier:\n%s", r.out.String())
	}
}

func TestFetchRefusesWhatTheVerifierCannotProve(t *testing.T) {
	for name, out := range map[string]func(in verify.In) verify.Out{
		"refused": func(verify.In) verify.Out { return verify.Out{Reason: "bad signature"} },
		"ok, another workflow": func(in verify.In) verify.Out {
			c := goodClaims(in)
			c.Workflow = strings.Replace(c.Workflow, "release.yml", "evil.yml", 1)
			return verify.Out{OK: true, Claims: c}
		},
		"ok, a self-hosted runner": func(in verify.In) verify.Out {
			c := goodClaims(in)
			c.Runner = "self-hosted"
			return verify.Out{OK: true, Claims: c}
		},
		"ok, no claims": func(verify.In) verify.Out { return verify.Out{OK: true} },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRel(t, tarball(t, good()))
			withVerifier(r, &fakeVerifier{out: out})
			if _, err := r.fetch(); err == nil || !strings.Contains(err.Error(), "Nothing was written") {
				t.Fatalf("fetch: %v", err)
			}
			r.nothing()
		})
	}
	// A verifier ID that the caller does not know is refused.
	r := newRel(t, tarball(t, good()))
	withVerifier(r, &fakeVerifier{out: func(in verify.In) verify.Out { return verify.Out{OK: true, Claims: goodClaims(in)} }})
	r.f.VerifierID = "example.tools/verify-other"
	if _, err := r.fetch(); err == nil {
		t.Fatal("fetch with an unknown verifier passed")
	}
	r.nothing()
}

// A verifier that hangs is stopped at the time limit; nothing is written.
func TestFetchStopsAVerifierThatHangs(t *testing.T) {
	r := newRel(t, tarball(t, good()))
	withVerifier(r, &fakeVerifier{out: func(verify.In) verify.Out {
		time.Sleep(3 * time.Second)
		return verify.Out{Reason: "too late"}
	}})
	r.f.Verifier = slowCaller{verify.Local{ID: testVerifier, Impl: r.f.Verifier.(verify.Local).Impl}}
	r.f.GHTimeout = 100 * time.Millisecond
	start := time.Now()
	if _, err := r.fetch(); err == nil || !strings.Contains(err.Error(), "Nothing was written") {
		t.Fatalf("fetch: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("the fetch waited %s for a verifier that hangs", d)
	}
	r.nothing()
}

// slowCaller stops at the end of ctx, as the plugin call does.
type slowCaller struct{ verify.Local }

func (s slowCaller) Call(ctx context.Context, id, op string, in, out any) error {
	done := make(chan error, 1)
	go func() { done <- s.Local.Call(context.WithoutCancel(ctx), id, op, in, out) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s slowCaller) DescribeCheck(ctx context.Context, id string) (*plugin.Description, error) {
	return s.Local.DescribeCheck(ctx, id)
}
