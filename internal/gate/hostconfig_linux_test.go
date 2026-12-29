package gate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/config/configtest"
	"github.com/code6x/pullgate/internal/hostconfig"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/testgit"
)

// hostConfigMain is pullgate host-config for the tests: the test binary,
// started by a script as the four commands. PG_BASE has the fake host.
// The file "doctor" there has the problems of doctor when it is run with a
// new baseline; "hang" stops the apply before it runs. "health" makes the
// health command fail, "health-hang" stops it, "health-wait" stops it until
// "go-on" is there and then makes it fail, and "health-edit" is an edit of
// root just before it.
func hostConfigMain(args []string) int {
	base := os.Getenv("PG_BASE")
	self, _ := os.Stat(filepath.Join(base, "bin", "pullgate"))
	c := &hostconfig.Cmd{
		Self:   self,
		Host:   hostconfig.Host{Etc: filepath.Join(base, "etc"), State: filepath.Join(base, "state"), UID: uint32(os.Geteuid()), Now: time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)},
		Getenv: os.Getenv, Out: os.Stdout, //nolint:forbidigo // this is a program here
		Systemctl: fakeSystemctl(base),
		Doctor: func(_ context.Context, baseline map[string]string, out io.Writer) int {
			if baseline == nil {
				return 0
			}
			if _, err := os.Stat(filepath.Join(base, "ctrl", "hang")); err == nil {
				time.Sleep(time.Minute)
			}
			b, err := os.ReadFile(filepath.Join(base, "ctrl", "doctor"))
			if err != nil {
				return 0
			}
			_, _ = fmt.Fprintf(out, "PROBLEM  %s\n", b)
			return 1
		},
	}
	switch args[len(args)-1] {
	case "check":
		return c.Check()
	case "summary":
		return c.Summary()
	case "apply":
		return c.Apply(context.Background())
	case "health":
		there := func(n string) bool { _, err := os.Stat(filepath.Join(base, "ctrl", n)); return err == nil }
		switch {
		case there("health"):
			return 1
		case there("health-wait"):
			// The health of another program: the new files are there, the
			// locks of the other instances are free, and the journal waits.
			if os.WriteFile(filepath.Join(base, "ctrl", "waits"), nil, 0o600) != nil {
				return 70
			}
			for !there("go-on") {
				time.Sleep(10 * time.Millisecond)
			}
			return 1
		case there("health-hang"):
			time.Sleep(time.Minute)
		case there("health-edit"):
			p := filepath.Join(c.Host.Etc, "other.toml")
			b, err := os.ReadFile(p)
			if err == nil {
				err = os.WriteFile(p, append(b, "# by hand\n"...), 0o600)
			}
			if err != nil {
				return 70
			}
		}
		return c.Health(context.Background())
	}
	return 64
}

