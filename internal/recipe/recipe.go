// Package recipe fetches a recipe: a tarball of an instance's scripts and
// config template in a GitHub release, checked like a release of pullgate
// (DESIGN.md section 19). "pullgate recipe fetch" downloads it, checks its
// SHA-256 and its build attestation, and unpacks it into a folder that
// only root can write.
package recipe

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/ghkeep"
	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/source"
	"github.com/code6x/pullgate/internal/source/sourcegithub"
	"github.com/code6x/pullgate/internal/verify"
	"github.com/code6x/pullgate/internal/verify/verifygh"
)

// Limits of the downloads and of the unpack, in bytes and files.
const (
	MaxSmall   = 1 << 20  // SHA256SUMS, the bundle
	MaxTarball = 64 << 20 // the tarball, as it is downloaded
	MaxFile    = 16 << 20 // one file in it
	MaxTotal   = 64 << 20 // all files in it
	MaxFiles   = 1000
)

// ManifestName is the manifest at the root of the tarball.
const ManifestName = "pullgate-recipe.toml"

// DefaultDir is the folder of the recipes.
const DefaultDir = "/usr/local/lib/pullgate/recipes"

// RecordName is the record of the unpack, in the version folder.
const RecordName = ".pullgate-recipe.json"

// GHMinVersion is the oldest gh that may check the attestation, as in
// install.sh.
const GHMinVersion = "2.93.0"

// DefaultWorkflow is the workflow that must have built the tarball.
const DefaultWorkflow = ".github/workflows/release.yml"

// Source is a checked recipe: the release file of a project of a
// release source (DESIGN.md section 31).
type Source struct {
	URL     string // as given; "" for a recipe named by --base and --project
	Base    string // the base URL of the release source
	Owner   string
	Repo    string
	Version string // X.Y.Z
	File    string // FILE.tar.gz
	Test    bool   // a test server on http://127.0.0.1:PORT
	// Plugin is the ID of the release source; "" is source-github.
	Plugin string
}

// Tag is vX.Y.Z.
func (s Source) Tag() string { return "v" + s.Version }

// Slug is OWNER/REPO.
func (s Source) Slug() string { return s.Owner + "/" + s.Repo }

// WithVersion is the same release file of version v: the version in the
// file name is changed too.
func (s Source) WithVersion(v string) Source {
	n := s
	n.Version, n.File = v, strings.ReplaceAll(s.File, s.Version, v)
	if s.URL != "" {
		n.URL = sourcegithub.URL(s.Ref(), v, n.File)
	}
	return n
}

// Ref is the source ref of the project.
func (s Source) Ref() source.Ref { return source.Ref{Base: s.Base, Project: s.Slug()} }

// SourceID is the ID of the release source.
func (s Source) SourceID() string {
	if s.Plugin == "" {
		return source.GitHub
	}
	return s.Plugin
}

// ParseURL checks a recipe URL: the URL of a file of a GitHub release,
// https://github.com/OWNER/REPO/releases/download/vX.Y.Z/FILE.tar.gz, or
// the same path on a test server http://127.0.0.1:PORT. source-github
// knows the form (DESIGN.md section 31).
func ParseURL(u string) (Source, error) {
	f, ok := sourcegithub.ParseURL(u)
	if !ok || strings.Contains(u, "/../") {
		shown := fmt.Sprintf("%q", u)
		if strings.Contains(u, "@") {
			// It may hold a password: never show it.
			shown = "(not shown: it has a user part)"
		}
		return Source{}, fmt.Errorf("the recipe URL %s is not a file of a GitHub release. Fix: give %s (no \"latest\", no other host), or name another release source with --source, --base and --project", shown, sourcegithub.URL(source.Ref{Base: sourcegithub.Base, Project: "OWNER/REPO"}, "X.Y.Z", "FILE.tar.gz"))
	}
	owner, repo, _ := strings.Cut(f.Ref.Project, "/")
	return Source{URL: u, Base: f.Ref.Base, Owner: owner, Repo: repo, Version: f.Version, File: f.Name, Test: source.IsTest(f.Ref.Base)}, nil
}

