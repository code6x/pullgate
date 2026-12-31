package add

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/bootstrap"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/config/configtest"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

const replaceReq = goodReq + "replace = true\n"

// oldConfig is an instance that was set up by hand.
const oldTemplate = `mode = "auto"
on_failure = "rollback"
approvers = ["owner"]

[repo]
url = "git@github.com:example-org/example-app-config.git"
branch = "main"
deploy_key = "ETC/config-repo.key"
known_hosts = "ETC/config-repo.known_hosts"
dir = "hosts/example-host"

[commands]
check = ["/usr/local/sbin/old-check", "--strict", "--api-token", "/abc123", "--password=hunter2", "a b"]
apply = ["/usr/local/sbin/old-apply"]
health = ["/usr/local/sbin/old-health"]
check_user = "old-check"
check_timeout = "9m"

[watch]
paths = ["policy/**", "secrets/**"]

[limits]
settle = "30m"
questions_per_day = 5

[[sink]]
name = "hooks"
plugin = "code6x.pullgate/sink-http"
settings = { url = "https://hooks.example.com/PRIVATE" }
`

// newConfig is what the recipe's template makes of it.
const newTemplate = `mode = "ask"
approvers = ["owner"]

[repo]
url = "git@github.com:example-org/example-app-config.git"
branch = "main"
deploy_key = "ETC/config-repo.key"
known_hosts = "ETC/config-repo.known_hosts"
dir = "hosts/example-host"

[commands]
check = ["/recipes/check"]
health = []
summary = ["/recipes/summary"]
apply = ["/recipes/apply"]
check_user = "old-check"

[limits]
settle = "10m"
questions_per_day = 5
max_files = 7

[[sink]]
name = "hooks"
plugin = "code6x.pullgate/sink-http"
settings = { url = "https://hooks.example.com/PRIVATE" }
`

func (f *fix) cfgPath() string { return filepath.Join(f.etc, name+".toml") }

// configInstance is example-app as the config instance of the host.
const configInstance = `mode = "ask"
on_failure = "pause"
host = "example-host"

[repo]
url = "git@github.com:example-org/example-app-config.git"
branch = "main"
dir = "hosts/example-host"
deploy_key = "ETC/config-repo.key"
known_hosts = "ETC/config-repo.known_hosts"

[commands]
check = ["/usr/local/bin/pullgate", "host-config", "check"]
summary = ["/usr/local/bin/pullgate", "host-config", "summary"]
summary_required = true
apply = ["/usr/local/bin/pullgate", "host-config", "apply"]
health = ["/usr/local/bin/pullgate", "host-config", "health"]
check_user = "pullgate-check-example-app"

[config]
`

func (f *fix) old() string { return strings.ReplaceAll(oldTemplate, "ETC", f.etc) }
func (f *fix) new() string { return strings.ReplaceAll(newTemplate, "ETC", f.etc) }

