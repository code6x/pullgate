//go:build unix

package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/code6x/pullgate/internal/testgit"
)

func newGit(t *testing.T) (*Git, string) {
	t.Helper()
	testgit.NeedGit(t)
	d := testgit.PrivateDir(t)
	g := &Git{Dir: filepath.Join(d, "repo.git"), Home: d, UID: uint32(os.Geteuid())}
	if err := g.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return g, d
}

func TestFetchAncestorLogDiff(t *testing.T) {
	ctx := context.Background()
	r := testgit.New(t)
	a := r.Commit("first", map[string]string{"a.txt": "a", "dir/b.txt": "b"})
	b := r.Commit("second <b>", map[string]string{"a.txt": "a2", "c.txt": "c"})
	g, _ := newGit(t)
	tip, err := g.Fetch(ctx, r.Bare, "main")
	if err != nil {
		t.Fatal(err)
	}
	if tip != b {
		t.Fatalf("tip %s, want %s", tip, b)
	}
	if ok, err := g.IsAncestor(ctx, a, b); err != nil || !ok {
		t.Fatalf("a must be an ancestor of b: %v %v", ok, err)
	}
	if ok, err := g.IsAncestor(ctx, b, a); err != nil || ok {
		t.Fatalf("b is not an ancestor of a: %v %v", ok, err)
	}
	subs, n, err := g.Subjects(ctx, a, b, 50)
	if err != nil || n != 1 || len(subs) != 1 || subs[0] != "second <b>" {
		t.Fatalf("subjects %q %d %v", subs, n, err)
	}
	files, err := g.ChangedFiles(ctx, a, b)
	if err != nil || !slices.Equal(files, []string{"a.txt", "c.txt"}) {
		t.Fatalf("changed %q %v", files, err)
	}
	all, err := g.ChangedFiles(ctx, "", a)
	if err != nil || !slices.Equal(all, []string{"a.txt", "dir/b.txt"}) {
		t.Fatalf("all files %q %v", all, err)
	}
}

