// Package source is the release source contract (DESIGN.md section 31):
// a plugin finds a release of a project on a forge or a server, and
// downloads its files. pullgate never trusts a source on its own: core
// hashes each file itself, and a verifier (section 29) checks it.
package source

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

// Type is the plugin type of a release source in the catalog.
const Type = "source"

// ContractVersion is the version of this contract.
const ContractVersion = 1

// The operations of a source, besides describe.
const (
	// OpLookup finds a project: its canonical path and its stable ID.
	OpLookup = "lookup"
	// OpResolve finds a release: its version and the names of its
	// files and of their evidence.
	OpResolve = "resolve"
	// OpFetch downloads one file of a release into a folder of root.
	OpFetch = "fetch"
)

// What a source can do, in Can of describe.
const (
	// CanLatest: resolve takes the version "latest".
	CanLatest = "latest"
	// CanLookup: lookup gives a stable ID of the project.
	CanLookup = "stable_id"
)

func init() {
	// A source reads a release, never the commit of an instance before
	// the tap.
	plugin.Register(Type, plugin.Contract{Version: ContractVersion, Ops: map[string]plugin.Op{
		OpLookup: {}, OpResolve: {}, OpFetch: {},
	}})
	plugin.Builtins = append(plugin.Builtins, Builtin("source-github"))
}

// Owner is the owner part of the IDs of the sources that pullgate ships.
const Owner = "code6x.pullgate/"

// GitHub is the ID of source-github.
const GitHub = Owner + "source-github"

// DefaultUser is the user of the sources that pullgate ships, unless the
// catalog says another: root, as the downloads of pullgate ran before.
// fetch writes into a folder of root.
const DefaultUser = "root"

// BuiltinTimeout is the time limit of a shipped source: a download of
// 64 MiB on a slow line.
const BuiltinTimeout = 10 * time.Minute

// Builtin is the catalog entry of a source that pullgate ships: the
// pullgate binary with the arguments "plugin NAME".
func Builtin(name string) plugin.Entry {
	return plugin.Entry{
		ID: Owner + name, Type: Type, Path: "/usr/local/bin/pullgate", Args: []string{"plugin", name},
		Version: plugin.SelfSHA, SHA256: plugin.SelfSHA, User: DefaultUser,
		Timeout: config.Duration{Duration: BuiltinTimeout},
	}
}

// Latest is the version that asks resolve for the newest release.
const Latest = "latest"

// SumsFile is the usual name of the list of SHA-256 sums of a release.
const SumsFile = "SHA256SUMS"

// Ref names a project of a source: the base URL of the forge or server,
// and the path of the project there. Both come from root's host config
// or from the command line of root, never from a commit.
type Ref struct {
	// Base is the base URL: https://HOST[:PORT][/PATH], no user, query or
	// fragment. http is only for a test server on 127.0.0.1.
	Base string `json:"base"`
	// Project is the path of the project: one to four parts of
	// A-Za-z0-9_.+- joined by "/", for example OWNER/REPO.
	Project string `json:"project"`
}

// LookupIn is the data of lookup.
type LookupIn struct {
	Ref
	Settings json.RawMessage `json:"settings,omitempty"`
}

// LookupOut is the answer of lookup.
type LookupOut struct {
	// Project is the canonical path of the project (for example the
	// exact case of the forge).
	Project string `json:"project"`
	// ID is the stable ID of the project where the forge has one, else
	// "". It stays when the project is renamed, and changes when it is
	// deleted and made again under the same name.
	ID string `json:"id,omitempty"`
}

// ResolveIn is the data of resolve.
type ResolveIn struct {
	Ref
	// Version is X.Y.Z, or "latest" (when describe lists CanLatest).
	Version  string          `json:"version"`
	Settings json.RawMessage `json:"settings,omitempty"`
}

// ResolveOut is the answer of resolve.
type ResolveOut struct {
	// Version is X.Y.Z of the release that was found.
	Version string `json:"version"`
	// Files are the names of the files of the release.
	Files []string `json:"files"`
	// Evidence maps a file to the name of its evidence file (for example
	// a Sigstore bundle), when the release has one.
	Evidence map[string]string `json:"evidence,omitempty"`
}

