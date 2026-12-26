package doctor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/ghkeep"
	"github.com/code6x/pullgate/internal/ghkeep/ghkeeptest"
	"github.com/code6x/pullgate/internal/owned"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/testgit"
)

func init() {
	plugin.Register("doctortest", plugin.Contract{Version: 1, Ops: map[string]plugin.Op{"send": {}}})
}

func TestPluginCatalog(t *testing.T) {
	f := newFix(t)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\necho '{\"id\":\"example.tools/doctor-one\",\"version\":\"1.0.0\",\"contract\":\"doctortest\",\"contract_version\":1,\"operations\":[\"describe\",\"send\"]}'\n"
	f.write("etc/doctor-one", body, 0o755)
	sum := sha256.Sum256([]byte(body))
	entry := "[[plugin]]\nid = \"example.tools/doctor-one\"\ntype = \"doctortest\"\npath = \"" + filepath.Join(f.base, "etc", "doctor-one") + "\"\nversion = \"1.0.0\"\nuser = \"" + me.Username + "\"\nsha256 = \""
	f.write("etc/"+plugin.File, entry+hex.EncodeToString(sum[:])+"\"\n", 0o644)
	if n := f.run(); n != 0 {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	if out := f.out.String(); !strings.Contains(out, "ok       plugin example.tools/doctor-one: ") || !strings.Contains(out, "version 1.0.0, doctortest contract 1") {
		t.Fatal(out)
	}
	// The builtin verifier is shown with its version; its gh is only a
	// note when it is missing.
	if out := f.out.String(); !strings.Contains(out, "verifier code6x.pullgate/verify-gh: builtin, version ") || !strings.Contains(out, "verifier contract 1: recipe fetch checks each recipe with it") {
		t.Fatal(out)
	}
	// A wrong SHA-256 is a problem, and the plugin does not run.
	f.write("etc/"+plugin.File, entry+strings.Repeat("0", 64)+"\"\n", 0o644)
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "PROBLEM  plugin example.tools/doctor-one: plugin example.tools/doctor-one: the SHA-256 of") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	// A bad catalog is a problem.
	f.write("etc/"+plugin.File, "[[plugin]]\nid = \"short\"\n", 0o644)
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "PROBLEM  plugins: ") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
}

// The line of verify-gh names the gh that a recipe fetch with no --gh
// uses, and why: the host's gh, or the pinned gh that install.sh keeps.
// No gh is a note; a kept copy that changed is a problem, and never runs.
func TestBuiltinVerifierGH(t *testing.T) {
	f := newFix(t)
	old := verifierRule
	t.Cleanup(func() { verifierRule = old })
	dir := testgit.PrivateDir(t)
	verifierRule = ghkeeptest.Rule(t, dir)
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "but a recipe fetch cannot use a gh: no gh can check a recipe: there is no "+verifierRule.HostGH+", and there is no kept copy of the pinned gh") || !strings.Contains(f.out.String(), "Fix: send /update in the channel") {
		t.Fatalf("no gh: %d problems:\n%s", n, f.out.String())
	}
	good := ghkeeptest.Script("2.100.0", "")
	kept := ghkeeptest.Keep(t, verifierRule, good)
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "recipe fetch checks each recipe with it, with the pinned gh "+ghkeep.Version+" that install.sh keeps at "+kept+" (there is no "+verifierRule.HostGH+")") {
		t.Fatalf("the kept gh: %d problems:\n%s", n, f.out.String())
	}
	ghkeeptest.Host(t, verifierRule, good)
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "recipe fetch checks each recipe with it, with the host's gh "+verifierRule.HostGH+", gh 2.100.0") {
		t.Fatalf("a good host gh: %d problems:\n%s", n, f.out.String())
	}
	// A host gh that is too old: the kept gh.
	ghkeeptest.Host(t, verifierRule, ghkeeptest.Script("2.0.0", ""))
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "with the pinned gh "+ghkeep.Version+" that install.sh keeps at "+kept+" (the host's gh "+verifierRule.HostGH+" is gh 2.0.0, older than 2.93.0)") {
		t.Fatalf("an old host gh: %d problems:\n%s", n, f.out.String())
	}
	// A kept copy that changed is a problem, and does not run.
	if err := os.Remove(verifierRule.HostGH); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "ran")
	if err := os.WriteFile(kept, []byte(ghkeeptest.Script("2.100.0", "")+"touch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "PROBLEM  verifier code6x.pullgate/verify-gh: ") || !strings.Contains(f.out.String(), "the file changed after it was kept") {
		t.Fatalf("a changed kept gh: %d problems:\n%s", n, f.out.String())
	}
	// A host gh that others can write: a note, and it does not run.
	ghkeeptest.Keep(t, verifierRule, good)
	ghkeeptest.Host(t, verifierRule, ghkeeptest.Script("2.100.0", "touch "+marker))
	if err := os.Chmod(verifierRule.HostGH, 0o777); err != nil {
		t.Fatal(err)
	}
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "cannot use a gh: the host's gh cannot be used") {
		t.Fatalf("a gh others can write: %d problems:\n%s", n, f.out.String())
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a gh that fails a check was run")
	}
	// The public doctor (/doctor) never runs gh.
	if err := os.Chmod(verifierRule.HostGH, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = RunPublic(context.Background(), f.o)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the public doctor ran gh")
	}
}

