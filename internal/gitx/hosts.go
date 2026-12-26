package gitx

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Fingerprints are the SHA256 fingerprints of the keys in a known_hosts
// text, one "type fingerprint" per key. A line that is not a key is an error.
func Fingerprints(text string) ([]string, error) {
	var out []string
	// The errors name the line number only: the file may be a wrong one,
	// and its text must not reach a log or a message.
	for i, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		f := strings.Fields(l)
		if len(f) < 3 {
			return nil, fmt.Errorf("line %d is not a known_hosts line (host type key)", i+1)
		}
		blob, err := base64.StdEncoding.DecodeString(f[2])
		if err != nil {
			return nil, fmt.Errorf("the key of line %d is not base64", i+1)
		}
		sum := sha256.Sum256(blob)
		out = append(out, f[1]+" SHA256:"+base64.RawStdEncoding.EncodeToString(sum[:]))
	}
	if len(out) == 0 {
		return nil, errors.New("no host key")
	}
	return out, nil
}

// SSHHost is the host of an ssh URL (ssh://[user@]host[:port]/path or
// user@host:path). Its error never shows the URL: it may hold a password.
func SSHHost(raw string) (string, error) {
	if strings.HasPrefix(raw, "ssh://") {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			return "", errors.New("the repo URL has no good host. Fix: use ssh://user@host/path or user@host:path")
		}
		if p := u.Port(); p != "" && p != "22" {
			return u.Hostname() + ":" + p, nil
		}
		return u.Hostname(), nil
	}
	h := strings.SplitN(raw, ":", 2)[0]
	if i := strings.LastIndex(h, "@"); i >= 0 {
		h = h[i+1:]
	}
	if h == "" {
		return "", errors.New("the repo URL has no good host. Fix: use ssh://user@host/path or user@host:path")
	}
	return h, nil
}
