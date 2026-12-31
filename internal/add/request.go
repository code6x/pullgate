//go:build linux

// Package add is "pullgate add": root adds one instance from a checked
// recipe, after a question with Apply and Skip, with no root shell
// (DESIGN.md section 34). A request is a file of root in
// /etc/pullgate/add; /add in the chat only says "look now".
package add

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/safedir"
)

// MaxRequest is the largest request file that root reads.
const MaxRequest = 4096

// DirName is the folder of the requests in the config folder:
// /etc/pullgate/add.
const DirName = "add"

// Suffix is the end of the name of a request file: NAME.toml.
const Suffix = ".toml"

// DoneSuffix is added to a request file after its add worked, so it is
// not asked again.
const DoneSuffix = ".done"

// Request is one add request: the fields of an entry of instances.toml,
// and the repo of the new instance. It is data only.
type Request struct {
	Name           string `toml:"name"`
	Recipe         string `toml:"recipe"`
	SHA256         string `toml:"sha256"`
	RecipeInstance string `toml:"recipe_instance"`
	SignerWorkflow string `toml:"signer_workflow"`
	Repo           string `toml:"repo"`
	Branch         string `toml:"branch"`
	RepoDir        string `toml:"repo_dir"`
	DeployKey      string `toml:"deploy_key"`
	KnownHosts     string `toml:"known_hosts"`
	// Replace moves an instance that is there to the recipe, instead of
	// adding a new one. Only a request file of root may set it.
	Replace bool `toml:"replace"`
}

var (
	sumRE      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	workflowRE = regexp.MustCompile(`^\.github/workflows/[A-Za-z0-9_-][A-Za-z0-9_.-]*\.ya?ml$`)
)

// Parse reads a request strictly: at most MaxRequest bytes, TOML, keys in
// lower case, no unknown key, and each value of the right form. what
// names the request in the errors (its path).
func Parse(what string, b []byte) (*Request, error) {
	if len(b) > MaxRequest {
		return nil, fmt.Errorf("%s is larger than %d bytes. Fix: keep only the fields of a request", what, MaxRequest)
	}
	var r Request
	md, err := toml.Decode(string(b), &r)
	if err != nil {
		return nil, fmt.Errorf("%s does not parse as TOML. Fix: correct the file (DESIGN.md section 34)", what)
	}
	if err := config.ExactKeys(md); err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if u := md.Undecoded(); len(u) > 0 {
		return nil, fmt.Errorf("%s: unknown key %q. A request holds only name, recipe, sha256, recipe_instance, signer_workflow, repo, branch, repo_dir, deploy_key, known_hosts and replace. Fix: remove the key", what, u[0].String())
	}
	if r.Branch == "" {
		r.Branch = "main"
	}
	// Each field is shown in full in the question, so it must be short
	// and plain: printable ASCII, no space. A URL with a password is
	// refused, and never shown.
	for _, f := range []struct{ key, v string }{
		{"recipe", r.Recipe}, {"repo", r.Repo}, {"branch", r.Branch}, {"repo_dir", r.RepoDir},
		{"deploy_key", r.DeployKey}, {"known_hosts", r.KnownHosts}, {"signer_workflow", r.SignerWorkflow},
	} {
		if len(f.v) > MaxField || !plain(f.v) {
			return nil, fmt.Errorf("%s: %s is longer than %d characters or has a character that is not printable ASCII (or a space). Fix: give a plain value", what, f.key, MaxField)
		}
	}
	if hasSecret(r.Repo) || strings.ContainsAny(r.Recipe, "@?#") {
		return nil, fmt.Errorf("%s: a URL may hold a password or a token (user:password@, https://TOKEN@, or a query in the recipe URL). Fix: use a deploy key and the plain URL, and remove the secret from the file", what)
	}
	if r.SignerWorkflow == "" {
		r.SignerWorkflow = recipe.DefaultWorkflow
	}
	bad := func(key, format string, a ...any) (*Request, error) {
		return nil, fmt.Errorf("%s: %s: %s", what, key, fmt.Sprintf(format, a...))
	}
	switch {
	case !config.ValidName(r.Name) || config.ReservedName(r.Name):
		shown := fmt.Sprintf("%q", r.Name)
		if len(r.Name) > 40 || !plain(r.Name) {
			shown = "its value" // it may hold anything: not shown
		}
		return bad("name", "%s is not a free instance name. Fix: use [a-z0-9][a-z0-9-]{0,31}, not listener or plugins", shown)
	case r.Recipe == "":
		return bad("recipe", "it is missing. Fix: give the URL of the recipe file of a GitHub release")
	case !sumRE.MatchString(r.SHA256):
		return bad("sha256", "it is not 64 hex digits in lower case. Fix: give the SHA-256 of the recipe file (sha256sum FILE)")
	case r.RecipeInstance != "" && !config.ValidName(r.RecipeInstance):
		return bad("recipe_instance", "%q is not an instance name of a recipe. Fix: give the name from the recipe's manifest, or leave it out", r.RecipeInstance)
	case !workflowRE.MatchString(r.SignerWorkflow):
		return bad("signer_workflow", "%q is not a workflow file. Fix: give .github/workflows/NAME.yml", r.SignerWorkflow)
	case r.Repo == "":
		return bad("repo", "it is missing. Fix: give the git URL of the repo of the new instance")
	case !gitx.ValidBranch(r.Branch):
		return bad("branch", "%q is not a plain branch name. Fix: use a name like \"main\"", r.Branch)
	}
	if _, err := recipe.ParseURL(r.Recipe); err != nil {
		return bad("recipe", "%v", err)
	}
	if _, err := gitx.LocalPath(r.Repo); err != nil {
		// The error of LocalPath shows the URL, which may hold a secret
		// in a form that hasSecret does not know.
		return bad("repo", "it is not an ssh URL or an absolute path. Fix: use ssh://user@host/path, user@host:path or /path")
	}
	if strings.ContainsRune(r.Repo, '%') {
		// Git decodes %XX in a URL: one repo could have two names, and
		// the check of the repos of the other instances would miss it.
		return bad("repo", "it has a %% (a percent-encoded character). Fix: write the URL without percent-encoding")
	}
	if strings.HasPrefix(r.Repo, "-") || strings.ContainsAny(r.Repo, "\n\r\x00") {
		return bad("repo", "it is not a git URL. Fix: give a URL like git@github.com:OWNER/REPO.git")
	}
	if r.RepoDir != "" {
		if err := gitx.ValidFolder(r.RepoDir); err != nil {
			return bad("repo_dir", "%v. Fix: give a folder of the repo, relative to its top", err)
		}
	}
	for key, p := range map[string]string{"deploy_key": r.DeployKey, "known_hosts": r.KnownHosts} {
		if p != "" && (!filepath.IsAbs(p) || filepath.Clean(p) != p) {
			if key == "deploy_key" {
				return bad(key, config.NotASecretPath+". Fix: give the full path of a file of root")
			}
			return bad(key, "%q is not a clean absolute path. Fix: give the full path of a file of root", p)
		}
	}
	return &r, nil
}

