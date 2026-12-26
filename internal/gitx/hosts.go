package gitx

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // the hashed host names of known_hosts are HMAC-SHA1
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"path"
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
		if strings.HasPrefix(l, "@") {
			return nil, fmt.Errorf("line %d has a marker (@cert-authority or @revoked), which pullgate does not read", i+1)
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

// KnowsHost reports whether a known_hosts text has a line for host, which
// is HOST or HOST:PORT as SSHHost gives it.
func KnowsHost(text, host string) bool {
	if h, port, ok := strings.Cut(host, ":"); ok {
		host = "[" + h + "]:" + port
	}
	host = strings.ToLower(host)
	for _, l := range strings.Split(text, "\n") {
		f := strings.Fields(l)
		if len(f) < 3 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if p := strings.Split(f[0], "|"); len(p) == 4 && p[0] == "" && p[1] == "1" {
			salt, err1 := base64.StdEncoding.DecodeString(p[2])
			want, err2 := base64.StdEncoding.DecodeString(p[3])
			m := hmac.New(sha1.New, salt)
			_, _ = m.Write([]byte(host))
			if err1 == nil && err2 == nil && hmac.Equal(m.Sum(nil), want) {
				return true
			}
			continue
		}
		for _, p := range strings.Split(strings.ToLower(f[0]), ",") {
			if p == host {
				return true
			}
			if ok, err := path.Match(p, host); err == nil && ok && !strings.HasPrefix(p, "[") {
				return true
			}
		}
	}
	return false
}
