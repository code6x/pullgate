package hostfolder

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const example = "../../contrib/examples/host-folder/pullgate"

func exampleFiles(t *testing.T) map[string][]byte {
	t.Helper()
	files, err := ReadDir(example)
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// with is the example folder with old replaced by new in one file. old ""
// appends new; a file that is not there is made.
func with(t *testing.T, file, old, new string) map[string][]byte {
	t.Helper()
	files := exampleFiles(t)
	s := string(files[file])
	if old != "" && !strings.Contains(s, old) {
		t.Fatalf("%s has no %q", file, old)
	}
	if old == "" {
		s += new
	} else {
		s = strings.Replace(s, old, new, 1)
	}
	files[file] = []byte(s)
	return files
}

func text(errs []error) string {
	var b strings.Builder
	for _, e := range errs {
		b.WriteString(e.Error() + "\n")
	}
	return b.String()
}

func TestExampleFolder(t *testing.T) {
	f, errs := Parse(exampleFiles(t), Options{})
	if len(errs) > 0 {
		t.Fatal(text(errs))
	}
	if len(f.Instances) != 2 || f.Instances[0].Name != "config-repo" || f.Instances[1].Name != "example-app" {
		t.Fatalf("instances: %+v", f.Instances)
	}
	if f.Instances[0].Recipe != nil || f.Instances[0].KnownHosts == nil {
		t.Fatalf("config-repo: %+v", f.Instances[0])
	}
	if r := f.Instances[1].Recipe; r == nil || r.Src.Slug() != "example-org/example-recipe" || r.Src.Version != "1.2.3" || r.RecipeInstance != "example" {
		t.Fatalf("recipe: %+v", r)
	}
	if len(f.Notes) != 0 {
		t.Fatalf("notes: %v", f.Notes)
	}
}

// Two recipes of one project and version need the same folder on the host
// (OWNER/REPO/X.Y.Z), so bootstrap can set up only one of them.
func TestTwoRecipesOfOneVersion(t *testing.T) {
	const (
		release = "https://github.com/example-org/example-recipe/releases/download/"
		zeros   = "0000000000000000000000000000000000000000000000000000000000000000" // of example-app
		other   = "1111111111111111111111111111111111111111111111111111111111111111"
		named   = "project = \"example-org/example-recipe\"\nversion = \"1.2.3\"\nfile = \"example_1.2.3_recipe.tar.gz\"\nsource = \"example.tools/source-folder\"\nbase = \"https://files.example.com/releases\"\n"
	)
	url := func(file string) string { return "recipe = \"" + release + file + "\"\n" }
	for name, c := range map[string]struct {
		recipe, sum string // of config-repo
		ok          bool
	}{
		"the same recipe":        {url("v1.2.3/example_1.2.3_recipe.tar.gz"), zeros, true},
		"the same tarball":       {url("v1.2.3/copy_1.2.3_recipe.tar.gz"), zeros, true},
		"another version":        {url("v1.2.4/other_1.2.4_recipe.tar.gz"), other, true},
		"another recipe":         {url("v1.2.3/other_1.2.3_recipe.tar.gz"), other, false},
		"another release source": {named, zeros, false},
	} {
		files := with(t, "config-repo.recipe.toml", "", c.recipe+"sha256 = \""+c.sum+"\"\n")
		files["plugins.toml"] = []byte("[[plugin]]\nid = \"example.tools/source-folder\"\ntype = \"source\"\npath = \"/usr/local/lib/x\"\nversion = \"1\"\nsha256 = \"" + zeros + "\"\nuser = \"pullgate-source\"\n")
		_, errs := Parse(files, Options{})
		if c.ok && len(errs) > 0 {
			t.Errorf("%s: %s", name, text(errs))
		}
		if got := text(errs); !c.ok && (len(errs) != 1 || !strings.HasPrefix(got, "example-app.recipe.toml: ") || !strings.Contains(got, "config-repo.recipe.toml") || !strings.Contains(got, "example-org/example-recipe v1.2.3") || !strings.Contains(got, "Fix: ")) {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestNotes(t *testing.T) {
	files := with(t, "config-repo.toml", `mode = "ask"`, `mode = "auto"`)
	files["example-app.toml"] = []byte(strings.Replace(string(files["example-app.toml"]), `["compose.yaml"]`, `[]`, 1))
	f, errs := Parse(files, Options{})
	if len(errs) > 0 {
		t.Fatal(text(errs))
	}
	n := strings.Join(f.Notes, "\n")
	if len(f.Notes) != 2 || !strings.Contains(n, `config-repo.toml: mode = "auto"`) || !strings.Contains(n, "example-app.toml: [watch] paths is empty") {
		t.Fatalf("notes: %s", n)
	}
}

// Each row changes one thing of the example, and names what the error
// must say. Nothing of a secret may be in an error.
func TestParseRefuses(t *testing.T) {
	const (
		li, app, rec = "listener.toml", "example-app.toml", "example-app.recipe.toml"
		url          = `recipe = "https://github.com/example-org/example-recipe/releases/download/v1.2.3/example_1.2.3_recipe.tar.gz"`
		named        = "project = \"example-org/example-recipe\"\nversion = \"1.2.3\"\nfile = \"example_1.2.3_recipe.tar.gz\"\n"
		sum          = "0000000000000000000000000000000000000000000000000000000000000000"
	)
	for name, c := range map[string]struct{ file, old, new, want string }{
		// Unknown keys, in every file.
		"unknown key, listener":         {li, "instances =", "owner = 1\ninstances =", `unknown key "owner"`},
		"unknown key, approver":         {li, "reboot = true", "root = true", `unknown key "approver.root"`},
		"unknown key, instance":         {app, "mode =", "modes = 1\nmode =", `unknown key "modes"`},
		"unknown key, commands":         {app, "check_user =", "check_usr = \"x\"\ncheck_user =", `unknown key "commands.check_usr"`},
		"unknown key, recipe":           {rec, "sha256 =", "sha = \"x\"\nsha256 =", "sha: unknown key"},
		"unknown key, plugins":          {"plugins.toml", "", "[[plugins]]\nid = \"x\"\n", `unknown key "plugins`},
		"key in another case":           {app, "mode =", "Mode =", "lower case"},
		"key in another case, recipe":   {rec, "sha256 =", "SHA256 =", "lower case"},
		"channel setting":               {li, "chat_id =", "chat = 1\nchat_id =", "is not a setting"},
		"not TOML":                      {app, `mode = "ask"`, "mode = hunter2", "line 3 is not good TOML"},
		"not a file of the folder":      {"run.sh", "", "#!/bin/sh\n", "does not belong"},
		"not an instance name":          {"Example.toml", "", "mode = \"ask\"\n", "does not belong"},
		"a reserved name":               {"listener.recipe.toml", "", "", "does not belong"},
		"recipe without its instance":   {"other.recipe.toml", "", url + "\nsha256 = \"" + sum + "\"\n", "there is no other.toml"},
		"known hosts, no instance":      {"other.known_hosts", "", "x", "there is no other.toml"},
		"known hosts, no key":           {"config-repo.known_hosts", "github.com ssh-ed25519 ", "github.com ", "not a known_hosts line"},
		"instance not listed":           {li, `"config-repo", `, "", "config-repo.toml: listener.toml does not list it"},
		"instance without its file":     {li, `["config-repo"`, `["other-app", "config-repo"`, "there is no other-app.toml"},
		"instance listed twice":         {li, `["config-repo"`, `["config-repo", "config-repo"`, "listed twice"},
		"no approver":                   {li, "[[approver]]", "[nothing]", "unknown key"},
		"old keys":                      {li, "[[channel]]", "owner_id = 1\nchat_id = 2\n[[channel]]", "both forms are set"},
		"spool_dir":                     {li, "instances =", "spool_dir = \"/srv/x\"\ninstances =", "spool_dir"},
		"state_file":                    {li, "instances =", "state_file = \"/srv/x\"\ninstances =", "state_file"},
		"channel plugin not in catalog": {li, `"code6x.pullgate/channel-telegram"`, `"example.chat/channel-example"`, "example.chat/channel-example"},

		// Bad values of NAME.toml.
		"mode":                        {app, `mode = "ask"`, `mode = "yes"`, "is not a mode"},
		"on_failure":                  {app, `on_failure = "pause"`, `on_failure = "stop"`, "on_failure"},
		"branch":                      {app, `branch = "main"`, `branch = "-x"`, "[repo] branch"},
		"dir":                         {app, `branch = "main"`, "branch = \"main\"\ndir = \"../x\"", "[repo] dir"},
		"url":                         {app, `git@github.com:example-org/example-app-config.git`, `https://github.com/x/y`, "[repo] url"},
		"watch of nothing":            {app, `["compose.yaml"]`, `["gate/"]`, "can match no path"},
		"check as root":               {app, `"pullgate-check-example-app"`, `"root"`, "must never run as root"},
		"check as the listener":       {app, `"pullgate-check-example-app"`, `"pullgate"`, "is the listener user"},
		"check as a channel":          {li, "[[approver]]", "[[channel]]\nname = \"check-example-app\"\nplugin = \"code6x.pullgate/channel-telegram\"\n[channel.settings]\nchat_id = 1\n\n[[approver]]", "is the user of the channel"},
		"another listener user":       {app, "[watch]", "[listener]\nuser = \"other\"\n\n[watch]", "has the listener user"},
		"unknown approver":            {app, `mode = "ask"`, "mode = \"ask\"\napprovers = [\"nobody\"]", "is not the name of an [[approver]]"},
		"signed without a passkey":    {app, `mode = "ask"`, "mode = \"ask\"\napproval_level = \"signed\"", "approval_level"},
		"relative apply":              {app, `apply = ["/usr`, `apply = ["usr`, "is not an absolute path"},
		"no deploy key":               {app, `deploy_key = "/etc/pullgate/example-app.key"`, "", "needs deploy_key"},
		"no host keys of another":     {app, "git@github.com:", "git@git.example.com:", "knows the host keys of github.com only"},
		"sink not in catalog":         {app, "", "\n[[sink]]\nname = \"x\"\nplugin = \"example.tools/sink-example\"\n", "not in plugins.toml"},
		"sink that is no sink":        {app, "", "\n[[sink]]\nname = \"x\"\nplugin = \"code6x.pullgate/verify-gh\"\n", "not a sink"},
		"plugin as the listener user": {"plugins.toml", "", "[[plugin]]\nid = \"example.tools/sink-example\"\ntype = \"sink\"\npath = \"/usr/local/lib/x\"\nversion = \"1\"\nsha256 = \"" + sum + "\"\nuser = \"pullgate\"\n", "is the listener user"},
		"plugin as a check user":      {"plugins.toml", "", "[[plugin]]\nid = \"example.tools/sink-example\"\ntype = \"sink\"\npath = \"/usr/local/lib/x\"\nversion = \"1\"\nsha256 = \"" + sum + "\"\nuser = \"pullgate-check-example-app\"\n", "is the check user of example-app"},

		// The recipe.
		"another version than the commands": {rec, "v1.2.3/example_1.2.3", "v1.2.4/example_1.2.4", "is not in /usr/local/lib/pullgate/recipes/example-org/example-recipe/1.2.4"},
		"a path that leaves the recipe":     {app, "1.2.3/apply.sh", "1.2.3/../1.2.2/apply.sh", "is not in"},
		"recipe on another host":            {rec, "https://github.com", "https://git.example.com", "it is not the URL of a file"},
		"recipe on a test server":           {rec, "https://github.com", "http://127.0.0.1:9", "test server"},
		"recipe and project":                {rec, "sha256 =", "project = \"a/b\"\nsha256 =", "set together"},
		"no recipe":                         {rec, url, "", "it is missing"},
		"project without a source":          {rec, url, named, "source"},
		"project of source-github":          {rec, url, named + "source = \"code6x.pullgate/source-github\"\nbase = \"https://github.com\"", "source"},
		"base with a query":                 {rec, url, named + "source = \"example.tools/source-folder\"\nbase = \"https://files.example.com/x?a=b\"", "base"},
		"bad version":                       {rec, url, strings.Replace(named, "1.2.3", "latest", 1) + "source = \"example.tools/source-folder\"\nbase = \"https://files.example.com\"", "project, version or file"},
		"bad sha256":                        {rec, sum, "abc", "sha256"},
		"bad recipe_instance":               {rec, `recipe_instance = "example"`, `recipe_instance = "../x"`, "recipe_instance"},
		"bad signer_workflow":               {rec, "sha256 =", "signer_workflow = \"release.yml\"\nsha256 =", "signer_workflow"},

		"source that is not in the catalog": {rec, url, named + "source = \"example.tools/none\"\nbase = \"https://files.example.com\"", "is not a release source"},
		"source that is a sink":             {rec, url, named + "source = \"code6x.pullgate/sink-http\"\nbase = \"https://files.example.com\"", "is not a release source"},
		"an old version in --lib=":          {app, "1.2.3/apply.sh\"", "1.2.3/apply.sh\", \"--lib=/usr/local/lib/pullgate/recipes/example-org/example-recipe/1.2.2/lib\"", "is not in"},
		"an old version, doubled slash":     {app, "/usr/local/lib/pullgate/recipes/example-org/example-recipe/1.2.3/apply.sh", "/usr/local/lib//pullgate/./recipes/example-org/example-recipe/1.2.2/apply.sh", "is not in"},
		"an old version, by a parent":       {app, "/usr/local/lib/pullgate/recipes/example-org/example-recipe/1.2.3/apply.sh", "/usr/local/lib/x/../pullgate/recipes/example-org/example-recipe/1.2.2/apply.sh", "is not in"},
		"an old version in a script":        {app, "\"/usr/local/lib/pullgate/recipes/example-org/example-recipe/1.2.3/apply.sh\"", "\"/bin/sh\", \"-c\", \"cd /usr/local/lib/pullgate/recipes/example-org/example-recipe/1.2.2 && ./apply.sh\"", "is not in"},
		"a plugin of no recipe":             {"plugins.toml", "", "[[plugin]]\nid = \"example.tools/sink-example\"\ntype = \"sink\"\npath = \"/usr/local/lib/pullgate/recipes/example-org/example-recipe/1.2.2/plugin\"\nversion = \"1\"\nsha256 = \"" + sum + "\"\nuser = \"pullgate-sink\"\n", "plugins.toml: example.tools/sink-example: path is"},
		"a folder with a space":             {app, "1.2.3/apply.sh", "1.2.3 backup/apply.sh", "is not in"},
		"a space with an option -c":         {app, "1.2.3/apply.sh\"", "1.2.3/apply.sh\", \"-c\", \"/usr/local/lib/pullgate/recipes/example-org/example-recipe/1.2.3 backup/x\"", "is not in"},
		"host check of no recipe":           {li, "", "\n[host_check]\ncommand = [\"/usr/local/lib/pullgate/recipes/example-org/example-recipe/1.2.2/check\"]\n", "nothing would install it"},

		// Test servers.
		"updates test server":              {li, "", "\n[updates]\ntest_server = \"http://127.0.0.1:8080\"\n", "[updates] test_server"},
		"add test server":                  {li, "", "\n[add]\ntest_server = true\n", "[add] test_server"},
		"bot api test server":              {li, "chat_id =", "api_url = \"http://127.0.0.1:8080\"\nchat_id =", "api_url"},
		"bot api, upper case":              {li, "chat_id =", "api_url = \"HTTP://127.0.0.1:8080\"\nchat_id =", "api_url"},
		"github test server":               {app, "", "\n[github]\nrepository = \"example-org/example-app-config\"\nenvironment = \"example-host\"\ntoken_file = \"/etc/pullgate/x\"\napi_url = \"http://127.0.0.1:80\"\n", "api_url"},
		"channel plugin as root":           {"plugins.toml", "", "[[plugin]]\nid = \"code6x.pullgate/channel-telegram\"\ntype = \"channel\"\npath = \"/usr/local/lib/x\"\nversion = \"1\"\nsha256 = \"" + sum + "\"\nuser = \"pullgate\"\nusers = { serve = \"root\" }\n", "runs serve as root"},
		"another listener than the plugin": {li, "", "\n[updates]\nlistener_user = \"notify\"\n", "runs serve as pullgate"},
		"names in an error":                {li, `["config-repo"`, `["example-production-web-01", "config-repo"`, "there is no example-production-web-01.toml"},
		"manager test server":              {app, "[commands]", "dir = \"manager\"\n[instances]\ntest_server = true\nallow = []\n[commands]", "[instances] test_server"},

		// The channel users and the host keys.
		"plugin as a channel user":        {li, "[[approver]]", "[[channel]]\nname = \"sink\"\nplugin = \"code6x.pullgate/channel-telegram\"\n[channel.settings]\nchat_id = 1\n\n[[approver]]", "is the user of the channel sink"},
		"host keys of another host":       {"config-repo.toml", "git@github.com:", "git@git.example.com:", "it has no line for git.example.com"},
		"host keys of another port":       {"config-repo.toml", "git@github.com:", "ssh://git@github.com:2222/", "it has no line for github.com:2222"},
		"host keys with a marker":         {"config-repo.known_hosts", "github.com ssh-ed25519", "@cert-authority github.com ssh-ed25519", "marker"},
		"known_hosts of another instance": {app, "/etc/pullgate/example-app.known_hosts", "/etc/pullgate/config-repo.known_hosts", "it is not /etc/pullgate/example-app.known_hosts"},
		"deploy_key that is a config":     {app, "/etc/pullgate/example-app.key", "/etc/pullgate/listener.toml", "[repo] deploy_key"},
		"deploy_key with a space":         {app, "/etc/pullgate/example-app.key", "/etc/pullgate/deploy key.key", "[repo] deploy_key"},

		// Paths of root's files.
		"deploy key below /tmp":    {app, "/etc/pullgate/example-app.key", "/tmp/example-app.key", "where not only root can write"},
		"known hosts below /home":  {app, "/etc/pullgate/example-app.known_hosts", "/home/x/known_hosts", "where not only root can write"},
		"relative deploy key":      {app, "/etc/pullgate/example-app.key", "example-app.key", "not a clean absolute path"},
		"secret_file not clean":    {li, "[channel.settings]", "secret_file = \"/etc/pullgate/../x\"\n[channel.settings]", "not a clean absolute path"},
		"heartbeat file with /dev": {li, "", "\n[host_check]\ncommand = [\"/usr/local/sbin/host-check\"]\nheartbeat_url_file = \"/dev/shm/x\"\n", "where not only root can write"},
	} {
		t.Run(name, func(t *testing.T) {
			f, errs := Parse(with(t, c.file, c.old, c.new), Options{})
			if len(errs) == 0 || f != nil {
				t.Fatal("it was taken")
			}
			if got := text(errs); !strings.Contains(got, c.want) || strings.Contains(got, "hunter2") {
				t.Fatalf("no %q in:\n%s", c.want, got)
			}
		})
	}
	for _, n := range []string{li, "config-repo.toml"} {
		files := exampleFiles(t)
		delete(files, n)
		if _, errs := Parse(files, Options{}); len(errs) == 0 {
			t.Fatalf("a folder without %s was taken", n)
		}
	}
}

// A shell command and a plugin of the recipe of the folder are taken.
func TestParseTakesRecipePaths(t *testing.T) {
	const dir = "/usr/local/lib/pullgate/recipes/example-org/example-recipe/1.2.3"
	for _, c := range []struct{ file, old, new string }{
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/sh", "-c", "cd ` + dir + ` && ./apply.sh; echo '` + dir + `'"`},
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/sh", "-c", "DIR=` + dir + `; TOKEN=$(cat /etc/pullgate/x) exec $DIR/apply.sh --token=$TOKEN"`},
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/sh", "-c", "LIB=` + dir + ` exec ` + dir + `/apply.sh"`},
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/sh", "-c", "cd ${D:-` + dir + `} && ./apply.sh"`},
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/sh", "-c", '''curl "https://h.example.com/x?token=$TOKEN"'''`},
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/sh", "-c", '''set -e; TOKEN=${TOKEN:-} x; TOKEN=$1 x; TOKEN=${1} x; TOKEN=${TOKEN:?not set} x'''`},
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/sh", "-c", '''sed -i s/token=old/token=new/ /etc/x'''`},
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/sh", "-c", '''export API_TOKEN=$(cat /etc/pullgate/x); exec /bin/x'''`},
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/bash", "-ec", '''API_TOKEN="$(cat "/etc/pullgate/x")" AUTH="Bearer $T" exec /bin/x'''`},
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/sh", "-c", '''curl https://h.example.com/x | mail me@example.com'''`},
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/sh", "-c", "LIB=` + dir + ` exec /usr/local/bin/x"`},
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/sh", "-c", '''AUTH="Authorization: Bearer $T"; curl -H "$AUTH" https://h.example.com'''`},
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/sh", "-c", '''D=/x; AUTH="$USER:$PASS" y; TOKEN="$CREDENTIALS_DIRECTORY/token" y'''`},
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/sh", "-c", '''TOKEN="${TOKEN:-${OTHER:-}}" y; TOKEN="${TOKEN:0:8}" y; TOKEN="${ARR[0]}" y; pass="ok"; echo "TOKEN='$T'"'''`},
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/sh", "-c", '''T=$(grep '^API_TOKEN=' /etc/pullgate/env | cut -d= -f2) x'''`},
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/sh", "-c", '''grep -q "token=" /etc/x && echo "ok"'''`},
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/sh", "-c", '''X=1; TOKEN="${TOKEN:-$(cat /etc/x)}" x; TOKEN=${TOKEN:-$(cat /etc/x)} x; TOKEN="${1#x}" x'''`},
		{"example-app.toml", `"` + dir + `/apply.sh"`, `"/bin/sh", "-c", '''X=1; TOKEN="$(cat /etc/x |
  head -1)" x'''`},
		{"plugins.toml", "", "[[plugin]]\nid = \"example.tools/sink-example\"\ntype = \"sink\"\npath = \"" + dir + "/plugin\"\nversion = \"1\"\nsha256 = \"" + strings.Repeat("0", 64) + "\"\nuser = \"pullgate-sink\"\n"},
	} {
		if _, errs := Parse(with(t, c.file, c.old, c.new), Options{}); len(errs) > 0 {
			t.Errorf("%s: %s", c.new, text(errs))
		}
	}
}

// A secret in any place is refused, and no error shows it. The secrets
// are put together here, so that no scanner finds one in this file.
func TestParseRefusesSecrets(t *testing.T) {
	const li, app, pl = "listener.toml", "example-app.toml", "plugins.toml"
	x := strings.Repeat("aB3", 14)
	bot := "123456789:" + x
	sink := "\n[[sink]]\nname = \"x\"\nplugin = \"code6x.pullgate/sink-http\"\n[sink.settings]\n"
	plug := func(rest string) string {
		return "[[plugin]]\nid = \"example.tools/sink-example\"\ntype = \"sink\"\npath = \"/usr/local/lib/x\"\nversion = \"1\"\nsha256 = \"" + strings.Repeat("0", 64) + "\"\nuser = \"pullgate-sink\"\n" + rest
	}
	for name, c := range map[string]struct{ file, old, new, secret string }{
		"a bot token as secret_file":        {li, "[channel.settings]", fmt.Sprintf("secret_file = %q\n[channel.settings]", bot), bot},
		"a bot token in a comment":          {li, "", "\n# " + bot + "\n", bot},
		"a bot token in the README":         {"README.md", "", "the bot is " + bot, bot},
		"token_file with the value":         {li, "instances =", "token_file = \"hunter2\"\ninstances =", "hunter2"},
		"a token in a channel":              {li, "chat_id =", "bot_token = \"hunter2\"\nchat_id =", "hunter2"},
		"a number as a password":            {app, "", sink + "password = 86420\n", "86420"},
		"a password in a sink":              {app, "", sink + "password = \"hunter2\"\n", "hunter2"},
		"a key in a table below":            {app, "", sink + "[sink.settings.auth]\napi_key = \"hunter2\"\n", "hunter2"},
		"secrets in a list":                 {app, "", sink + "token = [\"hunter2\"]\n", "hunter2"},
		"a URL with a password":             {app, "", sink + "url = \"https://me:hunter2@example.com/x\"\n", "hunter2"},
		"a URL with a token":                {app, "git@github.com:", "https://hunter2@github.com/", "hunter2"},
		"a GitHub token":                    {app, "", sink + "x = \"ghp_" + x + "\"\n", x},
		"a long random text":                {app, "", sink + "x = \"" + x + "\"\n", x},
		"a token as an argument":            {app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"--api-token=hunter2\"", "hunter2"},
		"a token as the next one":           {app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"--token\", \"hunter2\"", "hunter2"},
		"a token in env of a plugin":        {pl, "", plug("env = [\"API_TOKEN=hunter2\"]\n"), "hunter2"},
		"a heartbeat URL":                   {li, "", "\n[host_check]\ncommand = [\"/usr/local/sbin/host-check\"]\nheartbeat_url_file = \"https://example.com/hunter2\"\n", "hunter2"},
		"a bot token in a URL":              {"README.md", "", "https://api.telegram.org/bot" + bot + "/getMe", bot},
		"a bot token in a path":             {li, "[channel.settings]", fmt.Sprintf("secret_file = %q\n[channel.settings]", "/etc/pullgate/bot"+x), x},
		"a password with a slash":           {app, "git@github.com:", "https://me:hun/ter2@git.example.com/", "hun/ter2"},
		"a password in the scp form":        {app, "git@github.com:", "me:hunter2@github.com:", "hunter2"},
		"a pass argument":                   {app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"--pass\", \"hunter2\"", "hunter2"},
		"a pass in env":                     {pl, "", plug("env = [\"SMTP_PASS=hunter2\"]\n"), "hunter2"},
		"a pass in a sink":                  {app, "", sink + "smtp_pass = \"hunter2\"\n", "hunter2"},
		"a query after =":                   {app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"--url=https://hooks.example.com/x?access_token=hunter2\"", "hunter2"},
		"a token in a query":                {app, "", sink + "url = \"https://hooks.example.com/x?access_token=hunter2\"\n", "hunter2"},
		"an authorization header":           {app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"Authorization: Bearer hunter2\"", "hunter2"},
		"a query with a URL after":          {app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"https://hooks.example.com/x?access_token=hunter2&next=https://example.com\"", "hunter2"},
		"a query with a URL before":         {app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"https://hooks.example.com/x?next=https://example.com&access_token=hunter2\"", "hunter2"},
		"a query after two =":               {app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"--env=URL=https://hooks.example.com/x?access_token=hunter2\"", "hunter2"},
		"a query in a script":               {app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"curl -fsS https://hooks.example.com/x?access_token=hunter2\"", "hunter2"},
		"NAME=value in a script":            {app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"echo https://a.example.com; API_TOKEN=hunter2 /bin/x\"", "hunter2"},
		"a quoted value in a script":        {app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"/bin/sh\", \"-c\", \"X=1; API_TOKEN='hunter2' /bin/x\"", "hunter2"},
		"a value in double quotes":          {app, "example-recipe/1.2.3/apply.sh\"", `example-recipe/1.2.3/apply.sh", 'X=1; API_TOKEN="hunter2" /bin/x'`, "hunter2"},
		"a header in a script":              {app, "example-recipe/1.2.3/apply.sh\"", `example-recipe/1.2.3/apply.sh", 'X=/x curl -H X-Token="hunter2"'`, "hunter2"},
		"a quoted value with a space":       {app, "example-recipe/1.2.3/apply.sh\"", `example-recipe/1.2.3/apply.sh", 'X=1; PASSWORD="$X hunter2" /bin/x'`, "hunter2"},
		"a default in a script":             {app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"/bin/sh\", \"-c\", \"TOKEN=${TOKEN:-hunter2} /bin/x\"", "hunter2"},
		"the first = of a script":           {app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"/bin/sh\", \"-c\", \"export API_TOKEN=hunter2; /bin/x\"", "hunter2"},
		"a random text in a script":         {app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"/bin/sh\", \"-c\", \"/bin/x " + x + "\"", x},
		"a query after a variable":          {app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"/bin/sh\", \"-c\", \"curl 'https://a.example.com/?token=$T&api_key=hunter2'\"", "hunter2"},
		"a query without a scheme":          {app, "example-recipe/1.2.3/apply.sh\"", `example-recipe/1.2.3/apply.sh", "/bin/sh", "-c", '''curl -fsS h.example.com/x?token=hunter2'''`, "hunter2"},
		"a query after a base":              {app, "example-recipe/1.2.3/apply.sh\"", `example-recipe/1.2.3/apply.sh", "/bin/sh", "-c", '''X=1; curl "$BASE/x?token=hunter2"'''`, "hunter2"},
		"a query after a URL in a variable": {app, "example-recipe/1.2.3/apply.sh\"", `example-recipe/1.2.3/apply.sh", "/bin/sh", "-c", '''curl "$URL?a=1&api_key=hunter2"'''`, "hunter2"},
		"quotes with a dollar":              {app, "example-recipe/1.2.3/apply.sh\"", `example-recipe/1.2.3/apply.sh", "/bin/sh", "-c", '''X=1; API_TOKEN=$'hunter2' /bin/x'''`, "hunter2"},
		"quotes in quotes":                  {app, "example-recipe/1.2.3/apply.sh\"", `example-recipe/1.2.3/apply.sh", "/bin/sh", "-c", '''bash -c "X=1; API_TOKEN='hunter2' /bin/x"'''`, "hunter2"},
		"quotes in a command in quotes":     {app, "example-recipe/1.2.3/apply.sh\"", `example-recipe/1.2.3/apply.sh", "/bin/sh", "-c", '''Y="$(X="1" API_TOKEN="hunter2" /bin/x)"'''`, "hunter2"},
		"a default after a variable":        {app, "example-recipe/1.2.3/apply.sh\"", `example-recipe/1.2.3/apply.sh", "/bin/sh", "-c", '''X=1; TOKEN="${TOKEN:-hunter2}" /bin/x'''`, "hunter2"},
		"quotes that do not end":            {app, "example-recipe/1.2.3/apply.sh\"", `example-recipe/1.2.3/apply.sh", "/bin/sh", "-c", '''X=1; API_TOKEN="hunter2 /bin/x'''`, "hunter2"},
		"a dollar in single quotes":         {app, "example-recipe/1.2.3/apply.sh\"", `example-recipe/1.2.3/apply.sh", "/bin/sh", "-c", '''DB_PASSWORD='$ecret99' exec /bin/x'''`, "ecret99"},
		"a dollar in an option":             {app, "example-recipe/1.2.3/apply.sh\"", `example-recipe/1.2.3/apply.sh", "/bin/sh", "-c", '''mysqldump --password='$ecret99' db'''`, "ecret99"},
		"a text between two commands":       {app, "example-recipe/1.2.3/apply.sh\"", `example-recipe/1.2.3/apply.sh", "/bin/sh", "-c", '''PASSWORD="$(date) hunter2 $(date)" x'''`, "hunter2"},
		"a default in a default":            {app, "example-recipe/1.2.3/apply.sh\"", `example-recipe/1.2.3/apply.sh", "/bin/sh", "-c", '''TOKEN="${TOKEN:-${OTHER:-hunter2}}" x'''`, "hunter2"},
		"NAME=value after a =":              {app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"--env=API_TOKEN=hunter2\"", "hunter2"},
		"a random text as a key":            {app, "", sink + "aB3dE6fG9hJ2kL5mN8pQ1r = 1\n", "aB3dE6fG9hJ2kL5mN8pQ1r"},
		"a bot token with an escape":        {app, "", sink + "x = \"123456789\\u003a" + x + "\"\n", x},
		"an age key with an escape":         {app, "", sink + "x = \"AGE\\u002dSECRET-KEY-1HUNTER2\"\n", "HUNTER2"},
		"an age key, split":                 {app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"\"\"AGE-SECRET-\\\n  KEY-1HUNTER2\"\"\"", "HUNTER2"},
		"an age key after a _":              {app, "", "\n# KEY_AGE-SECRET-KEY-1HUNTER2\n", "HUNTER2"},
		"a private key as deploy_key":       {app, "\"/etc/pullgate/example-app.key\"", "\"\"\"-----BEGIN OPENSSH " + "PRIVATE KEY-----\nhunter2\n\"\"\"", "hunter2"},
		"a private key as host keys":        {"config-repo.known_hosts", "", "-----BEGIN OPENSSH " + "PRIVATE KEY-----\nhunter2\n", "hunter2"},
	} {
		t.Run(name, func(t *testing.T) {
			_, errs := Parse(with(t, c.file, c.old, c.new), Options{})
			got := text(errs)
			if len(errs) == 0 || !strings.Contains(got, "not shown") {
				t.Fatalf("the secret was not refused:\n%s", got)
			}
			if strings.Contains(got, c.secret) {
				t.Fatalf("an error shows the secret:\n%s", got)
			}
		})
	}
	// A key that may be a part of a secret is taken, but no error shows it.
	const hex = "0123456789abcdef0123456789abcdef01234567"
	for _, where := range []string{"\n" + hex + " = 1\n", "\n[" + hex + "]\nx = 1\n", "\n[" + hex + "]\ntoken = \"hunter2\"\n"} {
		_, errs := Parse(with(t, app, "", where), Options{})
		if got := text(errs); len(errs) == 0 || strings.Contains(got, hex) || !strings.Contains(got, "not shown") {
			t.Errorf("a key of hex digits: %s", got)
		}
	}
	// A path in such a key is what the fix asks for.
	for _, c := range []struct{ file, old, new string }{
		{app, "", sink + "url = \"https://hooks.example.com/pullgate\"\ntoken = \"/etc/pullgate/x.token\"\n"},
		{app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"--token-file\", \"/etc/pullgate/x\", \"--token\", \"/etc/pullgate/x\""},
		{app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"--no-password\", \"compose.yaml\", \"--ask-password\", \"site.yml\", \"--sort-key\", \"name\", \"/srv/apps/Example-Company-Production-Config-2026/compose.yaml\""},
		{app, "example-recipe/1.2.3/apply.sh\"", "example-recipe/1.2.3/apply.sh\", \"nginx:1.27@sha256:" + strings.Repeat("0a", 32) + "\", \"registry.example.com:5000/app@sha256:" + strings.Repeat("0a", 32) + "\", \"mailto:ops@example.com\", \"--ask-pass\", \"site.yml\", \"--url=ssh://git@git.example.com/config.git\""},
		{app, "example-org/example-app-config.git", "example-org/ExampleApplicationDeploymentConfig2026.git"},
		{app, "", sink + "url = \"https://hooks.example.com/x\"\nauth = \"bearer\"\nproject_key = \"OPS\"\nmax_token = 5\nauth_token = \"none\"\ntemplate_file = \"message.tmpl\"\n"},
		{pl, "", plug("env = [\"EXAMPLE_LEVEL=2\", \"API_TOKEN=/etc/pullgate/x\"]\n")},
	} {
		if _, errs := Parse(with(t, c.file, c.old, c.new), Options{}); len(errs) > 0 {
			t.Fatalf("%s: %s", c.new, text(errs))
		}
	}
}

func TestReadDirRefuses(t *testing.T) {
	for name, make := range map[string]func(p string) error{
		"a link":   func(p string) error { return os.Symlink("/etc/hostname", p) },
		"a folder": func(p string) error { return os.Mkdir(p, 0o755) },
		"a FIFO":   func(p string) error { return syscall.Mkfifo(p, 0o600) },
		"too big":  func(p string) error { return os.WriteFile(p, []byte(strings.Repeat("#", MaxFile+1)), 0o600) },
	} {
		d := t.TempDir()
		if err := make(filepath.Join(d, "listener.toml")); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadDir(d); err == nil || !strings.Contains(err.Error(), "listener.toml") {
			t.Errorf("%s: %v", name, err)
		}
	}
	d := t.TempDir()
	if err := os.Symlink(d, d+"-link"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{d + "-link", d + "-link/"} {
		if _, err := ReadDir(p); err == nil {
			t.Errorf("%s: a link to a folder was taken", p)
		}
	}
	for i := range MaxFiles + 1 {
		if err := os.WriteFile(filepath.Join(d, fmt.Sprintf("a%d.toml", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ReadDir(d); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Errorf("too many files: %v", err)
	}
}

// The other examples of the repo pass the secret scan: it does not stop
// what a host really has.
func TestSecretsTakesTheOtherExamples(t *testing.T) {
	all := map[string][]byte{}
	for _, p := range []string{"listener.toml", "plugins.toml", "manager/manager.toml", "config-file/config-repo.toml", "ansible/playbooks.toml"} {
		b, err := os.ReadFile("../../contrib/examples/" + p)
		if err != nil {
			t.Fatal(err)
		}
		all[filepath.Base(p)] = b
	}
	for n := range maps.Keys(all) {
		if errs, _ := secrets(n, all[n], Options{}); len(errs) > 0 {
			t.Errorf("%s", text(errs))
		}
	}
}

// A secret in a form that the scan does not know is in no error of a
// parser either.
func TestErrorsHideLongValues(t *testing.T) {
	for _, v := range []string{
		"0123456789abcdef0123456789abcdef01234567", // hex
		strings.Repeat("deadbeef", 4),
		"0a1b2c3d-1111-2222-3333-0a1b2c3d4e5f",
		"ab+cd/ef+gh/ij+kl/mn+op/qr+st/uv+wx/yz01234567==",  // base64
		"https://hooks.example.com/0123456789abcdef0123456", // the secret is the path
	} {
		for _, key := range []string{"mode", "on_failure"} {
			old := map[string]string{"mode": "ask", "on_failure": "pause"}[key]
			_, errs := Parse(with(t, "example-app.toml", key+` = "`+old+`"`, fmt.Sprintf("%s = %q", key, v)), Options{})
			if got := text(errs); len(errs) == 0 || strings.Contains(got, v) || !strings.Contains(got, key) || !strings.Contains(got, "(not shown)") {
				t.Errorf("%s = %s:\n%s", key, v, got)
			}
		}
	}
	const hex = "0123456789abcdef0123456789abcdef"
	if _, errs := Parse(with(t, "example-app.recipe.toml", "github.com/example-org", "github.com/"+hex), Options{}); len(errs) == 0 || strings.Contains(text(errs), hex) {
		t.Errorf("the owner of a recipe: %s", text(errs))
	}
	rec := "https://github.com/example-org/example-recipe/releases/download/v1.2.3/example_1.2.3_recipe.tar.gz"
	_, errs := Parse(with(t, "example-app.recipe.toml", rec, rec+"?x=0123456789abcdef0123456789abcdef"), Options{})
	if got := text(errs); len(errs) == 0 || strings.Contains(got, "0123456789abcdef") {
		t.Errorf("recipe: %s", got)
	}
}

// A key cannot write lines or terminal codes into the output, and a key of
// many parts cannot use up the memory.
func TestHostileKeys(t *testing.T) {
	_, errs := Parse(with(t, "example-app.toml", "", "\n[\"x\\n::notice::hi\\u001b[2J\"]\ntoken = \"hunter2\"\n"), Options{})
	if got := text(errs); len(errs) != 1 || strings.Contains(got, "notice") || strings.Contains(got, "\x1b") {
		t.Errorf("%q", got)
	}
	for _, body := range []string{
		strings.Repeat("a.", 30000) + "a = 1",
		strings.Repeat(`"b c" . `, 5000) + "a = 1",
		strings.Repeat(`"\"".`, 12000) + "a = 1",
		strings.Repeat("a={", 16000),
		`x = {z = """b"""", ` + strings.Repeat("a.", 5000) + "a = 1}",
		`x = {z = """b""""", ` + strings.Repeat("a.", 5000) + "a = 1}",
		"x = {z = " + strings.Repeat("'", 3) + "b" + strings.Repeat("'", 4) + ", " + strings.Repeat("a.", 5000) + "a = 1}",
		`x = ["""x"""", ` + strings.Repeat("{a=", 5000),
		"a = " + strings.Repeat("[", 16000),
		strings.Repeat(strings.Repeat("a.", 12)+"a={", 1000),
		"x = \"\"\"\n\\\"\"\"\"\ny = " + strings.Repeat("'", 3) + "\n" + strings.Repeat("'", 3) + "\n# \"\n" + strings.Repeat("a.", 5000) + "a = 1",
	} {
		_, errs = Parse(with(t, "plugins.toml", "", body), Options{})
		if got := text(errs); len(errs) != 1 || !strings.Contains(got, "too many parts") {
			t.Errorf("%.40s: %q", body, got)
		}
	}
}

// A [[passkey]] is public: its long values are taken.
func TestPasskeyIsNoSecret(t *testing.T) {
	id := strings.Repeat("aB3", 14)
	if errs, _ := secrets("listener.toml", []byte("[[passkey]]\ncredential_id = \""+id+"\"\npublic_key = \""+id+"\"\n"), Options{}); len(errs) > 0 {
		t.Fatal(text(errs))
	}
}

// The scan of a script does not need a time that grows with the square of
// its length: a check would never end.
func TestScriptSecretIsFast(t *testing.T) {
	for _, part := range []string{`a="$(`, `a='`, `a=`, `token="`, `$(`, `token="${A:-`, `token=${A:-`, `x?a=b&`} {
		start := time.Now()
		scriptSecret(strings.Repeat(part, 64<<10/len(part)))
		if d := time.Since(start); d > 20*time.Second {
			t.Errorf("%s: %s", part, d)
		}
	}
}
