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
	"github.com/code6x/pullgate/internal/hostconfig"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// hostConfigMain is pullgate host-config for the tests: the test binary,
// started by a script as the four commands. PG_BASE has the fake host.
// The file "doctor" there has the problems of doctor when it is run with a
// new baseline; "hang" stops the apply before it runs.
func hostConfigMain(args []string) int {
	base := os.Getenv("PG_BASE")
	c := &hostconfig.Cmd{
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
		return c.Health()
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
	f := &configFix{fixture: newFixture(t, "", ""), files: map[string]string{}}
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
			f.push("another branch", "listener.toml", "update = true", "update = true\nreboot = true")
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
		})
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
func TestConfigInstanceDoesNotAsk(t *testing.T) {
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
