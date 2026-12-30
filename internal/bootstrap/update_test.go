package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/config/configtest"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/recipe/recipetest"
	"github.com/code6x/pullgate/internal/source"
	"github.com/code6x/pullgate/internal/source/sourcetest"
	"github.com/code6x/pullgate/internal/state"
)

// version is the recipe at version v: its template watches a file named
// after the version, so each version makes another config.
func version(v string) map[string]string {
	fs := recipeFiles()
	fs[recipe.ManifestName] = strings.Replace(recipeManifest, `"1.2.3"`, `"`+v+`"`, 1)
	fs["example.toml.in"] = recipeTemplate + "\n[watch]\npaths = [\"v" + v + "\"]\n"
	return fs
}

// updateFx is an instance set up from version 1.2.3, and the versions
// 1.2.2 and 1.2.4 to 1.2.6 published in the same release server.
type updateFx struct {
	*recipeFx
}

func newUpdateFx(t *testing.T) *updateFx {
	t.Helper()
	f := &updateFx{newRecipeFx(t, version("1.2.3"))}
	if err := f.pair(); err != nil {
		t.Fatalf("bootstrap: %v\n%s", err, f.out.String())
	}
	for _, v := range []string{"1.2.2", "1.2.4", "1.2.5", "1.2.6"} {
		f.rel.Publish(v, "example_"+v+"_recipe.tar.gz", recipetest.Tarball(t, version(v)))
	}
	return f
}

func (f *updateFx) update(v string, use, reinstall bool) error {
	return f.updater(v, use, reinstall).Run(context.Background())
}

func (f *updateFx) updater(v string, use, reinstall bool) *Update {
	s := &Setup{StateDir: f.o.Setup.StateDir, UID: f.o.Setup.UID, Command: "pullgate recipe update"}
	return &Update{EtcDir: f.etc, Name: "config-repo", Version: v, Use: use, Reinstall: reinstall, Fetcher: f.o.Fetcher, Out: f.out, Now: func() time.Time { return time.Now().Add(time.Second) }, Setup: s}
}

func (f *updateFx) record() *recipe.InstanceRecord {
	f.t.Helper()
	r, err := recipe.ReadInstanceRecord(recipe.RecordPath(f.etc, "config-repo"))
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *updateFx) dir(v string) string {
	return filepath.Join(f.o.Fetcher.Dir, recipetest.Owner, recipetest.Repo, v)
}

func (f *updateFx) text() string {
	b, _ := os.ReadFile(f.o.instanceConfig("config-repo"))
	return string(b)
}

func TestUpdateForwardOnly(t *testing.T) {
	f := newUpdateFx(t)
	before := f.text()
	// Older, or the same without --reinstall: refused, nothing written.
	for _, c := range []struct {
		v    string
		want string
	}{{"1.2.2", "older"}, {"1.2.3", "--reinstall"}} {
		if err := f.update(c.v, false, false); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: err = %v", c.v, err)
		}
		if f.text() != before || f.record().Version != "1.2.3" {
			t.Fatalf("%s: the config or the record changed", c.v)
		}
		if _, err := os.Lstat(f.dir("1.2.2")); err == nil {
			t.Fatal("the older version was unpacked")
		}
	}
	if err := f.update("1.2.3", false, true); err != nil {
		t.Fatalf("--reinstall: %v", err)
	}
	// Bootstrap with an older recipe is refused too.
	g := newRecipeFx(t, version("1.2.2"))
	g.o.EtcDir, g.o.Fetcher.Dir = f.etc, f.o.Fetcher.Dir
	g.o.Recipe = strings.Replace(f.url, "1.2.3", "1.2.2", 2)
	g.o.Fetcher.GH = f.rel.GH
	g.o.Instances[0].URL = f.r.Bare
	g.o.Setup.StateDir, g.o.Setup.SpoolDir = f.o.Setup.StateDir, f.o.Setup.SpoolDir
	if err := Run(context.Background(), g.o); err == nil || !strings.Contains(err.Error(), "forward only") {
		t.Fatalf("bootstrap older: err = %v", err)
	}
}

