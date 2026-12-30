package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/source"
	"github.com/code6x/pullgate/internal/state"
)

// Update is "pullgate recipe update" and "pullgate recipe use"
// (DESIGN.md section 21): an instance that was set up from a recipe moves
// to a newer version of it, forward only.
type Update struct {
	EtcDir    string
	Name      string
	Version   string // --version X.Y.Z (update), or the version of use
	URL       string // --url URL (update): instead of --version
	Reinstall bool   // update: the same version again
	Use       bool   // use: a version that recipe fetch unpacked; no download
	Fetcher   *recipe.Fetcher
	Out       io.Writer
	Now       func() time.Time
	// SourceFor gives the caller of a release source of the catalog,
	// after source.CheckCatalog (DESIGN.md section 31), for an instance
	// whose recipe came from another source than a GitHub URL. nil: such
	// an instance is refused.
	SourceFor func(id string) (source.Caller, error)
	// Setup is for the locks only, the recipe lock and, on a host with a config
	// instance, the lock of the updates: StateDir, UID, Command, and the program (Binary, Self,
	// WasInstalled). nil: no lock (tests).
	Setup *Setup
}

// UpdateUsage is the help text of the two commands.
const UpdateUsage = `pullgate recipe update NAME (--version X.Y.Z | --url URL) [--reinstall] [--gh PATH] [--dir DIR]
pullgate recipe use NAME X.Y.Z [--dir DIR]`

// Run moves the instance to the new version: the same checks as the
// first install, NAME.toml written again from the new template with the
// same local values (and a backup), and a new record. The folder of the
// version before is kept; older folders that no record names are removed.
func (u *Update) Run(ctx context.Context) error {
	if !config.ValidName(u.Name) {
		return fmt.Errorf("%q is not an instance name", u.Name)
	}
	u.Setup.noteInstalled()
	free := func() {}
	defer func() { free() }()
	lock := func() (err error) {
		o := &Options{Setup: u.Setup, Out: u.Out}
		free, err = o.lockRecipes(ctx, o.lockWait(DefaultRecipeWait), u.Name)
		return err
	}
	if u.Use {
		// It downloads nothing, so it can hold the lock from its first look:
		// after a wait it goes on from what the other program wrote.
		if err := lock(); err != nil {
			return err
		}
	}
	rp := recipe.RecordPath(u.EtcDir, u.Name)
	rec, err := recipe.ReadInstanceRecord(rp)
	if err != nil {
		return fmt.Errorf("instance %s has no good recipe record (%w). Fix: set it up with pullgate bootstrap --recipe URL first", u.Name, err)
	}
	var src recipe.Source
	var sc source.Caller
	newURL := u.URL
	if rec.URL == "" && rec.Source != "" {
		// A recipe of another release source (DESIGN.md sections 21
		// and 31): the source, its base, the project and the file name
		// come from the record; only the version is new.
		if src, sc, err = u.fromSource(rp, rec); err != nil {
			return err
		}
		newURL = src.SourceID() + " " + src.Base + " " + src.Slug() + " " + src.Tag() + " " + src.File
	} else {
		cur, err := recipe.ParseURL(rec.URL)
		if err != nil || cur.Slug() != rec.Repo {
			return fmt.Errorf("%s: the url %q is not the recipe of the record. Fix: set the instance up again with pullgate bootstrap --recipe URL", rp, rec.URL)
		}
		if u.Use || newURL == "" {
			if u.URL != "" && u.Use {
				return errors.New("recipe use takes a version, not --url")
			}
			// The same release file name, with the new version in it.
			newURL = cur.WithVersion(u.Version).URL
		}
		if src, err = recipe.ParseURL(newURL); err != nil {
			return err
		}
	}
	if src.Slug() != rec.Repo {
		return fmt.Errorf("%s is a recipe of %s, but instance %s runs one of %s. Fix: to change the project, set it up again with pullgate bootstrap --recipe URL --replace-config", newURL, src.Slug(), u.Name, rec.Repo)
	}
	switch {
	case recipe.Older(src.Version, rec.Version):
		return fmt.Errorf("instance %s runs version %s of %s; %s is older. Updates go forward only. Nothing was written. Fix: give a newer version", u.Name, rec.Version, rec.Repo, src.Version)
	case src.Version == rec.Version && u.Use:
		say(u.Out, "Instance %s uses version %s of %s already. Nothing to do.", u.Name, rec.Version, rec.Repo)
		return nil
	case src.Version == rec.Version && !u.Reinstall:
		return fmt.Errorf("instance %s runs version %s of %s already. Nothing was written. Fix: give a newer version, or --reinstall to install the same one again", u.Name, rec.Version, rec.Repo)
	}
	c, err := config.Load(u.EtcDir, u.Name, u.Fetcher.UID)
	if err != nil {
		return fmt.Errorf("instance %s: %w", u.Name, err)
	}
	f := *u.Fetcher
	f.Bundle, f.Workflow = rec.Bundle, rec.SignerWorkflow
	if sc != nil {
		f.Source = sc
	}
	o := &Options{
		EtcDir: u.EtcDir, Out: u.Out, Now: u.Now, Fetcher: &f, Host: rec.Host, Recipe: newURL,
		ReplaceConfig: true, keepMode: true, ManagedBy: rec.ManagedBy, Setup: u.Setup,
		Instances: []Instance{{Name: u.Name, URL: c.Repo.URL, Branch: c.Repo.Branch, From: rec.Instance}},
	}
	if src.URL == "" {
		o.RecipeSource = &src
	}
	if err := o.locals(); err != nil {
		return err
	}
	var rr *recipeRun
	if u.Use {
		rr, err = o.openRecipe(src)
	} else {
		rr, err = o.fetchRecipe(ctx)
	}
	if err != nil {
		return err
	}
	if !u.Use {
		if err := lock(); err != nil {
			return err
		}
	}
	write := func() error { return u.write(o, c.Path, rp, rec, src, rr) }
	if config.HostConfigOff() != nil {
		// No config instance writes these files. So it does not take the lock
		// of the updates: pullgate update holds that lock while it waits for the network, and the apply
		// that calls this has a time limit.
		return write()
	}
	return o.withUpdateLock(ctx, write)
}

