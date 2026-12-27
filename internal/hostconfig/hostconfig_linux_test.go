package hostconfig

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/hostfolder"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/owned"
	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/passkey/passkeytest"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/state"
)

const (
	own = "host-config"
	sha = "0123456789012345678901234567890123456789"
)

const ownConfig = `mode = "ask"
on_failure = "pause"
host = "example-host"
[repo]
url = "git@github.com:example-org/host-repo.git"
dir = "pullgate"
deploy_key = "/etc/pullgate/host-config.key"
known_hosts = "/etc/pullgate/host-config.known_hosts"
[commands]
check = ["/usr/local/bin/pullgate", "host-config", "check"]
summary = ["/usr/local/bin/pullgate", "host-config", "summary"]
summary_required = true
apply = ["/usr/local/bin/pullgate", "host-config", "apply"]
health = ["/usr/local/bin/pullgate", "host-config", "health"]
check_user = "pullgate-check-host-config"
[config]
`

func TestMain(m *testing.M) {
	syscall.Umask(0o077)
	os.Exit(m.Run())
}

// host is a made-up host: the example folder with a config instance.
type host struct {
	t *testing.T
	Host
	tree    string            // the folder of the commit
	files   map[string][]byte // its files
	env     map[string]string
	out     bytes.Buffer
	calls   []string // of systemctl
	scFail  string   // a call that fails
	doctor  func(baseline map[string]string) []string
	step    func(string)
	program string // the pullgate of the commands
}

func newHost(t *testing.T) *host {
	t.Helper()
	// Not t.TempDir: the name of a test with digits can look like a secret.
	base, err := os.MkdirTemp("", "host-config-") //nolint:usetesting // see above
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	h := &host{t: t, tree: filepath.Join(base, "tree"), files: map[string][]byte{}, env: map[string]string{}}
	h.Host = Host{Etc: filepath.Join(base, "etc"), State: filepath.Join(base, "state"), UID: uint32(os.Geteuid()), Now: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)}
	for _, d := range []string{h.Etc, h.State, h.tree} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ex, err := hostfolder.ReadDir("../../contrib/examples/host-folder/pullgate")
	if err != nil {
		t.Fatal(err)
	}
	h.program = filepath.Join(base, "pullgate")
	if err := os.WriteFile(h.program, []byte("old"), 0o700); err != nil {
		t.Fatal(err)
	}
	ex[own+".toml"] = []byte(strings.ReplaceAll(ownConfig, "/usr/local/bin/pullgate", h.program))
	ex["listener.toml"] = []byte(strings.Replace(string(ex["listener.toml"]), `"example-app"]`, `"example-app", "`+own+`"]`, 1))
	for n, b := range ex {
		b = []byte(strings.ReplaceAll(string(b), "/etc/pullgate/", h.Etc+"/"))
		h.files[n] = b
		if n != "example-app.recipe.toml" {
			h.write(n, b)
		}
	}
	for _, n := range []string{"example-app", own} {
		h.write(n+".known_hosts", hosts(&hostfolder.Instance{Config: &config.Instance{Repo: config.Repo{URL: "git@github.com:example-org/x.git"}}}))
	}
	src, err := recipe.ParseURL("https://github.com/example-org/example-recipe/releases/download/v1.2.3/example_1.2.3_recipe.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	h.write("example-app.recipe", recipe.InstanceRecord{URL: src.URL, Repo: "example-org/example-recipe", Version: "1.2.3", File: src.File, SHA256: strings.Repeat("0", 64), Instance: "example", Host: "example-host", Installed: "2026-12-01"}.Encode())
	if err := owned.Save(h.State, h.baseline()); err != nil {
		t.Fatal(err)
	}
	h.commit()
	return h
}