func TestFolder(t *testing.T) {
	ctx := context.Background()
	r := testgit.New(t)
	a := r.Commit("first", map[string]string{"app/a.txt": "a", "app/sub/b.txt": "b", "other/c.txt": "c", "file": "f"})
	b := r.Commit("other only", map[string]string{"other/c.txt": "c2"})
	c := r.Commit("app", map[string]string{"app/a.txt": "a2", "other/d.txt": "d"})
	g, d := newGit(t)
	if _, err := g.Fetch(ctx, r.Bare, "main"); err != nil {
		t.Fatal(err)
	}
	g.Folder = "app"
	ida, _ := g.FolderTree(ctx, a)
	idb, _ := g.FolderTree(ctx, b)
	idc, err := g.FolderTree(ctx, c)
	if err != nil || !ValidSHA(ida) || ida != idb || ida == idc {
		t.Fatalf("folder trees %q %q %q %v", ida, idb, idc, err)
	}
	for _, missing := range []string{"nope", "file", "app/a.txt", "ap"} {
		g.Folder = missing
		if id, err := g.FolderTree(ctx, a); err != nil || id != "" {
			t.Fatalf("%s is no folder: %q %v", missing, id, err)
		}
	}
	g.Folder = "app/sub"
	if id, err := g.FolderTree(ctx, a); err != nil || id == "" {
		t.Fatalf("a nested folder: %q %v", id, err)
	}
	g.Folder = "app"
	files, err := g.ChangedFiles(ctx, a, c)
	if err != nil || !slices.Equal(files, []string{"a.txt"}) {
		t.Fatalf("changed in the folder %q %v", files, err)
	}
	all, err := g.ChangedFiles(ctx, "", a)
	if err != nil || !slices.Equal(all, []string{"a.txt", "sub/b.txt"}) {
		t.Fatalf("all files of the folder %q %v", all, err)
	}
	subs, n, err := g.Subjects(ctx, a, c, 50)
	if err != nil || n != 1 || !slices.Equal(subs, []string{"app"}) {
		t.Fatalf("only the commits of the folder: %q %d %v", subs, n, err)
	}
	dest := filepath.Join(d, "tree")
	t.Cleanup(func() { _ = RemoveTree(dest) })
	if _, err := g.Export(ctx, c, dest, Limits{MaxFiles: 2}, -1); err != nil {
		t.Fatalf("the limits count only the folder: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "a.txt")); err != nil || string(b) != "a2" {
		t.Fatalf("the tree is the folder: %q %v", b, err)
	}
	if _, err := os.Lstat(filepath.Join(dest, "other")); err == nil {
		t.Fatal("the other folder must not be in the tree")
	}
	for _, bad := range []string{"", "/app", "../x", "a/../b", ".git", "a/.GIT/b", "a//b", "a/", "-x", ":(glob)*", "a b", strings.Repeat("a", 256)} {
		if ValidFolder(bad) == nil {
			t.Errorf("ValidFolder(%q) must fail", bad)
		}
	}
}

func TestFetchRefusesBadInput(t *testing.T) {
	g, _ := newGit(t)
	ctx := context.Background()
	if _, err := g.Fetch(ctx, "--upload-pack=touch /tmp/x", "main"); err == nil {
		t.Fatal("a url that starts with - must be refused")
	}
	for _, b := range []string{"-x", "a..b", "a b", "", "x.lock", "a//b"} {
		if _, err := g.Fetch(ctx, "/nowhere", b); err == nil {
			t.Fatalf("branch %q must be refused", b)
		}
	}
}

func TestRunRefusesUnsafeGitDir(t *testing.T) {
	g, _ := newGit(t)
	if err := os.Chmod(filepath.Join(g.Dir, "config"), 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(context.Background(), "rev-parse", "--git-dir"); err == nil || !strings.Contains(err.Error(), "git refused") {
		t.Fatalf("root must refuse git in a directory others can write, got %v", err)
	}
}

func TestInitRefusesUnsafeParent(t *testing.T) {
	testgit.NeedGit(t)
	d := t.TempDir()
	if err := os.Chmod(d, 0o777); err != nil {
		t.Fatal(err)
	}
	g := &Git{Dir: filepath.Join(d, "repo.git"), Home: d, UID: uint32(os.Geteuid())}
	if err := g.Init(context.Background()); err == nil {
		t.Fatal("init under a directory others can write must be refused")
	}
}

func TestHooksDoNotRun(t *testing.T) {
	ctx := context.Background()
	r := testgit.New(t)
	r.Commit("one", map[string]string{"a": "1"})
	g, d := newGit(t)
	marker := filepath.Join(d, "hook-ran")
	hooks := filepath.Join(g.Dir, "hooks")
	if err := os.MkdirAll(hooks, 0o700); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ntouch " + marker + "\n"
	for _, h := range []string{"reference-transaction", "post-checkout", "fsmonitor-watchman"} {
		if err := os.WriteFile(filepath.Join(hooks, h), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.Fetch(ctx, r.Bare, "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a hook ran")
	}
}

func TestExport(t *testing.T) {
	ctx := context.Background()
	r := testgit.New(t)
	r.Commit("one", map[string]string{
		"conf/app.toml":  "x = 1\n",
		"run.sh":         "#!/bin/sh\necho hi\n",
		".gitattributes": "*.toml filter=evil export-ignore\n*.sh export-subst\n",
	})
	if err := os.Chmod(filepath.Join(r.Work, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(r.Work, "link")); err != nil {
		t.Fatal(err)
	}
	sha := r.Commit("two $Format:%H$", nil)
	g, d := newGit(t)
	if _, err := g.Fetch(ctx, r.Bare, "main"); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(d, "tree")
	tr, err := g.Export(ctx, sha, dest, Limits{MaxFiles: 100, MaxBytes: 1 << 20}, -1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = RemoveTree(dest) })
	if len(tr.Submodules) != 0 {
		t.Fatalf("submodules %v", tr.Submodules)
	}
	if len(tr.Symlinks) != 1 || tr.Symlinks[0] != (Symlink{Path: "link", Target: "/etc/passwd"}) {
		t.Fatalf("symlinks out of the tree: %v", tr.Symlinks)
	}
	got, err := os.ReadFile(filepath.Join(dest, "conf/app.toml"))
	if err != nil || string(got) != "x = 1\n" {
		t.Fatalf("export-ignore or a filter applied: %q %v", got, err)
	}
	if got, _ := os.ReadFile(filepath.Join(dest, "run.sh")); string(got) != "#!/bin/sh\necho hi\n" {
		t.Fatalf("export-subst applied: %q", got)
	}
	fi, err := os.Lstat(filepath.Join(dest, "run.sh"))
	if err != nil || fi.Mode().Perm() != 0o555 {
		t.Fatalf("run.sh mode %v %v", fi.Mode(), err)
	}
	fi, err = os.Lstat(filepath.Join(dest, "link"))
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the symlink must stay a symlink")
	}
	fi, err = os.Lstat(filepath.Join(dest, "conf"))
	if err != nil || fi.Mode().Perm() != 0o555 {
		t.Fatalf("conf must be read-only: %v", fi.Mode())
	}
	if err := os.WriteFile(filepath.Join(dest, "conf", "new"), []byte("x"), 0o600); err == nil && os.Geteuid() != 0 {
		t.Fatal("the tree must be read-only")
	}
	if err := RemoveTree(dest); err != nil {
		t.Fatal(err)
	}
}

// Two names of a commit that are one file on the volume (macOS): the commit
// is refused as bad, and not tried again without a word.
func TestExportOfTwoNamesForOneFile(t *testing.T) {
	ctx := context.Background()
	g, d := newGit(t)
	if err := os.WriteFile(filepath.Join(d, "probe"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := os.Lstat(filepath.Join(d, "PROBE"))
	one := err == nil
	for _, names := range [][2]string{{"README.md", "readme.md"}, {"Gate/a", "gate/b"}, {"Gate/a", "gate"}, {"Gate", "gate/a"}} {
		r := testgit.New(t)
		r.Commit("one", map[string]string{"x": "x\n"})
		blob := r.Git("rev-parse", "HEAD:x")
		for _, n := range names {
			r.Git("-c", "core.ignoreCase=false", "update-index", "--add", "--cacheinfo", "100644,"+blob+","+n)
		}
		r.Git("commit", "--quiet", "-m", "two names")
		r.Push("HEAD")
		sha := r.Git("rev-parse", "HEAD")
		if _, err := g.Fetch(ctx, r.Bare, "main"); err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(d, "tree")
		_, err := g.Export(ctx, sha, dest, Limits{}, -1)
		var h *HostileError
		if one && (!errors.As(err, &h) || !strings.Contains(h.Msg, "same file on this host") || !strings.HasSuffix(h.Msg, `: "`+strings.TrimSuffix(names[1], "/b")+`"`) && names[1] != "gate/a" || !strings.Contains(h.Msg, "Fix: ")) || !one && err != nil {
			t.Errorf("%v, one file: %v: %v", names, one, err)
		}
		if err := RemoveTree(dest); err != nil {
			t.Fatal(err)
		}
	}
	// The same on a volume where the case counts: the name is there.
	if err := os.Mkdir(filepath.Join(d, "gate"), 0o700); err != nil {
		t.Fatal(err)
	}
	var h *HostileError
	if _, err := mkParents(d, "gate/b", map[string]bool{d: true}); !errors.As(err, &h) || !strings.HasSuffix(h.Msg, `: "gate"`) {
		t.Errorf("a folder that is there: %v", err)
	}
	long := strings.Repeat("x", 300)
	if _, err := mkParents(d, long+"/b", map[string]bool{d: true}); !errors.As(err, &h) || !strings.HasPrefix(h.Msg, "a name or a symlink target is too long for this host. Fix: ") || strings.Contains(h.Msg, d) {
		t.Errorf("a name that is too long: %v", err)
	}
	if _, err := mkParents(filepath.Join(d, "none"), "gate/b", map[string]bool{}); err == nil || errors.As(err, &h) {
		t.Errorf("another error is not a bad commit: %v", err)
	}
}

// A symlink that Linux cannot have is a problem of the commit.
func TestExportOfABadSymlink(t *testing.T) {
	ctx := context.Background()
	g, d := newGit(t)
	r := testgit.New(t)
	for what, target := range map[string]string{"has no target": "", "holds a NUL": "a\x00b", "is too long": strings.Repeat("a/", 2100)} {
		f := filepath.Join(d, "target")
		if err := os.WriteFile(f, []byte(target), 0o600); err != nil {
			t.Fatal(err)
		}
		blob := r.Git("hash-object", "-w", f)
		r.Git("update-index", "--add", "--cacheinfo", "120000,"+blob+",link")
		r.Git("commit", "--quiet", "-m", what)
		r.Push("HEAD")
		if _, err := g.Fetch(ctx, r.Bare, "main"); err != nil {
			t.Fatal(err)
		}
		var h *HostileError
		_, err := g.Export(ctx, r.Git("rev-parse", "HEAD"), filepath.Join(d, "tree"), Limits{}, -1)
		if !errors.As(err, &h) || !strings.Contains(h.Msg, what+". Fix: ") || !strings.HasSuffix(h.Msg, `"link"`) {
			t.Errorf("%s: %v", what, err)
		}
	}
}

// A tree of few files can have very many folders.
func TestExportStopsAtManyFolders(t *testing.T) {
	ctx := context.Background()
	r := testgit.New(t)
	r.Commit("one", map[string]string{"a": "12345"})
	oid, args := r.Git("rev-parse", "HEAD:a"), []string{"update-index", "--add"}
	for i := range 101 {
		args = append(args, "--cacheinfo", fmt.Sprintf("100644,%s,%d/%sx", oid, i, strings.Repeat("d/", 99)))
	}
	r.Git(args...)
	r.Git("commit", "--quiet", "-m", "folders")
	r.Push("HEAD")
	g, d := newGit(t)
	if _, err := g.Fetch(ctx, r.Bare, "main"); err != nil {
		t.Fatal(err)
	}
	_, err := g.Export(ctx, r.Git("rev-parse", "HEAD"), filepath.Join(d, "t"), Limits{MaxFiles: 200}, -1)
	var he *HostileError
	if !errors.As(err, &he) || !strings.Contains(err.Error(), "more than 10000 folders") {
		t.Fatalf("want a refused commit, got %v", err)
	}
	left, _ := filepath.Glob(filepath.Join(d, "t*"))
	tmps, _ := filepath.Glob(filepath.Join(d, ".tmp-*"))
	if len(left)+len(tmps) != 0 {
		t.Fatalf("a refused commit must leave no tree: %v %v", left, tmps)
	}
	// A path that no Linux can write is refused before the folders are counted.
	r.Git("update-index", "--add", "--cacheinfo", "100644,"+oid+","+strings.Repeat("d", 200)+strings.Repeat("/"+strings.Repeat("d", 200), 20))
	r.Git("commit", "--quiet", "-m", "a long path")
	r.Push("HEAD")
	if _, err := g.Fetch(ctx, r.Bare, "main"); err != nil {
		t.Fatal(err)
	}
	_, err = g.Export(ctx, r.Git("rev-parse", "HEAD"), filepath.Join(d, "t"), Limits{MaxFiles: 200}, -1)
	if !errors.As(err, &he) || !strings.Contains(err.Error(), "has 4220 bytes") || len(err.Error()) > 400 {
		t.Fatalf("want a refused commit, got %v", err)
	}
	// Few files below each other have more folders than files: fine.
	es := []entry{{path: "a/b/c/d"}, {path: "a/b/e/f"}, {path: "x"}}
	if moreFoldersThan(es, 4) || !moreFoldersThan(es, 3) {
		t.Fatal("these are four folders")
	}
}

func TestExportLimitsAndSubmodules(t *testing.T) {
	ctx := context.Background()
	r := testgit.New(t)
	r.Commit("one", map[string]string{"a": "12345", "b": "67890"})
	other := r.Git("rev-parse", "HEAD")
	r.Git("update-index", "--add", "--cacheinfo", "160000,"+other+",sub")
	r.Git("commit", "--quiet", "-m", "with a submodule")
	r.Push("HEAD")
	sha := r.Git("rev-parse", "HEAD")
	g, d := newGit(t)
	if _, err := g.Fetch(ctx, r.Bare, "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Export(ctx, sha, filepath.Join(d, "t1"), Limits{MaxFiles: 2}, -1); err == nil {
		t.Fatal("max_files must stop the export")
	}
	if _, err := g.Export(ctx, sha, filepath.Join(d, "t2"), Limits{MaxBytes: 9}, -1); err == nil {
		t.Fatal("max_tree_bytes must stop the export")
	}
	left, _ := filepath.Glob(filepath.Join(d, "t2*"))
	tmps, _ := filepath.Glob(filepath.Join(d, ".tmp-*"))
	if len(left)+len(tmps) != 0 {
		t.Fatalf("a failed export must leave no tree: %v %v", left, tmps)
	}
	tr, err := g.Export(ctx, sha, filepath.Join(d, "t3"), Limits{MaxFiles: 10, MaxBytes: 100}, -1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = RemoveTree(filepath.Join(d, "t3")) })
	if !slices.Equal(tr.Submodules, []string{"sub"}) {
		t.Fatalf("submodules %v", tr.Submodules)
	}
	if _, err := os.Lstat(filepath.Join(d, "t3", "sub")); err == nil {
		t.Fatal("a submodule must not be written")
	}
}

func TestMain(m *testing.M) {
	syscall.Umask(0o077)
	os.Exit(m.Run())
}

func TestLocalPathAndLocalRepoCheck(t *testing.T) {
	for url, want := range map[string]string{
		"/srv/x.git": "/srv/x.git", "file:///srv/x.git": "/srv/x.git",
		"ssh://git@git.example.com/x.git": "", "git@git.example.com:x.git": "",
		"ssh://git.example.com/x.git": "", "ssh://git@git.example.com:2222/x.git": "", "ssh://git@[2001:db8::1]:22/x.git": "",
		"ssh://git@git.example.com:/x.git": "", "ssh://a@b@git.example.com/~a/x.git": "",
		"ssh://git@2001:db8::1/x.git": "", "ssh://[git@git.example.com:2222]/x.git": "", "ssh://git@[fe80::1%eth0]/x.git": "", "git.example.com:x@y.git": "",
	} {
		got, err := LocalPath(url)
		if err != nil || got != want {
			t.Errorf("%q: %q %v", url, got, err)
		}
	}
	for _, url := range []string{
		"https://git.example.com/x.git", "git://x/y", "rel/path", "file://rel", "-oProxy", "",
		"https://git:hunter2@git.example.com/x.git", "https://hunter2@git.example.com/x.git", "hunter2", "file://hunter2", "-hunter2",
		"ssh://git:hunter2@git.example.com/x.git", "ssh://git:hunter2/x@git.example.com/x.git", "ssh://:hunter2@git.example.com/x.git", "ssh://git.example.com",
		"git:hunter2@git.example.com:x.git", "git:hunter2/x@git.example.com:x.git", "ssh://git%3Ahunter2@git.example.com/x.git", "ssh://git%3ahunter2@git.example.com/x.git",
		"ssh://[git:hunter2@git.example.com]/x.git", "ssh://[git%3Ahunter2@git.example.com]/x.git", ":hunter2@git.example.com:x.git", "git:hunt@er2@git.example.com:x.git",
	} {
		if _, err := LocalPath(url); err == nil || !strings.Contains(err.Error(), "Fix: ") || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%q must be refused, and not shown: %v", url, err)
		}
	}
	r := testgit.New(t)
	r.Commit("one", map[string]string{"a": "1"})
	if err := os.Chmod(r.Bare, 0o777); err != nil {
		t.Fatal(err)
	}
	g, _ := newGit(t)
	if _, err := g.Fetch(context.Background(), r.Bare, "main"); err == nil {
		t.Fatal("a local repo that others can write must be refused")
	}
	g.Key = "/k ey"
	g.KnownHosts = "/kh"
	if _, err := g.Fetch(context.Background(), "ssh://git@git.example.com/x.git", "main"); err == nil {
		t.Fatal("a key path with a space must be refused")
	}
}

func TestCheckPath(t *testing.T) {
	for _, p := range []string{"a", "a/b", ".github/x", "a.git", "gitx"} {
		if err := CheckPath(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, p := range []string{"", "/a", "a//b", "../a", "a/../b", ".git/config", "x/.GIT/hooks", "a/./b", "a\x00b"} {
		if err := CheckPath(p); err == nil {
			t.Errorf("%q must be refused", p)
		}
	}
}

func TestParseLsTreeRejectsBadLines(t *testing.T) {
	for _, in := range []string{"100644 blob abc 5\tx\x00", "100644 blob\tx\x00", "garbage\x00"} {
		if _, err := parseLsTree([]byte(in)); err == nil {
			t.Errorf("%q must be refused", in)
		}
	}
}

// Every option of ssh counts: without one, ssh can use a key, a host key or a
// file that is not the one of the config.
func TestSSHCommand(t *testing.T) {
	want := "ssh -F /dev/null -i '/etc/pullgate/a key' -o IdentitiesOnly=yes -o IdentityAgent=none" +
		" -o UserKnownHostsFile='/etc/pullgate/known hosts' -o GlobalKnownHostsFile=/dev/null" +
		" -o StrictHostKeyChecking=yes -o CheckHostIP=no -o BatchMode=yes"
	if got := sshCommand("/etc/pullgate/a key", "/etc/pullgate/known hosts"); got != want {
		t.Errorf("ssh command:\n%s\nwant:\n%s", got, want)
	}
}