// write writes the new config and the new record, over those that Run read. A
// config that somebody else changed in the meantime, for example the apply of
// the config instance after a tap, is not touched. The
// caller holds the recipe lock of the instance, and with a config instance the
// lock of the updates too.
func (u *Update) write(o *Options, path, rp string, rec *recipe.InstanceRecord, src recipe.Source, rr *recipeRun) error {
	if now, err := recipe.ReadInstanceRecord(rp); err != nil || *now != *rec {
		return changedMeanwhile(rp)
	}
	old, err := os.ReadFile(path) //nolint:gosec // root's own config folder; recipeConfig compares it
	if err != nil {
		return changedMeanwhile(path)
	}
	// The baseline keeps the mode, including any earlier drift.
	if _, err := o.recipeConfig(u.Name, rr, map[string]string{}); err != nil {
		return err
	}
	if err := o.writeRecord(u.Name, rr); err != nil {
		// The config and the record must name the same version.
		if rerr := state.WriteFileAtomic(path, old, 0o600); rerr != nil {
			return fmt.Errorf("%w; and %s could not be put back: %w. Fix: copy the newest %s.bak-* back to %s, then run this again", err, path, rerr, path, path)
		}
		return fmt.Errorf("%w. %s was put back. Fix: check the disk, then run this again", err, path)
	}
	say(u.Out, "Instance %s: now on version %s of %s (it counts from the next run). The folder of %s is kept.", u.Name, src.Version, rec.Repo, rec.Version)
	u.prune(src, rec.Version)
	return nil
}