func (f *fix) write(p, text string) {
	f.t.Helper()
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// newReplaceFix is a host with the instance example-app, and the request
// to replace it. The fake bootstrap writes the new config and a copy.
func newReplaceFix(t *testing.T) *fix {
	t.Helper()
	f := newFix(t)
	f.a.BusyWait = time.Millisecond
	f.a.Bootstrap.Out, f.a.Bootstrap.Now = io.Discard, f.a.Now
	f.write(filepath.Join(f.etc, "config-repo.key"), "KEY")
	f.write(filepath.Join(f.etc, "config-repo.known_hosts"), "git.example.com ssh-ed25519 AAAA\n")
	oldConfig := f.old()
	newConfig := f.new()
	f.a.Cfg.Instances = append(f.a.Cfg.Instances, name)
	f.write(f.cfgPath(), oldConfig)
	pre := f.a.Preflight
	f.a.Preflight = func(ctx context.Context, o *bootstrap.Options) (*bootstrap.Preview, error) {
		pv, err := pre(ctx, o)
		if pv != nil {
			pv.Config = []byte(newConfig)
		}
		return pv, err
	}
	f.a.RunBootstrap = func(_ context.Context, o *bootstrap.Options) error {
		if err := f.allowed(o); err != nil {
			return err
		}
		f.runs = append(f.runs, o)
		if f.runErr != nil {
			return f.runErr
		}
		o.Backup = f.cfgPath() + ".bak-20261219-070000"
		f.write(o.Backup, oldConfig)
		f.write(f.cfgPath(), newConfig)
		return nil
	}
	f.req(name+".toml", replaceReq)
	return f
}

// instState changes the state of the instance.
func (f *fix) instState(do func(d state.Dir, st *state.State)) {
	f.t.Helper()
	d := state.Dir{Path: filepath.Join(f.a.StateBase, name)}
	if err := d.Ensure(); err != nil {
		f.t.Fatal(err)
	}
	st, err := d.Load()
	if err != nil {
		f.t.Fatal(err)
	}
	do(d, st)
	if err := d.Save(st); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fix) openQuestion() {
	f.instState(func(_ state.Dir, st *state.State) {
		st.Questions = []state.Question{{ID: 1, Code: "x", SHA: "a", Open: true, Asked: f.now, Expires: f.now.Add(12 * time.Hour)}}
	})
}

func (f *fix) unchanged() {
	f.t.Helper()
	if b, _ := os.ReadFile(f.cfgPath()); string(b) != f.old() {
		f.t.Fatalf("the old config changed:\n%s", b)
	}
	if len(f.runs) != 0 {
		f.t.Fatal("bootstrap ran")
	}
}

// TestReplaceWithATap: the question names what goes away, Apply runs the
// steps of bootstrap --add --recipe --replace-config bound to the config
// of the question, and the reply says how to go back.
func TestReplaceWithATap(t *testing.T) {
	f := newReplaceFix(t)
	q := f.ask()
	if !strings.HasPrefix(q.Text, "pullgate on <b>example-host</b>, replace of an instance\n⚠ replace <b>example-app</b>: example-org/example-recipe v1.2.3 (its setup and apply run as root)\n") {
		t.Fatalf("the start of the question:\n%s", q.Text)
	}
	if !has(q, sum, "verify-gh passed", "hosts/example-host",
		// Every command and setting that goes away.
		`• check: <code>/usr/local/sbin/old-check --strict --api-token (not shown) (not shown) &#34;a b&#34;</code>`,
		"• apply: <code>/usr/local/sbin/old-apply</code>",
		"• health: <code>/usr/local/sbin/old-health</code> (<b>the recipe has none</b>)",
		`<code>mode</code>: <code>&#34;auto&#34;</code> → <code>&#34;ask&#34;</code>`,
		`<code>on_failure</code>: <code>&#34;rollback&#34;</code> → <code>&#34;pause&#34;</code>`,
		`<code>commands.check_timeout</code>: <code>&#34;9m&#34;</code> → not set`,
		`<code>limits.settle</code>: <code>&#34;30m&#34;</code> → <code>&#34;10m&#34;</code>`,
		`<code>watch.paths</code>: <code>[&#34;policy/**&#34;,&#34;secrets/**&#34;]</code> → not set`,
		"New from the recipe: <code>commands.summary</code>, <code>limits.max_files</code> <code>7</code>",
		"Kept: the repo, the deploy key, the host keys, the check user, the sink <code>hooks</code>, approvers, <code>limits.questions_per_day</code>, and what was applied") {
		t.Fatalf("question text:\n%s", q.Text)
	}
	for _, no := range []string{"abc123", "hunter2", "PRIVATE", "check_user", "Add this deploy key"} {
		if strings.Contains(q.Text, no) {
			t.Fatalf("the question shows %q:\n%s", no, q.Text)
		}
	}
	if exists(filepath.Join(f.etc, name+".key")) {
		t.Fatal("a new deploy key was made")
	}
	f.unchanged()
	f.instState(func(_ state.Dir, st *state.State) { st.Applied = "kept" })
	locked := false
	run := f.a.RunBootstrap
	f.a.RunBootstrap = func(ctx context.Context, o *bootstrap.Options) error {
		_, err := state.Dir{Path: filepath.Join(f.a.StateBase, name)}.Lock(false)
		locked = errors.Is(err, state.ErrBusy)
		return run(ctx, o)
	}
	f.tap(q.Code, "apply", owner)
	if res := f.run(); res != ResReplaced {
		t.Fatalf("want replaced, got %s: %+v", res, f.out())
	}
	if !locked {
		t.Fatal("the lock of the instance was free while it was replaced")
	}
	o := f.runs[0]
	in := o.Instances[0]
	old, err := keyHash(filepath.Join(f.etc, name+".toml.bak-20261219-070000"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(f.cfgPath())
	if err != nil {
		t.Fatal(err)
	}
	if o.ReplaceNewSHA256 != hex.EncodeToString(sha256Of(b)) {
		t.Fatal("bootstrap is not bound to the new config of the question")
	}
	if !o.Add || o.New || !o.ReplaceConfig || o.ReplaceSHA256 != old || o.KeyMade || o.Fetcher.WantSHA256 != sum ||
		in.Name != name || in.DeployKey != "" || in.KnownHosts != filepath.Join(f.etc, "config-repo.known_hosts") {
		t.Fatalf("bootstrap options: %+v %+v", o, in)
	}
	ms := f.out()
	if len(ms) != 1 || ms[0].Kind != spool.KindReply || !has(ms[0], "✅", "is replaced", "owner", "To go back", "cp -p "+o.Backup+" "+f.cfgPath(), "rm -f "+recipe.RecordPath(f.etc, name)) {
		t.Fatalf("want the reply ✅: %+v", ms)
	}
	if p := filepath.Join(f.etc, "add", name+".toml"); exists(p) || !exists(p+DoneSuffix) {
		t.Fatal("the request is not marked done")
	}
	f.instState(func(_ state.Dir, st *state.State) {
		if st.Applied != "kept" {
			t.Fatalf("the state of the instance: %+v", st)
		}
	})
	f.tap(q.Code, "apply", owner)
	f.run()
	if len(f.runs) != 1 {
		t.Fatal("a used code ran bootstrap again")
	}
}

// TestReplaceDoneAlready: the same request is not asked again after a good
// replace, and /add says how to ask it again.
func TestReplaceDoneAlready(t *testing.T) {
	f := newReplaceFix(t)
	f.tap(f.ask().Code, "apply", owner)
	if res := f.run(); res != ResReplaced {
		t.Fatalf("got %s", res)
	}
	f.out()
	f.write(f.cfgPath(), f.old()) // root went back
	f.req(name+".toml", replaceReq)
	if res := f.run(); res != ResNothing || len(f.out()) != 0 {
		t.Fatalf("the timer: %s", res)
	}
	f.now = f.now.Add(2 * time.Minute)
	f.slash(owner)
	if res := f.run(); res != ResNothing {
		t.Fatalf("/add: %s", res)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "was done already", "change the request file") {
		t.Fatalf("%+v", ms)
	}
	f.req(name+".toml", replaceReq+"# again\n")
	f.ask()
}

// TestReplaceNotAsked: a replace that root refuses before any question.
func TestReplaceNotAsked(t *testing.T) {
	req := func(old, new string) func(f *fix) {
		return func(f *fix) { f.req(name+".toml", strings.Replace(replaceReq, old, new, 1)) }
	}
	cfg := func(old, new string) func(f *fix) {
		return func(f *fix) { f.write(f.cfgPath(), strings.Replace(f.old(), old, new, 1)) }
	}
	record := func(managed string) func(f *fix) {
		return func(f *fix) {
			r := recipe.InstanceRecord{URL: recURL, Repo: "example-org/x", Version: "1.0.0", File: "x", SHA256: sum, Dir: "/x", Instance: "x", ManagedBy: managed}
			f.write(recipe.RecordPath(f.etc, name), string(r.Encode()))
		}
	}
	for what, c := range map[string]struct {
		do   func(f *fix)
		want string
	}{
		"no such instance":               {func(f *fix) { _ = os.Remove(f.cfgPath()) }, "there is no instance example-app"},
		"another repo":                   {req("example-app-config.git", "other.git"), "repo is not the repo of the instance"},
		"another form of repo":           {req("git@github.com:", "ssh://git@github.com/"), "another form"},
		"another branch":                 {req("replace = true", "replace = true\nbranch = \"prod\""), "branch prod is not"},
		"another folder":                 {req("hosts/example-host", "hosts/other"), "is not the folder"},
		"no folder":                      {req("repo_dir = \"hosts/example-host\"\n", ""), "is not the folder"},
		"another deploy key":             {req("replace = true", "replace = true\ndeploy_key = \"/etc/pullgate/x.key\""), "deploy_key is not"},
		"other host keys":                {req("replace = true", "replace = true\nknown_hosts = \"/etc/pullgate/x\""), "known_hosts is not"},
		"a broken config":                {cfg("mode = \"auto\"", "mode = \"x\""), "is not valid or not safe"},
		"a config that others can write": {func(f *fix) { _ = os.Chmod(f.cfgPath(), 0o622) }, "is not valid or not safe"},
		"a config that is a link": {func(f *fix) {
			_ = os.Rename(f.cfgPath(), f.cfgPath()+".x")
			_ = os.Symlink(f.cfgPath()+".x", f.cfgPath())
		}, "is not valid or not safe"},
		"not in listener.toml": {func(f *fix) { f.a.Cfg.Instances = []string{"config-repo"} }, "does not list"},
		"a link as key": {func(f *fix) {
			p := filepath.Join(f.etc, "config-repo.key")
			_ = os.Rename(p, p+".x")
			_ = os.Symlink(p+".x", p)
		}, "the deploy_key"},
		"host keys that others can write": {func(f *fix) { _ = os.Chmod(filepath.Join(f.etc, "config-repo.known_hosts"), 0o622) }, "the known_hosts"},
		"a pasted deploy key, local repo": {func(f *fix) {
			f.req(name+".toml", strings.Replace(replaceReq, "git@github.com:example-org/example-app-config.git", "/srv/git/x.git", 1))
			f.write(f.cfgPath(), strings.NewReplacer(f.etc+"/config-repo.key", "QQQQ-made-up", "git@github.com:example-org/example-app-config.git", "/srv/git/x.git").Replace(f.old()))
		}, "the deploy_key of the instance: it is not a clean absolute path"},
		"the deploy key itself, pasted": {func(f *fix) {
			f.write(f.cfgPath(), strings.Replace(f.old(), f.etc+"/config-repo.key", "QQQQ-made-up", 1))
		}, "is not valid or not safe"},
		"another listener user": {func(f *fix) { f.a.Bootstrap.ListenerGroup = "other" }, "another listener user"},
		"a manager":             {cfg("[limits]", "[instances]\nallow = []\n\n[limits]"), "manager instance"},
		"of a manager":          {record("hosts"), "the manager hosts owns"},
		"a broken record":       {func(f *fix) { f.write(recipe.RecordPath(f.etc, name), "x") }, "cannot be read"},
	} {
		t.Run(what, func(t *testing.T) {
			f := newReplaceFix(t)
			c.do(f)
			before, _ := os.ReadFile(f.cfgPath())
			if res := f.run(); res != ResFailed {
				t.Fatalf("want failed, got %s", res)
			}
			ms := f.out()
			if len(ms) != 1 || ms[0].Kind != spool.KindNotice || !has(ms[0], "❌ Not asked: replace of", c.want, "Nothing was changed") {
				t.Fatalf("want the reason %q: %+v", c.want, ms)
			}
			if has(ms[0], "QQQQ") {
				t.Fatalf("the message shows a pasted key: %+v", ms)
			}
			if after, _ := os.ReadFile(f.cfgPath()); string(before) != string(after) || f.preflight != 0 || len(f.runs) != 0 {
				t.Fatal("something was done")
			}
		})
	}
}

// TestReplaceNotTheConfigInstance: the config instance is refused at once, also
// while an apply of it was cut off: a wait would promise a question. Root makes
// no question, and takes no lock of it.
func TestReplaceNotTheConfigInstance(t *testing.T) {
	for what, cut := range map[string]bool{"idle": false, "an apply was cut off": true} {
		t.Run(what, func(t *testing.T) {
			t.Cleanup(configtest.ConfigInstance())
			f := newReplaceFix(t)
			f.write(f.cfgPath(), strings.ReplaceAll(configInstance, "ETC", f.etc))
			if cut {
				f.instState(func(_ state.Dir, st *state.State) { st.InProgress = &state.InProgress{SHA: sum[:40]} })
			}
			d := state.Dir{Path: filepath.Join(f.a.StateBase, name)}
			if err := d.EnsureLock(); err != nil {
				t.Fatal(err)
			}
			l, err := d.Lock(false) // somebody else has it: root does not need it
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = l.Close() }()
			before, _ := os.ReadFile(f.cfgPath())
			if res := f.run(); res != ResFailed {
				t.Errorf("want failed, got %s", res)
			}
			ms := f.out()
			if len(ms) != 1 || ms[0].Kind != spool.KindNotice || !has(ms[0], "❌ Not asked: replace of", "is the config instance of this host", "Fix: as root on the host", "Nothing was changed") {
				t.Fatalf("%+v", ms)
			}
			if after, _ := os.ReadFile(f.cfgPath()); string(before) != string(after) || f.preflight != 0 || len(f.runs) != 0 || f.state().Question != nil {
				t.Fatal("something was done")
			}
		})
	}
}

// TestReplaceConfigSwitchedOff: this version refuses the config of a config
// instance, so a replace of it asks nothing and changes nothing.
func TestReplaceConfigSwitchedOff(t *testing.T) {
	f := newReplaceFix(t)
	f.write(f.cfgPath(), strings.ReplaceAll(configInstance, "ETC", f.etc))
	before, _ := os.ReadFile(f.cfgPath())
	if res := f.run(); res != ResFailed {
		t.Errorf("want failed, got %s", res)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "❌ Not asked: replace of", "is not valid", "pullgate doctor "+name, "Nothing was changed") {
		t.Fatalf("%+v", ms)
	}
	if after, _ := os.ReadFile(f.cfgPath()); string(before) != string(after) || f.preflight != 0 || len(f.runs) != 0 || f.state().Question != nil {
		t.Fatal("something was done")
	}
}

// TestReplaceFitsOneMessage: a long value is cut, but every setting that
// goes away is named; when they do not fit, nothing is asked.
func TestReplaceFitsOneMessage(t *testing.T) {
	f := newReplaceFix(t)
	f.write(f.cfgPath(), strings.Replace(f.old(), "/usr/local/sbin/old-apply", "/usr/local/sbin/"+strings.Repeat("x", 3000), 1))
	if q := f.ask(); message.Len(q.Text) > message.Limit || !has(q, "• apply: <code>/usr/local/sbin/xx", "xx…xx", "limits.settle") {
		t.Fatalf("question of %d:\n%s", message.Len(q.Text), q.Text)
	}
	f = newReplaceFix(t)
	args := strings.Repeat("&", 200) // 5 characters each in HTML
	text := strings.NewReplacer("old-check\"", args+"\"", "old-apply", args, "old-health", args, "policy/**", args).Replace(f.old())
	for _, c := range []string{"summary", "drift", "reboot"} {
		text = strings.Replace(text, "[commands]\n", "[commands]\n"+c+" = [\"/usr/local/sbin/"+args+"\"]\n", 1)
	}
	req := strings.NewReplacer("hosts/example-host", strings.Repeat("a-long-folder/", 17)+"x").Replace(replaceReq)
	text = strings.Replace(text, "hosts/example-host", strings.Repeat("a-long-folder/", 17)+"x", 1)
	// The fields of the request are shown in full, and may be long too.
	repo := "example-app-config" + strings.Repeat("-long", 45) + ".git"
	text = strings.Replace(text, "example-app-config.git", repo, 1)
	req = strings.NewReplacer("example-app-config.git", repo, "example-recipe_1.2.3", "example-recipe"+strings.Repeat("-long", 14)+"_1.2.3").Replace(req)
	req += "signer_workflow = \".github/workflows/" + strings.Repeat("w", 250) + ".yml\"\n"
	f.write(f.cfgPath(), text)
	if _, err := ReadFile(f.req(name+".toml", req), f.a.UID); err != nil {
		t.Fatal(err)
	}
	if res := f.run(); res != ResFailed {
		t.Fatalf("got %s: %+v", res, f.out())
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "do not fit in one message", "--replace-config") {
		t.Fatalf("%+v", ms)
	}
}

// TestReplaceChangedAfterTheQuestion: the request and the config must be
// the ones of the question at the tap.
func TestReplaceChangedAfterTheQuestion(t *testing.T) {
	for what, do := range map[string]func(f *fix){
		"the config": func(f *fix) { f.write(f.cfgPath(), f.old()+"# a new line\n") },
		"the host keys": func(f *fix) {
			f.write(filepath.Join(f.etc, "config-repo.known_hosts"), "git.example.com ssh-ed25519 BBBB\n")
		},
		"the request":          func(f *fix) { f.req(name+".toml", replaceReq+"signer_workflow = \".github/workflows/x.yml\"\n") },
		"replace is gone":      func(f *fix) { f.req(name+".toml", goodReq) },
		"the instance is gone": func(f *fix) { _ = os.Remove(f.cfgPath()) },
		"a manager took it": func(f *fix) {
			r := recipe.InstanceRecord{URL: recURL, Repo: "example-org/x", Version: "1.0.0", File: "x", SHA256: sum, Dir: "/x", Instance: "x", ManagedBy: "hosts"}
			f.write(recipe.RecordPath(f.etc, name), string(r.Encode()))
		},
	} {
		t.Run(what, func(t *testing.T) {
			f := newReplaceFix(t)
			q := f.ask()
			do(f)
			before, _ := os.ReadFile(f.cfgPath())
			f.tap(q.Code, "apply", owner)
			f.run()
			if after, _ := os.ReadFile(f.cfgPath()); len(f.runs) != 0 || string(before) != string(after) {
				t.Fatal("something was done")
			}
			if ms := f.out(); len(ms) == 0 || !has(ms[0], "Not replaced: ", "Nothing was changed") {
				t.Fatalf("want 'Not replaced': %+v", ms)
			}
		})
	}
}

// TestReplaceSkipAndExpiry change nothing.
func TestReplaceSkipAndExpiry(t *testing.T) {
	f := newReplaceFix(t)
	q := f.ask()
	f.tap(q.Code, "apply", owner)
	f.tap(q.Code, "skip", owner)
	if res := f.run(); res != ResSkipped {
		t.Fatalf("want skipped, got %s", res)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "Skipped by", "Nothing was changed") {
		t.Fatalf("%+v", ms)
	}
	f.unchanged()
	f.now = f.now.Add(2 * time.Minute)
	f.slash(owner)
	f.ask()
	f.now = f.now.Add(QuestionTTL)
	f.run()
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "Expired", "Nothing was changed") {
		t.Fatalf("%+v", ms)
	}
	f.unchanged()
}

// TestReplaceTapDenies: a tap of someone else, and the level signed.
func TestReplaceTapDenies(t *testing.T) {
	f := newReplaceFix(t)
	q := f.ask()
	f.tap(q.Code, "apply", helper)
	f.run()
	f.unchanged()
	f.tap(q.Code, "apply", owner)
	f.a.Level = config.LevelSigned
	f.run()
	f.unchanged()
}

// TestReplaceFails: a failed setup leaves the old config, the reply says
// so, and only /add asks again. When the file is not the old one, the
// reply does not claim it.
func TestReplaceFails(t *testing.T) {
	f := newReplaceFix(t)
	q := f.ask()
	f.runErr = errors.New("the setup of the recipe failed")
	f.tap(q.Code, "apply", owner)
	if res := f.run(); res != ResFailed {
		t.Fatalf("want failed, got %s", res)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "❌", "was not replaced", "the setup of the recipe failed", "Its old config is in place") {
		t.Fatalf("%+v", ms)
	}
	if b, _ := os.ReadFile(f.cfgPath()); string(b) != f.old() {
		t.Fatal("the config changed")
	}
	if l, err := (state.Dir{Path: filepath.Join(f.a.StateBase, name)}).Lock(false); err != nil {
		t.Fatalf("the lock of the instance is still taken: %v", err)
	} else {
		_ = l.Close()
	}
	if res := f.run(); res != ResNothing {
		t.Fatalf("the timer asked a failed replace again: %s", res)
	}
	f.now = f.now.Add(2 * time.Minute)
	f.slash(owner)
	q = f.ask()
	f.a.RunBootstrap = func(context.Context, *bootstrap.Options) error {
		f.write(f.cfgPath(), f.new())
		return errors.New("it could not be put back")
	}
	f.tap(q.Code, "apply", owner)
	f.run()
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "❌", "is not the old config", "pullgate doctor example-app") || has(ms[0], "in place") {
		t.Fatalf("%+v", ms)
	}
}

