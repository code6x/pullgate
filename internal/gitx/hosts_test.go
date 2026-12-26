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
		{"git.example.com", "git.example.com", true},
		{"other.example.com,Git.example.com", "git.example.com", true},
		{"*.example.com", "git.example.com", true},
		{"[git.example.com]:2222", "git.example.com:2222", true},
		{hashed, "git.example.com:2222", true},
		{hashed, "git.example.com", false},
		{"git.example.com", "git.example.com:2222", false},
		{"[git.example.com]:2222", "git.example.com", false},
		{"github.com", "git.example.com", false},
		{"# git.example.com", "git.example.com", false},
		{"|1|x|y", "git.example.com", false},
	} {
		if got := KnowsHost("# keys\n"+c.line+key, c.host); got != c.want {
			t.Errorf("%s for %s: %v", c.line, c.host, got)
		}
	}
}
