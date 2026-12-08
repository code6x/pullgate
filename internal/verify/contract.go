// Package verify is the artifact verifier contract (DESIGN.md section
// 29): a plugin checks the evidence of a downloaded file (for example a
// Sigstore bundle) against a policy from root's host config, and answers
// the claims it verified. The caller checks the claims against the policy
// again: it never trusts an "ok" alone.
package verify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
)

// Type is the plugin type of a verifier in the catalog.
const Type = "verifier"

// ContractVersion is the version of this contract.
const ContractVersion = 1

// OpVerify is the operation that checks one file.
const OpVerify = "verify"

func init() {
	// verify reads a downloaded file and its evidence, never the commit
	// of an instance before the tap.
	plugin.Register(Type, plugin.Contract{Version: ContractVersion, Ops: map[string]plugin.Op{OpVerify: {}}})
	plugin.Builtins = append(plugin.Builtins, Builtin("verify-gh"), Builtin("verify-sigstore"))
}

// Owner is the owner part of the IDs of the verifiers that pullgate
// ships.
const Owner = "code6x.pullgate/"

// GH is the ID of verify-gh.
const GH = Owner + "verify-gh"

// DefaultUser is the user of the verifiers that pullgate ships, unless
// the catalog says another: root, as gh attestation verify ran before
// (DESIGN.md section 29). A verifier reads a downloaded file and its
// evidence, never a commit before the tap.
const DefaultUser = "root"

// BuiltinTimeout is the time limit of a shipped verifier. A check may
// fetch the trust root of Sigstore first.
const BuiltinTimeout = 5 * time.Minute

// Builtin is the catalog entry of a verifier that pullgate ships: the
// pullgate binary with the arguments "plugin NAME".
func Builtin(name string) plugin.Entry {
	return plugin.Entry{
		ID: Owner + name, Type: Type, Path: "/usr/local/bin/pullgate", Args: []string{"plugin", name},
		Version: plugin.SelfSHA, SHA256: plugin.SelfSHA, User: DefaultUser,
		Timeout: config.Duration{Duration: BuiltinTimeout},
	}
}

// The profiles of a policy. A profile says which claims must match.
const (
	// ProfileGitHub is a build attestation of GitHub Actions: the issuer,
	// the repository (and its stable ID, when the policy has one), the
	// exact workflow file and ref, a GitHub-hosted runner, and the
	// subject.
	ProfileGitHub = "github-actions"
	// ProfileKeyless is a keyless signature of another CI, for example
	// GitLab: the issuer, the certificate identity, and the subject.
	ProfileKeyless = "keyless"
)

// GitHubIssuer is the OIDC issuer of GitHub Actions.
const GitHubIssuer = "https://token.actions.githubusercontent.com"

// GitHubHosted is the runner environment of a GitHub-hosted runner.
const GitHubHosted = "github-hosted"

// SLSAProvenance is the predicate type of a build attestation of GitHub
// Actions (SLSA provenance v1).
const SLSAProvenance = "https://slsa.dev/provenance/v1"

// Policy is what the evidence must prove. It comes from root's host
// config and the release that root asked for, never from the file or
// the evidence.
type Policy struct {
	Profile string `json:"profile"`
	// Issuer is the OIDC issuer of the signer. With ProfileGitHub it is
	// GitHubIssuer (empty is GitHubIssuer).
	Issuer string `json:"issuer,omitempty"`
	// Repository is OWNER/REPO, in the exact case of GitHub
	// (ProfileGitHub).
	Repository string `json:"repository,omitempty"`
	// RepositoryID is the stable numeric ID of the repository; empty is
	// not checked (ProfileGitHub).
	RepositoryID string `json:"repository_id,omitempty"`
	// Workflow is the path of the workflow file in the repository, for
	// example .github/workflows/release.yml (ProfileGitHub).
	Workflow string `json:"workflow,omitempty"`
	// Ref is the git ref the workflow ran on, for example
	// refs/heads/main (ProfileGitHub).
	Ref string `json:"ref,omitempty"`
	// Identity is the exact certificate identity (ProfileKeyless).
	Identity string `json:"identity,omitempty"`
}

// In is the data of verify.
type In struct {
	// File is the path of the downloaded file, readable by the plugin's
	// user.
	File string `json:"file"`
	// Name is the file name that was asked for; the signed subject must
	// have this name.
	Name string `json:"name"`
	// SHA256 is the SHA-256 that the caller computed; the signed subject
	// must have it.
	SHA256 string `json:"sha256"`
	// Evidence is the path of the evidence, for example a Sigstore
	// bundle.
	Evidence string `json:"evidence"`
	Policy   Policy `json:"policy"`
	// Settings are the plugin's own settings from the host config, as
	// they are.
	Settings json.RawMessage `json:"settings,omitempty"`
}

