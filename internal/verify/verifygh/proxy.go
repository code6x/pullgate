package verifygh

import (
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
)

// proxyEnv is the proxy of the environment of this process, for gh. It
// picks the values as curl and source-github do: the name in lower case
// first, and all_proxy when https_proxy is not set. gh, a Go program,
// picks in another way (it prefers HTTPS_PROXY and does not know
// all_proxy), so it gets one name for each value. HTTP_PROXY is left out,
// as in curl. A value that is no plain proxy URL is an error that does not
// show it: gh would go out with no proxy, or name a part of the password
// as a host.
func proxyEnv(getenv func(string) string) ([]string, error) {
	var out []string
	for _, names := range [][]string{
		{"https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY"},
		{"http_proxy", "all_proxy", "ALL_PROXY"},
		{"no_proxy", "NO_PROXY"},
	} {
		for _, n := range names {
			if v := getenv(n); v != "" {
				if names[0] != "no_proxy" && !proxyURL(v) {
					return nil, fmt.Errorf("%s is not a proxy URL. Fix: set it to http://HOST:PORT (or socks5h://HOST:PORT) in the environment, with each special character of a login as %%XX, or remove it", n)
				}
				out = append(out, names[0]+"="+v)
				break
			}
		}
	}
	return out, nil
}

// proxyURL says if v is a proxy URL with nothing after the host, as Go
// reads it: a login that is not escaped would end up in the host or the
// path.
func proxyURL(v string) bool {
	if !strings.Contains(v, "://") {
		v = "http://" + v
	}
	u, err := url.Parse(v)
	if err != nil || u.Hostname() == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || strings.Contains(v, "#") {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https" || u.Scheme == "socks5" || u.Scheme == "socks5h"
}

// hideProxy removes the user and the password of a proxy URL of env from
// s, the errors of gh: s goes to the journal.
func hideProxy(s string, env []string) string {
	var secrets []string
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
		user, pass, _ := strings.Cut(login, ":")
		secrets = append(secrets, v, login, pass, user)
		for _, e := range []string{login, pass, user} {
			if d, err := url.PathUnescape(e); err == nil {
				secrets = append(secrets, d)
			}
		}
	}
	// The longest first, and in one pass: the text that is put in is not
	// changed again.
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	var pairs []string
	for _, x := range secrets {
		if x != "" {
			pairs = append(pairs, x, "[proxy login]")
		}
	}
	return strings.NewReplacer(pairs...).Replace(s)
}

// proxy is proxyEnv when the caller lets gh use the proxy, else nothing.
func (i *Impl) proxy() ([]string, error) {
	if !i.Proxy {
		return nil, nil
	}
	return proxyEnv(os.Getenv)
}
