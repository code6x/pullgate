package passkey

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// RegistrationRequest is what `pullgate approver add` puts in the link to
// the signing page (after #reg=): a fresh challenge and who the passkey
// is for.
type RegistrationRequest struct {
	Challenge string `json:"challenge"`
	RPID      string `json:"rp_id"`
	User      string `json:"user"`
	UserID    string `json:"user_id"`
}

// NewRegistration makes a request with a fresh challenge of 32 bytes,
// and a fresh random user handle: a discoverable passkey of the same
// relying party and user handle would replace an older one, so each
// enrollment (on each host) gets its own.
func NewRegistration(rpID, user, channel, host string) (RegistrationRequest, []byte, error) {
	c := make([]byte, 32)
	if _, err := rand.Read(c); err != nil {
		return RegistrationRequest{}, nil, err
	}
	uid := make([]byte, 16)
	if _, err := rand.Read(uid); err != nil {
		return RegistrationRequest{}, nil, err
	}
	name := user + " (" + channel + ")"
	if host != "" {
		name += " on " + host
	}
	return RegistrationRequest{Challenge: B64(c), RPID: rpID, User: name, UserID: B64(uid)}, c, nil
}

// Registration is the result that the signing page shows after it made
// a passkey, as the owner pastes it: base64url of JSON.
type Registration struct {
	ClientDataJSON    string `json:"client_data_json"`
	AttestationObject string `json:"attestation_object"`
}

// RegistrationPrefix starts the text that the page shows, so a paste of
// something else is refused at once.
const RegistrationPrefix = "pullgate-passkey-v1:"

// ParseRegistration reads the pasted text.
func ParseRegistration(text string) (Registration, error) {
	text = strings.TrimSpace(text)
	rest, ok := strings.CutPrefix(text, RegistrationPrefix)
	if !ok {
		return Registration{}, fmt.Errorf("the text does not start with %s. Fix: paste the whole text that the page shows", RegistrationPrefix)
	}
	b, err := b64(rest)
	if err != nil || len(b) > 16<<10 {
		return Registration{}, errors.New("the text is not base64url, or too long. Fix: paste the whole text that the page shows")
	}
	var r Registration
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return Registration{}, fmt.Errorf("the text is not a registration: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Registration{}, errors.New("there is something after the registration. Fix: paste only the text that the page shows")
	}
	return r, nil
}

// VerifyRegistration checks a registration: type webauthn.create, the
// challenge, the origin, crossOrigin, rpIdHash, UP, UV, and a key of
// ES256 or Ed25519. The attestation statement is not checked (attestation
// "none" is fine): the key is bound by this ceremony on the host, not by
// its maker.
func (r Relying) VerifyRegistration(reg Registration, challenge []byte) (Credential, error) {
	cdj, err := b64(reg.ClientDataJSON)
	if err != nil {
		return Credential{}, errors.New("client_data_json is not base64url")
	}
	var cd clientData
	if err := json.Unmarshal(cdj, &cd); err != nil {
		return Credential{}, errors.New("clientDataJSON is not JSON")
	}
	if cd.Type != "webauthn.create" {
		return Credential{}, errors.New("clientDataJSON.type is not webauthn.create")
	}
	got, err := b64(cd.Challenge)
	if err != nil || subtle.ConstantTimeCompare(got, challenge) != 1 {
		return Credential{}, errors.New("the challenge is not the one of this command. Fix: use the link that this command printed")
	}
	if cd.Origin != r.Origin {
		return Credential{}, fmt.Errorf("the origin %q is not the configured origin %q", cd.Origin, r.Origin)
	}
	if cd.crossOrigin() {
		return Credential{}, errors.New("crossOrigin is true")
	}
	ao, err := b64(reg.AttestationObject)
	if err != nil {
		return Credential{}, errors.New("attestation_object is not base64url")
	}
	v, rest, err := cborDecode(ao, 0)
	if err != nil || len(rest) != 0 {
		return Credential{}, errors.New("attestation_object is not CBOR")
	}
	m, ok := v.(map[any]any)
	if !ok {
		return Credential{}, errors.New("attestation_object is not a map")
	}
	ad, ok := m["authData"].([]byte)
	if !ok || len(ad) < 37+16+2 {
		return Credential{}, errors.New("attestation_object has no authData")
	}
	rp := sha256.Sum256([]byte(r.RPID))
	if subtle.ConstantTimeCompare(ad[:32], rp[:]) != 1 {
		return Credential{}, errors.New("rpIdHash is not the SHA-256 of the relying party ID")
	}
	flags := ad[32]
	switch {
	case flags&flagUP == 0:
		return Credential{}, errors.New("the flag UP (user present) is not set")
	case flags&flagUV == 0:
		return Credential{}, errors.New("the flag UV (user verified) is not set. Fix: use a passkey with a PIN or a biometric")
	case flags&flagAT == 0:
		return Credential{}, errors.New("the authenticator data has no credential")
	case r.RefuseSynced && flags&flagBE != 0:
		return Credential{}, errors.New("the passkey is a synced one (flag BE), and refuse_synced_passkeys is set. Fix: use a security key")
	}
	p := ad[37+16:]
	n := int(binary.BigEndian.Uint16(p))
	p = p[2:]
	if n == 0 || n > maxCredentialID || len(p) < n {
		return Credential{}, errors.New("the credential ID is not valid")
	}
	id := append([]byte{}, p[:n]...)
	kv, _, err := cborDecode(p[n:], 0)
	if err != nil {
		return Credential{}, errors.New("the public key is not CBOR")
	}
	km, ok := kv.(map[any]any)
	if !ok {
		return Credential{}, errors.New("the public key is not a COSE key")
	}
	c, err := coseKey(km)
	if err != nil {
		return Credential{}, err
	}
	c.ID = id
	c.SignCount = binary.BigEndian.Uint32(ad[33:37])
	return c, nil
}