// A gh that hangs does not hold doctor longer than its time limit.
func TestBuiltinVerifierGHHangs(t *testing.T) {
	f := newFix(t)
	oldRule, oldLimit := verifierRule, verifierGHLimit
	t.Cleanup(func() { verifierRule, verifierGHLimit = oldRule, oldLimit })
	dir := testgit.PrivateDir(t)
	verifierRule, verifierGHLimit = ghkeeptest.Rule(t, dir), 300*time.Millisecond
	started := filepath.Join(dir, "started")
	ghkeeptest.Host(t, verifierRule, "#!/bin/sh\ntouch "+started+"\nsleep 30\n")
	start := time.Now()
	f.run()
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("doctor waited %s for a gh that hangs", d)
	}
	if _, err := os.Stat(started); err != nil {
		t.Fatal("the fake gh did not start: the test does not test the time limit")
	}
	if !strings.Contains(f.out.String(), "a recipe fetch cannot use a gh: no gh can check a recipe: the host's gh "+verifierRule.HostGH+" prints no version") {
		t.Fatal(f.out.String())
	}
}

// The shipped verifier is shown also when the catalog replaces its entry
// or cannot be read: recipe fetch uses it from the binary.
func TestBuiltinVerifierWithoutTheCatalog(t *testing.T) {
	f := newFix(t)
	f.write("etc/"+plugin.File, "[[plugin]]\nid = \"short\"\n", 0o644)
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "verifier code6x.pullgate/verify-gh: builtin, version ") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	// A valid entry that replaces verify-gh: both lines.
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\necho '{\"id\":\"code6x.pullgate/verify-gh\",\"version\":\"1.0.0\",\"contract\":\"verifier\",\"contract_version\":1,\"operations\":[\"describe\",\"verify\"],\"can\":[\"github-actions\"]}'\n"
	f.write("etc/verify-own", body, 0o755)
	sum := sha256.Sum256([]byte(body))
	f.write("etc/"+plugin.File, "[[plugin]]\nid = \"code6x.pullgate/verify-gh\"\ntype = \"verifier\"\npath = \""+filepath.Join(f.base, "etc", "verify-own")+"\"\nversion = \"1.0.0\"\nuser = \""+me.Username+"\"\nsha256 = \""+hex.EncodeToString(sum[:])+"\"\n", 0o644)
	if n := f.run(); n != 0 {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	if out := f.out.String(); !strings.Contains(out, "verifier code6x.pullgate/verify-gh: builtin, version ") || !strings.Contains(out, "plugin code6x.pullgate/verify-gh: ") || !strings.Contains(out, "version 1.0.0, verifier contract 1") {
		t.Fatal(out)
	}
}

