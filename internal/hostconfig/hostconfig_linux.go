package hostconfig

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/hostfolder"
	"github.com/code6x/pullgate/internal/owned"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/state"
)

// Exit codes of the commands.
const (
	ExitOK      = 0
	ExitFailed  = 1
	ExitNothing = 3 // check: the host is as the commit says (DESIGN.md section 7 step 7)
)

// Cmd runs one command. cmd/pullgate fills it; tests give fakes.
type Cmd struct {
	Host      Host
	Getenv    func(string) string
	Out       io.Writer
	Systemctl Systemctl
	// Self is the program that runs now (/proc/self/exe). apply writes
	// nothing when it is not the program of the config instance any more: an
	// update replaced it.
	Self os.FileInfo
	// Doctor runs pullgate doctor on the whole host, and returns the
	// number of problems. baseline is what doctor compares the files with;
	// nil is the saved one.
	Doctor func(ctx context.Context, baseline map[string]string, out io.Writer) int
	// LockWait and InstanceWait are how long apply waits for the lock of
	// the updates and of the instances; 0 is the default.
	LockWait, InstanceWait time.Duration
	// Step is called before each step of the apply; tests stop it there.
	Step func(name string)
}

// DefaultInstanceWait is how long apply waits for the lock of an instance.
// It is more than the default check_timeout.
const DefaultInstanceWait = 6 * time.Minute

func (c *Cmd) say(format string, a ...any) { _, _ = fmt.Fprintf(c.Out, format+"\n", a...) }

func (c *Cmd) fail(errs ...error) int {
	for _, err := range errs {
		c.say("pullgate host-config: %v", err)
	}
	return ExitFailed
}

// refuse is fail with a line in the report, for an apply that wrote nothing.
func (c *Cmd) refuse(errs ...error) int {
	c.report("Nothing was changed: " + brief(errs[0].Error()))
	return c.fail(errs...)
}

// errf is an error with its fix on a line of its own: a message cuts the
// middle of a long line, and the end of a fix alone can mislead. format is
// text of pullgate. A value may come from the commit, so it starts no line and
// cannot look like a fix.
func errf(format string, a ...any) error {
	if false {
		_ = fmt.Errorf(format, a...) // so go vet checks the values of each caller
	}
	for i, v := range a {
		if s, ok := v.(string); ok {
			a[i] = oneLine(s)
		}
	}
	return fmt.Errorf(strings.Replace(format, " Fix: ", "\nFix: ", 1), a...)
}

func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// ofCommit are errors about the files of the commit, each on one line.
func ofCommit(errs ...error) []error {
	for i, err := range errs {
		errs[i] = errors.New(oneLine(err.Error()))
	}
	return errs
}

func (c *Cmd) step(name string) {
	if c.Step != nil {
		c.Step(name)
	}
}

// tree reads the folder of the commit.
func (c *Cmd) tree() (map[string][]byte, error) {
	t := c.Getenv("PULLGATE_TREE")
	if t == "" {
		return nil, errors.New("PULLGATE_TREE is not set: pullgate host-config runs only as a command of the config instance (pullgate run and pullgate apply set it)")
	}
	return hostfolder.ReadDir(t)
}

// sandboxed decides as the check user, with the view that root wrote.
func (c *Cmd) sandboxed() (*Plan, []error) {
	v, err := ReadView(c.Getenv("PULLGATE_CONFIG_FILE"))
	if err != nil {
		return nil, []error{err}
	}
	if n := c.Getenv("PULLGATE_INSTANCE"); n != v.Instance {
		return nil, []error{fmt.Errorf("the view of the host is for %q, not for %q", v.Instance, n)}
	}
	files, err := c.tree()
	if err != nil {
		return nil, ofCommit(err)
	}
	return Decide(v, files, c.Getenv("PULLGATE_SHA"))
}

// Check is "pullgate host-config check": exit 0 asks, 3 is nothing to ask,
// any other refuses the commit with the reasons.
func (c *Cmd) Check() int {
	p, errs := c.sandboxed()
	if len(errs) > 0 {
		return c.fail(errs...)
	}
	if p.Empty() {
		c.say("The host has this config already.")
		return ExitNothing
	}
	c.say("%d change(s).", len(p.Changes))
	return ExitOK
}

