// Package passkeytest is a made-up authenticator for tests: it makes
// passkeys, registrations and assertions as a browser and a security key
// would, so the tests of root's checks need no real key.
package passkeytest

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/code6x/pullgate/internal/passkey"
)

// Flags of the authenticator data.
const (
	UP = 0x01
	UV = 0x04
	BE = 0x08
	AT = 0x40
)

// Key is one made-up passkey.
type Key struct {
	ID  []byte
	Alg string
	// RegCount is the sign count of the registration.
	RegCount uint32
	ec       *ecdsa.PrivateKey
	ed       ed25519.PrivateKey
}

// NewKey makes a passkey of the algorithm (passkey.AlgES256 or
// passkey.AlgEd25519).
func NewKey(t testing.TB, alg string) *Key {
	t.Helper()
	k := &Key{ID: make([]byte, 16), Alg: alg}
	if _, err := rand.Read(k.ID); err != nil {
		t.Fatal(err)
	}
	var err error
	switch alg {
	case passkey.AlgES256:
		k.ec, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	case passkey.AlgEd25519:
		_, k.ed, err = ed25519.GenerateKey(rand.Reader)
	default:
		t.Fatalf("alg %s", alg)
	}
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// Credential is the passkey as root enrolls it.
func (k *Key) Credential() passkey.Credential {
	if k.ec != nil {
		return passkey.Credential{ID: k.ID, Alg: k.Alg, Key: &k.ec.PublicKey}
	}
	return passkey.Credential{ID: k.ID, Alg: k.Alg, Key: k.ed.Public()}
}

// Assertion is what a browser gives for a signature; each field can be
// changed by a test before Evidence.
type Assertion struct {
	Type        string
	Challenge   []byte
	Origin      string
	CrossOrigin *bool
	RPID        string
	Flags       byte
	Count       uint32
	CredID      []byte
}

// Sign makes the evidence of an assertion, signed with k.
func (k *Key) Sign(t testing.TB, a Assertion) passkey.Evidence {
	t.Helper()
	return k.SignRaw(t, a, "")
}

// SignRaw is Sign with extra JSON put at the end of clientDataJSON
// (such as `,"crossOrigin":null`).
func (k *Key) SignRaw(t testing.TB, a Assertion, extra string) passkey.Evidence {
	t.Helper()
	cd := map[string]any{"type": a.Type, "challenge": passkey.B64(a.Challenge), "origin": a.Origin}
	if a.CrossOrigin != nil {
		cd["crossOrigin"] = *a.CrossOrigin
	}
	cdj, err := json.Marshal(cd)
	if err != nil {
		t.Fatal(err)
	}
	if extra != "" {
		cdj = append(cdj[:len(cdj)-1], []byte(extra+"}")...)
	}
	rp := sha256.Sum256([]byte(a.RPID))
	ad := append(rp[:], a.Flags, 0, 0, 0, 0)
	binary.BigEndian.PutUint32(ad[33:], a.Count)
	h := sha256.Sum256(cdj)
	msg := append(append([]byte{}, ad...), h[:]...)
	var sig []byte
	if k.ec != nil {
		d := sha256.Sum256(msg)
		sig, err = ecdsa.SignASN1(rand.Reader, k.ec, d[:])
		if err != nil {
			t.Fatal(err)
		}
	} else {
		sig = ed25519.Sign(k.ed, msg)
	}
	id := a.CredID
	if id == nil {
		id = k.ID
	}
	return passkey.Evidence{CredentialID: passkey.B64(id), ClientDataJSON: passkey.B64(cdj), AuthenticatorData: passkey.B64(ad), Signature: passkey.B64(sig)}
}

// Good is an assertion that root accepts for the challenge.
func Good(r passkey.Relying, challenge []byte, count uint32) Assertion {
	return Assertion{Type: "webauthn.get", Challenge: challenge, Origin: r.Origin, RPID: r.RPID, Flags: UP | UV, Count: count}
}

// Register makes the text that the signing page shows after it made the
// passkey k for the request, with the flags and the origin given.
func (k *Key) Register(t testing.TB, req passkey.RegistrationRequest, origin string, flags byte) string {
	t.Helper()
	cdj, err := json.Marshal(map[string]any{"type": "webauthn.create", "challenge": req.Challenge, "origin": origin})
	if err != nil {
		t.Fatal(err)
	}
	rp := sha256.Sum256([]byte(req.RPID))
	ad := binary.BigEndian.AppendUint32(append(rp[:], flags), k.RegCount)
	ad = append(ad, make([]byte, 16)...)                      // aaguid
	ad = binary.BigEndian.AppendUint16(ad, uint16(len(k.ID))) //nolint:gosec // a test ID is 16 bytes
	ad = append(ad, k.ID...)
	ad = append(ad, k.cose()...)
	ao := cborMap([][2][]byte{
		{cborText("fmt"), cborText("none")},
		{cborText("attStmt"), {0xa0}},
		{cborText("authData"), cborBytes(ad)},
	})
	reg, err := json.Marshal(passkey.Registration{ClientDataJSON: passkey.B64(cdj), AttestationObject: passkey.B64(ao)})
	if err != nil {
		t.Fatal(err)
	}
	return passkey.RegistrationPrefix + base64.RawURLEncoding.EncodeToString(reg)
}

func (k *Key) cose() []byte {
	if k.ec != nil {
		x := k.ec.PublicKey.X.FillBytes(make([]byte, 32)) //nolint:staticcheck // the test makes a COSE key from the point
		y := k.ec.PublicKey.Y.FillBytes(make([]byte, 32)) //nolint:staticcheck // as above
		return cborMap([][2][]byte{
			{{0x01}, {0x02}},       // kty: EC2
			{{0x03}, {0x26}},       // alg: -7
			{{0x20}, {0x01}},       // crv: P-256
			{{0x21}, cborBytes(x)}, // x
			{{0x22}, cborBytes(y)}, // y
		})
	}
	pub := k.ed.Public().(ed25519.PublicKey)
	return cborMap([][2][]byte{
		{{0x01}, {0x01}},         // kty: OKP
		{{0x03}, {0x27}},         // alg: -8
		{{0x20}, {0x06}},         // crv: Ed25519
		{{0x21}, cborBytes(pub)}, // x
	})
}

func cborHead(major byte, n int) []byte {
	switch {
	case n < 24:
		return []byte{major<<5 | byte(n)} //nolint:gosec // n < 24
	case n < 256:
		return []byte{major<<5 | 24, byte(n)}
	default:
		return binary.BigEndian.AppendUint16([]byte{major<<5 | 25}, uint16(n)) //nolint:gosec // test data is small
	}
}

func cborText(s string) []byte  { return append(cborHead(3, len(s)), s...) }
func cborBytes(b []byte) []byte { return append(cborHead(2, len(b)), b...) }
func cborMap(kv [][2][]byte) []byte {
	out := cborHead(5, len(kv))
	for _, p := range kv {
		out = append(append(out, p[0]...), p[1]...)
	}
	return out
}
