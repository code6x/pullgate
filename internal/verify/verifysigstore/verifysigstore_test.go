package verifysigstore

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/verify"
	"github.com/code6x/pullgate/internal/verify/verifytest"
)

func settingsOf(root string) json.RawMessage {
	b, _ := json.Marshal(Settings{TrustedRoot: root})
	return b
}

// TestConformance: verify-sigstore passes the suite of every verifier,
// for both profiles it lists, with bundles of a made-up Sigstore.
func TestConformance(t *testing.T) {
	s := newSigner(t)
	verifytest.Run(t, verifytest.Plugin{
		ID: ID, Impl: &Impl{}, Settings: settingsOf(s.writeRoot(t)),
		Evidence: func(t *testing.T, dir string, c verify.Claims) string { return write(t, dir, s.bundle(t, c, nil)) },
		// A DSSE signature of another key: the log entry is of it, but
		// it does not verify with the certificate.
		Broken: func(t *testing.T, dir string, c verify.Claims) string {
			return write(t, dir, s.bundle(t, c, func(p *parts, stage string) {
				if stage != "sig" {
					return
				}
				other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
				h := sha256.Sum256(pae("application/vnd.in-toto+json", p.payload))
				p.sig, _ = ecdsa.SignASN1(rand.Reader, other, h[:])
			}))
		},
	})
}

// gitLabClaims are the claims of a keyless signature of a GitLab CI job,
// as GitLab's keyless signing makes them: the identity is the URL of the
// CI config at a ref, and the issuer is the GitLab instance.
func gitLabClaims(name, sum string) verify.Claims {
	return verify.Claims{SubjectName: name, SubjectSHA256: sum, Issuer: "https://gitlab.example.com",
		Identity: "https://gitlab.example.com/example-group/example-project//.gitlab-ci.yml@refs/heads/main"}
}

// fileOf writes a file and returns its path and SHA-256.
func fileOf(t *testing.T, dir, name, content string) (string, string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256([]byte(content))
	return p, hex.EncodeToString(h[:])
}

// TestGitLabKeyless: a GitLab-style keyless bundle passes with the
// profile keyless, through the plugin and the check of core, and is
// refused as a GitHub build.
func TestGitLabKeyless(t *testing.T) {
	s := newSigner(t)
	settings := settingsOf(s.writeRoot(t))
	dir := privateDir(t)
	f, sum := fileOf(t, dir, "recipe.tar.gz", "a recipe built on GitLab")
	c := gitLabClaims("recipe.tar.gz", sum)
	ev := write(t, dir, s.bundle(t, c, nil))
	pol := verify.Policy{Profile: verify.ProfileKeyless, Issuer: c.Issuer, Identity: c.Identity}
	in := verify.In{File: f, Name: "recipe.tar.gz", SHA256: sum, Evidence: ev, Policy: pol, Settings: settings}
	got, err := verify.Verify(context.Background(), verifytest.Serve{Impl: &Impl{}}, ID, in)
	if err != nil {
		t.Fatal(err)
	}
	if got.Identity != c.Identity || got.Issuer != c.Issuer || got.SubjectName != "recipe.tar.gz" {
		t.Fatalf("claims %+v", got)
	}
	in.Policy = verify.Policy{Profile: verify.ProfileGitHub, Repository: "example-group/example-project",
		Workflow: ".github/workflows/release.yml", Ref: "refs/heads/main"}
	if _, err := verify.Verify(context.Background(), verifytest.Serve{Impl: &Impl{}}, ID, in); err == nil {
		t.Fatal("a GitLab signature passed as a GitHub build")
	}
	in.Policy = verify.Policy{Profile: verify.ProfileKeyless, Issuer: "https://gitlab.com", Identity: c.Identity}
	if _, err := verify.Verify(context.Background(), verifytest.Serve{Impl: &Impl{}}, ID, in); err == nil {
		t.Fatal("a signature of another GitLab instance passed")
	}
}

