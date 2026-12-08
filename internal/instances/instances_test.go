package instances

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/source"
	"github.com/code6x/pullgate/internal/testgit"
)

const (
	sumA = "1111111111111111111111111111111111111111111111111111111111111111"
	sumB = "2222222222222222222222222222222222222222222222222222222222222222"
	urlA = "https://github.com/example-org/example-recipe/releases/download/v1.2.3/example_1.2.3_recipe.tar.gz"
	urlB = "https://github.com/example-org/example-recipe/releases/download/v1.3.0/example_1.3.0_recipe.tar.gz"
	urlX = "https://github.com/other-org/other-recipe/releases/download/v1.2.3/other_1.2.3_recipe.tar.gz"
)

func entry(name, url, sum string) string {
	return "[[instance]]\nname = \"" + name + "\"\nrecipe = \"" + url + "\"\nsha256 = \"" + sum + "\"\n\n"
}

func parse(t *testing.T, text string) *File {
	t.Helper()
	f, err := Parse([]byte(text))
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, text)
	}
	return f
}

func view() *View {
	return &View{
		Manager:   "manager",
		Allow:     []config.Allow{{Repo: "example-org/example-recipe", SignerWorkflow: config.DefaultSignerWorkflow, MinVersion: "1.2.0"}},
		Managed:   []string{"managed-app"},
		Instances: []string{"by-hand", "managed-app", "manager"},
		Records:   map[string]Added{"managed-app": {URL: urlA, SHA256: sumA, Instance: "example"}},
	}
}

func TestParseRefuses(t *testing.T) {
	for name, tc := range map[string]struct{ text, want string }{
		"not TOML":        {"[[instance]\n", "does not parse"},
		"unknown key":     {entry("example-app", urlA, sumA) + "extra = 1\n", "unknown key"},
		"allow in repo":   {"allow = [{ repo = \"other-org/other-recipe\" }]\n" + entry("example-app", urlA, sumA), "unknown key \"allow\""},
		"key not lower":   {"[[instance]]\nName = \"example-app\"\n", "lower case"},
		"bad name":        {entry("Example_App", urlA, sumA), "not an instance name"},
		"twice":           {entry("example-app", urlA, sumA) + entry("example-app", urlB, sumB), "given twice"},
		"short sha":       {entry("example-app", urlA, "abc"), "64 hex digits"},
		"upper sha":       {entry("example-app", urlA, strings.Repeat("AB", 32)), "64 hex digits"},
		"bad url":         {entry("example-app", "https://example.com/x.tar.gz", sumA), "recipe"},
		"bad recipe inst": {entry("example-app", urlA, sumA) + "recipe_instance = \"Bad Name\"\n", "recipe_instance"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.text)); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "Fix") && name != "bad url" {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestDecideAddsOneNewEntry(t *testing.T) {
	p, err := Decide(&File{}, parse(t, "# the host repo\n"+entry("example-app", urlA, sumA)+"recipe_instance = \"example\"\n"), view())
	if err != nil {
		t.Fatal(err)
	}
	if p.Add == nil || p.Add.Name != "example-app" || p.Add.RecipeInstance != "example" || p.Allow.SignerWorkflow != config.DefaultSignerWorkflow {
		t.Fatalf("plan: %+v", p)
	}
	if w := p.Warning(); w != "add example-app: example-org/example-recipe v1.2.3 (its setup and apply run as root)" {
		t.Fatalf("warning: %q", w)
	}
}

// Only entries that are new since the applied commit are acted on.
func TestDecideOnlyNewEntries(t *testing.T) {
	old := parse(t, entry("managed-app", urlA, sumA))
	p, err := Decide(old, parse(t, entry("managed-app", urlA, sumA)+entry("example-app", urlB, sumB)), view())
	if err != nil || p.Add == nil || p.Add.Name != "example-app" {
		t.Fatalf("plan %+v, %v", p, err)
	}
	// The same entries again (a comment changed): nothing.
	p, err = Decide(old, parse(t, "# a comment\n"+entry("managed-app", urlA, sumA)), view())
	if err != nil || !p.Empty() {
		t.Fatalf("plan %+v, %v", p, err)
	}
}

func TestDecideRefuses(t *testing.T) {
	v := view()
	for name, tc := range map[string]struct {
		old, cur string
		edit     func(*View)
		want     string
	}{
		"two new entries":           {"", entry("one", urlA, sumA) + entry("two", urlA, sumA), nil, "2 new entries"},
		"a changed url":             {entry("managed-app", urlA, sumA), entry("managed-app", urlB, sumA), nil, "changed"},
		"a changed sha":             {entry("managed-app", urlA, sumA), entry("managed-app", urlA, sumB), nil, "changed"},
		"a changed recipe inst":     {entry("managed-app", urlA, sumA), entry("managed-app", urlA, sumA) + "recipe_instance = \"other\"\n", nil, "changed"},
		"a changed recipe repo":     {entry("managed-app", urlA, sumA), entry("managed-app", urlX, sumA), nil, "changed its recipe project"},
		"a removed entry":           {entry("managed-app", urlA, sumA), "", nil, "is still on this host"},
		"the manager's own name":    {"", entry("manager", urlA, sumA), nil, "name of the manager"},
		"listener":                  {"", entry("listener", urlA, sumA), nil, "listener.toml"},
		"a retry of another url":    {"", entry("managed-app", urlB, sumA), nil, "same recipe"},
		"a retry of another sha":    {"", entry("managed-app", urlA, sumB), nil, "same recipe"},
		"a retry of another inst":   {"", entry("managed-app", urlA, sumA) + "recipe_instance = \"other\"\n", nil, "same recipe"},
		"a managed name, no record": {"", entry("managed-app", urlA, sumA), func(v *View) { v.Records = nil }, "same recipe"},
		"a leftover name":           {"", entry("gone-app", urlA, sumA), func(v *View) { v.Leftovers = []string{"gone-app"} }, "state or spool folder"},
		"the folder of another":     {"", entry("apps", urlA, sumA), func(v *View) { v.Folders = map[string]string{"by-hand": "apps/web"} }, "acts on apps/web/ already"},
		"the manager's folder":      {"", entry("hosts", urlA, sumA), func(v *View) { v.Folders = map[string]string{"manager": "hosts"} }, "acts on hosts/ already"},
		"an instance made by hand":  {"", entry("by-hand", urlA, sumA), nil, "did not add"},
		"another repo":              {"", entry("example-app", urlX, sumA), nil, "may not add"},
		"older than min_version":    {"", entry("example-app", strings.ReplaceAll(urlA, "1.2.3", "1.1.9"), sumA), nil, "1.2.0 or newer"},
		"a test server":             {"", entry("example-app", "http://127.0.0.1:8080/example-org/example-recipe/releases/download/v1.2.3/example_1.2.3_recipe.tar.gz", sumA), nil, "test server"},
		"an empty allow list":       {"", entry("example-app", urlA, sumA), func(v *View) { v.Allow = nil }, "may not add"},
	} {
		t.Run(name, func(t *testing.T) {
			vv := *v
			if tc.edit != nil {
				tc.edit(&vv)
			}
			p, err := Decide(parse(t, tc.old), parse(t, tc.cur), &vv)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "Fix") {
				t.Fatalf("plan %+v, err = %v, want %q", p, err, tc.want)
			}
		})
	}
}

