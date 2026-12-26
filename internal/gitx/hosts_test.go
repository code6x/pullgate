package gitx

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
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