// TestDenies: what only a real verifier can see, each refused by the
// plugin itself: a forged certificate, a certificate that was not valid
// at the time of the log, a log entry that the log did not sign, a
// trusted root that others can change or that is missing, and a file
// that changed.
func TestDenies(t *testing.T) {
	s := newSigner(t)
	root := s.writeRoot(t)
	other := newSigner(t)
	for _, tc := range []struct {
		name     string
		change   func(p *parts, stage string)
		settings json.RawMessage
		setup    func(t *testing.T, file string)
		want     string
	}{
		{name: "a certificate of another CA", change: func(p *parts, stage string) {
			if stage == "cert" {
				p.ca = other
			}
		}, want: "does not chain"},
		{name: "a certificate that expired before the log entry", change: func(p *parts, stage string) {
			if stage == "cert" {
				p.certNotBefore = s.when.Add(-time.Hour)
			}
		}, want: "does not chain"},
		{name: "a certificate from after the log entry", change: func(p *parts, stage string) {
			if stage == "cert" {
				p.certNotBefore = s.when.Add(time.Minute)
			}
		}, want: "does not chain"},
		{name: "a timestamp of another log key", change: func(p *parts, stage string) {
			if stage == "set" {
				h := sha256.Sum256(p.setPayload)
				p.set, _ = ecdsa.SignASN1(rand.Reader, other.logKey, h[:])
			}
		}, want: "signed entry timestamp"},
		{name: "a log entry of another payload", change: func(p *parts, stage string) {
			if stage == "body" {
				p.body = []byte(strings.Replace(string(p.body), `"value":"`, `"value":"0`, 1))
			}
		}, want: "another payload"},
		{name: "a certificate that may not sign code", change: func(p *parts, stage string) {
			if stage == "cert" {
				p.usage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
			}
		}, want: "does not chain"},
		{name: "a log entry of another certificate", change: func(p *parts, stage string) {
			if stage != "body" {
				return
			}
			var b map[string]any
			_ = json.Unmarshal(p.body, &b)
			sig := b["spec"].(map[string]any)["signatures"].([]any)[0].(map[string]any)
			sig["verifier"] = base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.ca.Raw}))
			p.body, _ = json.Marshal(b)
		}, want: "another certificate"},
		{name: "a trusted root behind a symlink", settings: func() json.RawMessage {
			link := filepath.Join(privateDir(t), "link.json")
			if err := os.Symlink(root, link); err != nil {
				t.Fatal(err)
			}
			return settingsOf(link)
		}(), want: "the trusted root"},
		{name: "a trusted root that others can change", setup: func(t *testing.T, _ string) {
			if err := os.Chmod(root, 0o666); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(root, 0o600) })
		}, want: "the trusted root"},
		{name: "no trusted root", settings: settingsOf(filepath.Join(t.TempDir(), "none.json")), want: "the trusted root"},
		{name: "a trusted root of another Sigstore", settings: settingsOf(other.writeRoot(t)), want: "no log of the trusted root"},
		{name: "a relative trusted root", settings: settingsOf("trusted-root.json"), want: "not a clean absolute path"},
		{name: "an unknown setting", settings: json.RawMessage(`{"trusted_root":"/x","gh":"/usr/bin/gh"}`), want: "the one key is trusted_root"},
		{name: "a file that changed", setup: func(t *testing.T, file string) {
			if err := os.WriteFile(file, []byte("changed"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, want: "the file changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := privateDir(t)
			f, sum := fileOf(t, dir, "recipe.tar.gz", "the recipe")
			ev := write(t, dir, s.bundle(t, gitLabClaims("recipe.tar.gz", sum), tc.change))
			settings := settingsOf(root)
			if tc.settings != nil {
				settings = tc.settings
			}
			if tc.setup != nil {
				tc.setup(t, f)
			}
			c := gitLabClaims("recipe.tar.gz", sum)
			in := verify.In{File: f, Name: "recipe.tar.gz", SHA256: sum, Evidence: ev, Settings: settings,
				Policy: verify.Policy{Profile: verify.ProfileKeyless, Issuer: c.Issuer, Identity: c.Identity}}
			out := (&Impl{}).Verify(context.Background(), in)
			if out.OK || !strings.Contains(out.Reason, tc.want) {
				t.Fatalf("ok %v, reason %q; want a refusal with %q", out.OK, out.Reason, tc.want)
			}
		})
	}
}

// TestDescribe: the ID, the contract and both profiles.
func TestDescribe(t *testing.T) {
	d := (&Impl{}).Describe()
	if d.ID != "code6x.pullgate/verify-sigstore" || d.Contract != verify.Type || len(d.Can) != 2 {
		t.Fatalf("describe %+v", d)
	}
}
