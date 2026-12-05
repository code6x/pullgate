package verify_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/verify"
	"github.com/code6x/pullgate/internal/verify/verifytest"
)

var sum = strings.Repeat("ab", 32)

func TestPolicyNormal(t *testing.T) {
	good := verifytest.GitHubPolicy
	p, err := good.Normal()
	if err != nil || p.Issuer != verify.GitHubIssuer {
		t.Fatalf("Normal = %+v, %v", p, err)
	}
	if _, err := verifytest.KeylessPolicy.Normal(); err != nil {
		t.Fatal(err)
	}
	bad := map[string]func(p *verify.Policy){
		"no profile":         func(p *verify.Policy) { p.Profile = "" },
		"unknown profile":    func(p *verify.Policy) { p.Profile = "trust-me" },
		"no repository":      func(p *verify.Policy) { p.Repository = "" },
		"repository no repo": func(p *verify.Policy) { p.Repository = "owner" },
		"repository path":    func(p *verify.Policy) { p.Repository = "o/r/x" },
		"workflow elsewhere": func(p *verify.Policy) { p.Workflow = "release.yml" },
		"workflow up":        func(p *verify.Policy) { p.Workflow = ".github/workflows/../x.yml" },
		"ref not a ref":      func(p *verify.Policy) { p.Ref = "main" },
		"ref with dots":      func(p *verify.Policy) { p.Ref = "refs/heads/a/../b" },
		"ref with @":         func(p *verify.Policy) { p.Ref = "refs/heads/a@b" },
		"repository id text": func(p *verify.Policy) { p.RepositoryID = "abc" },
		"identity set":       func(p *verify.Policy) { p.Identity = "https://x" },
		"http issuer":        func(p *verify.Policy) { p.Issuer = "http://token.example.com" },
		"issuer no host":     func(p *verify.Policy) { p.Issuer = "https://" },
		"other issuer":       func(p *verify.Policy) { p.Issuer = "https://token.example.com" },
		"issuer with user":   func(p *verify.Policy) { p.Issuer = "https://u@token.example.com" },
		"issuer port only":   func(p *verify.Policy) { p.Issuer = "https://:443" },
		"issuer empty query": func(p *verify.Policy) { p.Issuer = "https://token.example.com?" },
		"issuer fragment":    func(p *verify.Policy) { p.Issuer = "https://token.example.com#" },
	}
	for name, f := range bad {
		p := good
		f(&p)
		if _, err := p.Normal(); err == nil {
			t.Errorf("%s: the policy was accepted", name)
		}
	}
	kbad := map[string]func(p *verify.Policy){
		"http issuer":  func(p *verify.Policy) { p.Issuer = "http://gitlab.example.com" },
		"no identity":  func(p *verify.Policy) { p.Identity = "" },
		"a repository": func(p *verify.Policy) { p.Repository = "o/r" },
		"a workflow":   func(p *verify.Policy) { p.Workflow = ".github/workflows/x.yml" },
		"a ref":        func(p *verify.Policy) { p.Ref = "refs/heads/main" },
		"a repo ID":    func(p *verify.Policy) { p.RepositoryID = "1" },
		"empty issuer": func(p *verify.Policy) { p.Issuer = "" },
	}
	for name, f := range kbad {
		p := verifytest.KeylessPolicy
		f(&p)
		if _, err := p.Normal(); err == nil {
			t.Errorf("keyless %s: the policy was accepted", name)
		}
	}
}

