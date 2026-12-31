package bootstrap

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/owned"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/state"
)

// recipeRun is the recipe of a "bootstrap --recipe": the checked source,
// the instance of the manifest for each --instance, and its config, made
// from the template before anything is written.
type recipeRun struct {
	src      recipe.Source
	res      *recipe.Result
	dir      string                      // the version folder
	picks    map[string]*recipe.Instance // by --instance name
	configs  map[string][]byte           // the config from the template, by --instance name
	workflow string                      // the signer workflow of the folder (--from-repo), or ""
	notes    map[string][]string         // what a rewrite kept against the template, or lost, by --instance name
}

// local is what an instance's config is made with: from the command
// line, or from the config that is there already.
type local struct {
	url, branch, key, knownHosts, checkUser, dir string
	kept                                         *config.Instance // the NAME.toml that is there, or nil
	limits                                       map[string]any   // the [limits] keys that kept sets itself, with no defaults
	record                                       []byte           // the NAME.recipe that is there, or nil
}

// SetupTimeout is the most a recipe's setup may run.
const SetupTimeout = 30 * time.Minute

// Placeholders are the only placeholders of a template.
var Placeholders = []string{"@NAME@", "@HOST@", "@REPO_URL@", "@BRANCH@", "@RECIPE_DIR@"}

var placeholderRE = regexp.MustCompile(`@[A-Z][A-Z0-9_]*@`)

// checkValue refuses a placeholder value that could break out of a TOML
// string: a quote, a backslash, a newline or another control character.
func checkValue(key, v string) error {
	for _, r := range v {
		if r == '"' || r == '\'' || r == '\\' || r < 0x20 || r == 0x7f {
			return fmt.Errorf("the value of %s (%q) holds a quote, a backslash, a newline or a control character, which pullgate does not put in a config. Nothing was written. Fix: give a value without them", key, v)
		}
	}
	if m := placeholderRE.FindString(v); m != "" {
		return fmt.Errorf("the value of %s (%q) holds %s, which looks like a placeholder. Nothing was written. Fix: give a value without it", key, v, m)
	}
	return nil
}

// host is the value of @HOST@.
func (o *Options) host() string {
	if o.Host != "" {
		return o.Host
	}
	h, _ := os.Hostname()
	return h
}

// locals finds what each instance's config is made with. A config that
// is there already must load, and give the same repo.
func (o *Options) locals() error {
	o.local = map[string]*local{}
	for _, in := range o.Instances {
		// First: a later change of the config or of the record shows.
		record, err := readRecord(o.EtcDir, in.Name)
		if err != nil {
			return fmt.Errorf("--instance %s: %w", in.Name, err)
		}
		l := &local{record: record, url: in.URL, branch: in.Branch, checkUser: "pullgate-check-" + in.Name, dir: in.Dir}
		if p, _ := gitx.LocalPath(in.URL); p == "" {
			l.key, l.knownHosts = filepath.Join(o.EtcDir, in.Name+".key"), filepath.Join(o.EtcDir, in.Name+".known_hosts")
			if in.DeployKey != "" {
				l.key = in.DeployKey
			}
		}
		if _, err := os.Lstat(o.instanceConfig(in.Name)); err == nil {
			c, err := config.Load(o.EtcDir, in.Name, uint32(os.Geteuid())) //nolint:gosec // a uid fits in uint32
			if err != nil {
				return fmt.Errorf("--instance %s: %w. Fix: correct it, or move it away so bootstrap writes a new one", in.Name, err)
			}
			if c.Repo.URL != in.URL || (in.branchSet && c.Repo.Branch != in.Branch) {
				return fmt.Errorf("--instance %s: %s has the repo %s (branch %s), not the --repo and --branch of this run. A kept config keeps its repo. Fix: give the same --repo and --branch, or move %s away", in.Name, c.Path, c.Repo.URL, c.Repo.Branch, c.Path)
			}
			if err := keptMatches(in, c); err != nil {
				return err
			}
			// A kept config keeps its folder and its key (recipe update
			// and recipe use too).
			var sum string
			if l.limits, sum, err = limitsOf(c.Path); err != nil {
				return fmt.Errorf("--instance %s: the [limits] of %s cannot be read: %w. Fix: correct it, or move it away so bootstrap writes a new one", in.Name, c.Path, err)
			}
			if sum != c.SHA256 {
				return fmt.Errorf("--instance %s: %w", in.Name, changedMeanwhile(c.Path))
			}
			l.url, l.branch, l.key, l.knownHosts, l.checkUser, l.dir, l.kept = c.Repo.URL, c.Repo.Branch, c.Repo.DeployKey, c.Repo.KnownHosts, c.Commands.CheckUser, c.Repo.Dir, c
		}
		for k, v := range map[string]string{"@NAME@": in.Name, "@HOST@": o.host(), "@REPO_URL@": l.url, "@BRANCH@": l.branch} {
			if err := checkValue(k, v); err != nil {
				return fmt.Errorf("--instance %s: %w", in.Name, err)
			}
		}
		o.local[in.Name] = l
		// Forward only: a recipe older than the one of the record is
		// refused here too.
		if r, err := recipe.ReadInstanceRecord(recipe.RecordPath(o.EtcDir, in.Name)); err == nil {
			if src, err := o.recipeSource(); err == nil && src.Slug() == r.Repo && recipe.Older(src.Version, r.Version) {
				return fmt.Errorf("--instance %s runs version %s of %s; %s is older. Updates go forward only. Nothing was written. Fix: give a newer version", in.Name, r.Version, r.Repo, src.Version)
			}
		}
	}
	return nil
}

