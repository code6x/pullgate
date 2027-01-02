package passkey_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/passkey/passkeytest"
)

var (
	asked   = time.Date(2026, 12, 15, 7, 30, 0, 0, time.UTC)
	expires = asked.Add(24 * time.Hour)
	rp      = passkey.Relying{RPID: "example.com", Origin: "https://approve.example.com"}
)

func commitRecord() passkey.CommitRecord {
	return passkey.CommitRecord{
		Kind: passkey.KindCommit, QuestionID: "AAAAAAAAAAAAAAAAAAAAAA", Host: "example-host", Instance: "web",
		RepoSHA256: strings.Repeat("ab", 32), SHA: strings.Repeat("1", 40), OldSHA: strings.Repeat("2", 40),
		Actions: []string{"apply", "skip"}, TextSHA256: strings.Repeat("cd", 32),
		Asked: passkey.Time(asked), Expires: passkey.Time(expires.In(time.FixedZone("x", 3600))),
	}
}

func updateRecord() passkey.UpdateRecord {
	return passkey.UpdateRecord{
		Kind: passkey.KindUpdate, QuestionID: "BBBBBBBBBBBBBBBBBBBBBB", Host: "example-host", Version: "0.15.0",
		FileSHA256: strings.Repeat("ef", 32), Installed: "0.14.0", Actions: []string{"apply", "skip"},
		TextSHA256: strings.Repeat("01", 32), Asked: passkey.Time(asked), Expires: passkey.Time(expires),
	}
}

// TestRecordVectors are the test vectors of DESIGN.md section 30: a fixed
// record, its exact bytes and its challenge for each action. The signing
// page computes the same challenge (contrib/signing-page, its test in
// signing_page_test.go).
func TestRecordVectors(t *testing.T) {
	for _, v := range []struct {
		name  string
		rec   any
		bytes string
		apply string
		skip  string
	}{
		{
			"commit", commitRecord(),
			`{"kind":"commit","question_id":"AAAAAAAAAAAAAAAAAAAAAA","host":"example-host","instance":"web","repo_sha256":"abababababababababababababababababababababababababababababababab","sha":"1111111111111111111111111111111111111111","old_sha":"2222222222222222222222222222222222222222","actions":["apply","skip"],"text_sha256":"cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd","asked":"2026-12-15T07:30:00Z","expires":"2026-12-16T07:30:00Z"}`,
			VectorCommitApply, VectorCommitSkip,
		},
		{
			"update", updateRecord(),
			`{"kind":"update","question_id":"BBBBBBBBBBBBBBBBBBBBBB","host":"example-host","version":"0.15.0","file_sha256":"efefefefefefefefefefefefefefefefefefefefefefefefefefefefefefefef","installed":"0.14.0","actions":["apply","skip"],"text_sha256":"0101010101010101010101010101010101010101010101010101010101010101","asked":"2026-12-15T07:30:00Z","expires":"2026-12-16T07:30:00Z"}`,
			VectorUpdateApply, VectorUpdateSkip,
		},
	} {
		t.Run(v.name, func(t *testing.T) {
			b, err := passkey.Canonical(v.rec)
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != v.bytes {
				t.Fatalf("the record bytes changed:\n got %s\nwant %s", b, v.bytes)
			}
			if got := hex.EncodeToString(passkey.Challenge(b, "apply")); got != v.apply {
				t.Fatalf("the apply challenge: %s, want %s", got, v.apply)
			}
			if got := hex.EncodeToString(passkey.Challenge(b, "skip")); got != v.skip {
				t.Fatalf("the skip challenge: %s, want %s", got, v.skip)
			}
		})
	}
	if _, err := passkey.Canonical(passkey.CommitRecord{Kind: passkey.KindCommit}); err == nil {
		t.Fatal("a record with no actions must be refused")
	}
	if _, err := passkey.Canonical(map[string]string{"kind": "commit"}); err == nil {
		t.Fatal("a map is not a record")
	}
}

// The challenges of the test vectors, also checked by the page's test.
const (
	VectorCommitApply = "c24ff19612c0bf3287322cb7f023667db1e080eb2fadd99174820fe0a3be17df"
	VectorCommitSkip  = "f562614f3facaf6c71193ed2cfa4874596bd4231f50584d5038855993f8813a4"
	VectorUpdateApply = "3fa28be0a7cfa70323354cd670d1208a9696bd63fc9eab09ec496ff745134aba"
	VectorUpdateSkip  = "2f029850dc606031e1f8cb4843e91feaf074602c107e17f0c648883f0f110d28"
)

