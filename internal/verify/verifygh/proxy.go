package verifygh

import (
	"net/url"
	"os"
	"strings"
)

// proxyEnv is the proxy of the environment of this process, for gh. It
// picks the values as curl and source-github do: the name in lower case
// first, and all_proxy when https_proxy is not set. gh, a Go program,
// picks in another way (it prefers HTTPS_PROXY and does not know
// all_proxy), so it gets one name for each value. HTTP_PROXY is left out,
// as in curl.
func proxyEnv(getenv func(string) string) []string {
	var out []string
	for _, names := range [][]string{
		{"https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY"},
		{"http_proxy", "all_proxy", "ALL_PROXY"},
		{"no_proxy", "NO_PROXY"},
	} {
		for _, n := range names {
			if v := getenv(n); v != "" {
				out = append(out, names[0]+"="+v)
				break
			}
		}
	}
	return out
}

// hideProxy removes the user and the password of a proxy URL of env from
// s, the errors of gh: s goes to the journal and to the chat.
func hideProxy(s string, env []string) string {
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		at := strings.LastIndex(v, "@")
		if k == "no_proxy" || at < 0 {
			continue
		}
		login := v[:at]
		if _, rest, ok := strings.Cut(login, "://"); ok {
			login = rest
		}
		_, pass, _ := strings.Cut(login, ":")
		secrets := []string{v, login, pass}
		for _, e := range []string{login, pass} {
			if d, err := url.PathUnescape(e); err == nil {
				secrets = append(secrets, d)
			}
		}
		for _, x := range secrets {
			if x != "" {
				s = strings.ReplaceAll(s, x, "[proxy login]")
			}
		}
	}
	return s
}

// proxy is proxyEnv when the caller lets gh use the proxy, else nothing.
func (i *Impl) proxy() []string {
	if !i.Proxy {
		return nil
	}
	return proxyEnv(os.Getenv)
}
