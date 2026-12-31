package add

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/bootstrap"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/testgit"
)

const (
	owner  = "111"
	helper = "333" // an approver without update = true
	name   = "example-app"
	sum    = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	recURL = "https://github.com/example-org/example-recipe/releases/download/v1.2.3/example-recipe_1.2.3_recipe.tar.gz"
)

func TestMain(m *testing.M) {
	syscall.Umask(0o077)
	os.Exit(m.Run())
}

type fix struct {
	t         *testing.T
	a         *Adder
	sp        spool.Dirs
	dir, etc  string
	now       time.Time
	preflight int
	preErr    error
	runs      []*bootstrap.Options
	runErr    error
}

func newFix(t *testing.T) *fix {
	t.Helper()
	d := testgit.PrivateDir(t)
	f := &fix{t: t, dir: d, etc: filepath.Join(d, "etc"), now: time.Date(2026, 12, 19, 7, 0, 0, 0, time.UTC)}
	for _, p := range []string{"state", "spool", "etc", "etc/add", "bin"} {
		if err := os.Mkdir(filepath.Join(d, p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	keygen := filepath.Join(d, "bin", "ssh-keygen")
	// A fake ssh-keygen: the file after -f, and its .pub.
	// With -y: a public line made from the second line of the key.
	script := `#!/bin/sh
for a; do [ "$a" = -y ] && y=1; done
while [ $# -gt 1 ]; do shift; done
if [ -n "$y" ]; then printf 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample%s pullgate\n' "$(sed -n 2p "$1")"; exit 0; fi
printf -- '-----BEGIN OPENSSH PRIVATE KEY-----\nMADE\n' >"$1"
printf 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleMADE pullgate-example-app\n' >"$1.pub"
`
	if err := os.WriteFile(keygen, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	f.sp = spool.Dirs{Base: filepath.Join(d, "spool"), Name: spool.AddName}
	own := spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}
	cfg := &config.Listener{Instances: []string{"config-repo"}, SpoolDir: f.sp.Base,
		Channels: []config.Channel{{Name: "telegram", Plugin: config.ChannelTelegram}},
		Approvers: []config.Approver{
			{Name: "owner", Channel: "telegram", ID: owner, Update: true},
			{Name: "helper", Channel: "telegram", ID: helper},
		}}
	f.a = &Adder{
		Cfg: cfg, Level: config.LevelChat, StateBase: filepath.Join(d, "state"), SpoolBase: f.sp.Base, ConfigDir: f.etc,
		UID: uint32(os.Geteuid()), Host: "example-host",
		Channels:  []Channel{{Name: "telegram", Spool: f.sp, Owners: own}},
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:       func() time.Time { return f.now },
		Bootstrap: &bootstrap.Options{EtcDir: f.etc, Fetcher: &recipe.Fetcher{}},
		SSHKeygen: keygen,
	}
	f.a.Preflight = func(_ context.Context, o *bootstrap.Options) (*bootstrap.Preview, error) {
		f.preflight++
		if f.preErr != nil {
			return nil, f.preErr
		}
		src, err := recipe.ParseURL(o.Recipe)
		if err != nil {
			return nil, err
		}
		return &bootstrap.Preview{Source: src, SHA256: o.Fetcher.WantSHA256, Instance: "app", Workflow: o.Fetcher.Workflow}, nil
	}
	f.a.RunBootstrap = func(_ context.Context, o *bootstrap.Options) error {
		if err := f.allowed(o); err != nil {
			return err
		}
		f.runs = append(f.runs, o)
		return f.runErr
	}
	if err := f.a.ensure(); err != nil {
		t.Fatal(err)
	}
	return f
}

// allowed is what bootstrap asks before its first write.
func (f *fix) allowed(o *bootstrap.Options) error {
	if o.Allowed == nil {
		f.t.Error("bootstrap does not look again who may approve")
		return nil
	}
	return o.Allowed()
}

const goodReq = `name = "example-app"
recipe = "` + recURL + `"
sha256 = "` + sum + `"
recipe_instance = "app"
repo = "git@github.com:example-org/example-app-config.git"
repo_dir = "hosts/example-host"
`

func (f *fix) req(fileName, body string) string {
	f.t.Helper()
	p := filepath.Join(f.etc, "add", fileName)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *fix) run() Result {
	f.t.Helper()
	res, err := f.a.Run(context.Background())
	if err != nil {
		f.t.Fatalf("run: %v", err)
	}
	return res
}

func (f *fix) out() []spool.Message {
	f.t.Helper()
	fs, err := f.sp.ReadOutbox()
	if err != nil {
		f.t.Fatal(err)
	}
	var ms []spool.Message
	for _, o := range fs {
		if o.Err != nil {
			f.t.Fatalf("a bad outbox file: %v", o.Err)
		}
		ms = append(ms, o.Message)
		if err := f.sp.Done(o.Name); err != nil {
			f.t.Fatal(err)
		}
	}
	return ms
}

func (f *fix) slash(approver string) {
	f.t.Helper()
	if err := f.sp.WriteCheck(approver); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fix) tap(code, action, approver string) {
	f.t.Helper()
	if err := f.sp.WriteApproval(spool.Approval{QuestionID: code, Action: action, Approver: approver}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fix) ask() spool.Message {
	f.t.Helper()
	if res := f.run(); res != ResAsked {
		f.t.Fatalf("want a question, got %q", res)
	}
	ms := f.out()
	if len(ms) != 1 || ms[0].Kind != spool.KindAsk || len(ms[0].Code) != 22 {
		f.t.Fatalf("want one question: %+v", ms)
	}
	return ms[0]
}

func (f *fix) state() *State {
	f.t.Helper()
	st, err := f.a.load()
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

func has(m spool.Message, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(m.Text, p) {
			return false
		}
	}
	return true
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

// TestAddWithATap: a request of root, the question with the checked
// recipe and the new deploy key, Apply: the steps of bootstrap --add
// --recipe with the request's fields, and the request is done.
func TestAddWithATap(t *testing.T) {
	f := newFix(t)
	p := f.req(name+".toml", goodReq)
	q := f.ask()
	if !has(q, "add of an instance", "example-host", "⚠ add <b>example-app</b>", "example-org/example-recipe v1.2.3",
		"run as root", sum, "verify-gh passed", ".github/workflows/release.yml", "refs/heads/main",
		"git@github.com:example-org/example-app-config.git", "hosts/example-host", p,
		"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleMADE", "do not tick Allow write access",
		"https://github.com/example-org/example-app-config/settings/keys/new") {
		t.Fatalf("question text:\n%s", q.Text)
	}
	if strings.Contains(q.Text, "PRIVATE KEY") {
		t.Fatal("the private key shows in the question")
	}
	key := filepath.Join(f.etc, name+".key")
	if !exists(key) || !f.state().Question.KeyMade {
		t.Fatal("the deploy key was not made for the question")
	}
	// The timer while the question is open asks nothing more.
	if res := f.run(); res != ResNothing || len(f.out()) != 0 || f.preflight != 1 {
		t.Fatalf("a second start asked again: %s", res)
	}
	f.tap(q.Code, "apply", owner)
	if res := f.run(); res != ResAdded {
		t.Fatalf("want added, got %s", res)
	}
	if len(f.runs) != 1 {
		t.Fatalf("bootstrap ran %d times", len(f.runs))
	}
	o := f.runs[0]
	in := o.Instances[0]
	if !o.Add || o.Recipe != recURL || o.Fetcher.WantSHA256 != sum || o.Fetcher.Workflow != recipe.DefaultWorkflow ||
		o.Manager || o.ManagedBy != "" || o.AllowTestServer || o.ReplaceConfig || o.RemoteWait != RemoteWait ||
		in.Name != name || in.URL != "git@github.com:example-org/example-app-config.git" || in.Branch != "main" ||
		in.From != "app" || in.Dir != "hosts/example-host" || in.DeployKey != "" || !o.KeyMade {
		t.Fatalf("bootstrap options: %+v %+v", o, in)
	}
	if f.a.Bootstrap.Add || f.a.Bootstrap.Fetcher.WantSHA256 != "" {
		t.Fatal("the add changed the host's bootstrap options")
	}
	if exists(p) || !exists(p+DoneSuffix) {
		t.Fatal("the request is not marked done")
	}
	ms := f.out()
	if len(ms) != 1 || ms[0].Kind != spool.KindReply || !has(ms[0], "✅", "example-app", "owner") {
		t.Fatalf("want the reply ✅: %+v", ms)
	}
	if f.state().Done[name].SHA256 == "" {
		t.Fatal("no done mark")
	}
	// The code works once: a second tap adds nothing.
	f.tap(q.Code, "apply", owner)
	f.run()
	if len(f.runs) != 1 {
		t.Fatal("a used code ran bootstrap again")
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "closed") {
		t.Fatalf("want the notice of a closed question: %+v", ms)
	}
	// The done request is not asked again.
	f.now = f.now.Add(time.Hour)
	f.slash(owner)
	if res := f.run(); res != ResNothing {
		t.Fatalf("a done request was asked again: %s", res)
	}
}

// TestAddLongRequest: the question shows what runs as root and where it comes
// from, whole, also for the longest names, and it fits in one message.
func TestAddLongRequest(t *testing.T) {
	f := newFix(t)
	file := strings.Repeat("r", 201) + ".tar.gz"
	fill := func(start string, n int) string { return start + strings.Repeat("a", n-len(start)) }
	repo, dir, branch := fill("git@git.example.com:example-org/", MaxField), fill("hosts/", 255), fill("next", 200)
	body := strings.NewReplacer(
		"example-recipe_1.2.3_recipe.tar.gz", file,
		"git@github.com:example-org/example-app-config.git", repo,
		`"hosts/example-host"`, `"`+dir+"\"\nbranch = \""+branch+`"`,
	).Replace(goodReq)
	hosts := filepath.Join(f.etc, "h")
	if err := os.WriteFile(hosts, []byte("git.example.com ssh-ed25519 AAAA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	body += "known_hosts = \"" + hosts + "\"\n"
	if _, err := Parse("the request", []byte(body)); err != nil {
		t.Fatal(err)
	}
	f.req(name+".toml", body)
	res, ms := f.run(), f.out()
	if res != ResAsked || len(ms) != 1 {
		t.Fatalf("%s %+v", res, ms)
	}
	if q := ms[0]; !has(q, "File: <code>"+file+"</code>", repo, dir, branch) || strings.Contains(q.Text, "…") || message.Len(q.Text) > 4096-400 {
		t.Fatalf("%d: %s", message.Len(q.Text), q.Text)
	}
}

// TestAddSkipAndExpiry: Skip and expiry remove the key made for the
// question, and mark the request; the timer does not ask again, /add
// does.
func TestAddSkipAndExpiry(t *testing.T) {
	f := newFix(t)
	f.req(name+".toml", goodReq)
	key := filepath.Join(f.etc, name+".key")
	q := f.ask()
	f.tap(q.Code, "apply", owner)
	f.tap(q.Code, "skip", owner) // one Skip wins over Apply
	if res := f.run(); res != ResSkipped {
		t.Fatalf("want skipped, got %s", res)
	}
	if exists(key) || exists(key+".pub") || len(f.runs) != 0 {
		t.Fatal("Skip left the key, or ran bootstrap")
	}
	f.out()
	if res := f.run(); res != ResNothing || len(f.out()) != 0 {
		t.Fatalf("the timer asked a skipped request again: %s", res)
	}
	f.now = f.now.Add(2 * time.Minute)
	f.slash(owner)
	q = f.ask()
	f.now = f.now.Add(QuestionTTL)
	if res := f.run(); res != ResNothing {
		t.Fatalf("want nothing at the expiry, got %s", res)
	}
	ms := f.out()
	if len(ms) != 1 || ms[0].Kind != spool.KindEdit || !has(ms[0], "Expired") || exists(key) {
		t.Fatalf("want the expiry edit and no key: %+v", ms)
	}
	// A tap on the expired question adds nothing.
	f.tap(q.Code, "apply", owner)
	f.run()
	if len(f.runs) != 0 {
		t.Fatal("a tap on an expired question ran bootstrap")
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "closed") {
		t.Fatalf("want the notice of a closed question: %+v", ms)
	}
	// A changed request is asked again by the timer.
	f.req(name+".toml", goodReq+"branch = \"prod\"\n")
	if q := f.ask(); !has(q, "branch <code>prod</code>") {
		t.Fatalf("question: %s", q.Text)
	}
}

// TestAddTapDenies: taps that add nothing.
func TestAddTapDenies(t *testing.T) {
	cases := map[string]func(f *fix, q spool.Message){
		"a helper without update = true": func(f *fix, q spool.Message) { f.tap(q.Code, "apply", helper) },
		"an approver who is not listed":  func(f *fix, q spool.Message) { f.tap(q.Code, "apply", "999") },
		"a wrong code":                   func(f *fix, q spool.Message) { f.tap("AAAAAAAAAAAAAAAAAAAAAA", "apply", owner) },
		"another action":                 func(f *fix, q spool.Message) { f.tap(q.Code, "pause", owner) },
		"no approvers loaded": func(f *fix, q spool.Message) {
			f.tap(q.Code, "apply", owner)
			f.a.Reload = func() (*config.Listener, string) { return nil, "" }
		},
		"the host went to the level signed": func(f *fix, q spool.Message) {
			f.tap(q.Code, "apply", owner)
			cfg := f.a.Cfg
			f.a.Reload = func() (*config.Listener, string) { return cfg, config.LevelSigned }
		},
		"a tap before the question was asked": func(f *fix, q spool.Message) {
			f.tap(q.Code, "apply", owner)
			f.now = f.now.Add(-time.Minute)
		},
	}
	for what, do := range cases {
		t.Run(what, func(t *testing.T) {
			f := newFix(t)
			f.req(name+".toml", goodReq)
			q := f.ask()
			do(f, q)
			if _, err := f.a.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(f.runs) != 0 {
				t.Fatal("bootstrap ran")
			}
		})
	}
}

// TestAddChangedRequest: the request must be the one of the question at
// the tap.
func TestAddChangedRequest(t *testing.T) {
	for what, change := range map[string]func(f *fix, p string){
		"changed": func(f *fix, p string) {
			f.req(name+".toml", strings.Replace(goodReq, "hosts/example-host", "hosts/other", 1))
		},
		"removed": func(_ *fix, p string) { _ = os.Remove(p) },
		"a link":  func(f *fix, p string) { _ = os.Rename(p, p+".x"); _ = os.Symlink(p+".x", p) },
		"the name was taken after the question": func(f *fix, _ string) {
			_ = os.WriteFile(filepath.Join(f.etc, name+".toml"), []byte("x"), 0o600)
		},
		"writable by the group": func(_ *fix, p string) {
			_ = os.Chmod(p, 0o620)
		},
	} {
		t.Run(what, func(t *testing.T) {
			f := newFix(t)
			p := f.req(name+".toml", goodReq)
			q := f.ask()
			change(f, p)
			f.tap(q.Code, "apply", owner)
			res := f.run()
			if res != ResRefused && res != ResAsked && res != ResFailed {
				t.Fatalf("want refused, got %s", res)
			}
			if len(f.runs) != 0 {
				t.Fatal("bootstrap ran on a changed request")
			}
			if ms := f.out(); len(ms) == 0 || !has(ms[0], "Not added") {
				t.Fatalf("want 'Not added': %+v", ms)
			}
			// A changed request that is good gets a new question
			// (and a new key) in the same start. A key that an instance
			// uses now stays.
			if res != ResAsked && what != "the name was taken after the question" && exists(filepath.Join(f.etc, name+".key")) {
				t.Fatal("the key made for the question is left")
			}
		})
	}
}

// TestAddFailed: a failed bootstrap is reported, and only /add asks again.
func TestAddFailed(t *testing.T) {
	f := newFix(t)
	p := f.req(name+".toml", goodReq)
	q := f.ask()
	f.runErr = errors.New("the setup of the recipe failed")
	f.tap(q.Code, "apply", owner)
	if res := f.run(); res != ResFailed {
		t.Fatalf("want failed, got %s", res)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "❌", "not added", "the setup of the recipe failed") {
		t.Fatalf("want ❌: %+v", ms)
	}
	if !exists(p) || exists(p+DoneSuffix) {
		t.Fatal("a failed request was marked done")
	}
	if res := f.run(); res != ResNothing {
		t.Fatalf("the timer asked a failed request again: %s", res)
	}
	f.now = f.now.Add(2 * time.Minute)
	f.slash(owner)
	f.ask()
}

// TestAddNotAsked: requests that get no question, each with the reason.
func TestAddNotAsked(t *testing.T) {
	cases := map[string]struct {
		do   func(f *fix)
		want string
	}{
		"the name has a config": {func(f *fix) {
			_ = os.WriteFile(filepath.Join(f.etc, name+".toml"), []byte("x"), 0o600)
		}, "is taken"},
		"the name is in listener.toml": {func(f *fix) { f.a.Cfg.Instances = append(f.a.Cfg.Instances, name) }, "listener.toml lists it"},
		"a state folder is left": {func(f *fix) {
			_ = os.Mkdir(filepath.Join(f.a.StateBase, name), 0o700)
		}, "is left from an instance"},
		"a spool folder is left": {func(f *fix) {
			_ = os.Mkdir(filepath.Join(f.a.SpoolBase, name), 0o700)
		}, "is left from an instance"},
		"the same repo and folder as another instance": {func(f *fix) {
			_ = os.WriteFile(filepath.Join(f.etc, "other.toml"), []byte("[repo]\nurl = \"git@github.com:example-org/example-app-config.git\"\ndir = \"hosts/example-host\"\n"), 0o600)
		}, "folder of its own"},
		"the same repo in the ssh:// form, a folder inside": {func(f *fix) {
			_ = os.WriteFile(filepath.Join(f.etc, "other.toml"), []byte("[repo]\nurl = \"ssh://git@github.com/example-org/example-app-config\"\ndir = \"hosts\"\n"), 0o600)
		}, "folder of its own"},
		"the preflight fails": {func(f *fix) { f.preErr = errors.New("verify-gh: the signer workflow does not match") }, "signer workflow does not match"},
		"the check user is a channel's user": {func(f *fix) {
			f.a.Cfg.Channels = append(f.a.Cfg.Channels, config.Channel{Name: "check-" + name, Plugin: config.ChannelTelegram})
		}, "is the user of the channel"},
		"another instance uses NAME.known_hosts": {func(f *fix) {
			_ = os.WriteFile(filepath.Join(f.etc, "other.toml"), []byte("[repo]\nurl = \"git@git.example.com:a/b.git\"\nknown_hosts = \""+filepath.Join(f.etc, name+".known_hosts")+"\"\n"), 0o600)
		}, "is not free: the instance other uses"},
		"a test server without the opt-in": {func(f *fix) {
			f.req(name+".toml", strings.Replace(goodReq, recURL, "http://127.0.0.1:8080/example-org/example-recipe/releases/download/v1.2.3/example-recipe_1.2.3_recipe.tar.gz", 1))
		}, "test_server"},
		"a .pub without its key": {func(f *fix) {
			_ = os.WriteFile(filepath.Join(f.etc, name+".key.pub"), []byte("ssh-ed25519 AAAA x\n"), 0o600)
		}, "exists without"},
	}
	for what, c := range cases {
		t.Run(what, func(t *testing.T) {
			f := newFix(t)
			f.req(name+".toml", goodReq)
			c.do(f)
			if res := f.run(); res != ResFailed {
				t.Fatalf("want not asked, got %s", res)
			}
			ms := f.out()
			if len(ms) != 1 || ms[0].Kind != spool.KindNotice || !has(ms[0], "Not asked", c.want) {
				t.Fatalf("want a notice with %q: %+v", c.want, ms)
			}
			if exists(filepath.Join(f.etc, name+".key")) && what != "a .pub without its key" {
				t.Fatal("a key was made for a request that is not asked")
			}
			if len(f.runs) != 0 {
				t.Fatal("bootstrap ran")
			}
		})
	}
}

// TestAddBadRequestFiles: files that root does not read as a request.
func TestAddBadRequestFiles(t *testing.T) {
	cases := map[string]func(f *fix){
		"an unknown key":        func(f *fix) { f.req(name+".toml", goodReq+"setup = \"rm -rf /\"\n") },
		"the wrong file name":   func(f *fix) { f.req("other-app.toml", goodReq) },
		"writable by the group": func(f *fix) { _ = os.Chmod(f.req(name+".toml", goodReq), 0o620) },
		"writable by others":    func(f *fix) { _ = os.Chmod(f.req(name+".toml", goodReq), 0o602) },
		"a link": func(f *fix) {
			p := filepath.Join(f.dir, "elsewhere.toml")
			_ = os.WriteFile(p, []byte(goodReq), 0o600)
			_ = os.Symlink(p, filepath.Join(f.etc, "add", name+".toml"))
		},
		"too large": func(f *fix) { f.req(name+".toml", goodReq+"#"+strings.Repeat("x", MaxRequest)+"\n") },
		"no sha256": func(f *fix) { f.req(name+".toml", strings.Replace(goodReq, "sha256 = \""+sum+"\"\n", "", 1)) },
		"a reserved name": func(f *fix) {
			f.req("listener.toml", strings.Replace(goodReq, `name = "example-app"`, `name = "listener"`, 1))
		},
		"a folder writable": func(f *fix) { f.req(name+".toml", goodReq); _ = os.Chmod(filepath.Join(f.etc, "add"), 0o770) },
	}
	for what, do := range cases {
		t.Run(what, func(t *testing.T) {
			f := newFix(t)
			do(f)
			f.slash(owner)
			if res := f.run(); res != ResNothing {
				t.Fatalf("want nothing, got %s", res)
			}
			if f.preflight != 0 || len(f.runs) != 0 {
				t.Fatal("a bad request was checked or run")
			}
			if ms := f.out(); len(ms) != 1 || !has(ms[0], "Not asked") {
				t.Fatalf("want the reason after /add: %+v", ms)
			}
		})
	}
}

// TestAddRequests: who may send /add, and its limits.
func TestAddRequests(t *testing.T) {
	f := newFix(t)
	// No request file: /add of the owner says so.
	f.slash(owner)
	f.run()
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "no add request") {
		t.Fatalf("want 'no add request': %+v", ms)
	}
	// A helper's /add is refused: no answer, no look.
	f.now = f.now.Add(2 * time.Minute)
	f.slash(helper)
	f.run()
	if ms := f.out(); len(ms) != 0 {
		t.Fatalf("a helper's /add was answered: %+v", ms)
	}
	// A second /add within a minute is dropped.
	f.slash(owner)
	f.run()
	f.out()
	f.now = f.now.Add(10 * time.Second)
	f.slash(owner)
	f.run()
	if ms := f.out(); len(ms) != 0 {
		t.Fatalf("a second /add within a minute was answered: %+v", ms)
	}
}

// TestAddWhileAQuestionIsOpen: /add while a question is open asks
// nothing new, and says so; the open question still works.
func TestAddWhileAQuestionIsOpen(t *testing.T) {
	f := newFix(t)
	f.req(name+".toml", goodReq)
	q := f.ask()
	f.now = f.now.Add(2 * time.Minute)
	f.slash(owner)
	if res := f.run(); res != ResNothing {
		t.Fatalf("got %s", res)
	}
	if ms := f.out(); len(ms) != 1 || ms[0].Kind != spool.KindReply || !has(ms[0], "open already") {
		t.Fatalf("messages: %+v", ms)
	}
	if f.preflight != 1 {
		t.Fatalf("%d preflights", f.preflight)
	}
	f.tap(q.Code, "apply", owner)
	if res := f.run(); res != ResAdded || len(f.runs) != 1 {
		t.Fatalf("got %s, %d runs", res, len(f.runs))
	}
}

// TestAddLevelSigned: at the level signed nothing is asked.
func TestAddLevelSigned(t *testing.T) {
	f := newFix(t)
	f.a.Level = config.LevelSigned
	f.req(name+".toml", goodReq)
	f.slash(owner)
	if res := f.run(); res != ResRefused {
		t.Fatalf("want refused, got %s", res)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "level <b>signed</b>") || f.preflight != 0 {
		t.Fatalf("want the notice of the level: %+v", ms)
	}
}

// TestAddDailyLimit: at most MaxQuestionsPerDay questions in 24 hours.
func TestAddDailyLimit(t *testing.T) {
	f := newFix(t)
	f.req(name+".toml", goodReq)
	for i := range MaxQuestionsPerDay {
		f.now = f.now.Add(2 * time.Minute)
		f.slash(owner)
		q := f.ask()
		f.tap(q.Code, "skip", owner)
		if res := f.run(); res != ResSkipped {
			t.Fatalf("question %d: %s", i, res)
		}
		f.out()
	}
	f.now = f.now.Add(2 * time.Minute)
	f.slash(owner)
	if res := f.run(); res != ResNothing {
		t.Fatalf("want no question over the limit, got %s", res)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "at most") {
		t.Fatalf("want the notice of the limit: %+v", ms)
	}
	f.now = f.now.Add(24 * time.Hour)
	f.slash(owner)
	f.ask()
}

// TestAddSharedKeyAndKeptKey: a shared key makes no key; a key that is
// there is kept after Skip.
func TestAddSharedKeyAndKeptKey(t *testing.T) {
	f := newFix(t)
	shared := filepath.Join(f.etc, "config-repo.key")
	f.req(name+".toml", goodReq+"deploy_key = \""+shared+"\"\n")
	q := f.ask()
	if !has(q, "Shared key", shared) || exists(filepath.Join(f.etc, name+".key")) {
		t.Fatalf("question: %s", q.Text)
	}
	f.tap(q.Code, "skip", owner)
	f.run()
	f.out()

	g := newFix(t)
	key := filepath.Join(g.etc, name+".key")
	_ = os.WriteFile(key, []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nKept\n"), 0o600)
	// A .pub of another key is never shown: the line comes from the key.
	_ = os.WriteFile(key+".pub", []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOther other\n"), 0o600)
	g.req(name+".toml", goodReq)
	q = g.ask()
	if !has(q, "AAAAC3NzaC1lZDI1NTE5AAAAIExampleKept") || has(q, "IOther") {
		t.Fatalf("question: %s", q.Text)
	}
	g.tap(q.Code, "skip", owner)
	g.run()
	if !exists(key) {
		t.Fatal("Skip removed a key that root did not make for the question")
	}
}

// TestParse: the strict reading of a request.
func TestParse(t *testing.T) {
	if r, err := Parse("x", []byte(goodReq)); err != nil || r.Branch != "main" || r.SignerWorkflow != recipe.DefaultWorkflow {
		t.Fatalf("good request: %+v %v", r, err)
	}
	bad := map[string]string{
		"not TOML":                "name = ",
		"upper-case key":          strings.Replace(goodReq, "name =", "Name =", 1),
		"a bad name":              strings.Replace(goodReq, `"example-app"`, `"../x"`, 1),
		"no recipe":               strings.Replace(goodReq, "recipe = \""+recURL+"\"\n", "", 1),
		"a bad recipe URL":        strings.Replace(goodReq, recURL, "https://example.com/x.tar.gz", 1),
		"upper-case sha256":       strings.Replace(goodReq, sum, strings.ToUpper(sum), 1),
		"a bad workflow":          goodReq + "signer_workflow = \"../x.yml\"\n",
		"no repo":                 strings.Replace(goodReq, "repo = \"git@github.com:example-org/example-app-config.git\"\n", "", 1),
		"an https repo":           strings.Replace(goodReq, "git@github.com:example-org/example-app-config.git", "https://example.com/x.git", 1),
		"a repo with -":           strings.Replace(goodReq, "git@github.com:", "-oProxyCommand=x:", 1),
		"a bad branch":            goodReq + "branch = \"-x\"\n",
		"a repo_dir with ..":      strings.Replace(goodReq, "hosts/example-host", "../x", 1),
		"a relative key":          goodReq + "deploy_key = \"hunter2.key\"\n",
		"a known_hosts not clean": goodReq + "known_hosts = \"/etc/../x\"\n",
		"a bad recipe instance":   strings.Replace(goodReq, `recipe_instance = "app"`, `recipe_instance = "A B"`, 1),
		"a repo with a password":  strings.Replace(goodReq, "git@github.com:example-org/example-app-config.git", "ssh://git:hunter2@git.example.com/x.git", 1),
		"a repo with a token":     strings.Replace(goodReq, "git@github.com:example-org/example-app-config.git", "https://hunter2@git.example.com/x.git", 1),
		"a bare token":            strings.Replace(goodReq, "git@github.com:example-org/example-app-config.git", "hunter2@git.example.com/x.git", 1),
		"a password with a /":     strings.Replace(goodReq, "git@github.com:example-org/example-app-config.git", "ssh://git:hunter2/x@git.example.com/x.git", 1),
		"a password with a /, 2":  strings.Replace(goodReq, "git@github.com:example-org/example-app-config.git", "git:hunter2/x@git.example.com:x.git", 1),
		"a recipe with a token":   strings.Replace(goodReq, "https://github.com/", "https://hunter2@github.com/", 1),
		"a recipe with a query":   strings.Replace(goodReq, recURL, recURL+"?token=hunter2", 1),
		"a repo too long":         strings.Replace(goodReq, "example-app-config", strings.Repeat("x", MaxField), 1),
		"a repo with a space":     strings.Replace(goodReq, "example-app-config", "example app", 1),
		"a repo_dir not ASCII":    strings.Replace(goodReq, "hosts/example-host", "hosts/é", 1),
		"a percent-encoded repo":  strings.Replace(goodReq, "example-app-config", "example-app-%63onfig", 1),
	}
	for what, b := range bad {
		if _, err := Parse("x", []byte(b)); err == nil {
			t.Errorf("%s: parsed", what)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: the error shows the secret", what)
		}
	}
}

// TestAddBrokenState: a state file with an unknown field or broken JSON
// stops the start, with how to fix it; nothing is asked.
func TestAddBrokenState(t *testing.T) {
	for _, b := range []string{"{", `{"next_id":1,"extra":true}`, `{"next_id":1}{"next_id":2}`, `{"next_id":1} x`} {
		f := newFix(t)
		f.req(name+".toml", goodReq)
		if err := os.WriteFile(f.a.stateFile(), []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.a.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "Fix") {
			t.Fatalf("%s: %v", b, err)
		}
		if f.preflight != 0 {
			t.Fatal("a request was checked with a broken state")
		}
	}
}

// TestContribExampleParses: the example request of contrib parses.
func TestContribExampleParses(t *testing.T) {
	b, err := os.ReadFile("../../contrib/examples/add/example-app.toml")
	if err != nil {
		t.Fatal(err)
	}
	r, err := Parse("example-app.toml", b)
	if err != nil || r.Name != "example-app" {
		t.Fatalf("%+v %v", r, err)
	}
}

// TestAddKeyChangedIsKept: Skip removes the key made for the question
// only when it is still the same file.
func TestAddKeyChangedIsKept(t *testing.T) {
	f := newFix(t)
	f.req(name+".toml", goodReq)
	q := f.ask()
	key := filepath.Join(f.etc, name+".key")
	if err := os.WriteFile(key, []byte("ANOTHER\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.tap(q.Code, "skip", owner)
	f.run()
	if !exists(key) {
		t.Fatal("Skip removed a key that changed after the question")
	}
}

// TestAddChecksPerDay: at most MaxChecksPerDay checks before a question
// in 24 hours, also when each check fails.
func TestAddChecksPerDay(t *testing.T) {
	f := newFix(t)
	f.req(name+".toml", goodReq)
	f.preErr = errors.New("verify-gh failed")
	for range MaxChecksPerDay {
		f.now = f.now.Add(2 * time.Minute)
		f.slash(owner)
		f.run()
		f.out()
	}
	f.now = f.now.Add(2 * time.Minute)
	f.slash(owner)
	f.run()
	if f.preflight != MaxChecksPerDay {
		t.Fatalf("%d checks, want %d", f.preflight, MaxChecksPerDay)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "checks at most") {
		t.Fatalf("want the notice of the limit: %+v", ms)
	}
}

// TestSameRepo: the forms of one repo URL, and nested folders.
func TestSameRepo(t *testing.T) {
	for _, c := range [][2]string{
		{"git@github.com:o/r.git", "ssh://git@github.com/o/r"},
		{"git@github.com:o/r", "git@github.com:o/r.git/"},
		{"/srv/git/r.git", "/srv/git/r"},
		{"/srv/git/r", "file:///srv/git/r.git"},
		{"git@github.com:/o/r.git", "git@github.com:o/r"},
		{"ssh://git@github.com:22/o/r", "git@github.com:o/r"},
	} {
		if !sameRepo(c[0], c[1]) {
			t.Errorf("%q and %q are the same repo", c[0], c[1])
		}
	}
	if sameRepo("git@github.com:o/r.git", "git@github.com:o/r2.git") {
		t.Error("another repo")
	}
	for _, c := range [][2]string{{"a", "a/b"}, {"a/b", "a"}, {".", "x"}, {"a", "a"}} {
		if !nested(c[0], c[1]) {
			t.Errorf("%q and %q are nested", c[0], c[1])
		}
	}
	if nested("a", "ab") || nested("a/b", "a/c") {
		t.Error("not nested")
	}
}

// TestAddKeyChangedBeforeApply: Apply refuses when the key made for the
// question is not the same file any more.
func TestAddKeyChangedBeforeApply(t *testing.T) {
	f := newFix(t)
	f.req(name+".toml", goodReq)
	q := f.ask()
	if err := os.WriteFile(filepath.Join(f.etc, name+".key"), []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nSWAP\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.tap(q.Code, "apply", owner)
	f.run()
	if len(f.runs) != 0 {
		t.Fatal("bootstrap ran with a swapped key")
	}
	if ms := f.out(); len(ms) == 0 || !has(ms[0], "Not added", "deploy key") {
		t.Fatalf("want 'Not added': %+v", ms)
	}
}

// TestAddKeyRaceKeepsTheOtherKey: a key that comes up while ssh-keygen
// runs is never replaced or removed.
func TestAddKeyRaceKeepsTheOtherKey(t *testing.T) {
	f := newFix(t)
	key := filepath.Join(f.etc, name+".key")
	slow := filepath.Join(f.dir, "bin", "slow-keygen")
	script := "#!/bin/sh\nfor a; do [ \"$a\" = -y ] && exit 1; done\nprintf 'OTHER\\n' >" + key + "\nexec " + f.a.SSHKeygen + " \"$@\"\n"
	if err := os.WriteFile(slow, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	f.a.SSHKeygen = slow
	f.req(name+".toml", goodReq)
	if res := f.run(); res != ResFailed {
		t.Fatalf("want not asked, got %s", res)
	}
	if b, err := os.ReadFile(key); err != nil || string(b) != "OTHER\n" {
		t.Fatalf("the other key was changed or removed: %q %v", b, err)
	}
	if left, _ := filepath.Glob(filepath.Join(f.etc, ".add-key-*")); len(left) != 0 {
		t.Fatalf("a temporary key folder is left: %v", left)
	}
}

// TestAddRequestChangedWhileAdding: a request that root changed while
// the add ran is not marked done; a late failure says what is left.
func TestAddRequestChangedWhileAdding(t *testing.T) {
	f := newFix(t)
	p := f.req(name+".toml", goodReq)
	q := f.ask()
	f.a.RunBootstrap = func(context.Context, *bootstrap.Options) error {
		f.req(name+".toml", goodReq+"branch = \"prod\"\n")
		return nil
	}
	f.tap(q.Code, "apply", owner)
	if res := f.run(); res != ResAdded && res != ResFailed && res != ResAsked { // the fake bootstrap wrote no config, so the new request is asked
		t.Fatalf("got %s", res)
	}
	if !exists(p) || exists(p+DoneSuffix) {
		t.Fatal("a changed request was marked done")
	}
	if ms := f.out(); len(ms) == 0 || !has(ms[0], "changed while the add ran") {
		t.Fatalf("want the note: %+v", ms)
	}

	g := newFix(t)
	g.req(name+".toml", goodReq)
	q = g.ask()
	g.a.RunBootstrap = func(context.Context, *bootstrap.Options) error {
		_ = os.WriteFile(filepath.Join(g.etc, name+".toml"), []byte("x"), 0o600)
		return errors.New("doctor found a problem")
	}
	g.tap(q.Code, "apply", owner)
	g.run()
	if ms := g.out(); len(ms) == 0 || !has(ms[0], "Some steps were done", "pullgate doctor") {
		t.Fatalf("want the note of a partial add: %+v", ms)
	}
}

// TestAddApplyNeedsEveryInbox: with a channel left out, or more taps
// than one take reads, an Apply is not used and the question closes.
func TestAddApplyNeedsEveryInbox(t *testing.T) {
	f := newFix(t)
	f.req(name+".toml", goodReq)
	q := f.ask()
	f.a.ChannelLeftOut = true
	f.tap(q.Code, "apply", owner)
	f.run()
	if len(f.runs) != 0 || f.state().Question != nil {
		t.Fatal("an Apply counted with a channel left out")
	}
	if ms := f.out(); len(ms) == 0 || !has(ms[0], "was not used", "/add") {
		t.Fatalf("want the note: %+v", ms)
	}

	g := newFix(t)
	g.req(name+".toml", goodReq)
	q = g.ask()
	for range 70 {
		g.tap("AAAAAAAAAAAAAAAAAAAAAA", "apply", owner)
	}
	g.tap(q.Code, "apply", owner)
	g.run()
	if len(g.runs) != 0 {
		t.Fatal("an Apply counted with taps left in the inbox")
	}
}

// TestAddKeptKeyNeedsItsPub: a key that is there with no .pub is not
// asked about (bootstrap needs the .pub).
func TestAddKeptKeyNeedsItsPub(t *testing.T) {
	f := newFix(t)
	_ = os.WriteFile(filepath.Join(f.etc, name+".key"), []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nKept\n"), 0o600)
	f.req(name+".toml", goodReq)
	if res := f.run(); res != ResFailed {
		t.Fatalf("got %s", res)
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "ssh-keygen -y") {
		t.Fatalf("want the fix: %+v", ms)
	}
}

// TestAddPubLinkToTheKey: bootstrap prints NAME.key.pub in the log, so a
// link there (to the private key) is refused.
func TestAddPubLinkToTheKey(t *testing.T) {
	f := newFix(t)
	key := filepath.Join(f.etc, name+".key")
	if err := os.WriteFile(key, []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nOLD\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(key, key+".pub"); err != nil {
		t.Fatal(err)
	}
	f.req(name+".toml", goodReq)
	if res := f.run(); res != ResFailed || len(f.runs) != 0 {
		t.Fatalf("got %s, %d runs", res, len(f.runs))
	}
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "Not asked", "public deploy key") {
		t.Fatalf("messages: %+v", ms)
	}
	if !exists(key) {
		t.Fatal("the key of root was removed")
	}
}

// TestAddKnownHosts: a known_hosts file must be a safe file of root, is
// shown in the question, and must not change before Apply.
func TestAddKnownHosts(t *testing.T) {
	f := newFix(t)
	kh := filepath.Join(f.etc, "git.example.com.known_hosts")
	if err := os.WriteFile(kh, []byte("git.example.com ssh-ed25519 AAAA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.req(name+".toml", goodReq+"known_hosts = \""+kh+"\"\n")
	q := f.ask()
	if !has(q, "Host keys", kh) {
		t.Fatalf("question: %s", q.Text)
	}
	if err := os.WriteFile(kh, []byte("git.example.com ssh-ed25519 BBBB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.tap(q.Code, "apply", owner)
	f.run()
	if len(f.runs) != 0 {
		t.Fatal("bootstrap ran with changed host keys")
	}

	g := newFix(t)
	kh = filepath.Join(g.etc, "kh")
	_ = os.WriteFile(kh, []byte("x\n"), 0o600)
	_ = os.Chmod(kh, 0o620)
	g.req(name+".toml", goodReq+"known_hosts = \""+kh+"\"\n")
	if res := g.run(); res != ResFailed {
		t.Fatalf("a writable known_hosts was asked: %s", res)
	}

	// A known_hosts file that is too large is refused before any check.
	h := newFix(t)
	kh = filepath.Join(h.etc, "kh")
	if err := os.WriteFile(kh, make([]byte, MaxKnownHosts+1), 0o600); err != nil {
		t.Fatal(err)
	}
	h.req(name+".toml", goodReq+"known_hosts = \""+kh+"\"\n")
	if res := h.run(); res != ResFailed || h.preflight != 0 {
		t.Fatalf("a large known_hosts was checked: %s %d", res, h.preflight)
	}
}

// TestAddKeyKeptWhenShared: Skip keeps the key made for the question when
// the config of another instance names it as its deploy_key now, or when
// a config cannot be read.
func TestAddKeyKeptWhenShared(t *testing.T) {
	for _, other := range []string{
		"[repo]\nurl = \"git@github.com:example-org/b.git\"\ndeploy_key = \"KEY\"\n",
		"[repo]\nurl = \"git@github.com:example-org/b.git\"\ndeploy_key = \"LINK\"\n",
		"not toml = = =\n",
	} {
		f := newFix(t)
		f.req(name+".toml", goodReq)
		q := f.ask()
		key := filepath.Join(f.etc, name+".key")
		link := filepath.Join(f.dir, "link.key")
		_ = os.Symlink(key, link)
		if err := os.WriteFile(filepath.Join(f.etc, "other.toml"), []byte(strings.ReplaceAll(strings.ReplaceAll(other, "KEY", key), "LINK", link)), 0o600); err != nil {
			t.Fatal(err)
		}
		f.tap(q.Code, "skip", owner)
		if res := f.run(); res != ResSkipped {
			t.Fatalf("want skipped, got %q", res)
		}
		if !exists(key) {
			t.Fatalf("%q: the key was removed", other)
		}
	}
}

// TestAddKnownHostsCopy: bootstrap reads the approved host keys from a
// private copy, and the copy is gone after the add.
func TestAddKnownHostsCopy(t *testing.T) {
	f := newFix(t)
	kh := filepath.Join(f.etc, "git.example.com.known_hosts")
	if err := os.WriteFile(kh, []byte("git.example.com ssh-ed25519 AAAA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.req(name+".toml", goodReq+"known_hosts = \""+kh+"\"\n")
	q := f.ask()
	var seen, used string
	f.a.RunBootstrap = func(_ context.Context, o *bootstrap.Options) error {
		used = o.Instances[0].KnownHosts
		b, _ := os.ReadFile(used)
		seen = string(b)
		return nil
	}
	f.tap(q.Code, "apply", owner)
	if res := f.run(); res != ResAdded {
		t.Fatalf("got %s", res)
	}
	if used == kh || !strings.Contains(used, ".add-hosts-") || seen != "git.example.com ssh-ed25519 AAAA\n" {
		t.Fatalf("bootstrap read %q: %q", used, seen)
	}
	if exists(used) {
		t.Fatal("the private copy is left")
	}
}

// TestAddLongKeyIsShownInFull: an RSA public line is not cut.
func TestAddLongKeyIsShownInFull(t *testing.T) {
	f := newFix(t)
	long := "ssh-rsa " + strings.Repeat("A", 700) + " pullgate"
	keygen := filepath.Join(f.dir, "bin", "rsa-keygen")
	script := "#!/bin/sh\nfor a; do [ \"$a\" = -y ] && { echo '" + long + "'; exit 0; }; done\nexec " + f.a.SSHKeygen + " \"$@\"\n"
	if err := os.WriteFile(keygen, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	f.a.SSHKeygen = keygen
	f.req(name+".toml", goodReq)
	if q := f.ask(); !has(q, long) {
		t.Fatalf("the key is cut: %s", q.Text)
	}
}

// TestAddRefusedChannel: a channel whose plugin is refused adds nothing,
// also not later, when the plugin is good again (DESIGN.md section 30). A
// later channel with a waiting decision stops an Apply of the same start:
// it may have been a Skip. A refused first channel is an error, and its
// files do not stay to start the unit again and again.
func TestAddRefusedChannel(t *testing.T) {
	setup := func() (*fix, spool.Dirs, spool.Message, func(bad ...string) error) {
		f := newFix(t)
		f.a.Cfg.Channels = append(f.a.Cfg.Channels, config.Channel{Name: "other", Plugin: "example.chat/channel-other"})
		f.a.Cfg.Approvers = append(f.a.Cfg.Approvers, config.Approver{Name: "other-admin", Channel: "other", ID: "777", Update: true})
		later := spool.Dirs{Base: config.ChannelSpool(f.sp.Base, 1), Name: spool.AddName}
		f.a.Channels = append(f.a.Channels, Channel{Name: "other", Spool: later, Owners: f.a.Channels[0].Owners})
		all := slices.Clone(f.a.Channels)
		f.req(name+".toml", goodReq)
		return f, later, f.ask(), func(bad ...string) error {
			f.a.Channels = slices.Clone(all)
			f.a.BadChannels = func(*config.Listener) map[string]error {
				m := map[string]error{}
				for _, n := range bad {
					m[n] = errors.New("its plugin is not good. Fix: repair the catalog")
				}
				return m
			}
			_, err := f.a.Run(context.Background())
			return err
		}
	}
	tap := func(d spool.Dirs, code, who string) {
		t.Helper()
		if err := d.WriteApproval(spool.Approval{QuestionID: code, Action: "apply", Approver: who}); err != nil {
			t.Fatal(err)
		}
	}

	f, later, q, run := setup()
	tap(later, q.Code, "777")
	if err := run("other"); err != nil || later.HasInbox() || len(f.runs) != 0 {
		t.Fatalf("a refused later channel: %v, its files stay, or it added %v", err, f.runs)
	}
	if q := f.state().Question; q == nil || !slices.Equal(q.Channels, []string{"telegram"}) {
		t.Fatalf("the question must be closed for the refused channel only: %+v", q)
	}
	tap(later, q.Code, "777")
	if err := run(); err != nil || len(f.runs) != 0 {
		t.Fatalf("a refused channel answered its old question later: %v %v", err, f.runs)
	}
	// With nothing to remove, a refused later channel does not stop the
	// first.
	f.tap(q.Code, "apply", owner)
	if err := run("other"); err != nil || len(f.runs) != 1 {
		t.Fatalf("the first channel must still decide: %v %v", err, f.runs)
	}

	f, later, q, run = setup()
	tap(later, q.Code, "777")
	f.tap(q.Code, "apply", owner)
	if err := run("other"); err != nil || len(f.runs) != 0 {
		t.Fatalf("an Apply counted beside a removed decision: %v %v", err, f.runs)
	}

	f, _, q, run = setup()
	f.tap(q.Code, "apply", owner)
	var refused *plugin.RefusedError
	if err := run("telegram", "other"); !errors.As(err, &refused) || !strings.Contains(err.Error(), "Fix: ") {
		t.Fatalf("a refused first channel: %v", err)
	}
	if f.sp.HasInbox() || f.state().Question != nil {
		t.Fatal("its files and its question must be gone")
	}
	f.tap(q.Code, "apply", owner)
	if err := run(); err != nil || len(f.runs) != 0 {
		t.Fatalf("a refused first channel answered its old question later: %v %v", err, f.runs)
	}
}
