// Package manager is "pullgate instances check|summary|apply|health":
// the commands of a manager instance, which adds instances from its
// folder of the host repo (DESIGN.md section 23). check and summary run
// as the check user on the trees; apply and health run as root and trust
// nothing that check said: they make the view of the host again from
// root's own files and decide again.
package manager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"

	"github.com/code6x/pullgate/internal/bootstrap"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/instances"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/source"
)

// Exit codes of the commands.
const (
	ExitOK      = 0
	ExitFailed  = 1
	ExitNothing = 3 // check: no entry changed, nothing to ask (DESIGN.md section 7 step 7)
)

// Cmd runs one command. cmd/pullgate fills it; tests give fakes.
type Cmd struct {
	EtcDir             string
	StateDir, SpoolDir string // the state and the spool folders of pullgate
	UID                uint32 // root (the test user in tests)
	Getenv             func(string) string
	Out                io.Writer
	// Bootstrap is the host's bootstrap, with Setup: apply runs it with
	// bootstrap.ForManager.
	Bootstrap *bootstrap.Options
	// Run runs a bootstrap; nil is bootstrap.Run.
	Run func(ctx context.Context, o *bootstrap.Options) error
	// Systemctl runs systemctl with args (health).
	Systemctl func(ctx context.Context, args ...string) (string, error)
	// SourceFor gives the caller of a release source of the catalog, after
	// its checks (DESIGN.md section 31), for a recipe whose allow entry
	// names a source other than source-github. nil: only source-github.
	SourceFor func(id string) (source.Caller, error)
}

func (c *Cmd) say(format string, a ...any) { _, _ = fmt.Fprintf(c.Out, format+"\n", a...) }

func (c *Cmd) fail(err error) int {
	c.say("pullgate instances: %v", err)
	return ExitFailed
}

// trees reads instances.toml of PULLGATE_TREE and PULLGATE_OLD_TREE.
func (c *Cmd) trees() (old, cur *instances.File, err error) {
	if c.Getenv("PULLGATE_TREE") == "" {
		return nil, nil, errors.New("PULLGATE_TREE is not set: pullgate instances runs only as a command of a manager instance (pullgate run and pullgate apply set it)")
	}
	if cur, err = instances.ReadTree(c.Getenv("PULLGATE_TREE"), true); err != nil {
		return nil, nil, err
	}
	// An applied commit without the file (the folder was new) counts as
	// no entries.
	if old, err = instances.ReadTree(c.Getenv("PULLGATE_OLD_TREE"), false); err != nil {
		return nil, nil, fmt.Errorf("the applied commit: %w", err)
	}
	return old, cur, nil
}

// sandboxed decides as the check user, with the view that root wrote.
func (c *Cmd) sandboxed() (*instances.Plan, error) {
	v, err := instances.ReadView(c.Getenv("PULLGATE_INSTANCES_FILE"))
	if err != nil {
		return nil, err
	}
	if name := c.Getenv("PULLGATE_INSTANCE"); name != v.Manager {
		return nil, fmt.Errorf("the view of the host is for the manager %q, not for %q", v.Manager, name)
	}
	old, cur, err := c.trees()
	if err != nil {
		return nil, err
	}
	return instances.Decide(old, cur, v)
}

// Check is "pullgate instances check": exit 0 asks, 3 is nothing to
// ask, any other refuses the commit with the reason on the last line.
func (c *Cmd) Check() int {
	p, err := c.sandboxed()
	if err != nil {
		return c.fail(err)
	}
	if p.Empty() {
		c.say("No entry of %s changed: nothing to add.", instances.FileName)
		return ExitNothing
	}
	c.describe(p)
	return ExitOK
}

// Summary is "pullgate instances summary": the add as a WARN: line, so
// the question shows it at the top.
func (c *Cmd) Summary() int {
	p, err := c.sandboxed()
	if err != nil {
		return c.fail(err)
	}
	c.describe(p)
	return ExitOK
}

func (c *Cmd) describe(p *instances.Plan) {
	if p.Add != nil {
		c.say("WARN: %s", p.Warning())
		c.say("Recipe file: %s", p.Source.File)
		c.say("Release source: %s (%s)", p.Source.SourceID(), p.Source.Base)
		c.say("SHA-256 (pinned): %s", p.Add.SHA256)
		if p.Add.RecipeInstance != "" {
			c.say("Instance of the recipe: %s", p.Add.RecipeInstance)
		}
		c.say("Signer: https://github.com/%s/%s@refs/heads/main", p.Source.Slug(), p.Allow.SignerWorkflow)
		c.say("Folder of its data in the host repo: %s/", p.Add.Name)
	}
	for _, n := range p.Removed {
		c.say("The entry %s was removed; its instance is not on this host. Nothing to do.", n)
	}
}

