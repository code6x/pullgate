package passkey_test

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/passkey"
)

// TestSigningPageChallenge runs the code of the signing page
// (contrib/signing-page/sign.js) with node: from the link that root
// makes, the page reads the same record bytes, checks the text, and
// computes the challenges of the test vectors. A changed text is caught.
func TestSigningPageChallenge(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	js, err := filepath.Abs("../../contrib/signing-page/sign.js")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := passkey.Canonical(commitRecord())
	if err != nil {
		t.Fatal(err)
	}
	// The text of the vector is made so that its SHA-256 is the
	// text_sha256 of the record; here the record has a made-up hash, so
	// the page must say the text does not match, and a record with the
	// real hash must match.
	text := "<b>web</b> on example-host: apply 1111111?\n“quotes” & <tags>"
	link := passkey.SignLink("https://approve.example.com/", "example.com", rec, text)
	r2 := commitRecord()
	r2.TextSHA256 = sha256hex(text)
	rec2, _ := passkey.Canonical(r2)
	link2 := passkey.SignLink("https://approve.example.com/", "example.com", rec2, text)
	script := `
const p = require(process.argv[1]);
(async () => {
  for (const link of [process.argv[2], process.argv[3]]) {
    const f = p.parseFragment(new URL(link).hash);
    const ok = await p.checkText(f.record, f.textBytes);
    const a = p.hex(await p.challenge(f.recordBytes, "apply"));
    const s = p.hex(await p.challenge(f.recordBytes, "skip"));
    console.log(f.rpId, ok, a, s);
  }
})().catch((e) => { console.error(e); process.exit(1); });
`
	out, err := exec.Command(node, "-e", script, js, link, link2).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 {
		t.Fatalf("node said: %s", out)
	}
	if want := "example.com false " + VectorCommitApply + " " + VectorCommitSkip; lines[0] != want {
		t.Fatalf("the page computes another challenge:\n got %s\nwant %s", lines[0], want)
	}
	f := strings.Fields(lines[1])
	if f[1] != "true" || f[2] != sha256hexBytes(passkey.Challenge(rec2, "apply")) {
		t.Fatalf("the page with the real text hash: %s", lines[1])
	}
}