func TestSinkChecks(t *testing.T) {
	f := newFix(t)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\necho '{\"id\":\"example.tools/sink-one\",\"version\":\"1.0.0\",\"contract\":\"sink\",\"contract_version\":1,\"operations\":[\"describe\",\"publish\"],\"can\":[\"event\"]}'\n"
	f.write("etc/sink-one", body, 0o755)
	sum := sha256.Sum256([]byte(body))
	f.write("etc/"+plugin.File, "[[plugin]]\nid = \"example.tools/sink-one\"\ntype = \"sink\"\npath = \""+filepath.Join(f.base, "etc", "sink-one")+"\"\nversion = \"1.0.0\"\nuser = \""+me.Username+"\"\nsha256 = \""+hex.EncodeToString(sum[:])+"\"\n", 0o644)
	secret := filepath.Join(f.base, "etc", "hooks-secret")
	f.write("etc/hooks-secret", "0123456789abcdef0123\n", 0o600)
	cfgPath := filepath.Join(f.base, "etc", name+".toml")
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	f.write("etc/"+name+".toml", string(b)+"\n[[sink]]\nname = \"hooks\"\nplugin = \"example.tools/sink-one\"\nsecret_file = \""+secret+"\"\n", 0o600)
	if n := f.run(); n != 0 {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	if out := f.out.String(); !strings.Contains(out, "ok       instance config-repo: sink hooks: plugin example.tools/sink-one as user "+me.Username+"; sink hooks: 0 waiting, 0 delivered") {
		t.Fatal(out)
	}
	// A secret that others can read is a problem.
	f.write("etc/hooks-secret", "0123456789abcdef0123\n", 0o644)
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "must be a regular file owned by "+me.Username) {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	// A sink that is not in the catalog is a problem.
	f.write("etc/"+name+".toml", string(b)+"\n[[sink]]\nname = \"hooks\"\nplugin = \"example.tools/sink-none\"\n", 0o600)
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "the plugin example.tools/sink-none is not in") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
}

// A sink plugin that has the operation check: doctor calls it, and a
// "not OK" is a problem with the plugin's reason.
func TestSinkPluginCheck(t *testing.T) {
	f := newFix(t)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	flag := filepath.Join(f.base, "check-fails")
	body := "#!/bin/sh\ncase \"$1\" in\ndescribe) echo '{\"id\":\"example.tools/sink-two\",\"version\":\"1.0.0\",\"contract\":\"sink\",\"contract_version\":1,\"operations\":[\"describe\",\"publish\",\"check\"],\"can\":[\"event\"]}' ;;\n" +
		"check) if [ -e " + flag + " ]; then echo '{\"ok\":false,\"reason\":\"settings: url is not https\"}'; else echo '{\"ok\":true}'; fi ;;\nesac\n"
	f.write("etc/sink-two", body, 0o755)
	sum := sha256.Sum256([]byte(body))
	f.write("etc/"+plugin.File, "[[plugin]]\nid = \"example.tools/sink-two\"\ntype = \"sink\"\npath = \""+filepath.Join(f.base, "etc", "sink-two")+"\"\nversion = \"1.0.0\"\nuser = \""+me.Username+"\"\nsha256 = \""+hex.EncodeToString(sum[:])+"\"\n", 0o644)
	cfgPath := filepath.Join(f.base, "etc", name+".toml")
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	f.write("etc/"+name+".toml", string(b)+"\n[[sink]]\nname = \"hooks\"\nplugin = \"example.tools/sink-two\"\n[sink.settings]\nurl = \"http://hooks.example.com/\"\n", 0o600)
	if n := f.run(); n != 0 {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	f.write("check-fails", "", 0o600)
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "PROBLEM  instance config-repo: sink hooks: the plugin example.tools/sink-two says: settings: url is not https. Fix: correct [sink.settings]") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
}