// FetchIn is the data of fetch.
type FetchIn struct {
	Ref
	Version string `json:"version"`
	// Name is the name of one file of the release.
	Name string `json:"name"`
	// Dir is a new, empty folder of root, 0700, that core makes for this
	// call. The plugin writes the file Dir/Name there, and nothing else.
	Dir string `json:"dir"`
	// Max is the largest size in bytes; a larger file is a failure.
	Max      int64           `json:"max"`
	Settings json.RawMessage `json:"settings,omitempty"`
}

// FetchOut is the answer of fetch.
type FetchOut struct {
	// Size is the size of the file it wrote. Core reads the file itself,
	// and refuses it when its size is another.
	Size int64 `json:"size"`
}

// Largest sizes core asks for.
const (
	MaxLimit = 256 << 20
)

var (
	partRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]{0,99}$`)
	// A later part of a project may start with "-" (a repository on
	// GitHub may); the first part never does.
	laterRE   = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.+-]{0,99}$`)
	nameRE    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]{0,254}$`)
	versionRE = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,8})\.(?:0|[1-9][0-9]{0,8})\.(?:0|[1-9][0-9]{0,8})$`)
	idRE      = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)
)

// ValidVersion is true for X.Y.Z with no leading zeros.
func ValidVersion(v string) bool { return versionRE.MatchString(v) }

// ValidName is true for a file name of a release: A-Za-z0-9_.+-, not
// starting with "." or "-", at most 255 characters.
func ValidName(n string) bool { return nameRE.MatchString(n) }

// ValidProject is true for a project path of one to four parts of
// A-Za-z0-9_.+-; no part starts with "." (so no "." or ".."), and only a
// later part may start with "-".
func ValidProject(p string) bool {
	parts := strings.Split(p, "/")
	if len(parts) > 4 {
		return false
	}
	for i, s := range parts {
		re := partRE
		if i > 0 {
			re = laterRE
		}
		if !re.MatchString(s) {
			return false
		}
	}
	return true
}

// CheckRef checks a ref: a base URL and a project path.
func CheckRef(r Ref) error {
	if err := CheckBase(r.Base); err != nil {
		return err
	}
	if !ValidProject(r.Project) {
		return fmt.Errorf("the project %q is not a path of one to four parts of A-Za-z0-9_.+-", plugin.CleanReason(r.Project))
	}
	return nil
}

// CheckBase checks a base URL: https with a host, an optional port and
// path, and no user, query or fragment; or http on 127.0.0.1 (a test
// server).
func CheckBase(b string) error {
	u, err := url.Parse(b)
	bad := err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		strings.ContainsAny(b, "# \t\r\n\\") || strings.HasSuffix(b, "/") || u.Opaque != ""
	if !bad && u.Path != "" {
		for _, s := range strings.Split(strings.TrimPrefix(u.Path, "/"), "/") {
			if !partRE.MatchString(s) {
				bad = true
			}
		}
	}
	if !bad {
		switch {
		case u.Scheme == "https":
		case u.Scheme == "http" && u.Hostname() == "127.0.0.1" && u.Port() != "":
		default:
			bad = true
		}
	}
	if bad {
		shown := fmt.Sprintf("%q", plugin.CleanReason(b))
		if strings.Contains(b, "@") {
			// It may hold a password: never show it.
			shown = "(not shown: it has a user part)"
		}
		return fmt.Errorf("the base %s is not https://HOST[:PORT][/PATH] (or http://127.0.0.1:PORT for a test server), with no user, query, fragment or trailing /", shown)
	}
	return nil
}

// IsTest is true for the base of a test server: http on 127.0.0.1 with a
// port, and a good base.
func IsTest(base string) bool {
	u, err := url.Parse(base)
	return err == nil && CheckBase(base) == nil && u.Scheme == "http" && u.Hostname() == "127.0.0.1"
}

func checkVersion(v string, latest bool) error {
	if ValidVersion(v) || (latest && v == Latest) {
		return nil
	}
	return fmt.Errorf("the version %q is not X.Y.Z", plugin.CleanReason(v))
}

// CheckLookupIn checks the data of lookup.
func CheckLookupIn(in LookupIn) error { return CheckRef(in.Ref) }