// Claims are what the plugin verified. Every field is a value of the
// signed evidence, never of the request.
type Claims struct {
	SubjectName   string `json:"subject_name"`
	SubjectSHA256 string `json:"subject_sha256"`
	Issuer        string `json:"issuer"`
	// Identity is the certificate identity (the subject alternative
	// name).
	Identity      string `json:"identity,omitempty"`
	Repository    string `json:"repository,omitempty"`
	RepositoryID  string `json:"repository_id,omitempty"`
	Workflow      string `json:"workflow,omitempty"`
	Ref           string `json:"ref,omitempty"`
	Runner        string `json:"runner,omitempty"`
	PredicateType string `json:"predicate_type,omitempty"`
}

// Out is the answer of verify.
type Out struct {
	OK     bool   `json:"ok"`
	Claims Claims `json:"claims"`
	// Reason is a short safe text when OK is false.
	Reason string `json:"reason,omitempty"`
}

var (
	sha256RE   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	slugRE     = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	workflowRE = regexp.MustCompile(`^\.github/workflows/[A-Za-z0-9_.-]+\.ya?ml$`)
	refRE      = regexp.MustCompile(`^refs/(heads|tags)/[A-Za-z0-9_./-]+$`)
	idRE       = regexp.MustCompile(`^[0-9]{1,20}$`)
)

// Normal checks p and fills its defaults. An error says which key is
// wrong.
func (p Policy) Normal() (Policy, error) {
	switch p.Profile {
	case ProfileGitHub:
		if p.Issuer == "" {
			p.Issuer = GitHubIssuer
		}
		switch {
		case p.Issuer != GitHubIssuer:
			return p, fmt.Errorf("the policy issuer %q is not %s, the only issuer of profile github-actions", p.Issuer, GitHubIssuer)
		case !slugRE.MatchString(p.Repository):
			return p, fmt.Errorf("the policy has no repository OWNER/REPO (%q)", p.Repository)
		case !workflowRE.MatchString(p.Workflow):
			return p, fmt.Errorf("the policy workflow %q is not a file in .github/workflows/", p.Workflow)
		case !refRE.MatchString(p.Ref) || strings.Contains(p.Ref, ".."):
			return p, fmt.Errorf("the policy ref %q is not refs/heads/NAME or refs/tags/NAME", p.Ref)
		case p.RepositoryID != "" && !idRE.MatchString(p.RepositoryID):
			return p, fmt.Errorf("the policy repository_id %q is not a number", p.RepositoryID)
		case p.Identity != "":
			return p, errors.New("the policy of profile github-actions has no identity: it is made from the repository, the workflow and the ref")
		}
	case ProfileKeyless:
		switch {
		case !httpsURL(p.Issuer):
			return p, fmt.Errorf("the policy issuer %q is not an https URL", p.Issuer)
		case p.Identity == "":
			return p, errors.New("the policy of profile keyless has no identity")
		case p.Repository != "" || p.RepositoryID != "" || p.Workflow != "" || p.Ref != "":
			return p, errors.New("the policy of profile keyless names only the issuer and the identity")
		}
	default:
		return p, fmt.Errorf("the policy profile %q is not %s or %s", p.Profile, ProfileGitHub, ProfileKeyless)
	}
	return p, nil
}

// httpsURL is true for an https URL with a host, and no user, query or
// fragment.
func httpsURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		u.RawQuery == "" && !u.ForceQuery && !strings.ContainsAny(s, "# \t\n")
}

// GitHubIdentity is the certificate identity of a GitHub Actions
// workflow: https://github.com/OWNER/REPO/WORKFLOW@REF.
func (p Policy) GitHubIdentity() string {
	return "https://github.com/" + p.Repository + "/" + p.Workflow + "@" + p.Ref
}

