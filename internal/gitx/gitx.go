// Package gitx runs git as root, safely (rule 6, DESIGN.md section 6).
//
// Every call checks the git directory and the version of git first, runs
// git with an empty environment and no system or global config, with hooks
// and fsmonitor off, only the ssh and file protocols, a timeout and an
// output cap.
package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// MaxOutput is the most output that pullgate keeps from one git command
// (the tree export streams and has its own caps).
const MaxOutput = 16 << 20

var (
	shaRE    = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	branchRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)
)

// ValidSHA reports whether s is a full SHA-1 or SHA-256 object name.
func ValidSHA(s string) bool { return shaRE.MatchString(s) }

// ValidBranch reports whether b is a safe branch name: it cannot be read as
// an option, and has no "..", "//", "@{" or ".lock" end.
func ValidBranch(b string) bool {
	return branchRE.MatchString(b) && !strings.Contains(b, "..") &&
		!strings.Contains(b, "//") && !strings.HasSuffix(b, "/") &&
		!strings.HasSuffix(b, ".lock") && !strings.HasSuffix(b, ".")
}

// Git runs git on one bare repo.
type Git struct {
	Dir         string        // the bare git directory, owned by UID
	Home        string        // HOME for git and ssh
	UID         uint32        // the user that must own Dir (root in production)
	Key         string        // the deploy key, for ssh URLs
	KnownHosts  string        // the pinned host keys, for ssh URLs
	Timeout     time.Duration // per command; 0 means 10 minutes
	WindowsRoot string        // protected Windows root; its ancestors must already be trusted
	WindowsGit  string        // absolute Git for Windows executable in an administrator-controlled install
	// Folder is [repo] dir: a folder of the repo that is the whole tree
	// of the instance. Empty means the whole repo (DESIGN.md section 5).
	Folder string
	// checked is the git whose version CheckVersion checked. On macOS
	// the commands run only this one.
	checked string
}

func (g *Git) timeout() time.Duration {
	if g.Timeout <= 0 {
		return 10 * time.Minute
	}
	return g.Timeout
}

// baseArgs come before every git subcommand.
func (g *Git) baseArgs() []string {
	return []string{
		"--git-dir=" + g.Dir,
		"-c", "core.hooksPath=" + gitNull,
		"-c", "core.fsmonitor=false",
		"-c", "protocol.allow=never",
		"-c", "protocol.ssh.allow=always",
		"-c", "protocol.file.allow=always",
		"-c", "submodule.recurse=false",
		"-c", "fetch.recurseSubmodules=false",
		"-c", "core.attributesFile=" + gitNull,
		"-c", "transfer.fsckObjects=true",
		"-c", "gc.auto=0",
		"-c", "maintenance.auto=false",
	}
}

// command is a git command with baseArgs before args.
func (g *Git) command(ctx context.Context, args ...string) *exec.Cmd {
	return g.program(ctx, append(g.baseArgs(), args...)...)
}

// capWriter keeps at most n bytes and drops the rest.
type capWriter struct {
	buf bytes.Buffer
	n   int
	cut bool
}

func (w *capWriter) Write(p []byte) (int, error) {
	if room := w.n - w.buf.Len(); room > 0 {
		if len(p) > room {
			w.buf.Write(p[:room])
			w.cut = true
		} else {
			w.buf.Write(p)
		}
	} else if len(p) > 0 {
		w.cut = true
	}
	return len(p), nil
}

// Run checks the git directory and runs one git command.
func (g *Git) Run(ctx context.Context, args ...string) ([]byte, error) {
	if err := g.checkTree(g.Dir); err != nil {
		return nil, fmt.Errorf("git refused: %w", err)
	}
	return g.runUnchecked(ctx, args...)
}

// runUnchecked runs git without the directory check. Only Init uses it,
// on a new, empty directory under checked parents.
func (g *Git) runUnchecked(ctx context.Context, args ...string) ([]byte, error) {
	if _, err := g.CheckVersion(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, g.timeout())
	defer cancel()
	cmd := g.command(ctx, args...)
	out := &capWriter{n: MaxOutput}
	errOut := &capWriter{n: 4096}
	cmd.Stdout = out
	cmd.Stderr = errOut
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(errOut.buf.String()))
	}
	if out.cut {
		return nil, fmt.Errorf("git %s: the output is larger than %d bytes", args[0], MaxOutput)
	}
	return out.buf.Bytes(), nil
}