// fromSource is the new version of a recipe that came from a release
// source (the record has source and base, no URL). The source must be
// in the catalog and pass its checks (source.CheckCatalog), also for
// recipe use, so a source that the owner removed is never used again.
// The base, the project and the file are checked as when the manager
// added the instance.
func (u *Update) fromSource(rp string, rec *recipe.InstanceRecord) (recipe.Source, source.Caller, error) {
	if u.URL != "" {
		return recipe.Source{}, nil, fmt.Errorf("%s: the recipe of instance %s came from the release source %s, not from a URL, so --url does not fit it. Nothing was changed. Fix: give --version X.Y.Z", rp, u.Name, rec.Source)
	}
	if !recipe.ValidVersion(u.Version) {
		return recipe.Source{}, nil, fmt.Errorf("%q is not a version X.Y.Z. Nothing was changed. Fix: give the version as X.Y.Z, such as 1.2.4", u.Version)
	}
	plugin := rec.Source
	if plugin == source.GitHub {
		plugin = ""
	}
	cur, err := recipe.NewSource(plugin, rec.Base, rec.Repo, rec.Version, rec.File)
	if err != nil {
		return recipe.Source{}, nil, fmt.Errorf("%s: the record of instance %s is not a good recipe of a release source: %w. Nothing was changed. Fix: set the instance up again", rp, u.Name, err)
	}
	src := cur.WithVersion(u.Version)
	if src.File == cur.File && src.Version != cur.Version {
		return recipe.Source{}, nil, fmt.Errorf("%s: the file %s of instance %s does not hold its version %s, so the file of version %s is not known. Nothing was changed. Fix: add the new version as a new instance through the manager", rp, rec.File, u.Name, rec.Version, u.Version)
	}
	if !recipe.ValidFile(src.File) {
		return recipe.Source{}, nil, fmt.Errorf("the file of version %s, %q, is not a recipe file name. Nothing was changed", u.Version, src.File)
	}
	if src.SourceID() == source.GitHub {
		return src, nil, nil // source-github of this binary, as for the manager
	}
	if u.SourceFor == nil {
		return recipe.Source{}, nil, fmt.Errorf("the release source %s of instance %s is not available here. Nothing was changed. Fix: add it to /etc/pullgate/plugins.toml", src.SourceID(), u.Name)
	}
	sc, err := u.SourceFor(src.SourceID())
	if err != nil {
		return recipe.Source{}, nil, fmt.Errorf("the release source %s of instance %s cannot be used: %w. Nothing was changed", src.SourceID(), u.Name, err)
	}
	return src, sc, nil
}

func say(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format+"\n", a...) }

// openRecipe is fetchRecipe for "recipe use": the version folder that
// recipe fetch unpacked, checked again, with no download.
func (o *Options) openRecipe(src recipe.Source) (*recipeRun, error) {
	rr := &recipeRun{src: src, dir: filepath.Join(o.Fetcher.Dir, src.Owner, src.Repo, src.Version), picks: map[string]*recipe.Instance{}, configs: map[string][]byte{}}
	if err := checkValue("@RECIPE_DIR@", rr.dir); err != nil {
		return nil, err
	}
	f := *o.Fetcher
	f.Check = o.checkTemplates(rr)
	res, err := f.Open(src)
	if err != nil {
		return nil, err
	}
	rr.res, rr.src = res, res.Source
	return rr, nil
}

// prune removes the version folders of the recipe that are older than
// the version before, and that nothing names: no record (by its repo and
// version, or its folder), and no config of the config folder. When a
// record cannot be read, it removes nothing.
func (u *Update) prune(src recipe.Source, before string) {
	repoDir := filepath.Join(u.Fetcher.Dir, src.Owner, src.Repo)
	used := map[string]bool{}
	recs, _ := filepath.Glob(filepath.Join(u.EtcDir, "*.recipe"))
	for _, p := range recs {
		r, err := recipe.ReadInstanceRecord(p)
		if err != nil {
			say(u.Out, "Note: no old folder is removed, because %s cannot be read: %v", p, err)
			return
		}
		used[filepath.Clean(r.Dir)] = true
		if r.Repo == src.Slug() {
			used[filepath.Join(repoDir, r.Version)] = true
		}
	}
	var configs []string
	tomls, _ := filepath.Glob(filepath.Join(u.EtcDir, "*.toml"))
	for _, p := range tomls {
		b, err := os.ReadFile(p) //nolint:gosec // root's own config folder
		if err != nil {
			say(u.Out, "Note: no old folder is removed, because %s cannot be read: %v", p, err)
			return
		}
		configs = append(configs, string(b))
	}
	ents, err := os.ReadDir(repoDir)
	if err != nil {
		return
	}
	for _, e := range ents {
		v := e.Name()
		p := filepath.Join(repoDir, v)
		if !e.IsDir() || v == src.Version || v == before || used[p] || !recipe.ValidVersion(v) || !recipe.Older(v, before) {
			continue
		}
		named := false
		for _, c := range configs {
			named = named || strings.Contains(c, p+"/")
		}
		if named {
			continue
		}
		if err := os.RemoveAll(p); err != nil {
			say(u.Out, "Note: could not remove the old folder %s: %v", p, err)
			continue
		}
		say(u.Out, "Removed the old folder %s.", p)
	}
}