func (h *host) write(n string, b []byte) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.Etc, n), b, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) read(n string) string {
	h.t.Helper()
	b, err := os.ReadFile(filepath.Join(h.Etc, n))
	if errors.Is(err, os.ErrNotExist) {
		return "(none)"
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return string(b)
}

// baseline is what doctor would save for the files as they are.
func (h *host) baseline() map[string]string {
	h.t.Helper()
	l, err := owned.ListenerHash([]byte(h.read("listener.toml")))
	if err != nil {
		h.t.Fatal(err)
	}
	return map[string]string{"listener.toml": l, "config-repo.toml": "ask", "example-app.toml": "ask", own + ".toml": "ask", "config-repo.known_hosts": owned.Hash([]byte(h.read("config-repo.known_hosts")))}
}

// edit replaces old by new in a file of the commit; old "" appends.
func (h *host) edit(file, old, new string) {
	h.t.Helper()
	s := string(h.files[file])
	if old == "" {
		s += new
	} else {
		if !strings.Contains(s, old) {
			h.t.Fatalf("%s has no %q", file, old)
		}
		s = strings.Replace(s, old, new, 1)
	}
	h.files[file] = []byte(s)
}

// both changes the file of the host and of the commit.
func (h *host) both(file, old, new string) {
	h.t.Helper()
	h.edit(file, old, new)
	h.write(file, h.files[file])
	h.commit()
}

// commit writes the files into the tree.
func (h *host) commit() {
	h.t.Helper()
	for n, b := range h.files {
		if err := os.WriteFile(filepath.Join(h.tree, n), b, 0o600); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *host) cfg() *config.Instance {
	h.t.Helper()
	c, err := config.Load(h.Etc, own, h.UID)
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

func (h *host) view() *View {
	h.t.Helper()
	v, err := HostView(h.Host, h.cfg())
	if err != nil {
		h.t.Fatal(err)
	}
	return v
}

func (h *host) decide() (*Plan, string) {
	h.t.Helper()
	p, errs := Decide(h.view(), h.files, sha)
	if len(errs) == 0 {
		return p, ""
	}
	if p != nil {
		h.t.Fatal("a plan and errors")
	}
	return nil, errors.Join(errs...).Error()
}

func (h *host) cmd() *Cmd {
	h.t.Helper()
	self, err := os.Stat(h.program)
	if err != nil {
		h.t.Fatal(err)
	}
	return &Cmd{
		Host: h.Host, Out: &h.out, Self: self,
		Getenv: func(k string) string { return h.env[k] },
		Systemctl: func(_ context.Context, args ...string) (string, error) {
			c := strings.Join(args, " ")
			h.calls = append(h.calls, c)
			if h.scFail == c {
				return "failed", errors.New("exit 1")
			}
			return "", nil
		},
		Doctor: func(_ context.Context, baseline map[string]string, out io.Writer) int {
			if h.doctor == nil {
				return 0
			}
			ps := h.doctor(baseline)
			for _, p := range ps {
				_, _ = fmt.Fprintln(out, "PROBLEM  "+p)
			}
			return len(ps)
		},
		LockWait: 200 * time.Millisecond, InstanceWait: 200 * time.Millisecond,
		Step: h.step,
	}
}

// approve sets the environment as pullgate apply does after a tap on a
// question of now.
func (h *host) approve() {
	h.t.Helper()
	h.commit()
	p, why := h.decide()
	if p == nil {
		h.t.Fatal(why)
	}
	h.env = map[string]string{"PULLGATE_TREE": h.tree, "PULLGATE_SHA": sha, "PULLGATE_INSTANCE": own, "PULLGATE_CONFIG_SHA256": Token(h.view().Hash(), p.Lines)}
}

func (h *host) snapshot() map[string]string {
	h.t.Helper()
	out := map[string]string{}
	es, err := os.ReadDir(h.Etc)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, e := range es {
		fi, err := e.Info()
		if err != nil {
			h.t.Fatal(err)
		}
		out[e.Name()] = fi.Mode().String() + "\n" + h.read(e.Name())
	}
	b, err := owned.Load(h.State, h.UID)
	if err != nil {
		h.t.Fatal(err)
	}
	for k, v := range b {
		out["baseline "+k] = v
	}
	return out
}

func (h *host) same(want map[string]string) {
	h.t.Helper()
	if got := h.snapshot(); !maps.Equal(got, want) {
		for k := range want {
			if got[k] != want[k] {
				h.t.Errorf("%s:\n%s\nwant:\n%s", k, got[k], want[k])
			}
		}
		h.t.Fatalf("the config is not the old one: %v", slices.Sorted(maps.Keys(got)))
	}
	if n, err := state.ConfigJournal(h.State); n != "" || err != nil {
		h.t.Fatalf("a journal is left: %q %v", n, err)
	}
}

// The host as the example folder says: nothing to do.
func TestNothingToChange(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	p, why := h.decide()
	if p == nil || !p.Empty() {
		t.Fatalf("%+v %s", p, why)
	}
	h.approve()
	if n := h.cmd().Apply(context.Background()); n != ExitOK {
		t.Fatalf("exit %d\n%s", n, h.out.String())
	}
	if len(h.calls) > 0 {
		t.Fatalf("systemctl ran: %v", h.calls)
	}
}

const second = "\n[[approver]]\nname = \"second-admin\"\nchannel = \"telegram\"\nid = \"987654321\"\nupdate = true\n"

// Each rule of root (DESIGN.md section 38): the change, and why no commit
// may make it.
func TestDecideRefuses(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		setup func(h *host)
		edit  func(h *host)
		want  string
	}{
		"a new approver": {nil, func(h *host) { h.edit("listener.toml", "", second) }, "One tap must not let a new account in"},
		"another owner":  {nil, func(h *host) { h.edit("listener.toml", `id = "123456789"`, `id = "987654321"`) }, "One tap must not let a new account in"},
		"another chat":   {nil, func(h *host) { h.edit("listener.toml", "chat_id = 123456789", "chat_id = 987654321") }, "another chat_id"},
		"a group":        {nil, func(h *host) { h.edit("listener.toml", "chat_id = 123456789", "chat_id = -100987654321") }, "another chat_id"},
		"another secret file": {nil, func(h *host) {
			h.edit("listener.toml", "[channel.settings]", "secret_file = \""+h.Etc+"/other-token\"\n[channel.settings]")
		}, "It carries the answers of the approvers"},
		"another api_url": {nil, func(h *host) {
			h.edit("listener.toml", "chat_id = 123456789", "chat_id = 123456789\napi_url = \"https://telegram.example.com\"")
		}, "It carries the answers of the approvers"},
		"updates":               {nil, func(h *host) { h.edit("listener.toml", "", "\n[updates]\ncheck = false\n") }, "[updates]"},
		"the level of the host": {func(h *host) { signed(h, "listener.toml") }, func(h *host) { h.edit("listener.toml", "approval_level = \"signed\"\n", "") }, "approval_level of listener.toml is lower"},
		"auto":                  {nil, func(h *host) { h.edit("config-repo.toml", `mode = "ask"`, `mode = "auto"`) }, `mode = "auto" applies every commit with no tap`},
		"an empty watch":        {nil, func(h *host) { h.edit("config-repo.toml", `paths = ["policy/**"]`, `paths = []`) }, "keeps no pattern"},
		"no watch block":        {nil, func(h *host) { h.edit("config-repo.toml", "[watch]\npaths = [\"policy/**\"]\n", "") }, "keeps no pattern"},
		"a useless watch":       {nil, func(h *host) { h.edit("config-repo.toml", `"policy/**"`, `"nothing/here"`) }, "keeps no pattern"},
		"the gate of auto":      {func(h *host) { h.both("config-repo.toml", `mode = "ask"`, `mode = "auto"`) }, func(h *host) { h.edit("config-repo.toml", "example-org/config-repo", "example-org/other") }, "a key of the gate changes"},
		"its own config":        {nil, func(h *host) { h.edit(own+".toml", "[config]", "[config]\nallow_auto = [\"config-repo\"]") }, "This is the config instance itself"},
		"a second config block": {nil, func(h *host) {
			h.files["config-repo.toml"] = asConfigRepo(string(h.files[own+".toml"]))
		}, "A host has one config instance"},
		"a new instance": {nil, func(h *host) {
			h.edit("listener.toml", `"example-app"`, `"example-app", "new-app"`)
			h.files["new-app.toml"] = []byte(strings.ReplaceAll(string(h.files["config-repo.toml"]), "config-repo", "new-app"))
			h.files["new-app.known_hosts"] = h.files["config-repo.known_hosts"]
		}, "new-app is a new instance"},
		"an instance less": {nil, func(h *host) {
			h.edit("listener.toml", `"config-repo", `, "")
			delete(h.files, "config-repo.toml")
			delete(h.files, "config-repo.known_hosts")
		}, "does not remove one yet"},
		"another recipe":        {nil, func(h *host) { h.edit("example-app.recipe.toml", strings.Repeat("0", 64), strings.Repeat("1", 64)) }, "names another recipe"},
		"a shared check user":   {nil, func(h *host) { h.edit("config-repo.toml", "pullgate-check-config-repo", "pullgate-check-host-config") }, "not a user of its own"},
		"check as another user": {nil, func(h *host) { h.edit("config-repo.toml", "pullgate-check-config-repo", "example-user") }, "not a user of its own"},
		"a drift command": {nil, func(h *host) {
			h.edit("config-repo.toml", "check_user", "drift = [\"/usr/local/lib/config-repo/drift.sh\"]\ncheck_user")
		}, "drift is new or removed"},
		"no host check":     {hostCheck, func(h *host) { h.edit("listener.toml", hostCheckText(h), "") }, "[host_check] of listener.toml is removed"},
		"a longer interval": {hostCheck, func(h *host) { h.edit("listener.toml", `"5m"`, `"5h"`) }, "[host_check] of listener.toml is removed"},
		"another heartbeat": {hostCheck, func(h *host) { h.edit("listener.toml", "/heartbeat-url", "/other-url") }, "[host_check] of listener.toml is removed"},
		"a new fail heartbeat": {hostCheck, func(h *host) {
			h.edit("listener.toml", "heartbeat_url_file", "heartbeat_fail_url_file = \""+h.Etc+"/heartbeat-url\"\nheartbeat_url_file")
		}, "[host_check] of listener.toml is removed"},
		"fewer notices": {hostCheck, func(h *host) {
			h.edit("listener.toml", "heartbeat_url_file", "notices_per_day = 1\nheartbeat_url_file")
		}, "fewer notices"},
		"the check user of another": {nil, func(h *host) { h.edit("config-repo.toml", "pullgate-check-config-repo", "pullgate-check-example-app") }, "not a user of its own"},
		"signed for another only": {func(h *host) { signed(h, "") }, func(h *host) {
			h.files["config-repo.toml"] = append([]byte("approval_level = \"signed\"\n"), h.files["config-repo.toml"]...)
		}, "but the config instance host-config has not"},
		"a sink with no url": {ghSink, func(h *host) { h.edit("config-repo.toml", "api_url = \"https://git.example.com/api/v3\"\n", "") }, "could go to another address"},
		"a secret for a new sink": {ghSink, func(h *host) {
			h.edit("example-app.toml", "", strings.NewReplacer("git.example.com", "other.example.com", "example-org/config-repo", "example-org/example-app-config").Replace(sinkText(h)))
		}, "could go to another address"},
		"a secret that no sink has": {nil, func(h *host) { h.edit("config-repo.toml", "", sinkText(h)) }, "is not a [[sink]] of this host yet"},
		"a new secret file":         {ghSink, func(h *host) { h.edit("config-repo.toml", "/sink-token", "/bot-token") }, "is not a [[sink]] of this host yet"},
		"a token file": {nil, func(h *host) {
			h.edit("config-repo.toml", "", "\n[github]\nrepository = \"example-org/config-repo\"\nenvironment = \"example\"\ntoken_file = \""+h.Etc+"/bot-token\"\n")
		}, "is not a [[sink]] of this host yet"},
		"another user for a secret":    {func(h *host) { ownSink(h, h.Etc+"/example-secret") }, func(h *host) { h.edit("plugins.toml", `user = "example-sink"`, `user = "other-sink"`) }, "a plugin that can read"},
		"another program for a secret": {func(h *host) { ownSink(h, h.Etc+"/example-secret") }, func(h *host) { h.edit("plugins.toml", strings.Repeat("0", 64), strings.Repeat("1", 64)) }, "a plugin that can read"},
		"a plugin with the user of a secret": {func(h *host) { ownSink(h, h.Etc+"/example-secret") }, func(h *host) {
			h.edit("plugins.toml", "", strings.ReplaceAll(ownPlugin, "sink-example", "sink-other"))
		}, "a user that can read"},
		"one operation as the user of a secret": {func(h *host) {
			ownSink(h, h.Etc+"/example-secret")
			h.both("plugins.toml", "", strings.NewReplacer("sink-example", "sink-other", "example-sink", "other-sink").Replace(ownPlugin))
		}, func(h *host) {
			h.edit("plugins.toml", `user = "other-sink"`, "user = \"other-sink\"\nusers = { publish = \"example-sink\" }")
		}, "a user that can read"},
		"a plugin of a sink in auto": {func(h *host) {
			ownSink(h, "")
			h.both("config-repo.toml", `mode = "ask"`, `mode = "auto"`)
		}, func(h *host) { h.edit("plugins.toml", "lib/sink-example", "lib/sink-other") }, "config-repo.toml names it"},
		"the source of a recipe in auto": {func(h *host) {
			fromSource(h)
			h.both("example-app.toml", `mode = "ask"`, `mode = "auto"`)
		}, func(h *host) { h.edit("plugins.toml", "lib/source-folder", "lib/source-other") }, "example-app.recipe.toml names it"},
		"a verifier beside an instance in auto": {func(h *host) {
			withPlugins(h, verifierPlugin)
			h.both("config-repo.toml", `mode = "ask"`, `mode = "auto"`)
		}, func(h *host) { h.edit("plugins.toml", strings.Repeat("0", 64), strings.Repeat("1", 64)) }, "any command can use it"},
		"a verifier less beside an instance in auto": {func(h *host) {
			withPlugins(h, verifierPlugin)
			h.both("config-repo.toml", `mode = "ask"`, `mode = "auto"`)
		}, func(h *host) { h.edit("plugins.toml", verifierPlugin, "") }, "any command can use it"},
		"another address for a secret in settings": {func(h *host) {
			withPlugins(h, ownPlugin)
			h.both("config-repo.toml", "", ownSinkText+"[sink.settings]\nurl = \"https://hooks.example.com\"\ntoken_file = \"/etc/pullgate/example-token\"\n")
		}, func(h *host) { h.edit("config-repo.toml", "https://hooks.example.com", "https://other.example.com") }, "is not a [[sink]] of this host yet"},
		"a new secret in settings": {func(h *host) { withPlugins(h, ownPlugin) }, func(h *host) {
			h.edit("config-repo.toml", "", ownSinkText+"[sink.settings]\nurl = \"https://hooks.example.com\"\ntoken_file = \"example-token\"\n")
		}, "is not a [[sink]] of this host yet"},
		"plain settings of another plugin": {func(h *host) { withPlugins(h, ownPlugin) }, func(h *host) {
			h.edit("config-repo.toml", "", ownSinkText+"[sink.settings]\nroom = \"example\"\n")
		}, "a secret that only the plugin example.tools/sink-example knows"},
		"one more sink of a shipped plugin": {ghSink, func(h *host) {
			h.edit("example-app.toml", "", "\n[[sink]]\nname = \"deployments\"\nplugin = \"code6x.pullgate/sink-github\"\n[sink.settings]\nrepository = \"example-org/example-app-config\"\nenvironment = \"example\"\n")
		}, "is not a [[sink]] of this host yet"},
		"a path in a list of settings": {func(h *host) { withPlugins(h, ownPlugin) }, func(h *host) {
			h.edit("config-repo.toml", "", ownSinkText+"[sink.settings]\nurl = \"https://hooks.example.com\"\nlist = [\"x\", \"from=/etc/pullgate/example-token\"]\n")
		}, "is not a [[sink]] of this host yet"},
		"a file URL in settings": {func(h *host) { withPlugins(h, ownPlugin) }, func(h *host) {
			h.edit("config-repo.toml", "", ownSinkText+"[sink.settings]\nfrom = \"file:///etc/pullgate/example-token\"\n")
		}, "is not a [[sink]] of this host yet"},
		"one more sink of a plugin with a secret": {func(h *host) { ownSink(h, h.Etc+"/example-secret") }, func(h *host) {
			h.edit("example-app.toml", "", ownSinkText+"[sink.settings]\nurl = \"https://other.example.com\"\n")
		}, "is not a [[sink]] of this host yet"},
		"another program for a secret in settings": {func(h *host) {
			withPlugins(h, ownPlugin)
			h.both("config-repo.toml", "", ownSinkText+"[sink.settings]\ntoken_file = \"/etc/pullgate/example-token\"\n")
		}, func(h *host) { h.edit("plugins.toml", strings.Repeat("0", 64), strings.Repeat("1", 64)) }, "a plugin that can read"},
		"a plugin with the user of a secret in settings": {func(h *host) {
			withPlugins(h, ownPlugin)
			h.both("config-repo.toml", "", ownSinkText+"[sink.settings]\ntoken_file = \"/etc/pullgate/example-token\"\n")
		}, func(h *host) {
			h.edit("plugins.toml", "", strings.ReplaceAll(ownPlugin, "sink-example", "sink-other"))
		}, "a user that can read"},
		"a shipped plugin": {nil, func(h *host) {
			h.files["plugins.toml"] = []byte(strings.ReplaceAll(ownPlugin, "example.tools/sink-example", "code6x.pullgate/sink-github"))
		}, "a plugin that pullgate ships"},
		"add from the chat": {nil, func(h *host) { h.edit("listener.toml", "", addText) }, "[add]"},
		"one more recipe to add": {func(h *host) { h.both("listener.toml", "", addText) }, func(h *host) {
			h.edit("listener.toml", "telegram_allow = [", `telegram_allow = [{ repo = "example-org/other" }, `)
		}, "[add]"},
		"another signer to add": {func(h *host) { h.both("listener.toml", "", addText) }, func(h *host) {
			h.edit("listener.toml", "\"example-org/example-recipe\"", "\"example-org/example-recipe\", signer_workflow = \".github/workflows/x.yml\"")
		}, "[add]"},
		"the reboot command":        {nil, func(h *host) { h.edit("listener.toml", "", "\n[reboot]\ncommand = [\"/usr/bin/true\"]\n") }, "[reboot]"},
		"the reboot notice":         {nil, func(h *host) { h.edit("listener.toml", "", "\n[reboot]\nnotice = true\n") }, "[reboot]"},
		"a right to reboot":         {two, func(h *host) { h.edit("listener.toml", "id = \"987654321\"", "id = \"987654321\"\nreboot = true") }, "reboot = true"},
		"two people swap their IDs": {two, swap, "is not on the host with this name, channel and ID"},
		"another name for an account": {two, func(h *host) {
			h.edit("listener.toml", "\n[[approver]]\nname = \"owner\"\nchannel = \"telegram\"\nid = \"123456789\"\nupdate = true\nreboot = true\n", "\n")
			h.edit("listener.toml", `name = "second-admin"`, `name = "owner"`)
		}, "is not on the host with this name, channel and ID"},
		"a passkey for another account": {func(h *host) { two(h); signed(h, "") }, func(h *host) {
			swap(h)
			for _, id := range []string{"123456789", "987654321"} {
				if err := SavePairing(h.Host, Pairing{Commit: sha, Channel: "telegram", ID: id, At: h.Now}); err != nil {
					h.t.Fatal(err)
				}
			}
		}, "has a [[passkey]]"},
		"another health command": {hostCheck, func(h *host) { h.edit("listener.toml", "host-check.sh", "true.sh") }, "[host_check] of listener.toml is removed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			if c.setup != nil {
				c.setup(h)
				if p, why := h.decide(); p == nil || !p.Empty() {
					t.Fatalf("the host before: %+v %s", p, why)
				}
			}
			c.edit(h)
			es, err := os.ReadDir(h.tree)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range es {
				_ = os.Remove(filepath.Join(h.tree, e.Name()))
			}
			h.commit()
			// A tap on a question that shows everything: root decides again,
			// and writes nothing.
			p, why := h.decide()
			token := h.view().Hash() + "-"
			if p != nil {
				token = Token(h.view().Hash(), p.Lines)
			}
			h.env = map[string]string{"PULLGATE_TREE": h.tree, "PULLGATE_SHA": sha, "PULLGATE_INSTANCE": own, "PULLGATE_CONFIG_SHA256": token}
			old := h.snapshot()
			if n := h.cmd().Apply(context.Background()); n != ExitFailed || !strings.Contains(h.out.String(), c.want) {
				t.Fatalf("apply: exit %d\n%s", n, h.out.String())
			}
			h.same(old)
			h.fixIsShown()
			if !strings.Contains(why, c.want) {
				t.Fatalf("the check says %q, want %q", why, c.want)
			}
		})
	}
}

