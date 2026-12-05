package verifysigstore

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/verify"
)

// The real data: the bundle of the release v0.8.0 of pullgate, and the
// trusted root of the public Sigstore instance, as gh attestation
// trusted-root printed it on 2026-12-05.
const (
	realName = "pullgate_0.8.0_linux_amd64.tar.gz"
	realSum  = "44a563b6d2818630857cd581fa4ea6b8af07026474afaa4824d0920c29204725"
	realID   = "https://github.com/code6x/pullgate/.github/workflows/release.yml@refs/heads/main"
)

func realData(t *testing.T) ([]byte, []TrustedRoot) {
	t.Helper()
	b, err := os.ReadFile("testdata/pullgate_0.8.0.sigstore.json")
	if err != nil {
		t.Fatal(err)
	}
	rb, err := os.ReadFile("testdata/public-good-trusted-root.json")
	if err != nil {
		t.Fatal(err)
	}
	roots, err := ParseTrustedRoot(rb)
	if err != nil {
		t.Fatal(err)
	}
	return b, roots
}

// TestRealRelease: the real bundle of a release passes, with the claims
// that gh attestation verify reports for it, and meets the policy of a
// pullgate release.
func TestRealRelease(t *testing.T) {
	b, roots := realData(t)
	c, err := Check(b, roots, realName, realSum)
	if err != nil {
		t.Fatal(err)
	}
	want := verify.Claims{SubjectName: realName, SubjectSHA256: realSum, Issuer: verify.GitHubIssuer, Identity: realID,
		Repository: "code6x/pullgate", RepositoryID: "1453931786", Workflow: realID, Ref: "refs/heads/main",
		Runner: verify.GitHubHosted, PredicateType: verify.SLSAProvenance}
	if c != want {
		t.Fatalf("claims\n%+v, want\n%+v", c, want)
	}
	p := verify.Policy{Profile: verify.ProfileGitHub, Repository: "code6x/pullgate", RepositoryID: "1453931786",
		Workflow: ".github/workflows/release.yml", Ref: "refs/heads/main"}
	if err := verify.Check(p, realName, realSum, c); err != nil {
		t.Fatal(err)
	}
}

// edit changes the real bundle as JSON.
func edit(t *testing.T, b []byte, f func(m map[string]any)) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	f(m)
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func entry(m map[string]any) map[string]any {
	return m["verificationMaterial"].(map[string]any)["tlogEntries"].([]any)[0].(map[string]any)
}

func flip(s string) string {
	raw, _ := base64.StdEncoding.DecodeString(s)
	raw[len(raw)/2] ^= 1
	return base64.StdEncoding.EncodeToString(raw)
}

// TestRealReleaseDenies: each change of the real bundle, or of what is
// asked, is refused.
func TestRealReleaseDenies(t *testing.T) {
	b, roots := realData(t)
	for _, tc := range []struct {
		name      string
		bundle    func(m map[string]any)
		file, sum string
		roots     []TrustedRoot
		want      string
	}{
		{name: "another file name", file: "pullgate_0.8.0_linux_386.tar.gz", want: "no signed subject"},
		{name: "another digest", sum: strings.Repeat("0", 64), want: "no signed subject"},
		{name: "the name of another file of the release", file: "pullgate_0.8.0_linux_arm64.tar.gz", want: "no signed subject"},
		{name: "a changed payload", bundle: func(m map[string]any) {
			e := m["dsseEnvelope"].(map[string]any)
			e["payload"] = flip(e["payload"].(string))
		}, want: "another payload"},
		{name: "a changed signature", bundle: func(m map[string]any) {
			s := m["dsseEnvelope"].(map[string]any)["signatures"].([]any)[0].(map[string]any)
			s["sig"] = flip(s["sig"].(string))
		}, want: "another signature"},
		{name: "a changed time", bundle: func(m map[string]any) { entry(m)["integratedTime"] = "1796458006" }, want: "signed entry timestamp"},
		{name: "a changed log index", bundle: func(m map[string]any) { entry(m)["logIndex"] = "4268298718" }, want: "signed entry timestamp"},
		{name: "a changed timestamp signature", bundle: func(m map[string]any) {
			p := entry(m)["inclusionPromise"].(map[string]any)
			p["signedEntryTimestamp"] = flip(p["signedEntryTimestamp"].(string))
		}, want: "signed entry timestamp"},
		{name: "no timestamp", bundle: func(m map[string]any) { delete(entry(m), "inclusionPromise") }, want: "no signed entry timestamp"},
		{name: "a changed proof", bundle: func(m map[string]any) {
			h := entry(m)["inclusionProof"].(map[string]any)["hashes"].([]any)
			h[3] = flip(h[3].(string))
		}, want: "inclusion proof"},
		{name: "a changed checkpoint", bundle: func(m map[string]any) {
			c := entry(m)["inclusionProof"].(map[string]any)["checkpoint"].(map[string]any)
			c["envelope"] = strings.Replace(c["envelope"].(string), "rekor.sigstore.dev - ", "rekor.sigstore.dev  - ", 1)
		}, want: "checkpoint"},
		{name: "a log that is not trusted", bundle: func(m map[string]any) {
			entry(m)["logId"] = map[string]any{"keyId": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))}
		}, want: "no log of the trusted root"},
		{name: "another kind of entry", bundle: func(m map[string]any) {
			entry(m)["kindVersion"] = map[string]any{"kind": "hashedrekord", "version": "0.0.1"}
		}, want: "another kind"},
		{name: "a message signature too", bundle: func(m map[string]any) {
			m["messageSignature"] = map[string]any{"signature": "AA=="}
		}, want: "message signature"},
		{name: "another payload type", bundle: func(m map[string]any) {
			m["dsseEnvelope"].(map[string]any)["payloadType"] = "text/plain"
		}, want: "not an in-toto statement"},
		{name: "not a bundle", bundle: func(m map[string]any) { m["mediaType"] = "application/json" }, want: "media type"},
		{name: "no certificate authority", roots: func() []TrustedRoot {
			r := realRoots(t)
			r[0].CertificateAuthorities = nil
			return r
		}(), want: "no certificate authority"},
		{name: "a checkpoint signed by another key", bundle: func(m map[string]any) {
			c := entry(m)["inclusionProof"].(map[string]any)["checkpoint"].(map[string]any)
			text, sigs, _ := strings.Cut(c["envelope"].(string), "\n\n")
			f := strings.Fields(strings.Split(sigs, "\n")[0])
			raw, _ := base64.StdEncoding.DecodeString(f[2])
			k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			h := sha256.Sum256([]byte(text + "\n"))
			sig, _ := ecdsa.SignASN1(rand.Reader, k, h[:])
			f[2] = base64.StdEncoding.EncodeToString(append(raw[:4:4], sig...))
			c["envelope"] = text + "\n\n" + strings.Join(f, " ") + "\n"
		}, want: "no signature of the log's key"},
		{name: "a certificate authority that was not valid then", roots: func() []TrustedRoot {
			r := realRoots(t)
			for i := range r[0].CertificateAuthorities {
				r[0].CertificateAuthorities[i].ValidFor.End = r[0].CertificateAuthorities[i].ValidFor.Start
			}
			return r
		}(), want: "no certificate authority"},
		{name: "a log key that was not valid then", roots: func() []TrustedRoot {
			r := realRoots(t)
			for i := range r[0].Tlogs {
				r[0].Tlogs[i].PublicKey.ValidFor.End = r[0].Tlogs[i].PublicKey.ValidFor.Start
			}
			return r
		}(), want: "no log of the trusted root"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bb := b
			if tc.bundle != nil {
				bb = edit(t, b, tc.bundle)
			}
			file, sum, rs := realName, realSum, roots
			if tc.file != "" {
				file = tc.file
			}
			if tc.sum != "" {
				sum = tc.sum
			}
			if tc.roots != nil {
				rs = tc.roots
			}
			_, err := Check(bb, rs, file, sum)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
		})
	}
}