// Check checks the claims against the policy, the file name and the
// SHA-256. The caller runs it on every answer, also after an "ok": a
// claim the policy needs that is missing or different is a failure.
func Check(p Policy, name, sum string, c Claims) error {
	p, err := p.Normal()
	if err != nil {
		return err
	}
	switch {
	case c.SubjectName != name:
		return fmt.Errorf("the signed file name is %q, not %q", plugin.CleanReason(c.SubjectName), name)
	case !strings.EqualFold(c.SubjectSHA256, sum) || !sha256RE.MatchString(strings.ToLower(sum)):
		return fmt.Errorf("the signed SHA-256 is %q, not the SHA-256 of the file", plugin.CleanReason(c.SubjectSHA256))
	case c.Issuer != p.Issuer:
		return fmt.Errorf("the issuer is %q, not %q", plugin.CleanReason(c.Issuer), p.Issuer)
	}
	if p.Profile == ProfileKeyless {
		if c.Identity != p.Identity {
			return fmt.Errorf("the signer is %q, not %q", plugin.CleanReason(c.Identity), p.Identity)
		}
		return nil
	}
	switch {
	case c.Repository != p.Repository:
		return fmt.Errorf("the repository is %q, not %q", plugin.CleanReason(c.Repository), p.Repository)
	case p.RepositoryID != "" && c.RepositoryID != p.RepositoryID:
		return fmt.Errorf("the repository ID is %q, not %q (the repository was made again, or renamed)", plugin.CleanReason(c.RepositoryID), p.RepositoryID)
	case c.Workflow != p.GitHubIdentity():
		return fmt.Errorf("the workflow is %q, not %q", plugin.CleanReason(c.Workflow), p.GitHubIdentity())
	case c.Identity != p.GitHubIdentity():
		return fmt.Errorf("the signer is %q, not %q", plugin.CleanReason(c.Identity), p.GitHubIdentity())
	case c.PredicateType != SLSAProvenance:
		return fmt.Errorf("the attestation is of type %q, not a build provenance (%s)", plugin.CleanReason(c.PredicateType), SLSAProvenance)
	case c.Ref != p.Ref:
		return fmt.Errorf("the ref is %q, not %q", plugin.CleanReason(c.Ref), p.Ref)
	case c.Runner != GitHubHosted:
		return fmt.Errorf("the runner is %q, not a GitHub-hosted runner", plugin.CleanReason(c.Runner))
	}
	return nil
}

// CheckIn checks the request of verify: clean absolute paths (so no path
// can be read as an option of a tool), a file name, a SHA-256 of 64 hex
// digits, and a good policy.
func CheckIn(in In) error {
	for _, f := range []struct{ key, path string }{{"file", in.File}, {"evidence", in.Evidence}} {
		if !filepath.IsAbs(f.path) || filepath.Clean(f.path) != f.path {
			return fmt.Errorf("the %s %q is not a clean absolute path", f.key, plugin.CleanReason(f.path))
		}
	}
	switch {
	case in.Name == "" || strings.ContainsAny(in.Name, "/\\\x00\n"):
		return fmt.Errorf("the name %q is not a file name", plugin.CleanReason(in.Name))
	case !sha256RE.MatchString(strings.ToLower(in.SHA256)):
		return errors.New("the sha256 is not 64 hex digits")
	}
	_, err := in.Policy.Normal()
	return err
}

// Caller calls a plugin; *plugin.Caller is one. It refuses the op verify
// for a catalog entry of another type, and DescribeCheck checks the
// answer of describe against the catalog entry (DESIGN.md section 27).
type Caller interface {
	Call(ctx context.Context, id, op string, in, out any) error
	DescribeCheck(ctx context.Context, id string) (*plugin.Description, error)
}

var _ Caller = (*plugin.Caller)(nil)

// Verify asks the verifier id to check the file, then checks its claims
// with Check. It fails closed: an error of the call, an answer that is not
// "ok", and an "ok" whose claims do not match the policy are all errors.
// The error says what failed and how to go on; it never holds a secret.
func Verify(ctx context.Context, c Caller, id string, in In) (Claims, error) {
	if err := CheckIn(in); err != nil {
		return Claims{}, fmt.Errorf("verifier %s: %w. Nothing was checked. Fix: correct the policy in the host config", id, err)
	}
	p, _ := in.Policy.Normal()
	in.Policy = p
	// The plugin must be a verifier of this contract that can check the
	// profile. (The catalog refuses the op verify for a plugin of
	// another type.)
	d, err := c.DescribeCheck(ctx, id)
	if err != nil {
		return Claims{}, fmt.Errorf("verifier %s: %w. Nothing was checked", id, err)
	}
	if d.ID != id || d.Contract != Type || d.ContractVersion != ContractVersion || !d.Has(OpVerify) || !slices.Contains(d.Can, p.Profile) {
		return Claims{}, fmt.Errorf("verifier %s is not a %s of version %d with the op verify that can check the profile %s. Nothing was checked. Fix: name a verifier that lists the profile", id, Type, ContractVersion, p.Profile)
	}
	var out Out
	err = c.Call(ctx, id, OpVerify, in, &out)
	if err == nil && ctx.Err() != nil {
		// An answer after the time limit or a cancel does not count.
		err = ctx.Err()
	}
	if err != nil {
		return Claims{}, fmt.Errorf("verifier %s could not check %s: %w. Nothing was used. Fix: after a network error, try again; else see the journal", id, in.Name, err)
	}
	if !out.OK {
		return Claims{}, fmt.Errorf("verifier %s refused %s: %s. Nothing was used. Fix: do not use this file; report it to its project", id, in.Name, plugin.CleanReason(out.Reason))
	}
	if err := Check(p, in.Name, in.SHA256, out.Claims); err != nil {
		return Claims{}, fmt.Errorf("verifier %s said ok for %s, but %w. Nothing was used. Fix: do not use this file; if the verifier is wrong, fix or replace it", id, in.Name, err)
	}
	return out.Claims, nil
}

