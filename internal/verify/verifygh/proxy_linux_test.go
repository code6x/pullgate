package verifygh

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/testgit"
	"github.com/code6x/pullgate/internal/verify"
	"github.com/code6x/pullgate/internal/verify/verifytest"
)

func TestProxyEnv(t *testing.T) {
	for _, tt := range []struct {
		name string
		env  map[string]string
		want []string
	}{
		{"none", map[string]string{"GH_TOKEN": "x", "SSL_CERT_FILE": "/x", "HTTP_PROXY": "http://cgi.example:1"}, nil},
		{"lower case first", map[string]string{"https_proxy": "http://a.example:1", "HTTPS_PROXY": "http://b.example:1", "no_proxy": "a", "NO_PROXY": "b"},
			[]string{"https_proxy=http://a.example:1", "no_proxy=a"}},
		{"upper case alone", map[string]string{"HTTPS_PROXY": "http://b.example:1", "NO_PROXY": "b"}, []string{"https_proxy=http://b.example:1", "no_proxy=b"}},
		{"all_proxy, which gh does not know", map[string]string{"ALL_PROXY": "http://c.example:1"}, []string{"https_proxy=http://c.example:1", "http_proxy=http://c.example:1"}},
		{"https_proxy before all_proxy", map[string]string{"https_proxy": "http://a.example:1", "http_proxy": "http://h.example:1", "all_proxy": "http://c.example:1"},
			[]string{"https_proxy=http://a.example:1", "http_proxy=http://h.example:1"}},
	} {
		if got, err := proxyEnv(func(k string) string { return tt.env[k] }); err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("%s: got %q, %v, want %q", tt.name, got, err, tt.want)
		}
	}
	for _, good := range []string{"proxy.example:3128", "http://u:p%40x@proxy.example:3128/", "socks5h://proxy.example:1080", "http://[::1]:3128"} {
		if !proxyURL(good) {
			t.Errorf("%q is refused", good)
		}
	}
}

// A proxy URL that Go cannot read, or reads in another way, never comes to
// gh, and the error does not show it.
func TestBadProxyIsRefused(t *testing.T) {
	for _, bad := range []string{"http://made-up-user:p%zz@proxy.example:1", "http://made-up-user:12/34@proxy.example:3128", "http://made-up-user:12?4@proxy.example:1",
		"http://made-up-user:12#4@proxy.example:1", "ftp://made-up-user@proxy.example:1", "http://"} {
		t.Setenv("https_proxy", bad)
		gh, dir := fakeGH(t, MinGH)
		out := (&Impl{OwnGroup: true, Proxy: true}).Verify(context.Background(), verify.In{Policy: verifytest.GitHubPolicy, Settings: settingsOf(gh)})
		if out.OK || !strings.Contains(out.Reason, "https_proxy is not a proxy URL") || strings.Contains(out.Reason, "made-up-user") {
			t.Errorf("%q: %+v", bad, out)
		}
		if _, err := os.Stat(filepath.Join(dir, "env")); err == nil {
			t.Errorf("%q: gh ran", bad)
		}
	}
}

// ghEnvOf is the environment that gh gets for attestation verify from i.
func ghEnvOf(t *testing.T, i *Impl) []string {
	t.Helper()
	gh, dir := fakeGH(t, MinGH)
	work := t.TempDir()
	f := filepath.Join(work, "recipe.tar.gz")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := "2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881"
	in := verify.In{File: f, Name: "recipe.tar.gz", SHA256: sum, Policy: verifytest.GitHubPolicy, Settings: settingsOf(gh),
		Evidence: bundle(t, t.TempDir(), verifytest.GitHubClaims(verifytest.GitHubPolicy, "recipe.tar.gz", sum))}
	if out := i.Verify(context.Background(), in); !out.OK {
		t.Fatalf("refused: %s", out.Reason)
	}
	b, err := os.ReadFile(filepath.Join(dir, "env"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for l := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		n, _, _ := strings.Cut(l, "=")
		if n != "PWD" && n != "SHLVL" && n != "_" { // the shell of the fake sets them
			names = append(names, n)
		}
	}
	slices.Sort(names)
	return names
}

// Only with Proxy does gh get the proxy, and never another variable of
// the caller.
func TestOnlyProxyGivesGHTheProxy(t *testing.T) {
	t.Setenv("https_proxy", "http://192.0.2.1:3128")
	t.Setenv("no_proxy", "internal.example")
	t.Setenv("GH_TOKEN", "made-up-token")
	t.Setenv("SSL_CERT_FILE", "/nonexistent")
	t.Setenv("LD_PRELOAD_TEST", "x")
	without := ghEnvOf(t, &Impl{OwnGroup: true})
	for _, n := range without {
		if strings.Contains(strings.ToLower(n), "proxy") {
			t.Fatalf("gh got %s without Proxy", n)
		}
	}
	want := append(slices.Clone(without), "https_proxy", "no_proxy")
	slices.Sort(want)
	if got := ghEnvOf(t, &Impl{OwnGroup: true, Proxy: true}); !slices.Equal(got, want) {
		t.Fatalf("with Proxy gh got %q, want %q", got, want)
	}
}

// The login of a proxy never comes into an error.
func TestErrorHidesTheProxyLogin(t *testing.T) {
	gh := filepath.Join(testgit.PrivateDir(t), "gh")
	if err := os.WriteFile(gh, []byte("#!/bin/sh\necho \"invalid proxy address $https_proxy: user made-up-user pass p@ss/word\" >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := run(context.Background(), true, []string{"https_proxy=http://made-up-user:p%40ss%2Fword@proxy.example:3128"}, gh, "attestation")
	if err == nil {
		t.Fatal("no error")
	}
	for _, s := range []string{"p%40ss", "p@ss", "made-up-user"} {
		if strings.Contains(err.Error(), s) {
			t.Fatalf("the error shows %q: %v", s, err)
		}
	}
	if !strings.Contains(err.Error(), "invalid proxy address [proxy login]") {
		t.Fatalf("err = %v", err)
	}
}

// TestHideProxyInOnePass: a login that is a word of the mark does not
// change the mark again.
func TestHideProxyInOnePass(t *testing.T) {
	got := hideProxy("lookup example.com: user proxy pass log", []string{"https_proxy=http://proxy:log@192.0.2.1:3128", "no_proxy=a@b"})
	if want := "lookup example.com: user [proxy login] pass [proxy login]"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
