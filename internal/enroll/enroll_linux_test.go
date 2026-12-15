package enroll

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/owned"
	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/passkey/passkeytest"
	"github.com/code6x/pullgate/internal/testgit"
)

const listener = `# The owner's comment stays.
instances = ["a"]

[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
secret_file = "/etc/pullgate/bot-token"
[channel.settings]
chat_id = 42

[[approver]]
name = "owner"
channel = "telegram"
id = "111"
update = true

[signing]
rp_id = "example.com"
origin = "https://approve.example.com"
page = "https://approve.example.com/sign.html"`

// page plays the owner: it reads the link that the command printed,
// makes the passkey k as the signing page would, and pastes the text.
type page struct {
	t      *testing.T
	k      *passkeytest.Key
	origin string
	flags  byte
	out    bytes.Buffer
	pr     *io.PipeReader
	pw     *io.PipeWriter
	before func() // runs before the paste, while the owner is on the page
}

func (p *page) Write(b []byte) (int, error) {
	p.out.Write(b)
	s := p.out.String()
	i := strings.Index(s, "#reg=")
	if i < 0 || !strings.Contains(s[i:], "press Enter") {
		return len(b), nil
	}
	raw := strings.Fields(s[i+5:])[0]
	rb, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		p.t.Error(err)
	}
	var req passkey.RegistrationRequest
	if err := json.Unmarshal(rb, &req); err != nil {
		p.t.Error(err)
	}
	text := p.k.Register(p.t, req, p.origin, p.flags)
	if p.before != nil {
		p.before()
		p.before = nil
	}
	go func() { _, _ = p.pw.Write([]byte(text + "\n")); _ = p.pw.Close() }()
	return len(b), nil
}

