package source

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/plugin"
)

// liar is a source whose answers core must refuse.
type liar struct {
	resolve ResolveOut
	lookup  LookupOut
	fetch   func(in FetchIn) error
	can     []string
}

func (l *liar) Describe() plugin.Description {
	return plugin.Description{ID: "example.tools/source-liar", Version: "1", Contract: Type, ContractVersion: ContractVersion,
		Operations: []string{plugin.Describe, OpLookup, OpResolve, OpFetch}, Can: l.can}
}
func (l *liar) Lookup(context.Context, LookupIn) (LookupOut, error)    { return l.lookup, nil }
func (l *liar) Resolve(context.Context, ResolveIn) (ResolveOut, error) { return l.resolve, nil }
func (l *liar) Fetch(_ context.Context, in FetchIn) (FetchOut, error) {
	err := l.fetch(in)
	fi, serr := os.Stat(filepath.Join(in.Dir, in.Name))
	if err == nil && serr == nil && fi.Size() == 4 {
		return FetchOut{Size: 4}, nil
	}

	return FetchOut{}, err
}

const liarID = "example.tools/source-liar"

var ref = Ref{Base: "https://git.example.com", Project: "example-org/example-recipe"}

func TestResolveAnswersAreChecked(t *testing.T) {
	ctx := context.Background()
	in := ResolveIn{Ref: ref, Version: "1.2.3"}
	for name, out := range map[string]ResolveOut{
		"another version":      {Version: "1.2.4", Files: []string{"a"}},
		"no version":           {Files: []string{"a"}},
		"a name with a slash":  {Version: "1.2.3", Files: []string{"../a"}},
		"a hidden name":        {Version: "1.2.3", Files: []string{".a"}},
		"a name twice":         {Version: "1.2.3", Files: []string{"a", "a"}},
		"evidence not a file":  {Version: "1.2.3", Files: []string{"a"}, Evidence: map[string]string{"a": "b"}},
		"evidence of no file":  {Version: "1.2.3", Files: []string{"b"}, Evidence: map[string]string{"a": "b"}},
		"evidence is the file": {Version: "1.2.3", Files: []string{"a"}, Evidence: map[string]string{"a": "a"}},
		"too many files":       {Version: "1.2.3", Files: many(maxFiles + 1)},
	} {
		if _, err := Resolve(ctx, Local{ID: liarID, Impl: &liar{resolve: out}}, liarID, in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// latest needs the source to say it can.
	l := &liar{resolve: ResolveOut{Version: "1.2.3", Files: []string{"a"}}}
	if _, err := Resolve(ctx, Local{ID: liarID, Impl: l}, liarID, ResolveIn{Ref: ref, Version: Latest}); err == nil || !strings.Contains(err.Error(), "cannot find the newest") {
		t.Fatalf("latest without %q: %v", CanLatest, err)
	}
	l.can = []string{CanLatest}
	if out, err := Resolve(ctx, Local{ID: liarID, Impl: l}, liarID, ResolveIn{Ref: ref, Version: Latest}); err != nil || out.Version != "1.2.3" {
		t.Fatalf("latest: %+v %v", out, err)
	}
}

func many(n int) []string {
	l := make([]string, n)
	for i := range l {
		l[i] = "f" + strings.Repeat("x", i%50) + string(rune('a'+i%26)) + "_" + itoa(i)
	}
	return l
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	s := ""
	for ; i > 0; i /= 10 {
		s = string(rune('0'+i%10)) + s
	}
	return s
}

func TestLookupAnswersAreChecked(t *testing.T) {
	for name, out := range map[string]LookupOut{
		"no project": {},
		"a bad path": {Project: "a/../b"},
		"a bad ID":   {Project: "a/b", ID: "1 2"},
		"a long ID":  {Project: "a/b", ID: strings.Repeat("1", 65)},
	} {
		if _, err := Lookup(context.Background(), Local{ID: liarID, Impl: &liar{lookup: out}}, liarID, LookupIn{Ref: ref}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Core reads only one regular file, at most max bytes, and removes the
// folder of the fetch in every case.
func TestFetchResultsAreChecked(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	if err := os.Chmod(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	uid := uint32(os.Geteuid())
	for name, fn := range map[string]func(in FetchIn) error{
		"nothing written": func(FetchIn) error { return nil },
		"a link":          func(in FetchIn) error { return os.Symlink(outside, filepath.Join(in.Dir, in.Name)) },
		"a folder":        func(in FetchIn) error { return os.Mkdir(filepath.Join(in.Dir, in.Name), 0o700) },
		"another name":    func(in FetchIn) error { return os.WriteFile(filepath.Join(in.Dir, "other"), []byte("x"), 0o600) },
		"two files": func(in FetchIn) error {
			_ = os.WriteFile(filepath.Join(in.Dir, "other"), []byte("x"), 0o600)
			return os.WriteFile(filepath.Join(in.Dir, in.Name), []byte("x"), 0o600)
		},
		"another size": func(in FetchIn) error {
			return os.WriteFile(filepath.Join(in.Dir, in.Name), []byte("x"), 0o600)
		},
		"over the limit": func(in FetchIn) error {
			return os.WriteFile(filepath.Join(in.Dir, in.Name), []byte(strings.Repeat("x", 11)), 0o600)
		},
		"a failure": func(FetchIn) error { return errors.New("no such file") },
	} {
		in := FetchIn{Ref: ref, Version: "1.2.3", Name: "a.tar.gz", Dir: "/etc", Max: 10}
		if b, err := Fetch(context.Background(), Local{ID: liarID, Impl: &liar{fetch: fn}}, liarID, uid, in); err == nil {
			t.Errorf("%s: accepted %q", name, b)
		}
		if ents, _ := os.ReadDir(tmp); len(ents) != 0 {
			t.Errorf("%s: left %v", name, ents)
		}
	}
	// The Dir of the caller is never used: core makes its own.
	in := FetchIn{Ref: ref, Version: "1.2.3", Name: "a.tar.gz", Dir: "/etc", Max: 10}
	b, err := Fetch(context.Background(), Local{ID: liarID, Impl: &liar{fetch: func(in FetchIn) error {
		if !strings.HasPrefix(in.Dir, tmp+"/pullgate-source-") {
			return errors.New("not core's folder: " + in.Dir)
		}
		_, err := WriteNew(in.Dir, in.Name, strings.NewReader("good"), in.Max)
		return err
	}}}, liarID, uid, in)
	if err != nil || string(b) != "good" {
		t.Fatalf("fetch: %q %v", b, err)
	}
}

func TestValidProject(t *testing.T) {
	for p, want := range map[string]bool{"o/r": true, "o/-r": true, "-o/r": false, "o/.r": false, "o/..": false, "a/b/c/d": true, "a/b/c/d/e": false, "": false, "o//r": false} {
		if ValidProject(p) != want {
			t.Errorf("ValidProject(%q) = %v", p, !want)
		}
	}
}

func TestCheckBase(t *testing.T) {
	for _, b := range []string{"https://git.example.com", "https://git.example.com:8443/releases", "http://127.0.0.1:8080", "https://git.example.com/a/b"} {
		if err := CheckBase(b); err != nil {
			t.Errorf("%s: %v", b, err)
		}
	}
	if err := CheckBase("https://user:hunter2@git.example.com"); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("a base with a password: %v", err)
	}
	for _, b := range []string{"", "git.example.com", "http://git.example.com", "http://127.0.0.1", "http://127.0.0.2:80", "https://u@git.example.com",
		"https://git.example.com/", "https://git.example.com?x", "https://git.example.com#x", "https://git.example.com/a/../b",
		"https://git.example.com/a b", "ftp://git.example.com", "https://:443", "https://git.example.com/.x", "file:///etc"} {
		if err := CheckBase(b); err == nil {
			t.Errorf("%q passed", b)
		}
	}
}

func TestWriteNewRefusesAnExistingFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteNew(dir, "a", strings.NewReader("new"), 10); err == nil {
		t.Fatal("an existing file was written")
	}
	if _, err := WriteNew(dir, "b", strings.NewReader("12345678901"), 10); err == nil {
		t.Fatal("a file over the limit was written")
	}
	if _, err := os.Lstat(filepath.Join(dir, "b")); !os.IsNotExist(err) {
		t.Fatal("the file over the limit is left")
	}
	if _, err := WriteNew(dir, "../c", strings.NewReader("x"), 10); err == nil {
		t.Fatal("a path was written")
	}
}

func TestCheckCatalog(t *testing.T) {
	lookup := func(name string) (int, int, error) {
		switch name {
		case "root":
			return 0, 0, nil
		case "pullgate-source":
			return 990, 990, nil
		case "pullgate-listen":
			return 991, 991, nil
		}
		return 0, 0, errors.New("no such user")
	}
	rules := plugin.Rules{ListenerUser: "pullgate-listen", Lookup: lookup}
	root := Builtin("source-github")
	other := Builtin("source-other")
	other.User = "pullgate-source"
	split := Builtin("source-split")
	split.Users = map[string]string{OpFetch: "pullgate-source"}
	listen := Builtin("source-listen")
	listen.User = "pullgate-listen"
	cat := &plugin.Catalog{Path: "/etc/pullgate/plugins.toml", Plugins: []plugin.Entry{root, other, split, listen,
		{ID: "example.tools/sink-x", Type: "sink", User: "root"}}}
	if err := CheckCatalog(cat, rules, GitHub); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{
		Owner + "source-other":      "not root",
		Owner + "source-split":      "not root",
		Owner + "source-listen":     "listener user",
		"example.tools/sink-x":      "not a source",
		"example.tools/source-none": "not in the catalog",
	} {
		if err := CheckCatalog(cat, rules, id); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", id, err, want)
		}
	}
}

// Every operation of a source runs only for a plugin of the type source:
// a sink entry cannot be called with fetch.
func TestOpsAreOfTheContract(t *testing.T) {
	ct, ok := plugin.ContractOf(Type)
	if !ok || ct.Version != ContractVersion {
		t.Fatalf("contract: %+v %v", ct, ok)
	}
	for _, op := range []string{OpLookup, OpResolve, OpFetch} {
		if spec, ok := ct.Ops[op]; !ok || spec.ReadsCommit {
			t.Errorf("op %s: %+v %v", op, spec, ok)
		}
	}
	sink := plugin.Entry{ID: "example.tools/sink-x", Type: "sink", User: "root"}
	if _, err := sink.UserFor(OpFetch, plugin.Rules{SameUserOK: true}); err == nil {
		t.Fatal("a sink may be called with fetch")
	}
}

// A temporary folder that others can write without the sticky bit is
// refused before any call.
func TestFetchRefusesAnUnsafeTemporaryFolder(t *testing.T) {
	tmp := t.TempDir()
	if err := os.Chmod(tmp, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	called := false
	_, err := Fetch(context.Background(), Local{ID: liarID, Impl: &liar{fetch: func(FetchIn) error { called = true; return nil }}},
		liarID, uint32(os.Geteuid()), FetchIn{Ref: ref, Version: "1.2.3", Name: "a.tar.gz", Max: 10})
	if err == nil || called || !strings.Contains(err.Error(), "unset TMPDIR") {
		t.Fatalf("an unsafe TMPDIR: %v, called %v", err, called)
	}
}

func TestIsTest(t *testing.T) {
	for b, want := range map[string]bool{
		"http://127.0.0.1:8080":     true,
		"http://127.0.0.1":          false,
		"http://git.example.com":    false,
		"https://127.0.0.1:8080":    false,
		"http://127.0.0.1:80@x.org": false,
	} {
		if IsTest(b) != want {
			t.Errorf("IsTest(%q) = %v", b, !want)
		}
	}
}

// rawCaller answers fetch with raw JSON after it writes an empty file.
type rawCaller struct{ answer string }

func (r rawCaller) Call(_ context.Context, _ string, op string, in, out any) error {
	if op == OpFetch {
		fi := in.(FetchIn)
		if err := os.WriteFile(filepath.Join(fi.Dir, fi.Name), nil, 0o600); err != nil {
			return err
		}
	}
	return json.Unmarshal([]byte(r.answer), out)
}

func (r rawCaller) DescribeCheck(context.Context, string) (*plugin.Description, error) {
	d := (&liar{}).Describe()
	return &d, nil
}

// An answer of fetch with no size is refused, also for an empty file.
func TestFetchNeedsTheSize(t *testing.T) {
	tmp := t.TempDir()
	if err := os.Chmod(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	in := FetchIn{Ref: ref, Version: "1.2.3", Name: "a.tar.gz", Max: 10}
	for _, a := range []string{`{}`, `null`, `{"size":null}`} {
		if _, err := Fetch(context.Background(), rawCaller{a}, liarID, uint32(os.Geteuid()), in); err == nil {
			t.Errorf("%s: accepted", a)
		}
	}
	if b, err := Fetch(context.Background(), rawCaller{`{"size":0}`}, liarID, uint32(os.Geteuid()), in); err != nil || len(b) != 0 {
		t.Fatalf("an empty file of size 0: %q %v", b, err)
	}
}