// kill runs the Apply of q with a bootstrap that does do, and then dies.
func (f *fix) kill(q spool.Message, do func()) {
	f.t.Helper()
	f.a.RunBootstrap = func(context.Context, *bootstrap.Options) error {
		do()
		panic("killed")
	}
	f.tap(q.Code, "apply", owner)
	func() {
		defer func() {
			if recover() == nil {
				f.t.Fatal("bootstrap did not run")
			}
		}()
		f.run()
	}()
	if f.state().Replacing == nil {
		f.t.Fatal("root does not know that a replace ran")
	}
	f.out()
}

// TestReplaceCutOff: pullgate add was killed in the middle of a replace.
// The next start puts the old config back when the new one was written,
// says so, and asks again.
func TestReplaceCutOff(t *testing.T) {
	newRecord := recipe.InstanceRecord{URL: recURL, Repo: "example-org/example-recipe", Version: "1.2.3", File: "x", SHA256: sum, Dir: "/x", Instance: "x"}
	oldRecord := recipe.InstanceRecord{URL: recURL, Repo: "example-org/old-recipe", Version: "1.0.0", File: "x", SHA256: strings.Repeat("1", 64), Dir: "/x", Instance: "x"}
	for what, c := range map[string]struct {
		do     func(f *fix)
		record string // NAME.recipe after it
	}{
		"before the write":   {func(*fix) {}, ""},
		"after the copy":     {func(f *fix) { f.write(f.cfgPath()+".bak-20261219-070000", f.old()) }, ""},
		"after the new file": {func(f *fix) { f.write(f.cfgPath()+".bak-20261219-070000", f.old()); f.write(f.cfgPath(), f.new()) }, ""},
		"after the record": {func(f *fix) {
			f.write(f.cfgPath()+".bak-20261219-070000", f.old())
			f.write(f.cfgPath(), f.new())
			f.write(recipe.RecordPath(f.etc, name), string(newRecord.Encode()))
		}, ""},
		"with an old record": {func(f *fix) {
			f.write(recipe.RecordPath(f.etc, name)+".bak-20261219-070000", string(oldRecord.Encode()))
			f.write(f.cfgPath()+".bak-20261219-070000", f.old())
			f.write(f.cfgPath(), f.new())
			f.write(recipe.RecordPath(f.etc, name), string(newRecord.Encode()))
		}, string(oldRecord.Encode())},
		"while it was put back": {func(f *fix) {
			f.write(f.cfgPath()+".bak-20261219-070000", f.old())
			f.write(recipe.RecordPath(f.etc, name), string(newRecord.Encode()))
		}, ""},
	} {
		t.Run(what, func(t *testing.T) {
			f := newReplaceFix(t)
			q := f.ask()
			f.kill(q, func() { c.do(f) })
			if res := f.run(); res != ResAsked {
				t.Fatalf("got %s", res)
			}
			if b, _ := os.ReadFile(f.cfgPath()); string(b) != f.old() {
				t.Fatalf("the old config is not back:\n%s", b)
			}
			if b, _ := os.ReadFile(recipe.RecordPath(f.etc, name)); string(b) != c.record {
				t.Fatalf("the record is:\n%s", b)
			}
			ms := f.out()
			if len(ms) != 2 || !has(ms[0], "was cut off", "Its old config is in place") || !has(ms[1], "• apply: <code>/usr/local/sbin/old-apply</code>") {
				t.Fatalf("%+v", ms)
			}
			if f.state().Replacing != nil {
				t.Fatal("the mark is left")
			}
		})
	}
}

