//go:build linux

package add

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/bootstrap"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/state"
)

// This file is the request with replace = true: an instance that is there
// moves to a recipe after a tap (DESIGN.md section 34, "Replace").

// DefaultBusyWait is how long the Apply of a replace waits for a run of
// the instance to end.
const DefaultBusyWait = 2 * time.Minute

// maxConfig is the largest NAME.toml that a replace reads.
const maxConfig = 256 << 10

// replacing is what the question of a replace is bound to, and its text
// up to the time of the expiry.
type replacing struct{ hosts, sum, newSum, text string }

// Replacing is a replace that runs now.
type Replacing struct {
	Name      string `json:"name"`
	ConfigSum string `json:"config_sum"` // of the old NAME.toml
	NewSum    string `json:"new_sum"`    // of the new one
	RecipeSum string `json:"recipe_sum"`
	// NextID is the next question of the instance at the start: with
	// another one, the instance asked with the new config.
	NextID int64 `json:"next_id"`
}

// oldInstance is the instance that the request r replaces, and the text
// of its config; or why r may not replace it. The instance must be there,
// with exactly the repo, branch and folder of the request.
func (a *Adder) oldInstance(r *Request) (*config.Instance, []byte, string) {
	no := func(why string) (*config.Instance, []byte, string) { return nil, nil, why }
	p := filepath.Join(a.ConfigDir, r.Name+".toml")
	if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
		return no("replace = true, but there is no instance " + r.Name + ": " + p + " does not exist. Fix: correct name, or remove replace to add a new instance")
	}
	// The errors of Load and the repo of the config may show a URL with a
	// password: neither goes into a message.
	c, err := config.Load(a.ConfigDir, r.Name, a.UID)
	if err != nil {
		return no("the config " + p + " is not valid or not safe. Fix: run pullgate doctor " + r.Name + " as root to see why")
	}
	if c.Config != nil {
		return no(r.Name + " is the config instance of this host ([config]): a recipe cannot take its place. Fix: as root on the host, change " + p + " by hand, and remove this request file")
	}
	b, err := readBounded(p, maxConfig)
	if err != nil {
		return no("the config " + p + " cannot be read: " + err.Error())
	}
	if hex.EncodeToString(sha256Of(b)) != c.SHA256 {
		return no("the config " + p + " changes right now. Fix: send /add again")
	}
	// Bootstrap gives the spool and listener.toml to its own listener
	// user: with another one, a replace would lock the listener out.
	if u := a.Bootstrap.ListenerGroup; u != "" && a.Cfg != nil && (c.Listener.User != u || a.Cfg.Updates.ListenerUser != u) {
		return no("the instance or the host has another listener user than " + u + ", which pullgate add does not support. Fix: change the instance by hand")
	}
	if a.Cfg == nil || !slices.Contains(a.Cfg.Instances, r.Name) {
		return no("listener.toml does not list the instance " + r.Name + ". Fix: run pullgate doctor as root and fix what it says")
	}
	if c.Instances != nil {
		return no(r.Name + " is a manager instance: a recipe cannot take its place. Fix: give the name of another instance")
	}
	rp := recipe.RecordPath(a.ConfigDir, r.Name)
	switch rec, err := recipe.ReadInstanceRecord(rp); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return no("the recipe record " + rp + " cannot be read, so root cannot see whether a manager owns the instance. Fix: correct it, or remove it as root")
	case rec.ManagedBy != "":
		return no("the manager " + rec.ManagedBy + " owns the instance " + r.Name + ". Fix: change it in instances.toml of the manager's repo")
	}
	keeps := " A replace keeps it. Fix: give the value of " + p
	switch {
	case c.Repo.URL != r.Repo && sameRepo(c.Repo.URL, r.Repo):
		return no("repo is written in another form than [repo] url of the instance." + keeps)
	case c.Repo.URL != r.Repo:
		return no("repo is not the repo of the instance." + keeps)
	case c.Repo.Branch != r.Branch:
		return no("branch " + r.Branch + " is not the branch of the instance (" + c.Repo.Branch + ")." + keeps)
	case c.Repo.Dir != r.RepoDir:
		return no("repo_dir " + strconv.Quote(r.RepoDir) + " is not the folder of the instance (" + strconv.Quote(c.Repo.Dir) + ")." + keeps)
	case r.DeployKey != "" && r.DeployKey != c.Repo.DeployKey:
		return no("deploy_key is not the key of the instance. A replace keeps it. Fix: leave deploy_key out")
	case r.KnownHosts != "" && r.KnownHosts != c.Repo.KnownHosts:
		return no("known_hosts is not the file of the instance. A replace keeps it. Fix: leave known_hosts out")
	}
	// The key and the host keys that stay are used as root right after the
	// tap.
	for _, x := range []struct {
		what, path string
		private    bool
	}{{"deploy_key", c.Repo.DeployKey, true}, {"known_hosts", c.Repo.KnownHosts, false}} {
		if x.path == "" {
			continue
		}
		if !filepath.IsAbs(x.path) {
			return no("the " + x.what + " of the instance: " + config.NotASecretPath + ". Fix: correct " + p)
		}
		err := safedir.CheckParents(filepath.Dir(x.path), a.UID)
		if err == nil {
			err = safedir.CheckFile(x.path, a.UID, x.private)
		}
		if err != nil {
			return no("the " + x.what + " " + x.path + " of the instance: " + err.Error())
		}
	}
	return c, b, ""
}

