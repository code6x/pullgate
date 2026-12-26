package sourcegithub

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/source"
	"github.com/code6x/pullgate/internal/source/sourcetest"
)

func TestConformance(t *testing.T) {
	srv := sourcetest.NewServer(t, sourcetest.GitHub, "example-org/example-recipe")
	sourcetest.Run(t, sourcetest.Plugin{
		ID: source.GitHub, Impl: &Impl{}, Server: srv,
		Foreign: source.Ref{Base: "https://git.example.com", Project: "example-org/example-recipe"},
	})
}

func TestLookupGivesTheStableID(t *testing.T) {
	srv := sourcetest.NewServer(t, sourcetest.GitHub, "Example-Org/example-recipe")
	c := source.Local{ID: source.GitHub, Impl: &Impl{}}
	out, err := source.Lookup(context.Background(), c, source.GitHub, source.LookupIn{Ref: source.Ref{Base: srv.URL(), Project: "example-org/example-recipe"}})
	if err != nil || out.Project != "Example-Org/example-recipe" || out.ID != "4242" {
		t.Fatalf("lookup: %+v %v", out, err)
	}
}

func TestParseURL(t *testing.T) {
	for _, u := range []string{
		"http://github.com/o/r/releases/download/v1.2.3/f.tar.gz",
		"https://example.com/o/r/releases/download/v1.2.3/f.tar.gz",
		"https://github.com/o/r/releases/latest/download/f.tar.gz",
		"https://github.com/o/r/releases/download/1.2.3/f.tar.gz",
		"https://github.com/o/r/releases/download/v1.2.3/f.zip",
		"https://github.com/o/../releases/download/v1.2.3/f.tar.gz",
		"https://github.com/.o/r/releases/download/v1.2.3/f.tar.gz",
		"https://github.com/o/r/releases/download/v1.2.3/f.tar.gz?x=1",
		"http://127.0.0.2:80/o/r/releases/download/v1.2.3/f.tar.gz",
		"http://127.0.0.1:80@example.com/o/r/releases/download/v1.2.3/f.tar.gz",
	} {
		if _, ok := ParseURL(u); ok {
			t.Errorf("ParseURL(%q) passed", u)
		}
	}
	f, ok := ParseURL("https://github.com/example-org/example-recipe/releases/download/v1.2.3/x_1.2.3.tar.gz")
	if !ok || f.Ref.Base != Base || f.Ref.Project != "example-org/example-recipe" || f.Version != "1.2.3" || f.Name != "x_1.2.3.tar.gz" {
		t.Fatalf("%+v %v", f, ok)
	}
	if URL(f.Ref, f.Version, f.Name) != "https://github.com/example-org/example-recipe/releases/download/v1.2.3/x_1.2.3.tar.gz" {
		t.Fatal(URL(f.Ref, f.Version, f.Name))
	}
}

// A redirect away from HTTPS is refused, as GitHub only sends a release
// file to its storage over HTTPS.
func TestRedirectToHTTPIsRefused(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("evil")) }))
	defer plain.Close()
	redirect := strings.Replace(plain.URL, "127.0.0.1", "localhost", 1) + "/x"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		http.Redirect(w, q, redirect, http.StatusFound)
	}))
	defer srv.Close()
	c := source.Local{ID: source.GitHub, Impl: &Impl{}}
	_, err := source.Fetch(context.Background(), c, source.GitHub, uint32(os.Geteuid()), source.FetchIn{Ref: source.Ref{Base: srv.URL, Project: "o/r"}, Version: "1.2.3", Name: "f.tar.gz", Max: 100})
	if err == nil || !strings.Contains(err.Error(), "not HTTPS") {
		t.Fatalf("a redirect to http: %v", err)
	}
}

