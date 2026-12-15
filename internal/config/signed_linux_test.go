package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/passkey/passkeytest"
	"github.com/code6x/pullgate/internal/testgit"
)

const signing = `
[signing]
rp_id = "example.com"
origin = "https://approve.example.com"
page = "https://approve.example.com/sign.html"
`

func passkeyBlock(t *testing.T, approver, channel string, k *passkeytest.Key) string {
	t.Helper()
	c := k.Credential()
	pub, err := c.PublicKeyText()
	if err != nil {
		t.Fatal(err)
	}
	return "\n[[passkey]]\napprover = " + strconv.Quote(approver) + "\nchannel = " + strconv.Quote(channel) +
		"\ncredential_id = " + strconv.Quote(passkey.B64(c.ID)) + "\nalg = " + strconv.Quote(c.Alg) +
		"\npublic_key = " + strconv.Quote(pub) + "\n"
}

// TestSignedConfig: [signing] and [[passkey]] load, and an instance at
// the level signed asks only where an approver of its subset has a
// passkey.
func TestSignedConfig(t *testing.T) {
	k := passkeytest.NewKey(t, passkey.AlgES256)
	body := newForm + signing + passkeyBlock(t, "owner", "telegram", k)
	l, err := loadL(t, body)
	if err != nil {
		t.Fatal(err)
	}
	if cs := l.Credentials("telegram", "111"); len(cs) != 1 || string(cs[0].ID) != string(k.ID) {
		t.Fatalf("the owner's passkey: %+v", cs)
	}
	if l.Signing.Relying().RPID != "example.com" {
		t.Fatal("the relying party")
	}
	a, err := ApprovalFor(instWith(t, "approval_level = \"signed\"\n"), l)
	if err != nil {
		t.Fatal(err)
	}
	if a.Level != LevelSigned || len(a.Channels) != 1 || a.Page != "https://approve.example.com/sign.html" || len(a.Credentials("telegram", "111")) != 1 {
		t.Fatalf("%+v", a)
	}
	// The helper has no passkey: commands yes, signatures no.
	if _, ok := a.Approver("telegram", "333"); !ok || len(a.Credentials("telegram", "333")) != 0 {
		t.Fatal("the helper may send commands, and has no passkey")
	}
	if _, err := ApprovalFor(instWith(t, "approval_level = \"signed\"\napprovers = [\"helper\"]\n"), l); err == nil || !strings.Contains(err.Error(), "passkey") {
		t.Fatalf("signed with no passkey in the subset must be refused: %v", err)
	}
	// A key of an approver outside the subset is not given.
	a, err = ApprovalFor(instWith(t, "approvers = [\"helper\"]\n"), l)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Credentials("telegram", "111")) != 0 {
		t.Fatal("the passkey of an approver outside the subset must not count")
	}
	// The floor of listener.toml.
	if l, err := loadL(t, "approval_level = \"signed\"\n"+body); err != nil || l.ApprovalLevel != LevelSigned {
		t.Fatalf("a signed floor with a passkey: %v", err)
	}
}

func TestSignedConfigErrors(t *testing.T) {
	k := passkeytest.NewKey(t, passkey.AlgEd25519)
	good := passkeyBlock(t, "owner", "telegram", k)
	cases := map[string]string{
		"a passkey with no [signing]":    newForm + good,
		"a passkey of no approver":       newForm + signing + passkeyBlock(t, "nobody", "telegram", k),
		"a passkey on another channel":   newForm + signing + passkeyBlock(t, "owner", "mail", k),
		"a key used twice":               newForm + signing + good + passkeyBlock(t, "helper", "telegram", k),
		"a wrong alg":                    newForm + signing + strings.Replace(good, `alg = "Ed25519"`, `alg = "ES256"`, 1),
		"a key that is not a key":        newForm + signing + strings.Replace(good, `public_key = "`, `public_key = "AAAA`, 1),
		"a signed floor with no passkey": "approval_level = \"signed\"\n" + newForm + signing,
		"an http origin":                 newForm + strings.Replace(signing, "https://approve", "http://approve", 2),
		"an origin outside rp_id":        newForm + strings.Replace(signing, `rp_id = "example.com"`, `rp_id = "example.org"`, 1),
		"a page on another origin":       newForm + strings.Replace(signing, `page = "https://approve.example.com/`, `page = "https://evil.example.com/`, 1),
		"an unknown key":                 newForm + signing + "level = 1\n",
	}
	for n, body := range cases {
		if _, err := loadL(t, body); err == nil {
			t.Errorf("%s: want an error", n)
		}
	}
}

// TestUpdateLevel: an update needs the highest level of any instance,
// and an instance config that cannot be read counts as signed.
func TestUpdateLevel(t *testing.T) {
	l, err := loadL(t, newForm)
	if err != nil {
		t.Fatal(err)
	}
	// The instance "a" of newForm has no config here: fail closed.
	if lv, errs := l.UpdateLevel(uid()); lv != LevelSigned || len(errs) != 1 {
		t.Fatalf("an unreadable instance: %s %v", lv, errs)
	}
	l.Instances = nil
	if lv, _ := l.UpdateLevel(uid()); lv != LevelChat {
		t.Fatalf("no instance, chat floor: %s", lv)
	}
	l.ApprovalLevel = LevelSigned
	if lv, _ := l.UpdateLevel(uid()); lv != LevelSigned {
		t.Fatalf("the floor: %s", lv)
	}
}

// TestUpdateLevelSeesEveryInstance: an instance config in the folder
// that listener.toml does not list still counts.
func TestUpdateLevelSeesEveryInstance(t *testing.T) {
	dir := testgit.PrivateDir(t)
	p := filepath.Join(dir, "listener.toml")
	if err := os.WriteFile(p, []byte(strings.Replace(newForm, `instances = ["a"]`, `instances = []`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &Listener{Path: p}
	if lv, errs := l.UpdateLevel(uid()); lv != LevelChat || len(errs) != 0 {
		t.Fatalf("no instance: %s %v", lv, errs)
	}
	if err := os.WriteFile(filepath.Join(dir, "web.toml"), []byte("approval_level = \"signed\"\n"+good), 0o600); err != nil {
		t.Fatal(err)
	}
	if lv, errs := l.UpdateLevel(uid()); lv != LevelSigned || len(errs) != 0 {
		t.Fatalf("an unlisted signed instance: %s %v", lv, errs)
	}
}