// asConfigRepo makes the config instance s to one named config-repo.
func asConfigRepo(s string) []byte {
	return []byte(strings.NewReplacer("/host-config.", "/config-repo.", "check-host-config", "check-config-repo").Replace(s))
}

// signed gives the host a passkey, and the level "signed" in one file, as
// root would.
func signed(h *host, file string) {
	h.t.Helper()
	k := passkeytest.NewKey(h.t, passkey.AlgES256).Credential()
	pub, err := k.PublicKeyText()
	if err != nil {
		h.t.Fatal(err)
	}
	h.both("listener.toml", "", "\n[signing]\nrp_id = \"example.com\"\norigin = \"https://approve.example.com\"\npage = \"https://approve.example.com/index.html\"\n"+
		"\n[[passkey]]\napprover = \"owner\"\nchannel = \"telegram\"\ncredential_id = \""+passkey.B64(k.ID)+"\"\nalg = \""+k.Alg+"\"\npublic_key = \""+pub+"\"\n")
	if file == "" {
		return
	}
	s := string(h.files[file])
	h.files[file] = []byte("approval_level = \"signed\"\n" + s)
	h.write(file, h.files[file])
	h.commit()
}

func sinkText(h *host) string {
	return "\n[[sink]]\nname = \"deployments\"\nplugin = \"code6x.pullgate/sink-github\"\nsecret_file = \"" + h.Etc + "/sink-token\"\n[sink.settings]\nrepository = \"example-org/config-repo\"\nenvironment = \"example\"\napi_url = \"https://git.example.com/api/v3\"\n"
}