// CheckResolveIn checks the data of resolve.
func CheckResolveIn(in ResolveIn) error {
	if err := CheckRef(in.Ref); err != nil {
		return err
	}
	return checkVersion(in.Version, true)
}

// CheckFetchIn checks the data of fetch: a ref, X.Y.Z, a file name, a
// clean absolute folder, and a size limit.
func CheckFetchIn(in FetchIn) error {
	if err := CheckRef(in.Ref); err != nil {
		return err
	}
	if err := checkVersion(in.Version, false); err != nil {
		return err
	}
	switch {
	case !ValidName(in.Name):
		return fmt.Errorf("the name %q is not a file name of A-Za-z0-9_.+-", plugin.CleanReason(in.Name))
	case !filepath.IsAbs(in.Dir) || filepath.Clean(in.Dir) != in.Dir || in.Dir == "/":
		return fmt.Errorf("the dir %q is not a clean absolute path", plugin.CleanReason(in.Dir))
	case in.Max <= 0 || in.Max > MaxLimit:
		return fmt.Errorf("the max %d is not 1 to %d bytes", in.Max, MaxLimit)
	}
	return nil
}

// CheckLookupOut checks the answer of lookup.
func CheckLookupOut(out LookupOut) error {
	switch {
	case !ValidProject(out.Project):
		return fmt.Errorf("lookup gave the project %q, not a project path", plugin.CleanReason(out.Project))
	case out.ID != "" && !idRE.MatchString(out.ID):
		return fmt.Errorf("lookup gave the ID %q, not 1 to 64 characters of A-Za-z0-9_.:-", plugin.CleanReason(out.ID))
	}
	return nil
}

// maxFiles is the largest number of files of one release.
const maxFiles = 1000

// CheckResolveOut checks the answer of resolve against the request: the
// version asked for (or X.Y.Z for "latest"), good file names, each once,
// and evidence that is a file of the release.
func CheckResolveOut(in ResolveIn, out ResolveOut) error {
	if !ValidVersion(out.Version) || (in.Version != Latest && out.Version != in.Version) {
		return fmt.Errorf("resolve gave the version %q for %q", plugin.CleanReason(out.Version), in.Version)
	}
	if len(out.Files) > maxFiles {
		return fmt.Errorf("resolve gave %d files, more than %d", len(out.Files), maxFiles)
	}
	seen := map[string]bool{}
	for _, f := range out.Files {
		if !ValidName(f) {
			return fmt.Errorf("resolve gave the file name %q, not a name of A-Za-z0-9_.+-", plugin.CleanReason(f))
		}
		if seen[f] {
			return fmt.Errorf("resolve gave the file %q twice", f)
		}
		seen[f] = true
	}
	for f, e := range out.Evidence {
		if !seen[f] || !seen[e] || f == e {
			return fmt.Errorf("resolve gave the evidence %q for %q, which are not two files of the release", plugin.CleanReason(e), plugin.CleanReason(f))
		}
	}
	return nil
}

// Caller calls a plugin; *plugin.Caller is one.
type Caller interface {
	Call(ctx context.Context, id, op string, in, out any) error
	DescribeCheck(ctx context.Context, id string) (*plugin.Description, error)
}

var _ Caller = (*plugin.Caller)(nil)

// Describe checks that id is a source of this contract with every
// operation, and returns what it can do.
func Describe(ctx context.Context, c Caller, id string) (*plugin.Description, error) {
	d, err := c.DescribeCheck(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("source %s: %w", id, err)
	}
	if d.ID != id || d.Contract != Type || d.ContractVersion != ContractVersion || !d.Has(OpLookup) || !d.Has(OpResolve) || !d.Has(OpFetch) {
		return nil, fmt.Errorf("source %s is not a %s of version %d with the ops lookup, resolve and fetch. Fix: name a source plugin of this contract", id, Type, ContractVersion)
	}
	return d, nil
}

func callErr(ctx context.Context, err error) error {
	if err == nil && ctx.Err() != nil {
		// An answer after the time limit or a cancel does not count.
		return ctx.Err()
	}
	return err
}