// Summary is "pullgate host-config summary": each change as a WARN: line,
// so the question shows it at the top.
func (c *Cmd) Summary() int {
	p, errs := c.sandboxed()
	if len(errs) > 0 {
		return c.fail(errs...)
	}
	for _, l := range p.Lines {
		c.say("WARN: %s", l)
	}
	return ExitOK
}

// asRoot loads the config instance and decides again from root's own files.
// The caller holds the lock of the updates.
func (c *Cmd) asRoot() (*View, *Plan, []error) {
	cfg, err := config.Load(c.Host.Etc, c.Getenv("PULLGATE_INSTANCE"), c.Host.UID)
	if err != nil {
		return nil, nil, []error{err}
	}
	// As bootstrap: the old version may know other keys and rules than the
	// pullgate that reads the config from now on.
	program := cfg.Commands.Apply[0]
	if fi, err := os.Stat(program); err != nil || c.Self == nil || !os.SameFile(fi, c.Self) {
		return nil, nil, []error{errf("%s is not the pullgate that runs now: an update replaced it while this waited, and the old version changes no config. Fix: run pullgate status %s --ask-again, and tap Apply on the new question. If it comes again: [commands] of %s.toml must name pullgate itself, not a script", program, cfg.Name, cfg.Name)}
	}
	v, err := HostView(c.Host, cfg)
	if err != nil {
		return nil, nil, []error{err}
	}
	files, err := c.tree()
	if err != nil {
		return nil, nil, ofCommit(err)
	}
	p, errs := Decide(v, files, c.Getenv("PULLGATE_SHA"))
	return v, p, errs
}

// approved is asRoot for a change: it must be what the question showed.
func (c *Cmd) approved() (*View, *Plan, []error) {
	v, p, errs := c.asRoot()
	if len(errs) == 0 && Token(v.Hash(), p.Lines) != c.Getenv("PULLGATE_CONFIG_SHA256") {
		errs = []error{errf("the config of the host, or what this commit changes in it, is not what the question showed. Nothing was changed. Fix: push a new commit; its question shows the host as it is now")}
	}
	return v, p, errs
}

// Apply is "pullgate host-config apply", as root, under the lock of the
// updates from the first look to the end. A change that is good leaves its
// journal for Health: until then the old files can still come back.
func (c *Cmd) Apply(ctx context.Context) int {
	f, err := lockUpdates(ctx, c.Host, cmpWait(c.LockWait, DefaultLockWait), c.again())
	if err != nil {
		return c.refuse(err)
	}
	defer func() { _ = f.Close() }()
	if n, err := state.ConfigJournal(c.Host.State); err != nil || n != "" {
		return c.refuse(errf("a change before this one was cut off, and its old files are not back yet. Fix: run systemctl start pullgate-run@NAME.service of any instance, which puts them back; then push a new commit"))
	}
	v, p, errs := c.approved()
	if len(errs) > 0 {
		return c.refuse(errs...)
	}
	if p.Empty() {
		c.say("The host has this config already.")
		return ExitOK
	}
	if err := c.change(ctx, v, p); err != nil {
		switch {
		case errors.Is(err, errNotWhole):
			c.report("⚠ The old config is NOT whole, look at the host: " + brief(err.Error()))
		case errors.Is(err, errUnits):
			c.report("The old config is in place, but a unit does not run, look at the host: " + brief(err.Error()))
		default:
			c.report("The old config is in place: " + brief(err.Error()))
		}
		return c.fail(err)
	}
	c.report(fmt.Sprintf("Wrote %s. pullgate doctor found no new problem.", strings.Join(sortedKeys(p.Write), ", ")))
	return ExitOK
}

// errNotWhole: the restore did not end.
var errNotWhole = errors.New("the old config could not be put back")

