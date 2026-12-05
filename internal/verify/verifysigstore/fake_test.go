package verifysigstore

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/verify"
)

// signer is a made-up Sigstore: a certificate authority and a
// transparency log, with their own keys. Only the trusted root of the
// test trusts them.
type signer struct {
	caKey, logKey *ecdsa.PrivateKey
	ca            *x509.Certificate
	logID         []byte
	when          time.Time // the time of the log entries
}

func newSigner(t *testing.T) *signer {
	t.Helper()
	s := &signer{when: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)}
	var err error
	if s.caKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		t.Fatal(err)
	}
	if s.logKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "made-up sigstore"},
		NotBefore: s.when.AddDate(-1, 0, 0), NotAfter: s.when.AddDate(1, 0, 0),
		KeyUsage: x509.KeyUsageCertSign, IsCA: true, BasicConstraintsValid: true,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &s.caKey.PublicKey, s.caKey)
	if err != nil {
		t.Fatal(err)
	}
	if s.ca, err = x509.ParseCertificate(der); err != nil {
		t.Fatal(err)
	}
	pub, _ := x509.MarshalPKIXPublicKey(&s.logKey.PublicKey)
	id := sha256.Sum256(pub)
	s.logID = id[:]
	return s
}

// root is the trusted root of the made-up Sigstore, as JSON.
func (s *signer) root() []byte {
	pub, _ := x509.MarshalPKIXPublicKey(&s.logKey.PublicKey)
	start := s.when.AddDate(-1, 0, 0).Format(time.RFC3339)
	r := map[string]any{
		"mediaType": "application/vnd.dev.sigstore.trustedroot+json;version=0.1",
		"tlogs": []any{map[string]any{"baseUrl": "https://log.example.com", "hashAlgorithm": "SHA2_256",
			"publicKey": map[string]any{"rawBytes": pub, "keyDetails": "PKIX_ECDSA_P256_SHA_256", "validFor": map[string]any{"start": start}},
			"logId":     map[string]any{"keyId": s.logID}}},
		"certificateAuthorities": []any{map[string]any{"uri": "https://ca.example.com",
			"certChain": map[string]any{"certificates": []any{map[string]any{"rawBytes": s.ca.Raw}}},
			"validFor":  map[string]any{"start": start}}},
	}
	b, _ := json.Marshal(r)
	return b
}

// writeRoot writes the trusted root into a private folder and returns
// its path.
func (s *signer) writeRoot(t *testing.T) string {
	t.Helper()
	dir := privateDir(t)
	p := filepath.Join(dir, "trusted-root.json")
	if err := os.WriteFile(p, s.root(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func privateDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	for _, p := range []string{filepath.Dir(d), d} {
		if err := os.Chmod(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func utf8Ext(oid asn1.ObjectIdentifier, v string) pkix.Extension {
	b, _ := asn1.MarshalWithParams(v, "utf8")
	return pkix.Extension{Id: oid, Value: b}
}

// parts are the pieces of a bundle, which a test may change before the
// bundle is written.
type parts struct {
	certNotBefore time.Time
	payload       []byte
	sig           []byte
	body          []byte
	set           []byte
	ca            *signer // the CA that signs the certificate; default s
	setPayload    []byte  // what the log signs
	usage         []x509.ExtKeyUsage
	logIndex      int64
}

// bundle makes a bundle that signs a statement of c: c.SubjectName with
// c.SubjectSHA256, the type c.PredicateType, and a certificate with the
// identity, the issuer and the GitHub claims of c. change, when set,
// changes the parts before they are signed in turn.
func (s *signer) bundle(t *testing.T, c verify.Claims, change func(p *parts, stage string)) []byte {
	t.Helper()
	if change == nil {
		change = func(*parts, string) {}
	}
	p := &parts{certNotBefore: s.when.Add(-time.Minute), ca: s, logIndex: 4242, usage: []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning}}
	change(p, "cert")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), NotBefore: p.certNotBefore, NotAfter: p.certNotBefore.Add(10 * time.Minute),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: p.usage,
	}
	if c.Identity != "" {
		u, err := url.Parse(c.Identity)
		if err != nil {
			t.Fatal(err)
		}
		tmpl.URIs = []*url.URL{u}
	}
	for _, e := range []struct {
		oid asn1.ObjectIdentifier
		v   string
	}{{oidIssuer, c.Issuer}, {oidSigner, c.Workflow}, {oidRunner, c.Runner}, {oidSourceRef, c.Ref}, {oidSourceID, c.RepositoryID}} {
		if e.v != "" {
			tmpl.ExtraExtensions = append(tmpl.ExtraExtensions, utf8Ext(e.oid, e.v))
		}
	}
	if c.Repository != "" {
		tmpl.ExtraExtensions = append(tmpl.ExtraExtensions, utf8Ext(oidSourceRepo, "https://github.com/"+c.Repository))
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.ca.ca, &key.PublicKey, p.ca.caKey)
	if err != nil {
		t.Fatal(err)
	}
	st := map[string]any{"_type": "https://in-toto.io/Statement/v1", "predicateType": c.PredicateType, "predicate": map[string]any{},
		"subject": []any{map[string]any{"name": c.SubjectName, "digest": map[string]string{"sha256": c.SubjectSHA256}}}}
	p.payload, _ = json.Marshal(st)
	change(p, "payload")
	h := sha256.Sum256(pae("application/vnd.in-toto+json", p.payload))
	if p.sig, err = ecdsa.SignASN1(rand.Reader, key, h[:]); err != nil {
		t.Fatal(err)
	}
	change(p, "sig")
	ph := sha256.Sum256(p.payload)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	body := map[string]any{"apiVersion": "0.0.1", "kind": "dsse", "spec": map[string]any{
		"payloadHash": map[string]any{"algorithm": "sha256", "value": hex.EncodeToString(ph[:])},
		"signatures":  []any{map[string]any{"signature": base64.StdEncoding.EncodeToString(p.sig), "verifier": base64.StdEncoding.EncodeToString(certPEM)}},
	}}
	p.body, _ = json.Marshal(body)
	change(p, "body")
	p.setPayload = fmt.Appendf(nil, `{"body":%q,"integratedTime":%d,"logID":%q,"logIndex":%d}`,
		base64.StdEncoding.EncodeToString(p.body), s.when.Unix(), hex.EncodeToString(s.logID), p.logIndex)
	sh := sha256.Sum256(p.setPayload)
	if p.set, err = ecdsa.SignASN1(rand.Reader, s.logKey, sh[:]); err != nil {
		t.Fatal(err)
	}
	change(p, "set")
	entry := map[string]any{
		"logIndex": fmt.Sprint(p.logIndex), "logId": map[string]any{"keyId": s.logID},
		"kindVersion": map[string]any{"kind": "dsse", "version": "0.0.1"}, "integratedTime": fmt.Sprint(s.when.Unix()),
		"inclusionPromise": map[string]any{"signedEntryTimestamp": p.set}, "canonicalizedBody": p.body,
	}
	b := map[string]any{
		"mediaType":            "application/vnd.dev.sigstore.bundle.v0.3+json",
		"verificationMaterial": map[string]any{"certificate": map[string]any{"rawBytes": der}, "tlogEntries": []any{entry}},
		"dsseEnvelope": map[string]any{"payload": p.payload, "payloadType": "application/vnd.in-toto+json",
			"signatures": []any{map[string]any{"sig": p.sig}}},
	}
	out, _ := json.Marshal(b)
	return out
}

// write writes a bundle into dir and returns its path.
func write(t *testing.T, dir string, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, "bundle.sigstore.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}
