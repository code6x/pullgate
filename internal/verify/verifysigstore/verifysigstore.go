// Package verifysigstore is the verifier plugin
// code6x.pullgate/verify-sigstore (DESIGN.md section 29). It checks a
// Sigstore bundle itself, with the Go standard library only, against a
// Sigstore trusted root that the owner keeps in a file of root. It needs
// no gh and no network, and it does not depend on GitHub: the same code
// checks a keyless signature of another CI, for example GitLab.
//
// It checks, and refuses on the first failure:
//   - the bundle: a Sigstore bundle (v0.1 to v0.3) with one signing
//     certificate and a DSSE envelope of an in-toto statement;
//   - a transparency log entry of a log of the trusted root: its signed
//     entry timestamp, its inclusion proof and signed checkpoint when the
//     bundle has one, and that the entry is of this very signature and
//     certificate;
//   - the certificate chain to a certificate authority of the trusted
//     root, at the time that the log signed (Fulcio certificates live
//     for minutes);
//   - the DSSE signature with the key of the certificate;
//   - the statement names the file with its SHA-256.
//
// It answers the claims of the certificate and the statement. The
// caller checks them against the policy again (verify.Check).
package verifysigstore

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/verify"
)

// ID is the ID of verify-sigstore.
const ID = verify.Owner + "verify-sigstore"

// Version is the version that describe reports (the pullgate version).
var Version = "dev"

// DefaultTrustedRoot is the trusted root when the settings name none.
const DefaultTrustedRoot = "/etc/pullgate/sigstore-trusted-root.json"

// Limits of what is read.
const (
	maxBundle = 4 << 20
	maxRoot   = 4 << 20
)

// Settings are the settings of verify-sigstore in the host config.
type Settings struct {
	// TrustedRoot is the absolute path of the Sigstore trusted root: one
	// JSON object, or several (one a line, as "gh attestation
	// trusted-root" prints them). It must be a file that only the
	// plugin's user (or root) can change, in safe folders.
	TrustedRoot string `json:"trusted_root,omitempty"`
}

// Impl is verify-sigstore.
type Impl struct{}

var _ verify.Impl = (*Impl)(nil)

// Describe answers describe.
func (*Impl) Describe() plugin.Description {
	return plugin.Description{
		ID: ID, Version: Version, Contract: verify.Type, ContractVersion: verify.ContractVersion,
		Operations: []string{plugin.Describe, verify.OpVerify}, Can: []string{verify.ProfileGitHub, verify.ProfileKeyless},
	}
}

func refuse(f string, a ...any) verify.Out {
	return verify.Out{Reason: plugin.CleanReason(fmt.Sprintf(f, a...))}
}

// Verify checks the bundle of in.File and answers its claims.
func (*Impl) Verify(ctx context.Context, in verify.In) verify.Out {
	if in.Policy.Profile != verify.ProfileGitHub && in.Policy.Profile != verify.ProfileKeyless {
		return refuse("verify-sigstore checks only the profiles %s and %s, not %q", verify.ProfileGitHub, verify.ProfileKeyless, in.Policy.Profile)
	}
	if _, err := in.Policy.Normal(); err != nil {
		return refuse("%v", err)
	}
	if err := verify.CheckIn(in); err != nil {
		return refuse("%v", err)
	}
	s, err := settings(in.Settings)
	if err != nil {
		return refuse("%v", err)
	}
	roots, err := LoadTrustedRoot(s.TrustedRoot)
	if err != nil {
		return refuse("%v", err)
	}
	if err := ctx.Err(); err != nil {
		return refuse("%v", err)
	}
	sum, err := hashFile(in.File)
	if err != nil {
		return refuse("%v", err)
	}
	if sum != in.SHA256 {
		return refuse("the SHA-256 of %s is not the one that root computed; the file changed", in.Name)
	}
	b, err := readLimited(in.Evidence, maxBundle)
	if err != nil {
		return refuse("the bundle: %v", err)
	}
	c, err := Check(b, roots, in.Name, in.SHA256)
	if err != nil {
		return refuse("%v", err)
	}
	return verify.Out{OK: true, Claims: c}
}