func TestUpdateWritesTheConfigAgainWithTheSameValues(t *testing.T) {
	f := newUpdateFx(t)
	before := f.text()
	// The owner set the mode: an update keeps it.
	if err := os.WriteFile(f.o.instanceConfig("config-repo"), []byte(strings.Replace(before, `mode = "ask"`, `mode = "off"`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.update("1.2.4", false, false); err != nil {
		t.Fatalf("update: %v\n%s", err, f.out.String())
	}
	want := strings.ReplaceAll(strings.Replace(before, `mode = "ask"`, `mode = "off"`, 1), "1.2.3", "1.2.4")
	if got := f.text(); got != want {
		t.Fatalf("config:\n%s\nwant:\n%s", got, want)
	}
	baks, _ := filepath.Glob(f.o.instanceConfig("config-repo") + ".bak-*")
	if len(baks) != 1 {
		t.Fatalf("backups: %v", baks)
	}
	r := f.record()
	if r.Version != "1.2.4" || r.Dir != f.dir("1.2.4") || r.Host != "example-host" || r.Instance != "example" {
		t.Fatalf("record: %+v", r)
	}
	// The folder of the version before is kept until the next update.
	if _, err := os.Lstat(f.dir("1.2.3")); err != nil {
		t.Fatal("the folder of 1.2.3 was removed")
	}
	if err := f.update("1.2.5", false, false); err != nil {
		t.Fatalf("update: %v", err)
	}
	if _, err := os.Lstat(f.dir("1.2.3")); err == nil {
		t.Fatal("the folder of 1.2.3 is still there after two updates")
	}
	if _, err := os.Lstat(f.dir("1.2.4")); err != nil {
		t.Fatal("the folder of 1.2.4 was removed")
	}
}

func TestUpdateHasTheChecksOfTheFirstInstall(t *testing.T) {
	f := newUpdateFx(t)
	before := f.text()
	// A wrong SHA-256 in the release of 1.2.4.
	f.rel.Publish("1.2.4", "example_1.2.4_recipe.tar.gz", recipetest.Tarball(t, version("1.2.4")))
	f.rel.Replace("1.2.4", "SHA256SUMS", strings.Repeat("0", 64)+"  example_1.2.4_recipe.tar.gz\n")
	if err := f.update("1.2.4", false, false); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("err = %v", err)
	}
	// A template of 1.2.5 that sets the mode.
	bad := version("1.2.5")
	bad["example.toml.in"] = "mode = \"auto\"\n" + bad["example.toml.in"]
	f.rel.Publish("1.2.5", "example_1.2.5_recipe.tar.gz", recipetest.Tarball(t, bad))
	if err := f.update("1.2.5", false, false); err == nil || !strings.Contains(err.Error(), "sets mode") {
		t.Fatalf("err = %v", err)
	}
	if f.text() != before || f.record().Version != "1.2.3" {
		t.Fatal("the config or the record changed")
	}
	for _, v := range []string{"1.2.4", "1.2.5"} {
		if _, err := os.Lstat(f.dir(v)); err == nil {
			t.Fatalf("%s was unpacked", v)
		}
	}
}

func TestUseSwitchesToAFetchedVersion(t *testing.T) {
	f := newUpdateFx(t)
	before := f.text()
	if err := f.update("1.2.4", true, false); err == nil || !strings.Contains(err.Error(), "was not fetched") {
		t.Fatalf("use of a version not fetched: %v", err)
	}
	if _, err := f.o.Fetcher.Fetch(context.Background(), strings.Replace(f.url, "1.2.3", "1.2.4", 2)); err != nil {
		t.Fatal(err)
	}
	if f.text() != before {
		t.Fatal("recipe fetch changed the config")
	}
	// A file of the unpacked version changed: refused.
	apply := filepath.Join(f.dir("1.2.4"), "apply.sh")
	good, _ := os.ReadFile(apply)
	if err := os.WriteFile(apply, []byte("#!/bin/sh\necho changed\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.update("1.2.4", true, false); err == nil || !strings.Contains(err.Error(), "changed after the unpack") {
		t.Fatalf("use of a changed folder: %v", err)
	}
	if err := os.WriteFile(apply, good, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.update("1.2.4", true, false); err != nil {
		t.Fatalf("use: %v\n%s", err, f.out.String())
	}
	if !strings.Contains(f.text(), "v1.2.4") || f.record().Version != "1.2.4" {
		t.Fatalf("config:\n%s", f.text())
	}
	// The same version again is nothing to do; an older one is refused.
	if err := f.update("1.2.4", true, false); err != nil {
		t.Fatalf("use again: %v", err)
	}
	if err := f.update("1.2.3", true, false); err == nil || !strings.Contains(err.Error(), "older") {
		t.Fatalf("use older: %v", err)
	}
}

func TestUpdateNeedsARecord(t *testing.T) {
	f := newRecipeFx(t, recipeFiles())
	u := &Update{EtcDir: f.etc, Name: "config-repo", Version: "1.2.4", Fetcher: f.o.Fetcher, Out: f.out, Now: time.Now}
	if err := u.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "bootstrap --recipe") {
		t.Fatalf("err = %v", err)
	}
}

func TestUseRefusesAFolderWithABadRecord(t *testing.T) {
	f := newUpdateFx(t)
	if _, err := f.o.Fetcher.Fetch(context.Background(), strings.Replace(f.url, "1.2.3", "1.2.4", 2)); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(f.dir("1.2.4"), recipe.RecordName)
	good, _ := os.ReadFile(p)
	for _, c := range []struct{ body, want string }{
		{strings.Replace(string(good), "v1.2.4/example_1.2.4", "v1.2.5/example_1.2.5", 1), "names another recipe"},
		{strings.Replace(string(good), `"url"`, `"old"`, 1), "no good record"},
		{strings.Replace(string(good), `"sha256"`, `"signer_workflow": ".github/workflows/other.yml", "sha256"`, 1), "--signer-workflow"},
	} {
		if err := os.WriteFile(p, []byte(c.body), 0o644); err != nil {
			t.Fatal(err)
		}
		before := f.text()
		if err := f.update("1.2.4", true, false); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("err = %v, want %q", err, c.want)
		}
		if f.text() != before || f.record().Version != "1.2.3" {
			t.Fatal("the config or the record changed")
		}
	}
}

// TestUseTakesTheDefaultWorkflowByName: /add records the default signer
// workflow by its name, a plain recipe fetch records none. Both checked
// the same, so one can follow the other.
func TestUseTakesTheDefaultWorkflowByName(t *testing.T) {
	f := newUpdateFx(t)
	if _, err := f.o.Fetcher.Fetch(context.Background(), strings.Replace(f.url, "1.2.3", "1.2.4", 2)); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(f.dir("1.2.4"), recipe.RecordName)
	b, _ := os.ReadFile(p)
	named := strings.Replace(string(b), `"sha256"`, `"signer_workflow": "`+recipe.DefaultWorkflow+`", "sha256"`, 1)
	if named == string(b) {
		t.Fatal("the record has no sha256")
	}
	if err := os.WriteFile(p, []byte(named), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.update("1.2.4", true, false); err != nil {
		t.Fatal(err)
	}
	if v := f.record().Version; v != "1.2.4" {
		t.Fatalf("version %s", v)
	}
}

func TestUpdateRefusesAnotherProject(t *testing.T) {
	f := newUpdateFx(t)
	u := &Update{EtcDir: f.etc, Name: "config-repo", URL: strings.Replace(strings.Replace(f.url, "1.2.3", "1.2.4", 2), recipetest.Owner, "other-org", 1), Fetcher: f.o.Fetcher, Out: f.out, Now: time.Now}
	if err := u.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "is a recipe of other-org") {
		t.Fatalf("err = %v", err)
	}
	if _, err := recipe.ParseURL(strings.Replace(f.url, "v1.2.3", "v01.2.3", 1)); err == nil {
		t.Fatal("a version with a leading zero passed")
	}
}

func TestPruneKeepsAFolderInUse(t *testing.T) {
	f := newUpdateFx(t)
	// Another instance runs 1.2.3 of the same recipe.
	other := recipe.InstanceRecord{Repo: recipetest.Owner + "/" + recipetest.Repo, Version: "1.2.3", Dir: "/elsewhere/1.2.3"}
	if err := os.WriteFile(recipe.RecordPath(f.etc, "other"), other.Encode(), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"1.2.4", "1.2.5", "1.2.6"} {
		if err := f.update(v, false, false); err != nil {
			t.Fatalf("update %s: %v", v, err)
		}
	}
	if _, err := os.Lstat(f.dir("1.2.3")); err != nil {
		t.Fatal("the folder that another record names was removed")
	}
	if _, err := os.Lstat(f.dir("1.2.4")); err == nil {
		t.Fatal("the folder of 1.2.4 is still there")
	}
}

// recipe update and recipe use keep [repo] dir and the deploy key path
// of NAME.toml (code6x/pullgate#78).
func TestUpdateAndUseKeepDirAndKey(t *testing.T) {
	f := newUpdateFx(t)
	key, kh := filepath.Join(f.etc, "app-a.key"), filepath.Join(f.etc, "config-repo.known_hosts")
	for _, p := range []string{key, kh} {
		if err := os.WriteFile(p, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	text := strings.Replace(f.text(), "[repo]\n", "[repo]\ndir = \"apps/config-repo\"\ndeploy_key = \""+key+"\"\nknown_hosts = \""+kh+"\"\n", 1)
	text = strings.Replace(text, "url = \""+f.r.Bare+"\"", "url = \""+sharedURL+"\"", 1)
	if err := os.WriteFile(f.o.instanceConfig("config-repo"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(what string) {
		t.Helper()
		c, err := config.Load(f.etc, "config-repo", uint32(os.Geteuid()))
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if c.Repo.Dir != "apps/config-repo" || c.Repo.DeployKey != key || c.Repo.KnownHosts != kh || c.Repo.URL != sharedURL {
			t.Fatalf("%s must keep dir and the key: %+v", what, c.Repo)
		}
	}
	check("the test config")
	if err := f.update("1.2.4", false, false); err != nil {
		t.Fatalf("update: %v\n%s", err, f.out.String())
	}
	check("recipe update")
	if _, err := f.o.Fetcher.Fetch(context.Background(), strings.Replace(f.url, "1.2.3", "1.2.5", 2)); err != nil {
		t.Fatal(err)
	}
	if err := f.update("1.2.5", true, false); err != nil {
		t.Fatalf("use: %v\n%s", err, f.out.String())
	}
	check("recipe use")
	if !strings.Contains(f.text(), "v1.2.5") {
		t.Fatal(f.text())
	}
}

// An instance that a manager added keeps managed_by in its record after
// recipe update and recipe use (code6x/pullgate#79).
func TestUpdateAndUseKeepManagedBy(t *testing.T) {
	f := newUpdateFx(t)
	r := f.record()
	r.ManagedBy = "manager"
	if err := os.WriteFile(recipe.RecordPath(f.etc, "config-repo"), r.Encode(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.update("1.2.4", false, false); err != nil {
		t.Fatalf("update: %v\n%s", err, f.out.String())
	}
	if got := f.record(); got.ManagedBy != "manager" || got.Version != "1.2.4" {
		t.Fatalf("after recipe update: %+v", got)
	}
	if _, err := f.o.Fetcher.Fetch(context.Background(), strings.Replace(f.url, "1.2.3", "1.2.5", 2)); err != nil {
		t.Fatal(err)
	}
	if err := f.update("1.2.5", true, false); err != nil {
		t.Fatalf("use: %v\n%s", err, f.out.String())
	}
	if got := f.record(); got.ManagedBy != "manager" {
		t.Fatalf("after recipe use: %+v", got)
	}
}

// srcFx is an instance set up from version 1.2.3 of a recipe of another
// release source (a plain folder with SHA256SUMS, sourcetest), as a
// manager adds it: its record has source and base, no URL.
type srcFx struct {
	*recipeFx
	srv   *sourcetest.Server
	asked []string
}

func folderCaller() source.Caller {
	return source.Local{ID: sourcetest.FolderID, Impl: &sourcetest.FolderImpl{}}
}

func newSrcFx(t *testing.T) *srcFx {
	t.Helper()
	f := &srcFx{recipeFx: newRecipeFx(t, version("1.2.3"))}
	f.srv = sourcetest.NewServer(t, sourcetest.Folder, recipetest.Owner+"/"+recipetest.Repo)
	for _, v := range []string{"1.2.2", "1.2.3", "1.2.4", "1.2.5", "1.2.6"} {
		f.srv.Publish(v, map[string][]byte{"example_" + v + "_recipe.tar.gz": recipetest.Tarball(t, version(v))})
	}
	src, err := recipe.NewSource(sourcetest.FolderID, f.srv.Ref().Base, recipetest.Owner+"/"+recipetest.Repo, "1.2.3", "example_1.2.3_recipe.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	f.o.RecipeSource = &src
	f.o.Fetcher.Source = folderCaller()
	if err := f.pair(); err != nil {
		t.Fatalf("bootstrap: %v\n%s", err, f.out.String())
	}
	if r := f.rec(); r.URL != "" || r.Source != sourcetest.FolderID || r.Base != f.srv.Ref().Base || r.Version != "1.2.3" {
		t.Fatalf("record: %+v", r)
	}
	return f
}

func (f *srcFx) rec() *recipe.InstanceRecord {
	f.t.Helper()
	r, err := recipe.ReadInstanceRecord(recipe.RecordPath(f.etc, "config-repo"))
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *srcFx) text() string {
	b, _ := os.ReadFile(f.o.instanceConfig("config-repo"))
	return string(b)
}

// sourceFor is the catalog of the test: the folder source only.
func (f *srcFx) sourceFor(id string) (source.Caller, error) {
	f.asked = append(f.asked, id)
	if id != sourcetest.FolderID {
		return nil, errors.New("not in the catalog")
	}
	return folderCaller(), nil
}

func (f *srcFx) update(v string, use bool, url string, sf func(string) (source.Caller, error)) error {
	fe := *f.o.Fetcher
	fe.Source = nil // the source comes only through SourceFor
	u := &Update{EtcDir: f.etc, Name: "config-repo", Version: v, URL: url, Use: use, Fetcher: &fe, Out: f.out, SourceFor: sf,
		Now: func() time.Time { return time.Now().Add(time.Second) }}
	return u.Run(context.Background())
}

func (f *srcFx) dir(v string) string {
	return filepath.Join(f.o.Fetcher.Dir, recipetest.Owner, recipetest.Repo, v)
}

// TestUpdateThroughTheRecordsSource: recipe update of an instance whose
// recipe came from another release source fetches the new version
// through that source of the catalog, with the file name of the record
// (code6x/pullgate#147).
func TestUpdateThroughTheRecordsSource(t *testing.T) {
	f := newSrcFx(t)
	if err := f.update("1.2.4", false, "", f.sourceFor); err != nil {
		t.Fatalf("update: %v\n%s", err, f.out.String())
	}
	r := f.rec()
	if r.Version != "1.2.4" || r.URL != "" || r.Source != sourcetest.FolderID || r.Base != f.srv.Ref().Base || r.File != "example_1.2.4_recipe.tar.gz" || r.Dir != f.dir("1.2.4") {
		t.Fatalf("record: %+v", r)
	}
	if len(f.asked) != 1 || f.asked[0] != sourcetest.FolderID {
		t.Fatalf("the source of the record must be asked from the catalog: %v", f.asked)
	}
	if !strings.Contains(f.text(), "v1.2.4") {
		t.Fatal("the config was not written from the new template")
	}
	if !slices.ContainsFunc(f.srv.Hits(), func(h string) bool { return strings.Contains(h, "example_1.2.4_recipe.tar.gz") }) {
		t.Fatalf("the new version was not fetched through the source: %v", f.srv.Hits())
	}
}

// TestUseThroughTheRecordsSource: recipe use takes a folder that was
// fetched through the same source and base, and refuses one that was
// fetched in another way.
func TestUseThroughTheRecordsSource(t *testing.T) {
	f := newSrcFx(t)
	fe := *f.o.Fetcher
	src, err := recipe.NewSource(sourcetest.FolderID, f.srv.Ref().Base, recipetest.Owner+"/"+recipetest.Repo, "1.2.5", "example_1.2.5_recipe.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fe.FetchSource(context.Background(), src); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if err := f.update("1.2.5", true, "", f.sourceFor); err != nil {
		t.Fatalf("use: %v\n%s", err, f.out.String())
	}
	if r := f.rec(); r.Version != "1.2.5" || r.Source != sourcetest.FolderID || r.Base != f.srv.Ref().Base || r.URL != "" {
		t.Fatalf("record: %+v", r)
	}
	// 1.2.6 fetched from a URL of another server: not this recipe.
	url := f.rel.Publish("1.2.6", "example_1.2.6_recipe.tar.gz", recipetest.Tarball(t, version("1.2.6")))
	byURL, err := recipe.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	fe.Source = nil
	if _, err := fe.FetchSource(context.Background(), byURL); err != nil {
		t.Fatalf("fetch by URL: %v", err)
	}
	before := f.text()
	if err := f.update("1.2.6", true, "", f.sourceFor); err == nil || !strings.Contains(err.Error(), "fetched in another way") {
		t.Fatalf("a folder of a URL must be refused: %v", err)
	}
	if f.text() != before || f.rec().Version != "1.2.5" {
		t.Fatal("the config or the record changed")
	}
}

// TestUpdateThroughASourceDeny: a source missing from the catalog, no
// catalog, a record with a bad base, --url, and a changed release are
// refused, and nothing is written.
func TestUpdateThroughASourceDeny(t *testing.T) {
	cases := map[string]struct {
		set  func(f *srcFx) (string, func(string) (source.Caller, error))
		want string
	}{
		"missing from the catalog": {func(f *srcFx) (string, func(string) (source.Caller, error)) {
			return "", func(string) (source.Caller, error) { return nil, errors.New("not in the catalog") }
		}, "cannot be used"},
		"no catalog": {func(f *srcFx) (string, func(string) (source.Caller, error)) { return "", nil }, "not available here"},
		"a bad base": {func(f *srcFx) (string, func(string) (source.Caller, error)) {
			r := f.rec()
			r.Base = "ftp://files.example.com/releases"
			if err := os.WriteFile(recipe.RecordPath(f.etc, "config-repo"), r.Encode(), 0o644); err != nil {
				f.t.Fatal(err)
			}
			return "", f.sourceFor
		}, "not a good recipe of a release source"},
		"another source in the record": {func(f *srcFx) (string, func(string) (source.Caller, error)) {
			r := f.rec()
			r.Source = "example.tools/source-other"
			if err := os.WriteFile(recipe.RecordPath(f.etc, "config-repo"), r.Encode(), 0o644); err != nil {
				f.t.Fatal(err)
			}
			return "", f.sourceFor
		}, "cannot be used"},
		"a url": {func(f *srcFx) (string, func(string) (source.Caller, error)) {
			return "https://github.com/example-org/example-recipe/releases/download/v1.2.4/example_1.2.4_recipe.tar.gz", f.sourceFor
		}, "--url does not fit"},
		"a file without its version": {func(f *srcFx) (string, func(string) (source.Caller, error)) {
			r := f.rec()
			r.File = "example_recipe.tar.gz"
			if err := os.WriteFile(recipe.RecordPath(f.etc, "config-repo"), r.Encode(), 0o644); err != nil {
				f.t.Fatal(err)
			}
			return "", f.sourceFor
		}, "does not hold its version"},
		"a changed release": {func(f *srcFx) (string, func(string) (source.Caller, error)) {
			f.srv.Set("1.2.4", "example_1.2.4_recipe.tar.gz", recipetest.Tarball(f.t, version("1.2.5")))
			return "", f.sourceFor
		}, "SHA-256"},
	}
	for n, c := range cases {
		t.Run(n, func(t *testing.T) {
			f := newSrcFx(t)
			before := f.text()
			url, sf := c.set(f)
			v := "1.2.4"
			if url != "" {
				v = ""
			}
			err := f.update(v, false, url, sf)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
			if f.text() != before || f.rec().Version != "1.2.3" {
				t.Fatal("the config or the record changed")
			}
			if _, err := os.Lstat(f.dir("1.2.4")); err == nil {
				t.Fatal("the new version was unpacked")
			}
		})
	}
}

// TestUseAndUpdateThroughASourceDeny: recipe use needs the catalog too,
// and a folder of the same source, base and file; a bad or an older
// version is refused by both. Nothing is written.
func TestUseAndUpdateThroughASourceDeny(t *testing.T) {
	f := newSrcFx(t)
	fe := *f.o.Fetcher
	fetch := func(base, file, v string) {
		t.Helper()
		src, err := recipe.NewSource(sourcetest.FolderID, base, recipetest.Owner+"/"+recipetest.Repo, v, file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fe.FetchSource(context.Background(), src); err != nil {
			t.Fatalf("fetch: %v", err)
		}
	}
	fetch(f.srv.Ref().Base, "example_1.2.4_recipe.tar.gz", "1.2.4")
	before := f.text()
	for _, c := range []struct {
		v    string
		use  bool
		sf   func(string) (source.Caller, error)
		want string
	}{
		{"1.2.4", true, func(string) (source.Caller, error) { return nil, errors.New("not in the catalog") }, "cannot be used"},
		{"1.2.4", true, nil, "not available here"},
		{"1.2", false, f.sourceFor, "not a version X.Y.Z"},
		{"1.2", true, f.sourceFor, "not a version X.Y.Z"},
		{"latest", false, f.sourceFor, "not a version X.Y.Z"},
		{"1.2.2", false, f.sourceFor, "older"},
		{"1.2.2", true, f.sourceFor, "older"},
	} {
		if err := f.update(c.v, c.use, "", c.sf); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s use=%v: want %q, got %v", c.v, c.use, c.want, err)
		}
		if f.text() != before || f.rec().Version != "1.2.3" {
			t.Fatalf("%s use=%v: the config or the record changed", c.v, c.use)
		}
	}
	// A folder of the same source with another file of the release.
	f.srv.Publish("1.2.5", map[string][]byte{"other_1.2.5.tar.gz": recipetest.Tarball(t, version("1.2.5")), "example_1.2.5_recipe.tar.gz": recipetest.Tarball(t, version("1.2.5"))})
	fetch(f.srv.Ref().Base, "other_1.2.5.tar.gz", "1.2.5")
	if err := f.update("1.2.5", true, "", f.sourceFor); err == nil || !strings.Contains(err.Error(), "fetched in another way") {
		t.Fatalf("a folder of another file must be refused: %v", err)
	}
	if f.text() != before || f.rec().Version != "1.2.3" {
		t.Fatal("the config or the record changed")
	}
}

// publish makes version v with head before its template and limits as its
// [limits], and fetches it when use is true.
func (f *updateFx) publish(v, head, limits string, use bool) {
	f.t.Helper()
	fs := version(v)
	fs["example.toml.in"] = head + fs["example.toml.in"] + limits
	url := f.rel.Publish(v, "example_"+v+"_recipe.tar.gz", recipetest.Tarball(f.t, fs))
	if use {
		if _, err := f.o.Fetcher.Fetch(context.Background(), url); err != nil {
			f.t.Fatalf("fetch: %v", err)
		}
	}
}

// edit is the owner's edit of NAME.toml: head goes to the top, limits to
// the end.
func (f *updateFx) edit(head, limits string) {
	f.t.Helper()
	if err := os.WriteFile(f.o.instanceConfig("config-repo"), []byte(head+f.text()+limits), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *updateFx) config() *config.Instance {
	f.t.Helper()
	c, err := config.Load(f.etc, "config-repo", uint32(os.Geteuid()))
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

// A rewrite never turns the owner's pause into a rollback, and a pause of
// the template wins over an old rollback.
func TestUpdateAndUseKeepOnFailurePause(t *testing.T) {
	const pause, rollback = "on_failure = \"pause\"\n", "on_failure = \"rollback\"\n"
	for _, use := range []bool{false, true} {
		for _, c := range []struct {
			name, old, tpl, want string
			note                 bool
		}{
			{"the owner's pause", pause, rollback, "pause", true},
			{"the default is pause", "", rollback, "pause", true},
			{"pause in both", pause, pause, "pause", false},
			{"pause, and nothing in the template", pause, "", "pause", false},
			{"a pause of the template wins", rollback, pause, "pause", false},
			{"rollback in both", rollback, rollback, "rollback", false},
		} {
			name := "update, " + c.name
			if use {
				name = "use, " + c.name
			}
			t.Run(name, func(t *testing.T) {
				f := newUpdateFx(t)
				f.edit(c.old, "")
				f.publish("1.2.7", c.tpl, "", use)
				if err := f.update("1.2.7", use, false); err != nil {
					t.Fatalf("%v\n%s", err, f.out.String())
				}
				if got := f.config().OnFailure; got != c.want {
					t.Fatalf("on_failure = %q, want %q", got, c.want)
				}
				if got := strings.Contains(f.out.String(), `on_failure = "pause" is kept (the recipe has "rollback")`); got != c.note {
					t.Fatalf("the output names the kept pause: %v, want %v:\n%s", got, c.note, f.out.String())
				}
			})
		}
	}
}

// The owner's [limits] stay where the template sets none; each one that
// is lost is named.
func TestUpdateAndUseKeepLimits(t *testing.T) {
	for _, use := range []bool{false, true} {
		f := newUpdateFx(t)
		f.edit("", "\n[limits]\nsettle = \"30m\"\napproval_ttl = \"2h\"\nmax_files = 7\nquestions_per_day = 3\nallow_older = true\n")
		f.publish("1.2.7", "", "\n[limits]\napproval_ttl = \"1h\"\nquestions_per_day = 3\nmax_failed_tries = 1\n", use)
		if err := f.update("1.2.7", use, false); err != nil {
			t.Fatalf("use %v: %v\n%s", use, err, f.out.String())
		}
		l := f.config().Limits
		if l.Settle.Duration != 30*time.Minute || l.MaxFiles != 7 || l.QuestionsPerDay != 3 || l.ApprovalTTL.Duration != time.Hour || l.MaxFailedTries != 1 {
			t.Fatalf("use %v: limits %+v", use, l)
		}
		if l.AllowOlder {
			t.Fatalf("use %v: a rewrite kept allow_older = true", use)
		}
		for _, want := range []string{`[limits] approval_ttl = "2h" is lost: the recipe sets "1h"`, "[limits] allow_older = true is lost"} {
			if !strings.Contains(f.out.String(), want) {
				t.Fatalf("use %v: no %q in:\n%s", use, want, f.out.String())
			}
		}
		if n := strings.Count(f.out.String(), " is lost"); n != 2 {
			t.Fatalf("use %v: %d lost values are named, want 2:\n%s", use, n, f.out.String())
		}
	}
}

// The two limits with a safe side: a template does not take away the
// owner's refuse_symlinks, and a new allow_older is named.
func TestUpdateLimitsWithASafeSide(t *testing.T) {
	f := newUpdateFx(t)
	f.edit("", "\n[limits]\nrefuse_symlinks = true\n\n[listener]\nuser = \"example-listener\"\n")
	f.publish("1.2.7", "", "\n[limits]\nrefuse_symlinks = false\nallow_older = true\n", false)
	if err := f.update("1.2.7", false, false); err != nil {
		t.Fatalf("%v\n%s", err, f.out.String())
	}
	c := f.config()
	if !c.Limits.RefuseSymlinks {
		t.Fatal("the update turned off refuse_symlinks")
	}
	if c.Listener.User != "example-listener" {
		t.Fatalf("[listener] user = %q", c.Listener.User)
	}
	for _, want := range []string{"refuse_symlinks = true is kept (the recipe has false)", "allow_older = true is new"} {
		if !strings.Contains(f.out.String(), want) {
			t.Fatalf("no %q in:\n%s", want, f.out.String())
		}
	}
}

// whileFetching calls fn once, when the recipe is there and before its config
// is written: after the config and the record were read.
func (f *recipeFx) whileFetching(fn func()) {
	look, did := f.o.Fetcher.Look, false
	f.o.Fetcher.Look = func(n string) (string, error) {
		if !did {
			did = true
			fn()
		}
		return look(n)
	}
}

// Somebody changes the config or the record while an update downloads: an
// apply of the config instance after a tap, or another update. The update
// writes nothing, so it never undoes that.
func TestUpdateKeepsAChangeFromMeanwhile(t *testing.T) {
	for _, use := range []bool{false, true} {
		for what, change := range map[string]func(f *updateFx) error{
			"config": func(f *updateFx) error {
				return os.WriteFile(f.o.instanceConfig("config-repo"), []byte(f.text()+"[limits]\nmax_diff_lines = 7\n"), 0o600)
			},
			"no config": func(f *updateFx) error { return os.Remove(f.o.instanceConfig("config-repo")) },
			"record": func(f *updateFx) error {
				r := f.record()
				r.Version = "1.2.6"
				return os.WriteFile(recipe.RecordPath(f.etc, "config-repo"), r.Encode(), 0o644)
			},
		} {
			f := newUpdateFx(t)
			if use {
				if _, err := f.o.Fetcher.Fetch(context.Background(), strings.Replace(f.url, "1.2.3", "1.2.4", 2)); err != nil {
					t.Fatal(err)
				}
			}
			config, record := "", ""
			rp := recipe.RecordPath(f.etc, "config-repo")
			f.whileFetching(func() {
				if err := change(f); err != nil {
					t.Fatal(err)
				}
				b, _ := os.ReadFile(rp)
				config, record = f.text(), string(b)
			})
			err := f.update("1.2.4", use, false)
			if err == nil || !strings.Contains(err.Error(), "changed while this ran") || !strings.Contains(err.Error(), "Fix: ") {
				t.Errorf("%s, use %v: %v", what, use, err)
			}
			if b, _ := os.ReadFile(rp); f.text() != config || string(b) != record {
				t.Errorf("%s, use %v: the change is lost:\n%s\n%s", what, use, f.text(), b)
			}
			if baks, _ := filepath.Glob(f.o.instanceConfig("config-repo") + ".bak-*"); len(baks) != 0 {
				t.Errorf("%s, use %v: copies %v", what, use, baks)
			}
		}
	}
}

// An update of a recipe takes the lock of the updates for its writes: it
// gives up while somebody else holds it, and writes nothing after an update
// replaced the program.
func TestUpdateWritesUnderTheLock(t *testing.T) {
	t.Cleanup(configtest.ConfigInstance())
	f := newUpdateFx(t)
	before := f.text()
	free := holdUpdateLock(t, f.o.Setup)
	u := f.updater("1.2.4", false, false)
	u.Setup.LockWait = 300 * time.Millisecond
	if err := u.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "then run pullgate recipe update again") {
		t.Fatalf("with the lock taken: %v", err)
	}
	free()
	dir := t.TempDir()
	installed, next := filepath.Join(dir, "pullgate"), filepath.Join(dir, ".next")
	for _, p := range []string{installed, next} {
		if err := os.WriteFile(p, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	u = f.updater("1.2.4", false, false)
	self, err := os.Stat(installed)
	if err != nil {
		t.Fatal(err)
	}
	u.Setup.Binary, u.Setup.Self = installed, self
	f.whileFetching(func() {
		if err := os.Rename(next, installed); err != nil {
			t.Fatal(err)
		}
	})
	if err := u.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "an update replaced") {
		t.Fatalf("after an update: %v", err)
	}
	if f.text() != before || f.record().Version != "1.2.3" {
		t.Fatalf("written: %s", f.text())
	}
}

// The record cannot be written: the old config comes back before the lock is
// free, so nobody sees the new one.
func TestUpdatePutsTheConfigBackUnderTheLock(t *testing.T) {
	t.Cleanup(configtest.ConfigInstance())
	f := newUpdateFx(t)
	before := f.text()
	u, seen := f.updater("1.2.4", false, false), false
	now := u.Now
	u.Now = func() time.Time {
		if l, err := (state.Dir{Path: f.o.Setup.UpdateLockDir()}).Lock(false); !errors.Is(err, state.ErrBusy) {
			_ = l.Close()
			t.Errorf("a write without the lock: %v", err)
		}
		if f.text() != before { // the record is next
			seen = true
			rp := recipe.RecordPath(f.etc, "config-repo")
			if err := errors.Join(os.Remove(rp), os.Mkdir(rp, 0o700)); err != nil {
				t.Fatal(err)
			}
		}
		return now()
	}
	if err := u.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "was put back") {
		t.Fatalf("got %v", err)
	}
	if !seen || f.text() != before {
		t.Fatalf("not put back (written %v):\n%s", seen, f.text())
	}
}