// Lookup asks the source id for the canonical path and stable ID of a
// project, and checks the answer. Like Resolve and Fetch, it checks
// describe first.
func Lookup(ctx context.Context, c Caller, id string, in LookupIn) (LookupOut, error) {
	if err := CheckLookupIn(in); err != nil {
		return LookupOut{}, fmt.Errorf("source %s: %w. Fix: correct the base or the project", id, err)
	}
	if _, err := Describe(ctx, c, id); err != nil {
		return LookupOut{}, err
	}
	var out LookupOut
	if err := callErr(ctx, c.Call(ctx, id, OpLookup, in, &out)); err != nil {
		return LookupOut{}, fmt.Errorf("source %s could not find the project %s at %s: %w. Fix: check the project and the network, then try again", id, in.Project, in.Base, err)
	}
	if err := CheckLookupOut(out); err != nil {
		return LookupOut{}, fmt.Errorf("source %s: %w. Fix: the source plugin is wrong; fix or replace it", id, err)
	}
	return out, nil
}

// Resolve asks the source id for a release, and checks the answer. The
// source must list CanLatest for the version "latest".
func Resolve(ctx context.Context, c Caller, id string, in ResolveIn) (ResolveOut, error) {
	if err := CheckResolveIn(in); err != nil {
		return ResolveOut{}, fmt.Errorf("source %s: %w. Fix: correct the base, the project or the version", id, err)
	}
	d, err := Describe(ctx, c, id)
	if err != nil {
		return ResolveOut{}, err
	}
	if in.Version == Latest {
		if !slices.Contains(d.Can, CanLatest) {
			return ResolveOut{}, fmt.Errorf("source %s cannot find the newest release (describe does not list %q). Fix: give an exact version X.Y.Z", id, CanLatest)
		}
	}
	var out ResolveOut
	if err := callErr(ctx, c.Call(ctx, id, OpResolve, in, &out)); err != nil {
		return ResolveOut{}, fmt.Errorf("source %s could not find the release %s of %s: %w. Fix: check that the release exists, and the network, then try again", id, in.Version, in.Project, err)
	}
	if err := CheckResolveOut(in, out); err != nil {
		return ResolveOut{}, fmt.Errorf("source %s: %w. Fix: the source plugin is wrong; fix or replace it", id, err)
	}
	return out, nil
}

// Has is true when the release has the file n.
func (o ResolveOut) Has(n string) bool { return slices.Contains(o.Files, n) }

// Fetch asks the source id to download the file in.Name, then reads it
// itself: a regular file, not a link, at most in.Max bytes. It makes
// the folder of the download itself (in.Dir is set here): a new folder
// of root, 0700, in the temporary folder, which must pass the check of
// rule 6 for uid (a folder that others can write only with the sticky
// bit, as /tmp). Whatever the plugin wrote is removed. It returns the
// bytes; the caller hashes them, and a verifier checks them.
func Fetch(ctx context.Context, c Caller, id string, uid uint32, in FetchIn) ([]byte, error) {
	dir, err := NewDir(uid)
	if err != nil {
		return nil, fmt.Errorf("source %s: the folder of the download: %w", id, err)
	}
	defer func() { _ = removeAll(dir) }()
	in.Dir = dir
	if err := CheckFetchIn(in); err != nil {
		return nil, fmt.Errorf("source %s: %w. Fix: correct the request", id, err)
	}
	if _, err := Describe(ctx, c, id); err != nil {
		return nil, err
	}
	// The size must be in the answer: a missing size is not 0.
	var out struct {
		Size *int64 `json:"size"`
	}
	if err := callErr(ctx, c.Call(ctx, id, OpFetch, in, &out)); err != nil {
		return nil, fmt.Errorf("source %s could not download %s of %s %s: %w. Fix: check that the release has this file, and the network, then try again", id, in.Name, in.Project, in.Version, err)
	}
	b, err := readOne(in.Dir, in.Name, in.Max)
	if err == nil && (out.Size == nil || *out.Size != int64(len(b))) {
		err = fmt.Errorf("its answer has no size, or another size than the %d bytes of the file", len(b))
	}
	if err != nil {
		return nil, fmt.Errorf("source %s said it downloaded %s, but %w. Nothing was used. Fix: the source plugin is wrong; fix or replace it", id, in.Name, err)
	}
	return b, nil
}