func TestCheck(t *testing.T) {
	p := verifytest.GitHubPolicy
	c := verifytest.GitHubClaims(p, "f.tar.gz", sum)
	if err := verify.Check(p, "f.tar.gz", sum, c); err != nil {
		t.Fatal(err)
	}
	// Upper-case hex from a tool is the same SHA-256.
	c2 := c
	c2.SubjectSHA256 = strings.ToUpper(sum)
	if err := verify.Check(p, "f.tar.gz", sum, c2); err != nil {
		t.Fatal(err)
	}
	// A policy without a repository ID does not check it.
	p2 := p
	p2.RepositoryID = ""
	c3 := c
	c3.RepositoryID = "999"
	if err := verify.Check(p2, "f.tar.gz", sum, c3); err != nil {
		t.Fatal(err)
	}
	// The repository is compared in its exact case.
	c5 := c
	c5.Repository = strings.ToUpper(c.Repository)
	if err := verify.Check(p, "f.tar.gz", sum, c5); err == nil {
		t.Fatal("a repository in another case passed")
	}
	// Empty claims are never enough.
	if err := verify.Check(p, "f.tar.gz", sum, verify.Claims{}); err == nil {
		t.Fatal("empty claims passed")
	}
	// A SHA-256 that is not hex is refused, even when it matches.
	if err := verify.Check(p, "f.tar.gz", "zz", verifytest.GitHubClaims(p, "f.tar.gz", "zz")); err == nil {
		t.Fatal("a SHA-256 that is not hex passed")
	}
	// A claim with a newline does not reach the error as a new line.
	c4 := c
	c4.Repository = "o/r\nfake line"
	if err := verify.Check(p, "f.tar.gz", sum, c4); err == nil || strings.Contains(err.Error(), "\n") {
		t.Fatalf("err = %q", err)
	}
	k := verifytest.KeylessPolicy
	if err := verify.Check(k, "f.tar.gz", sum, verifytest.KeylessClaims(k, "f.tar.gz", sum)); err != nil {
		t.Fatal(err)
	}
}

// lying is a verifier that says ok with the claims it is given.
type lying struct {
	out verify.Out
}

func (l *lying) Describe() plugin.Description {
	return plugin.Description{ID: "example.tools/verify-lie", Contract: verify.Type, ContractVersion: verify.ContractVersion,
		Operations: []string{plugin.Describe, verify.OpVerify}, Can: []string{verify.ProfileGitHub}}
}

func (l *lying) Verify(context.Context, verify.In) verify.Out { return l.out }

func in() verify.In {
	return verify.In{File: "/x/f.tar.gz", Name: "f.tar.gz", SHA256: sum, Evidence: "/x/b.json", Policy: verifytest.GitHubPolicy}
}

