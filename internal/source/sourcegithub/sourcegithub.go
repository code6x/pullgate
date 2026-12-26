// Package sourcegithub is the release source code6x.pullgate/source-github
// (DESIGN.md section 31): the releases of a project on github.com. It is
// the only code of pullgate that knows the URLs of GitHub releases.
package sourcegithub

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/source"
)

// Version is the version that describe reports: the version of pullgate.
var Version = "dev"

// Base is the base URL of GitHub, the only one this source serves (and
// http://127.0.0.1:PORT, a test server).
const Base = "https://github.com"

// API is the REST API of GitHub.
const API = "https://api.github.com"

// maxAPI is the largest answer of the API that is read.
const maxAPI = 1 << 20

var (
	projectRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}/[A-Za-z0-9_.-]{1,100}$`)
	urlRE     = regexp.MustCompile(`^(https://github\.com|http://127\.0\.0\.1:[0-9]{1,5})/([A-Za-z0-9_.-]{1,100})/([A-Za-z0-9_.-]{1,100})/releases/download/v((?:0|[1-9][0-9]{0,8})\.(?:0|[1-9][0-9]{0,8})\.(?:0|[1-9][0-9]{0,8}))/([A-Za-z0-9][A-Za-z0-9_.+-]{0,200}\.tar\.gz)$`)
)

// File is one file of a release, named by its URL.
type File struct {
	Ref     source.Ref
	Version string
	Name    string
}

// ParseURL splits the URL of a file of a GitHub release,
// https://github.com/OWNER/REPO/releases/download/vX.Y.Z/FILE.tar.gz (or
// the same path on a test server http://127.0.0.1:PORT), into its source
// ref, version and file name. ok is false for any other URL.
func ParseURL(u string) (File, bool) {
	m := urlRE.FindStringSubmatch(u)
	if m == nil || strings.HasPrefix(m[2], ".") || strings.HasPrefix(m[3], ".") {
		return File{}, false
	}
	return File{Ref: source.Ref{Base: m[1], Project: m[2] + "/" + m[3]}, Version: m[4], Name: m[5]}, true
}

// URL is the URL of a file of a release.
func URL(r source.Ref, version, name string) string {
	return r.Base + "/" + r.Project + "/releases/download/v" + version + "/" + name
}

// ReleasePage is the page of the notes of a release on GitHub.
func ReleasePage(project, version string) string {
	return Base + "/" + project + "/releases/tag/v" + version
}

// Impl is source-github.
type Impl struct {
	// Client is the HTTP client; nil is a client with TLS 1.2 or newer,
	// no proxy, and redirects only to HTTPS (GitHub sends a release file
	// to its storage), at most 5.
	Client *http.Client
	// Proxy uses the proxy of https_proxy and no_proxy for the default
	// client, as curl in install.sh does: pullgate update sets it, so a
	// host that reaches GitHub only through a proxy can still update. TLS,
	// the SHA-256 and the attestation protect what comes through it.
	Proxy bool
}

var _ source.Impl = (*Impl)(nil)

// Describe answers describe.
func (i *Impl) Describe() plugin.Description {
	return plugin.Description{
		ID: source.GitHub, Version: Version, Contract: source.Type, ContractVersion: source.ContractVersion,
		Operations: []string{plugin.Describe, source.OpLookup, source.OpResolve, source.OpFetch},
		Can:        []string{source.CanLatest, source.CanLookup},
	}
}

func (i *Impl) client(test bool) *http.Client {
	if i.Client != nil {
		return i.Client
	}
	var proxy func(*http.Request) (*url.URL, error)
	if i.Proxy {
		proxy = envProxy(os.Getenv)
	}
	return &http.Client{
		Timeout: 10 * time.Minute,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, Proxy: proxy,
			// Else the error is the text that the proxy sent, and a proxy
			// could put the login of the request there.
			OnProxyConnectResponse: func(_ context.Context, _ *url.URL, _ *http.Request, res *http.Response) error {
				if res.StatusCode != http.StatusOK {
					return fmt.Errorf("the proxy answered HTTP %d", res.StatusCode)
				}
				return nil
			}},
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			local := test && r.URL.Scheme == "http" && r.URL.Hostname() == "127.0.0.1"
			if len(via) > 5 || (r.URL.Scheme != "https" && !local) {
				return errors.New("a redirect to a URL that is not HTTPS")
			}
			return nil
		},
	}
}