// TestReplaceCutOffNotPutBack: after a kill, a config that someone
// changed, or an instance that already asked with the new config, stays,
// and the owner hears it; with a busy lock the next start looks again.
func TestReplaceCutOffNotPutBack(t *testing.T) {
	written := func(f *fix) {
		f.write(f.cfgPath()+".bak-20261219-070000", f.old())
		f.write(f.cfgPath(), f.new())
	}
	f := newReplaceFix(t)
	f.kill(f.ask(), func() { written(f); f.write(f.cfgPath(), f.new()+"# by hand\n") })
	f.run()
	if ms := f.out(); len(ms) == 0 || !has(ms[0], "neither the old nor the new", "pullgate doctor example-app") {
		t.Fatalf("%+v", ms)
	}
	if b, _ := os.ReadFile(f.cfgPath()); string(b) != f.new()+"# by hand\n" {
		t.Fatal("a change by hand was written over")
	}
	f = newReplaceFix(t)
	f.kill(f.ask(), func() { written(f); f.openQuestion() })
	f.run()
	if ms := f.out(); len(ms) == 0 || !has(ms[0], "It may run with the new config", "Nothing was put back") {
		t.Fatalf("%+v", ms)
	}
	if b, _ := os.ReadFile(f.cfgPath()); string(b) != f.new() {
		t.Fatal("the config was put back under an open question")
	}
	f = newReplaceFix(t)
	// The instance asked and the question is closed again, with the new
	// config.
	f.kill(f.ask(), func() {
		written(f)
		f.instState(func(_ state.Dir, st *state.State) { st.NextID++; st.Applied = "new" })
	})
	f.run()
	if ms := f.out(); len(ms) == 0 || !has(ms[0], "it asked a question since", "Nothing was put back") {
		t.Fatalf("%+v", ms)
	}
	if b, _ := os.ReadFile(f.cfgPath()); string(b) != f.new() {
		t.Fatal("the config was put back after the instance worked with the new one")
	}
	// Killed before the write, and asked since with the old config: the
	// owner hears that it is in place.
	f = newReplaceFix(t)
	f.kill(f.ask(), func() { f.openQuestion() })
	f.run()
	if ms := f.out(); len(ms) == 0 || !has(ms[0], "Its old config is in place") {
		t.Fatalf("%+v", ms)
	}
	// Root removed the instance: that does not hold up every replace.
	f = newReplaceFix(t)
	f.kill(f.ask(), func() { written(f) })
	if err := os.RemoveAll(filepath.Join(f.a.StateBase, name)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.cfgPath()); err != nil {
		t.Fatal(err)
	}
	f.run()
	if ms := f.out(); len(ms) == 0 || !has(ms[0], "Its lock cannot be taken", "Nothing was put back") || f.state().Replacing != nil {
		t.Fatalf("%+v", ms)
	}
	f = newReplaceFix(t)
	f.kill(f.ask(), func() { written(f) })
	l, err := state.Dir{Path: filepath.Join(f.a.StateBase, name)}.Lock(false)
	if err != nil {
		t.Fatal(err)
	}
	if res := f.run(); res != ResNothing || f.state().Replacing == nil {
		t.Fatalf("got %s", res)
	}
	_ = l.Close()
	f.run()
	if b, _ := os.ReadFile(f.cfgPath()); string(b) != f.old() {
		t.Fatal("the old config is not back")
	}
}