const addText = "\n[add]\ntelegram = true\ntelegram_allow = [{ repo = \"example-org/example-recipe\" }]\n"

// two: the host has a second approver.
func two(h *host) { h.both("listener.toml", "", second) }

// swap gives each of the two approvers the account of the other.
func swap(h *host) {
	h.edit("listener.toml", `id = "123456789"`, `id = "0"`)
	h.edit("listener.toml", `id = "987654321"`, `id = "123456789"`)
	h.edit("listener.toml", `id = "0"`, `id = "987654321"`)
}

var ownPlugin = "[[plugin]]\nid = \"example.tools/sink-example\"\ntype = \"sink\"\npath = \"/usr/local/lib/sink-example\"\nversion = \"1.0.0\"\nsha256 = \"" + strings.Repeat("0", 64) + "\"\nuser = \"example-sink\"\n"

// verifierPlugin runs as root, as each verifier and release source.
var verifierPlugin = strings.NewReplacer("sink-example", "verify-example", `"sink"`, `"verifier"`, "example-sink", "root").Replace(ownPlugin)

// withPlugins gives the host a catalog.
func withPlugins(h *host, s string) {
	h.t.Helper()
	h.files["plugins.toml"] = []byte(s)
	h.write("plugins.toml", h.files["plugins.toml"])
	h.commit()
}