// change writes the plan. After an error the old files are back, or the
// error says that they are not.
func (c *Cmd) change(ctx context.Context, v *View, p *Plan) error {
	h := c.Host
	// A shared file says who may approve and what runs, for every instance.
	_, listener := p.Write[hostfolder.ListenerFile]
	_, catalog := p.Write[plugin.File]
	var names []string
	for _, n := range p.Old.Listener.Instances {
		_, conf := p.Write[n+".toml"]
		_, hosts := p.Write[n+hostfolder.KnownHostsSuffix]
		if n != v.Instance && (listener || catalog || conf || hosts) {
			names = append(names, n)
		}
	}
	for _, n := range names {
		l, err := c.holdInstance(ctx, n)
		if err != nil {
			return fmt.Errorf("the instance %s: %w. Nothing was changed", n, err)
		}
		defer func() { _ = l.Close() }()
	}
	old, err := owned.Load(h.State, h.UID)
	if err != nil {
		return err
	}
	baseline, err := newBaseline(old, p)
	if err != nil {
		return err
	}
	// Doctor may know a problem that has nothing to do with this commit.
	c.step("doctor before")
	known := c.problems(ctx, nil)
	if err := ctx.Err(); err != nil {
		return err
	}
	// Root may have changed a file while this waited for a lock or for doctor.
	// Then the commit would undo what no question showed.
	v, p, errs := c.approved()
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	for _, n := range names {
		// Their questions show what the old config checked and will run.
		if err := dropQuestions(state.Dir{Path: filepath.Join(h.State, n)}); err != nil {
			return fmt.Errorf("the open questions of %s: %w. Nothing was changed", n, err)
		}
	}
	var units []string
	if listener || catalog {
		units = append(units, "pullgate-listen.service")
		for _, ch := range p.Old.Listener.Channels[1:] {
			units = append(units, "pullgate-channel@"+ch.Name+".service")
		}
	}
	units = activeUnits(ctx, c.Systemctl, units, c.say)
	if err := ctx.Err(); err != nil {
		// Its answers are not clear then: a restore would start a unit that
		// root stopped.
		return err
	}
	c.step("journal")
	j, err := h.writeJournal(v, p.Write, old, units)
	if err == nil {
		err = c.write(ctx, j, p, known, baseline, units)
	}
	if err == nil {
		return nil
	}
	c.say("pullgate host-config: %v. Putting the old config back.", err)
	rerr := restoreLocked(context.WithoutCancel(ctx), h, c.Systemctl, c.say)
	if errors.Is(rerr, errUnits) {
		// First the unit that is down now: the report is cut.
		return fmt.Errorf("%w; the old files came back because of: %w", rerr, err)
	}
	if rerr != nil {
		return fmt.Errorf("%w: %w. The next run tries again. It was put back because of: %w", errNotWhole, rerr, err)
	}
	return err
}