// TestReplaceStateNotSaved: when root cannot save that the replace ended,
// the owner hears no ✅, the request stays, and the next start puts the
// old config back and asks again.
func TestReplaceStateNotSaved(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes in every folder")
	}
	f := newReplaceFix(t)
	q := f.ask()
	run := f.a.RunBootstrap
	f.a.RunBootstrap = func(ctx context.Context, o *bootstrap.Options) error {
		err := run(ctx, o)
		if cerr := os.Chmod(f.a.Dir(), 0o500); cerr != nil {
			t.Error(cerr)
		}
		return err
	}
	f.tap(q.Code, "apply", owner)
	_, err := f.a.Run(context.Background())
	if cerr := os.Chmod(f.a.Dir(), 0o700); cerr != nil {
		t.Fatal(cerr)
	}
	if err == nil {
		t.Fatal("no error")
	}
	if ms := f.out(); len(ms) != 0 {
		t.Fatalf("the owner heard: %+v", ms)
	}
	if res := f.run(); res != ResAsked {
		t.Fatalf("got %s", res)
	}
	if b, _ := os.ReadFile(f.cfgPath()); string(b) != f.old() {
		t.Fatal("the old config is not back")
	}
	if ms := f.out(); len(ms) != 2 || !has(ms[0], "was cut off", "Its old config is in place") {
		t.Fatalf("%+v", ms)
	}
}