// fromSource: the recipe of example-app comes from a release source of the
// catalog.
func fromSource(h *host) {
	h.t.Helper()
	withPlugins(h, strings.NewReplacer("sink-example", "source-folder", `"sink"`, `"source"`, "example-sink", "root").Replace(ownPlugin))
	r := recipe.InstanceRecord{Repo: "example-org/example-recipe", Version: "1.2.3", File: "example_1.2.3_recipe.tar.gz", SHA256: strings.Repeat("0", 64), Instance: "example",
		Source: "example.tools/source-folder", Base: "https://files.example.com/releases", Host: "example-host", Installed: "2026-12-01"}
	h.write("example-app.recipe", r.Encode())
	b, err := recipeText(&r)
	if err != nil {
		h.t.Fatal(err)
	}
	h.files["example-app.recipe.toml"] = b
	h.commit()
}

const ownSinkText = "\n[[sink]]\nname = \"example\"\nplugin = \"example.tools/sink-example\"\n"

// ownSink gives the host a sink of its own; secret is its file, or "".
func ownSink(h *host, secret string) {
	h.t.Helper()
	h.files["plugins.toml"] = []byte(ownPlugin)
	h.write("plugins.toml", h.files["plugins.toml"])
	s := ownSinkText
	if secret != "" {
		s += "secret_file = \"" + secret + "\"\n"
	}
	h.both("config-repo.toml", "", s)
}

func ghSink(h *host) { h.both("config-repo.toml", "", sinkText(h)) }

func hostCheckText(h *host) string {
	return "\n[host_check]\ncommand = [\"/usr/local/lib/host-check.sh\"]\ninterval = \"5m\"\nheartbeat_url_file = \"" + h.Etc + "/heartbeat-url\"\n"
}

func hostCheck(h *host) { h.both("listener.toml", "", hostCheckText(h)) }

// fixIsShown: a message cuts the middle of a long line. The reader still gets
// the start of the fix of each error, else its end alone may say the opposite.
func (h *host) fixIsShown() {
	h.t.Helper()
	out := h.out.String()
	msg := html.UnescapeString(message.Output(out, 10))
	for l := range strings.Lines(out) {
		// A name of an instance can have 32 characters.
		l = strings.NewReplacer("config-repo", strings.Repeat("a", 32), "example-app", strings.Repeat("a", 32), own, strings.Repeat("a", 32)).Replace(l)
		if n := len([]rune(strings.TrimRight(l, "\n"))); strings.HasPrefix(l, "Fix: ") && n > message.OutputLine {
			h.t.Errorf("a message cuts the middle of this fix (%d characters):\n%s", n, l)
		}
	}
	for _, s := range strings.SplitAfter(out, "Fix: ")[1:] {
		if start := "Fix: " + s[:min(len(s), 40)]; !strings.Contains(msg, strings.SplitN(start, "\n", 2)[0]) {
			h.t.Errorf("the message does not show %q:\n%s", start, msg)
		}
	}
}