// coseKey reads a COSE key of ES256 (kty 2, alg -7, crv 1) or Ed25519
// (kty 1, alg -8, crv 6).
func coseKey(m map[any]any) (Credential, error) {
	kty, alg, crv := m[int64(1)], m[int64(3)], m[int64(-1)]
	x, _ := m[int64(-2)].([]byte)
	switch {
	case kty == int64(2) && alg == int64(-7) && crv == int64(1):
		y, _ := m[int64(-3)].([]byte)
		if len(x) != 32 || len(y) != 32 {
			return Credential{}, errors.New("the ES256 key is not valid")
		}
		raw := append(append([]byte{4}, x...), y...)
		// ecdh checks that the point is on the curve.
		if _, err := ecdh.P256().NewPublicKey(raw); err != nil {
			return Credential{}, errors.New("the ES256 key is not on the curve")
		}
		k, err := ecdsaFromRaw(raw)
		if err != nil {
			return Credential{}, err
		}
		return Credential{Alg: AlgES256, Key: k}, nil
	case kty == int64(1) && alg == int64(-8) && crv == int64(6):
		if len(x) != ed25519.PublicKeySize {
			return Credential{}, errors.New("the Ed25519 key is not valid")
		}
		return Credential{Alg: AlgEd25519, Key: ed25519.PublicKey(append([]byte{}, x...))}, nil
	}
	return Credential{}, errors.New("the passkey is not ES256 or Ed25519. Fix: use a passkey of one of these algorithms")
}

// ecdsaFromRaw makes an ECDSA P-256 key from an uncompressed point, by
// its PKIX form (the standard library has no other way that is not
// deprecated).
func ecdsaFromRaw(raw []byte) (*ecdsa.PublicKey, error) {
	// SubjectPublicKeyInfo of id-ecPublicKey with prime256v1.
	prefix := []byte{0x30, 0x59, 0x30, 0x13, 0x06, 0x07, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x02, 0x01, 0x06, 0x08, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x03, 0x01, 0x07, 0x03, 0x42, 0x00}
	k, err := x509.ParsePKIXPublicKey(append(prefix, raw...))
	if err != nil {
		return nil, errors.New("the ES256 key is not valid")
	}
	ek, ok := k.(*ecdsa.PublicKey)
	if !ok {
		return nil, errors.New("the ES256 key is not valid")
	}
	return ek, nil
}

// cborDecode reads one CBOR item (RFC 8949): only what a WebAuthn
// attestation object and a COSE key hold. No indefinite lengths, no tags,
// no floats, at most 8 levels deep.
func cborDecode(b []byte, depth int) (any, []byte, error) {
	if depth > 8 {
		return nil, nil, errors.New("cbor: too deep")
	}
	if len(b) == 0 {
		return nil, nil, errors.New("cbor: short")
	}
	major, info := b[0]>>5, b[0]&0x1f
	b = b[1:]
	var n uint64
	switch {
	case info < 24:
		n = uint64(info)
	case info == 24 && len(b) >= 1:
		n, b = uint64(b[0]), b[1:]
	case info == 25 && len(b) >= 2:
		n, b = uint64(binary.BigEndian.Uint16(b)), b[2:]
	case info == 26 && len(b) >= 4:
		n, b = uint64(binary.BigEndian.Uint32(b)), b[4:]
	case info == 27 && len(b) >= 8:
		n, b = binary.BigEndian.Uint64(b), b[8:]
	default:
		return nil, nil, errors.New("cbor: bad length")
	}
	switch major {
	case 0:
		if n > 1<<62 {
			return nil, nil, errors.New("cbor: number too large")
		}
		return int64(n), b, nil
	case 1:
		if n > 1<<62 {
			return nil, nil, errors.New("cbor: number too large")
		}
		return -1 - int64(n), b, nil
	case 2, 3:
		if n > uint64(len(b)) {
			return nil, nil, errors.New("cbor: short")
		}
		if major == 2 {
			return append([]byte{}, b[:n]...), b[n:], nil
		}
		return string(b[:n]), b[n:], nil
	case 4:
		if n > uint64(len(b)) {
			return nil, nil, errors.New("cbor: short")
		}
		out := make([]any, 0, n)
		for i := uint64(0); i < n; i++ {
			v, rest, err := cborDecode(b, depth+1)
			if err != nil {
				return nil, nil, err
			}
			out, b = append(out, v), rest
		}
		return out, b, nil
	case 5:
		if n > uint64(len(b)) {
			return nil, nil, errors.New("cbor: short")
		}
		out := make(map[any]any, n)
		for i := uint64(0); i < n; i++ {
			k, rest, err := cborDecode(b, depth+1)
			if err != nil {
				return nil, nil, err
			}
			switch k.(type) {
			case int64, string:
			default:
				return nil, nil, errors.New("cbor: a map key must be a number or a text")
			}
			if _, dup := out[k]; dup {
				return nil, nil, errors.New("cbor: a key is there twice")
			}
			v, rest, err := cborDecode(rest, depth+1)
			if err != nil {
				return nil, nil, err
			}
			out[k], b = v, rest
		}
		return out, b, nil
	case 7:
		switch info {
		case 20:
			return false, b, nil
		case 21:
			return true, b, nil
		case 22:
			return nil, b, nil
		}
	}
	return nil, nil, errors.New("cbor: an item that a passkey does not use")
}