// TestReplaceAfterACutOffOfAnother: the record of a replace that was cut
// off is not lost: no other replace is asked or applied before it ended.
func TestReplaceAfterACutOffOfAnother(t *testing.T) {
	other := func(f *fix) *os.File {
		d := state.Dir{Path: filepath.Join(f.a.StateBase, "other")}
		if err := d.Ensure(); err != nil {
			t.Fatal(err)
		}
		l, err := d.Lock(false)
		if err != nil {
			t.Fatal(err)
		}
		st := f.state()
		st.Replacing = &Replacing{Name: "other", ConfigSum: "a", NewSum: "b"}
		if err := f.a.save(st); err != nil {
			t.Fatal(err)
		}
		return l
	}
	check := func(f *fix) {
		t.Helper()
		if r := f.state().Replacing; r == nil || r.Name != "other" {
			t.Fatalf("the record is lost: %+v", r)
		}
		if ms := f.out(); len(ms) != 1 || !has(ms[0], "the replace of other was cut off") {
			t.Fatalf("%+v", ms)
		}
		f.unchanged()
	}
	f := newReplaceFix(t)
	q := f.ask()
	l := other(f)
	f.tap(q.Code, "apply", owner)
	if res := f.run(); res != ResWaits {
		t.Fatalf("apply: %s", res)
	}
	check(f)
	_ = l.Close()

	f = newReplaceFix(t)
	if err := f.a.ensure(); err != nil {
		t.Fatal(err)
	}
	l = other(f)
	if res := f.run(); res != ResNothing {
		t.Fatalf("ask: %s", res)
	}
	check(f)
	_ = l.Close()
}