func setup(t *testing.T) string {
	t.Helper()
	path := filepath.Join(testgit.PrivateDir(t), "listener.toml")
	if err := os.WriteFile(path, []byte(listener), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func run(t *testing.T, path string, k *passkeytest.Key, origin string, flags byte, name, id string) (string, error) {
	return runWith(t, path, "", nil, k, origin, flags, name, id)
}

func runWith(t *testing.T, path, stateDir string, before func(), k *passkeytest.Key, origin string, flags byte, name, id string) (string, error) {
	pr, pw := io.Pipe()
	p := &page{t: t, k: k, origin: origin, flags: flags, pr: pr, pw: pw, before: before}
	a := &Add{Path: path, StateDir: stateDir, Host: "example-host", Name: name, Channel: "telegram", ID: id, UID: uint32(os.Geteuid()), In: pr, Out: p}
	err := a.Run()
	_ = pw.Close()
	return p.out.String(), err
}

// TestApproverAdd: the command prints a link, checks the pasted
// registration, appends the passkey to listener.toml (the owner's text
// stays), and prints its fingerprint. The new file loads.
func TestApproverAdd(t *testing.T) {
	path := setup(t)
	k := passkeytest.NewKey(t, passkey.AlgES256)
	out, err := run(t, path, k, "https://approve.example.com", passkeytest.UP|passkeytest.UV|passkeytest.AT, "owner", "111")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "https://approve.example.com/sign.html#reg=") || !strings.Contains(out, k.Credential().Fingerprint()) {
		t.Fatalf("output:\n%s", out)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(b), listener) || !strings.Contains(string(b), "[[passkey]]") {
		t.Fatalf("listener.toml:\n%s", b)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o644 {
		t.Fatalf("the mode changed: %v", fi.Mode())
	}
	l, err := config.LoadListenerForUpdate(path, uint32(os.Geteuid()))
	if err != nil {
		t.Fatal(err)
	}
	if cs := l.Credentials("telegram", "111"); len(cs) != 1 || string(cs[0].ID) != string(k.ID) {
		t.Fatalf("the passkey: %+v", cs)
	}
	// The same key again is refused.
	if _, err := run(t, path, k, "https://approve.example.com", passkeytest.UP|passkeytest.UV|passkeytest.AT, "owner", "111"); err == nil || !strings.Contains(err.Error(), "already") {
		t.Fatalf("the same key twice: %v", err)
	}
}

// TestApproverAddRefuses: nothing is written on any failure.
func TestApproverAddRefuses(t *testing.T) {
	k := passkeytest.NewKey(t, passkey.AlgEd25519)
	good := byte(passkeytest.UP | passkeytest.UV | passkeytest.AT)
	cases := map[string]struct {
		origin   string
		flags    byte
		name, id string
		want     string
	}{
		"another origin":  {"https://evil.example.org", good, "owner", "111", "origin"},
		"no UV":           {"https://approve.example.com", passkeytest.UP | passkeytest.AT, "owner", "111", "UV"},
		"no UP":           {"https://approve.example.com", passkeytest.UV | passkeytest.AT, "owner", "111", "UP"},
		"an unknown name": {"https://approve.example.com", good, "nobody", "111", "no [[approver]]"},
		"another id":      {"https://approve.example.com", good, "owner", "222", "another id"},
	}
	for n, c := range cases {
		t.Run(n, func(t *testing.T) {
			path := setup(t)
			_, err := run(t, path, k, c.origin, c.flags, c.name, c.id)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
			if b, _ := os.ReadFile(path); string(b) != listener {
				t.Fatal("listener.toml was changed")
			}
		})
	}
	// No [signing]: refused before any link.
	path := setup(t)
	if err := os.WriteFile(path, []byte(strings.Split(listener, "[signing]")[0]), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, path, k, "https://approve.example.com", good, "owner", "111"); err == nil || !strings.Contains(err.Error(), "[signing]") {
		t.Fatalf("no [signing]: %v", err)
	}
}

// TestApproverAddKeepsTheBaseline: when bootstrap recorded listener.toml,
// approver add moves the record to the new file, so bootstrap --add sees
// no drift; a file that changed while the owner made the passkey is not
// written.
func TestApproverAddKeepsTheBaseline(t *testing.T) {
	path := setup(t)
	st := testgit.PrivateDir(t)
	h, err := owned.ListenerHash([]byte(listener))
	if err != nil {
		t.Fatal(err)
	}
	if err := owned.Save(st, map[string]string{"listener.toml": h}); err != nil {
		t.Fatal(err)
	}
	k := passkeytest.NewKey(t, passkey.AlgES256)
	good := byte(passkeytest.UP | passkeytest.UV | passkeytest.AT)
	if _, err := runWith(t, path, st, nil, k, "https://approve.example.com", good, "owner", "111"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	want, _ := owned.ListenerHash(b)
	if e, err := owned.Load(st, uint32(os.Geteuid())); err != nil || e["listener.toml"] != want {
		t.Fatalf("the baseline was not moved: %v %v", e, err)
	}
	// Another tool writes the file while the owner is on the page.
	k2 := passkeytest.NewKey(t, passkey.AlgES256)
	changed := string(b) + "\n# changed\n"
	_, err = runWith(t, path, st, func() {
		if err := os.WriteFile(path, []byte(changed), 0o644); err != nil {
			t.Error(err)
		}
	}, k2, "https://approve.example.com", good, "owner", "111")
	if err == nil || !strings.Contains(err.Error(), "changed while") {
		t.Fatalf("a file changed during the paste: %v", err)
	}
	if b, _ := os.ReadFile(path); string(b) != changed {
		t.Fatal("the other tool's write was lost")
	}
}

// TestApproverAddStoresTheCount: the sign count of the registration is
// stored, so the first signature must be higher.
func TestApproverAddStoresTheCount(t *testing.T) {
	path := setup(t)
	st := testgit.PrivateDir(t)
	k := passkeytest.NewKey(t, passkey.AlgES256)
	k.RegCount = 10
	if _, err := runWith(t, path, st, nil, k, "https://approve.example.com", passkeytest.UP|passkeytest.UV|passkeytest.AT, "owner", "111"); err != nil {
		t.Fatal(err)
	}
	c := passkey.Counts{Dir: st}
	if n, err := c.Count(k.ID); err != nil || n != 10 {
		t.Fatalf("the count: %d %v", n, err)
	}
	if err := c.Use(k.ID, 9); err == nil {
		t.Fatal("a first signature with a lower count must be refused")
	}
}