// readRecord is the text of NAME.recipe, or nil when there is none.
func readRecord(etc, name string) ([]byte, error) {
	b, err := os.ReadFile(recipe.RecordPath(etc, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

// sameRecord refuses to go on when another program installed a version of the
// recipe since locals looked. The caller holds the recipe lock of the
// instance and has run nothing of the recipe yet: the setup of an old version
// must not run over a newer one.
func (o *Options) sameRecord(name string) error {
	now, err := readRecord(o.EtcDir, name)
	if err != nil {
		return err
	}
	if was := o.local[name].record; (now == nil) != (was == nil) || !bytes.Equal(now, was) {
		return changedMeanwhile(recipe.RecordPath(o.EtcDir, name))
	}
	return nil
}

// pick is the instance of the manifest for --instance in: the one of
// --recipe-instance, else the one with the same name, else the only one.
func pick(m *recipe.Manifest, in Instance) (*recipe.Instance, error) {
	var names []string
	for i := range m.Instances {
		names = append(names, m.Instances[i].Name)
	}
	want := in.From
	if want == "" {
		want = in.Name
	}
	if i := slices.Index(names, want); i >= 0 {
		return &m.Instances[i], nil
	}
	if in.From == "" && len(names) == 1 {
		return &m.Instances[0], nil
	}
	return nil, fmt.Errorf("--instance %s: the recipe has no instance %q; it has %s. Nothing was written. Fix: give --recipe-instance NAME after --instance %s", in.Name, want, strings.Join(names, ", "), in.Name)
}

// fetchRecipe downloads, checks and unpacks the recipe, and makes the
// config of each instance from its template. A bad template fails inside
// the fetch, so it writes nothing.
func (o *Options) fetchRecipe(ctx context.Context) (*recipeRun, error) {
	src, err := o.recipeSource()
	if err != nil {
		return nil, err
	}
	rr := &recipeRun{src: src, dir: filepath.Join(o.Fetcher.Dir, src.Owner, src.Repo, src.Version), picks: map[string]*recipe.Instance{}, configs: map[string][]byte{}}
	if err := checkValue("@RECIPE_DIR@", rr.dir); err != nil {
		return nil, err
	}
	f := *o.Fetcher
	f.Out = o.Out
	f.Check = o.checkTemplates(rr)
	res, err := f.FetchSource(ctx, src)
	if err != nil {
		return nil, err
	}
	rr.res = res
	return rr, nil
}

// checkTemplates is the Check hook of the fetch: it makes the config of
// each instance from its template, in the unpacked folder dir.
func (o *Options) checkTemplates(rr *recipeRun) func(dir string, m *recipe.Manifest) error {
	return func(dir string, m *recipe.Manifest) error {
		for _, in := range o.Instances {
			ri, err := pick(m, in)
			if err != nil {
				return err
			}
			tpl, err := os.ReadFile(filepath.Join(dir, ri.Config)) //nolint:gosec // a checked path in the recipe folder
			if err != nil {
				return err
			}
			b, err := o.render(in.Name, o.local[in.Name], tpl, rr, ri)
			if err != nil {
				return err
			}
			rr.picks[in.Name], rr.configs[in.Name] = ri, b
		}
		return nil
	}
}

// render makes NAME.toml from a template: it fills the placeholders,
// refuses the keys that belong to pullgate, sets them itself, and checks
// the result like any instance config.
func (o *Options) render(name string, l *local, tpl []byte, rr *recipeRun, ri *recipe.Instance) ([]byte, error) {
	where := fmt.Sprintf("the template %s of the recipe instance %s", ri.Config, ri.Name)
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%s: %s. Nothing was written. Fix: do not use this recipe; report it to its project", where, fmt.Sprintf(format, a...))
	}
	// One pass: a value that holds a placeholder is not filled again.
	text := strings.NewReplacer("@NAME@", name, "@HOST@", o.host(), "@REPO_URL@", l.url, "@BRANCH@", l.branch, "@RECIPE_DIR@", rr.dir).Replace(string(tpl))
	if m := placeholderRE.FindString(text); m != "" {
		return nil, bad("the placeholder %s is not one of %s", m, strings.Join(Placeholders, ", "))
	}
	var t map[string]any
	md, err := toml.Decode(text, &t)
	if err != nil {
		return nil, bad("%v", err)
	}
	// "Mode" would set mode: the checks below must see every key as the
	// config reads it.
	if err := config.ExactKeys(md); err != nil {
		return nil, bad("%v", err)
	}
	if t == nil {
		t = map[string]any{}
	}
	table := func(k string) (map[string]any, error) {
		v, ok := t[k]
		if !ok {
			m := map[string]any{}
			t[k] = m
			return m, nil
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil, bad("%s is not a table", k)
		}
		return m, nil
	}
	repo, err := table("repo")
	if err != nil {
		return nil, err
	}
	cmds, err := table("commands")
	if err != nil {
		return nil, err
	}
	// A recipe never picks the mode, a key, the host keys, the user that
	// runs the checks, or the listener user.
	switch {
	case t["mode"] != nil:
		return nil, bad("it sets mode; pullgate always writes mode = \"ask\"")
	case repo["deploy_key"] != nil, repo["known_hosts"] != nil:
		return nil, bad("it sets [repo] deploy_key or known_hosts; pullgate writes them")
	case repo["dir"] != nil:
		return nil, bad("it sets [repo] dir; the folder of the repo is host config, from --repo-dir")
	case cmds["check_user"] != nil:
		return nil, bad("it sets [commands] check_user; pullgate writes it")
	case t["github"] != nil:
		return nil, bad("it sets [github]; the GitHub reports are host config, written by the owner")
	case t["promotion"] != nil:
		return nil, bad("it sets [promotion]; the promotion rule is host config, written by the owner")
	case t["sink"] != nil:
		return nil, bad("it sets [[sink]]; the sinks are host config, written by the owner")
	case t["listener"] != nil:
		return nil, bad("it sets [listener]; the listener user is pullgate's")
	case t["config"] != nil:
		return nil, bad("it sets [config]; the config instance is host config, made only by root")
	case t["instances"] != nil:
		return nil, bad("it sets [instances]; a manager instance is host config, made only by pullgate bootstrap --manager")
	case t["approvers"] != nil, t["approval_level"] != nil, t["channels"] != nil, t["channel"] != nil, t["approver"] != nil:
		// Who may approve is host config (DESIGN.md sections 20 and 30).
		return nil, bad("it sets approvers, approval_level or the channels; who may approve is host config, written by the owner")
	case repo["url"] != nil && repo["url"] != l.url, repo["branch"] != nil && repo["branch"] != l.branch:
		return nil, bad("it sets [repo] url or branch to another value than @REPO_URL@ and @BRANCH@")
	}
	t["mode"] = config.ModeAsk
	if o.keepMode && l.kept != nil {
		t["mode"] = l.kept.Mode // an update keeps the mode that the owner set
	}
	repo["url"], repo["branch"] = l.url, l.branch
	if l.key != "" {
		repo["deploy_key"] = l.key
	}
	if l.knownHosts != "" {
		repo["known_hosts"] = l.knownHosts
	}
	if l.dir != "" {
		repo["dir"] = l.dir
	}
	cmds["check_user"] = l.checkUser
	if l.kept != nil {
		// A rewrite from the recipe keeps who may approve, as the owner
		// set it: it never widens the approvers or lowers the level.
		if l.kept.Approvers != nil {
			t["approvers"] = *l.kept.Approvers
		}
		if l.kept.ApprovalLevel != "" {
			t["approval_level"] = l.kept.ApprovalLevel
		}
	}
	if l.kept != nil {
		notes, err := l.keepSafety(t, table)
		if err != nil {
			return nil, err
		}
		if rr.notes == nil {
			rr.notes = map[string][]string{}
		}
		rr.notes[name] = notes
	}
	if l.kept != nil && l.kept.Commands.Systemd() {
		// The owner chose the systemd sandbox of check and summary: a
		// rewrite from the recipe never makes it weaker. A recipe may set
		// these keys too (they only make the sandbox stronger, or say
		// that its check needs the network).
		k := l.kept.Commands
		delete(cmds, "check_network")
		delete(cmds, "check_memory")
		delete(cmds, "check_tasks")
		cmds["check_sandbox"] = k.CheckSandbox
		if k.CheckNetwork != nil {
			cmds["check_network"] = *k.CheckNetwork
		}
		if k.CheckMemory != "" {
			cmds["check_memory"] = k.CheckMemory
		}
		if k.CheckTasks != nil {
			cmds["check_tasks"] = int64(*k.CheckTasks)
		}
	}
	if l.kept != nil && l.kept.Listener.User != config.DefaultListenerUser {
		// Host config: the user whose approvals root takes.
		t["listener"] = map[string]any{"user": l.kept.Listener.User}
	}
	if l.kept != nil && l.kept.GitHub != nil {
		// Host config, not recipe config: a rewrite keeps it as it is.
		t["github"] = l.kept.GitHub
	}
	if l.kept != nil && l.kept.Promotion != nil {
		// Host config too, like [github] and the sinks it asks.
		t["promotion"] = l.kept.Promotion
	}
	if l.kept != nil {
		var sinks []config.Sink
		for _, s := range l.kept.Sinks {
			if !s.Legacy { // a sink that [github] maps to is not written
				sinks = append(sinks, s)
			}
		}
		if len(sinks) > 0 {
			t["sink"] = sinks // host config, kept as it is
		}
	}
	var b bytes.Buffer
	// No date: the same recipe makes the same file, so a run again shows
	// no diff.
	fmt.Fprintf(&b, "# Written by pullgate bootstrap from the recipe %s %s (%s, instance %s).\n# pullgate owns mode, [repo] and check_user: no other config tool may write them.\n",
		rr.src.Slug(), rr.src.Tag(), rr.src.File, ri.Name)
	if err := toml.NewEncoder(&b).Encode(t); err != nil {
		return nil, bad("%v", err)
	}
	if _, err := config.Parse(o.instanceConfig(name), name, b.Bytes()); err != nil {
		return nil, bad("%v", err)
	}
	return b.Bytes(), nil
}

// limitsOf reads the [limits] keys that a config sets, and the hash of the
// file. The config was loaded already, so its keys and types are checked.
func limitsOf(path string) (map[string]any, string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // root's own config folder
	if err != nil {
		return nil, "", err
	}
	var c struct {
		Limits map[string]any `toml:"limits"`
	}
	if err := toml.Unmarshal(b, &c); err != nil {
		return nil, "", config.TOMLError(err)
	}
	return c.Limits, owned.Hash(b), nil
}

// changedMeanwhile: path is not the file that this command read, so what it
// made from that one would undo the change.
func changedMeanwhile(path string) error {
	return fmt.Errorf("%s changed while this ran, so it is kept as it is now. Fix: look at the change, then run this again", path)
}

// recipeFiles writes NAME.toml and NAME.recipe, so both are of one version.
// The caller holds the lock of the updates.
func (o *Options) recipeFiles(name string, rr *recipeRun) error {
	ours := false
	if err := o.trackLocked(func(entries map[string]string) (err error) {
		ours, err = o.recipeConfig(name, rr, entries)
		return err
	}); err != nil || !ours {
		return err
	}
	return o.writeRecord(name, rr)
}

// keepSafety keeps on_failure = "pause" and the [limits] of the config
// that is there in t, the config from the template (DESIGN.md section 20
// step 3). It returns a line for each value that the owner may not expect.
func (l *local) keepSafety(t map[string]any, table func(string) (map[string]any, error)) ([]string, error) {
	var notes []string
	// The owner's app may not be safe to roll back: a rewrite never turns
	// a pause into a rollback. A pause of the template wins too, and no
	// on_failure at all is a pause.
	if v := t["on_failure"]; l.kept.OnFailure == config.OnFailurePause && v != nil && v != config.OnFailurePause {
		notes = append(notes, fmt.Sprintf("on_failure = \"pause\" is kept (the recipe has %#v).", v))
		t["on_failure"] = config.OnFailurePause
	}
	limits, err := table("limits")
	if err != nil {
		return nil, err
	}
	if len(limits) == 0 {
		defer func() {
			if len(limits) == 0 {
				delete(t, "limits") // table made it, and nothing came in
			}
		}()
	}
	if limits["allow_older"] == true && l.limits["allow_older"] != true {
		notes = append(notes, "[limits] allow_older = true is new: the recipe sets it. The instance can now go to an older commit. Remove it from the file if you do not want this.")
	}
	for _, k := range slices.Sorted(maps.Keys(l.limits)) {
		old := l.limits[k]
		v, set := limits[k]
		switch {
		case set && v == old:
		case k == "refuse_symlinks" && old == true:
			limits[k] = old
			if set {
				notes = append(notes, fmt.Sprintf("[limits] refuse_symlinks = true is kept (the recipe has %#v).", v))
			}
		case set:
			notes = append(notes, fmt.Sprintf("[limits] %s = %#v is lost: the recipe sets %#v. To use the old value, set it again in the file.", k, old, v))
		case k == "allow_older":
			// It makes the gate weaker, so a rewrite does not carry it on.
			if old == true {
				notes = append(notes, "[limits] allow_older = true is lost: a rewrite never keeps it. If you still need it, set it again in the file.")
			}
		default:
			limits[k] = old
		}
	}
	return notes, nil
}

// recipeConfig writes NAME.toml from the template. A config that is there
// already is kept, and the diff is shown; with --replace-config it is
// replaced, and a backup kept: but only when it is still the one that locals
// read, which the new config has its values from. It says whether NAME.toml is
// now the recipe's config. The caller holds the lock of the updates.
func (o *Options) recipeConfig(name string, rr *recipeRun, entries map[string]string) (bool, error) {
	// A new instance (pullgate add) never keeps a config that came up
	// while its setup ran.
	if err := o.checkNew(name); err != nil {
		return false, err
	}
	p := o.instanceConfig(name)
	b := rr.configs[name]
	if o.ReplaceSHA256 != "" {
		return true, o.replaceConfig(name, b, entries)
	}
	kept := o.local[name].kept
	old, err := os.ReadFile(p) //nolint:gosec // root's own config folder
	if errors.Is(err, os.ErrNotExist) && kept != nil {
		return false, changedMeanwhile(p)
	}
	if err == nil {
		if bytes.Equal(old, b) {
			o.say("Instance %s: %s is the same as the recipe's config.", name, p)
			return true, nil
		}
		o.say("Instance %s: %s exists. The recipe's config differs from it (- now, + recipe):\n%s", name, p, Diff(string(old), string(b)))
		if !o.ReplaceConfig {
			o.say("Instance %s: %s is kept, and no recipe record is written: the instance does not run the recipe's config. To write it, run bootstrap again with --replace-config.", name, p)
			// An old record would name a recipe that this config may not be.
			if err := os.Remove(recipe.RecordPath(o.EtcDir, name)); err == nil {
				o.say("Instance %s: removed the old %s.", name, recipe.RecordPath(o.EtcDir, name))
			} else if !errors.Is(err, os.ErrNotExist) {
				return false, err
			}
			return false, nil
		}
		if kept == nil || kept.SHA256 != owned.Hash(old) {
			return false, changedMeanwhile(p)
		}
		bak := p + ".bak-" + o.Now().Format("20060102-150405")
		if err := state.WriteFileAtomic(bak, old, 0o600); err != nil {
			return false, err
		}
		o.say("Instance %s: the old config is kept as %s.", name, bak)
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := state.WriteFileAtomic(p, b, 0o600); err != nil {
		return false, err
	}
	entries[filepath.Base(p)] = config.ModeAsk
	o.say("Instance %s: wrote %s from the recipe (mode = \"ask\").", name, p)
	for _, n := range rr.notes[name] {
		o.say("Instance %s: %s", name, n)
	}
	return true, nil
}

// runSetup runs the recipe's setup of an instance, as root, in the
// recipe folder, with only PATH, LC_ALL, PULLGATE_INSTANCE and
// PULLGATE_RECIPE_DIR.
func (o *Options) runSetup(ctx context.Context, name string, rr *recipeRun) error {
	ri := rr.picks[name]
	if len(ri.Setup) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, SetupTimeout)
	defer cancel()
	o.say("Instance %s: running the setup of the recipe: %s", name, strings.Join(ri.Setup, " "))
	cmd := exec.CommandContext(ctx, filepath.Join(rr.dir, ri.Setup[0]), ri.Setup[1:]...) //nolint:gosec // a checked program of the checked recipe
	cmd.Env = []string{"PATH=" + recipe.SearchPath, "LC_ALL=C", "PULLGATE_INSTANCE=" + name, "PULLGATE_RECIPE_DIR=" + rr.dir}
	cmd.Dir = rr.dir
	cmd.Stdout, cmd.Stderr = o.Out, o.Out
	if f := o.recipeLock[name]; f != nil {
		// When this program is killed, the setup may go on. Then it still
		// has the recipe lock, and no other setup starts next to it.
		cmd.ExtraFiles = []*os.File{f}
	}
	// A child it leaves behind is killed with it at the timeout.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("instance %s: the setup of the recipe failed: %w. No config was written and no unit was enabled: the instance is off, or runs on with the config it had. Fix: read its output above, fix the cause, then run pullgate bootstrap again", name, err)
	}
	return nil
}

// writeRecord writes NAME.recipe: what pullgate status shows.
func (o *Options) writeRecord(name string, rr *recipeRun) error {
	r := recipe.InstanceRecord{
		URL: rr.src.URL, Repo: rr.src.Slug(), Version: rr.src.Version, File: rr.src.File, SHA256: rr.res.SHA256,
		Dir: rr.dir, Instance: rr.picks[name].Name, Bundle: o.Fetcher.Bundle, SignerWorkflow: cmp.Or(rr.workflow, o.Fetcher.Workflow),
		Host: o.host(), Installed: o.Now().UTC().Format(time.RFC3339), ManagedBy: o.ManagedBy,
	}
	if rr.src.URL == "" {
		r.Source, r.Base = rr.src.SourceID(), rr.src.Base
	}
	return state.WriteFileAtomic(recipe.RecordPath(o.EtcDir, name), r.Encode(), 0o644)
}

// MaxDiffLines caps the diff: configs are short.
const MaxDiffLines = 2000

// Diff is a line diff of a and b: "- " a line of a only, "+ " of b only,
// "  " of both.
func Diff(a, b string) string {
	x, y := strings.Split(strings.TrimSuffix(a, "\n"), "\n"), strings.Split(strings.TrimSuffix(b, "\n"), "\n")
	if len(x) > MaxDiffLines || len(y) > MaxDiffLines {
		return "    (too long to show)"
	}
	// lcs[i][j] is the longest common part of x[i:] and y[j:].
	lcs := make([][]int, len(x)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(y)+1)
	}
	for i := len(x) - 1; i >= 0; i-- {
		for j := len(y) - 1; j >= 0; j-- {
			if x[i] == y[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	var out []string
	i, j := 0, 0
	for i < len(x) || j < len(y) {
		switch {
		case i < len(x) && j < len(y) && x[i] == y[j]:
			out = append(out, "    "+x[i])
			i++
			j++
		case i < len(x) && (j == len(y) || lcs[i+1][j] >= lcs[i][j+1]):
			out = append(out, "  - "+x[i])
			i++
		default:
			out = append(out, "  + "+y[j])
			j++
		}
	}
	return strings.Join(out, "\n")
}

// Preview is what Preflight found: the recipe, checked and unpacked, and
// the instance of its manifest that the new instance uses.
type Preview struct {
	Source   recipe.Source
	SHA256   string
	Dir      string // the version folder of the recipe
	Instance string // the instance of the recipe's manifest
	Workflow string // the signer workflow that the verifier checked
	Config   []byte // NAME.toml as it would be written
}

// Preflight runs the checks of Run for one instance from a recipe that
// write nothing on the host but the recipe folder (and the lock file of
// the updates): the options, the versions of git and systemd, the
// baseline of listener.toml, and the recipe fetch (the URL, the gh,
// SHA256SUMS, the pinned SHA-256 and the verifier), with the config made
// from the template and checked (DESIGN.md section 20, steps 1 to 3).
// Nothing of the recipe runs. pullgate add runs it before its question
// (DESIGN.md section 34).
func Preflight(ctx context.Context, o *Options) (*Preview, error) {
	if o.Recipe == "" || len(o.Instances) != 1 {
		return nil, errors.New("preflight needs one instance and a recipe. This is a bug in pullgate")
	}
	name := o.Instances[0].Name
	if err := o.checkNew(name); err != nil {
		return nil, err
	}
	if err := o.check(); err != nil {
		return nil, err
	}
	if err := o.checkHost(ctx); err != nil {
		return nil, err
	}
	if err := o.checkBaseline(ctx); err != nil {
		return nil, err
	}
	rr, err := o.fetchRecipe(ctx)
	if err != nil {
		return nil, err
	}
	// Again: the config above was made from the NAME.toml of now.
	if err := o.checkNew(name); err != nil {
		return nil, err
	}
	ri := rr.picks[name]
	if ri == nil {
		return nil, fmt.Errorf("the recipe has no instance for %s. Fix: set recipe_instance", name)
	}
	wf := o.Fetcher.Workflow
	if wf == "" {
		wf = recipe.DefaultWorkflow
	}
	return &Preview{Source: rr.src, SHA256: rr.res.SHA256, Dir: rr.res.Dir, Instance: ri.Name, Workflow: wf, Config: rr.configs[name]}, nil
}
