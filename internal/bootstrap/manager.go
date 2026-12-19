package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/recipe"
)

// ManagerApplyTimeout is the apply_timeout of a manager: a recipe's
// setup alone may take 30 minutes (SetupTimeout).
const ManagerApplyTimeout = "60m"

// DefaultBin is the installed pullgate.
const DefaultBin = "/usr/local/bin/pullgate"

// checkManager checks --manager and the flags that go with it.
func (o *Options) checkManager() error {
	if !o.Manager {
		if len(o.Allow) > 0 || o.AllowTestServer {
			return errors.New("--allow and --allow-test-server go with --manager. Fix: give --manager, or leave them out")
		}
		return nil
	}
	switch {
	case o.Recipe != "":
		return errors.New("--manager takes no --recipe: a manager runs pullgate's own commands. Fix: leave --recipe out")
	case len(o.Instances) != 1:
		return errors.New("--manager sets up one manager instance. Fix: give exactly one --instance NAME --repo URL (the host repo)")
	}
	in := &o.Instances[0]
	if in.Apply != "" {
		return fmt.Errorf("--instance %s --apply: a manager's commands are pullgate instances check, summary, apply and health. Fix: leave --apply out", in.Name)
	}
	if in.Dir == "" {
		// The folder with instances.toml; the other folders are the
		// folders of the instances it adds.
		in.Dir = in.Name
	}
	for _, a := range o.Allow {
		if !config.ValidSlug(a) {
			return fmt.Errorf("--allow %q is not OWNER/REPO. Fix: give the GitHub project of the recipes, like example-org/example-recipe", a)
		}
	}
	// One manager per host: two could both decide that a name is free.
	if other := o.otherManager(in.Name); other != "" {
		return fmt.Errorf("--manager: %s is a manager already, and a host has one manager. Nothing was written. Fix: add instances with %s, or move %s away first", other, other, other)
	}
	// A kept config must be a manager: checked before anything is asked
	// or written.
	if _, err := os.Lstat(o.instanceConfig(in.Name)); err == nil {
		c, err := config.Load(o.EtcDir, in.Name, uint32(os.Geteuid())) //nolint:gosec // a uid fits in uint32
		if err != nil {
			return fmt.Errorf("--manager: %w. Fix: correct it, or move it away so bootstrap writes a new one", err)
		}
		if c.Instances == nil {
			return fmt.Errorf("--manager: %s exists and is no manager (it has no [instances] block). Nothing was written. Fix: give the manager another --instance name, or move %s away", c.Path, c.Path)
		}
	}
	return nil
}

// checkManagerGH checks the gh of the manager before anything is written:
// every add needs it (DESIGN.md section 19 step 2).
func (o *Options) checkManagerGH(ctx context.Context) error {
	if !o.Manager {
		return nil
	}
	if err := o.Fetcher.CheckGH(ctx); err != nil {
		return fmt.Errorf("--manager: the manager checks each recipe with gh: %w. Nothing was written", err)
	}
	return nil
}

func (o *Options) bin() string {
	if o.PullgateBin != "" {
		return o.PullgateBin
	}
	return DefaultBin
}

// managerArgv is the argv of "pullgate instances SUB", with the folders
// of this bootstrap when they are not the defaults (tests).
func (o *Options) managerArgv(sub string) []string {
	argv := []string{o.bin()}
	if o.EtcDir != "/etc/pullgate" {
		argv = append(argv, "--config-dir", o.EtcDir)
	}
	if s := o.Setup; s != nil {
		if s.StateDir != "/var/lib/pullgate" {
			argv = append(argv, "--state-dir", s.StateDir)
		}
		if s.SpoolDir != "/var/spool/pullgate" {
			argv = append(argv, "--spool-dir", s.SpoolDir)
		}
	}
	return append(argv, "instances", sub)
}

type managerFile struct {
	Mode      string `toml:"mode"`
	OnFailure string `toml:"on_failure"`
	Repo      struct {
		URL        string `toml:"url"`
		Branch     string `toml:"branch"`
		DeployKey  string `toml:"deploy_key,omitempty"`
		KnownHosts string `toml:"known_hosts,omitempty"`
		Dir        string `toml:"dir"`
	} `toml:"repo"`
	Commands struct {
		Check        []string `toml:"check"`
		Summary      []string `toml:"summary"`
		Apply        []string `toml:"apply"`
		Health       []string `toml:"health"`
		CheckUser    string   `toml:"check_user"`
		ApplyTimeout string   `toml:"apply_timeout"`
	} `toml:"commands"`
	Instances config.Instances `toml:"instances"`
}

const managerHeader = `# Written by pullgate bootstrap --manager on %s. pullgate owns this file:
# no other config tool may write it (DESIGN.md sections 17 and 23).
# This instance adds instances from %s/instances.toml of the host repo,
# by a commit and a tap on Apply. It must stay in ask mode with
# on_failure = "pause". [instances] allow lists the projects whose signed
# recipes it may add; only root changes it, here.
`

