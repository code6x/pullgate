package hostfolder

import (
	"maps"
	"strings"
	"testing"
)

// parsed is the folder of files, which must be good.
func parsed(t *testing.T, files map[string][]byte) *Folder {
	t.Helper()
	f, errs := Parse(files, Options{})
	if len(errs) > 0 {
		t.Fatal(text(errs))
	}
	return f
}

func lines(t *testing.T, a, b map[string][]byte) string {
	t.Helper()
	cs, err := Diff(parsed(t, a), parsed(t, b), Options{})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, c := range cs {
		out.WriteString(c.Line() + "\n")
	}
	return out.String()
}

func TestDiffSame(t *testing.T) {
	if got := lines(t, exampleFiles(t), exampleFiles(t)); got != "" {
		t.Fatalf("the same folder:\n%s", got)
	}
}

// Each row is one edit of the example and the lines that it must give,
// all of them.
func TestDiffKeys(t *testing.T) {
	const (
		li, conf, rec = "listener.toml", "config-repo.toml", "example-app.recipe.toml"
		none          = "        "
	)
	for _, c := range []struct{ name, file, old, new, want string }{
		{"the owner", li, `id = "123456789"`, `id = "987654321"`, GateMark + ` listener.toml: approver["owner" on "telegram"].id: "123456789" → "987654321"`},
		{"the chat", li, `chat_id = 123456789`, `chat_id = -100123`, GateMark + ` listener.toml: channel["telegram"].settings.chat_id: 123456789 → -100123`},
		{"a new approver", li, "[[approver]]", "[[approver]]\nname = \"new\"\nchannel = \"telegram\"\nid = \"5\"\n\n[[approver]]",
			GateMark + ` listener.toml: approver (order): not set → "new" on "telegram", "owner" on "telegram"` + "\n" +
				GateMark + ` listener.toml: approver["new" on "telegram"].channel: not set → "telegram"` + "\n" +
				GateMark + ` listener.toml: approver["new" on "telegram"].id: not set → "5"` + "\n" +
				GateMark + ` listener.toml: approver["new" on "telegram"].name: not set → "new"`},
		{"may not reboot", li, "\nreboot = true", "", GateMark + ` listener.toml: approver["owner" on "telegram"].reboot: true → not set`},
		{"the mode", conf, `mode = "ask"`, `mode = "auto"`, GateMark + ` config-repo.toml: mode: "ask" → "auto"`},
		{"on failure", conf, `on_failure = "pause"`, `on_failure = "rollback"`, GateMark + ` config-repo.toml: on_failure: "pause" → "rollback"`},
		{"watch", conf, `["policy/**"]`, `[]`, GateMark + ` config-repo.toml: watch.paths: ["policy/**"] → []`},
		{"a limit", conf, "", "\n[limits]\nallow_older = true\n", GateMark + ` config-repo.toml: limits.allow_older: not set → true`},
		{"the url", conf, `example-org/config-repo.git`, `example-org/other.git`, GateMark + ` config-repo.toml: repo.url: "git@github.com:example-org/config-repo.git" → "git@github.com:example-org/other.git"`},
		{"the branch", conf, `branch = "main"`, `branch = "live"`, GateMark + ` config-repo.toml: repo.branch: "main" → "live"`},
		{"the folder", conf, `branch = "main"`, "branch = \"main\"\ndir = \"app\"", GateMark + ` config-repo.toml: repo.dir: not set → "app"`},
		{"the deploy key", conf, `/etc/pullgate/config-repo.key`, `/etc/pullgate/other.key`, GateMark + ` config-repo.toml: repo.deploy_key: "/etc/pullgate/config-repo.key" → "/etc/pullgate/other.key"`},
		{"a command", conf, `apply.sh"]`, `apply.sh", "--force"]`, GateMark + ` config-repo.toml: commands.apply: ["/usr/local/lib/config-repo/apply.sh"] → ["/usr/local/lib/config-repo/apply.sh", "--force"]`},
		{"the check user", conf, `pullgate-check-config-repo`, `pullgate-check-x`, GateMark + ` config-repo.toml: commands.check_user: "pullgate-check-config-repo" → "pullgate-check-x"`},
		{"approvers of an instance", conf, `mode = "ask"`, "mode = \"ask\"\napprovers = [\"owner\"]", GateMark + ` config-repo.toml: approvers: not set → ["owner"]`},
		{"a control character", conf, `["policy/**"]`, `["policy/\u202e\u001bJ"]`, GateMark + ` config-repo.toml: watch.paths: ["policy/**"] → ["policy/\u202e\x1bJ"]`},
		{"an invisible character", conf, `["policy/**"]`, "[\"policy\ufe0f/**\"]", GateMark + ` config-repo.toml: watch.paths: ["policy/**"] → ["policy\ufe0f/**"]`},
		{"a letter that looks the same", conf, `["policy/**"]`, "[\"p\u043elicy/**\"]", GateMark + ` config-repo.toml: watch.paths: ["policy/**"] → ["p\u043elicy/**"]`},
		{"the host name", conf, `host = "example-host"`, `host = "example-host-2"`, GateMark + ` config-repo.toml: host: "example-host" → "example-host-2"`},
		{"a check that has no time", conf, "[commands]", "[commands]\ncheck_timeout = \"1ms\"", GateMark + ` config-repo.toml: commands.check_timeout: not set → "1ms"`},
		{"a drift report that has no time", conf, "[commands]", "[commands]\ndrift_timeout = \"1ms\"", GateMark + ` config-repo.toml: commands.drift_timeout: not set → "1ms"`},
		{"a timeout", conf, "[commands]", "[commands]\napply_timeout = \"20m\"", none + `config-repo.toml: commands.apply_timeout: not set → "20m"`},
		{"a comment", conf, "", "\n# more\n", none + `config-repo.toml: the same settings → only comments or the layout changed`},
		{"the hash of the same version", rec, `0000"`, `0001"`, GateMark + ` example-app.recipe.toml: sha256: "` + strings.Repeat("0", 64) + `" → "` + strings.Repeat("0", 63) + `1"`},
		{"the instance of the recipe", rec, `"example" `, `"other" `, GateMark + ` example-app.recipe.toml: recipe_instance: "example" → "other"`},
		{"the signer", rec, "", "signer_workflow = \".github/workflows/x.yml\"\n", GateMark + ` example-app.recipe.toml: signer_workflow: not set → ".github/workflows/x.yml"`},
	} {
		if got := strings.TrimSuffix(lines(t, exampleFiles(t), with(t, c.file, c.old, c.new)), "\n"); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

// The keys of [host_check] guard the gate, each one.
func TestDiffHostCheck(t *testing.T) {
	old := with(t, "listener.toml", "", "\n[host_check]\ncommand = [\"/usr/local/sbin/host-check\"]\ninterval = \"1h\"\nheartbeat_url_file = \"/etc/pullgate/heartbeat\"\n")
	off := maps.Clone(old)
	off["listener.toml"] = []byte(strings.Replace(strings.Replace(string(old["listener.toml"]), `"1h"`, `"off"`, 1), "heartbeat_url_file = \"/etc/pullgate/heartbeat\"\n", "", 1))
	want := GateMark + ` listener.toml: host_check.heartbeat_url_file: "/etc/pullgate/heartbeat" → not set` + "\n" +
		GateMark + ` listener.toml: host_check.interval: "1h" → "off"` + "\n"
	if got := lines(t, old, off); got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
	if got := lines(t, old, exampleFiles(t)); !strings.Contains(got, GateMark+` listener.toml: host_check.command: ["/usr/local/sbin/host-check"] → not set`) {
		t.Errorf("a removed [host_check]:\n%s", got)
	}
}

// A new version of the same recipe has no mark; another recipe, or another
// command with it, has one.
func TestDiffRecipeVersion(t *testing.T) {
	bump := func(f func(string) string) map[string][]byte {
		files := exampleFiles(t)
		for _, n := range []string{"example-app.toml", "example-app.recipe.toml"} {
			files[n] = []byte(f(strings.ReplaceAll(string(files[n]), "1.2.3", "1.3.0")))
		}
		return files
	}
	got := lines(t, exampleFiles(t), bump(func(s string) string { return strings.Replace(s, strings.Repeat("0", 64), strings.Repeat("1", 64), 1) }))
	if strings.Contains(got, GateMark) || strings.Count(got, "\n") != 4 || !strings.Contains(got, `commands.apply: [`) || !strings.Contains(got, "sha256: ") {
		t.Errorf("a new version:\n%s", got)
	}
	got = lines(t, exampleFiles(t), bump(func(s string) string { return strings.Replace(s, `apply.sh"`, `apply.sh", "--x"`, 1) }))
	if strings.Count(got, GateMark) != 1 || !strings.Contains(got, GateMark+" example-app.toml: commands.apply:") {
		t.Errorf("a new version with another command:\n%s", got)
	}
	// Another file name with the version in it, and a file besides the recipe
	// whose path only looks like it.
	got = lines(t, exampleFiles(t), bump(func(s string) string { return strings.Replace(s, "example_1.3.0_recipe", "example_VERSION_recipe", 1) }))
	if !strings.Contains(got, GateMark+" example-app.recipe.toml: recipe:") {
		t.Errorf("a file name with VERSION:\n%s", got)
	}
	const dir = "/usr/local/lib/pullgate/recipes/example-org/example-recipe/"
	for _, arg := range []string{"/opt/mirror" + dir + "V/apply.sh", dir + "V", "cat " + dir + "V/x", "--lib=/x" + dir + "V/x"} {
		at := func(v string) map[string][]byte {
			files := with(t, "example-app.toml", "1.2.3/apply.sh\"", "1.2.3/apply.sh\", \""+strings.ReplaceAll(arg, "V", "1.2.3")+"\"")
			for _, n := range []string{"example-app.toml", "example-app.recipe.toml"} {
				files[n] = []byte(strings.ReplaceAll(string(files[n]), "1.2.3", v))
			}
			return files
		}
		if got = lines(t, at("1.2.3"), at("1.3.0")); !strings.Contains(got, GateMark+" example-app.toml: commands.apply:") {
			t.Errorf("%s has no mark:\n%s", arg, got)
		}
	}
	got = lines(t, exampleFiles(t), bump(func(s string) string { return strings.ReplaceAll(s, "example-recipe", "other-recipe") }))
	if strings.Count(got, "\n") != strings.Count(got, GateMark) || !strings.Contains(got, "example-app.recipe.toml: recipe:") {
		t.Errorf("another project:\n%s", got)
	}
}

// An older version may have a hole that is fixed: it is no harmless bump.
func TestDiffRecipeDowngrade(t *testing.T) {
	files := exampleFiles(t)
	for _, n := range []string{"example-app.toml", "example-app.recipe.toml"} {
		files[n] = []byte(strings.ReplaceAll(string(files[n]), "1.2.3", "1.2.2"))
	}
	got := lines(t, exampleFiles(t), files)
	if got == "" || strings.Count(got, "\n") != strings.Count(got, GateMark) {
		t.Errorf("a downgrade:\n%s", got)
	}
	for _, c := range []struct {
		a, b string
		want bool
	}{{"1.10.0", "1.9.0", true}, {"1.9.0", "1.10.0", false}, {"2.0.0", "1.9.9", true}, {"1.0.0", "1.0.0", false}, {"1.0.0-rc", "0.1.0", false}, {"x", "0.1.0", false}, {"99999999999999999999.0.0", "1.0.0", false}} {
		if higher(c.a, c.b) != c.want {
			t.Errorf("higher(%s, %s) is not %v", c.a, c.b, c.want)
		}
	}
}

// The key type of a known hosts line is text of the folder: it writes no
// control character and no mark of its own into the line.
func TestDiffHostileKeyType(t *testing.T) {
	a := exampleFiles(t)
	b := maps.Clone(a)
	b["config-repo.known_hosts"] = []byte(strings.ReplaceAll(string(a["config-repo.known_hosts"]), "ssh-ed25519", "ssh-ed25519\u202e\x1b[2J],→"))
	f, errs := Parse(b, Options{})
	if len(errs) > 0 {
		return // refused: as good
	}
	cs, err := Diff(parsed(t, a), f, Options{})
	if err != nil || len(cs) != 1 {
		t.Fatalf("%v %v", cs, err)
	}
	if l := cs[0].Line(); strings.ContainsAny(l, "\u202e\x1b") || !strings.HasPrefix(l, GateMark) || !strings.Contains(l, `→ ["github.com ssh-ed25519`) {
		t.Errorf("%q", l)
	}
}

// A new entry of an allow list does not look like a change of another.
func TestDiffAllowList(t *testing.T) {
	entry := func(repo string) string { return "\n[[add.telegram_allow]]\nrepo = \"example-org/" + repo + "\"\n" }
	old := with(t, "listener.toml", "", "\n[add]\ntelegram = true\n"+entry("b"))
	cur := with(t, "listener.toml", "", "\n[add]\ntelegram = true\n"+entry("a")+entry("b"))
	got := lines(t, old, cur)
	if strings.Contains(got, `"example-org/b"].repo`) || !strings.Contains(got, `add.telegram_allow["example-org/a"].repo: not set → "example-org/a"`) {
		t.Errorf("%s", got)
	}
}

// An inline list of tables is compared as [[...]] is, and one repo may have
// an entry for each of its signer workflows.
func TestDiffInlineTables(t *testing.T) {
	inline := func(id string) map[string][]byte {
		files := with(t, "listener.toml", "[[approver]]\nname = \"owner\"\nchannel = \"telegram\"\nid = \"123456789\"\nupdate = true\nreboot = true", "")
		files["listener.toml"] = append([]byte("approver = [{name = \"owner\", channel = \"telegram\", id = \"123456789\", update = true, reboot = true}, {name = \"b\", channel = \"telegram\", id = \""+id+"\"}]\n"), files["listener.toml"]...)
		return files
	}
	if got, want := lines(t, inline("5"), inline("6")), GateMark+` listener.toml: approver["b" on "telegram"].id: "5" → "6"`+"\n"; got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
	allow := func(more string) map[string][]byte {
		return with(t, "listener.toml", "", "\n[add]\ntelegram = true\ntelegram_allow = ["+more+"{repo = \"example-org/a\"}]\n")
	}
	got := lines(t, allow(""), allow(`{repo = "example-org/a", signer_workflow = ".github/workflows/x.yml"}, `))
	if strings.Contains(got, `["example-org/a"].`) || !strings.Contains(got, `add.telegram_allow["example-org/a" on ".github/workflows/x.yml"].signer_workflow: not set →`) {
		t.Errorf("a second workflow:\n%s", got)
	}
	if value(1.0) != "1.0" || value(int64(1)) != "1" || value(1e300) != "1e+300" {
		t.Error("the types of numbers look the same")
	}
}

func TestDiffFiles(t *testing.T) {
	a := exampleFiles(t)
	b := maps.Clone(a)
	delete(b, "example-app.toml")
	delete(b, "example-app.recipe.toml")
	b["listener.toml"] = []byte(strings.Replace(string(a["listener.toml"]), `, "example-app"`, "", 1))
	b["README.md"] = []byte("notes\n")
	got := lines(t, a, b)
	for _, w := range []string{
		GateMark + ` listener.toml: instances: ["config-repo", "example-app"] → ["config-repo"]`,
		GateMark + ` example-app.toml: a file → removed`,
		GateMark + ` example-app.toml: mode: "ask" → not set`,
		GateMark + ` example-app.recipe.toml: a file → removed`,
		`        README.md: no file → a new file`,
	} {
		if !strings.Contains(got, w+"\n") {
			t.Errorf("no %q:\n%s", w, got)
		}
	}
	// Known hosts: the host and the fingerprint, also for only a layout.
	c := maps.Clone(a)
	c["config-repo.known_hosts"] = []byte("# x\n" + strings.Replace(string(a["config-repo.known_hosts"]), "github.com ssh", "github.com,192.0.2.1 ssh", 1))
	if got = lines(t, a, c); !strings.Contains(got, GateMark+` config-repo.known_hosts: host keys: ["github.com" ssh-ed25519 SHA256:`) || !strings.Contains(got, `→ ["github.com,192.0.2.1" ssh-ed25519 SHA256:`) {
		t.Errorf("known hosts:\n%s", got)
	}
}

// The order of the channels says which one is the first.
func TestDiffChannelOrder(t *testing.T) {
	second := "[[channel]]\nname = \"second\"\nplugin = \"code6x.pullgate/channel-telegram\"\n[channel.settings]\nchat_id = 5\n\n"
	last := with(t, "listener.toml", "[[approver]]", second+"[[approver]]")
	first := with(t, "listener.toml", "[[channel]]", second+"[[channel]]")
	want := GateMark + ` listener.toml: channel (order): "telegram", "second" → "second", "telegram"` + "\n"
	if got := lines(t, last, first); got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
}

// A key that no list knows is marked: fail closed.
func TestGateUnknownKey(t *testing.T) {
	in := &Instance{}
	if !gate("a.toml", "limits.some_new_key", in, in, Options{}) || !gate("a.toml", "commands.new_timeout", in, in, Options{}) || gate("a.toml", "commands.apply_timeout", in, in, Options{}) {
		t.Error("only the harmless keys have no mark")
	}
}

// Field has no element of a table array in it, whatever its name holds.
func TestField(t *testing.T) {
	for key, want := range map[string]string{
		`approver["owner" on "telegram"].id`:            "approver.id",
		"approver (order)":                              "approver",
		`plugin["a.b/c"].users.publish`:                 "plugin.users.publish",
		`sink["x\"] .id[\\"].settings.url`:              "sink.settings.url",
		`sink["x"#2].name`:                              "sink.name",
		`add.telegram_allow["o/r" on "w[1].yml"].repo`:  "add.telegram_allow.repo",
		`channel["telegram"].settings."chat_id\"[x].y"`: `channel.settings."chat_id\"[x].y"`,
		"repo.url": "repo.url",
		"":         "",
	} {
		if got := (Change{Key: key}).Field(); got != want {
			t.Errorf("%s: %q, want %q", key, got, want)
		}
	}
}