// TestOnlyPullgateWritesAFix: a value of the commit never starts a line, so it
// cannot look like the advice of pullgate, and it is in no command to run.
func TestOnlyPullgateWritesAFix(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(h *host, s string){
		"check_user": func(h *host, s string) {
			h.edit("config-repo.toml", `"pullgate-check-config-repo"`, `"pullgate-check-x`+s+`"`)
		},
		"check_user of the config instance": func(h *host, s string) {
			h.edit("config-repo.toml", `"pullgate-check-config-repo"`, `"x`+s+`"`)
			h.edit(own+".toml", `"pullgate-check-host-config"`, `"x`+s+`"`)
		},
		"check_user bad": func(h *host, s string) { h.edit("config-repo.toml", `"pullgate-check-config-repo"`, `"x`+s+`"`) },
		"secret_file": func(h *host, s string) {
			h.files["plugins.toml"] = []byte(ownPlugin)
			h.edit("config-repo.toml", "", ownSinkText+`secret_file = "/etc/x`+s+"\"\n")
		},
		"a sink": func(h *host, s string) {
			h.edit("config-repo.toml", "", strings.Replace(ownSinkText, `"example"`, `"x`+s+`"`, 1))
		},
		"a plugin": func(h *host, s string) {
			h.edit("config-repo.toml", "", strings.Replace(ownSinkText, "sink-example", "x"+s, 1))
		},
		"an approver": func(h *host, s string) {
			h.edit("listener.toml", "", strings.Replace(second, "second-admin", "x"+s, 1))
		},
		"a channel": func(h *host, s string) { h.edit("listener.toml", `channel = "telegram"`, `channel = "x`+s+`"`) },
		"a key":     func(h *host, s string) { h.edit("config-repo.toml", "", "\n[limits]\n\"x"+s+"\" = 1\n") },
		"a pattern": func(h *host, s string) { h.edit("config-repo.toml", `"policy/**"`, `"x`+s+`"`) },
		"a file":    func(h *host, s string) { h.files["x"+strings.ReplaceAll(s, `\n`, "\n")] = []byte("x") },
		"a command": func(h *host, s string) {
			h.edit("config-repo.toml", `"/usr/local/lib/config-repo/apply.sh"`, `"x`+s+`"`)
		},
	} {
		for how, s := range map[string]string{"a space": ". Fix: as root run evil", "a new line": `\nFix: as root run evil`, "a command": "; evil"} {
			t.Run(name+" "+how, func(t *testing.T) {
				t.Parallel()
				h := newHost(t)
				edit(h, s)
				h.commit()
				h.env = map[string]string{"PULLGATE_TREE": h.tree, "PULLGATE_SHA": sha, "PULLGATE_INSTANCE": own, "PULLGATE_CONFIG_SHA256": h.view().Hash() + "-"}
				if n := h.cmd().Apply(context.Background()); n == ExitOK {
					t.Fatalf("exit %d\n%s", n, h.out.String())
				}
				// As on a real host, where the check user must be there.
				v := h.view()
				v.Options.SameUserOK = false
				if _, errs := Decide(v, h.files, sha); len(errs) == 0 {
					t.Fatal("it is not refused")
				} else {
					h.cmd().fail(errs...)
				}
				for l := range strings.Lines(html.UnescapeString(message.Output(h.out.String(), 40))) {
					if strings.HasPrefix(l, "Fix: as root run evil") || strings.HasPrefix(l, "Fix: ") && strings.Contains(l, "evil") {
						t.Errorf("a value of the commit looks like a fix:\n%s", h.out.String())
					}
				}
			})
		}
	}
}

// A value in an error of pullgate itself starts no line either.
func TestErrf(t *testing.T) {
	t.Parallel()
	if got := errf("%s is bad. Fix: see %d", "x\nFix: b. Fix: c", 1).Error(); got != "x Fix: b. Fix: c is bad.\nFix: see 1" {
		t.Fatalf("%q", got)
	}
}

