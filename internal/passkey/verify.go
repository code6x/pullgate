package passkey

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
)

// The algorithms of a passkey. Only these two: both can be checked with
// the standard library.
const (
	AlgES256   = "ES256"
	AlgEd25519 = "Ed25519"
)

// The flags of the authenticator data (WebAuthn, section 6.1).
const (
	flagUP = 0x01 // user present
	flagUV = 0x04 // user verified (a PIN or a biometric)
	flagBE = 0x08 // backup eligible: a synced passkey
	flagAT = 0x40 // attested credential data follows
)

// MaxEvidence is the largest evidence of a decision, as JSON. The whole
// inbox file is at most 4 KiB.
const MaxEvidence = 3072

// maxCredentialID is the longest credential ID (WebAuthn: 1023 bytes).
const maxCredentialID = 1023

// Evidence is the proof of a signed decision: a WebAuthn assertion, each
// part base64url without padding. It goes from the signing page to the
// channel and into the inbox; the channel cannot make one.
type Evidence struct {
	CredentialID      string `json:"credential_id"`
	ClientDataJSON    string `json:"client_data_json"`
	AuthenticatorData string `json:"authenticator_data"`
	Signature         string `json:"signature"`
}

// assertion is Evidence, decoded.
type assertion struct {
	credID, clientData, authData, sig []byte
}

