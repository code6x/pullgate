package gitx

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"strings"
	"testing"
)

func TestKnowsHost(t *testing.T) {
	const key = " ssh-ed25519 AAAA\n"
	salt := []byte("example-salt")
	m := hmac.New(sha1.New, salt)
	_, _ = m.Write([]byte("[git.example.com]:2222"))
	hashed := "|1|" + base64.StdEncoding.EncodeToString(salt) + "|" + base64.StdEncoding.EncodeToString(m.Sum(nil))
	for _, c := range []struct {
		line, host string
		want       bool
	}{
		{"git.example.com", "ssh://git@git.example.com/x.git", true},
		{"other.example.com,Git.example.com", "ssh://git@git.example.com/x.git", true},
		{"*.example.com", "ssh://git@git.example.com/x.git", true},
		{"[git.example.com]:2222", "ssh://git@git.example.com:2222/x.git", true},
		{hashed, "ssh://git@git.example.com:2222/x.git", true},
		{hashed, "ssh://git@git.example.com/x.git", false},
		{"git.example.com", "ssh://git@git.example.com:2222/x.git", false},
		{"[git.example.com]:2222", "ssh://git@git.example.com/x.git", false},
		{"github.com", "ssh://git@git.example.com/x.git", false},
		{"# git.example.com", "ssh://git@git.example.com/x.git", false},
		{"!git.example.com,*.example.com", "git@git.example.com:x.git", false},
		{"*.example.com,!git.example.com", "git@git.example.com:x.git", false},
		{"2001:db8::1", "ssh://git@[2001:db8::1]/x.git", true},
		{"[2001:db8::1]:2222", "ssh://git@[2001:db8::1]:2222/x.git", true},
		{"2001:db8::2", "ssh://git@[2001:db8::1]/x.git", false},
		{"(git.example.com):2222", "ssh://git@git.example.com:2222/x.git", false},
		{"[*.example.com]:2222", "ssh://git@git.example.com:2222/x.git", true},
		{"|1|x|y", "ssh://git@git.example.com/x.git", false},
	} {
		if got := KnowsHost("# keys\n"+c.line+key, c.host); got != c.want {
			t.Errorf("%s for %s: %v", c.line, c.host, got)
		}
	}
}

// ssh ends a field only at a space or a tab. A line where another character
// looks like a space could show one key here and give ssh another one.
func TestFingerprintsReadsAsSSH(t *testing.T) {
	const good, evil = "Z29vZA==", "ZXZpbA=="
	for _, sep := range []string{"\v", "\f", "\r", "\u0085", "\u00a0", "\u2003", "\x00", "\x7f"} {
		for _, text := range []string{
			"github.com ssh-ed25519 " + good + "\n" + sep + "#x,github.com ssh-ed25519 " + evil + "\n",
			"github.com," + sep + "ssh-ed25519" + sep + good + sep + ",github.com ssh-ed25519 " + evil + "\n",
		} {
			if fps, err := Fingerprints(text); err == nil || strings.Contains(err.Error(), evil) {
				t.Errorf("%q: %v, %v", text, fps, err)
			}
			if KnowsHost(sep+"#x github.com "+evil, "git@github.com:a/b") {
				t.Errorf("%q: a field of another space", sep)
			}
		}
	}
	fps, err := Fingerprints("# für example-host\n\n \tgithub.com\tssh-ed25519  " + good + " a comment\n")
	if err != nil || len(fps) != 1 {
		t.Errorf("a normal file: %v, %v", fps, err)
	}
}