// When the catalog sets another user for check than for publish, doctor
// does not run check (its answer would say nothing about the delivery):
// a note, and the plugin's check never runs.
func TestSinkPluginCheckOtherUser(t *testing.T) {
	f := newFix(t)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(f.base, "check-ran")
	body := "#!/bin/sh\ncase \"$1\" in\ndescribe) echo '{\"id\":\"example.tools/sink-three\",\"version\":\"1.0.0\",\"contract\":\"sink\",\"contract_version\":1,\"operations\":[\"describe\",\"publish\",\"check\"],\"can\":[\"event\"]}' ;;\n" +
		"check) touch " + ran + "; echo '{\"ok\":true}' ;;\nesac\n"
	f.write("etc/sink-three", body, 0o755)
	sum := sha256.Sum256([]byte(body))
	f.write("etc/"+plugin.File, "[[plugin]]\nid = \"example.tools/sink-three\"\ntype = \"sink\"\npath = \""+filepath.Join(f.base, "etc", "sink-three")+"\"\nversion = \"1.0.0\"\nuser = \""+me.Username+"\"\nsha256 = \""+hex.EncodeToString(sum[:])+"\"\n[plugin.users]\ncheck = \"nobody\"\n", 0o644)
	cfgPath := filepath.Join(f.base, "etc", name+".toml")
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	f.write("etc/"+name+".toml", string(b)+"\n[[sink]]\nname = \"hooks\"\nplugin = \"example.tools/sink-three\"\n", 0o600)
	f.run()
	if !strings.Contains(f.out.String(), "the plugin's check is not run: the catalog sets another user for check than for publish") {
		t.Fatal(f.out.String())
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("check ran as another user than publish")
	}
}