// write is change after the journal: the files, the units, doctor.
func (c *Cmd) write(ctx context.Context, j *journal, p *Plan, known []string, baseline map[string]string, units []string) error {
	h := c.Host
	for _, x := range j.Files {
		c.step("write " + x.Name)
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := h.put(x.Name, content{x.Old, x.Had}, content{p.Write[x.Name], p.Write[x.Name] != nil}, x.Mode, x.GID); err != nil {
			return err
		}
	}
	c.step("restart")
	if err := restart(ctx, c.Systemctl, units); err != nil {
		return err
	}
	c.step("doctor")
	var fresh []string
	for _, l := range c.problems(ctx, baseline) {
		if !slices.Contains(known, l) {
			fresh = append(fresh, l)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(fresh) > 0 {
		return fmt.Errorf("pullgate doctor finds %d new problem(s) with the new config: %s", len(fresh), strings.Join(fresh, "; "))
	}
	// What health looks at, while the old files can still come back.
	_, now, errs := c.asRoot()
	if len(errs) > 0 {
		return fmt.Errorf("the new config cannot be read back: %w", errors.Join(errs...))
	}
	if !now.Empty() {
		return fmt.Errorf("%d setting(s) of the host differ from the commit after the write", len(now.Changes))
	}
	c.step("baseline")
	if err := owned.Save(h.State, baseline); err != nil {
		return err
	}
	c.step("done")
	return nil // the journal stays until Health
}

// problems runs doctor and returns the lines of its problems. A doctor
// that counts problems and prints none gives one line.
func (c *Cmd) problems(ctx context.Context, baseline map[string]string) []string {
	var b bytes.Buffer
	n := c.Doctor(ctx, baseline, io.MultiWriter(&b, c.Out))
	var out []string
	for _, l := range strings.Split(b.String(), "\n") {
		if t, ok := strings.CutPrefix(l, "PROBLEM  "); ok {
			out = append(out, t)
		}
	}
	if n != len(out) {
		// Not the same as before, so it is never taken for a known one.
		out = append(out, fmt.Sprintf("doctor counts %d problem(s) and names %d (%v)", n, len(out), baseline != nil))
	}
	return out
}

// newBaseline is the baseline of doctor after the change.
func newBaseline(old map[string]string, p *Plan) (map[string]string, error) {
	next := maps.Clone(old)
	for n, b := range p.Write {
		name, isConfig := strings.CutSuffix(n, ".toml")
		switch {
		case n == hostfolder.ListenerFile:
			h, err := owned.ListenerHash(b)
			if err != nil {
				return nil, err
			}
			next[n] = h
		case n == plugin.File: // not in the baseline
		case b == nil:
			delete(next, n)
		case isConfig:
			next[n] = find(p.New, name).Config.Mode
		default:
			next[n] = owned.Hash(b)
		}
	}
	return next, nil
}

// again is how to try a commit again that failed and is held.
func (c *Cmd) again() string {
	return "run pullgate status " + cmp.Or(c.Getenv("PULLGATE_INSTANCE"), "NAME") + " --ask-again"
}

// holdInstance takes the lock of an instance that is not in the middle of
// an apply.
func (c *Cmd) holdInstance(ctx context.Context, name string) (*os.File, error) {
	d := state.Dir{Path: filepath.Join(c.Host.State, name)}
	if err := d.Ensure(); err != nil {
		return nil, err
	}
	f, err := lock(ctx, d, cmpWait(c.InstanceWait, DefaultInstanceWait), "a run or an apply of it is not done", c.again())
	if err != nil {
		return nil, err
	}
	st, err := d.Load()
	if err == nil && st.InProgress != nil {
		err = errf("an apply of it is not done, or waits for a reboot. Fix: finish it first (pullgate status %s), then %s", name, c.again())
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// dropQuestions removes every question of an instance, with an approval of
// the auto mode that waits: the codes would apply a commit that the old
// config checked, with the new commands. The next run asks again. The
// caller holds the lock of the instance.
func dropQuestions(d state.Dir) error {
	if err := os.Remove(d.AutoFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	st, err := d.Load()
	if err != nil || len(st.Questions) == 0 {
		return err
	}
	for _, q := range st.Questions {
		if q.Reapply {
			// Else the next drift run sends no new button.
			rec, err := d.LoadDrift()
			if err != nil {
				return err
			}
			rec.SentHash, rec.SentApplied = "", ""
			if err := d.SaveDrift(rec); err != nil {
				return err
			}
			continue
		}
		if m := st.Marks[q.SHA]; m != nil && m.Mark == state.MarkAsked {
			if m.Tries > 0 {
				m.Mark = state.MarkFailed // its tries still count for max_failed_tries
			} else {
				delete(st.Marks, q.SHA)
			}
		}
	}
	st.Questions = nil
	return d.Save(st)
}

// Health is "pullgate host-config health": the host is as the commit says.
// Then the change is done, and its journal goes. After any other end the
// journal stays, and pullgate puts the old files back.
func (c *Cmd) Health(ctx context.Context) int {
	f, err := lockUpdates(ctx, c.Host, cmpWait(c.LockWait, DefaultLockWait), c.again())
	if err != nil {
		return c.fail(fmt.Errorf("health: %w", err))
	}
	defer func() { _ = f.Close() }()
	_, p, errs := c.asRoot()
	if len(errs) > 0 {
		return c.fail(errs...)
	}
	if !p.Empty() {
		return c.fail(fmt.Errorf("health: %d setting(s) of the host differ from the commit", len(p.Changes)))
	}
	if err := c.Host.dropJournal(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return c.fail(fmt.Errorf("health: %w", err))
	}
	return ExitOK
}

// report adds a line to PULLGATE_REPORT_FILE, for the message about the
// apply. A missing file is no error.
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

// brief is the first line of an error for the report, and its fix below it.
func brief(s string) string {
	s, more, _ := strings.Cut(s, "\n")
	if fix, _, _ := strings.Cut(more, "\n"); strings.HasPrefix(fix, "Fix: ") {
		s += "\n" + fix
	}
	return s
}

func cmpWait(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

func sortedKeys(m map[string][]byte) []string { return slices.Sorted(maps.Keys(m)) }

// newMode is the mode of a file that was not there, as bootstrap writes it.
func newMode(name string) os.FileMode {
	if name == plugin.File {
		return 0o644
	}
	return 0o600
}
