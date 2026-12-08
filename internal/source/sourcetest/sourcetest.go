package sourcetest

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/source"
)

// Plugin is a source under test, with its fake server.
type Plugin struct {
	ID     string
	Impl   source.Impl
	Server *Server
	// Foreign is a ref the source does not serve; "" skips that case.
	Foreign source.Ref
}

// Run is the conformance suite. Every source that pullgate ships passes
// it: describe, resolve of a version and of the newest release, fetch
// of a file, and the refusals: an unknown release or file, a file over
// the limit, a link in the folder, bad JSON, a bad request, a ref the
// source does not serve, and a server that does not answer.
func Run(t *testing.T, p Plugin) {
	t.Helper()
	ctx := context.Background()
	c := source.Local{ID: p.ID, Impl: p.Impl}
	// The folders of the downloads are made here; each is removed.
	tmp := t.TempDir()
	if err := os.Chmod(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	uid := uint32(os.Geteuid()) //nolint:gosec // a uid
	gone := func(t *testing.T) {
		t.Helper()
		if ents, _ := os.ReadDir(tmp); len(ents) != 0 {
			t.Fatalf("left in the temporary folder: %v", ents)
		}
	}
	s := p.Server
	tarball := []byte("a tarball, version 1.2.3\n")
	s.Publish("1.2.3", map[string][]byte{"example_1.2.3.tar.gz": tarball})
	s.Publish("1.3.0", map[string][]byte{"example_1.3.0.tar.gz": []byte("a tarball, version 1.3.0\n")})
	ref := s.Ref()

	t.Run("describe", func(t *testing.T) {
		d, err := source.Describe(ctx, c, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		if d.Version == "" {
			t.Fatalf("no version: %+v", d)
		}
	})
	t.Run("resolve a version", func(t *testing.T) {
		out, err := source.Resolve(ctx, c, p.ID, source.ResolveIn{Ref: ref, Version: "1.2.3"})
		if err != nil {
			t.Fatal(err)
		}
		if out.Version != "1.2.3" || !out.Has("example_1.2.3.tar.gz") || !out.Has(source.SumsFile) || out.Evidence["example_1.2.3.tar.gz"] != "example_1.2.3.sigstore.json" {
			t.Fatalf("resolve: %+v", out)
		}
	})
	t.Run("resolve the newest release", func(t *testing.T) {
		out, err := source.Resolve(ctx, c, p.ID, source.ResolveIn{Ref: ref, Version: source.Latest})
		if err != nil {
			t.Fatal(err)
		}
		if out.Version != "1.3.0" || !out.Has("example_1.3.0.tar.gz") {
			t.Fatalf("resolve latest: %+v", out)
		}
	})
	t.Run("resolve an unknown release", func(t *testing.T) {
		if _, err := source.Resolve(ctx, c, p.ID, source.ResolveIn{Ref: ref, Version: "9.9.9"}); err == nil {
			t.Fatal("an unknown release was found")
		}
		other := ref
		other.Project = "example-org/other"
		if _, err := source.Resolve(ctx, c, p.ID, source.ResolveIn{Ref: other, Version: "1.2.3"}); err == nil {
			t.Fatal("a release of another project was found")
		}
	})
	t.Run("lookup", func(t *testing.T) {
		out, err := source.Lookup(ctx, c, p.ID, source.LookupIn{Ref: ref})
		if err != nil || !strings.EqualFold(out.Project, ref.Project) {
			t.Fatalf("lookup: %+v %v", out, err)
		}
	})
	t.Run("fetch", func(t *testing.T) {
		for range 2 { // the same file twice: the same bytes
			b, err := source.Fetch(ctx, c, p.ID, uid, fetchIn(ref, "1.2.3", "example_1.2.3.tar.gz", 1<<20))
			if err != nil || !bytes.Equal(b, tarball) {
				t.Fatalf("fetch: %q %v", b, err)
			}
		}
	})
	t.Run("fetch an unknown file", func(t *testing.T) {
		if _, err := source.Fetch(ctx, c, p.ID, uid, fetchIn(ref, "1.2.3", "other.tar.gz", 1<<20)); err == nil {
			t.Fatal("an unknown file was fetched")
		}
		gone(t)
	})
	t.Run("fetch a file over the limit", func(t *testing.T) {
		if _, err := source.Fetch(ctx, c, p.ID, uid, fetchIn(ref, "1.2.3", "example_1.2.3.tar.gz", 8)); err == nil {
			t.Fatal("a file over the limit was fetched")
		}
		gone(t)
	})
	t.Run("a link in the folder", func(t *testing.T) {
		in := fetchIn(ref, "1.2.3", "example_1.2.3.tar.gz", 1<<20)
		dir, err := source.NewDir(uid)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(dir) }()
		in.Dir = dir
		target := filepath.Join(t.TempDir(), "target")
		if err := os.Symlink(target, filepath.Join(in.Dir, in.Name)); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Impl.Fetch(ctx, in); err == nil {
			t.Fatal("the plugin wrote through a link")
		}
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Fatalf("the target of the link was written: %v", err)
		}
	})
	t.Run("bad JSON and bad requests", func(t *testing.T) {
		in := fetchIn(ref, "1.2.3", "example_1.2.3.tar.gz", 1<<20)
		in.Dir = "/tmp/x"
		good, _ := json.Marshal(in)
		req := func(op, data string) string {
			b, _ := json.Marshal(plugin.Request{Contract: source.Type, ContractVersion: source.ContractVersion, Op: op, PluginID: p.ID, Data: json.RawMessage(data)})
			return string(b)
		}
		for name, in := range map[string]struct{ op, stdin string }{
			"not JSON":           {source.OpFetch, "{"},
			"two values":         {source.OpFetch, req(source.OpFetch, string(good)) + "{}"},
			"no data":            {source.OpFetch, req(source.OpFetch, "")},
			"unknown key":        {source.OpResolve, req(source.OpResolve, `{"base":"`+ref.Base+`","project":"`+ref.Project+`","version":"1.2.3","evil":1}`)},
			"name with a slash":  {source.OpFetch, req(source.OpFetch, strings.Replace(string(good), "example_1.2.3.tar.gz", "../x.tar.gz", 1))},
			"relative dir":       {source.OpFetch, req(source.OpFetch, `{"base":"`+ref.Base+`","project":"`+ref.Project+`","version":"1.2.3","name":"a","dir":"tmp","max":10}`)},
			"no max":             {source.OpFetch, req(source.OpFetch, `{"base":"`+ref.Base+`","project":"`+ref.Project+`","version":"1.2.3","name":"a","dir":"/tmp/x","max":0}`)},
			"latest for fetch":   {source.OpFetch, req(source.OpFetch, `{"base":"`+ref.Base+`","project":"`+ref.Project+`","version":"latest","name":"a","dir":"/tmp/x","max":10}`)},
			"a project with ..":  {source.OpResolve, req(source.OpResolve, `{"base":"`+ref.Base+`","project":"a/../b","version":"1.2.3"}`)},
			"a base with a user": {source.OpResolve, req(source.OpResolve, `{"base":"https://user@example.com","project":"a/b","version":"1.2.3"}`)},
			"plain http":         {source.OpResolve, req(source.OpResolve, `{"base":"http://example.com","project":"a/b","version":"1.2.3"}`)},
			"another op":         {"evil", req("evil", "{}")},
			"another contract":   {source.OpFetch, strings.Replace(req(source.OpFetch, string(good)), `"source"`, `"sink"`, 1)},
		} {
			var out, errOut bytes.Buffer
			if code := source.Serve(ctx, p.Impl, in.op, strings.NewReader(in.stdin), &out, &errOut); code == 0 {
				t.Errorf("%s: exit 0: %s", name, out.String())
			}
		}
	})
	if p.Foreign.Base != "" {
		t.Run("a ref it does not serve", func(t *testing.T) {
			if _, err := source.Resolve(ctx, c, p.ID, source.ResolveIn{Ref: p.Foreign, Version: "1.2.3"}); err == nil {
				t.Fatal("a foreign ref was resolved")
			}
			if _, err := source.Fetch(ctx, c, p.ID, uid, fetchIn(p.Foreign, "1.2.3", "example_1.2.3.tar.gz", 1<<20)); err == nil {
				t.Fatal("a foreign ref was fetched")
			}
			gone(t)
		})
	}
	t.Run("a server that does not answer", func(t *testing.T) {
		s.Slow(true)
		defer s.Slow(false)
		tctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := source.Fetch(tctx, c, p.ID, uid, fetchIn(ref, "1.2.3", "example_1.2.3.tar.gz", 1<<20))
		if err == nil || time.Since(start) > 10*time.Second {
			t.Fatalf("a slow server: %v after %s", err, time.Since(start))
		}
		tctx2, cancel2 := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel2()
		if _, err := source.Resolve(tctx2, c, p.ID, source.ResolveIn{Ref: ref, Version: "1.2.3"}); err == nil {
			t.Fatal("a slow server resolved")
		}
	})
}

// fetchIn is a fetch; core sets its folder.
func fetchIn(ref source.Ref, version, name string, max int64) source.FetchIn {
	return source.FetchIn{Ref: ref, Version: version, Name: name, Max: max}
}