// TestReplaceOldCodes: the code of a question that a newer one closed is
// gone before the setup and the new config.
func TestReplaceOldCodes(t *testing.T) {
	f := newReplaceFix(t)
	q := f.ask()
	f.instState(func(_ state.Dir, st *state.State) {
		st.Questions = []state.Question{
			{ID: 1, Code: "x", SHA: "a", Asked: f.now, Expires: f.now.Add(time.Hour)},
			{ID: 2, Code: "y", SHA: "b", Open: true, Asked: f.now.Add(-2 * time.Hour), Expires: f.now.Add(-time.Hour)},
		}
		st.SetMark("b", state.MarkAsked, f.now)
	})
	f.kill(q, func() {
		f.instState(func(_ state.Dir, st *state.State) {
			if len(st.Questions) != 0 || st.Marks["b"].Mark != state.MarkExpired {
				t.Errorf("old questions are there at the setup: %+v", st)
			}
		})
	})
}

// TestShow: values that may be a secret are not in the question.
func TestShow(t *testing.T) {
	for _, args := range [][]any{
		{"/x", "--token", "SECRET"}, {"/x", "--token", "/SECRET"}, {"/x", "-token", "SECRET"}, {"/x", "-token=SECRET"},
		{"/x", "--api-key=SECRET"}, {"/x", "-passwordSECRET"}, {"/x", "--header", "Authorization: Basic SECRET"},
		{"/x", "https://user:SECRET@example.com/"}, {"/x", "PASSWORD=SECRET"}, {"/x", "/notify?token=SECRET"}, {"/x", "--pwd", "SECRET"},
	} {
		if s := show("commands.apply", args, 160); strings.Contains(s, "SECRET") || !strings.Contains(s, "/x") {
			t.Errorf("%v: %s", args, s)
		}
	}
	if s := show("commands.apply", []any{"/x", "/etc/app.token", "--fast", "y"}, 160); s != "<code>/x /etc/app.token --fast y</code>" {
		t.Error(s)
	}
}