// A release that is a draft or a pre-release, or whose tag is another
// version, is refused; a file name pullgate cannot use is left out.
func TestResolveDenies(t *testing.T) {
	body := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
	defer srv.Close()
	c := source.Local{ID: source.GitHub, Impl: &Impl{}}
	in := source.ResolveIn{Ref: source.Ref{Base: srv.URL, Project: "o/r"}, Version: "1.2.3"}
	for name, b := range map[string]string{
		"draft":     `{"tag_name":"v1.2.3","draft":true,"assets":[]}`,
		"other tag": `{"tag_name":"v1.2.4","assets":[]}`,
		"no v":      `{"tag_name":"1.2.3","assets":[]}`,
		"not JSON":  `<html>`,
	} {
		body = b
		if _, err := source.Resolve(context.Background(), c, source.GitHub, in); err == nil {
			t.Errorf("%s: resolved", name)
		}
	}
	// A pre-release is found by its exact version, never as the newest.
	body = `{"tag_name":"v1.2.3","prerelease":true,"assets":[{"name":"a.tar.gz"}]}`
	if _, err := source.Resolve(context.Background(), c, source.GitHub, in); err != nil {
		t.Errorf("a pre-release by its version: %v", err)
	}
	if _, err := source.Resolve(context.Background(), c, source.GitHub, source.ResolveIn{Ref: in.Ref, Version: source.Latest}); err == nil {
		t.Error("a pre-release as the newest release")
	}
	body = `{"tag_name":"v1.2.3","assets":[{"name":"a.tar.gz"},{"name":"../evil"},{"name":".hidden"},{"name":"a.tar.gz"},{"name":"pullgate_1.2.3.sigstore.json"}]}`
	out, err := source.Resolve(context.Background(), c, source.GitHub, in)
	if err != nil || len(out.Files) != 2 || out.Evidence["a.tar.gz"] != "pullgate_1.2.3.sigstore.json" {
		t.Fatalf("resolve: %+v %v", out, err)
	}
}

// A direct call (not through Serve) checks the base too: plain http to
// any host but 127.0.0.1 is refused.
func TestDirectCallChecksTheBase(t *testing.T) {
	i := &Impl{}
	in := source.FetchIn{Ref: source.Ref{Base: "http://git.example.com", Project: "o/r"}, Version: "1.2.3", Name: "f.tar.gz", Dir: t.TempDir(), Max: 10}
	if _, err := i.Fetch(context.Background(), in); err == nil {
		t.Fatal("plain http to another host")
	}
	if _, err := i.Resolve(context.Background(), source.ResolveIn{Ref: in.Ref, Version: "1.2.3"}); err == nil {
		t.Fatal("plain http to another host")
	}
}

// The proxy of the environment: never used without Proxy, and never for
// the test server on 127.0.0.1, even with Proxy (pullgate update).
func TestProxy(t *testing.T) {
	hits := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		http.Error(w, "proxy", http.StatusBadGateway)
	}))
	defer proxy.Close()
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		t.Setenv(k, proxy.URL)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	srv := sourcetest.NewServer(t, sourcetest.GitHub, "example-org/example-recipe")
	srv.Publish("1.2.3", map[string][]byte{"a.tar.gz": []byte("a")})
	for _, p := range []bool{false, true} {
		c := source.Local{ID: source.GitHub, Impl: &Impl{Proxy: p}}
		if _, err := source.Resolve(context.Background(), c, source.GitHub, source.ResolveIn{Ref: srv.Ref(), Version: "1.2.3"}); err != nil {
			t.Fatalf("Proxy %v: %v", p, err)
		}
	}
	if hits != 0 {
		t.Fatalf("the proxy was used %d times", hits)
	}
	if (&Impl{}).client(false).Transport.(*http.Transport).Proxy != nil {
		t.Fatal("a proxy without Proxy")
	}
	if (&Impl{Proxy: true}).client(false).Transport.(*http.Transport).Proxy == nil {
		t.Fatal("no proxy with Proxy")
	}
}