func fakeSystemctl(base string) hostconfig.Systemctl {
	return func(_ context.Context, args ...string) (string, error) {
		f, err := os.OpenFile(filepath.Join(base, "ctrl", "systemctl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return "", err
		}
		_, err = fmt.Fprintln(f, strings.Join(args, " "))
		return "", errors.Join(err, f.Close())
	}
}

type configFix struct {
	*fixture
	files map[string]string // the folder of the commit
}

// newConfigFix is a host whose instance config-repo is the config instance,
// next to one instance other. The repo has the folder of the host.
func newConfigFix(t *testing.T) *configFix {
	t.Helper()
	t.Cleanup(configtest.ConfigInstance())
	f := &configFix{fixture: newFixtureIn(t, testgit.PlainDir(t), testgit.NewAt(t, testgit.PlainDir(t)), name, "", "", ""), files: map[string]string{}}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f.script("pullgate", fmt.Sprintf("PG_HOSTCONFIG=1 PG_BASE=%q exec %q \"$@\"\n", f.base, exe))
	prog := filepath.Join(f.base, "bin", "pullgate")
	b, err := os.ReadFile(filepath.Join(f.cfg, name+".toml"))
	if err != nil {
		t.Fatal(err)
	}
	other := string(b)
	own := other
	for _, k := range []string{"check", "summary", "apply", "health"} {
		own = strings.Replace(own, fmt.Sprintf("%s = [%q]", k, filepath.Join(f.base, "bin", k+".sh")), fmt.Sprintf("%s = [%q, \"host-config\", %q]", k, prog, k), 1)
	}
	own = strings.Replace(own, "[commands]", "[commands]\nsummary_required = true\napply_timeout = \"20s\"", 1)
	own = strings.Replace(own, `branch = "main"`, "branch = \"main\"\ndir = \"pullgate\"", 1)
	own = "mode = \"ask\"\non_failure = \"pause\"\n" + own + "\n[config]\n"
	f.files["listener.toml"] = fmt.Sprintf(`instances = [%q, "other"]
[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
[channel.settings]
chat_id = 111
[[approver]]
name = "owner"
channel = "telegram"
id = %q
update = true
[updates]
listener_user = %q
`, name, fixtureApprover, f.env.Cfg.Listener.User)
	f.files["plugins.toml"] = fmt.Sprintf("[[plugin]]\nid = \"code6x.pullgate/channel-telegram\"\npath = \"/usr/local/lib/channel-telegram\"\nversion = \"1.0.0\"\nsha256 = %q\ntype = \"channel\"\nuser = %q\n", strings.Repeat("0", 64), f.env.Cfg.Listener.User)
	f.files[name+".toml"], f.files["other.toml"] = own, other
	for n, s := range f.files {
		if err := os.WriteFile(filepath.Join(f.cfg, n), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.setup = func(e *Env) {
		e.RestoreConfig = func(ctx context.Context) error {
			return hostconfig.Restore(ctx, e.configHost(), fakeSystemctl(f.base), func(string, ...any) {})
		}
	}
	f.load()
	return f
}

func (f *configFix) push(subject, file, old, new string) string {
	f.t.Helper()
	if !strings.Contains(f.files[file], old) {
		f.t.Fatalf("%s has no %q", file, old)
	}
	f.files[file] = strings.Replace(f.files[file], old, new, 1)
	files := map[string]string{}
	for n, s := range f.files {
		files["pullgate/"+n] = s
	}
	return f.r.Commit(subject, files)
}

func (f *configFix) host(n string) string {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.cfg, n))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

// The whole way: nothing to do, a question that shows each change, a tap,
// and the new config on the host.
func TestConfigInstanceApplies(t *testing.T) {
	f := newConfigFix(t)
	f.push("the folder of the host", "other.toml", "", "")
	if r := f.run(); r == Sent {
		t.Fatalf("asked, but nothing differs: %s", f.ask().Text)
	}
	f.outbox()
	f.push("watch more", "other.toml", `paths = ["policy/**"]`, `paths = ["policy/**", "more/**"]`)
	f.push("another folder", "other.toml", `branch = "main"`, `branch = "next"`)
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	q := f.ask()
	for _, w := range []string{
		"⚠ <code>GATE other.toml: repo.branch: &#34;main&#34; → &#34;next&#34;</code>",
		"⚠ <code>GATE other.toml: watch.paths: ",
	} {
		if !strings.Contains(q.Text, w) {
			t.Fatalf("the question has no %s:\n%s", w, q.Text)
		}
	}
	if f.host("other.toml") == f.files["other.toml"] {
		t.Fatal("written before the tap")
	}
	f.tap(q.Code, "apply")
	if r := f.apply(); r != Applied {
		t.Fatalf("apply: %s\n%v", r, f.outbox())
	}
	if f.host("other.toml") != f.files["other.toml"] {
		t.Fatal("not written")
	}
	if s := f.read("systemctl"); s != "" {
		t.Fatalf("a restart for the config of one instance: %s", s)
	}
}

// Doctor finds a problem, or the apply is killed at its timeout: the old
// config is back, and the commit is held.
func TestConfigInstanceRollsBack(t *testing.T) {
	for _, why := range []string{"doctor", "hang"} {
		t.Run(why, func(t *testing.T) {
			f := newConfigFix(t)
			if why == "hang" {
				f.setTimeout("2s")
			}
			old, oldListener := f.host("other.toml"), f.host("listener.toml")
			f.push("another branch", "listener.toml", `name = "owner"`, "name = \"owner\" # the owner")
			f.push("another branch", "other.toml", `branch = "main"`, `branch = "next"`)
			if r := f.run(); r != Sent {
				t.Fatalf("run: %s %v", r, f.outbox())
			}
			f.tap(f.ask().Code, "apply")
			if err := os.WriteFile(filepath.Join(f.ctrl, why), []byte("the listener does not run"), 0o600); err != nil {
				t.Fatal(err)
			}
			if r := f.apply(); r == Applied {
				t.Fatal("applied")
			}
			if f.host("other.toml") != old || f.host("listener.toml") != oldListener {
				t.Fatal("the old config is not back")
			}
			if n, err := state.ConfigJournal(filepath.Join(f.base, "state")); n != "" || err != nil {
				t.Fatalf("journal %q %v", n, err)
			}
			if s := f.read("systemctl"); strings.Count(s, "restart pullgate-listen.service") != 2 {
				t.Fatalf("the listener starts with the new and again with the old config: %s", s)
			}
			if st := f.state(); st.Applied != "" || st.InProgress != nil {
				t.Fatalf("state %+v", st)
			}
			// Only a killed apply leaves the restore to pullgate apply.
			if got := contains(f.outbox(), "the old config of the host is back"); got != (why == "hang") {
				t.Fatalf("the message says that pullgate put it back: %v: %v", got, f.outbox())
			}
		})
	}
}

// The apply is good and the health command after it fails or is killed: the
// commit is held, so nothing of it stays on the host. An edit of root stays.
func TestConfigInstanceHealthFails(t *testing.T) {
	for _, why := range []string{"health", "health-hang", "health-edit"} {
		t.Run(why, func(t *testing.T) {
			f := newConfigFix(t)
			if why == "health-hang" {
				f.setTimeout("8s") // also for the good apply before it
			}
			old, oldListener := f.host("other.toml"), f.host("listener.toml")
			f.push("another branch", "listener.toml", `name = "owner"`, "name = \"owner\" # the owner")
			sha := f.push("another branch", "other.toml", `branch = "main"`, `branch = "next"`)
			if r := f.run(); r != Sent {
				t.Fatalf("run: %s %v", r, f.outbox())
			}
			f.tap(f.ask().Code, "apply")
			f.touch(why)
			if r := f.apply(); r != Held {
				t.Fatalf("apply: %s", r)
			}
			if why == "health-edit" {
				old = f.files["other.toml"] + "# by hand\n"
			}
			if f.host("listener.toml") != oldListener || f.host("other.toml") != old {
				t.Fatalf("not the old config:\n%s\n%s", f.host("listener.toml"), f.host("other.toml"))
			}
			if n, err := state.ConfigJournal(filepath.Join(f.base, "state")); n != "" || err != nil {
				t.Fatalf("journal %q %v", n, err)
			}
			if st := f.state(); st.Applied != "" || st.Held != sha || st.InProgress != nil {
				t.Fatalf("state %+v", st)
			}
			if s := f.read("systemctl"); strings.Count(s, "restart pullgate-listen.service") != 2 {
				t.Fatalf("the listener starts with the new and again with the old config: %s", s)
			}
			if ms := f.outbox(); !contains(ms, "the old config of the host is back") {
				t.Fatalf("no message: %v", ms)
			}
		})
	}
}

// A commit of another instance that failed before, and that waits for its
// next try when the config changes: the count of its tries stays, so it gets
// no more tries than max_failed_tries.
func TestConfigInstanceKeepsTheTries(t *testing.T) {
	f := newConfigFix(t)
	r := testgit.NewAt(t, testgit.PlainDir(t))
	other := strings.Replace(f.files["other.toml"], f.r.Bare, r.Bare, 1)
	other = "mode = \"auto\"\non_failure = \"rollback\"\n" + other + "\n[limits]\nmax_failed_tries = 2\n"
	f.files["other.toml"] = other
	if err := os.WriteFile(filepath.Join(f.cfg, "other.toml"), []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	o := &fixture{t: t, r: r, base: f.base, ctrl: f.ctrl, cfg: f.cfg, now: f.now, name: "other"}
	o.load()
	try := func(want Result) {
		t.Helper()
		if r := o.run(); r != AutoQueued {
			t.Fatalf("run: %s", r)
		}
		if r := o.apply(); r != want {
			t.Fatalf("apply: %s", r)
		}
	}
	o.commit("one", "one", nil)
	try(Applied)
	o.commit("bad", "two", map[string]string{"fail-apply": "1"})
	try(RolledBack)
	if r := o.run(); r != AutoQueued {
		t.Fatalf("run: %s", r)
	}
	f.push("a longer apply", "other.toml", "[commands]", "[commands]\napply_timeout = \"10m\"")
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s %v", r, f.outbox())
	}
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r != Applied {
		t.Fatalf("apply: %s %v", r, f.outbox())
	}
	o.load()
	try(RolledBack)
	if r := o.run(); r != Nothing {
		t.Fatalf("two failed tries are the most: %s", r)
	}
}

// otherRepo gives the instance other its own repo, and returns it. top is
// what its config starts with. The config instance may turn it to auto.
func (f *configFix) otherRepo(top string) *fixture {
	f.t.Helper()
	r := testgit.NewAt(f.t, testgit.PlainDir(f.t))
	f.files["other.toml"] = top + strings.Replace(f.files["other.toml"], f.r.Bare, r.Bare, 1)
	f.files[name+".toml"] = strings.Replace(f.files[name+".toml"], "[config]\n", "[config]\nallow_auto = [\"other\"]\n", 1)
	for _, n := range []string{"other.toml", name + ".toml"} {
		if err := os.WriteFile(filepath.Join(f.cfg, n), []byte(f.files[n]), 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	f.load()
	o := &fixture{t: f.t, r: r, base: f.base, ctrl: f.ctrl, cfg: f.cfg, now: f.now, name: "other"}
	o.load()
	return o
}

// duringHealth applies the open question, whose health fails, and calls fn
// while the new files are there and can still go away.
func (f *configFix) duringHealth(fn func()) {
	f.t.Helper()
	f.tap(f.ask().Code, "apply")
	f.touch("health-wait")
	done := make(chan error, 1)
	go func() {
		r, err := f.env.Apply(context.Background())
		if err == nil && r != Held {
			err = fmt.Errorf("apply: %s, want held", r)
		}
		done <- err
	}()
	for {
		if _, err := os.Stat(filepath.Join(f.ctrl, "waits")); err == nil {
			break
		}
		select {
		case err := <-done:
			f.t.Fatalf("the apply ended before its health: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	func() {
		defer f.touch("go-on") // also when fn ends the test
		fn()
	}()
	if err := <-done; err != nil {
		f.t.Fatal(err)
	}
	if n, err := state.ConfigJournal(filepath.Join(f.base, "state")); n != "" || err != nil {
		f.t.Fatalf("journal %q %v", n, err)
	}
}

// A start of another instance reads its config while a change of the config
// waits for its health, and the change is put back: nothing of the new config
// counts. No commit is applied with no tap because the mode was auto for a
// moment.
func TestConfigInstanceNotDoneYet(t *testing.T) {
	f := newConfigFix(t)
	o := f.otherRepo("mode = \"ask\"\n")
	o.commit("one", "one", nil)
	f.push("no tap for other", "other.toml", `mode = "ask"`, `mode = "auto"`)
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s %v", r, f.outbox())
	}
	var during Result
	f.duringHealth(func() {
		o.load()
		if o.env.Cfg.Mode != config.ModeAuto {
			t.Fatalf("the new config is not there: %s", o.env.Cfg.Mode)
		}
		during = o.run()
	})
	o.load()
	if o.env.Cfg.Mode != config.ModeAsk {
		t.Fatalf("the old config is not back: %s", o.env.Cfg.Mode)
	}
	if r := o.apply(); r != Nothing || o.read("log") != "" {
		t.Errorf("applied with no tap: %s %s", r, o.read("log"))
	}
	if during != Busy {
		t.Errorf("the run during the change: %s, want busy", during)
	}
	if r := o.run(); r != Sent {
		t.Fatalf("run after the change: %s", r)
	}
	o.ask()
}

// A start of another instance has the config of a change that is not done,
// and gets the lock of its instance only after the change is put back. Or it
// has the old config, and gets it while the change is not done.
func TestConfigInstanceLateLock(t *testing.T) {
	f := newConfigFix(t)
	o := f.otherRepo("mode = \"ask\"\n")
	o.commit("one", "one", nil)
	if r := o.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	code := o.ask().Code
	f.push("no tap for other", "other.toml", `mode = "ask"`, `mode = "auto"`)
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s %v", r, f.outbox())
	}
	old, oldEnv := "", o.env
	f.duringHealth(func() {
		o.tap(code, "apply")
		if r, err := oldEnv.Apply(context.Background()); r != Busy || err != nil {
			old = fmt.Sprintf("%s %v", r, err)
		}
		o.load()
	})
	if old != "" {
		t.Errorf("the start with the old config, during the change: %s, want busy", old)
	}
	if r := o.run(); r != Busy {
		t.Errorf("run with the config that went away: %s", r)
	}
	if r := o.apply(); r != Busy || !o.env.Spool.HasInbox() || o.read("log") != "" {
		t.Errorf("apply with the config that went away: %s %s", r, o.read("log"))
	}
}

// Nobody can read who made the journal: no instance goes on.
func TestConfigInstanceBadJournal(t *testing.T) {
	f := newConfigFix(t)
	f.script("drift.sh", "echo ran >> "+f.ctrl+"/drift\n")
	f.files["other.toml"] = strings.Replace(f.files["other.toml"], "[commands]", fmt.Sprintf("[commands]\ndrift = [%q]", filepath.Join(f.base, "bin", "drift.sh")), 1)
	o := f.otherRepo("mode = \"auto\"\n")
	o.commit("one", "one", nil)
	if r := o.run(); r != AutoQueued {
		t.Fatalf("run: %s", r)
	}
	j := state.ConfigJournalFile(filepath.Join(f.base, "state"))
	if err := errors.Join(os.MkdirAll(filepath.Dir(j), 0o700), os.WriteFile(j, []byte("{"), 0o600)); err != nil {
		t.Fatal(err)
	}
	if r := o.apply(); r != Busy {
		t.Fatalf("apply: %s", r)
	}
	if r, err := o.env.Drift(context.Background()); r != Busy || err != nil || o.read("drift") != "" {
		t.Fatalf("drift: %s %v", r, err)
	}
	if err := os.Remove(j); err != nil {
		t.Fatal(err)
	}
	if r := o.apply(); r != Applied {
		t.Fatalf("apply: %s", r)
	}
}

// A host with no config instance: a run and an apply never wait for the lock
// of the updates. Somebody holds it here for the whole test.
func TestNoWaitForTheUpdates(t *testing.T) {
	f := newFixture(t, "", "")
	d := state.Dir{Path: filepath.Join(f.base, "state", state.UpdateLock)}
	if err := os.Mkdir(d.Path, 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := d.Lock(false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	f.applyNew("one")
}

// The auto approval waits when the mode goes back to ask: it does not count
// any more, and the commit is asked.
func TestAutoApprovalNeedsAutoMode(t *testing.T) {
	f := newFixture(t, "mode = \"auto\"", "")
	f.commit("one", "one", nil)
	if r := f.run(); r != AutoQueued {
		t.Fatalf("run: %s", r)
	}
	p := filepath.Join(f.cfg, f.name+".toml")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(strings.Replace(string(b), `mode = "auto"`, `mode = "ask"`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	f.load()
	if r := f.apply(); r != Ignored || f.read("log") != "" {
		t.Fatalf("applied with no tap: %s %s", r, f.read("log"))
	}
	if st := f.state(); len(st.Questions) != 0 || st.InProgress != nil || st.Applied != "" {
		t.Fatalf("state %+v", st)
	}
	if ms := f.outbox(); !contains(ms, "is not in mode = &#34;auto&#34; any more") {
		t.Fatalf("no message: %v", ms)
	}
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r != Applied {
		t.Fatalf("apply: %s", r)
	}
}

func (f *configFix) setTimeout(d string) {
	f.t.Helper()
	s := strings.Replace(f.files[name+".toml"], `apply_timeout = "20s"`, `apply_timeout = "`+d+`"`, 1)
	f.files[name+".toml"] = s
	if err := os.WriteFile(filepath.Join(f.cfg, name+".toml"), []byte(s), 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.load()
}

// The host changes between the question and the tap: nothing is applied,
// and the next run asks with the host as it is.
func TestConfigInstanceAsksAgain(t *testing.T) {
	f := newConfigFix(t)
	f.push("another branch", "other.toml", `branch = "main"`, `branch = "next"`)
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	q := f.ask()
	changed := strings.Replace(f.host("other.toml"), "example-host", "other-host", 1)
	if err := os.WriteFile(filepath.Join(f.cfg, "other.toml"), []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	f.tap(q.Code, "apply")
	if _, err := f.env.Apply(context.Background()); err == nil || !strings.Contains(err.Error(), "changed after the question") {
		t.Fatalf("got %v", err)
	}
	if f.host("other.toml") != changed || f.state().InProgress != nil {
		t.Fatal("something was applied")
	}
	if ms := f.outbox(); !contains(ms, "Nothing was applied") {
		t.Fatalf("no message: %v", ms)
	}
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	if q := f.ask(); !strings.Contains(q.Text, "other-host") {
		t.Fatalf("the new question:\n%s", q.Text)
	}
}

// A refused change, and a summary that lies, ask nothing.
func TestConfigInstanceRefuses(t *testing.T) {
	refused := func(f *configFix, want string) {
		t.Helper()
		r := f.run()
		ms := f.outbox()
		for _, m := range ms {
			if m.Kind == spool.KindAsk {
				t.Fatalf("asked:\n%s", m.Text)
			}
		}
		if r != CheckFailed || !contains(ms, want) {
			t.Fatalf("run: %s %v, want %q", r, ms, want)
		}
	}
	f := newConfigFix(t)
	f.push("auto", "other.toml", "host = ", "mode = \"auto\"\nhost = ")
	refused(f, "no tap")

	// Root looks itself that each change is whole in the question.
	f = newConfigFix(t)
	prog := filepath.Join(f.base, "bin", "pullgate")
	b, err := os.ReadFile(prog)
	if err != nil {
		t.Fatal(err)
	}
	lie := "#!/bin/sh\nif [ \"$2\" = summary ]; then echo 'WARN: %s'; exit 0; fi\n" + strings.TrimPrefix(string(b), "#!/bin/sh\n")
	if err := os.WriteFile(prog, []byte(fmt.Sprintf(lie, strings.Repeat("x", 500))), 0o700); err != nil {
		t.Fatal(err)
	}
	f.push("another branch", "other.toml", `branch = "main"`, `branch = "next"`)
	refused(f, "cannot show all of its changes whole")

	// A short lie is asked, and root's apply does nothing with it.
	if err := os.WriteFile(prog, []byte(fmt.Sprintf(lie, "GATE nothing special")), 0o700); err != nil {
		t.Fatal(err)
	}
	f.push("one more", "other.toml", `branch = "next"`, `branch = "third"`)
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	old := f.host("other.toml")
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r == Applied || f.host("other.toml") != old {
		t.Fatalf("applied what the question did not show: %s", r)
	}
}

// listener.toml says who may approve: a start that read an older one is
// busy.
func TestConfigChangedLooksAtTheListener(t *testing.T) {
	f := newConfigFix(t)
	l, err := config.LoadListenerForUpdate(filepath.Join(f.cfg, "listener.toml"), uint32(os.Geteuid()))
	if err != nil {
		t.Fatal(err)
	}
	f.env.listener = l
	if f.env.configChanged() {
		t.Fatal("nothing changed")
	}
	if err := os.WriteFile(filepath.Join(f.cfg, "listener.toml"), []byte(f.files["listener.toml"]+"\n# x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !f.env.configChanged() {
		t.Fatal("listener.toml changed")
	}
}

// A start that found no listener.toml is busy when the file is there under
// the lock, also when it cannot be read: it says who may approve and pause.
func TestConfigChangedSeesANewListener(t *testing.T) {
	f := newConfigFix(t)
	path := filepath.Join(f.cfg, "listener.toml")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	f.env.listener, f.env.NoListener = nil, path
	if f.env.configChanged() {
		t.Fatal("there is still no listener.toml")
	}
	for name, make := range map[string]func() error{
		"a file":            func() error { return os.WriteFile(path, []byte("broken"), 0o600) },
		"a link to nowhere": func() error { return os.Symlink(path+".gone", path) },
	} {
		if err := make(); err != nil {
			t.Fatal(err)
		}
		if !f.env.configChanged() {
			t.Errorf("%s appeared, and the start went on", name)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}