// Init makes the bare repo when it does not exist yet. The directory above
// it must be safe (rule 6). It checks the version of git first, also when
// the repo exists: so a run says it before it fetches, and a git that is
// too old leaves no empty directory that a later Init would take as good.
func (g *Git) Init(ctx context.Context) error {
	if _, err := g.CheckVersion(ctx); err != nil {
		return err
	}
	if _, err := os.Lstat(g.Dir); err == nil {
		return g.checkTree(g.Dir)
	}
	if err := g.checkDir(filepath.Dir(g.Dir)); err != nil {
		return fmt.Errorf("git init refused: %w", err)
	}
	if err := g.makeRepoDir(); err != nil {
		return fmt.Errorf("make %s: %w", g.Dir, err)
	}
	if _, err := g.runUnchecked(ctx, "init", "--quiet", "--bare", "--template=", g.Dir); err != nil {
		return err
	}
	return g.checkNewRepo()
}

// SetApplied moves refs/pullgate/applied to sha, so git keeps that commit.
func (g *Git) SetApplied(ctx context.Context, sha string) error {
	if !ValidSHA(sha) {
		return errors.New("set applied: not a full SHA")
	}
	_, err := g.Run(ctx, "update-ref", "refs/pullgate/applied", sha)
	return err
}

// TipRef is the ref that holds the fetched branch tip.
const TipRef = "refs/pullgate/tip"

// Fetch fetches branch from url and returns the full SHA of its tip. A
// local repo must pass the same check as the clone (rule 6), because git
// runs git-upload-pack in it.
func (g *Git) Fetch(ctx context.Context, url, branch string) (string, error) {
	local, err := LocalPath(url)
	if err != nil {
		return "", err
	}
	if local != "" {
		if err := g.checkTree(local); err != nil {
			return "", fmt.Errorf("the local repo %s is not safe for root: %w", local, err)
		}
	} else if !g.sshAllowed() {
		return "", errors.New("an ssh url needs safe absolute paths for deploy_key and known_hosts. Fix: set both in [repo] of the config")
	}
	if !ValidBranch(branch) {
		return "", fmt.Errorf("the branch name %q is not allowed. Fix: set [repo] branch to a plain branch name", branch)
	}
	if _, err := g.Run(ctx, "fetch", "--quiet", "--no-tags", "--no-recurse-submodules",
		"--no-write-fetch-head", "--no-auto-gc", "--", g.fetchURL(url, local), "+refs/heads/"+branch+":"+TipRef); err != nil {
		return "", err
	}
	return g.RevParse(ctx, TipRef)
}