// MaxField is the most characters of one field of a request: the
// question shows each one in full.
const MaxField = 300

// plain is true for printable ASCII with no space.
func plain(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] >= 0x7f {
			return false
		}
	}
	return true
}

// hasSecret is true for a repo URL with a ':' before its last '@'
// (user:password@; the password may hold a '/'), and for a URL that is
// not ssh with an '@': the user of an https URL may be an access token.
// It would rather refuse a rare path with an '@' than show a password.
func hasSecret(u string) bool {
	if strings.HasPrefix(u, "/") || strings.HasPrefix(u, "file://") {
		return false // a local path
	}
	scheme, rest, ok := strings.Cut(u, "://")
	if !ok {
		rest = u
	}
	i := strings.LastIndex(rest, "@")
	if i < 0 {
		return false
	}
	return (ok && scheme != "ssh") || strings.Contains(rest[:i], ":")
}

// File is a request file as root read it: its path, its content, the
// SHA-256 of the content, and the request.
type File struct {
	Path    string
	SHA256  string
	Request *Request
}

// ErrTooLarge is in the error of a request file that is too large.
var ErrTooLarge = errors.New("too large")

// ReadFile reads the request file path: a regular file (no link) of uid
// that group and others cannot write, in folders that pass rule 6, at
// most MaxRequest bytes. Its name must be NAME.toml of the name in it.
func ReadFile(path string, uid uint32) (*File, error) {
	if err := safedir.CheckParents(filepath.Dir(path), uid); err != nil {
		return nil, fmt.Errorf("the folder of %s is not safe: %w", path, err)
	}
	if err := safedir.CheckFile(path, uid, false); err != nil {
		return nil, fmt.Errorf("the request %s is not used: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscallNoFollow, 0) //nolint:gosec // root's own folder, checked
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, MaxRequest+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxRequest {
		return nil, fmt.Errorf("the request %s is %w: more than %d bytes. Fix: keep only the fields of a request", path, ErrTooLarge, MaxRequest)
	}
	r, err := Parse(path, b)
	if err != nil {
		return nil, err
	}
	if filepath.Base(path) != r.Name+Suffix {
		return nil, fmt.Errorf("%s: name %q is not the name of the file. Fix: name the file %s%s", path, r.Name, r.Name, Suffix)
	}
	s := sha256.Sum256(b)
	return &File{Path: path, SHA256: hex.EncodeToString(s[:]), Request: r}, nil
}