// TestReplaceWaits: with an open question, an apply, or a state that
// cannot be read, nothing is asked; the owner hears it once, and the
// question comes when the instance is free.
func TestReplaceWaits(t *testing.T) {
	for what, do := range map[string]func(f *fix){
		"an open question": (*fix).openQuestion,
		"an apply": func(f *fix) {
			f.instState(func(_ state.Dir, st *state.State) {
				st.InProgress = &state.InProgress{Phase: state.PhaseApply, SHA: "a"}
			})
		},
		"a reboot": func(f *fix) {
			f.instState(func(_ state.Dir, st *state.State) {
				st.InProgress = &state.InProgress{Phase: state.PhaseBoot, SHA: "a"}
			})
		},
		"a broken state": func(f *fix) {
			f.instState(func(state.Dir, *state.State) {})
			f.write(filepath.Join(f.a.StateBase, name, "state.json"), "x")
		},
	} {
		t.Run(what, func(t *testing.T) {
			f := newReplaceFix(t)
			do(f)
			if res := f.run(); res != ResNothing {
				t.Fatalf("got %s", res)
			}
			if ms := f.out(); len(ms) != 1 || !has(ms[0], "⏳", "waits") {
				t.Fatalf("%+v", ms)
			}
			f.run()
			if ms := f.out(); len(ms) != 0 {
				t.Fatalf("told again: %+v", ms)
			}
			f.now = f.now.Add(2 * time.Minute)
			f.slash(owner)
			f.run()
			if ms := f.out(); len(ms) != 1 || !has(ms[0], "waits") {
				t.Fatalf("/add got no answer: %+v", ms)
			}
			f.unchanged()
			if f.preflight != 0 {
				t.Fatal("the recipe was fetched")
			}
			_ = os.Remove(filepath.Join(f.a.StateBase, name, "state.json"))
			f.ask()
			if len(f.state().Waiting) != 0 {
				t.Fatal("the mark is left")
			}
		})
	}
	// An open question whose time is over does not count.
	f := newReplaceFix(t)
	f.openQuestion()
	f.now = f.now.Add(13 * time.Hour)
	f.ask()
}

// TestReplaceBusyAtTheTap: a question or a run that came after the
// question of the replace: Apply changes nothing, and it is asked again
// later.
func TestReplaceBusyAtTheTap(t *testing.T) {
	f := newReplaceFix(t)
	q := f.ask()
	f.openQuestion()
	f.tap(q.Code, "apply", owner)
	if res := f.run(); res != ResWaits {
		t.Fatalf("got %s", res)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "Not replaced yet", "open question", "Nothing was changed") {
		t.Fatalf("%+v", ms)
	}
	f.unchanged()
	_ = os.Remove(filepath.Join(f.a.StateBase, name, "state.json"))
	q = f.ask()
	l, err := state.Dir{Path: filepath.Join(f.a.StateBase, name)}.Lock(false)
	if err != nil {
		t.Fatal(err)
	}
	f.tap(q.Code, "apply", owner)
	res, err := f.a.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ms := f.out()
	if len(ms) != 1 || !has(ms[0], "Not replaced yet", "holds its lock") {
		t.Fatalf("%s %+v", res, ms)
	}
	f.unchanged()
	_ = l.Close()
}

// TestReplaceFromTheChat: /add with fields never replaces, also when the
// opt-in is on and the project is allowed.
func TestReplaceFromTheChat(t *testing.T) {
	f := newReplaceFix(t)
	if err := os.Remove(filepath.Join(f.etc, "add", name+".toml")); err != nil {
		t.Fatal(err)
	}
	f.optIn()
	f.fields(owner, replaceReq)
	if res := f.run(); res != ResNothing {
		t.Fatalf("got %s", res)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "❌ Not taken", "may not set replace") {
		t.Fatalf("%+v", ms)
	}
	f.unchanged()
	// Also not when the file is in root's folder of the chat already.
	if err := os.MkdirAll(f.a.TelegramDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	f.write(filepath.Join(f.a.TelegramDir(), name+".toml"), replaceReq)
	if res := f.run(); res != ResFailed {
		t.Fatalf("got %s", res)
	}
	f.unchanged()
}