func settings(raw json.RawMessage) (Settings, error) {
	var s Settings
	if len(raw) > 0 && string(raw) != "null" {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&s); err != nil {
			return s, fmt.Errorf("the settings of verify-sigstore: %w; the one key is trusted_root", err)
		}
	}
	if s.TrustedRoot == "" {
		s.TrustedRoot = DefaultTrustedRoot
	}
	if !filepath.IsAbs(s.TrustedRoot) || filepath.Clean(s.TrustedRoot) != s.TrustedRoot {
		return s, fmt.Errorf("trusted_root %q is not a clean absolute path; fix the setting trusted_root", s.TrustedRoot)
	}
	return s, nil
}

// readLimited reads the regular file p, opened without following a
// link, up to max bytes.
func readLimited(p string, max int64) ([]byte, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|oNoFollow, 0) //nolint:gosec // a path of root: the evidence, or the trusted root that was checked
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", p)
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s is bigger than %d bytes", p, max)
	}
	return b, nil
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p) //nolint:gosec // the file to check, a clean absolute path (verify.CheckIn)
	if err != nil {
		return "", fmt.Errorf("cannot read the file to check: %w", err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("cannot read the file to check: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// i64 is an int64 of protobuf JSON: a string or a number.
type i64 int64

func (v *i64) UnmarshalJSON(b []byte) error {
	s := string(b)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return fmt.Errorf("not a number: %.20s", s)
	}
	*v = i64(n)
	return nil
}

type rawBytes struct {
	RawBytes []byte `json:"rawBytes"`
}

type bundle struct {
	MediaType            string `json:"mediaType"`
	VerificationMaterial struct {
		Certificate          *rawBytes `json:"certificate"`
		X509CertificateChain *struct {
			Certificates []rawBytes `json:"certificates"`
		} `json:"x509CertificateChain"`
		PublicKey   json.RawMessage `json:"publicKey"`
		TlogEntries []tlogEntry     `json:"tlogEntries"`
	} `json:"verificationMaterial"`
	DSSEEnvelope *struct {
		Payload     []byte `json:"payload"`
		PayloadType string `json:"payloadType"`
		Signatures  []struct {
			Sig []byte `json:"sig"`
		} `json:"signatures"`
	} `json:"dsseEnvelope"`
	MessageSignature json.RawMessage `json:"messageSignature"`
}

type tlogEntry struct {
	LogIndex i64 `json:"logIndex"`
	LogID    struct {
		KeyID []byte `json:"keyId"`
	} `json:"logId"`
	KindVersion struct {
		Kind    string `json:"kind"`
		Version string `json:"version"`
	} `json:"kindVersion"`
	IntegratedTime   i64 `json:"integratedTime"`
	InclusionPromise *struct {
		SignedEntryTimestamp []byte `json:"signedEntryTimestamp"`
	} `json:"inclusionPromise"`
	InclusionProof *struct {
		LogIndex   i64      `json:"logIndex"`
		RootHash   []byte   `json:"rootHash"`
		TreeSize   i64      `json:"treeSize"`
		Hashes     [][]byte `json:"hashes"`
		Checkpoint struct {
			Envelope string `json:"envelope"`
		} `json:"checkpoint"`
	} `json:"inclusionProof"`
	CanonicalizedBody []byte `json:"canonicalizedBody"`
}

var bundleTypes = []string{
	"application/vnd.dev.sigstore.bundle+json;version=0.1",
	"application/vnd.dev.sigstore.bundle+json;version=0.2",
	"application/vnd.dev.sigstore.bundle+json;version=0.3",
	"application/vnd.dev.sigstore.bundle.v0.3+json",
}

// statement is the part of an in-toto statement that is read.
type statement struct {
	Type          string `json:"_type"`
	PredicateType string `json:"predicateType"`
	Subject       []struct {
		Name   string            `json:"name"`
		Digest map[string]string `json:"digest"`
	} `json:"subject"`
}

// Check verifies the bundle b with the trusted roots, and answers the
// claims of the subject that names the file name with the SHA-256 sum.
// Any doubt is an error.
func Check(b []byte, roots []TrustedRoot, name, sum string) (verify.Claims, error) {
	var bd bundle
	if err := json.Unmarshal(b, &bd); err != nil {
		return verify.Claims{}, fmt.Errorf("the bundle is not a Sigstore bundle: %w", err)
	}
	if !slices.Contains(bundleTypes, bd.MediaType) {
		return verify.Claims{}, fmt.Errorf("the bundle has the media type %q, not a Sigstore bundle of version 0.1 to 0.3", bd.MediaType)
	}
	vm := bd.VerificationMaterial
	var der []byte
	switch {
	case vm.Certificate != nil && vm.X509CertificateChain == nil:
		der = vm.Certificate.RawBytes
	case vm.Certificate == nil && vm.X509CertificateChain != nil && len(vm.X509CertificateChain.Certificates) > 0:
		der = vm.X509CertificateChain.Certificates[0].RawBytes
	default:
		return verify.Claims{}, errors.New("the bundle has no single signing certificate (a bundle with only a public key is not keyless, and is refused)")
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return verify.Claims{}, fmt.Errorf("the signing certificate: %w", err)
	}
	if len(bd.MessageSignature) > 0 && string(bd.MessageSignature) != "null" {
		return verify.Claims{}, errors.New("the bundle holds a message signature, which signs the bytes but not the file name; sign an in-toto statement instead (for example cosign attest-blob)")
	}
	env := bd.DSSEEnvelope
	if env == nil || len(env.Signatures) != 1 {
		return verify.Claims{}, errors.New("the bundle has no DSSE envelope with exactly one signature")
	}
	if env.PayloadType != "application/vnd.in-toto+json" {
		return verify.Claims{}, fmt.Errorf("the DSSE payload type is %q, not an in-toto statement", env.PayloadType)
	}
	if len(vm.TlogEntries) == 0 {
		return verify.Claims{}, errors.New("the bundle has no transparency log entry")
	}
	// The log: the first entry that verifies fully gives the time.
	var when time.Time
	var tlogErr error
	for _, e := range vm.TlogEntries {
		t, err := checkEntry(e, roots, leaf, env.Payload, env.Signatures[0].Sig)
		if err == nil {
			when = t
			tlogErr = nil
			break
		}
		if tlogErr == nil {
			tlogErr = err
		}
	}
	if tlogErr != nil {
		return verify.Claims{}, fmt.Errorf("the transparency log entry: %w", tlogErr)
	}
	if err := checkChain(leaf, roots, when); err != nil {
		return verify.Claims{}, err
	}
	if err := verifySig(leaf.PublicKey, pae(env.PayloadType, env.Payload), env.Signatures[0].Sig); err != nil {
		return verify.Claims{}, fmt.Errorf("the DSSE signature: %w", err)
	}
	var st statement
	if err := json.Unmarshal(env.Payload, &st); err != nil {
		return verify.Claims{}, fmt.Errorf("the signed statement: %w", err)
	}
	if st.Type != "https://in-toto.io/Statement/v1" && st.Type != "https://in-toto.io/Statement/v0.1" {
		return verify.Claims{}, fmt.Errorf("the signed payload is not an in-toto statement (_type %q)", st.Type)
	}
	c, err := certClaims(leaf)
	if err != nil {
		return verify.Claims{}, err
	}
	c.PredicateType = st.PredicateType
	for _, s := range st.Subject {
		if s.Name == name && strings.EqualFold(s.Digest["sha256"], sum) {
			c.SubjectName, c.SubjectSHA256 = s.Name, strings.ToLower(s.Digest["sha256"])
			return c, nil
		}
	}
	return verify.Claims{}, fmt.Errorf("no signed subject names %s with its SHA-256", name)
}

// pae is the DSSE pre-authentication encoding.
func pae(typ string, payload []byte) []byte {
	return fmt.Appendf(nil, "DSSEv1 %d %s %d %s", len(typ), typ, len(payload), payload)
}

// verifySig checks sig over msg with the key pub: ECDSA P-256 with
// SHA-256, P-384 with SHA-384, or Ed25519.
func verifySig(pub crypto.PublicKey, msg, sig []byte) error {
	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		var digest []byte
		switch k.Curve {
		case elliptic.P256():
			h := sha256.Sum256(msg)
			digest = h[:]
		case elliptic.P384():
			h := sha512.Sum384(msg)
			digest = h[:]
		default:
			return errors.New("an ECDSA key that is not P-256 or P-384")
		}
		if !ecdsa.VerifyASN1(k, digest, sig) {
			return errors.New("the signature does not verify")
		}
		return nil
	case ed25519.PublicKey:
		if !ed25519.Verify(k, msg, sig) {
			return errors.New("the signature does not verify")
		}
		return nil
	}
	return fmt.Errorf("a key of the type %T, which is not supported", pub)
}

// checkEntry checks one transparency log entry, and answers the time
// that the log signed.
func checkEntry(e tlogEntry, roots []TrustedRoot, leaf *x509.Certificate, payload, sig []byte) (time.Time, error) {
	when := time.Unix(int64(e.IntegratedTime), 0).UTC()
	var key crypto.PublicKey
	for _, r := range roots {
		for _, l := range r.Tlogs {
			if bytes.Equal(l.LogID.KeyID, e.LogID.KeyID) && l.PublicKey.ValidFor.covers(when) {
				k, err := x509.ParsePKIXPublicKey(l.PublicKey.RawBytes)
				if err != nil {
					return when, fmt.Errorf("the key of the log %s in the trusted root: %w", l.BaseURL, err)
				}
				key = k
			}
		}
	}
	if key == nil {
		return when, errors.New("it is of no log of the trusted root, or the log's key was not valid at its time")
	}
	if err := checkBody(e, leaf, payload, sig); err != nil {
		return when, err
	}
	// The signed entry timestamp proves the time and the entry.
	if e.InclusionPromise == nil || len(e.InclusionPromise.SignedEntryTimestamp) == 0 {
		return when, errors.New("it has no signed entry timestamp (a log without one is not supported yet)")
	}
	set := fmt.Appendf(nil, `{"body":%q,"integratedTime":%d,"logID":%q,"logIndex":%d}`,
		base64.StdEncoding.EncodeToString(e.CanonicalizedBody), int64(e.IntegratedTime), hex.EncodeToString(e.LogID.KeyID), int64(e.LogIndex))
	if err := verifySig(key, set, e.InclusionPromise.SignedEntryTimestamp); err != nil {
		return when, fmt.Errorf("the signed entry timestamp: %w", err)
	}
	if p := e.InclusionProof; p != nil {
		leafHash := sha256.Sum256(append([]byte{0}, e.CanonicalizedBody...))
		root, err := rootFromProof(uint64(p.LogIndex), uint64(p.TreeSize), leafHash[:], p.Hashes) //nolint:gosec // i64 is never negative
		if err != nil {
			return when, fmt.Errorf("the inclusion proof: %w", err)
		}
		if !bytes.Equal(root, p.RootHash) {
			return when, errors.New("the inclusion proof does not lead to its root hash")
		}
		if err := checkCheckpoint(p.Checkpoint.Envelope, key, e.LogID.KeyID, uint64(p.TreeSize), p.RootHash); err != nil { //nolint:gosec // i64 is never negative
			return when, fmt.Errorf("the checkpoint: %w", err)
		}
	}
	return when, nil
}

// checkBody checks that the log entry is of this signature, this
// certificate and this payload.
func checkBody(e tlogEntry, leaf *x509.Certificate, payload, sig []byte) error {
	var body struct {
		APIVersion string          `json:"apiVersion"`
		Kind       string          `json:"kind"`
		Spec       json.RawMessage `json:"spec"`
	}
	if err := json.Unmarshal(e.CanonicalizedBody, &body); err != nil {
		return fmt.Errorf("its body: %w", err)
	}
	if body.Kind != e.KindVersion.Kind || body.APIVersion != e.KindVersion.Version {
		return errors.New("its body is of another kind than the entry says")
	}
	if body.Kind != "dsse" || body.APIVersion != "0.0.1" {
		return fmt.Errorf("it is of the kind %s %s; only dsse 0.0.1 is supported", body.Kind, body.APIVersion)
	}
	var spec struct {
		PayloadHash struct {
			Algorithm string `json:"algorithm"`
			Value     string `json:"value"`
		} `json:"payloadHash"`
		Signatures []struct {
			Signature string `json:"signature"`
			Verifier  string `json:"verifier"`
		} `json:"signatures"`
	}
	if err := json.Unmarshal(body.Spec, &spec); err != nil {
		return fmt.Errorf("its body: %w", err)
	}
	ph := sha256.Sum256(payload)
	if spec.PayloadHash.Algorithm != "sha256" || spec.PayloadHash.Value != hex.EncodeToString(ph[:]) {
		return errors.New("it is of another payload")
	}
	if len(spec.Signatures) != 1 || spec.Signatures[0].Signature != base64.StdEncoding.EncodeToString(sig) {
		return errors.New("it is of another signature")
	}
	pemBytes, err := base64.StdEncoding.DecodeString(spec.Signatures[0].Verifier)
	if err != nil {
		return errors.New("its verifier is not base64")
	}
	blk, rest := pem.Decode(pemBytes)
	if blk == nil || blk.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 || !bytes.Equal(blk.Bytes, leaf.Raw) {
		return errors.New("it is of another certificate")
	}
	return nil
}

// rootFromProof computes the root of a tree of size from the leaf hash
// at index and its inclusion proof (RFC 9162, section 2.1.3.2).
func rootFromProof(index, size uint64, leafHash []byte, proof [][]byte) ([]byte, error) {
	if index >= size {
		return nil, errors.New("the index is not in the tree")
	}
	fn, sn := index, size-1
	r := leafHash
	for _, p := range proof {
		if len(p) != sha256.Size {
			return nil, errors.New("a hash of the wrong size")
		}
		if sn == 0 {
			return nil, errors.New("the proof is too long")
		}
		if fn&1 == 1 || fn == sn {
			r = nodeHash(p, r)
			for fn&1 == 0 && fn != 0 {
				fn >>= 1
				sn >>= 1
			}
		} else {
			r = nodeHash(r, p)
		}
		fn >>= 1
		sn >>= 1
	}
	if sn != 0 {
		return nil, errors.New("the proof is too short")
	}
	return r, nil
}

func nodeHash(l, r []byte) []byte {
	h := sha256.New()
	h.Write([]byte{1})
	h.Write(l)
	h.Write(r)
	return h.Sum(nil)
}

// checkCheckpoint checks a signed note of the log: its size and root
// hash, and a signature of the log's key.
func checkCheckpoint(env string, key crypto.PublicKey, keyID []byte, size uint64, root []byte) error {
	text, sigs, ok := strings.Cut(env, "\n\n")
	if !ok || text == "" {
		return errors.New("it is not a signed note")
	}
	text += "\n"
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(lines) < 3 {
		return errors.New("it has no size and root hash")
	}
	if n, err := strconv.ParseUint(lines[1], 10, 64); err != nil || n != size {
		return errors.New("its size is not the size of the proof")
	}
	if r, err := base64.StdEncoding.DecodeString(lines[2]); err != nil || !bytes.Equal(r, root) {
		return errors.New("its root hash is not the one of the proof")
	}
	if len(keyID) < 4 {
		return errors.New("the log has no key ID")
	}
	for _, l := range strings.Split(sigs, "\n") {
		f := strings.Fields(l)
		if len(f) != 3 || f[0] != "—" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(f[2])
		if err != nil || len(raw) < 5 || !bytes.Equal(raw[:4], keyID[:4]) {
			continue
		}
		if verifySig(key, []byte(text), raw[4:]) == nil {
			return nil
		}
	}
	return errors.New("no signature of the log's key")
}

// checkChain checks that the certificate chains to a certificate
// authority of the trusted root at the time when, and may sign code.
func checkChain(leaf *x509.Certificate, roots []TrustedRoot, when time.Time) error {
	tried := false
	for _, r := range roots {
		for _, ca := range r.CertificateAuthorities {
			if !ca.ValidFor.covers(when) || len(ca.CertChain.Certificates) == 0 {
				continue
			}
			pool, inter := x509.NewCertPool(), x509.NewCertPool()
			n := len(ca.CertChain.Certificates)
			ok := true
			for i, cb := range ca.CertChain.Certificates {
				c, err := x509.ParseCertificate(cb.RawBytes)
				if err != nil {
					ok = false
					break
				}
				if i == n-1 {
					pool.AddCert(c)
				} else {
					inter.AddCert(c)
				}
			}
			if !ok {
				continue
			}
			tried = true
			if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: inter, CurrentTime: when,
				KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning}}); err == nil {
				return nil
			}
		}
	}
	if !tried {
		return errors.New("the trusted root has no certificate authority that was valid at the time of the log entry")
	}
	return errors.New("the signing certificate does not chain to a certificate authority of the trusted root at the time of the log entry, or may not sign code")
}