// RevParse returns the full SHA of the commit that rev names.
func (g *Git) RevParse(ctx context.Context, rev string) (string, error) {
	out, err := g.Run(ctx, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(string(out))
	if !ValidSHA(sha) {
		return "", fmt.Errorf("git rev-parse gave %q, not a full SHA", sha)
	}
	return sha, nil
}

// HasCommit reports whether the clone has the commit sha. A missing
// commit is false with no error; any other git error is an error.
func (g *Git) HasCommit(ctx context.Context, sha string) (bool, error) {
	if !ValidSHA(sha) {
		return false, errors.New("has commit: not a full SHA")
	}
	_, err := g.Run(ctx, "rev-parse", "--verify", "--quiet", "--end-of-options", sha+"^{commit}")
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// IsAncestor reports whether a is an ancestor of b (or equal to it).
func (g *Git) IsAncestor(ctx context.Context, a, b string) (bool, error) {
	if !ValidSHA(a) || !ValidSHA(b) {
		return false, errors.New("is-ancestor: not a full SHA")
	}
	_, err := g.Run(ctx, "merge-base", "--is-ancestor", a, b)
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// pathspec limits a log to Folder: the paths after "--".
func (g *Git) pathspec() []string {
	if g.Folder == "" {
		return nil
	}
	return []string{":(top,literal)" + g.Folder}
}

// treeish is what Export and ChangedFiles read of sha: the commit, or
// its folder Folder.
func (g *Git) treeish(sha string) string {
	if g.Folder == "" {
		return sha
	}
	return sha + ":" + g.Folder
}

// FolderTree returns the git tree ID of Folder in commit sha, and "" when
// sha has no such folder (also when the path is a file or a submodule).
// Two commits with the same ID have the same files in the folder.
func (g *Git) FolderTree(ctx context.Context, sha string) (string, error) {
	if !ValidSHA(sha) {
		return "", errors.New("folder tree: not a full SHA")
	}
	if err := ValidFolder(g.Folder); err != nil {
		return "", err
	}
	out, err := g.Run(ctx, "ls-tree", "-l", "-z", "--full-tree", sha, "--", ":(literal)"+g.Folder)
	if err != nil {
		return "", err
	}
	es, err := parseLsTree(out)
	if err != nil {
		return "", err
	}
	for _, e := range es {
		if e.path == g.Folder && e.typ == "tree" && e.mode == "040000" {
			return e.oid, nil
		}
	}
	return "", nil
}

// Folders returns the path of every folder in the tree of sha (with
// Folder: of every folder in it, relative to it).
func (g *Git) Folders(ctx context.Context, sha string) ([]string, error) {
	if !ValidSHA(sha) {
		return nil, errors.New("folders: not a full SHA")
	}
	out, err := g.Run(ctx, "ls-tree", "-r", "-d", "-z", "--name-only", "--full-tree", g.treeish(sha))
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 }), nil
}

// ValidFolder checks [repo] dir: a relative path of the repo, with no
// empty, ".", ".." or ".git" part, and only plain characters.
func ValidFolder(d string) error {
	if d == "" {
		return errors.New("the folder is empty")
	}
	if len(d) > 255 {
		return errors.New("the folder is longer than 255 characters")
	}
	if !folderRE.MatchString(d) {
		return fmt.Errorf("%q may hold only A-Z a-z 0-9 . _ - and /, and must not start with - or /", d)
	}
	for _, part := range strings.Split(d, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return fmt.Errorf("%q has a part %q: an empty part, \".\", \"..\" and \".git\" are not allowed", d, part)
		}
	}
	return nil
}

var folderRE = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._/-]*$`)

// Subjects returns the subjects of the commits in old..sha (all commits of
// sha when old is empty), newest first, at most max, and the total count.
// With Folder, only the commits that change the folder count.
func (g *Git) Subjects(ctx context.Context, old, sha string, max int) ([]string, int, error) {
	rng := sha
	if old != "" {
		rng = old + ".." + sha
	}
	out, err := g.Run(ctx, append([]string{"rev-list", "--count", rng, "--"}, g.pathspec()...)...)
	if err != nil {
		return nil, 0, err
	}
	total, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return nil, 0, fmt.Errorf("git rev-list --count: %w", err)
	}
	out, err = g.Run(ctx, append([]string{"log", "-z", "--no-color", "--no-mailmap", "--format=%s", "--max-count=" + strconv.Itoa(max), rng, "--"}, g.pathspec()...)...)
	if err != nil {
		return nil, 0, err
	}
	var subs []string
	for _, s := range strings.Split(string(out), "\x00") {
		if s != "" {
			subs = append(subs, s)
		}
	}
	return subs, total, nil
}

// ChangedFiles returns the paths that differ between old and sha. With an
// empty old, it returns every path of sha. With Folder, both are the
// folder, and the paths are relative to it.
func (g *Git) ChangedFiles(ctx context.Context, old, sha string) ([]string, error) {
	if (old != "" && !ValidSHA(old)) || !ValidSHA(sha) {
		return nil, errors.New("changed files: not a full SHA")
	}
	var out []byte
	var err error
	if old == "" {
		out, err = g.Run(ctx, "ls-tree", "-r", "-z", "--full-tree", "--name-only", g.treeish(sha))
	} else {
		out, err = g.Run(ctx, "diff-tree", "-r", "-z", "--no-renames", "--no-commit-id", "--name-only", g.treeish(old), g.treeish(sha), "--")
	}
	if err != nil {
		return nil, err
	}
	var files []string
	for _, f := range strings.Split(string(out), "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	return files, nil
}

// discard reads and drops n bytes.
func discard(r io.Reader, n int64) error {
	_, err := io.CopyN(io.Discard, r, n)
	return err
}
