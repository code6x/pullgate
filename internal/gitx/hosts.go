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

// GitHubKnownHosts is the ed25519 host key of github.com, as GitHub
// publishes it.
const GitHubKnownHosts = "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl\n"

// Fingerprints are the SHA256 fingerprints of the keys in a known_hosts
// text, one "type fingerprint" per key. A line that is not a key is an error.
// A line is read as ssh reads it: only a space and a tab end a field. So a
// line cannot show one key here and give ssh another one.
func Fingerprints(text string) ([]string, error) {
	var out []string
	// The errors name the line number only: the file may be a wrong one,
	// and its text must not reach a log or a message.
	for i, l := range strings.Split(text, "\n") {
		l = strings.Trim(l, " \t")
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if strings.ContainsFunc(l, func(r rune) bool { return r != '\t' && (r < ' ' || r > '~') }) {
			return nil, fmt.Errorf("line %d has a character that is not plain ASCII, or a Windows line end. Fix: write the line again, with only spaces between its parts", i+1)
		}
		if strings.HasPrefix(l, "@") {
			return nil, fmt.Errorf("line %d has a marker (@cert-authority or @revoked), which pullgate does not read", i+1)
		}
		f := HostFields(l)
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

// HostFields are the fields of a known_hosts line, as ssh splits it.
func HostFields(l string) []string {
	return strings.FieldsFunc(l, func(r rune) bool { return r == ' ' || r == '\t' })
}

// SSHHost is the host of an ssh URL (ssh://[user@]host[:port]/path or
// user@host:path), with :port when it is not 22. Its error never shows the
// URL: it may hold a password.
func SSHHost(raw string) (string, error) {
	h, port, err := sshHostPort(raw)
	if err == nil && port != "" {
		h += ":" + port
	}
	return h, err
}

// sshHostPort is the host and the port of an ssh URL; the port is "" for
// 22.
func sshHostPort(raw string) (host, port string, err error) {
	if strings.HasPrefix(raw, "ssh://") {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			return "", "", errors.New("the repo URL has no good host. Fix: use ssh://user@host/path or user@host:path")
		}
		if port = u.Port(); port == "22" {
			port = ""
		}
		return u.Hostname(), port, nil
	}
	h := strings.SplitN(raw, ":", 2)[0]
	if i := strings.LastIndex(h, "@"); i >= 0 {
		h = h[i+1:]
	}
	if h == "" {
		return "", "", errors.New("the repo URL has no good host. Fix: use ssh://user@host/path or user@host:path")
	}
	return h, "", nil
}

// KnowsHost reports whether a known_hosts text has a line for the host and
// port of the ssh url raw. As for ssh, a line where a pattern with ! matches
// the host does not count. It is stricter than ssh in one point: for a port
// that is not 22, the line must name the port ([host]:port).
func KnowsHost(text, raw string) bool {
	host, port, err := sshHostPort(raw)
	if err != nil {
		return false
	}
	host = strings.ToLower(host)
	if port != "" {
		host = "[" + host + "]:" + port
	}
	// path.Match reads [ ] as a class, ssh does not.
	plain := strings.NewReplacer("[", `\[`, "]", `\]`, `\`, `\\`)
	for _, l := range strings.Split(text, "\n") {
		f := HostFields(l)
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
		found := false
		for _, p := range strings.Split(strings.ToLower(f[0]), ",") {
			p, not := strings.CutPrefix(p, "!")
			ok, err := path.Match(plain.Replace(p), host)
			if err != nil || !ok {
				continue
			}
			if not {
				found = false
				break
			}
			found = true
		}
		if found {
			return true
		}
	}
	return false
}