// TestVerifyRefuses: each check of "Root's checks of a signature" refuses
// on its own; the good assertion passes, for both algorithms.
func TestVerifyRefuses(t *testing.T) {
	rec, err := passkey.Canonical(commitRecord())
	if err != nil {
		t.Fatal(err)
	}
	ch := passkey.Challenge(rec, "apply")
	for _, alg := range []string{passkey.AlgES256, passkey.AlgEd25519} {
		k := passkeytest.NewKey(t, alg)
		other := passkeytest.NewKey(t, alg)
		creds := []passkey.Credential{k.Credential()}
		yes := true
		cases := map[string]struct {
			mod   func(a *passkeytest.Assertion)
			ev    func(e *passkey.Evidence)
			r     passkey.Relying
			creds []passkey.Credential
			want  string
		}{
			"good":               {},
			"wrong type":         {mod: func(a *passkeytest.Assertion) { a.Type = "webauthn.create" }, want: "type"},
			"wrong challenge":    {mod: func(a *passkeytest.Assertion) { a.Challenge = passkey.Challenge(rec, "skip") }, want: "challenge"},
			"wrong origin":       {mod: func(a *passkeytest.Assertion) { a.Origin = "https://other.example.com" }, want: "origin"},
			"cross origin":       {mod: func(a *passkeytest.Assertion) { a.CrossOrigin = &yes }, want: "crossOrigin"},
			"wrong rpIdHash":     {mod: func(a *passkeytest.Assertion) { a.RPID = "example.org" }, want: "rpIdHash"},
			"no UP":              {mod: func(a *passkeytest.Assertion) { a.Flags = passkeytest.UV }, want: "UP"},
			"no UV":              {mod: func(a *passkeytest.Assertion) { a.Flags = passkeytest.UP }, want: "UV"},
			"unknown credential": {mod: func(a *passkeytest.Assertion) { a.CredID = other.ID }, want: "not a passkey of this approver"},
			"no credentials":     {creds: []passkey.Credential{}, want: "not a passkey of this approver"},
			"bad signature": {ev: func(e *passkey.Evidence) {
				// The signature of another key, over the same data.
				o := other.Sign(t, passkeytest.Good(rp, ch, 1))
				e.Signature = o.Signature
			}, want: "signature"},
			"changed authenticator data": {ev: func(e *passkey.Evidence) {
				o := k.Sign(t, passkeytest.Good(rp, ch, 99))
				e.AuthenticatorData = o.AuthenticatorData
			}, want: "signature"},
			"synced and refused": {mod: func(a *passkeytest.Assertion) { a.Flags |= passkeytest.BE }, r: passkey.Relying{RPID: rp.RPID, Origin: rp.Origin, RefuseSynced: true}, want: "synced"},
			"synced and allowed": {mod: func(a *passkeytest.Assertion) { a.Flags |= passkeytest.BE }},
		}
		for n, c := range cases {
			t.Run(alg+"/"+n, func(t *testing.T) {
				a := passkeytest.Good(rp, ch, 7)
				if c.mod != nil {
					c.mod(&a)
				}
				ev := k.Sign(t, a)
				if c.ev != nil {
					c.ev(&ev)
				}
				r := rp
				if c.r.RPID != "" {
					r = c.r
				}
				cr := creds
				if c.creds != nil {
					cr = c.creds
				}
				res, err := r.Verify(ev, ch, cr)
				if c.want == "" {
					if err != nil || res.SignCount != 7 || string(res.CredentialID) != string(k.ID) {
						t.Fatalf("a good assertion: %v %+v", err, res)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("want a refusal with %q, got %v", c.want, err)
				}
			})
		}
	}
}

func TestParseEvidence(t *testing.T) {
	k := passkeytest.NewKey(t, passkey.AlgEd25519)
	good, _ := json.Marshal(k.Sign(t, passkeytest.Good(rp, make([]byte, 32), 1)))
	if _, err := passkey.ParseEvidence(good); err != nil {
		t.Fatal(err)
	}
	for n, raw := range map[string]string{
		"empty":         ``,
		"not an object": `[]`,
		"unknown field": strings.TrimSuffix(string(good), "}") + `,"level":"signed"}`,
		"two objects":   string(good) + string(good),
		"a brace more":  string(good) + "}",
		"a list ends":   string(good) + "] x",
		"not base64":    `{"credential_id":"*","client_data_json":"e30","authenticator_data":"AA","signature":"AA"}`,
		"a part empty":  `{"credential_id":"","client_data_json":"e30","authenticator_data":"AA","signature":"AA"}`,
		"too large":     `{"credential_id":"` + strings.Repeat("A", 4000) + `"}`,
	} {
		if _, err := passkey.ParseEvidence([]byte(raw)); err == nil {
			t.Errorf("%s: want an error", n)
		}
	}
}

// TestCountsMustGrow: the stored count never moves back, a count that
// does not grow is refused, and two zeros (a synced passkey) pass.
func TestCountsMustGrow(t *testing.T) {
	c := passkey.Counts{Dir: t.TempDir()}
	id := []byte("cred")
	steps := []struct {
		n  uint32
		ok bool
	}{{0, true}, {0, true}, {5, true}, {5, false}, {4, false}, {0, false}, {6, true}}
	for i, s := range steps {
		err := c.Use(id, s.n)
		if s.ok != (err == nil) {
			t.Fatalf("step %d (count %d): %v", i, s.n, err)
		}
		if !s.ok && !errors.Is(err, passkey.ErrCount) {
			t.Fatalf("step %d: want ErrCount, got %v", i, err)
		}
	}
	if n, err := c.Count(id); err != nil || n != 6 {
		t.Fatalf("stored count: %d %v", n, err)
	}
	// Another credential has its own count.
	if err := c.Use([]byte("other"), 1); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		return
	}
	// A counts file that another user may write is refused.
	p := filepath.Join(c.Dir, passkey.CountsFile)
	if err := os.Chmod(p, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := c.Use(id, 9); err == nil || errors.Is(err, passkey.ErrCount) {
		t.Fatalf("a counts file that others can write: %v", err)
	}
}

func TestRegistration(t *testing.T) {
	for _, alg := range []string{passkey.AlgES256, passkey.AlgEd25519} {
		k := passkeytest.NewKey(t, alg)
		req, ch, err := passkey.NewRegistration(rp.RPID, "owner", "telegram", "example-host")
		if err != nil {
			t.Fatal(err)
		}
		reg, err := passkey.ParseRegistration(k.Register(t, req, rp.Origin, passkeytest.UP|passkeytest.UV|passkeytest.AT))
		if err != nil {
			t.Fatal(err)
		}
		c, err := rp.VerifyRegistration(reg, ch)
		if err != nil {
			t.Fatalf("%s: %v", alg, err)
		}
		if string(c.ID) != string(k.ID) || c.Alg != alg || c.Fingerprint() != k.Credential().Fingerprint() {
			t.Fatalf("%s: the enrolled key is not the one made: %+v", alg, c)
		}
		// The key as listener.toml holds it reads back the same.
		pub, err := c.PublicKeyText()
		if err != nil {
			t.Fatal(err)
		}
		back, err := passkey.ParseCredential(passkey.B64(c.ID), c.Alg, pub)
		if err != nil || back.Fingerprint() != c.Fingerprint() {
			t.Fatalf("read back: %v", err)
		}
		if _, err := passkey.ParseCredential(passkey.B64(c.ID), map[string]string{passkey.AlgES256: passkey.AlgEd25519, passkey.AlgEd25519: passkey.AlgES256}[alg], pub); err == nil {
			t.Fatal("a key with the wrong alg must be refused")
		}
		// A good signature with the enrolled key passes Verify.
		rec, _ := passkey.Canonical(updateRecord())
		chal := passkey.Challenge(rec, "apply")
		if _, err := rp.Verify(k.Sign(t, passkeytest.Good(rp, chal, 1)), chal, []passkey.Credential{c}); err != nil {
			t.Fatal(err)
		}
	}
	k := passkeytest.NewKey(t, passkey.AlgES256)
	req, ch, _ := passkey.NewRegistration(rp.RPID, "owner", "telegram", "example-host")
	other := req
	other.Challenge = passkey.B64(make([]byte, 32))
	good := k.Register(t, req, rp.Origin, passkeytest.UP|passkeytest.UV|passkeytest.AT)
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(good, passkey.RegistrationPrefix))
	if err != nil {
		t.Fatal(err)
	}
	more := passkey.RegistrationPrefix + passkey.B64(append(b, "} x"...))
	for n, c := range map[string]struct {
		text string
		r    passkey.Relying
		want string
	}{
		"another challenge": {k.Register(t, other, rp.Origin, passkeytest.UP|passkeytest.UV|passkeytest.AT), rp, "challenge"},
		"another origin":    {k.Register(t, req, "https://evil.example.org", passkeytest.UP|passkeytest.UV|passkeytest.AT), rp, "origin"},
		"another rp id":     {k.Register(t, passkey.RegistrationRequest{Challenge: req.Challenge, RPID: "example.org"}, rp.Origin, passkeytest.UP|passkeytest.UV|passkeytest.AT), rp, "rpIdHash"},
		"no UP":             {k.Register(t, req, rp.Origin, passkeytest.UV|passkeytest.AT), rp, "UP"},
		"no UV":             {k.Register(t, req, rp.Origin, passkeytest.UP|passkeytest.AT), rp, "UV"},
		"no credential":     {k.Register(t, req, rp.Origin, passkeytest.UP|passkeytest.UV), rp, "no credential"},
		"synced, refused":   {k.Register(t, req, rp.Origin, passkeytest.UP|passkeytest.UV|passkeytest.AT|passkeytest.BE), passkey.Relying{RPID: rp.RPID, Origin: rp.Origin, RefuseSynced: true}, "synced"},
		"not the page text": {"hello", rp, "does not start"},
		"a brace more":      {more, rp, "something after"},
	} {
		reg, err := passkey.ParseRegistration(c.text)
		if err == nil {
			_, err = c.r.VerifyRegistration(reg, ch)
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want %q, got %v", n, c.want, err)
		}
	}
}