var (
	// proxyHostRE is a host name, or an IPv4 address.
	proxyHostRE = regexp.MustCompile(`^[\p{L}\p{M}\p{N}._-]+$`)
	// curlGuessRE is a host for which curl takes another scheme than http
	// when the value has none. It does not know that scheme for a proxy.
	curlGuessRE = regexp.MustCompile(`(?i)^(ftp|dict|ldap|imap|smtp|pop3)\.`)
)

// ProxyURL is the proxy URL v of the environment, or nil when v is not a
// scheme, a login, a host and a port with nothing after them, or when curl
// (in install.sh) would print it or go out with no proxy. Else a login that is not escaped would end
// up in the host, one of them would go out with no proxy, or curl would
// print the value in its error.
func ProxyURL(v string) *url.URL {
	guess := !strings.Contains(v, "://")
	if guess {
		v = "http://" + v
	}
	u, err := url.Parse(v)
	if err != nil || strings.HasSuffix(u.Host, ":") || guess && curlGuessRE.MatchString(u.Host) || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || strings.Contains(v, "#") ||
		strings.Count(v, "@") > 1 || !slices.Contains([]string{"http", "https", "socks5", "socks5h"}, u.Scheme) {
		return nil
	}
	if strings.HasPrefix(u.Host, "[") {
		// curl prints a value with a longer zone; Linux has no such name.
		if a, err := netip.ParseAddr(u.Hostname()); err != nil || len(a.Zone()) > 15 {
			return nil
		}
	} else if !proxyHostRE.MatchString(u.Hostname()) {
		return nil
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.ParseUint(p, 10, 16); err != nil || n == 0 {
			return nil
		}
	}
	pass, _ := u.User.Password()
	if strings.ContainsFunc(u.User.Username()+pass, func(r rune) bool { return r < ' ' }) {
		return nil
	}
	return u
}

// BadProxy is the error of the variable Name of the environment, when its
// value is not a plain proxy URL. It does not show the value, which may
// hold a password.
type BadProxy struct{ Name string }

func (e BadProxy) Error() string {
	return e.Name + ` is not a proxy URL. Fix: set it to http://HOST:PORT (or socks5h://HOST:PORT), or remove it. For a login see "Update pullgate" in the README`
}

// pick is the first of the variables names that is set, and its value.
func pick(getenv func(string) string, names ...string) (name, value string) {
	for _, n := range names {
		if v := getenv(n); v != "" {
			return n, v
		}
	}
	return "", ""
}

// envProxy is the proxy of an HTTPS request as curl picks it:
// https_proxy before HTTPS_PROXY, then all_proxy and ALL_PROXY;
// no_proxy before NO_PROXY (a list of
// host names, each also matching its subdomains, or "*"). The loopback
// address (a test server) never goes through a proxy. A value that is no
// plain proxy URL is an error (BadProxy), never a direct connection, and
// never a lookup of a part of the password as a host.
func envProxy(getenv func(string) string) func(*http.Request) (*url.URL, error) {
	name, raw := pick(getenv, "https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY")
	_, noProxy := pick(getenv, "no_proxy", "NO_PROXY")
	proxy := ProxyURL(raw) // parsed once: the function below only reads it
	return func(r *http.Request) (*url.URL, error) {
		host := strings.ToLower(r.URL.Hostname())
		if raw == "" || r.URL.Scheme != "https" || host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return nil, nil
		}
		for _, n := range strings.Split(noProxy, ",") {
			n = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(n), "."))
			if n == "*" || (n != "" && (host == n || strings.HasSuffix(host, "."+n))) {
				return nil, nil
			}
		}
		if proxy == nil {
			return nil, BadProxy{Name: name}
		}
		return proxy, nil
	}
}

// check refuses a ref that is not a project on GitHub (or a test server).
func check(r source.Ref) (api string, err error) {
	if err := source.CheckRef(r); err != nil {
		return "", err
	}
	switch {
	case r.Base == Base:
		api = API
	case source.IsTest(r.Base):
		api = r.Base + "/api/v3"
	default:
		return "", fmt.Errorf("source-github serves only %s (and a test server on http://127.0.0.1:PORT), not %s", Base, r.Base)
	}
	if !projectRE.MatchString(r.Project) || strings.HasPrefix(r.Project, ".") || strings.Contains(r.Project, "/.") {
		return "", fmt.Errorf("%q is not OWNER/REPO of GitHub", r.Project)
	}
	return api, nil
}

// get downloads url, at most max bytes.
func (i *Impl) get(ctx context.Context, test bool, url string, max int64, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	}
	resp, err := i.client(test).Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %s", url, plugin.CleanReason(err.Error()))
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	if resp.ContentLength > max {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("GET %s: larger than %d bytes", url, max)
	}
	return resp, nil
}