// managerConfig writes the config of a manager instance (DESIGN.md
// section 23): ask mode, on_failure = "pause", pullgate's own commands,
// the longer apply_timeout and the allow list.
func (o *Options) managerConfig(ctx context.Context, in Instance, key, kh string) error {
	p := o.instanceConfig(in.Name)
	if _, err := os.Lstat(p); err == nil {
		o.say("Instance %s: %s exists; it is kept.", in.Name, p)
		return nil
	}
	var f managerFile
	f.Mode, f.OnFailure = config.ModeAsk, config.OnFailurePause
	f.Repo.URL, f.Repo.Branch, f.Repo.DeployKey, f.Repo.KnownHosts, f.Repo.Dir = in.URL, in.Branch, key, kh, in.Dir
	f.Commands.Check, f.Commands.Summary = o.managerArgv("check"), o.managerArgv("summary")
	f.Commands.Apply, f.Commands.Health = o.managerArgv("apply"), o.managerArgv("health")
	f.Commands.CheckUser, f.Commands.ApplyTimeout = "pullgate-check-"+in.Name, ManagerApplyTimeout
	f.Instances.GH, f.Instances.TestServer = o.Fetcher.GH, o.AllowTestServer
	f.Instances.Allow = []config.Allow{}
	for _, a := range o.Allow {
		f.Instances.Allow = append(f.Instances.Allow, config.Allow{Repo: a, SignerWorkflow: config.DefaultSignerWorkflow})
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, managerHeader, o.Now().Format("2006-01-02"), in.Dir)
	if err := toml.NewEncoder(&b).Encode(f); err != nil {
		return err
	}
	if _, err := config.Parse(p, in.Name, b.Bytes()); err != nil {
		return fmt.Errorf("the manager config: %w", err)
	}
	if err := o.writeInstanceMode(ctx, p, b.Bytes()); err != nil {
		return err
	}
	o.say("Instance %s: wrote the manager config %s. It adds instances from %s/instances.toml of the host repo, after a tap on Apply.", in.Name, p, in.Dir)
	if len(o.Allow) == 0 {
		o.say("Note: no project is allowed yet, so the manager adds nothing. Add one under [instances] allow in %s (or run bootstrap again with --allow OWNER/REPO after you move it away).", p)
	}
	return nil
}

// Managed is one add by a manager instance: an entry of instances.toml
// that root checked again (DESIGN.md section 23).
type Managed struct {
	Name, Recipe, SHA256, RecipeInstance, SignerWorkflow string
	// Source is the recipe, with the release source of root's allow
	// list; Recipe is its URL, or "" when the source names it.
	Source recipe.Source
}

// ForManager makes base (the options of the host, with Setup) the
// bootstrap --add --recipe of one instance that the manager mgr adds:
// the host repo of the manager, its folder NAME, the manager's deploy
// key and host keys, the gh of the manager, the signer workflow of
// root's allow list and the pinned SHA-256.
func ForManager(base *Options, mgr *config.Instance, m Managed) *Options {
	o := *base
	f := *base.Fetcher
	o.Fetcher = &f
	o.Add, o.Recipe, o.ManagedBy = true, m.Recipe, mgr.Name
	if m.Source.Repo != "" {
		src := m.Source
		o.RecipeSource = &src
		if o.Recipe == "" {
			o.Recipe = src.SourceID() + " " + src.Base + " " + src.Slug() + " " + src.Tag() + " " + src.File
		}
	}
	o.Manager, o.Allow, o.AllowTestServer, o.ReplaceConfig = false, nil, false, false
	f.GH, f.Workflow, f.WantSHA256, f.Bundle = mgr.Instances.GH, m.SignerWorkflow, m.SHA256, ""
	in := Instance{Name: m.Name, URL: mgr.Repo.URL, Branch: mgr.Repo.Branch, branchSet: true, From: m.RecipeInstance, Dir: m.Name}
	if local, _ := gitx.LocalPath(mgr.Repo.URL); local == "" {
		in.DeployKey, in.KnownHosts = mgr.Repo.DeployKey, mgr.Repo.KnownHosts
	}
	o.Instances = []Instance{in}
	return &o
}

// otherManager is the config of another manager instance in the config
// folder, or "".
func (o *Options) otherManager(name string) string {
	ents, err := os.ReadDir(o.EtcDir)
	if err != nil {
		return ""
	}
	for _, e := range ents {
		n, ok := strings.CutSuffix(e.Name(), ".toml")
		if !ok || n == name || config.ReservedName(n) || !config.ValidName(n) {
			continue
		}
		c, err := config.Load(o.EtcDir, n, uint32(os.Geteuid())) //nolint:gosec // a uid fits in uint32
		if err == nil && c.Instances != nil {
			return c.Path
		}
		if err != nil {
			// A config that does not load now may still be a manager:
			// look for the table itself (fail closed).
			var t map[string]any
			if _, derr := toml.DecodeFile(filepath.Join(o.EtcDir, e.Name()), &t); derr != nil || t["instances"] != nil {
				return filepath.Join(o.EtcDir, e.Name())
			}
		}
	}
	return ""
}

// RequestInstance is the instance of an add request of pullgate add
// (DESIGN.md section 34): its own repo, branch and folder, and a shared
// deploy key or NAME.key. The branch counts as given.
func RequestInstance(name, url, branch, from, dir, deployKey, knownHosts string) Instance {
	return Instance{Name: name, URL: url, Branch: branch, branchSet: true, From: from, Dir: dir, DeployKey: deployKey, KnownHosts: knownHosts}
}