// The Fulcio extensions (https://github.com/sigstore/fulcio, docs/oid-info.md).
var (
	oidIssuerV1   = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 1}
	oidIssuer     = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 8}
	oidSigner     = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 9}
	oidRunner     = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 11}
	oidSourceRepo = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 12}
	oidSourceRef  = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 14}
	oidSourceID   = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 15}
)

// certClaims reads the identity and the Fulcio extensions of the
// certificate.
func certClaims(c *x509.Certificate) (verify.Claims, error) {
	var out verify.Claims
	switch {
	case len(c.URIs) == 1 && len(c.EmailAddresses) == 0 && len(c.DNSNames) == 0 && len(c.IPAddresses) == 0:
		out.Identity = c.URIs[0].String()
	case len(c.URIs) == 0 && len(c.EmailAddresses) == 1 && len(c.DNSNames) == 0 && len(c.IPAddresses) == 0:
		out.Identity = c.EmailAddresses[0]
	default:
		return out, errors.New("the signing certificate has not exactly one identity")
	}
	var issuerV1 string
	for _, e := range c.Extensions {
		var dst *string
		switch {
		case e.Id.Equal(oidIssuerV1):
			issuerV1 = string(e.Value)
			continue
		case e.Id.Equal(oidIssuer):
			dst = &out.Issuer
		case e.Id.Equal(oidSigner):
			dst = &out.Workflow
		case e.Id.Equal(oidRunner):
			dst = &out.Runner
		case e.Id.Equal(oidSourceRepo):
			dst = &out.Repository
		case e.Id.Equal(oidSourceRef):
			dst = &out.Ref
		case e.Id.Equal(oidSourceID):
			dst = &out.RepositoryID
		default:
			continue
		}
		var s string
		if rest, err := asn1.UnmarshalWithParams(e.Value, &s, "utf8"); err != nil || len(rest) != 0 {
			return out, fmt.Errorf("the certificate extension %s is not a UTF-8 string", e.Id)
		}
		*dst = s
	}
	if out.Issuer == "" {
		out.Issuer = issuerV1
	}
	if out.Issuer == "" {
		return out, errors.New("the signing certificate names no OIDC issuer")
	}
	out.Repository = strings.TrimPrefix(out.Repository, "https://github.com/")
	return out, nil
}