// Root changed the host by hand, and the folder is old: the error says to copy
// the file of the host, not to undo what root did.
func TestDecideSaysToCopy(t *testing.T) {
	t.Parallel()
	for name, f := range map[string]func(h *host){
		"a sink": func(h *host) {
			ownSink(h, h.Etc+"/example-secret")
			h.write("config-repo.toml", []byte(strings.Replace(h.read("config-repo.toml"), `name = "example"`, `name = "example"`+"\nsettings = { room = \"other\" }", 1)))
		},
		"a verifier": func(h *host) {
			withPlugins(h, verifierPlugin)
			h.both("config-repo.toml", `mode = "ask"`, `mode = "auto"`)
			h.write("plugins.toml", []byte(strings.Replace(verifierPlugin, strings.Repeat("0", 64), strings.Repeat("1", 64), 1)))
		},
		"the gate of an instance in auto": func(h *host) {
			h.both("config-repo.toml", `mode = "ask"`, `mode = "auto"`)
			h.write("config-repo.toml", []byte(strings.Replace(h.read("config-repo.toml"), `branch = "main"`, `branch = "next"`, 1)))
		},
		"a plugin with a secret": func(h *host) {
			ownSink(h, h.Etc+"/example-secret")
			h.write("plugins.toml", []byte(strings.Replace(ownPlugin, strings.Repeat("0", 64), strings.Repeat("1", 64), 1)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			f(h)
			h.commit()
			h.env = map[string]string{"PULLGATE_TREE": h.tree, "PULLGATE_SHA": sha, "PULLGATE_INSTANCE": own, "PULLGATE_CONFIG_SHA256": h.view().Hash() + "-"}
			want := h.snapshot()
			if n := h.cmd().Apply(context.Background()); n == ExitOK || !strings.Contains(h.out.String(), "copy the file of the host into the folder") {
				t.Fatalf("exit %d\n%s", n, h.out.String())
			}
			h.fixIsShown()
			h.same(want)
		})
	}
}

// What root allows in [config], and a person who is paired.
func TestDecideAllows(t *testing.T) {
	t.Parallel()
	rule := func(s string) func(*host) {
		return func(h *host) { h.both(own+".toml", "[config]\n", "[config]\n"+s+"\n") }
	}
	pair := func(h *host) {
		if err := SavePairing(h.Host, Pairing{Commit: sha, Channel: "telegram", ID: "987654321", At: h.Now}); err != nil {
			h.t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		setup, edit func(h *host)
		want        string // a line of the question
	}{
		"auto":           {rule(`allow_auto = ["config-repo"]`), func(h *host) { h.edit("config-repo.toml", `mode = "ask"`, `mode = "auto"`) }, `GATE config-repo.toml: mode: "ask" → "auto"`},
		"an empty watch": {rule(`allow_empty_watch = ["config-repo"]`), func(h *host) { h.edit("config-repo.toml", `paths = ["policy/**"]`, `paths = []`) }, "GATE config-repo.toml: watch.paths: "},
		"no host check":  {func(h *host) { rule("allow_host_check_off = true")(h); hostCheck(h) }, func(h *host) { h.edit("listener.toml", hostCheckText(h), "") }, "GATE listener.toml: host_check"},
		"a paired owner": {pair, func(h *host) { h.edit("listener.toml", `id = "123456789"`, `id = "987654321"`) }, "GATE listener.toml: approver"},
		"a paired chat": {pair, func(h *host) {
			h.edit("listener.toml", "", second)
			h.edit("listener.toml", "chat_id = 123456789", "chat_id = 987654321")
		}, "chat_id"},
		"a paired account with another name": {func(h *host) { two(h); pair(h) }, func(h *host) { h.edit("listener.toml", `name = "second-admin"`, `name = "third-admin"`) }, `approver["third-admin" on "telegram"].id`},
		"a paired right to reboot":           {func(h *host) { two(h); pair(h) }, func(h *host) { h.edit("listener.toml", `id = "987654321"`, "id = \"987654321\"\nreboot = true") }, `.reboot: not set → true`},
		"a right to update": {func(h *host) {
			h.both(own+".toml", `mode = "ask"`, "approvers = [\"owner\"]\nmode = \"ask\"")
			h.both("listener.toml", "", strings.Replace(second, "update = true\n", "", 1))
		}, func(h *host) {
			h.edit("listener.toml", `id = "987654321"`, "id = \"987654321\"\nupdate = true")
		}, `.update: not set → true`},
		"an approver less":      {two, func(h *host) { h.edit("listener.toml", second, "") }, `approver["second-admin" on "telegram"].name: "second-admin" → not set`},
		"a plugin with no sink": {nil, func(h *host) { h.files["plugins.toml"] = []byte(ownPlugin) }, "GATE plugins.toml: plugin"},
		"the same sink once more": {func(h *host) { ownSink(h, h.Etc+"/example-secret") }, func(h *host) {
			h.edit("example-app.toml", "", ownSinkText+"secret_file = \""+h.Etc+"/example-secret\"\n")
		}, "GATE example-app.toml: sink"},
		"a secret sink with summary": {ghSink, func(h *host) {
			h.edit("config-repo.toml", "name = \"deployments\"\n", "name = \"deployments\"\nsummary = true\n")
		}, "summary: not set → true"},
		"a host check":                  {nil, func(h *host) { h.edit("listener.toml", "", hostCheckText(h)) }, "GATE listener.toml: host_check"},
		"the source of a recipe in ask": {fromSource, func(h *host) { h.edit("plugins.toml", "lib/source-folder", "lib/source-other") }, "GATE plugins.toml: plugin"},
		"a new verifier beside an instance in auto": {func(h *host) { h.both("config-repo.toml", `mode = "ask"`, `mode = "auto"`) }, func(h *host) {
			h.files["plugins.toml"] = []byte(verifierPlugin)
		}, "GATE plugins.toml: plugin"},
		"a plugin with a user of its own": {func(h *host) { ownSink(h, h.Etc+"/example-secret") }, func(h *host) {
			h.edit("plugins.toml", "", strings.NewReplacer("sink-example", "sink-other", "example-sink", "other-sink").Replace(ownPlugin))
		}, "GATE plugins.toml: plugin"},
		"the source of a recipe in allow_auto": {func(h *host) {
			rule(`allow_auto = ["example-app"]`)(h)
			fromSource(h)
			h.both("example-app.toml", `mode = "ask"`, `mode = "auto"`)
		}, func(h *host) { h.edit("plugins.toml", "lib/source-folder", "lib/source-other") }, "GATE plugins.toml: plugin"},
		"another branch": {nil, func(h *host) { h.edit("config-repo.toml", `branch = "main"`, `branch = "next"`) }, `GATE config-repo.toml: repo.branch: "main" → "next"`},
		"a wider watch":  {nil, func(h *host) { h.edit("config-repo.toml", `"policy/**"`, `"policy/**", "more/**"`) }, "watch.paths"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			if c.setup != nil {
				c.setup(h)
			}
			c.edit(h)
			p, why := h.decide()
			if p == nil {
				t.Fatal(why)
			}
			if !strings.Contains(strings.Join(p.Lines, "\n"), c.want) {
				t.Fatalf("lines:\n%s\nwant %s", strings.Join(p.Lines, "\n"), c.want)
			}
		})
	}
}

// A pairing is for one commit, one channel, one account and one day.
func TestPairingIsNarrow(t *testing.T) {
	t.Parallel()
	good := Pairing{Commit: sha, Channel: "telegram", ID: "987654321"}
	for name, change := range map[string]func(*Pairing){
		"another commit":  func(p *Pairing) { p.Commit = strings.Repeat("a", 40) },
		"another account": func(p *Pairing) { p.ID = "987654322" },
		"another channel": func(p *Pairing) { p.Channel = "mail" },
		"too old":         func(p *Pairing) { p.At = p.At.Add(-PairingTTL - time.Second) },
		"of the future":   func(p *Pairing) { p.At = p.At.Add(time.Hour) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			p := good
			p.At = h.Now
			change(&p)
			if err := SavePairing(h.Host, p); err != nil {
				t.Fatal(err)
			}
			h.edit("listener.toml", "", second)
			if _, why := h.decide(); !strings.Contains(why, "One tap must not let a new account in") {
				t.Fatalf("got %q", why)
			}
		})
	}
}