func TestDecideAllows(t *testing.T) {
	// A retry: the instance is on the host, added by this manager (an
	// add that failed after its config was written).
	p, err := Decide(&File{}, parse(t, entry("managed-app", urlA, sumA)), view())
	if err != nil || p.Add == nil {
		t.Fatalf("retry: %+v %v", p, err)
	}
	// A removed entry whose instance was removed by hand.
	p, err = Decide(parse(t, entry("gone-app", urlA, sumA)), &File{}, view())
	if err != nil || p.Add != nil || !slices.Equal(p.Removed, []string{"gone-app"}) || p.Empty() {
		t.Fatalf("removed: %+v %v", p, err)
	}
	// A test server when root allows it.
	v := view()
	v.TestServer = true
	if _, err := Decide(&File{}, parse(t, entry("example-app", "http://127.0.0.1:8080/example-org/example-recipe/releases/download/v1.2.3/example_1.2.3_recipe.tar.gz", sumA)), v); err != nil {
		t.Fatalf("test server: %v", err)
	}
}

func TestReadTree(t *testing.T) {
	d := t.TempDir()
	if f, err := ReadTree("", true); err != nil || len(f.Instance) != 0 {
		t.Fatalf("no tree: %v %v", f, err)
	}
	if _, err := ReadTree(d, true); err == nil || !strings.Contains(err.Error(), "Fix") {
		t.Fatalf("no file, needed: %v", err)
	}
	if f, err := ReadTree(d, false); err != nil || len(f.Instance) != 0 {
		t.Fatalf("no file in the old tree: %v %v", f, err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(d, FileName)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadTree(d, true); err == nil {
		t.Fatal("a symlink was read")
	}
	_ = os.Remove(filepath.Join(d, FileName))
	if err := os.WriteFile(filepath.Join(d, FileName), []byte(strings.Repeat("#", MaxFile+1)), 0o444); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadTree(d, true); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Fatalf("a large file: %v", err)
	}
}

func TestHostViewAndItsFile(t *testing.T) {
	etc := testgit.PrivateDir(t)
	uid := uint32(os.Geteuid())
	w := func(n, body string) {
		if err := os.WriteFile(filepath.Join(etc, n), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w("listener.toml", "owner_id = 1\nchat_id = 1\ninstances = [\"manager\", \"only-listed\"]\n")
	w("manager.toml", "")
	w("plugins.toml", "") // the plugin catalog: host config, no instance
	w("by-hand.toml", "")
	w("by-hand.toml.bak-20261130-070000", "")
	w("managed-app.toml", "")
	rec := "url = \"" + urlA + "\"\nrepo = \"example-org/example-recipe\"\nversion = \"1.2.3\"\nfile = \"f\"\nsha256 = \"" + sumA + "\"\ndir = \"/d\"\ninstance = \"example\"\nhost = \"example-host\"\ninstalled = \"2026-11-30T05:00:00Z\"\n"
	w("managed-app.recipe", rec+"managed_by = \"manager\"\n")
	w("by-hand.recipe", rec)
	cfg := &config.Instance{Name: "manager", Path: filepath.Join(etc, "manager.toml"), Instances: &config.Instances{Allow: view().Allow}}
	state := testgit.PrivateDir(t)
	if err := os.Mkdir(filepath.Join(state, "gone-app"), 0o711); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(state, "manager"), 0o711); err != nil {
		t.Fatal(err)
	}
	w("managed-app.toml", "[repo]\ndir = \"apps/managed-app\"\n")
	spool := testgit.PrivateDir(t)
	if _, err := HostView(Host{Etc: etc, State: state}, cfg, uid); err == nil {
		t.Fatal("a view with no spool folder")
	}
	if _, err := HostView(Host{Etc: etc, State: state, Spool: filepath.Join(spool, "missing")}, cfg, uid); err == nil {
		t.Fatal("a view with a missing spool folder")
	}
	v, err := HostView(Host{Etc: etc, State: state, Spool: spool}, cfg, uid)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(v.Instances, []string{"by-hand", "managed-app", "manager", "only-listed"}) || !slices.Equal(v.Managed, []string{"managed-app"}) || v.Manager != "manager" || len(v.Allow) != 1 || v.Records["managed-app"] != (Added{URL: urlA, SHA256: sumA, Instance: "example"}) || !slices.Equal(v.Leftovers, []string{"gone-app"}) || v.Folders["managed-app"] != "apps/managed-app" {
		t.Fatalf("view: %+v", v)
	}
	p := filepath.Join(t.TempDir(), "v.json")
	if err := os.WriteFile(p, v.Encode(), 0o444); err != nil {
		t.Fatal(err)
	}
	got, err := ReadView(p)
	if err != nil || !slices.Equal(got.Instances, v.Instances) || got.Allow[0] != v.Allow[0] {
		t.Fatalf("read back: %+v %v", got, err)
	}
	_ = os.Remove(p)
	if err := os.WriteFile(p, []byte(`{"manager":"manager","allow":[],"extra":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadView(p); err == nil {
		t.Fatal("a view with an unknown key was read")
	}
	if _, err := ReadView(""); err == nil {
		t.Fatal("no view file is no error")
	}
	// A record that cannot be read stops the manager: fail closed.
	w("bad.recipe", "nonsense = 1\n")
	if _, err := HostView(Host{Etc: etc, State: state, Spool: spool}, cfg, uid); err == nil || !strings.Contains(err.Error(), "bad.recipe") {
		t.Fatalf("a bad record: %v", err)
	}
	if _, err := HostView(Host{Etc: etc}, &config.Instance{Name: "x", Path: "x.toml"}, uid); err == nil {
		t.Fatal("a view of an instance that is no manager")
	}
}

func TestRefuse(t *testing.T) {
	ok := &config.Instance{Name: "manager", Path: "manager.toml", Mode: config.ModeAsk, OnFailure: config.OnFailurePause, Instances: &config.Instances{}}
	if err := Refuse(ok); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(c *config.Instance){
		"auto":     func(c *config.Instance) { c.Mode = config.ModeAuto },
		"off":      func(c *config.Instance) { c.Mode = config.ModeOff },
		"rollback": func(c *config.Instance) { c.OnFailure = config.OnFailureRollback },
		"no block": func(c *config.Instance) { c.Instances = nil },
	} {
		c := *ok
		edit(&c)
		if err := Refuse(&c); err == nil || !strings.Contains(err.Error(), "Fix") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestContribExample(t *testing.T) {
	b, err := os.ReadFile("../../contrib/examples/manager/instances.toml")
	if err != nil {
		t.Fatal(err)
	}
	f, err := Parse(b)
	if err != nil || len(f.Instance) != 1 || f.Instance[0].Name != "example-app" || f.Instance[0].RecipeInstance != "example" {
		t.Fatalf("the example: %+v %v", f, err)
	}
}

// named is an entry that names its recipe by project, version and file.
func named(name, project, version, file, sum string) string {
	return "[[instance]]\nname = \"" + name + "\"\nproject = \"" + project + "\"\nversion = \"" + version + "\"\nfile = \"" + file + "\"\nsha256 = \"" + sum + "\"\n\n"
}

const folder = "example.tools/source-folder"

func folderView() *View {
	v := view()
	v.Allow = []config.Allow{{Repo: "example-org/example-recipe", SignerWorkflow: config.DefaultSignerWorkflow, Source: folder, Base: "https://files.example.com/releases"}}
	v.Records = map[string]Added{"managed-app": {SHA256: sumA, Instance: "example", Repo: "example-org/example-recipe", Version: "1.2.3", File: "example_1.2.3_recipe.tar.gz", Source: folder, Base: "https://files.example.com/releases"}}
	return v
}

// An entry with project, version and file gets the release source and
// its base from root's allow entry: never from the entry.
func TestDecideAnotherSource(t *testing.T) {
	p, err := Decide(&File{}, parse(t, named("example-app", "example-org/example-recipe", "1.2.3", "example_1.2.3_recipe.tar.gz", sumA)), folderView())
	if err != nil || p.Add == nil {
		t.Fatalf("plan %+v, %v", p, err)
	}
	if p.Source.SourceID() != folder || p.Source.Base != "https://files.example.com/releases" || p.Source.URL != "" || p.Source.Slug() != "example-org/example-recipe" || p.Source.File != "example_1.2.3_recipe.tar.gz" {
		t.Fatalf("source: %+v", p.Source)
	}
	// A URL on the test server that is the base of a source-github entry.
	v := view()
	v.TestServer = true
	v.Allow[0].Base = "http://127.0.0.1:8080"
	p, err = Decide(&File{}, parse(t, entry("example-app", "http://127.0.0.1:8080/example-org/example-recipe/releases/download/v1.2.3/example_1.2.3_recipe.tar.gz", sumA)), v)
	if err != nil || p.Source.SourceID() != config.DefaultSource || p.Source.Base != "http://127.0.0.1:8080" {
		t.Fatalf("github test base: %+v %v", p, err)
	}
	// A retry of a named add: the same release and source.
	if p, err := Decide(&File{}, parse(t, named("managed-app", "example-org/example-recipe", "1.2.3", "example_1.2.3_recipe.tar.gz", sumA)), folderView()); err != nil || p.Add == nil {
		t.Fatalf("retry: %+v %v", p, err)
	}
	// The same entries again: nothing.
	old := parse(t, named("managed-app", "example-org/example-recipe", "1.2.3", "example_1.2.3_recipe.tar.gz", sumA))
	if p, err := Decide(old, old, folderView()); err != nil || !p.Empty() {
		t.Fatalf("same: %+v %v", p, err)
	}
}

func TestDecideAnotherSourceRefuses(t *testing.T) {
	good := named("example-app", "example-org/example-recipe", "1.2.3", "example_1.2.3_recipe.tar.gz", sumA)
	for name, tc := range map[string]struct {
		old, cur string
		edit     func(*View)
		want     string
	}{
		"a URL for a project of another source": {"", entry("example-app", urlA, sumA), nil, "give project, version and file"},
		"a URL of another base": {"", entry("example-app", urlA, sumA), func(v *View) {
			v.TestServer = true
			v.Allow[0].Source, v.Allow[0].Base = "", "http://127.0.0.1:8080"
		}, "give a recipe URL on http://127.0.0.1:8080"},
		"by name on plain source-github": {"", good, func(v *View) { v.Allow[0].Source, v.Allow[0].Base = "", "" }, "give recipe = "},
		"by name, github base written":   {"", good, func(v *View) { v.Allow[0].Source, v.Allow[0].Base = "", config.DefaultSourceBase }, "give recipe = "},
		"by name, source-github written": {"", good, func(v *View) { v.Allow[0].Source, v.Allow[0].Base = config.DefaultSource, "" }, "give recipe = "},
		"a project not allowed":          {"", named("example-app", "other-org/other-recipe", "1.2.3", "x_1.2.3.tar.gz", sumA), nil, "may not add"},
		"older than min_version":         {"", good, func(v *View) { v.Allow[0].MinVersion = "1.3.0" }, "1.3.0 or newer"},
		"a test base without test_server": {"", good, func(v *View) {
			v.Allow[0].Base = "http://127.0.0.1:8080/files"
		}, "test server"},
		"a changed project":          {named("managed-app", "example-org/example-recipe", "1.2.3", "example_1.2.3_recipe.tar.gz", sumA), named("managed-app", "other-org/other-recipe", "1.2.3", "example_1.2.3_recipe.tar.gz", sumA), nil, "changed its recipe project"},
		"a changed version":          {named("managed-app", "example-org/example-recipe", "1.2.3", "example_1.2.3_recipe.tar.gz", sumA), named("managed-app", "example-org/example-recipe", "1.3.0", "example_1.2.3_recipe.tar.gz", sumA), nil, "changed"},
		"a retry of another version": {"", named("managed-app", "example-org/example-recipe", "1.3.0", "example_1.2.3_recipe.tar.gz", sumA), nil, "same recipe"},
		"a retry from another source": {"", named("managed-app", "example-org/example-recipe", "1.2.3", "example_1.2.3_recipe.tar.gz", sumA), func(v *View) {
			v.Allow[0].Base = "https://other.example.com"
		}, "added already from the source"},
		"a retry of a URL add by name": {"", named("managed-app", "example-org/example-recipe", "1.2.3", "example_1.2.3_recipe.tar.gz", sumA), func(v *View) {
			v.Records = map[string]Added{"managed-app": {URL: urlA, SHA256: sumA, Instance: "example"}}
		}, "same recipe"},
	} {
		t.Run(name, func(t *testing.T) {
			v := folderView()
			if tc.edit != nil {
				tc.edit(v)
			}
			p, err := Decide(parse(t, tc.old), parse(t, tc.cur), v)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "Fix") {
				t.Fatalf("plan %+v, err = %v, want %q", p, err, tc.want)
			}
		})
	}
}

func TestParseNamedRefuses(t *testing.T) {
	for name, tc := range map[string]struct{ text, want string }{
		"recipe and project": {entry("example-app", urlA, sumA) + "project = \"example-org/example-recipe\"\n", "either recipe"},
		"no version":         {named("example-app", "example-org/example-recipe", "", "x.tar.gz", sumA), "version"},
		"no file":            {named("example-app", "example-org/example-recipe", "1.2.3", "", sumA), "file"},
		"bad project":        {named("example-app", "example-org", "1.2.3", "x.tar.gz", sumA), "OWNER/REPO"},
		"a path file":        {named("example-app", "example-org/example-recipe", "1.2.3", "../x.tar.gz", sumA), "file"},
		"a source key":       {named("example-app", "example-org/example-recipe", "1.2.3", "x.tar.gz", sumA) + "source = \"example.tools/source-folder\"\n", "unknown key"},
		"a base key":         {named("example-app", "example-org/example-recipe", "1.2.3", "x.tar.gz", sumA) + "base = \"https://evil.example.com\"\n", "unknown key"},
		"nothing":            {"[[instance]]\nname = \"example-app\"\nsha256 = \"" + sumA + "\"\n", "no recipe and no project"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.text)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// A retry without recipe_instance sets up the instance of the record.
func TestDecideRetryKeepsTheRecordedInstance(t *testing.T) {
	p, err := Decide(&File{}, parse(t, entry("managed-app", urlA, sumA)), view())
	if err != nil || p.Add == nil || p.Add.RecipeInstance != "example" {
		t.Fatalf("retry: %+v %v", p.Add, err)
	}
}

// The check of a base in the config is the check of the source contract.
func TestBaseChecksAgree(t *testing.T) {
	for _, b := range []string{
		"https://github.com", "https://files.example.com/releases", "https://files.example.com:8443/a/b", "https://files.example.com/.releases",
		"https://files.example.com/releases+stable", "https://files.example.com/..", "https://files.example.com/./x", "https://files.example.com/",
		"https://u:p@files.example.com", "https://files.example.com?x=1", "https://files.example.com#x", "http://files.example.com",
		"http://127.0.0.1:8080", "http://127.0.0.1:8080/files", "http://127.0.0.1", "https://", "files.example.com", "https://files.example.com/a b",
	} {
		if got, want := config.ValidSourceBase(b), source.CheckBase(b) == nil; got != want {
			t.Errorf("%q: config %v, source %v", b, got, want)
		}
	}
}