// manager loads root's config of the manager, and refuses what may not
// add: an instance that is no manager, auto mode, on_failure rollback.
func (c *Cmd) manager() (*config.Instance, error) {
	name := c.Getenv("PULLGATE_INSTANCE")
	cfg, err := config.Load(c.EtcDir, name, c.UID)
	if err != nil {
		return nil, err
	}
	if err := instances.Refuse(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// decideAsRoot makes the view from root's own files and decides again.
func (c *Cmd) decideAsRoot(cfg *config.Instance) (*instances.Plan, error) {
	v, err := instances.HostView(instances.Host{Etc: c.EtcDir, State: c.StateDir, Spool: c.SpoolDir}, cfg, c.UID)
	if err != nil {
		return nil, err
	}
	old, cur, err := c.trees()
	if err != nil {
		return nil, err
	}
	return instances.Decide(old, cur, v)
}

// Apply is "pullgate instances apply", as root: every check again, then
// bootstrap --add --recipe of the one new entry.
func (c *Cmd) Apply(ctx context.Context) int {
	cfg, err := c.manager()
	if err != nil {
		c.report("Nothing was added: " + firstLine(err.Error()))
		return c.fail(err)
	}
	p, err := c.decideAsRoot(cfg)
	if err != nil {
		c.report("Nothing was added: " + firstLine(err.Error()))
		return c.fail(err)
	}
	if p.Add == nil {
		c.describe(p)
		c.report("No instance to add.")
		return ExitOK
	}
	c.say("Adding the instance %s from %s %s (%s).", p.Add.Name, p.Source.Slug(), p.Source.Tag(), p.Source.File)
	o := bootstrap.ForManager(c.Bootstrap, cfg, bootstrap.Managed{
		Name: p.Add.Name, Recipe: p.Add.Recipe, SHA256: p.Add.SHA256,
		RecipeInstance: p.Add.RecipeInstance, SignerWorkflow: p.Allow.SignerWorkflow, Source: p.Source,
	})
	if id := p.Source.SourceID(); id != source.GitHub {
		var sc source.Caller
		err := fmt.Errorf("the release source %s of %s is not available here. Fix: add it to /etc/pullgate/plugins.toml, or remove source from its allow entry", id, p.Source.Slug())
		if c.SourceFor != nil {
			if sc, err = c.SourceFor(id); err != nil {
				reason, _, _ := strings.Cut(firstLine(err.Error()), " Fix: ")
				err = fmt.Errorf("the release source %s of the allow entry of %s cannot be used (%s). Fix: correct source in [instances] allow of the manager's config, or its entry in /etc/pullgate/plugins.toml", id, p.Source.Slug(), strings.TrimSuffix(reason, "."))
			}
		}
		if err != nil {
			c.report("Nothing was added: " + firstLine(err.Error()))
			return c.fail(err)
		}
		o.Fetcher.Source = sc
	}
	o.Out, o.Err = c.Out, c.Out
	run := c.Run
	if run == nil {
		run = bootstrap.Run
	}
	if err := run(ctx, o); err != nil {
		c.report("The add of " + p.Add.Name + " failed: " + firstLine(err.Error()))
		return c.fail(fmt.Errorf("the add of %s failed: %w", p.Add.Name, err))
	}
	c.report(fmt.Sprintf("Added the instance %s: %s %s. Its first question comes after its first run.", p.Add.Name, p.Source.Slug(), p.Source.Tag()))
	return ExitOK
}

// Health is "pullgate instances health", as root: only the instance that
// this commit added: its config is valid, its record names this
// manager, and its units are enabled and active. No network.
func (c *Cmd) Health(ctx context.Context) int {
	cfg, err := c.manager()
	if err != nil {
		return c.fail(err)
	}
	p, err := c.decideAsRoot(cfg)
	if err != nil {
		return c.fail(err)
	}
	if p.Add == nil {
		return ExitOK
	}
	n := p.Add.Name
	if _, err := config.Load(c.EtcDir, n, c.UID); err != nil {
		return c.fail(fmt.Errorf("health: the added instance %s: %w", n, err))
	}
	r, err := recipe.ReadInstanceRecord(recipe.RecordPath(c.EtcDir, n))
	if err != nil {
		return c.fail(fmt.Errorf("health: the record of %s: %w", n, err))
	}
	if r.ManagedBy != cfg.Name {
		return c.fail(fmt.Errorf("health: the record of %s names the manager %q, not %q. Fix: see the output of the add above", n, r.ManagedBy, cfg.Name))
	}
	for _, u := range []string{"pullgate-run@" + n + ".timer", "pullgate-apply@" + n + ".path"} {
		for _, q := range []string{"is-enabled", "is-active"} {
			out, err := c.Systemctl(ctx, q, u)
			if err != nil {
				return c.fail(fmt.Errorf("health: systemctl %s %s: %s %w. Fix: see journalctl -u %s", q, u, strings.TrimSpace(out), err, u))
			}
		}
	}
	c.say("The instance %s is set up: its config is valid and its units run.", n)
	return ExitOK
}

// report adds a line to PULLGATE_REPORT_FILE, for the applied or failed
// message. A missing file is no error.
func (c *Cmd) report(line string) {
	p := c.Getenv("PULLGATE_REPORT_FILE")
	if p == "" {
		return
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0) //nolint:gosec // root's own report file of this apply
	if err != nil {
		return
	}
	_, _ = fmt.Fprintln(f, line)
	_ = f.Close()
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}