// envProxy picks the proxy as curl does: the lowercase names first.
func TestEnvProxy(t *testing.T) {
	req := func(u string) *http.Request {
		r, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, tt := range []struct {
		name string
		env  map[string]string
		url  string
		want string
	}{
		{"lowercase first", map[string]string{"https_proxy": "http://good.example:3128", "HTTPS_PROXY": "http://stale.example:1"}, "https://github.com/x", "http://good.example:3128"},
		{"uppercase alone", map[string]string{"HTTPS_PROXY": "proxy.example:3128"}, "https://github.com/x", "http://proxy.example:3128"},
		{"no proxy", map[string]string{}, "https://github.com/x", ""},
		{"socks5h", map[string]string{"https_proxy": "socks5h://s.example:1080"}, "https://github.com/x", "socks5h://s.example:1080"},
		{"all_proxy last", map[string]string{"ALL_PROXY": "http://all.example:3128"}, "https://github.com/x", "http://all.example:3128"},
		{"https_proxy before all_proxy", map[string]string{"HTTPS_PROXY": "http://p.example:1", "all_proxy": "http://all.example:3128"}, "https://github.com/x", "http://p.example:1"},
		{"no_proxy lowercase first", map[string]string{"https_proxy": "http://p.example:1", "no_proxy": "github.com", "NO_PROXY": "other.example"}, "https://api.github.com/x", ""},
		{"no_proxy other host", map[string]string{"https_proxy": "http://p.example:1", "no_proxy": "example.org"}, "https://github.com/x", "http://p.example:1"},
		{"no_proxy star", map[string]string{"https_proxy": "http://p.example:1", "NO_PROXY": "*"}, "https://github.com/x", ""},
		{"no_proxy is not a suffix of a word", map[string]string{"https_proxy": "http://p.example:1", "no_proxy": "hub.com"}, "https://github.com/x", "http://p.example:1"},
		{"loopback", map[string]string{"https_proxy": "http://p.example:1"}, "https://127.0.0.1:8443/x", ""},
		{"plain http", map[string]string{"https_proxy": "http://p.example:1"}, "http://127.0.0.1:8080/x", ""},
	} {
		got, err := envProxy(func(k string) string { return tt.env[k] })(req(tt.url))
		if err != nil || (got == nil) != (tt.want == "") || (got != nil && got.String() != tt.want) {
			t.Errorf("%s: %v %v, want %q", tt.name, got, err, tt.want)
		}
	}
	for _, good := range []string{"proxy.example:3128", "http://u:p%40x@proxy.example:3128/", "socks5h://proxy.example:1080", "http://[::1]:3128",
		"http://proxy_1.example", "http://192.0.2.1:65535", "https://u@proxy.example:443", "http://прокси.example:3128",
		"http://ftp.example:3128", "ftpproxy.example:3128", "http://[fe80::1%25example0]:3128", "http://u:p%7F@proxy.example:3128", "http://प्रॉक्सी.example:3128"} {
		if ProxyURL(good) == nil {
			t.Errorf("%q is refused", good)
		}
	}
	// A value that is no plain proxy URL is an error, never a direct
	// connection, and never a proxy with a part of the login as its host.
	// The error names the variable and does not show the value.
	for _, name := range []string{"https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY"} {
		for _, bad := range []string{"ftp://made-up-user:12@proxy.example", "http://made-up-user:12/34@proxy.example:3128", "made-up-user:12/34@proxy.example:3128",
			"http://made-up-user:12?4@proxy.example:1", "http://made-up-user:12?@proxy.example:1", "http://made-up-user:12#4@proxy.example:1", "http://made-up-user:p%zz@proxy.example:1",
			"http://made-up-user:12\\34@proxy.example:1", "http://made-up-user:12:3128", "http://proxy.example:3128/made-up-user", "http://:3128", "http://",
			// Go takes these, and curl does not: it prints them, or goes out
			// with no proxy.
			"http://made-up-user:p@12@proxy.example:1", "socks5h://made-up-user:p12:1080", "http://made-up-user:p%0012@proxy.example:1", "http://made-up-user%0a:p@proxy.example:1",
			"made-up-user:p12@ftp.example:3128", "made-up-user:p12@SMTP.example:3128", "made-up-user:p12@proxy.example:", "http://proxy.example:",
			"http://made-up-user;p,proxy.example:1", "http://made-up-user：p＠proxy.example:1", "http://[made-up-user]:1", "http://made-up-user:p12@[fe80::1%25abcdefghijklmnop]:1",
			"http://proxy.example:70000", "http://proxy.example:0"} {
			got, err := envProxy(func(k string) string {
				if k == name {
					return bad
				}
				return ""
			})(req("https://github.com/x"))
			if got != nil || !errors.Is(err, BadProxy{Name: name}) || strings.Contains(err.Error(), "made-up-user") || strings.Contains(err.Error(), "12") {
				t.Errorf("%s=%q: %v, %v", name, bad, got, err)
			}
		}
	}
}

// The error of a refused CONNECT has the status of the proxy and not its
// text: that text could hold the login that the request has.
func TestProxyAnswerIsNotShown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = c.Write([]byte("HTTP/1.1 407 bad " + r.Header.Get("Proxy-Authorization") + "\r\n\r\n"))
	}))
	defer srv.Close()
	for _, k := range []string{"HTTPS_PROXY", "all_proxy", "ALL_PROXY", "no_proxy", "NO_PROXY"} {
		t.Setenv(k, "")
	}
	t.Setenv("https_proxy", "http://made-up-user:made-up-pass@"+strings.TrimPrefix(srv.URL, "http://"))
	resp, err := (&Impl{Proxy: true}).get(context.Background(), false, "https://github.com/x", 10, "")
	if err == nil {
		_ = resp.Body.Close()
	}
	login := base64.StdEncoding.EncodeToString([]byte("made-up-user:made-up-pass"))
	if err == nil || !strings.Contains(err.Error(), "the proxy answered HTTP 407") || strings.Contains(err.Error(), login) || strings.Contains(err.Error(), "made-up") {
		t.Fatalf("got %v", err)
	}
}