var (
	slugRE = regexp.MustCompile(`^([A-Za-z0-9_][A-Za-z0-9_.-]{0,99})/([A-Za-z0-9_-][A-Za-z0-9_.-]{0,99})$`)
	fileRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.+-]{0,200}\.tar\.gz$`)
)

// ValidFile reports whether f is the name of a recipe file: FILE.tar.gz
// of A-Za-z0-9_.+-, that starts with a letter or a digit.
func ValidFile(f string) bool { return fileRE.MatchString(f) }

// NewSource checks a recipe that a release source names: the base URL,
// the project OWNER/REPO, the version X.Y.Z and FILE.tar.gz. plugin ""
// is source-github.
func NewSource(plugin, base, project, version, file string) (Source, error) {
	m := slugRE.FindStringSubmatch(project)
	switch {
	case source.CheckBase(base) != nil:
		return Source{}, fmt.Errorf("--base: %w", source.CheckBase(base))
	case m == nil:
		return Source{}, fmt.Errorf("--project %q is not OWNER/REPO. Fix: give the project as OWNER/REPO; its build attestation must name this repository", project)
	case !versionRE.MatchString(version):
		return Source{}, fmt.Errorf("--version %q is not X.Y.Z", version)
	case !fileRE.MatchString(file):
		return Source{}, fmt.Errorf("the file %q is not a name FILE.tar.gz of A-Za-z0-9_.+-", file)
	}
	return Source{Base: base, Owner: m[1], Repo: m[2], Version: version, File: file, Test: source.IsTest(base), Plugin: plugin}, nil
}

// Instance is one instance of the manifest.
type Instance struct {
	Name     string   `toml:"name"`
	Config   string   `toml:"config"`
	Requires []string `toml:"requires"`
	Setup    []string `toml:"setup"`
}

// Manifest is pullgate-recipe.toml.
type Manifest struct {
	Format    int        `toml:"format"`
	Version   string     `toml:"version"` // X.Y.Z: must be the tag of the release (signed with the tarball)
	Instances []Instance `toml:"instance"`
}

var (
	progRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	versionRE  = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,8})\.(?:0|[1-9][0-9]{0,8})\.(?:0|[1-9][0-9]{0,8})$`) // no leading zeros: one version, one name
	workflowRE = regexp.MustCompile(`^\.github/workflows/[A-Za-z0-9_-][A-Za-z0-9_.-]*\.ya?ml$`)
	relRE      = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]*(/[A-Za-z0-9_][A-Za-z0-9_.+-]*)*$`)
)

// ParseManifest reads and checks the manifest. An unknown key is an
// error.
func ParseManifest(b []byte) (*Manifest, error) {
	var m Manifest
	md, err := toml.Decode(string(b), &m)
	if err != nil {
		return nil, fmt.Errorf("%s: %w. Fix: correct the recipe", ManifestName, err)
	}
	if err := config.ExactKeys(md); err != nil {
		return nil, fmt.Errorf("%s: %w", ManifestName, err)
	}
	if u := md.Undecoded(); len(u) > 0 {
		return nil, fmt.Errorf("%s: unknown key %q. Fix: the recipe is for a newer pullgate, or wrong", ManifestName, u[0].String())
	}
	if m.Format != 1 {
		return nil, fmt.Errorf("%s: format = %d; this pullgate reads format 1. Fix: update pullgate, or use a recipe of format 1", ManifestName, m.Format)
	}
	if !versionRE.MatchString(m.Version) {
		return nil, fmt.Errorf("%s: version %q is not X.Y.Z. Fix: the recipe must say its own version", ManifestName, m.Version)
	}
	if len(m.Instances) == 0 {
		return nil, fmt.Errorf("%s: no [[instance]]. Fix: the recipe must name at least one instance", ManifestName)
	}
	seen := map[string]bool{}
	for _, in := range m.Instances {
		switch {
		case !config.ValidName(in.Name) || seen[in.Name]:
			return nil, fmt.Errorf("%s: instance name %q is not valid or given twice", ManifestName, in.Name)
		case !relRE.MatchString(in.Config) || strings.Contains(in.Config, ".."):
			return nil, fmt.Errorf("%s: instance %s: config %q is not a path in the recipe", ManifestName, in.Name, in.Config)
		case len(in.Setup) > 0 && (!relRE.MatchString(in.Setup[0]) || strings.Contains(in.Setup[0], "..")):
			return nil, fmt.Errorf("%s: instance %s: setup %q is not a program in the recipe", ManifestName, in.Name, in.Setup[0])
		}
		for _, r := range in.Requires {
			if !progRE.MatchString(r) {
				return nil, fmt.Errorf("%s: instance %s: requires %q is not a program name", ManifestName, in.Name, r)
			}
		}
		seen[in.Name] = true
	}
	return &m, nil
}

// LookPath finds a program of requires; tests give a fake.
type LookPath func(name string) (string, error)

// SearchPath is the PATH where requires must be found.
const SearchPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// DefaultLookPath looks in SearchPath only.
func DefaultLookPath(name string) (string, error) {
	for _, d := range filepath.SplitList(SearchPath) {
		p := filepath.Join(d, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s is not in %s", name, SearchPath)
}

// CheckRequires checks the programs that the instances need.
func (m *Manifest) CheckRequires(look LookPath) error {
	var missing []string
	for _, in := range m.Instances {
		for _, r := range in.Requires {
			if _, err := look(r); err != nil && !slices.Contains(missing, r) {
				missing = append(missing, r)
			}
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("the recipe needs %s, which is not installed (looked in %s). Nothing was written. Fix: install it with the package manager of the host, then run this again", strings.Join(missing, ", "), SearchPath)
	}
	return nil
}

// Fetcher downloads, checks and unpacks a recipe.
type Fetcher struct {
	Dir string // the recipes folder: /usr/local/lib/pullgate/recipes
	UID uint32 // root (the test user in tests)
	// GH is the gh program; "" is the rule of GHRule (DESIGN.md
	// section 19): the host's gh when it passes, else the kept pinned gh.
	GH string
	// GHRule says where the host's gh and the kept copies are; the zero
	// Rule is the host's. Its UID is set to UID.
	GHRule   ghkeep.Rule
	picked   string // the gh that CheckGH checked
	Bundle   string // the bundle name; "" is FILE with .tar.gz replaced by .sigstore.json
	Workflow string // the signer workflow; "" is DefaultWorkflow
	Look     LookPath
	// WantSHA256 pins the tarball: when set, a tarball with another
	// SHA-256 is refused before anything is written (the sha256 of an
	// entry of instances.toml, DESIGN.md section 23).
	WantSHA256 string
	// Check, when set, runs on the unpacked recipe before it is used: in
	// the temporary folder before the rename, or in a version folder that
	// is there already. An error removes the new folder. Bootstrap checks
	// the config templates here, so a bad template writes nothing.
	Check  func(dir string, m *Manifest) error
	Out    io.Writer
	Client *http.Client
	// GHTimeout caps the verifier (it may get the Sigstore trusted root
	// online); 0 is the time limit of the verifier: 5 minutes for
	// verify-gh in this process, the catalog's for another.
	GHTimeout time.Duration
	// Verifier, when set, is the caller of the catalog verifier
	// VerifierID (DESIGN.md section 29). nil is
	// verify-gh in this process, run as root with the gh of GH.
	Verifier   verify.Caller
	VerifierID string
	// Source, when set, is the caller of the catalog release sources
	// (DESIGN.md section 31), and SourceID the source of a recipe URL.
	// nil is source-github in this process, with Client.
	Source   source.Caller
	SourceID string
}

// Result is a fetched recipe.
type Result struct {
	Source   Source
	SHA256   string
	Dir      string // the version folder
	Manifest *Manifest
}

func (f *Fetcher) say(format string, a ...any) {
	if f.Out != nil {
		_, _ = fmt.Fprintf(f.Out, format+"\n", a...)
	}
}

// SumFor finds the one line of file in SHA256SUMS and returns its SHA-256.
func SumFor(sums []byte, file string) (string, error) {
	var found []string
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == file {
			found = append(found, strings.ToLower(f[0]))
		}
	}
	if len(found) != 1 {
		return "", fmt.Errorf("SHA256SUMS has %d lines for %s, not 1. Nothing was written. Fix: do not use this release; report it to its project", len(found), file)
	}
	if len(found[0]) != 64 {
		return "", fmt.Errorf("SHA256SUMS: the line for %s holds no SHA-256", file)
	}
	return found[0], nil
}

// Fetch downloads and checks the recipe at u, and unpacks it. It writes
// nothing unless every check passes.
func (f *Fetcher) Fetch(ctx context.Context, u string) (*Result, error) {
	src, err := ParseURL(u)
	if err != nil {
		return nil, err
	}
	src.Plugin = f.SourceID
	return f.FetchSource(ctx, src)
}

// FetchSource downloads the recipe src through its release source,
// checks it, and unpacks it. It writes nothing unless every check passes.
func (f *Fetcher) FetchSource(ctx context.Context, src Source) (*Result, error) {
	if src.Test {
		f.say("WARNING: the release server %s is a test server (plain http on 127.0.0.1). Use it only for tests.", src.Base)
	}
	if f.Bundle != "" && (!source.ValidName(f.Bundle) || !strings.HasSuffix(f.Bundle, ".sigstore.json")) {
		return nil, fmt.Errorf("--bundle %q is not a file name that ends in .sigstore.json", f.Bundle)
	}
	wf := f.Workflow
	if wf == "" {
		wf = DefaultWorkflow
	}
	if !workflowRE.MatchString(wf) {
		return nil, fmt.Errorf("--signer-workflow %q is not a workflow file. Fix: give .github/workflows/NAME.yml", wf)
	}
	if f.Verifier == nil {
		// verify-gh of this process: check gh before any download.
		if err := f.checkGH(ctx); err != nil {
			return nil, err
		}
	}
	if f.Source == nil && src.SourceID() != source.GitHub {
		return nil, fmt.Errorf("the release source %s is not in this process. Fix: name it with --source, from the catalog", src.SourceID())
	}
	sc, sid := f.source(src)
	// The source must be a source of this contract, with the version of
	// the catalog (section 27), before anything is asked of it.
	if _, err := source.Describe(ctx, sc, sid); err != nil {
		return nil, fmt.Errorf("nothing was written: %w", err)
	}
	rel, err := source.Resolve(ctx, sc, sid, source.ResolveIn{Ref: src.Ref(), Version: src.Version})
	if err != nil {
		return nil, fmt.Errorf("nothing was written: %w", err)
	}
	bundle := f.Bundle
	if bundle == "" {
		bundle = rel.Evidence[src.File]
	}
	if bundle == "" {
		bundle = strings.TrimSuffix(src.File, ".tar.gz") + ".sigstore.json"
	}
	for _, n := range []string{src.File, source.SumsFile, bundle} {
		if !rel.Has(n) {
			return nil, fmt.Errorf("the release %s of %s has no file %s (source %s). Nothing was written. Fix: check the URL and the release; give --bundle when the bundle has another name", src.Tag(), src.Slug(), n, sid)
		}
	}
	get := func(name string, max int64) ([]byte, error) {
		b, err := source.Fetch(ctx, sc, sid, f.UID, source.FetchIn{Ref: src.Ref(), Version: src.Version, Name: name, Max: max})
		if err != nil {
			return nil, fmt.Errorf("nothing was written: %w", err)
		}
		return b, nil
	}
	tarball, err := get(src.File, MaxTarball)
	if err != nil {
		return nil, err
	}
	sums, err := get(source.SumsFile, MaxSmall)
	if err != nil {
		return nil, err
	}
	b, err := get(bundle, MaxSmall)
	if err != nil {
		return nil, err
	}
	want, err := SumFor(sums, src.File)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(tarball)
	got := hex.EncodeToString(sum[:])
	if got != want {
		return nil, fmt.Errorf("the SHA-256 of %s is %s, but SHA256SUMS says %s. Nothing was written. Fix: download again; if it stays, do not use this release", src.File, got, want)
	}
	if f.WantSHA256 != "" && got != f.WantSHA256 {
		return nil, fmt.Errorf("the SHA-256 of %s is %s, not the pinned %s. Nothing was written. Fix: check the release; if it is right, pin its SHA-256 (sha256 in instances.toml)", src.File, got, f.WantSHA256)
	}
	pol, err := f.verify(ctx, src, tarball, b, got, wf)
	if err != nil {
		return nil, err
	}
	f.say("Recipe: %s %s, file %s", src.Slug(), src.Tag(), src.File)
	f.say("Source: %s (%s)", sid, src.Base)
	f.say("SHA-256: %s", got)
	f.say("Signed by: %s (a GitHub-hosted runner)", pol.GitHubIdentity())
	_, vid, _ := f.verifier()
	f.say("Verifier: %s", vid)
	dir, m, err := f.unpack(src, tarball, got)
	if err != nil {
		return nil, err
	}
	f.say("Unpacked to %s", dir)
	return &Result{Source: src, SHA256: got, Dir: dir, Manifest: m}, nil
}

// source is the release source of src: the one of the catalog that
// Source names, or source-github in this process.
func (f *Fetcher) source(src Source) (source.Caller, string) {
	if f.Source != nil {
		return f.Source, src.SourceID()
	}
	return source.Local{ID: source.GitHub, Impl: &sourcegithub.Impl{Client: f.Client}}, source.GitHub
}

var ghVersionRE = regexp.MustCompile(`^gh version ([0-9]+)\.([0-9]+)\.([0-9]+)[ \n]`)

// checkGH checks that gh is a root-owned program that only root can
// change, and new enough.
func (f *Fetcher) checkGH(ctx context.Context) error { return f.CheckGH(ctx) }

// CheckGH checks gh as a fetch does: an absolute path, a file of root
// that only root can change, in safe folders, version GHMinVersion or
// newer. doctor and bootstrap --manager use it too.
func (f *Fetcher) CheckGH(ctx context.Context) error {
	gh := f.GH
	if gh == "" {
		r := f.GHRule
		r.UID = f.UID
		c, err := r.Pick(ctx)
		if err != nil {
			return err
		}
		f.say("Checking with %s.", c.Why)
		gh = c.Path
	}
	if !filepath.IsAbs(gh) || filepath.Clean(gh) != gh {
		return fmt.Errorf("--gh %q is not a clean absolute path", gh)
	}
	if err := safedir.CheckFile(gh, f.UID, false); err != nil {
		return fmt.Errorf("--gh: %w", err)
	}
	if err := safedir.CheckParents(filepath.Dir(gh), f.UID); err != nil {
		return fmt.Errorf("--gh: %w", err)
	}
	if f.GH != "" {
		r := f.GHRule
		r.UID = f.UID
		if err := r.CheckIfKept(gh); err != nil {
			return fmt.Errorf("--gh: %w", err)
		}
	}
	// GH stays as it was: "" is the rule, also in a config that
	// bootstrap writes from these options.
	f.picked = gh
	out, err := f.gh(ctx, time.Minute, "", "--version")
	if err != nil {
		return fmt.Errorf("%s --version: %w. Fix: install gh %s or newer, or give it with --gh", gh, err, GHMinVersion)
	}
	m := ghVersionRE.FindStringSubmatch(string(out) + " ")
	if m == nil || !atLeast(m[1:], strings.Split(GHMinVersion, ".")) {
		return fmt.Errorf("%s is not gh %s or newer. Fix: update gh, or give another with --gh", gh, GHMinVersion)
	}
	return nil
}

// GHPath is the gh that CheckGH checked: GH, or the one the rule picked.
// It is "" before CheckGH.
func (f *Fetcher) GHPath() string { return f.picked }

func atLeast(have, want []string) bool {
	for i := range 3 {
		h, _ := strconv.Atoi(have[i])
		w, _ := strconv.Atoi(want[i])
		if h != w {
			return h > w
		}
	}
	return true
}

// gh runs gh with no token, an empty home and an empty config, at most
// max, in dir.
func (f *Fetcher) gh(ctx context.Context, max time.Duration, dir string, args ...string) ([]byte, error) {
	home, err := os.MkdirTemp("", "pullgate-gh-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(home) }()
	ctx, cancel := context.WithTimeout(ctx, max)
	defer cancel()
	if f.picked == "" {
		return nil, errors.New("gh was not checked; this is a bug in pullgate")
	}
	cmd := exec.CommandContext(ctx, f.picked, args...) //nolint:gosec // gh, checked in checkGH
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "HOME=" + home, "GH_CONFIG_DIR=" + home, "GH_NO_UPDATE_NOTIFIER=1", "GH_PROMPT_DISABLED=1", "NO_COLOR=1"}
	cmd.Dir = home
	// At the time limit the process group of gh is killed, and a child
	// that keeps a pipe open does not hold the fetch.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	if dir != "" {
		cmd.Dir = dir
	}
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%w: %s", err, strings.TrimSpace(errOut.String()))
	}
	return out, nil
}

// verify runs gh attestation verify on the tarball, with the bundle, and
// checks that the signed statement names the file with its SHA-256.
func (f *Fetcher) verify(ctx context.Context, src Source, tarball, bundle []byte, sum, wf string) (verify.Policy, error) {
	// A folder of root, 0700, in a temporary folder that passes the
	// check of rule 6: the verifier reads the same bytes that were
	// hashed, and no other user can change them.
	tmp, err := os.MkdirTemp("", "pullgate-recipe-")
	if err != nil {
		return verify.Policy{}, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := safedir.CheckParents(tmp, f.UID); err != nil {
		return verify.Policy{}, fmt.Errorf("nothing was written: the temporary folder %s is not safe (%w). Fix: unset TMPDIR, or set it to a folder that only root can write", os.TempDir(), err)
	}
	tf, bf := filepath.Join(tmp, src.File), filepath.Join(tmp, "bundle.sigstore.json")
	if err := os.WriteFile(tf, tarball, 0o600); err != nil {
		return verify.Policy{}, err
	}
	if err := os.WriteFile(bf, bundle, 0o600); err != nil {
		return verify.Policy{}, err
	}
	c, id, settings := f.verifier()
	in := verify.In{File: tf, Name: src.File, SHA256: sum, Evidence: bf, Settings: settings, Policy: verify.Policy{
		Profile: verify.ProfileGitHub, Repository: src.Slug(), Workflow: wf, Ref: "refs/heads/main",
	}}
	limit := f.GHTimeout
	if limit == 0 && f.Verifier == nil {
		limit = verify.BuiltinTimeout
	}
	if limit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limit)
		defer cancel()
	}
	if _, err := verify.Verify(ctx, c, id, in); err != nil {
		return in.Policy, fmt.Errorf("nothing was written: it is not proven that %s built %s: %w", in.Policy.GitHubIdentity(), src.File, err)
	}
	return in.Policy, nil
}

// verifier is the verifier of the fetch: the one of the catalog that
// Verifier names (with no settings: it uses its own defaults), or
// verify-gh in this process with the gh of GH.
func (f *Fetcher) verifier() (verify.Caller, string, json.RawMessage) {
	if f.Verifier != nil {
		return f.Verifier, f.VerifierID, nil
	}
	b, _ := json.Marshal(verifygh.Settings{GH: f.picked})
	return verify.Local{ID: verify.GH, Impl: &verifygh.Impl{OwnGroup: true}}, verify.GH, b
}

// record is the record of an unpack: the tarball and each file.
type record struct {
	URL      string            `json:"url,omitempty"`    // the URL it was fetched from
	Source   string            `json:"source,omitempty"` // the release source, when not source-github
	Base     string            `json:"base,omitempty"`   // its base URL, when not source-github
	File     string            `json:"file,omitempty"`   // FILE.tar.gz, for a recipe with no URL
	Bundle   string            `json:"bundle,omitempty"`
	Workflow string            `json:"signer_workflow,omitempty"`
	SHA256   string            `json:"sha256"`
	Files    map[string]string `json:"files"` // path: SHA-256
}

// unpack unpacks the tarball into Dir/OWNER/REPO/X.Y.Z: in a new
// temporary folder next to it, then a rename. A version folder that is
// there already is used only if only root can write it and it matches its
// record.
func (f *Fetcher) unpack(src Source, tarball []byte, sum string) (string, *Manifest, error) {
	repoDir := filepath.Join(f.Dir, src.Owner, src.Repo)
	final := filepath.Join(repoDir, src.Version)
	if _, err := os.Lstat(final); err == nil {
		return f.useExisting(src, repoDir, final, sum)
	}
	// The temporary folder is at the root of the recipes, so a failed
	// check leaves no OWNER/REPO folder either.
	if err := f.mkdirs(f.Dir); err != nil {
		return "", nil, err
	}
	tmp, err := os.MkdirTemp(f.Dir, ".tmp-")
	if err != nil {
		return "", nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(tmp)
		}
	}()
	rec := record{URL: src.URL, Bundle: f.Bundle, Workflow: f.Workflow, SHA256: sum, Files: map[string]string{}}
	if src.URL == "" || src.SourceID() != source.GitHub {
		rec.Source, rec.Base = src.SourceID(), src.Base
	}
	if src.URL == "" {
		rec.File = src.File // the URL names it otherwise
	}
	if err := extract(tarball, tmp, rec.Files); err != nil {
		return "", nil, err
	}
	m, err := readManifest(tmp, src.Version)
	if err != nil {
		return "", nil, err
	}
	if err := m.CheckRequires(f.look()); err != nil {
		return "", nil, err
	}
	if f.Check != nil {
		if err := f.Check(tmp, m); err != nil {
			return "", nil, err
		}
	}
	b, _ := json.MarshalIndent(rec, "", "  ")
	if err := os.WriteFile(filepath.Join(tmp, RecordName), b, 0o644); err != nil { //nolint:gosec // the record is not secret, like the recipe files
		return "", nil, err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return "", nil, err
	}
	if err := f.mkdirs(repoDir); err != nil {
		return "", nil, err
	}
	if err := os.Rename(tmp, final); err != nil {
		if _, lerr := os.Lstat(final); lerr == nil {
			// Another fetch of the same version (a bootstrap at the same
			// time) was first: use its folder, with every check of a
			// folder that is there already.
			return f.useExisting(src, repoDir, final, sum)
		}
		return "", nil, err
	}
	ok = true
	return final, m, nil
}

// useExisting is a version folder that is there already: it must pass
// the checks of section 19 step 7, requires and the Check hook.
func (f *Fetcher) useExisting(src Source, repoDir, final, sum string) (string, *Manifest, error) {
	if err := safedir.CheckParents(repoDir, f.UID); err != nil {
		return "", nil, fmt.Errorf("the recipes folder is not safe: %w", err)
	}
	m, err := f.checkExisting(final, sum)
	if err == nil {
		// A folder of another release source (or of a recipe named by
		// --base) is not used for a recipe URL, nor the other way round:
		// its record would not match (recipe use reads the URL).
		var rec record
		b, rerr := os.ReadFile(filepath.Join(final, RecordName)) //nolint:gosec // in the checked folder
		if rerr == nil {
			rerr = json.Unmarshal(b, &rec)
		}
		// An unpack of an older pullgate has no file; the SHA-256 of the
		// tarball (checkExisting) binds the folder to the file anyway.
		wantSource, wantBase := "", ""
		if src.URL == "" || src.SourceID() != source.GitHub {
			wantSource, wantBase = src.SourceID(), src.Base
		}
		if rerr != nil || (rec.URL == "") != (src.URL == "") || rec.Source != wantSource || rec.Base != wantBase || (src.URL == "" && rec.File != "" && rec.File != src.File) {
			err = fmt.Errorf("%s is there already, fetched in another way (source %q, url %q). Fix: move %s away, then run this again", final, rec.Source, rec.URL, final)
		}
	}
	if err == nil {
		err = m.CheckRequires(f.look())
	}
	if err == nil && f.Check != nil {
		err = f.Check(final, m)
	}
	if err != nil {
		return "", nil, err
	}
	return final, m, nil
}

// Open uses a version folder that "recipe fetch" unpacked before, with no
// download: the folder of OWNER/REPO at version must pass the checks of a
// folder that is there already (section 19 step 7), against its own
// record, and the Check hook. The record must name the recipe want: its
// URL, or for a recipe of a release source with no URL, the same source
// and base (DESIGN.md section 21).
func (f *Fetcher) Open(want Source) (*Result, error) {
	owner, repo, version := want.Owner, want.Repo, want.Version
	if !versionRE.MatchString(version) {
		return nil, fmt.Errorf("%q is not a version X.Y.Z", version)
	}
	repoDir := filepath.Join(f.Dir, owner, repo)
	final := filepath.Join(repoDir, version)
	fix := ". Fix: fetch it first with pullgate recipe fetch URL"
	if want.URL == "" {
		fix = fmt.Sprintf(". Fix: fetch it first with pullgate recipe fetch %s --source %s --base %s --project %s --version %s", want.File, want.SourceID(), want.Base, want.Slug(), want.Version)
	}
	if _, err := os.Lstat(final); err != nil {
		return nil, fmt.Errorf("%s is not there: version %s of %s/%s was not fetched%s", final, version, owner, repo, fix)
	}
	if err := safedir.CheckParents(repoDir, f.UID); err != nil {
		return nil, fmt.Errorf("the recipes folder is not safe: %w", err)
	}
	if err := safedir.CheckTree(final, f.UID); err != nil {
		return nil, fmt.Errorf("%s is not safe: %w. Fix: move it away, then fetch it again", final, err)
	}
	b, err := os.ReadFile(filepath.Join(final, RecordName)) //nolint:gosec // in the checked folder
	var rec record
	if err == nil {
		err = json.Unmarshal(b, &rec)
	}
	if err != nil || (rec.URL == "" && want.URL != "") {
		return nil, fmt.Errorf("%s has no good record of its unpack. Fix: move it away, then fetch it again with pullgate recipe fetch URL", final)
	}
	// "" is the default workflow: a fetch that names it checked the same.
	if rec.Bundle != f.Bundle || cmp.Or(rec.Workflow, DefaultWorkflow) != cmp.Or(f.Workflow, DefaultWorkflow) {
		return nil, fmt.Errorf("%s was fetched with --bundle %q and --signer-workflow %q, but the instance uses %q and %q. Fix: fetch it with the flags of the instance (move the folder away first)", final, rec.Bundle, rec.Workflow, f.Bundle, f.Workflow)
	}
	src := want
	if want.URL != "" {
		src, err = ParseURL(rec.URL)
		if err != nil || src.Owner != owner || src.Repo != repo || src.Version != version {
			return nil, fmt.Errorf("the record of %s names another recipe (%s). Fix: move the folder away, then fetch it again", final, rec.URL)
		}
	} else if rec.URL != "" || rec.Source != want.SourceID() || rec.Base != want.Base || rec.File != want.File {
		// A folder of another source, or of a URL, is not this recipe.
		return nil, fmt.Errorf("%s was fetched in another way (source %q, base %q, file %q, url %q), not as the file %s of the release source %s (%s) of the instance. Fix: move the folder away, then fetch it with pullgate recipe fetch %s --source %s --base %s --project %s --version %s", final, rec.Source, rec.Base, rec.File, rec.URL, want.File, want.SourceID(), want.Base, want.File, want.SourceID(), want.Base, want.Slug(), want.Version)
	}
	m, err := f.checkExisting(final, rec.SHA256)
	if err == nil {
		err = m.CheckRequires(f.look())
	}
	if err == nil && f.Check != nil {
		err = f.Check(final, m)
	}
	if err != nil {
		return nil, err
	}
	return &Result{Source: src, SHA256: rec.SHA256, Dir: final, Manifest: m}, nil
}

// ValidVersion says whether v is X.Y.Z.
func ValidVersion(v string) bool { return versionRE.MatchString(v) }

// Older says whether version a is older than version b (both X.Y.Z).
func Older(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	return !atLeast(x, y)
}

func (f *Fetcher) look() LookPath {
	if f.Look != nil {
		return f.Look
	}
	return DefaultLookPath
}

// mkdirs makes the folders up to dir, owned by root, mode 0755, and checks
// that only root can write them.
func (f *Fetcher) mkdirs(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("make %s: %w", dir, err)
	}
	if err := safedir.CheckParents(dir, f.UID); err != nil {
		return fmt.Errorf("the recipes folder is not safe: %w", err)
	}
	return nil
}

// readManifest reads the manifest of the recipe in dir, whose version
// must be version: the version is signed with the tarball, the tag of
// the URL is not.
func readManifest(dir, version string) (*Manifest, error) {
	b, err := os.ReadFile(filepath.Join(dir, ManifestName)) //nolint:gosec // in the new recipe folder
	if err != nil {
		return nil, fmt.Errorf("the recipe has no %s at its root. Fix: this file is not a pullgate recipe", ManifestName)
	}
	m, err := ParseManifest(b)
	if err != nil {
		return nil, withFix(err)
	}
	if m.Version != version {
		return nil, fmt.Errorf("%s says version %s, but the release is v%s: a tarball of another release. Nothing was written. Fix: do not use this release; report it to its project", ManifestName, m.Version, version)
	}
	for _, in := range m.Instances {
		paths := []string{in.Config}
		if len(in.Setup) > 0 {
			paths = append(paths, in.Setup[0])
		}
		for _, p := range paths {
			if fi, err := os.Lstat(filepath.Join(dir, p)); err != nil || !fi.Mode().IsRegular() {
				return nil, withFix(fmt.Errorf("%s: instance %s names %s, which is not a file in the recipe", ManifestName, in.Name, p))
			}
		}
	}
	return m, nil
}

// extract unpacks only plain files and folders, with the limits, into dir,
// and puts the SHA-256 of each file in files.
func extract(tarball []byte, dir string, files map[string]string) error {
	zr, err := gzip.NewReader(bytes.NewReader(tarball))
	if err != nil {
		return fmt.Errorf("the recipe is not a .tar.gz: %w", err)
	}
	tr := tar.NewReader(zr)
	var total int64
	n := 0
	folders := map[string]bool{} // those that a name brings with it
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read the recipe: %w", err)
		}
		n++
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue // the pax header of git archive: no file
		}
		name := strings.TrimPrefix(h.Name, "./")
		name = strings.TrimSuffix(name, "/")
		bad := func(why string) error {
			return fmt.Errorf("the recipe holds %q: %s. Nothing was written. Fix: do not use this recipe; report it to its project", h.Name, why)
		}
		switch {
		case n > MaxFiles:
			return bad(fmt.Sprintf("more than %d entries", MaxFiles))
		case name == "" || name == ".":
			if h.Typeflag == tar.TypeDir {
				continue
			}
			return bad("no name")
		case strings.HasPrefix(h.Name, "/"):
			return bad("an absolute path")
		case slices.Contains(strings.Split(name, "/"), ".."):
			return bad("a path with ..")
		case path.Clean(name) != name || !relRE.MatchString(name):
			return bad("a name that pullgate does not allow (A-Za-z0-9_.+- and /)")
		case name == RecordName:
			return bad("the name of pullgate's record")
		case h.Mode&(04000|02000|01000) != 0:
			return bad("a setuid, setgid or sticky bit")
		}
		for d := path.Dir(name); d != "." && !folders[d]; d = path.Dir(d) {
			if len(folders) == MaxFiles {
				return bad(fmt.Sprintf("more than %d folders", MaxFiles))
			}
			folders[d] = true
		}
		p := filepath.Join(dir, name)
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if h.Size > MaxFile {
				return bad(fmt.Sprintf("a file over %d bytes", MaxFile))
			}
			total += h.Size
			if total > MaxTotal {
				return bad(fmt.Sprintf("more than %d bytes in all", MaxTotal))
			}
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			mode := fs.FileMode(0o644)
			if h.Mode&0o111 != 0 {
				mode = 0o755
			}
			w, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode) //nolint:gosec // a checked name in the new folder
			if err != nil {
				return bad("a file given twice, or below a file")
			}
			hs := sha256.New()
			_, err = io.Copy(io.MultiWriter(w, hs), io.LimitReader(tr, MaxFile+1))
			if cerr := w.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
			files[name] = hex.EncodeToString(hs.Sum(nil))
		default:
			return bad("not a plain file or folder (a link, a device, or another type)")
		}
	}
	return nil
}

// checkExisting checks a version folder that is there already: only root
// can write it, and its files are the ones of its record, for this
// tarball.
func (f *Fetcher) checkExisting(dir, sum string) (*Manifest, error) {
	fix := ". Fix: move " + dir + " away, then run this again"
	if err := safedir.CheckTree(dir, f.UID); err != nil {
		return nil, fmt.Errorf("%s is there already and is not safe: %w%s", dir, err, fix)
	}
	b, err := os.ReadFile(filepath.Join(dir, RecordName)) //nolint:gosec // in the checked folder
	if err != nil {
		return nil, fmt.Errorf("%s is there already, with no record of its unpack%s", dir, fix)
	}
	var rec record
	if err := json.Unmarshal(b, &rec); err != nil || rec.SHA256 != sum {
		return nil, fmt.Errorf("%s is there already, from another tarball%s", dir, fix)
	}
	seen := 0
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if rel == "." || rel == RecordName {
			return nil
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != f.UID || fi.Mode().Perm()&0o022 != 0 || fi.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
			return fmt.Errorf("%s is not owned by root, or others can write it", p)
		}
		if fi.IsDir() {
			return nil
		}
		want, ok := rec.Files[rel]
		if !ok || !fi.Mode().IsRegular() {
			return fmt.Errorf("%s is not a file of the record", p)
		}
		c, err := os.ReadFile(p) //nolint:gosec // in the checked folder
		if err != nil {
			return err
		}
		s := sha256.Sum256(c)
		if hex.EncodeToString(s[:]) != want {
			return fmt.Errorf("%s changed after the unpack", p)
		}
		seen++
		return nil
	})
	if err == nil && seen != len(rec.Files) {
		err = errors.New("a file of the record is missing")
	}
	if err != nil {
		return nil, fmt.Errorf("%s is there already, but does not match its record: %w%s", dir, err, fix)
	}
	return readManifest(dir, filepath.Base(dir))
}

// withFix adds the fix to an error of the recipe that has none.
func withFix(err error) error {
	if strings.Contains(err.Error(), "Fix") {
		return err
	}
	return fmt.Errorf("%w. Nothing was written. Fix: do not use this recipe; report it to its project", err)
}