// Local runs a source in this process, through Serve, as "pullgate plugin
// NAME OP" would: the same request, the same checks, the same answer.
type Local struct {
	ID   string
	Impl Impl
}

var _ Caller = Local{}

// Call encodes the request, serves it, and decodes the answer.
func (l Local) Call(ctx context.Context, id, op string, in, out any) error {
	if id != l.ID {
		return fmt.Errorf("plugin %s: this in-process source is %s", id, l.ID)
	}
	var data []byte
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		data = b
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
// version.
func (l Local) DescribeCheck(ctx context.Context, id string) (*plugin.Description, error) {
	var d plugin.Description
	if err := l.Call(ctx, id, plugin.Describe, nil, &d); err != nil {
		return nil, err
	}
	if d.ID != id || d.Contract != Type || d.ContractVersion != ContractVersion {
		return nil, fmt.Errorf("plugin %s: describe says id %q, contract %q version %d", id, plugin.CleanReason(d.ID), plugin.CleanReason(d.Contract), d.ContractVersion)
	}
	return &d, nil
}

// Impl is the code of one source plugin. An error is a failure with a
// short safe reason: it must never hold a secret.
type Impl interface {
	Describe() plugin.Description
	Lookup(ctx context.Context, in LookupIn) (LookupOut, error)
	Resolve(ctx context.Context, in ResolveIn) (ResolveOut, error)
	Fetch(ctx context.Context, in FetchIn) (FetchOut, error)
}

// Serve runs one operation of a source plugin: the request on stdin, the
// answer on stdout, a short reason on stderr and exit 1 on a failure.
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
	decode := func(v any) error {
		if len(req.Data) == 0 || string(req.Data) == "null" {
			return fmt.Errorf("%s has no data", op)
		}
		d := json.NewDecoder(bytes.NewReader(req.Data))
		d.DisallowUnknownFields()
		if err := d.Decode(v); err != nil {
			return fmt.Errorf("the data of %s: %s", op, plugin.CleanReason(err.Error()))
		}
		return nil
	}
	var out any
	var err error
	switch op {
	case plugin.Describe:
		out = impl.Describe()
	case OpLookup:
		var in LookupIn
		if err := decode(&in); err != nil {
			return fail("bad request: %s", err)
		}
		if err := CheckLookupIn(in); err != nil {
			return fail("bad request: %s", err)
		}
		out, err = impl.Lookup(ctx, in)
	case OpResolve:
		var in ResolveIn
		if err := decode(&in); err != nil {
			return fail("bad request: %s", err)
		}
		if err := CheckResolveIn(in); err != nil {
			return fail("bad request: %s", err)
		}
		out, err = impl.Resolve(ctx, in)
	case OpFetch:
		var in FetchIn
		if err := decode(&in); err != nil {
			return fail("bad request: %s", err)
		}
		if err := CheckFetchIn(in); err != nil {
			return fail("bad request: %s", err)
		}
		out, err = impl.Fetch(ctx, in)
	default:
		return fail("unknown operation %q", plugin.CleanReason(op))
	}
	if err != nil {
		return fail("%s", plugin.CleanReason(err.Error()))
	}
	if err := json.NewEncoder(stdout).Encode(out); err != nil {
		return fail("write the answer: %v", err)
	}
	return 0
}

// CheckCatalog checks the catalog source id before a fetch: it is in the
// catalog, of the type source, and its fetch runs as root, so that it can
// write the folder of root that core reads (DESIGN.md section 31).
func CheckCatalog(cat *plugin.Catalog, rules plugin.Rules, id string) error {
	e := cat.Find(id)
	if e == nil {
		return fmt.Errorf("the release source %s is not in the catalog %s. Fix: add it there, or name another with --source", id, cat.Path)
	}
	if e.Type != Type {
		return fmt.Errorf("plugin %s is a %s, not a %s. Fix: name a release source with --source", id, e.Type, Type)
	}
	cred, err := e.UserFor(OpFetch, rules)
	if err != nil {
		return err
	}
	if cred.UID != 0 {
		return fmt.Errorf("the release source %s runs fetch as %s, not root, so it cannot write the folder of root that pullgate reads. Fix: set user = \"root\" for it in %s", id, cred.Name, cat.Path)
	}
	return nil
}