// b64 decodes base64url, with or without padding.
func b64(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

// B64 encodes base64url without padding.
func B64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// ParseEvidence reads evidence strictly: one JSON object with the four
// fields, each base64url, nothing else.
func ParseEvidence(raw []byte) (Evidence, error) {
	var e Evidence
	if len(raw) == 0 || len(raw) > MaxEvidence {
		return e, errors.New("the evidence is empty or too large")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil {
		return Evidence{}, fmt.Errorf("the evidence is not valid: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Evidence{}, errors.New("the evidence has data after the object")
	}
	if _, err := e.decode(); err != nil {
		return Evidence{}, err
	}
	return e, nil
}

func (e Evidence) decode() (assertion, error) {
	var a assertion
	for _, f := range []struct {
		name string
		s    string
		out  *[]byte
	}{
		{"credential_id", e.CredentialID, &a.credID},
		{"client_data_json", e.ClientDataJSON, &a.clientData},
		{"authenticator_data", e.AuthenticatorData, &a.authData},
		{"signature", e.Signature, &a.sig},
	} {
		b, err := b64(f.s)
		if err != nil || len(b) == 0 {
			return assertion{}, fmt.Errorf("the evidence: %s is not base64url", f.name)
		}
		*f.out = b
	}
	if len(a.credID) > maxCredentialID {
		return assertion{}, errors.New("the evidence: credential_id is too long")
	}
	return a, nil
}

// Credential is one passkey of an approver, enrolled on the host.
type Credential struct {
	ID  []byte
	Alg string
	Key crypto.PublicKey // *ecdsa.PublicKey (P-256) or ed25519.PublicKey
	// SignCount is the count of a registration; root stores it, so the
	// first signature must be higher.
	SignCount uint32
}

// ParseCredential reads a passkey of listener.toml: the credential ID as
// base64url, the algorithm, and the public key as base64 (standard) of
// its PKIX DER form.
func ParseCredential(id, alg, publicKey string) (Credential, error) {
	cid, err := b64(id)
	if err != nil || len(cid) == 0 || len(cid) > maxCredentialID {
		return Credential{}, errors.New("credential_id is not base64url")
	}
	der, err := base64.StdEncoding.DecodeString(publicKey)
	if err != nil {
		return Credential{}, errors.New("public_key is not base64")
	}
	k, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return Credential{}, fmt.Errorf("public_key is not a public key: %w", err)
	}
	c := Credential{ID: cid, Alg: alg, Key: k}
	if err := c.check(); err != nil {
		return Credential{}, err
	}
	return c, nil
}

func (c Credential) check() error {
	switch k := c.Key.(type) {
	case *ecdsa.PublicKey:
		if c.Alg != AlgES256 || k.Curve != elliptic.P256() {
			return errors.New("alg: an ECDSA key must be P-256 with alg = \"ES256\"")
		}
	case ed25519.PublicKey:
		if c.Alg != AlgEd25519 {
			return errors.New("alg: an Ed25519 key needs alg = \"Ed25519\"")
		}
	default:
		return errors.New("public_key: only ES256 (P-256) and Ed25519 keys")
	}
	return nil
}

// PublicKeyText is the public key as listener.toml holds it.
func (c Credential) PublicKeyText() (string, error) {
	der, err := x509.MarshalPKIXPublicKey(c.Key)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(der), nil
}

// Fingerprint is "SHA256:" and the base64 of the SHA-256 of the key's
// PKIX DER form, as ssh prints a key.
func (c Credential) Fingerprint() string {
	der, err := x509.MarshalPKIXPublicKey(c.Key)
	if err != nil {
		return "?"
	}
	s := sha256.Sum256(der)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(s[:])
}

// Relying is the relying party of the host: the origin of the signing
// page and its relying party ID ([signing] of listener.toml).
type Relying struct {
	RPID         string
	Origin       string
	RefuseSynced bool
}

// Check checks the relying party: an https origin whose host is the
// relying party ID or a name under it.
func (r Relying) Check() error {
	u, err := url.Parse(r.Origin)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return errors.New("origin must be https://NAME, with no path")
	}
	h := u.Hostname()
	if r.RPID == "" || strings.ContainsAny(r.RPID, "/: ") || (h != r.RPID && !strings.HasSuffix(h, "."+r.RPID)) {
		return errors.New("rp_id must be the host of origin, or a domain it is under")
	}
	return nil
}

// Result is what a good assertion says.
type Result struct {
	CredentialID []byte
	SignCount    uint32
}

// clientData is the part of clientDataJSON that root checks. Other
// fields (such as topOrigin) are left out.
type clientData struct {
	Type        string          `json:"type"`
	Challenge   string          `json:"challenge"`
	Origin      string          `json:"origin"`
	CrossOrigin json.RawMessage `json:"crossOrigin"`
}

// crossOrigin is true unless the field is absent or exactly false.
func (c clientData) crossOrigin() bool {
	return c.CrossOrigin != nil && string(c.CrossOrigin) != "false"
}

// Verify checks an assertion, in the order of DESIGN.md section 30
// ("Root's checks of a signature"), and stops at the first failure:
// type, challenge, origin, crossOrigin, rpIdHash, UP and UV, the
// credential, the signature. The sign count is checked by the caller
// under the lock of the counts (Counts.Use).
func (r Relying) Verify(e Evidence, challenge []byte, creds []Credential) (Result, error) {
	a, err := e.decode()
	if err != nil {
		return Result{}, err
	}
	var cd clientData
	if err := json.Unmarshal(a.clientData, &cd); err != nil {
		return Result{}, errors.New("clientDataJSON is not JSON")
	}
	if cd.Type != "webauthn.get" {
		return Result{}, errors.New("clientDataJSON.type is not webauthn.get")
	}
	got, err := b64(cd.Challenge)
	if err != nil || subtle.ConstantTimeCompare(got, challenge) != 1 {
		return Result{}, errors.New("the challenge is not the one of root's record and this action")
	}
	if cd.Origin != r.Origin {
		return Result{}, errors.New("the origin is not the configured origin")
	}
	if cd.crossOrigin() {
		return Result{}, errors.New("crossOrigin is true")
	}
	if len(a.authData) < 37 {
		return Result{}, errors.New("the authenticator data is too short")
	}
	rp := sha256.Sum256([]byte(r.RPID))
	if subtle.ConstantTimeCompare(a.authData[:32], rp[:]) != 1 {
		return Result{}, errors.New("rpIdHash is not the SHA-256 of the relying party ID")
	}
	flags := a.authData[32]
	if flags&flagUP == 0 {
		return Result{}, errors.New("the flag UP (user present) is not set")
	}
	if flags&flagUV == 0 {
		return Result{}, errors.New("the flag UV (user verified) is not set")
	}
	var cred *Credential
	for i := range creds {
		if subtle.ConstantTimeCompare(creds[i].ID, a.credID) == 1 {
			cred = &creds[i]
			break
		}
	}
	if cred == nil {
		return Result{}, errors.New("the credential is not a passkey of this approver")
	}
	if r.RefuseSynced && flags&flagBE != 0 {
		return Result{}, errors.New("the passkey is a synced one (flag BE), and refuse_synced_passkeys is set")
	}
	cdh := sha256.Sum256(a.clientData)
	signed := append(append([]byte{}, a.authData...), cdh[:]...)
	if !verifySig(*cred, signed, a.sig) {
		return Result{}, errors.New("the signature is not good")
	}
	return Result{CredentialID: cred.ID, SignCount: binary.BigEndian.Uint32(a.authData[33:37])}, nil
}

func verifySig(c Credential, msg, sig []byte) bool {
	switch k := c.Key.(type) {
	case *ecdsa.PublicKey:
		if c.Alg != AlgES256 {
			return false
		}
		d := sha256.Sum256(msg)
		return ecdsa.VerifyASN1(k, d[:], sig)
	case ed25519.PublicKey:
		return c.Alg == AlgEd25519 && len(sig) == ed25519.SignatureSize && ed25519.Verify(k, msg, sig)
	}
	return false
}

// B64Decode decodes base64url, with or without padding.
func B64Decode(s string) ([]byte, error) { return b64(s) }