func realRoots(t *testing.T) []TrustedRoot {
	_, r := realData(t)
	return r
}

// TestProofDenies: each bad inclusion proof is refused, and so is a
// checkpoint of another size or root.
func TestProofDenies(t *testing.T) {
	h := func(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }
	leaf := h(1)
	// A tree of 2 leaves: the root of leaf at index 0 is node(leaf, h(2)).
	root, err := rootFromProof(0, 2, leaf, [][]byte{h(2)})
	if err != nil || !bytes.Equal(root, nodeHash(leaf, h(2))) {
		t.Fatalf("a good proof: %x %v", root, err)
	}
	for _, tc := range []struct {
		name        string
		index, size uint64
		proof       [][]byte
	}{
		{"an index not in the tree", 2, 2, [][]byte{h(2)}},
		{"a proof too short", 0, 4, [][]byte{h(2)}},
		{"a proof too long", 0, 2, [][]byte{h(2), h(3)}},
		{"a hash of the wrong size", 0, 2, [][]byte{h(2)[:31]}},
	} {
		if _, err := rootFromProof(tc.index, tc.size, leaf, tc.proof); err == nil {
			t.Errorf("%s: accepted", tc.name)
		}
	}
	// The real checkpoint, with another size or root.
	b, roots := realData(t)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	p := entry(m)["inclusionProof"].(map[string]any)
	env := p["checkpoint"].(map[string]any)["envelope"].(string)
	rh, _ := base64.StdEncoding.DecodeString(p["rootHash"].(string))
	size, _ := strconv.ParseUint(p["treeSize"].(string), 10, 64)
	id, _ := base64.StdEncoding.DecodeString(entry(m)["logId"].(map[string]any)["keyId"].(string))
	var key any
	for _, l := range roots[0].Tlogs {
		if bytes.Equal(l.LogID.KeyID, id) {
			key, _ = x509.ParsePKIXPublicKey(l.PublicKey.RawBytes)
		}
	}
	if err := checkCheckpoint(env, key, id, size, rh); err != nil {
		t.Fatalf("the real checkpoint: %v", err)
	}
	if err := checkCheckpoint(env, key, id, size+1, rh); err == nil || !strings.Contains(err.Error(), "size") {
		t.Errorf("another size: %v", err)
	}
	if err := checkCheckpoint(env, key, id, size, h(9)); err == nil || !strings.Contains(err.Error(), "root hash") {
		t.Errorf("another root: %v", err)
	}
}

// TestNumbers: protobuf JSON numbers, as strings or numbers; anything
// else is refused.
func TestNumbers(t *testing.T) {
	for in, want := range map[string]int64{`"123"`: 123, `123`: 123} {
		var v i64
		if err := json.Unmarshal([]byte(in), &v); err != nil || int64(v) != want {
			t.Errorf("%s: %d %v", in, v, err)
		}
	}
	for _, in := range []string{`"123`, `"-1"`, `"x"`, `1.5`} {
		var v i64
		if err := json.Unmarshal([]byte(in), &v); err == nil {
			t.Errorf("%s: accepted", in)
		}
	}
}