func TestRelyingCheck(t *testing.T) {
	for _, r := range []passkey.Relying{
		{RPID: "example.com", Origin: "https://example.com"},
		{RPID: "example.com", Origin: "https://approve.example.com"},
		{RPID: "example.com", Origin: "https://approve.example.com:8443"},
	} {
		if err := r.Check(); err != nil {
			t.Errorf("%+v: %v", r, err)
		}
	}
	for _, r := range []passkey.Relying{
		{RPID: "example.com", Origin: "http://example.com"},
		{RPID: "example.com", Origin: "https://example.org"},
		{RPID: "example.com", Origin: "https://badexample.com"},
		{RPID: "example.com", Origin: "https://example.com/page"},
		{RPID: "", Origin: "https://example.com"},
		{RPID: "example.com", Origin: ""},
	} {
		if err := r.Check(); err == nil {
			t.Errorf("%+v: want an error", r)
		}
	}
}

func sha256hex(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func sha256hexBytes(b []byte) string { return hex.EncodeToString(b) }

// TestCrossOriginNull: crossOrigin must be absent or false; null and
// other values are refused.
func TestCrossOriginNull(t *testing.T) {
	rec, _ := passkey.Canonical(commitRecord())
	ch := passkey.Challenge(rec, "apply")
	k := passkeytest.NewKey(t, passkey.AlgEd25519)
	for _, v := range []string{`null`, `"false"`, `0`} {
		ev := k.SignRaw(t, passkeytest.Good(rp, ch, 1), `,"crossOrigin":`+v)
		if _, err := rp.Verify(ev, ch, []passkey.Credential{k.Credential()}); err == nil || !strings.Contains(err.Error(), "crossOrigin") {
			t.Errorf("crossOrigin %s: %v", v, err)
		}
	}
}

// TestCountsFileWithNoCount: a counts file that holds no count is an
// error, never a reset of every count.
func TestCountsFileWithNoCount(t *testing.T) {
	use := func(body string) error {
		c := passkey.Counts{Dir: t.TempDir()}
		if err := os.WriteFile(filepath.Join(c.Dir, passkey.CountsFile), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return c.Use([]byte("cred"), 6)
	}
	const good = `{"counts":{"Y3JlZA":5}}`
	if err := use(good + "\n"); err != nil {
		t.Fatalf("a good file: %v", err)
	}
	for _, body := range []string{`null`, `{}`, `{"counts":null}`, `{"counts":{}}`, `{"counts":{"Y3JlZA":null}}`, good + `{}`, good + `}`, good + `] x`} {
		if err := use(body); err == nil {
			t.Errorf("%s: want an error", body)
		}
	}
}