// Every guarded change is a GATE line of its own with old and new, before
// the others, and more changes than one question shows are refused.
func TestLines(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.edit("config-repo.toml", `branch = "main"`, `branch = "next"`)
	h.edit("config-repo.toml", "[watch]", "[limits]\napproval_ttl = \"2h\"\n[watch]")
	h.edit("example-app.toml", "example-org/example-app-config", "example-org/other")
	p, why := h.decide()
	if p == nil {
		t.Fatal(why)
	}
	seen := false
	for _, l := range p.Lines {
		if !strings.HasPrefix(l, "GATE ") {
			seen = true
		} else if seen {
			t.Fatalf("a GATE line after another one:\n%s", strings.Join(p.Lines, "\n"))
		}
		if !strings.Contains(l, " → ") {
			t.Fatalf("no old and new: %s", l)
		}
	}
	all := strings.Join(p.Lines, "\n")
	for _, w := range []string{`GATE config-repo.toml: repo.branch: "main" → "next"`, `example-app-config.git" → "git@github.com:example-org/other.git"`} {
		if !strings.Contains(all, w) {
			t.Fatalf("no %q in\n%s", w, all)
		}
	}
	many := make([]string, 0, 400)
	for i := range 400 {
		many = append(many, fmt.Sprintf("%q", fmt.Sprintf("policy/folder-%d/**", i)))
	}
	h.edit("config-repo.toml", `"policy/**"`, `"policy/**", `+strings.Join(many, ", "))
	if _, why := h.decide(); !strings.Contains(why, "do not fit in one question") {
		t.Fatalf("got %.300q", why)
	}
}

// Check and summary run as the check user: they see only the view.
func TestCheckAndSummary(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	run := func(f func(*Cmd) int) (int, string) {
		h.out.Reset()
		h.commit()
		vf := filepath.Join(h.State, "view.json")
		if err := os.WriteFile(vf, h.view().Encode(), 0o600); err != nil {
			t.Fatal(err)
		}
		h.env = map[string]string{"PULLGATE_TREE": h.tree, "PULLGATE_SHA": sha, "PULLGATE_INSTANCE": own, "PULLGATE_CONFIG_FILE": vf}
		return f(h.cmd()), h.out.String()
	}
	if n, out := run((*Cmd).Check); n != ExitNothing {
		t.Fatalf("nothing to change: exit %d %s", n, out)
	}
	h.edit("config-repo.toml", `branch = "main"`, `branch = "next"`)
	if n, out := run((*Cmd).Check); n != ExitOK {
		t.Fatalf("a change: exit %d %s", n, out)
	}
	n, out := run((*Cmd).Summary)
	if warns, _ := message.SplitWarnings(out); n != ExitOK || !slices.Equal(warns, []string{`GATE config-repo.toml: repo.branch: "main" → "next"`}) {
		t.Fatalf("summary: exit %d %s", n, out)
	}
	h.edit("config-repo.toml", `mode = "ask"`, `mode = "auto"`)
	for _, f := range []func(*Cmd) int{(*Cmd).Check, (*Cmd).Summary} {
		if n, out := run(f); n != ExitFailed || !strings.Contains(out, "no tap") {
			t.Fatalf("auto: exit %d %s", n, out)
		}
	}
	for k, v := range map[string]string{"PULLGATE_CONFIG_FILE": "", "PULLGATE_TREE": "", "PULLGATE_INSTANCE": "config-repo"} {
		c := h.cmd()
		env := maps.Clone(h.env)
		env[k] = v
		c.Getenv = func(k string) string { return env[k] }
		if n := c.Check(); n != ExitFailed {
			t.Fatalf("%s=%q: exit %d", k, v, n)
		}
	}
}

// The view refuses a host whose config it may not show or cannot hold.
func TestHostViewRefuses(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change func(h *host)
		want   string
	}{
		"a secret": {func(h *host) {
			h.write("config-repo.toml", []byte(strings.Replace(h.read("config-repo.toml"), "example-host", "ghp_"+strings.Repeat("aB3", 12), 1)))
		}, "cannot be kept in a folder"},
		"two config instances": {func(h *host) {
			h.write("config-repo.toml", asConfigRepo(h.read(own+".toml")))
		}, "a host has one"},
		"a signed instance":       {func(h *host) { signed(h, "config-repo.toml") }, `has approval_level = "signed", but the config instance`},
		"a file of somebody else": {func(h *host) { _ = os.Chmod(filepath.Join(h.Etc, "listener.toml"), 0o666) }, "listener.toml"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			cfg := h.cfg()
			c.change(h)
			_, err := HostView(h.Host, cfg)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if strings.Contains(err.Error(), "aB3aB3") {
				t.Fatal("the error shows the secret")
			}
		})
	}
	h := newHost(t)
	f, errs := hostfolder.Parse(h.view().Files, h.options())
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	find(f, "config-repo").Config.Commands.CheckUser = "pullgate-check-host-config"
	if err := checkLevels(f, own, false); err == nil || !strings.Contains(err.Error(), "the same check_user") {
		t.Fatalf("a shared check user: %v", err)
	}
	if err := checkLevels(f, own, true); err != nil {
		t.Fatal(err)
	}
	cfg := h.cfg()
	cfg.Config = nil
	if _, err := HostView(h.Host, cfg); err == nil {
		t.Fatal("a view for an ordinary instance")
	}
}

// The hash changes with a file and with a rule of root, not with a pairing.
func TestHash(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	a := h.view().Hash()
	if err := SavePairing(h.Host, Pairing{Commit: sha, Channel: "telegram", ID: "1", At: h.Now}); err != nil {
		t.Fatal(err)
	}
	if h.view().Hash() != a {
		t.Fatal("a pairing changed the hash")
	}
	h.write("plugins.toml", []byte("# nothing\n"))
	b := h.view().Hash()
	h.both(own+".toml", "[config]", "[config]\nallow_host_check_off = true")
	if c := h.view().Hash(); a == b || b == c {
		t.Fatal("a change did not change the hash")
	}
	if Token(a, []string{"x", "y"}) == Token(a, []string{"x"}) {
		t.Fatal("the token does not bind the lines")
	}
}