// busy says why the instance name cannot be replaced now, or "": it has
// an open question, or an apply of it runs or waits for a reboot. A state
// that cannot be read counts as busy.
func (a *Adder) busy(name string) string {
	st, err := state.Dir{Path: filepath.Join(a.StateBase, name)}.Load()
	if err != nil {
		return "its state cannot be read (" + err.Error() + ")"
	}
	if ip := st.InProgress; ip != nil {
		if ip.Booting() {
			return "its last apply waits for a reboot of the host"
		}
		return "an apply of it runs, or was cut off"
	}
	if q := st.Open(); q != nil && a.now().Before(q.Expires) {
		return "it has an open question. Answer that one, or wait until it expires at " + q.Expires.UTC().Format("2006-01-02 15:04") + " UTC"
	}
	return ""
}

// waits reports whether the replace f must wait for its instance. The
// owner hears it once for each content of the request, and after /add.
func (a *Adder) waits(st *State, f *File, look bool) bool {
	n := f.Request.Name
	if c, err := config.Load(a.ConfigDir, n, a.UID); err == nil && c.Config != nil {
		delete(st.Waiting, n)
		return false // oldInstance refuses it now: no question comes later
	}
	why := a.busy(n)
	if r := st.Replacing; r != nil {
		why = "the replace of " + r.Name + " was cut off, and a run of it holds its lock"
	}
	if why == "" {
		delete(st.Waiting, n)
		return false
	}
	m, told := st.Waiting[n]
	if told = told && m.SHA256 == f.SHA256; !told {
		a.setWaiting(st, n, f.SHA256, why)
	}
	a.Log.Info("a replace waits for its instance", "name", n, "reason", why)
	if look || !told {
		a.notice("⏳ The replace of <b>" + html.EscapeString(n) + "</b> waits: " + reason(why) + ". pullgate asks it after that; <code>/add</code> looks at once.")
	}
	return true
}

func (a *Adder) setWaiting(st *State, name, sum, why string) {
	if st.Waiting == nil {
		st.Waiting = map[string]Mark{}
	}
	st.Waiting[name] = Mark{SHA256: sum, Why: why, At: a.now()}
}