func (i *Impl) api(ctx context.Context, test bool, url string, v any) error {
	resp, err := i.get(ctx, test, url, maxAPI, "application/vnd.github+json")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAPI+1))
	if err != nil {
		return fmt.Errorf("GET %s: %s", url, plugin.CleanReason(err.Error()))
	}
	if len(b) > maxAPI {
		return fmt.Errorf("GET %s: the answer is larger than %d bytes", url, maxAPI)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("GET %s: the answer is not JSON of a GitHub release", url)
	}
	return nil
}

// Lookup gets the repository from the API: its full name and its stable
// numeric ID.
func (i *Impl) Lookup(ctx context.Context, in source.LookupIn) (source.LookupOut, error) {
	api, err := check(in.Ref)
	if err != nil {
		return source.LookupOut{}, err
	}
	var repo struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
	}
	if err := i.api(ctx, source.IsTest(in.Base), api+"/repos/"+in.Project, &repo); err != nil {
		return source.LookupOut{}, err
	}
	if repo.ID <= 0 || !projectRE.MatchString(repo.FullName) || !strings.EqualFold(repo.FullName, in.Project) {
		return source.LookupOut{}, fmt.Errorf("GitHub gave the repository %q (ID %d) for %s", plugin.CleanReason(repo.FullName), repo.ID, in.Project)
	}
	return source.LookupOut{Project: repo.FullName, ID: strconv.FormatInt(repo.ID, 10)}, nil
}

// Resolve gets the release vX.Y.Z (or the newest one) from the API, and
// lists its files. The evidence of FILE.tar.gz is FILE.sigstore.json, or
// else the one *.sigstore.json of the release.
func (i *Impl) Resolve(ctx context.Context, in source.ResolveIn) (source.ResolveOut, error) {
	api, err := check(in.Ref)
	if err != nil {
		return source.ResolveOut{}, err
	}
	url := api + "/repos/" + in.Project + "/releases/tags/v" + in.Version
	if in.Version == source.Latest {
		url = api + "/repos/" + in.Project + "/releases/latest"
	}
	var rel struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name string `json:"name"`
		} `json:"assets"`
	}
	if err := i.api(ctx, source.IsTest(in.Base), url, &rel); err != nil {
		return source.ResolveOut{}, err
	}
	v := strings.TrimPrefix(rel.TagName, "v")
	if !strings.HasPrefix(rel.TagName, "v") || !source.ValidVersion(v) || (in.Version != source.Latest && v != in.Version) {
		return source.ResolveOut{}, fmt.Errorf("GitHub gave the tag %q, not v%s", plugin.CleanReason(rel.TagName), in.Version)
	}
	if rel.Draft || (rel.Prerelease && in.Version == source.Latest) {
		return source.ResolveOut{}, fmt.Errorf("the release %s of %s is a draft, or a pre-release as the newest release", rel.TagName, in.Project)
	}
	out := source.ResolveOut{Version: v, Evidence: map[string]string{}}
	var bundles []string
	for _, a := range rel.Assets {
		if !source.ValidName(a.Name) || slices.Contains(out.Files, a.Name) {
			// A name pullgate cannot use is left out, never passed on.
			continue
		}
		out.Files = append(out.Files, a.Name)
		if strings.HasSuffix(a.Name, ".sigstore.json") {
			bundles = append(bundles, a.Name)
		}
	}
	for _, f := range out.Files {
		if !strings.HasSuffix(f, ".tar.gz") {
			continue
		}
		if b := strings.TrimSuffix(f, ".tar.gz") + ".sigstore.json"; slices.Contains(bundles, b) {
			out.Evidence[f] = b
		} else if len(bundles) == 1 {
			out.Evidence[f] = bundles[0]
		}
	}
	return out, nil
}

// Fetch downloads one file of the release into in.Dir.
func (i *Impl) Fetch(ctx context.Context, in source.FetchIn) (source.FetchOut, error) {
	if _, err := check(in.Ref); err != nil {
		return source.FetchOut{}, err
	}
	url := URL(in.Ref, in.Version, in.Name)
	resp, err := i.get(ctx, source.IsTest(in.Base), url, in.Max, "")
	if err != nil {
		return source.FetchOut{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	n, err := source.WriteNew(in.Dir, in.Name, resp.Body, in.Max)
	if err != nil {
		return source.FetchOut{}, fmt.Errorf("GET %s: %s", url, plugin.CleanReason(err.Error()))
	}
	return source.FetchOut{Size: n}, nil
}
