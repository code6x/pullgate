package add

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/testgit"
)

// optIn turns [add] telegram on, for the project of recURL.
func (f *fix) optIn() {
	f.a.Cfg.Add = config.Add{Telegram: true, TelegramAllow: []config.AddAllow{{Repo: "example-org/example-recipe", SignerWorkflow: config.DefaultSignerWorkflow}}}
}

// fields is /add with fields from approver: the listener's spool file.
func (f *fix) fields(approver, body string) {
	f.t.Helper()
	if err := f.sp.WriteAddRequest(approver, body); err != nil {
		f.t.Fatal(err)
	}
}

// noTelegramAdd checks that nothing of a refused request is kept and
// nothing is asked: no file in the folder of the chat's requests, no
// question, no check, no key, and one notice with the parts.
func (f *fix) noTelegramAdd(what string, parts ...string) {
	f.t.Helper()
	res, err := f.a.Run(context.Background())
	if err != nil {
		f.t.Fatalf("%s: run: %v", what, err)
	}
	if res == ResAsked {
		f.t.Fatalf("%s: asked", what)
	}
	ents, _ := os.ReadDir(f.a.TelegramDir())
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), Suffix) {
			f.t.Fatalf("%s: a request from the chat was kept: %s", what, e.Name())
		}
	}
	if f.preflight != 0 || len(f.runs) != 0 {
		f.t.Fatalf("%s: a check or a bootstrap ran", what)
	}
	if exists(filepath.Join(f.etc, name+".key")) {
		f.t.Fatalf("%s: a key was made", what)
	}
	if exists(filepath.Join(f.sp.CheckDir(), spool.AddRequestFile)) {
		f.t.Fatalf("%s: the spool file was not taken", what)
	}
	ms := f.out()
	if len(ms) != 1 || ms[0].Kind != spool.KindNotice || !has(ms[0], parts...) {
		f.t.Fatalf("%s: want one notice with %q: %+v", what, parts, ms)
	}
	if st := f.state(); st.Question != nil {
		f.t.Fatalf("%s: a question is open", what)
	}
}

// TestTelegramOff: with the opt-in off in root's config, an /add with
// fields that reaches root (a listener that was taken over, or a config
// that changed) adds nothing and asks nothing.
func TestTelegramOff(t *testing.T) {
	f := newFix(t)
	f.fields(owner, goodReq)
	f.noTelegramAdd("off", "Not taken", "[add] telegram</code> is off")
	// telegram = true with a project list that does not name it.
	f.a.Cfg.Add = config.Add{TelegramAllow: []config.AddAllow{{Repo: "example-org/example-recipe", SignerWorkflow: config.DefaultSignerWorkflow}}}
	f.fields(owner, goodReq)
	f.noTelegramAdd("allow list but off", "is off")
}