// CheckCatalog checks the catalog verifier id before a fetch: it is in
// the catalog, of the type verifier, and runs as root, so that it can
// read the private copy of root (DESIGN.md section 19, step 5).
func CheckCatalog(cat *plugin.Catalog, rules plugin.Rules, id string) error {
	e := cat.Find(id)
	if e == nil {
		return fmt.Errorf("the verifier %s is not in the catalog %s. Fix: add it there, or name another with --verifier", id, cat.Path)
	}
	if e.Type != Type {
		return fmt.Errorf("plugin %s is a %s, not a %s. Fix: name a verifier with --verifier", id, e.Type, Type)
	}
	cred, err := e.UserFor(OpVerify, rules)
	if err != nil {
		return err
	}
	if cred.UID != 0 {
		return fmt.Errorf("the verifier %s runs as %s, not root, so it cannot read the private copy of the download. Fix: set user = \"root\" for it in %s", id, cred.Name, cat.Path)
	}
	return nil
}

// Local runs a verifier in this process, through Serve, as "pullgate
// plugin NAME OP" would: the same request, the same checks of the
// request, and the same answer. Root uses it for verify-gh when no
// catalog verifier is named, so gh runs as root, as before.
type Local struct {
	ID   string
	Impl Impl
}

var _ Caller = Local{}

// Call encodes the request, serves it, and decodes the answer.
func (l Local) Call(ctx context.Context, id, op string, in, out any) error {
	if id != l.ID {
		return fmt.Errorf("plugin %s: this in-process verifier is %s", id, l.ID)
	}
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := json.Marshal(plugin.Request{Contract: Type, ContractVersion: ContractVersion, Op: op, PluginID: id, Data: data})
	if err != nil {
		return err
	}
	var stdout, stderr bytes.Buffer
	if code := Serve(ctx, l.Impl, op, bytes.NewReader(req), &stdout, &stderr); code != 0 {
		return &plugin.Error{ID: id, Op: op, Reason: plugin.CleanReason(stderr.String())}
	}
	return json.Unmarshal(stdout.Bytes(), out)
}

// DescribeCheck calls describe and checks the ID, the contract and its
// version, and the op verify.
func (l Local) DescribeCheck(ctx context.Context, id string) (*plugin.Description, error) {
	var d plugin.Description
	if err := l.Call(ctx, id, plugin.Describe, nil, &d); err != nil {
		return nil, err
	}
	if d.ID != id || d.Contract != Type || d.ContractVersion != ContractVersion || !d.Has(OpVerify) {
		return nil, fmt.Errorf("plugin %s: describe says id %q, contract %q version %d", id, plugin.CleanReason(d.ID), plugin.CleanReason(d.Contract), d.ContractVersion)
	}
	return &d, nil
}

// Impl is the code of one verifier plugin. Describe lists the profiles
// it can check in Can.
type Impl interface {
	Describe() plugin.Description
	Verify(ctx context.Context, in In) Out
}

// Serve runs one operation of a verifier plugin: the request on stdin,
// the answer on stdout, a short reason on stderr and exit 1 when the
// request is bad.
func Serve(ctx context.Context, impl Impl, op string, stdin io.Reader, stdout, stderr io.Writer) int {
	fail := func(f string, a ...any) int {
		_, _ = fmt.Fprintf(stderr, f+"\n", a...)
		return 1
	}
	dec := json.NewDecoder(io.LimitReader(stdin, 1<<20))
	var req plugin.Request
	if err := dec.Decode(&req); err != nil {
		return fail("bad request: %s", plugin.CleanReason(err.Error()))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fail("bad request: more than one JSON value on stdin")
	}
	if req.Op != op || req.Contract != Type || req.ContractVersion != ContractVersion {
		return fail("bad request: op %q, contract %q version %d; this plugin is the %s contract version %d, called as %q", plugin.CleanReason(req.Op), plugin.CleanReason(req.Contract), req.ContractVersion, Type, ContractVersion, op)
	}
	var out any
	switch op {
	case plugin.Describe:
		out = impl.Describe()
	case OpVerify:
		var in In
		if len(req.Data) == 0 || string(req.Data) == "null" {
			return fail("bad request: verify has no data")
		}
		if err := json.Unmarshal(req.Data, &in); err != nil {
			return fail("bad request: the data of verify: %s", plugin.CleanReason(err.Error()))
		}
		if err := CheckIn(in); err != nil {
			return fail("bad request: %s", err.Error())
		}
		out = impl.Verify(ctx, in)
	default:
		return fail("unknown operation %q", plugin.CleanReason(op))
	}
	if err := json.NewEncoder(stdout).Encode(out); err != nil {
		return fail("write the answer: %v", err)
	}
	return 0
}