// TestBuiltinVerifierSigstore: doctor shows verify-sigstore with its
// version, and its trusted root: a missing or bad one is a note, not a
// problem; a good one is named.
func TestBuiltinVerifierSigstore(t *testing.T) {
	f := newFix(t)
	old := verifierSigstoreRoot
	t.Cleanup(func() { verifierSigstoreRoot = old })
	verifierSigstoreRoot = filepath.Join(f.base, "no-root.json")
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "verifier code6x.pullgate/verify-sigstore: builtin, version ") ||
		!strings.Contains(f.out.String(), "it has no trusted root yet ("+verifierSigstoreRoot+"), so it is not in use") ||
		strings.Contains(f.out.String(), "note     verifier code6x.pullgate/verify-sigstore") {
		t.Fatalf("no trusted root is fine: %d problems:\n%s", n, f.out.String())
	}
	dir := testgit.PrivateDir(t)
	verifierSigstoreRoot = filepath.Join(dir, "trusted-root.json")
	if err := os.WriteFile(verifierSigstoreRoot, []byte(`{"mediaType":"application/vnd.dev.sigstore.trustedroot+json;version=0.1"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "with the trusted root "+verifierSigstoreRoot+" (1)") {
		t.Fatalf("a good trusted root: %d problems:\n%s", n, f.out.String())
	}
	if err := os.Chmod(verifierSigstoreRoot, 0o666); err != nil {
		t.Fatal(err)
	}
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "but it has no trusted root it can use") {
		t.Fatalf("a trusted root that others can change: %d problems:\n%s", n, f.out.String())
	}
}

// doctor shows source-github, from the binary, with its version, and
// makes no request for it.
func TestBuiltinSourceGitHub(t *testing.T) {
	f := newFix(t)
	if n := f.run(); n != 0 {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	if out := f.out.String(); !strings.Contains(out, "source code6x.pullgate/source-github: builtin, version ") || !strings.Contains(out, "source contract 1") {
		t.Fatal(out)
	}
}

// [promotion] that names a sink whose plugin has no operation promotion
// is a problem: every commit would wait (code6x/pullgate#131).
func TestPromotionSinkWithoutTheOperation(t *testing.T) {
	f := newFix(t)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	ops := filepath.Join(f.base, "ops")
	f.write("ops", `"describe","publish"`, 0o600)
	body := "#!/bin/sh\necho '{\"id\":\"example.tools/sink-one\",\"version\":\"1.0.0\",\"contract\":\"sink\",\"contract_version\":1,\"operations\":['\"$(cat " + ops + ")\"'],\"can\":[\"event\"]}'\n"
	f.write("etc/sink-one", body, 0o755)
	sum := sha256.Sum256([]byte(body))
	f.write("etc/"+plugin.File, "[[plugin]]\nid = \"example.tools/sink-one\"\ntype = \"sink\"\npath = \""+filepath.Join(f.base, "etc", "sink-one")+"\"\nversion = \"1.0.0\"\nuser = \""+me.Username+"\"\nsha256 = \""+hex.EncodeToString(sum[:])+"\"\n", 0o644)
	cfgPath := filepath.Join(f.base, "etc", name+".toml")
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	// Named, and taken as the only sink that may answer (no sink key).
	for _, key := range []string{"sink = \"hooks\"\n", ""} {
		f.write("ops", `"describe","publish"`, 0o600)
		f.write("etc/"+name+".toml", string(b)+"\n[promotion]\nfrom = \"test-host\"\n"+key+"\n[[sink]]\nname = \"hooks\"\nplugin = \"example.tools/sink-one\"\n", 0o600)
		if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "[promotion] asks this sink, but the plugin example.tools/sink-one has no operation promotion") {
			t.Fatalf("%q: %d problems:\n%s", key, n, f.out.String())
		}
		f.write("ops", `"describe","publish","promotion"`, 0o600)
		if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "[promotion] asks this sink: the plugin example.tools/sink-one decides when a commit is asked") {
			t.Fatalf("%q: %d problems:\n%s", key, n, f.out.String())
		}
	}
	// promotion as another user than publish cannot read the secret.
	f.write("etc/"+plugin.File, "[[plugin]]\nid = \"example.tools/sink-one\"\ntype = \"sink\"\npath = \""+filepath.Join(f.base, "etc", "sink-one")+"\"\nversion = \"1.0.0\"\nuser = \""+me.Username+"\"\nsha256 = \""+hex.EncodeToString(sum[:])+"\"\n[plugin.users]\npromotion = \"nobody\"\n", 0o644)
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "another user for promotion than for publish") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
}

// roomDescribe is the answer of describe of a channel that is not
// channel-telegram.
const roomDescribe = `{"id":"example.chat/channel-room","version":"1.0.0","contract":"channel","contract_version":1,"operations":["describe","serve"],"can":["question","decision","command","notice"]}`

// TestOtherChannelPlugin: doctor has a line for each channel, with any
// plugin, and checks the owner and the mode of its secret. The checks of
// a bot and a chat run only for channel-telegram (DESIGN.md section 30).
func TestOtherChannelPlugin(t *testing.T) {
	setup := func(t *testing.T, first bool) *fix {
		f := newFix(t)
		t.Setenv("CREDENTIALS_DIRECTORY", "")
		f.o.Telegram = true
		f.o.LookupUser = func(string) error { return nil }
		me, err := user.Current()
		if err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\ncat >/dev/null\necho '" + roomDescribe + "'\n"
		f.write("etc/channel-room", script, 0o755)
		sum := sha256.Sum256([]byte(script))
		f.write("etc/"+plugin.File, "[[plugin]]\nid = \"example.chat/channel-room\"\ntype = \"channel\"\npath = \""+filepath.Join(f.base, "etc", "channel-room")+"\"\nversion = \"1.0.0\"\nuser = \""+me.Username+"\"\nsha256 = \""+hex.EncodeToString(sum[:])+"\"\n", 0o644)
		b, err := os.ReadFile(f.o.Listener)
		if err != nil {
			t.Fatal(err)
		}
		var keep []string
		for _, l := range strings.Split(string(b), "\n") {
			if k, _, _ := strings.Cut(l, " ="); k == "owner_id" || k == "chat_id" || k == "api_url" || k == "token_file" {
				continue
			}
			keep = append(keep, l)
		}
		room := "\n[[channel]]\nname = \"room\"\nplugin = \"example.chat/channel-room\"\nsettings = { server = \"https://chat.example.com\" }\n"
		tg := fmt.Sprintf("\n[[channel]]\nname = \"telegram\"\nplugin = \"code6x.pullgate/channel-telegram\"\nsecret_file = %q\nsettings = { chat_id = 42, api_url = %q }\n", filepath.Join(f.base, "etc/bot-token"), f.tg.URL)
		who := "\n[[approver]]\nname = \"owner\"\nchannel = \"room\"\nid = \"@owner:chat.example.com\"\nupdate = true\n"
		body := strings.Join(keep, "\n") + tg + room + who + strings.NewReplacer("\"room\"", "\"telegram\"", "@owner:chat.example.com", "42").Replace(who)
		if first {
			body = strings.Join(keep, "\n") + room + who
		}
		f.write("etc/listener.toml", body, 0o600)
		f.write("etc/channel-room.secret", "room-key-of-the-test\n", 0o600)
		f.enabled["pullgate-channel@room.service"] = "enabled"
		return f
	}
	t.Run("the only channel", func(t *testing.T) {
		f := setup(t, true)
		n := f.run()
		out := f.out.String()
		if n != 0 || !strings.Contains(out, "ok       channel room: plugin example.chat/channel-room, ") || !strings.Contains(out, "ok       secret of the channel room: "+filepath.Join(f.base, "etc/bot-token")) {
			t.Fatalf("%d problems:\n%s", n, out)
		}
		if strings.Contains(out, "getMe") || strings.Contains(out, " bot token: ") || len(f.tg.Messages()) != 0 {
			t.Fatalf("a check of Telegram on a host without Telegram:\n%s", out)
		}
		// The secret that others can read, or that is missing.
		if err := os.Chmod(filepath.Join(f.base, "etc/bot-token"), 0o644); err != nil {
			t.Fatal(err)
		}
		if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "PROBLEM  secret of the channel room: ") {
			t.Fatalf("a secret that others can read: %d problems:\n%s", n, f.out.String())
		}
		if err := os.Remove(filepath.Join(f.base, "etc/bot-token")); err != nil {
			t.Fatal(err)
		}
		if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "PROBLEM  secret of the channel room: ") {
			t.Fatalf("no secret: %d problems:\n%s", n, f.out.String())
		}
	})
	t.Run("after listener accept", func(t *testing.T) {
		// The baseline of a paired host, after pullgate listener accept:
		// it holds listener.toml, and no longer the token of Telegram.
		f := setup(t, true)
		h, err := owned.ListenerFileHash(f.o.Listener, f.o.UID)
		if err != nil {
			t.Fatal(err)
		}
		for want, entries := range map[int]map[string]string{0: {"listener.toml": h}, 1: {"listener.toml": h, "bot-token": owned.Hash([]byte("the old token\n"))}} {
			if err := owned.Save(f.o.StateDir, entries); err != nil {
				t.Fatal(err)
			}
			if n := f.run(); n != want {
				t.Fatalf("%d problems, want %d:\n%s", n, want, f.out.String())
			}
		}
	})
	t.Run("two channels with one uid", func(t *testing.T) {
		f := setup(t, false)
		f.o.LookupIDs = func(string) (int, int, error) { return 990, 990, nil }
		if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "PROBLEM  channels: ") || !strings.Contains(f.out.String(), "shares a uid or group with") {
			t.Fatalf("%d problems:\n%s", n, f.out.String())
		}
	})
	t.Run("a later channel with no user", func(t *testing.T) {
		f := setup(t, false)
		f.o.LookupUser = func(n string) error {
			if n == "pullgate-room" {
				return errors.New("no such user")
			}
			return nil
		}
		if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "useradd --system --no-create-home pullgate-room") {
			t.Fatalf("want one problem with the fix, got %d:\n%s", n, f.out.String())
		}
	})
	t.Run("beside Telegram", func(t *testing.T) {
		f := setup(t, false)
		n := f.run()
		out := f.out.String()
		for _, want := range []string{
			"ok       channel telegram: plugin code6x.pullgate/channel-telegram, ",
			"ok       channel room: plugin example.chat/channel-room, ", "runs it as pullgate-room",
			"ok       secret of the channel room: " + filepath.Join(f.base, "etc/channel-room.secret"),
			"ok       telegram: the token works",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("%d problems, no line %q:\n%s", n, want, out)
			}
		}
		if n != 0 || strings.Contains(out, "room-key-of-the-test") {
			t.Fatalf("%d problems, or the secret is shown:\n%s", n, out)
		}
		// A plugin file that is not the one of the catalog.
		f.write("etc/channel-room", "#!/bin/sh\necho changed\n", 0o755)
		if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "PROBLEM  channel room: ") || !strings.Contains(f.out.String(), "SHA-256") {
			t.Fatalf("a changed plugin: %d problems:\n%s", n, f.out.String())
		}
		// No catalog entry.
		f.write("etc/"+plugin.File, "", 0o644)
		if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "PROBLEM  channel room: ") || !strings.Contains(f.out.String(), "not in the catalog") {
			t.Fatalf("no catalog entry: %d problems:\n%s", n, f.out.String())
		}
	})
}

// Doctor checks the approval channel of listener.toml like a used
// plugin: its file, its pin, its user and describe (DESIGN.md section
// 30).
func TestChannelPlugin(t *testing.T) {
	f := newFix(t)
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "channel telegram: plugin code6x.pullgate/channel-telegram, ") || !strings.Contains(f.out.String(), "pullgate channel-exec runs it as") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	for name, tc := range map[string]struct{ script, want string }{
		"cannot approve": {"#!/bin/sh\ncat >/dev/null\necho '" + strings.Replace(channelDescribe, `"question","decision",`, "", 1) + "'\n", "cannot show a question"},
		"question alone": {"#!/bin/sh\ncat >/dev/null\necho '" + strings.Replace(channelDescribe, `"decision",`, "", 1) + "'\n", "go together"},
		"another word":   {"#!/bin/sh\ncat >/dev/null\necho '" + strings.Replace(channelDescribe, `"notice"`, `"approve"`, 1) + "'\n", "not a word of the channel contract"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFix(t)
			f.channelScript = tc.script
			f.write("etc/"+plugin.File, "", 0o644)
			if n := f.run(); n == 0 || !strings.Contains(f.out.String(), tc.want) {
				t.Fatalf("%d problems:\n%s", n, f.out.String())
			}
		})
	}
	// A channel file that changed after the catalog pinned it.
	f = newFix(t)
	if err := os.WriteFile(filepath.Join(f.base, "etc", "channel-telegram"), []byte("#!/bin/sh\necho changed\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "PROBLEM  channel telegram: plugin code6x.pullgate/channel-telegram: ") || !strings.Contains(f.out.String(), "SHA-256") {
		t.Fatalf("a changed channel: %d problems:\n%s", n, f.out.String())
	}
	// A channel plugin that is not in the catalog, or of another type.
	f = newFix(t)
	f.noChannel = true
	f.write("etc/"+plugin.File, "", 0o644)
	// The builtin entry is the binary in /usr/local/bin: replace it by a
	// sink of the same id.
	me, _ := user.Current()
	sum := sha256.Sum256([]byte("#!/bin/sh\n"))
	if err := os.WriteFile(filepath.Join(f.base, "etc", "not-a-channel"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.write("etc/"+plugin.File, "[[plugin]]\nid = \"code6x.pullgate/channel-telegram\"\ntype = \"sink\"\npath = \""+filepath.Join(f.base, "etc", "not-a-channel")+"\"\nversion = \"1.0.0\"\nuser = \""+me.Username+"\"\nsha256 = \""+hex.EncodeToString(sum[:])+"\"\n", 0o644)
	if n := f.run(); n == 0 || !strings.Contains(f.out.String(), "of the type \"sink\", not \"channel\"") {
		t.Fatalf("a channel of another type: %d problems:\n%s", n, f.out.String())
	}
}