// TestTelegramRefused: with the opt-in on, each bad /add with fields is
// refused by root with the rules of a request file, and nothing is kept.
func TestTelegramRefused(t *testing.T) {
	for _, tt := range []struct {
		name, approver, body string
		prep                 func(f *fix)
		want                 []string
	}{
		{"an approver without update = true", helper, goodReq, nil, []string{"update = true"}},
		{"a stranger", "999", goodReq, nil, []string{"update = true"}},
		{"an unknown key", owner, goodReq + "command = \"rm -rf /\"\n", nil, []string{"unknown key", "command"}},
		{"a key in upper case", owner, strings.Replace(goodReq, "name =", "Name =", 1), nil, []string{"Not taken"}},
		{"a bad SHA-256", owner, strings.Replace(goodReq, sum, "abc", 1), nil, []string{"sha256"}},
		{"a bad name", owner, strings.Replace(goodReq, `"example-app"`, `"_root"`, 1), nil, []string{"name"}},
		{"not TOML", owner, "name: example-app\n", nil, []string{"TOML"}},
		{"too large", owner, goodReq + "#" + strings.Repeat("x", MaxRequest) + "\n", nil, []string{"Not taken"}},
		{"a project not in telegram_allow", owner, strings.ReplaceAll(goodReq, "example-org/example-recipe", "other-org/example-recipe"), nil, []string{"telegram_allow", "other-org/example-recipe"}},
		{"another signer workflow", owner, goodReq + "signer_workflow = \".github/workflows/other.yml\"\n", nil, []string{"telegram_allow", "other.yml"}},
		{"a name that is taken", owner, goodReq, func(f *fix) {
			if err := os.WriteFile(filepath.Join(f.etc, name+".toml"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, []string{"is taken"}},
		{"a check user that is a channel's user", owner, goodReq, func(f *fix) {
			f.a.Cfg.Channels = append(f.a.Cfg.Channels, config.Channel{Name: "check-" + name, Plugin: config.ChannelTelegram})
		}, []string{"Not taken", "is the user of the channel check-" + name}},
		{"a request file of root with the name", owner, goodReq, func(f *fix) {
			// A request of root that is skipped, so the timer does
			// not ask it: only the chat's request could be asked.
			p := f.req(name+".toml", goodReq)
			st := f.state()
			st.Skipped = map[string]Mark{name: {SHA256: mustSum(t, p)}}
			if err := f.a.save(st); err != nil {
				t.Fatal(err)
			}
		}, []string{"a request file of root names"}},
		{"a deploy_key", owner, goodReq + "deploy_key = \"/etc/pullgate/bot-token\"\n", nil, []string{"may not name deploy_key or known_hosts"}},
		{"a known_hosts", owner, goodReq + "known_hosts = \"/etc/pullgate/config-repo.key\"\n", nil, []string{"may not name deploy_key or known_hosts"}},
		{"a local repo", owner, strings.Replace(goodReq, "git@github.com:example-org/example-app-config.git", "/etc", 1), nil, []string{"may not name a local repo"}},
		{"a local repo as a file URL", owner, strings.Replace(goodReq, "git@github.com:example-org/example-app-config.git", "file:///root/private.git", 1), nil, []string{"may not name a local repo"}},
		{"the level signed", owner, goodReq, func(f *fix) { f.a.Level = config.LevelSigned }, []string{"level signed"}},
		{"the daily questions", owner, goodReq, func(f *fix) {
			st := f.state()
			for i := 0; i < MaxQuestionsPerDay; i++ {
				st.Asks = append(st.Asks, f.now.Add(-time.Hour))
			}
			if err := f.a.save(st); err != nil {
				t.Fatal(err)
			}
		}, []string{"at most 6 add questions"}},
		{"the daily checks", owner, goodReq, func(f *fix) {
			st := f.state()
			for i := 0; i < MaxChecksPerDay; i++ {
				st.Checks = append(st.Checks, f.now.Add(-time.Hour))
			}
			if err := f.a.save(st); err != nil {
				t.Fatal(err)
			}
		}, []string{"at most 24 add requests"}},
		{"a long bad name is not shown", owner, strings.Replace(goodReq, `"example-app"`, `"`+strings.Repeat("Z", 100)+`"`, 1), nil, []string{"its value is not a free instance name"}},
		{"a look less than a minute ago", owner, goodReq, func(f *fix) {
			st := f.state()
			st.LookAt = f.now.Add(-LookGap / 2)
			if err := f.a.save(st); err != nil {
				t.Fatal(err)
			}
		}, []string{"less than a minute ago"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFix(t)
			f.optIn()
			if tt.prep != nil {
				tt.prep(f)
			}
			if len(tt.body) > spool.MaxAddRequestBody {
				// The listener never writes it; a taken-over one may.
				b, _ := json.Marshal(spool.AddRequest{Approver: tt.approver, Request: tt.body})
				if err := os.WriteFile(filepath.Join(f.sp.CheckDir(), spool.AddRequestFile), b, 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				f.fields(tt.approver, tt.body)
			}
			f.noTelegramAdd(tt.name, tt.want...)
		})
	}
}

func mustSum(t *testing.T, p string) string {
	t.Helper()
	fl, err := ReadFile(p, uint32(os.Geteuid()))
	if err != nil {
		t.Fatal(err)
	}
	return fl.SHA256
}

// TestTelegramOpenQuestion: an /add with fields while a question is open
// is refused, and the open question stays.
func TestTelegramOpenQuestion(t *testing.T) {
	f := newFix(t)
	f.optIn()
	f.req(name+".toml", goodReq)
	q := f.ask()
	f.fields(owner, strings.ReplaceAll(goodReq, name, "example-two"))
	if res := f.run(); res == ResAsked {
		t.Fatal("asked a second question")
	}
	ms := f.out()
	if len(ms) != 1 || !has(ms[0], "Not taken", "is open already") {
		t.Fatalf("want the refusal: %+v", ms)
	}
	if st := f.state(); st.Question == nil || st.Question.Code != q.Code {
		t.Fatal("the open question must stay")
	}
	if exists(filepath.Join(f.a.TelegramDir(), "example-two.toml")) {
		t.Fatal("the refused request was kept")
	}
}

// TestTelegramAsked: an accepted /add with fields goes through the same
// checks as a file, its question starts with the fixed line, Apply adds
// it, and the request is marked done.
func TestTelegramAsked(t *testing.T) {
	f := newFix(t)
	f.optIn()
	f.fields(owner, goodReq)
	q := f.ask()
	p := filepath.Join(f.a.TelegramDir(), name+".toml")
	if !strings.HasPrefix(q.Text, f.a.head(false)+"\n"+TelegramLine+": the fields came from a message of <b>owner</b>") {
		t.Fatalf("the question must start with the Telegram line: %s", q.Text)
	}
	if !has(q, "⚠ add <b>example-app</b>: example-org/example-recipe v1.2.3", sum, "verify-gh passed", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleMADE", p) {
		t.Fatalf("the question must show the checked recipe, the key and the path: %s", q.Text)
	}
	if f.preflight != 1 {
		t.Fatal("the recipe must be checked before the question")
	}
	fi, err := os.Lstat(p)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the request must be root's file 0600: %v %v", fi, err)
	}
	f.tap(q.Code, "apply", owner)
	if res := f.run(); res != ResAdded {
		t.Fatalf("want added, got %q", res)
	}
	if len(f.runs) != 1 || f.runs[0].Instances[0].Name != name || f.runs[0].Fetcher.WantSHA256 != sum {
		t.Fatalf("bootstrap must run with the request's fields: %+v", f.runs)
	}
	if !exists(p+DoneSuffix) || exists(p) {
		t.Fatal("the request must be marked done")
	}
}

// TestTelegramSkip: Skip of a request from the chat removes it and the
// key made for it; /add does not ask about it again.
func TestTelegramSkip(t *testing.T) {
	f := newFix(t)
	f.optIn()
	f.fields(owner, goodReq)
	q := f.ask()
	f.tap(q.Code, "skip", owner)
	if res := f.run(); res != ResSkipped {
		t.Fatalf("want skipped, got %q", res)
	}
	f.out()
	if exists(filepath.Join(f.a.TelegramDir(), name+".toml")) || exists(filepath.Join(f.etc, name+".key")) {
		t.Fatal("Skip must remove the request from the chat and its key")
	}
	f.now = f.now.Add(2 * LookGap)
	f.slash(owner)
	if res := f.run(); res == ResAsked {
		t.Fatal("a skipped request from the chat must not be asked again")
	}
	// Sent again, it is asked again.
	f.now = f.now.Add(2 * LookGap)
	f.fields(owner, goodReq)
	f.out()
	f.ask()
}

// TestTelegramOffBeforeApply: when root turns the opt-in off (or takes
// the project off telegram_allow) after the question, Apply adds
// nothing.
func TestTelegramOffBeforeApply(t *testing.T) {
	for _, off := range []func(f *fix){
		func(f *fix) { f.a.Cfg.Add.Telegram = false },
		func(f *fix) {
			f.a.Cfg.Add.TelegramAllow = []config.AddAllow{{Repo: "example-org/other", SignerWorkflow: config.DefaultSignerWorkflow}}
		},
	} {
		f := newFix(t)
		f.optIn()
		f.fields(owner, goodReq)
		q := f.ask()
		off(f)
		f.tap(q.Code, "apply", owner)
		if res := f.run(); res == ResAdded || len(f.runs) != 0 {
			t.Fatalf("added after the opt-in went: %q", res)
		}
		if ms := f.out(); len(ms) != 1 || !has(ms[0], "Not added", "[add] telegram", "send it again") {
			t.Fatalf("want the reason: %+v", ms)
		}
		if exists(filepath.Join(f.a.TelegramDir(), name+".toml")) || exists(filepath.Join(f.etc, name+".key")) {
			t.Fatal("the request from the chat and its key must go")
		}
	}
}

// TestTelegramBadSpoolFile: a spool file that is not one strict request
// is removed, with a notice, and nothing is kept.
func TestTelegramBadSpoolFile(t *testing.T) {
	for _, body := range []string{"x", `{"approver":"111","request":"a","more":1}`, `{"approver":"","request":"a"}`, `{"approver":"111","request":"a"} x`} {
		f := newFix(t)
		f.optIn()
		if err := os.WriteFile(filepath.Join(f.sp.CheckDir(), spool.AddRequestFile), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		f.noTelegramAdd(body, "could not be read")
	}
}

// TestTelegramGap: a second /add with fields less than a minute after the
// first is refused: each one is a download and a verify-gh.
func TestTelegramGap(t *testing.T) {
	f := newFix(t)
	f.optIn()
	f.preErr = errors.New("verify-gh failed")
	f.fields(owner, goodReq)
	if res := f.run(); res != ResFailed {
		t.Fatalf("want failed, got %q", res)
	}
	f.out()
	f.now = f.now.Add(LookGap / 2)
	f.fields(owner, strings.ReplaceAll(goodReq, name, "example-two"))
	f.run()
	if ms := f.out(); len(ms) != 1 || !has(ms[0], "Not taken", "less than a minute ago") {
		t.Fatalf("want the refusal: %+v", ms)
	}
	if f.preflight != 1 || exists(filepath.Join(f.a.TelegramDir(), "example-two.toml")) {
		t.Fatal("the second request was checked or kept")
	}
}

// TestTelegramLineNamesTheSender: a request from the chat that failed
// its check and is asked again after /add of another approver still
// names who sent the fields.
func TestTelegramLineNamesTheSender(t *testing.T) {
	f := newFix(t)
	f.optIn()
	f.a.Cfg.Approvers = append(f.a.Cfg.Approvers, config.Approver{Name: "second-admin", Channel: "telegram", ID: "444", Update: true})
	f.preErr = errors.New("verify-gh failed")
	f.fields(owner, goodReq)
	if res := f.run(); res != ResFailed {
		t.Fatalf("want failed, got %q", res)
	}
	f.out()
	f.preErr = nil
	f.now = f.now.Add(2 * LookGap)
	f.slash("444")
	q := f.ask()
	if !has(q, TelegramLine+": the fields came from a message of <b>owner</b>") || has(q, "second-admin") {
		t.Fatalf("the Telegram line must name the sender: %s", q.Text)
	}
}

// TestTelegramLocalRepoOnlyForTests: [add] test_server, the switch for
// tests, allows a local repo from the chat.
func TestTelegramLocalRepoOnlyForTests(t *testing.T) {
	f := newFix(t)
	f.optIn()
	f.a.Cfg.Add.TestServer = true
	f.fields(owner, strings.Replace(goodReq, "git@github.com:example-org/example-app-config.git", testgit.PrivateDir(t), 1))
	q := f.ask()
	if !has(q, TelegramLine, "A local repo: no deploy key.") {
		t.Fatalf("question: %s", q.Text)
	}
}

// TestTelegramWhileOpenThenSkip: an /add with fields that came while a
// question was open is refused, also when a Skip in the same start
// closes that question.
func TestTelegramWhileOpenThenSkip(t *testing.T) {
	f := newFix(t)
	f.optIn()
	f.req(name+".toml", goodReq)
	q := f.ask()
	f.now = f.now.Add(2 * LookGap)
	f.tap(q.Code, "skip", owner)
	f.fields(owner, strings.ReplaceAll(goodReq, name, "example-two"))
	if res := f.run(); res == ResAsked {
		t.Fatal("the request from the chat was asked")
	}
	if exists(filepath.Join(f.a.TelegramDir(), "example-two.toml")) {
		t.Fatal("the request from the chat was kept")
	}
	found := false
	for _, m := range f.out() {
		found = found || has(m, "Not taken", "is open already")
	}
	if !found {
		t.Fatal("no refusal")
	}
}