// lockInstance takes the lock of the instance, so no run or apply of it
// starts until the replace ends. It returns why it could not.
func (a *Adder) lockInstance(ctx context.Context, name string) (*os.File, string) {
	d := state.Dir{Path: filepath.Join(a.StateBase, name)}
	if err := d.Ensure(); err != nil {
		return nil, "its state folder is not safe (" + err.Error() + ")"
	}
	wait := a.BusyWait
	if wait == 0 {
		wait = DefaultBusyWait
	}
	until := time.Now().Add(wait)
	for {
		l, err := d.Lock(false)
		if err == nil {
			// Under the lock: the run that ended just now may have asked.
			if why := a.busy(name); why != "" {
				_ = l.Close()
				return nil, why
			}
			return l, ""
		}
		if !errors.Is(err, state.ErrBusy) {
			return nil, "its lock cannot be taken (" + err.Error() + ")"
		}
		if !time.Now().Before(until) {
			return nil, "a run or an apply of it holds its lock"
		}
		select {
		case <-ctx.Done():
			return nil, "pullgate add was stopped"
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// replace moves the instance of the question q to the recipe: the steps
// of bootstrap --add --recipe --replace-config, bound to the config of the
// question, while root holds the lock of the instance. A failure leaves
// the old config, or puts it back.
func (a *Adder) replace(ctx context.Context, st *State, q *Question, f *File, old *config.Instance, who string, allowed func() error) (Result, error) {
	name := "<b>" + html.EscapeString(q.Name) + "</b>"
	by := " (Apply by <b>" + html.EscapeString(who) + "</b>)"
	var lock *os.File
	why := ""
	if r := st.Replacing; r != nil {
		// Its record must not be lost.
		why = "the replace of " + r.Name + " was cut off and is not ended yet"
	} else {
		lock, why = a.lockInstance(ctx, q.Name)
	}
	if why != "" {
		a.setWaiting(st, q.Name, q.SHA256, why)
		a.Log.Warn("not replaced: the instance is busy", "name", q.Name, "reason", why)
		a.reply(q, "Not replaced yet"+by+": "+name+" is busy: "+reason(why)+". "+q.nothing()+" pullgate asks again after that; <code>/add</code> looks at once.")
		return ResWaits, a.save(st)
	}
	defer func() { _ = lock.Close() }()
	run := a.RunBootstrap
	if run == nil {
		run = bootstrap.Run
	}
	nextID, err := a.dropOldQuestions(q.Name)
	if err != nil {
		a.Log.Error("not replaced: the old questions of the instance could not be removed", "name", q.Name, "err", err)
		a.reply(q, "Not replaced"+by+": the old questions of "+name+" could not be removed: "+reason(err.Error())+". "+q.nothing()+" Fix it, then send <code>/add</code> to ask again.")
		return ResRefused, a.save(st)
	}
	st.Replacing = &Replacing{Name: q.Name, ConfigSum: q.ConfigSum, NewSum: q.NewSum, RecipeSum: f.Request.SHA256, NextID: nextID}
	if err := a.save(st); err != nil {
		return "", err
	}
	a.Log.Info("replacing", "name", q.Name, "approver", who, "request", q.Path)
	o := a.options(f.Request, old)
	o.ReplaceNewSHA256, o.Allowed = q.NewSum, allowed
	err = run(ctx, o)
	st.Replacing = nil // saved at each end below
	if err != nil {
		if st.Failed == nil {
			st.Failed = map[string]Mark{}
		}
		st.Failed[q.Name] = Mark{SHA256: q.SHA256, Why: err.Error(), At: a.now()}
		a.Log.Error("replace failed", "name", q.Name, "err", err)
		// Root looks at the file itself, and does not trust the error.
		now := "Its old config is in place, so it runs on as before. If the setup of the recipe ran, it may have changed the host: see <code>journalctl -u pullgate-add.service</code>. Fix the cause, then send <code>/add</code> to ask again."
		if h, herr := keyHash(old.Path); herr != nil || h != q.ConfigSum {
			now = "⚠ " + message.Code(old.Path) + " is not the old config. Fix: as root, look at that file and its copies " + message.Code(old.Path+".bak-…") + ", then run <code>pullgate doctor " + html.EscapeString(q.Name) + "</code>."
		}
		a.reply(q, "❌ "+name+" was not replaced"+by+": "+reason(err.Error())+"\n"+now)
		return ResFailed, a.save(st)
	}
	// Saved before the owner hears of it and before the request is
	// renamed: without this the next start puts the old config back.
	if st.Done == nil {
		st.Done = map[string]Mark{}
	}
	st.Done[q.Name] = Mark{SHA256: q.SHA256, Why: "replaced by " + who, At: a.now()}
	delete(st.Waiting, q.Name)
	if err := a.save(st); err != nil {
		return "", err
	}
	where := a.markDone(st, q, "replaced by "+who)
	a.Log.Info("replaced", "name", q.Name, "approver", who, "backup", o.Backup)
	back := "Its config was the same before."
	if l := bootstrap.Copies(a.ConfigDir, q.Name); len(l) > 0 && o.Backup == "" {
		back += " The newest copy of an older one is " + message.Code(l[len(l)-1]) + "."
	}
	if o.Backup != "" {
		// NAME.recipe names the recipe that the old config does not run.
		rec := recipe.RecordPath(a.ConfigDir, q.Name)
		cmd := "cp -p " + o.Backup + " " + old.Path + " && rm -f " + rec
		if o.BackupRecord != "" {
			cmd = "cp -p " + o.Backup + " " + old.Path + " && cp " + o.BackupRecord + " " + rec
		}
		back = "To go back, first Skip its open question, if it has one, then run as root: " + full(cmd) + ". That does not undo what the setup of the recipe did."
	}
	if (state.Dir{Path: filepath.Join(a.StateBase, q.Name)}).Paused() {
		back = "It is still paused. " + back
	}
	a.reply(q, "✅ "+name+" is replaced"+by+": it runs the recipe now, and doctor passed. The next new commit gets the new checks. "+back+" "+where)
	return ResReplaced, a.save(st)
}

// dropOldQuestions removes every question of the instance, before the new
// config is written: none is open (busy), but the code of one that a newer
// one closed works until it expires, and would apply a commit that only
// the old checks saw. It returns the number of the next question. The
// caller holds the lock.
func (a *Adder) dropOldQuestions(name string) (int64, error) {
	d := state.Dir{Path: filepath.Join(a.StateBase, name)}
	st, err := d.Load()
	if err != nil {
		return 0, err
	}
	if len(st.Questions) == 0 {
		return st.NextID, nil
	}
	for _, q := range st.Questions {
		// An open one whose time is over, before a run saw it.
		if m := st.Marks[q.SHA]; q.Open && m != nil && m.Mark == state.MarkAsked {
			st.SetMark(q.SHA, state.MarkExpired, a.now())
		}
	}
	st.Questions = nil
	return st.NextID, d.Save(st)
}

// cutOff ends a replace that was killed: it puts the old config back,
// unless the instance already works with the new one, or someone changed
// it. When the instance is busy, the next start tries again.
func (a *Adder) cutOff(ctx context.Context, st *State) error {
	r := st.Replacing
	name := "<b>" + html.EscapeString(r.Name) + "</b>"
	d := state.Dir{Path: filepath.Join(a.StateBase, r.Name)}
	lock, lerr := d.Lock(false)
	if errors.Is(lerr, state.ErrBusy) {
		a.Log.Warn("a replace was cut off, and its instance is busy; the next start looks again", "name", r.Name, "err", lerr)
		return nil
	}
	if lerr == nil {
		defer func() { _ = lock.Close() }()
	}
	fix := " Fix: as root, look at " + message.Code(filepath.Join(a.ConfigDir, r.Name+".toml")) + " and its copies next to it, then run <code>pullgate doctor " + html.EscapeString(r.Name) + "</code>."
	text := "Its old config is in place, so it runs on as before. The setup of the recipe may have run."
	// With the old config in place, only a record may be left over: then
	// it does not matter what the instance did since.
	why := ""
	if h, err := keyHash(filepath.Join(a.ConfigDir, r.Name+".toml")); err != nil || h != r.ConfigSum {
		why = a.busy(r.Name)
		if ist, err := d.Load(); why == "" && err == nil && ist.NextID != r.NextID {
			why = "it asked a question since"
		}
	}
	if lerr != nil {
		// For example root removed the instance. It would fail at each
		// start, and hold up every other replace.
		text = "Its lock cannot be taken: " + reason(lerr.Error()) + ". Nothing was put back." + fix
	} else if why != "" {
		text = "It may run with the new config: " + reason(why) + ". Nothing was put back." + fix
	} else if ok, err := bootstrap.PutBackCutOff(ctx, a.Bootstrap, r.Name, r.ConfigSum, r.NewSum, r.RecipeSum); errors.Is(err, bootstrap.ErrRecipeBusy) {
		a.Log.Warn("a replace was cut off, and a bootstrap or a recipe update of its instance runs; the next start looks again", "name", r.Name, "err", err)
		return nil
	} else if err != nil {
		text = "Its old config could not be put back: " + reason(err.Error()) + "." + fix
	} else if !ok {
		text = "Its config is neither the old nor the new one, and is kept." + fix
	}
	a.Log.Warn("a replace was cut off", "name", r.Name, "result", text)
	a.notice("⚠ The replace of " + name + " was cut off. " + text)
	st.Replacing = nil
	return a.save(st)
}

// reason is an error in a message, as one line: its start and its end
// (the fix) stay when it is long.
func reason(s string) string { return full(message.CutLine(s)) }

// argvKeys are the commands of an instance, in the order of the question.
var argvKeys = []string{"check", "summary", "apply", "health", "drift", "reboot"}

// replaceText is the question of a replace, up to the time of its expiry:
// the recipe, the old commands that go away, and each setting of the old
// config that the new one does not keep. Every one is named; when they do
// not fit in one message, it is an error and nothing is asked.
func (a *Adder) replaceText(f *File, pv *bootstrap.Preview, old *config.Instance, oldText []byte) (string, error) {
	was, err := settings(oldText)
	if err != nil {
		return "", fmt.Errorf("the config %s cannot be compared with the recipe's: %w", old.Path, err)
	}
	is, err := settings(pv.Config)
	if err != nil {
		return "", fmt.Errorf("the config of the recipe cannot be compared: %w", err)
	}
	// The defaults that decide how the instance behaves count as settings.
	next, err := config.Parse(old.Path, old.Name, pv.Config)
	if err != nil {
		return "", err
	}
	for _, x := range []struct {
		c *config.Instance
		m map[string]any
	}{{old, was}, {next, is}} {
		for k, v := range map[string]string{"mode": x.c.Mode, "on_failure": x.c.OnFailure, "host": x.c.Host, "repo.branch": x.c.Repo.Branch, "commands.check_user": x.c.Commands.CheckUser} {
			x.m[k] = v
		}
	}
	for _, most := range []int{160, 40} {
		text := a.replaceLines(f, pv, old, was, is, most)
		// The room is for the head and the time of the expiry.
		if message.Len(a.head(true)+"\n"+text)+20 <= message.Limit {
			return text, nil
		}
	}
	return "", errors.New("the settings that go away do not fit in one message, so the question could not name them all. Fix: as root, run pullgate bootstrap --add --recipe URL --replace-config, which prints the whole diff")
}

func (a *Adder) replaceLines(f *File, pv *bootstrap.Preview, old *config.Instance, was, is map[string]any, most int) string {
	r, src := f.Request, pv.Source
	esc := html.EscapeString
	dir := r.RepoDir
	if dir == "" {
		dir = "the top of the repo"
	}
	lines := []string{
		"⚠ replace <b>" + esc(r.Name) + "</b>: " + esc(src.Slug()) + " v" + esc(src.Version) + " (its setup and apply run as root)",
		"Recipe: " + full(r.Recipe),
		"File: " + full(src.File) + ", SHA-256 " + message.Code(pv.SHA256),
		"Verifier: code6x.pullgate/verify-gh passed: repo " + full(src.Slug()) + ", signer workflow " + full(pv.Workflow) + ", ref " + full("refs/heads/main"),
		"Recipe instance: " + message.Code(pv.Instance),
		"Repo: " + full(r.Repo) + ", branch " + full(r.Branch) + ", folder " + esc(dir),
		"Request: " + message.Code(f.Path),
	}
	var cmds, lost, added []string
	isCmd := map[string]bool{}
	for _, c := range argvKeys {
		k := "commands." + c
		isCmd[k] = true
		o, had := was[k]
		n, has := is[k]
		switch {
		case had && (!has || !reflect.DeepEqual(o, n)):
			l := "• " + c + ": " + show(k, o, most)
			if !has {
				l += " (<b>the recipe has none</b>)"
			}
			cmds = append(cmds, l)
		case !had && has:
			added = append(added, message.Code(k))
		}
	}
	for _, k := range sorted(was) {
		n, has := is[k]
		if isCmd[k] || reflect.DeepEqual(was[k], n) {
			continue
		}
		to := "not set"
		if has {
			to = show(k, n, most)
		}
		lost = append(lost, "• "+message.Code(k)+": "+show(k, was[k], most)+" → "+to)
	}
	for _, k := range sorted(is) {
		if _, had := was[k]; !had && !isCmd[k] {
			added = append(added, message.Code(k)+" "+show(k, is[k], most))
		}
	}
	section := func(title string, ls []string) {
		if len(ls) > 0 {
			lines = append(append(lines, "", title), ls...)
		}
	}
	section("<b>Old commands that go away:</b>", cmds)
	section("<b>Old settings that go away or change:</b>", lost)
	if len(cmds)+len(lost) == 0 {
		lines = append(lines, "", "No command and no setting goes away.")
	}
	if len(added) > 0 {
		lines = append(lines, "", "New from the recipe: "+strings.Join(added, ", "))
	}
	lines = append(lines, "", "Kept: "+kept(old, was, is))
	return strings.Join(append(lines, "", "Apply runs the recipe's setup as root, writes the new config and runs doctor. The old config is copied to "+message.Code(r.Name+".toml.bak-…")+"; the old scripts stay on the disk. When a step fails, the old config stays. The question expires at "), "\n")
}

// kept names what a replace keeps of the old config: was and is are the
// settings of the old and the new one.
func kept(c *config.Instance, was, is map[string]any) string {
	ks := []string{"the repo", "the check user"}
	if local, _ := gitx.LocalPath(c.Repo.URL); local == "" {
		ks = []string{"the repo", "the deploy key", "the host keys", "the check user"}
	}
	if c.GitHub != nil {
		ks = append(ks, "[github]")
	}
	for _, s := range c.Sinks {
		if !s.Legacy {
			ks = append(ks, "the sink "+message.Code(s.Name))
		}
	}
	if c.Promotion != nil {
		ks = append(ks, "[promotion]")
	}
	if c.Approvers != nil {
		ks = append(ks, "approvers")
	}
	if c.ApprovalLevel != "" {
		ks = append(ks, "approval_level")
	}
	for _, k := range sorted(was) {
		if n, ok := is[k]; ok && reflect.DeepEqual(was[k], n) && (strings.HasPrefix(k, "limits.") || k == "on_failure" && n == config.OnFailurePause) {
			ks = append(ks, message.Code(k))
		}
	}
	return strings.Join(ks, ", ") + ", and what was applied."
}

// settings is a config as one value per key, like "limits.settle". A list
// of tables ([[sink]]) is one value.
func settings(b []byte) (map[string]any, error) {
	var t map[string]any
	if _, err := toml.Decode(string(b), &t); err != nil {
		return nil, errors.New("it is not valid TOML")
	}
	out := map[string]any{}
	var walk func(prefix string, m map[string]any)
	walk = func(prefix string, m map[string]any) {
		for k, v := range m {
			if sub, ok := v.(map[string]any); ok {
				walk(prefix+k+".", sub)
				continue
			}
			if l, ok := v.([]any); ok && len(l) == 0 && prefix == "commands." {
				continue // an empty command is no command
			}
			out[prefix+k] = v
		}
	}
	walk("", t)
	return out, nil
}

func sorted(m map[string]any) []string { return slices.Sorted(mapKeys(m)) }

func mapKeys(m map[string]any) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// secretRE finds an argument that may hold, or name, a secret.
var secretRE = regexp.MustCompile(`(?i)token|secret|passw|passphrase|pwd|credential|(api|access|private|auth)[-_]?key|bearer|authorization|://[^/]*@`)

// optionRE is an option by its long name alone.
var optionRE = regexp.MustCompile(`^--[A-Za-z][A-Za-z0-9_-]*$`)

// hidden stands for a value that the question does not show.
const hidden = "(not shown)"

// show is a value of a config in the question: cut in the middle to most
// characters. An argument of a command that may be a secret is not shown,
// and neither are the blocks that name one.
func show(key string, v any, most int) string {
	root, _, _ := strings.Cut(key, ".")
	if root == "sink" || root == "github" || root == "promotion" {
		return hidden
	}
	if vs, ok := v.([]any); ok && strings.HasPrefix(key, "commands.") {
		var words []string
		after := false // the argument before named a secret
		for i, x := range vs {
			w := fmt.Sprint(x)
			switch {
			case i > 0 && after:
				w, after = hidden, false // the value of an option that names a secret
			case i > 0 && optionRE.MatchString(w) && secretRE.MatchString(w):
				after = true // only the name of the option
			case i > 0 && secretRE.MatchString(w) && (!strings.HasPrefix(w, "/") || strings.ContainsAny(w, "=?")):
				after = strings.HasPrefix(w, "-") && !strings.Contains(w, "=")
				w = hidden
			case w == "" || strings.ContainsAny(w, " \t\n\"'"):
				w = strconv.Quote(w)
			}
			words = append(words, w)
		}
		return message.Code(cut(strings.Join(words, " "), most))
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return hidden
	}
	return message.Code(cut(strings.TrimSpace(b.String()), most))
}

// cut keeps the start and the end of s.
func cut(s string, most int) string {
	if utf8.RuneCountInString(s) <= most {
		return s
	}
	r := []rune(s)
	half := (most - 1) / 2
	return string(r[:half]) + "…" + string(r[len(r)-half:])
}
