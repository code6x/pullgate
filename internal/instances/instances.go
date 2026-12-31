// Package instances reads instances.toml of a manager instance, and
// decides what one commit of the host repo adds (DESIGN.md section 23).
// It has no side effects: the check user runs it on the trees, and root
// runs it again before it adds anything.
package instances

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/source"
)

// FileName is the file of the manager's folder.
const FileName = "instances.toml"

// MaxFile is the largest instances.toml (and view file) that is read.
const MaxFile = 64 << 10

// Entry is one [[instance]] of instances.toml: data only.
type Entry struct {
	Name string `toml:"name"`
	// Recipe is the URL of a file of a GitHub release. Or else Project,
	// Version and File name the recipe, and the release source and its
	// base come from root's allow entry of Project (DESIGN.md section
	// 23): the entry never chooses them.
	Recipe         string `toml:"recipe"`
	Project        string `toml:"project"`
	Version        string `toml:"version"`
	File           string `toml:"file"`
	SHA256         string `toml:"sha256"`
	RecipeInstance string `toml:"recipe_instance"`
}

// project is OWNER/REPO of the entry's recipe ("" if it does not parse).
func (e Entry) project() string {
	if e.Recipe == "" {
		return e.Project
	}
	if s, err := recipe.ParseURL(e.Recipe); err == nil {
		return s.Slug()
	}
	return ""
}

// what is the recipe of the entry, for messages.
func (e Entry) what() string {
	if e.Recipe != "" {
		return e.Recipe
	}
	return e.Project + " v" + e.Version + " " + e.File
}

// File is instances.toml.
type File struct {
	Instance []Entry `toml:"instance"`
}

var sumRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Parse reads instances.toml. An unknown key (also "allow": the allow
// list is root's, never the repo's), a key not in lower case, a bad name,
// URL or SHA-256, or a name given twice is an error.
func Parse(b []byte) (*File, error) {
	var f File
	md, err := toml.Decode(string(b), &f)
	if err != nil {
		return nil, fmt.Errorf("%s does not parse: %w. Fix: correct the TOML", FileName, config.TOMLError(err))
	}
	if err := config.ExactKeys(md); err != nil {
		return nil, fmt.Errorf("%s: %w", FileName, err)
	}
	if u := md.Undecoded(); len(u) > 0 {
		return nil, fmt.Errorf("%s: unknown key %q. It holds only [[instance]] entries with name, recipe (or project, version and file), sha256 and recipe_instance; what may be added is in the manager's config on the host ([instances] allow). Fix: remove the key", FileName, u[0].String())
	}
	seen := map[string]bool{}
	for i, e := range f.Instance {
		where := fmt.Sprintf("%s: entry %d", FileName, i+1)
		if e.Name != "" {
			where += " (" + e.Name + ")"
		}
		switch {
		case !config.ValidName(e.Name):
			return nil, fmt.Errorf("%s: name %q is not an instance name. Fix: use [a-z0-9][a-z0-9-]{0,31}", where, e.Name)
		case seen[e.Name]:
			return nil, fmt.Errorf("%s: the name is given twice. Fix: keep one entry for each instance", where)
		case !sumRE.MatchString(e.SHA256):
			return nil, fmt.Errorf("%s: sha256 is not 64 hex digits in lower case. Fix: give the SHA-256 of the recipe file (sha256sum FILE)", where)
		case e.RecipeInstance != "" && !config.ValidName(e.RecipeInstance):
			return nil, fmt.Errorf("%s: recipe_instance %q is not an instance name of a recipe. Fix: give the name from the recipe's manifest, or leave it out", where, e.RecipeInstance)
		}
		named := e.Project != "" || e.Version != "" || e.File != ""
		switch {
		case e.Recipe != "" && named:
			return nil, fmt.Errorf("%s: it has recipe and project, version or file. Fix: give either recipe (a URL of a GitHub release) or project, version and file", where)
		case e.Recipe != "":
			if _, err := recipe.ParseURL(e.Recipe); err != nil {
				return nil, fmt.Errorf("%s: recipe: %w", where, err)
			}
		case e.Project == "":
			return nil, fmt.Errorf("%s: it has no recipe and no project. Fix: give recipe (a URL of a GitHub release), or project = \"OWNER/REPO\", version and file", where)
		case !source.ValidVersion(e.Version):
			return nil, fmt.Errorf("%s: version %q is not X.Y.Z. Fix: write it like version = \"1.2.3\"", where, e.Version)
		case !recipe.ValidFile(e.File):
			return nil, fmt.Errorf("%s: file %q is not a recipe file name: FILE.tar.gz, that starts with a letter or digit, then A-Za-z0-9_.+-, at most 208 characters. Fix: write the name of the release file, like file = \"example_1.2.3_recipe.tar.gz\"", where, e.File)
		default:
			// The base is root's; here only the form is checked.
			if _, err := recipe.NewSource("", config.DefaultSourceBase, e.Project, e.Version, e.File); err != nil {
				return nil, fmt.Errorf("%s: give recipe (a URL of a GitHub release), or project, version and file: %w", where, err)
			}
		}
		seen[e.Name] = true
	}
	return &f, nil
}

// ReadTree reads instances.toml of a tree: a regular file, no symlink,
// at most MaxFile. tree "" (no old tree: the first apply) is an empty
// file. A tree without the file is an error when need is set.
func ReadTree(tree string, need bool) (*File, error) {
	if tree == "" {
		return &File{}, nil
	}
	b, err := readFile(filepath.Join(tree, FileName))
	if errors.Is(err, fs.ErrNotExist) && !need {
		return &File{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the folder of the manager has no good %s: %w. Fix: commit %s in the manager's folder", FileName, err, FileName)
	}
	return Parse(b)
}

// readFile reads a regular file, with no symlink, of at most MaxFile.
func readFile(p string) ([]byte, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // a file of a tree or of root, read as data
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", p)
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxFile+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxFile {
		return nil, fmt.Errorf("%s is larger than %d bytes", p, MaxFile)
	}
	return b, nil
}

// View is what root knows about the host, for the decision: its own
// allow list, the instances this manager added, and every instance name
// of the host. Root writes it for check and summary (they cannot read
// the configs), and makes it again itself for apply and health.
type View struct {
	Manager    string         `json:"manager"`
	Allow      []config.Allow `json:"allow"`
	TestServer bool           `json:"test_server"`
	Managed    []string       `json:"managed"`
	Instances  []string       `json:"instances"`
	// Records are the records of the instances this manager added, by
	// name: a new try of an add must be the same add.
	Records map[string]Added `json:"records"`
	// Folders are the [repo] dir of each instance config, by name: a new
	// instance may not take the folder of another one.
	Folders map[string]string `json:"folders"`
	// Leftovers are names with a state or spool folder but no instance
	// (one removed by hand): a new instance must not inherit its state.
	Leftovers []string `json:"leftovers"`
}

// Host is where root's files are: the configs, the state and the spool.
type Host struct {
	Etc, State, Spool string
}

// Added is what the record of an instance that the manager added says.
type Added struct {
	URL      string `json:"url"`
	SHA256   string `json:"sha256"`
	Instance string `json:"instance"`
	// For a recipe with no URL: its project, version, file and source.
	Repo    string `json:"repo,omitempty"`
	Version string `json:"version,omitempty"`
	File    string `json:"file,omitempty"`
	Source  string `json:"source,omitempty"`
	Base    string `json:"base,omitempty"`
}

// HostView makes the view from root's own files in etcDir: the manager's
// config, every NAME.toml, listener.toml and every NAME.recipe. A record
// that cannot be read is an error: fail closed.
func HostView(h Host, cfg *config.Instance, uid uint32) (*View, error) {
	etcDir := h.Etc
	if cfg.Instances == nil {
		return nil, fmt.Errorf("%s has no [instances] block, so instance %s is no manager. Fix: run pullgate instances only from a manager's config (pullgate bootstrap --manager)", cfg.Path, cfg.Name)
	}
	v := &View{Manager: cfg.Name, Allow: cfg.Instances.Allow, TestServer: cfg.Instances.TestServer, Managed: []string{}, Instances: []string{}, Records: map[string]Added{}, Folders: map[string]string{}, Leftovers: []string{}}
	ents, err := os.ReadDir(etcDir)
	if err != nil {
		return nil, err
	}
	add := func(n string) {
		if !slices.Contains(v.Instances, n) {
			v.Instances = append(v.Instances, n)
		}
	}
	for _, e := range ents {
		n := e.Name()
		// listener.toml and plugins.toml are host config, no instances.
		if base, ok := strings.CutSuffix(n, ".toml"); ok && config.ValidName(base) && !config.ReservedName(base) {
			add(base)
			var c struct {
				Repo struct {
					Dir string `toml:"dir"`
				} `toml:"repo"`
			}
			if _, err := toml.DecodeFile(filepath.Join(etcDir, n), &c); err != nil {
				return nil, fmt.Errorf("%s cannot be read: %w. Fix: correct it or move it away; until then the manager adds nothing", filepath.Join(etcDir, n), config.TOMLError(err))
			}
			if c.Repo.Dir != "" {
				v.Folders[base] = c.Repo.Dir
			}
		}
		if base, ok := strings.CutSuffix(n, ".recipe"); ok && config.ValidName(base) {
			r, err := recipe.ReadInstanceRecord(filepath.Join(etcDir, n))
			if err != nil {
				return nil, fmt.Errorf("the record %s cannot be read: %w. Fix: correct it or move it away; until then the manager adds nothing", filepath.Join(etcDir, n), err)
			}
			if r.ManagedBy == cfg.Name {
				v.Managed = append(v.Managed, base)
				a := Added{URL: r.URL, SHA256: r.SHA256, Instance: r.Instance}
				if r.URL == "" {
					a.Repo, a.Version, a.File, a.Source, a.Base = r.Repo, r.Version, r.File, r.Source, r.Base
				}
				v.Records[base] = a
			}
		}
	}
	if l, err := config.LoadListenerForUpdate(filepath.Join(etcDir, "listener.toml"), uid); err == nil {
		for _, n := range l.Instances {
			add(n)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("listener.toml: %w", err)
	}
	for _, d := range []string{h.State, h.Spool} {
		// Fail closed: without them, the check of left state is lost.
		if d == "" {
			return nil, errors.New("the state or the spool folder of pullgate is not known, so the manager adds nothing. Fix: run it from pullgate run or pullgate apply")
		}
		ents, err := os.ReadDir(d)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w. Fix: run pullgate doctor; the manager adds nothing until it can read it", d, err)
		}
		for _, e := range ents {
			if n := e.Name(); config.ValidName(n) && !slices.Contains(v.Instances, n) && !slices.Contains(v.Leftovers, n) {
				v.Leftovers = append(v.Leftovers, n)
			}
		}
	}
	slices.Sort(v.Instances)
	slices.Sort(v.Managed)
	slices.Sort(v.Leftovers)
	return v, nil
}

// Encode is the view as JSON, for the file of check and summary.
func (v *View) Encode() []byte {
	b, _ := json.MarshalIndent(v, "", "  ")
	return append(b, '\n')
}

// ReadView reads the view file that root wrote for check and summary.
func ReadView(p string) (*View, error) {
	if p == "" {
		return nil, errors.New("PULLGATE_INSTANCES_FILE is not set: pullgate instances check and summary run only as the check and summary of a manager instance. Fix: run them from pullgate run")
	}
	b, err := readFile(p)
	if err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	var v View
	if err := d.Decode(&v); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return &v, nil
}

// Plan is what one commit does: at most one new instance, and the
// entries removed whose instance is not on the host any more.
type Plan struct {
	Add     *Entry
	Source  recipe.Source
	Allow   config.Allow
	Removed []string
}

// Empty reports whether the commit changes no entry.
func (p *Plan) Empty() bool { return p.Add == nil && len(p.Removed) == 0 }

// Warning is the warning line of the question for an add.
func (p *Plan) Warning() string {
	return fmt.Sprintf("add %s: %s %s (its setup and apply run as root)", p.Add.Name, p.Source.Slug(), p.Source.Tag())
}

// Decide compares instances.toml of the new commit with that of the
// applied commit (old; empty before the first apply), with the view of
// the host. Only an entry that is new since the applied commit is acted
// on. Every refusal of DESIGN.md section 23 is an error that says how to
// fix it.
func Decide(old, cur *File, v *View) (*Plan, error) {
	p := &Plan{}
	byName := map[string]Entry{}
	for _, e := range cur.Instance {
		byName[e.Name] = e
	}
	oldNames := map[string]bool{}
	for _, o := range old.Instance {
		oldNames[o.Name] = true
		n, ok := byName[o.Name]
		if !ok {
			if slices.Contains(v.Instances, o.Name) {
				return nil, fmt.Errorf("the entry %s was removed, but the instance %s is still on this host. Removing an instance is not done from git. Fix: put the entry back; to remove the instance, as root on the host: systemctl disable --now pullgate-run@%s.timer pullgate-apply@%s.path pullgate-check@%s.path, remove it from instances in listener.toml, move /etc/pullgate/%s.*, /var/lib/pullgate/%s and /var/spool/pullgate/%s away, then remove the entry", o.Name, o.Name, o.Name, o.Name, o.Name, o.Name, o.Name, o.Name)
			}
			p.Removed = append(p.Removed, o.Name)
			continue
		}
		if n != o {
			if a, b := n.project(), o.project(); a != "" && b != "" && a != b {
				return nil, fmt.Errorf("the entry %s changed its recipe project from %s to %s. An entry records an add; it is never changed. Fix: put the entry back as it was", n.Name, b, a)
			}
			how := "the instance's own apply (pullgate recipe update)"
			if n.Recipe == "" {
				how = "pullgate recipe update, which does not take a recipe of another source yet (code6x/pullgate#147)"
			}
			return nil, fmt.Errorf("the entry %s changed (its recipe, project, version, file, sha256 or recipe_instance). An entry records an add; updates are the job of %s. Fix: put the entry back as it was", n.Name, how)
		}
	}
	var added []Entry
	for _, e := range cur.Instance {
		if !oldNames[e.Name] {
			added = append(added, e)
		}
	}
	if len(added) > 1 {
		var names []string
		for _, e := range added {
			names = append(names, e.Name)
		}
		return nil, fmt.Errorf("%d new entries since the applied commit (%s); one commit adds at most one instance. Fix: add one entry, merge it, tap Apply, then add the next", len(added), strings.Join(names, ", "))
	}
	if len(added) == 0 {
		return p, nil
	}
	e := added[0]
	switch {
	case e.Name == "listener" || e.Name == "plugins":
		return nil, fmt.Errorf("the entry %s: %s is the name of the listener's config or the plugin catalog (%s.toml), not of an instance. Fix: give the new instance another name", e.Name, e.Name, e.Name)
	case e.Name == v.Manager:
		return nil, fmt.Errorf("the entry %s has the name of the manager itself. Fix: give the new instance another name", e.Name)
	case slices.Contains(v.Instances, e.Name) && !slices.Contains(v.Managed, e.Name):
		return nil, fmt.Errorf("the entry %s names an instance that is on this host already, and that this manager did not add. Fix: give the new instance another name", e.Name)
	case slices.Contains(v.Leftovers, e.Name):
		return nil, fmt.Errorf("the entry %s names an instance that was removed by hand, but its state or spool folder is still on the host. A new instance must not take its old state. Fix: as root, move /var/lib/pullgate/%s and /var/spool/pullgate/%s away, then commit again", e.Name, e.Name, e.Name)
	case slices.Contains(v.Managed, e.Name):
		// A retry of an add that failed late (its config and record are
		// written): it must be the same add.
		r, ok := v.Records[e.Name]
		same := r.URL == e.Recipe
		if e.Recipe == "" {
			same = r.URL == "" && r.Repo == e.Project && r.Version == e.Version && r.File == e.File
		}
		if !ok || !same || r.SHA256 != e.SHA256 || (e.RecipeInstance != "" && r.Instance != e.RecipeInstance) {
			was := r.URL
			if was == "" {
				was = r.Repo + " v" + r.Version + " " + r.File
			}
			return nil, fmt.Errorf("the entry %s names an instance that this manager added already from another recipe (%s). A new try of an add must name the same recipe, sha256 and recipe_instance. Fix: put back the values of the first add, or give the new instance another name", e.Name, was)
		}
	}
	for owner, dir := range v.Folders {
		if owner != e.Name && (dir == e.Name || strings.HasPrefix(dir, e.Name+"/")) {
			return nil, fmt.Errorf("the entry %s would act on the folder %s/ of the host repo, but the instance %s acts on %s/ already. Fix: give the new instance another name", e.Name, e.Name, owner, dir)
		}
	}
	project := e.project()
	i := slices.IndexFunc(v.Allow, func(a config.Allow) bool { return a.Repo == project })
	if i < 0 {
		return nil, fmt.Errorf("the entry %s names a recipe of %s, which this manager may not add. Fix: use a recipe of an allowed project, or (as root on the host) add it to [instances] allow in the manager's config", e.Name, project)
	}
	a := v.Allow[i]
	// The release source and its base are root's (the allow entry); the
	// entry only names the release.
	var src recipe.Source
	var err error
	if e.Recipe != "" {
		if src, err = recipe.ParseURL(e.Recipe); err != nil {
			return nil, fmt.Errorf("the entry %s: %w", e.Name, err)
		}
		if a.SourceID() == config.DefaultSource && a.Base != "" && a.Base != src.Base {
			return nil, fmt.Errorf("the entry %s names its recipe by a URL of %s, but this manager gets the recipes of %s from %s. Fix: give a recipe URL on %s", e.Name, src.Base, project, a.SourceBase(), a.SourceBase())
		}
		if a.SourceID() != config.DefaultSource {
			return nil, fmt.Errorf("the entry %s names its recipe by a URL of %s, but this manager gets the recipes of %s from the source %s at %s. Fix: give project, version and file instead of recipe", e.Name, src.Base, project, a.SourceID(), a.SourceBase())
		}
	} else {
		if a.SourceID() == config.DefaultSource {
			return nil, fmt.Errorf("the entry %s names its recipe by project, version and file, but %s is on source-github: its entries give the recipe URL, so that pullgate recipe update can find the next version. Fix: give recipe = %q instead", e.Name, project, a.SourceBase()+"/"+e.Project+"/releases/download/v"+e.Version+"/"+e.File)
		}
		if src, err = recipe.NewSource(a.Source, a.SourceBase(), e.Project, e.Version, e.File); err != nil {
			return nil, fmt.Errorf("the entry %s: %w", e.Name, err)
		}
	}
	if src.Test && !v.TestServer {
		return nil, fmt.Errorf("the entry %s names a recipe on a test server (%s). Fix: use a release on https://github.com, or a base of the allow entry", e.Name, e.what())
	}
	if r, ok := v.Records[e.Name]; ok && slices.Contains(v.Managed, e.Name) && e.Recipe == "" && (r.Source != src.SourceID() || r.Base != src.Base) {
		return nil, fmt.Errorf("the entry %s names an instance that this manager added already from the source %s at %s, not %s at %s. Fix: give the new instance another name", e.Name, r.Source, r.Base, src.SourceID(), src.Base)
	}
	if a.MinVersion != "" && recipe.Older(src.Version, a.MinVersion) {
		return nil, fmt.Errorf("the entry %s names version %s of %s; this manager adds %s %s or newer. Fix: use a newer release", e.Name, src.Version, src.Slug(), src.Slug(), a.MinVersion)
	}
	if a.SignerWorkflow == "" {
		a.SignerWorkflow = config.DefaultSignerWorkflow
	}
	// A retry without recipe_instance takes the instance of the record,
	// so it sets up the same instance of the manifest as the first try.
	if r, ok := v.Records[e.Name]; ok && slices.Contains(v.Managed, e.Name) && e.RecipeInstance == "" {
		e.RecipeInstance = r.Instance
	}
	p.Add, p.Source, p.Allow = &e, src, a
	return p, nil
}

// Refuse says why a config may not add instances, or nil. doctor shows
// the same reasons as problems.
func Refuse(cfg *config.Instance) error {
	switch {
	case cfg.Instances == nil:
		return fmt.Errorf("%s has no [instances] block, so %s is no manager. Fix: set up a manager with pullgate bootstrap --manager", cfg.Path, cfg.Name)
	case cfg.Mode != config.ModeAsk:
		return fmt.Errorf("%s: mode is %q; a manager must be in \"ask\" mode, else a merge brings root code with no tap. Nothing was added. Fix: set mode = \"ask\"", cfg.Path, cfg.Mode)
	case cfg.OnFailure != config.OnFailurePause:
		return fmt.Errorf("%s: on_failure is %q; a manager must use \"pause\": what a recipe's setup did as root cannot be rolled back. Nothing was added. Fix: set on_failure = \"pause\"", cfg.Path, cfg.OnFailure)
	}
	return nil
}