func TestVerifyNeverTrustsAnOKAlone(t *testing.T) {
	p := verifytest.GitHubPolicy
	good := verifytest.GitHubClaims(p, "f.tar.gz", sum)
	if _, err := verify.Verify(context.Background(), verifytest.Serve{Impl: &lying{verify.Out{OK: true, Claims: good}}}, "example.tools/verify-lie", in()); err != nil {
		t.Fatal(err)
	}
	bad := good
	bad.Runner = "self-hosted"
	for name, out := range map[string]verify.Out{
		"ok with bad claims":  {OK: true, Claims: bad},
		"ok without claims":   {OK: true},
		"not ok, good claims": {Claims: good, Reason: "no"},
	} {
		_, err := verify.Verify(context.Background(), verifytest.Serve{Impl: &lying{out}}, "example.tools/verify-lie", in())
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A bad policy is refused before any call.
	i := in()
	i.Policy.Workflow = "x"
	if _, err := verify.Verify(context.Background(), failCaller{}, "example.tools/verify-lie", i); err == nil || !strings.Contains(err.Error(), "policy") {
		t.Fatalf("err = %v", err)
	}
	if _, err := verify.Verify(context.Background(), failCaller{}, "example.tools/verify-lie", in()); err == nil {
		t.Fatal("a failed call was accepted")
	}
}

// another answers describe as another plugin.
type another struct {
	lying
	d plugin.Description
}

func (a *another) Describe() plugin.Description { return a.d }

func TestVerifyChecksDescribe(t *testing.T) {
	good := verifytest.GitHubClaims(verifytest.GitHubPolicy, "f.tar.gz", sum)
	base := (&lying{}).Describe()
	for name, f := range map[string]func(d *plugin.Description){
		"no profile":    func(d *plugin.Description) { d.Can = []string{verify.ProfileKeyless} },
		"no can":        func(d *plugin.Description) { d.Can = nil },
		"other version": func(d *plugin.Description) { d.ContractVersion = 2 },
		"other type":    func(d *plugin.Description) { d.Contract = "sink" },
		"other id":      func(d *plugin.Description) { d.ID = "example.tools/verify-other" },
		"no verify op":  func(d *plugin.Description) { d.Operations = []string{plugin.Describe} },
	} {
		d := base
		f(&d)
		a := &another{lying{verify.Out{OK: true, Claims: good}}, d}
		if _, err := verify.Verify(context.Background(), verifytest.Serve{Impl: a}, "example.tools/verify-lie", in()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestVerifyRefusesBadInput(t *testing.T) {
	ok := verifytest.Serve{Impl: &lying{verify.Out{OK: true, Claims: verifytest.GitHubClaims(verifytest.GitHubPolicy, "f.tar.gz", sum)}}}
	for name, f := range map[string]func(i *verify.In){
		"relative file":     func(i *verify.In) { i.File = "f.tar.gz" },
		"option file":       func(i *verify.In) { i.File = "--bundle-from-oci" },
		"oci file":          func(i *verify.In) { i.File = "oci://registry.example.com/x" },
		"unclean file":      func(i *verify.In) { i.File = "/x/../x/f.tar.gz" },
		"relative evidence": func(i *verify.In) { i.Evidence = "-R=o/r" },
		"empty name":        func(i *verify.In) { i.Name = "" },
		"name with slash":   func(i *verify.In) { i.Name = "a/f.tar.gz" },
		"name with newline": func(i *verify.In) { i.Name = "f\nx" },
		"bad sha":           func(i *verify.In) { i.SHA256 = "abc" },
	} {
		i := in()
		f(&i)
		if _, err := verify.Verify(context.Background(), ok, "example.tools/verify-lie", i); err == nil {
			t.Errorf("%s: Verify accepted", name)
		}
		var out verify.Out
		if err := ok.Call(context.Background(), "example.tools/verify-lie", verify.OpVerify, i, &out); err == nil {
			t.Errorf("%s: Serve accepted", name)
		}
	}
}

type failCaller struct{}

func (failCaller) Call(context.Context, string, string, any, any) error {
	return errors.New("timed out")
}

func TestServeRefusesBadRequests(t *testing.T) {
	impl := &lying{verify.Out{OK: true}}
	for name, req := range map[string]string{
		"not json":       `nope`,
		"two values":     `{"contract":"verifier","contract_version":1,"op":"verify","data":{}} {}`,
		"wrong contract": `{"contract":"sink","contract_version":1,"op":"verify","data":{}}`,
		"wrong version":  `{"contract":"verifier","contract_version":2,"op":"verify","data":{}}`,
		"other op":       `{"contract":"verifier","contract_version":1,"op":"describe"}`,
		"no data":        `{"contract":"verifier","contract_version":1,"op":"verify"}`,
		"no file":        `{"contract":"verifier","contract_version":1,"op":"verify","data":{"name":"f","sha256":"` + sum + `","evidence":"/b","policy":{"profile":"keyless","issuer":"https://i","identity":"x"}}}`,
		"bad sha":        `{"contract":"verifier","contract_version":1,"op":"verify","data":{"file":"/f","name":"f","sha256":"x","evidence":"/b","policy":{"profile":"keyless","issuer":"https://i","identity":"x"}}}`,
		"bad policy":     `{"contract":"verifier","contract_version":1,"op":"verify","data":{"file":"/f","name":"f","sha256":"` + sum + `","evidence":"/b","policy":{"profile":"none"}}}`,
	} {
		var out, errOut bytes.Buffer
		if code := verify.Serve(context.Background(), impl, verify.OpVerify, strings.NewReader(req), &out, &errOut); code == 0 || out.Len() != 0 {
			t.Errorf("%s: exit %d, out %q", name, code, out.String())
		}
	}
	var out, errOut bytes.Buffer
	if code := verify.Serve(context.Background(), impl, "publish", strings.NewReader(`{"contract":"verifier","contract_version":1,"op":"publish"}`), &out, &errOut); code == 0 {
		t.Error("an unknown op was served")
	}
}

func TestBuiltin(t *testing.T) {
	var found bool
	for _, e := range plugin.Builtins {
		if e.ID == verify.GH {
			found = true
			if e.Type != verify.Type || e.SHA256 != plugin.SelfSHA || e.User != verify.DefaultUser || e.Timeout.Duration != verify.BuiltinTimeout {
				t.Fatalf("builtin = %+v", e)
			}
		}
	}
	if !found {
		t.Fatal("verify-gh is not a builtin")
	}
}

func (failCaller) DescribeCheck(context.Context, string) (*plugin.Description, error) {
	return nil, errors.New("timed out")
}

// failVerify passes describe, and answers verify with ok and good claims
// but an error too (for example a timeout after the output).
type failVerify struct{ verifytest.Serve }

func (f failVerify) Call(ctx context.Context, id, op string, in, out any) error {
	if op == verify.OpVerify {
		*(out.(*verify.Out)) = verify.Out{OK: true, Claims: verifytest.GitHubClaims(verifytest.GitHubPolicy, "f.tar.gz", sum)}
		return errors.New("timed out")
	}
	return f.Serve.Call(ctx, id, op, in, out)
}

func (f failVerify) DescribeCheck(ctx context.Context, id string) (*plugin.Description, error) {
	return f.Serve.DescribeCheck(ctx, id)
}

func TestVerifyRefusesAnErrorWithOK(t *testing.T) {
	c := failVerify{verifytest.Serve{Impl: &lying{}}}
	if _, err := verify.Verify(context.Background(), c, "example.tools/verify-lie", in()); err == nil {
		t.Fatal("an ok with an error of the call was accepted")
	}
}

func TestCheckCatalog(t *testing.T) {
	lookup := func(name string) (int, int, error) {
		switch name {
		case "root":
			return 0, 0, nil
		case "pullgate-verify":
			return 990, 990, nil
		case "pullgate-listen":
			return 991, 991, nil
		}
		return 0, 0, errors.New("no such user")
	}
	rules := plugin.Rules{ListenerUser: "pullgate-listen", Lookup: lookup}
	root := verify.Builtin("verify-gh")
	other := verify.Builtin("verify-other")
	other.User = "pullgate-verify"
	listen := verify.Builtin("verify-listen")
	listen.User = "pullgate-listen"
	missing := verify.Builtin("verify-missing")
	missing.User = "nobody-here"
	cat := &plugin.Catalog{Path: "/etc/pullgate/plugins.toml", Plugins: []plugin.Entry{root, other, listen, missing,
		{ID: "example.tools/sink-x", Type: "sink", User: "root"}}}
	if err := verify.CheckCatalog(cat, rules, verify.GH); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{
		verify.Owner + "verify-other":   "not root",
		verify.Owner + "verify-listen":  "listener user",
		verify.Owner + "verify-missing": "nobody-here",
		"example.tools/sink-x":          "not a verifier",
		"example.tools/verify-none":     "not in the catalog",
	} {
		if err := verify.CheckCatalog(cat, rules, id); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", id, err, want)
		}
	}
}

func TestLocalDescribeCheck(t *testing.T) {
	good := &lying{}
	l := verify.Local{ID: "example.tools/verify-lie", Impl: good}
	if _, err := l.DescribeCheck(context.Background(), "example.tools/verify-lie"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.DescribeCheck(context.Background(), "example.tools/verify-other"); err == nil {
		t.Error("another ID passed")
	}
	base := good.Describe()
	for name, f := range map[string]func(d *plugin.Description){
		"other contract": func(d *plugin.Description) { d.Contract = "sink" },
		"other version":  func(d *plugin.Description) { d.ContractVersion = 9 },
		"no verify op":   func(d *plugin.Description) { d.Operations = []string{plugin.Describe} },
		"other id":       func(d *plugin.Description) { d.ID = "example.tools/x" },
	} {
		d := base
		f(&d)
		l := verify.Local{ID: "example.tools/verify-lie", Impl: &another{lying{}, d}}
		if _, err := l.DescribeCheck(context.Background(), "example.tools/verify-lie"); err == nil {
			t.Errorf("%s: passed", name)
		}
	}
}

// cancelCaller cancels the context during verify, and still answers ok
// with good claims: a late answer.
type cancelCaller struct {
	verifytest.Serve
	cancel context.CancelFunc
}

func (c cancelCaller) Call(ctx context.Context, id, op string, in, out any) error {
	if op == verify.OpVerify {
		c.cancel()
		*(out.(*verify.Out)) = verify.Out{OK: true, Claims: verifytest.GitHubClaims(verifytest.GitHubPolicy, "f.tar.gz", sum)}
		return nil
	}
	return c.Serve.Call(ctx, id, op, in, out)
}

func (c cancelCaller) DescribeCheck(ctx context.Context, id string) (*plugin.Description, error) {
	return c.Serve.DescribeCheck(ctx, id)
}

func TestVerifyRefusesALateAnswer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := cancelCaller{verifytest.Serve{Impl: &lying{}}, cancel}
	if _, err := verify.Verify(ctx, c, "example.tools/verify-lie", in()); err == nil {
		t.Fatal("an ok after the cancel was accepted")
	}
}
