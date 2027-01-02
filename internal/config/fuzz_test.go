package config

import (
	"bytes"
	"encoding/json"
	"net/url"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/message"
)

// The fuzz tests of this package (CONTRIBUTING.md, "Fuzz tests"). They read
// no file, so they are the same on each system. The rules of the three
// systems differ: an input that one refuses, another may take.

// fuzzPath is the path of a config file, for the errors and the defaults.
func fuzzPath(name string) string {
	if runtime.GOOS == "windows" {
		return `C:\ProgramData\pullgate\` + name
	}
	return "/etc/pullgate/" + name
}

// fuzzText is a config text with the files of /etc/pullgate where this
// system has them.
func fuzzText(s string) string {
	if runtime.GOOS == "windows" {
		return strings.ReplaceAll(s, `"/etc/pullgate/`, `"C:\\ProgramData\\pullgate\\`)
	}
	return s
}

// rewrite writes the config text again in another form of TOML: the keys in
// order, and each value as the encoder writes it.
func rewrite(t *testing.T, text string) []byte {
	t.Helper()
	var v map[string]any
	if _, err := toml.Decode(text, &v); err != nil {
		t.Fatalf("a config that was taken cannot be read again: %v", err)
	}
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(wallTimes(v)); err != nil {
		t.Fatalf("a config that was taken cannot be written again: %v", err)
	}
	return b.Bytes()
}

// wallTimes changes the dates and times without a time zone in v, so that the
// encoder writes them as they are in the file: outside of UTC it shifts them.
func wallTimes(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k := range v {
			v[k] = wallTimes(v[k])
		}
	case []map[string]any:
		for _, m := range v {
			wallTimes(m)
		}
	case []any:
		for i := range v {
			v[i] = wallTimes(v[i])
		}
	case time.Time:
		// The decoder gives them a zone with one of three names.
		if slices.Contains([]string{"datetime-local", "date-local", "time-local"}, v.Location().String()) {
			return time.Date(v.Year(), v.Month(), v.Day(), v.Hour(), v.Minute(), v.Second(), v.Nanosecond(), time.UTC).In(v.Location())
		}
	}
	return v
}

// sameConfig checks that two configs hold the same.
func sameConfig(t *testing.T, a, b any) {
	t.Helper()
	x, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	y, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(x, y) {
		t.Fatalf("the config written again means something else:\n%s\n%s", x, y)
	}
}

func cleanAbs(p string) bool { return filepath.IsAbs(p) && filepath.Clean(p) == p }

const fuzzInstance = `mode = "ask"
on_failure = "rollback"
host = "example-host"
[repo]
url = "ssh://git@git.example.com/owner/config-repo.git"
branch = "main"
deploy_key = "/etc/pullgate/x.key"
known_hosts = "/etc/pullgate/x.known_hosts"
dir = "example-app"
[commands]
check = ["/usr/local/bin/check-config", "--strict"]
apply = ["/usr/local/sbin/install-config"]
check_timeout = "5m"
[watch]
paths = ["policy/**", "*.toml"]
[limits]
approval_ttl = "12h"
settle = "30m"
`

const fuzzInstanceLinux = `mode = "auto"
approval_level = "signed"
approvers = ["owner", "helper"]
[repo]
url = "git@github.com:owner/config-repo.git"
deploy_key = "/etc/pullgate/x.key"
known_hosts = "/etc/pullgate/x.known_hosts"
dir = "x"
[commands]
summary = ["/usr/local/bin/diff"]
summary_required = true
apply = ["/usr/local/sbin/install-config"]
drift = ["/usr/local/sbin/drift"]
drift_timeout = "25m"
reboot = ["/usr/bin/systemctl", "reboot"]
check_sandbox = "systemd"
check_memory = "512M"
check_tasks = 64
[drift]
reapply = "ask"
[promotion]
from = "test-host"
min_age = "24h"
[[sink]]
name = "hooks"
plugin = "code6x.pullgate/sink-http"
secret_file = "/etc/pullgate/x.hooks-secret"
settings = { url = "https://hooks.example.com/x", retry = 3, at = 2026-11-11T00:00:00Z, list = [1, "a"] }
[[sink]]
name = "other"
plugin = "example.tools/sink-x"
[instances]
allow = [{ repo = "example-org/example-recipe", min_version = "1.2.0" }]
`

const fuzzInstanceWindows = `[repo]
url = 'C:\ProgramData\pullgate\example.git'
[commands]
apply = ['C:\ProgramData\pullgate\apply.ps1', 'an argument']
`

// FuzzInstanceConfig: an instance config that is taken keeps the rules of
// DESIGN.md section 5, and it is taken again, with the same meaning, when
// another program writes it again.
func FuzzInstanceConfig(f *testing.F) {
	for _, s := range []string{
		fuzzInstance, fuzzInstanceLinux, fuzzInstanceWindows, "", "[repo", "mode = \"ask\"\nmode = \"auto\"\n", "Mode = \"auto\"\n" + fuzzInstance,
		strings.Replace(fuzzInstance, `"/usr/local/sbin/install-config"`, `"install-config"`, 1),
		strings.Replace(fuzzInstance, `check_timeout = "5m"`, `check_user = "root"`, 1),
		strings.Replace(fuzzInstance, `"12h"`, `"169h"`, 1),
		strings.Replace(fuzzInstance, `"30m"`, `"-1m"`, 1),
		strings.Replace(fuzzInstance, `"main"`, `"--upload-pack=x"`, 1),
		strings.Replace(fuzzInstance, `"example-app"`, `"example-app/../.git"`, 1),
		strings.Replace(fuzzInstance, `"example-host"`, `"<b>\nx"`, 1),
		strings.Replace(fuzzInstance, `"policy/**"`, `"/etc/x"`, 1),
		strings.Replace(fuzzInstance, `"policy/**"`, `"policy/"`, 1),
		strings.Replace(fuzzInstance, `ssh://git@git.example.com/owner/config-repo.git`, `https://git.example.com/x.git`, 1),
		strings.Replace(fuzzInstance, `"/etc/pullgate/x.key"`, `"x.key"`, 1),
		fuzzInstance + "[github]\nrepository = \"owner/config-repo\"\nenvironment = \"example-host\"\ntoken_file = \"/etc/pullgate/x.github-token\"\n",
		strings.Replace(fuzzInstanceLinux, "at = 2026-11-11T00:00:00Z", "at = 2026-11-11T00:00:00, day = 2026-11-11, hour = 00:00", 1), // no time zone
		"\ufeff" + fuzzInstance, strings.ReplaceAll(fuzzInstance, "\n", "\r\n"), "commands.apply = [\"/x\"]\nrepo = {url = \"/srv/x.git\"}\n",
	} {
		f.Add(s)
	}
	file := fuzzPath("x.toml")
	good := map[string][]string{"linux": {fuzzInstance, fuzzInstanceLinux}, "darwin": {fuzzInstance}, "windows": {fuzzInstanceWindows}}[runtime.GOOS]
	for _, s := range good {
		if _, err := Parse(file, "x", []byte(s)); err != nil {
			f.Fatalf("a good config is refused: %v", err)
		}
	}
	f.Fuzz(func(t *testing.T, text string) {
		c, err := Parse(file, "x", []byte(text))
		if err != nil {
			if !strings.Contains(err.Error(), file) {
				t.Fatalf("the error does not name the file: %v", err)
			}
			return
		}
		cmds := c.Commands
		for key, argv := range map[string][]string{"check": cmds.Check, "summary": cmds.Summary, "apply": cmds.Apply, "health": cmds.Health, "drift": cmds.Drift, "reboot": cmds.Reboot} {
			if len(argv) > 0 && !filepath.IsAbs(argv[0]) {
				t.Errorf("%s runs %q, which is not an absolute path", key, argv[0])
			}
		}
		if len(cmds.Apply) == 0 {
			t.Error("there is no apply command")
		}
		if !slices.Contains([]string{"ask", "auto", "off"}, c.Mode) || (c.OnFailure != "rollback" && c.OnFailure != "pause") {
			t.Errorf("mode = %q, on_failure = %q", c.Mode, c.OnFailure)
		}
		if cmds.CheckUser == "root" || cmds.CheckUser == "" {
			t.Errorf("check and summary run as %q", cmds.CheckUser)
		}
		week := 168 * time.Hour
		if l := c.Limits; l.ApprovalTTL.Duration <= 0 || l.ApprovalTTL.Duration > week || l.Settle.Duration < 0 || l.Settle.Duration > week ||
			l.ReaskAfter.Duration < 0 || l.QuestionsPerDay <= 0 || l.MaxFiles <= 0 || l.MaxTreeBytes <= 0 {
			t.Errorf("a limit is wrong: %+v", l)
		}
		if strings.ContainsAny(c.Host, "<>&\r\n") || len(c.Host) > 64 {
			t.Error("the host name is wrong (not printed here: it can be the one of this computer)")
		}
		// git gets the url, the branch and the folder as arguments.
		if local, err := gitx.LocalPath(c.Repo.URL); err != nil || strings.HasPrefix(c.Repo.URL, "-") || (local != "" && !cleanAbs(local)) {
			t.Errorf("the repo is %q: %v", c.Repo.URL, err)
		}
		if b := c.Repo.Branch; b == "" || strings.HasPrefix(b, "-") || strings.Contains(b, "..") || strings.ContainsAny(b, " \n:~^?*[\\") {
			t.Errorf("branch = %q", b)
		}
		if d := c.Repo.Dir; d != "" && (path.Clean(d) != d || !filepath.IsLocal(d) || strings.HasPrefix(d, "-") || slices.Contains(strings.Split(strings.ToLower(d), "/"), ".git")) {
			t.Errorf("dir = %q", d)
		}
		if p := c.Watch.Problems(); len(p) > 0 {
			t.Errorf("a pattern can match nothing: %v", p)
		}
		for _, s := range c.Sinks {
			if s.SecretFile != "" && !cleanAbs(s.SecretFile) {
				t.Errorf("sink %s: secret_file is not a clean absolute path", s.Name)
			}
		}
		again, err := Parse(file, "x", rewrite(t, text))
		if err != nil {
			t.Fatalf("a config that was taken is refused when it is written again: %v", err)
		}
		if c.Host != again.Host {
			t.Error("the host name is another one (not printed here: it can be the one of this computer)")
		}
		c.Host, again.Host = "", ""
		sameConfig(t, c, again)
	})
}

const fuzzListenerOld = "token_file = \"/etc/pullgate/bot-token\"\nowner_id = 111\nchat_id = 42\ninstances = [\"example\"]\n"

const fuzzListenerNew = `instances = ["example", "other"]
[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
secret_file = "/etc/pullgate/bot-token"
settings = { chat_id = 42, api_url = "http://127.0.0.1:8080" }
[[approver]]
name = "owner"
channel = "telegram"
id = "111"
update = true
[[approver]]
name = "helper"
channel = "telegram"
id = "333"
[updates]
check = false
`

const fuzzListenerLinux = `[[channel]]
name = "chat"
plugin = "example.tools/channel-x"
secret_file = "/etc/pullgate/chat-token"
settings = { room = "#ops" }
[[approver]]
name = "owner"
channel = "chat"
id = "owner@example.com"
reboot = true
[host_check]
command = ["/usr/local/sbin/host-check"]
interval = "off"
heartbeat_url_file = "/etc/pullgate/heartbeat-url"
[reboot]
command = ["/usr/bin/systemctl", "reboot"]
notice = true
[add]
telegram = true
telegram_allow = [{ repo = "example-org/example-recipe" }]
`

// FuzzListenerConfig: a listener config that is taken names who may approve,
// without a doubt (DESIGN.md section 30), and is taken again with the same
// meaning when it is written again. The new form that pullgate doctor prints
// for the old keys has the same approvers and channels.
func FuzzListenerConfig(f *testing.F) {
	for _, s := range []string{
		fuzzListenerOld, fuzzListenerNew, fuzzListenerNew + fuzzListenerLinux, "", "owner_id = 1\n", fuzzListenerOld + "[[approver]]\nname = \"x\"\n",
		strings.Replace(fuzzListenerNew, `"333"`, `"111"`, 1),
		strings.Replace(fuzzListenerNew, `"333"`, `"0333"`, 1),
		strings.Replace(fuzzListenerNew, `"333"`, `"-1"`, 1),
		strings.Replace(fuzzListenerNew, `"helper"`, `"owner"`, 1),
		strings.Replace(fuzzListenerNew, "channel = \"telegram\"\nid = \"333\"", "channel = \"none\"\nid = \"333\"", 1),
		strings.Replace(fuzzListenerNew, "chat_id = 42", "private_chats = true", 1),
		strings.Replace(fuzzListenerNew, "chat_id = 42", "chat_id = 42, private_chats = true", 1),
		strings.Replace(fuzzListenerNew, "http://127.0.0.1:8080", "http://127.0.0.1:80@api.example.com", 1),
		strings.Replace(fuzzListenerNew, "http://127.0.0.1:8080", "http://api.example.com", 1),
		strings.Replace(fuzzListenerNew, "\"example\", \"other\"", "\"../x\"", 1),
		strings.Replace(fuzzListenerOld, "111", "-111", 1),
		strings.Replace(fuzzListenerNew+fuzzListenerLinux, "telegram_allow = [{ repo = \"example-org/example-recipe\" }]", "", 1),
		strings.Replace(fuzzListenerNew+fuzzListenerLinux, "/etc/pullgate/chat-token", "/etc/pullgate/bot-token", 1),
		strings.Replace(fuzzListenerNew+fuzzListenerLinux, "\"/usr/bin/systemctl\"", "\"systemctl\"", 1),
		"approval_level = \"signed\"\n" + fuzzListenerNew,
		strings.Replace(fuzzListenerNew+fuzzListenerLinux, "room = \"#ops\"", "at = 2026-11-11T00:00:00, day = 2026-11-11, hour = 00:00", 1), // no time zone
	} {
		f.Add(fuzzText(s))
	}
	file := fuzzPath("listener.toml")
	good := []string{fuzzListenerOld, fuzzListenerNew}
	if runtime.GOOS == "linux" {
		good = append(good, fuzzListenerNew+fuzzListenerLinux)
	}
	for _, s := range good {
		if _, err := ParseListener(file, []byte(fuzzText(s))); err != nil {
			f.Fatalf("a good config is refused: %v", err)
		}
	}
	f.Fuzz(func(t *testing.T, text string) {
		c, err := ParseListener(file, []byte(text))
		if err != nil {
			if !strings.Contains(err.Error(), file) {
				t.Fatalf("the error does not name the file: %v", err)
			}
			return
		}
		plugins := map[string]string{} // of each channel
		users := map[string]bool{}
		for i, ch := range c.Channels {
			if !ValidName(ch.Name) || plugins[ch.Name] != "" || users[c.ChannelUser(i)] {
				t.Errorf("channel %d: the name or the user is wrong or used twice: %+v", i+1, c.Channels)
			}
			plugins[ch.Name], users[c.ChannelUser(i)] = ch.Plugin, true
			if ch.SecretFile != "" && !cleanAbs(ch.SecretFile) {
				t.Errorf("channel %d: secret_file is not a clean absolute path", i+1)
			}
		}
		if len(c.Channels) == 0 || len(c.Channels) > 4 || len(c.Approvers) == 0 || len(c.Approvers) > 32 || len(c.Instances) == 0 {
			t.Fatalf("%d channels, %d approvers, %d instances", len(c.Channels), len(c.Approvers), len(c.Instances))
		}
		ids := map[string]bool{}
		for _, a := range c.Approvers {
			if plugins[a.Channel] == "" || a.ID == "" || ids[a.Channel+"\x00"+a.ID] {
				t.Errorf("an approver without a channel, without an ID, or twice: %+v", c.Approvers)
			}
			ids[a.Channel+"\x00"+a.ID] = true
			if n, err := strconv.ParseInt(a.ID, 10, 64); plugins[a.Channel] == ChannelTelegram && (err != nil || n <= 0 || strconv.FormatInt(n, 10) != a.ID) {
				t.Errorf("%q is not a Telegram user ID", a.ID)
			}
			if strings.ContainsAny(a.ID, " \t\r\n<>&\"'") {
				t.Errorf("the ID %q can break a log line or a message", a.ID)
			}
		}
		for _, n := range c.Instances {
			if !ValidName(n) || !filepath.IsLocal(n) {
				t.Errorf("%q is not an instance name", n)
			}
		}
		if c.Channels[0].Plugin == ChannelTelegram {
			if (c.ChatID != 0) == c.PrivateChats {
				t.Errorf("chat_id = %d, private_chats = %v", c.ChatID, c.PrivateChats)
			}
			u, err := url.Parse(c.APIURL)
			if err != nil || u.User != nil || u.Host == "" || (u.Scheme != "https" && (u.Scheme != "http" || u.Hostname() != "127.0.0.1")) {
				t.Errorf("the token goes to %q", c.APIURL)
			}
		}
		if (c.HostCheck != nil && !cleanAbs(c.HostCheck.Command[0])) || (len(c.Reboot.Command) > 0 && !cleanAbs(c.Reboot.Command[0])) {
			t.Error("the command of [host_check] or [reboot] is not a clean absolute path")
		}
		if c.Add.Telegram && len(c.Add.TelegramAllow) == 0 {
			t.Error("/add with fields is on for every project")
		}
		if c.ApprovalLevel != LevelChat && len(c.Passkeys) == 0 {
			t.Errorf("approval_level = %q without a passkey", c.ApprovalLevel)
		}
		again, err := ParseListener(file, rewrite(t, text))
		if err != nil {
			t.Fatalf("a config that was taken is refused when it is written again: %v", err)
		}
		sameConfig(t, c, again)
		if c.Legacy && runtime.GOOS == "linux" { // only the pullgate doctor of Linux prints it
			n, err := ParseListener(file, []byte("instances = [\"example\"]\n"+c.NewForm()))
			if err != nil {
				t.Fatalf("the new form is refused: %v\n%s", err, c.NewForm())
			}
			sameConfig(t, c.Approvers, n.Approvers)
			sameConfig(t, c.Channels, n.Channels)
			sameConfig(t, []any{c.ChatID, c.APIURL, c.TokenFile}, []any{n.ChatID, n.APIURL, n.TokenFile})
		}
	})
}

// FuzzSecretInConfig: an owner can paste a secret where the path of its file,
// the url of the repo or the url of the API belongs, also with broken quotes.
// No error shows it: errors go to the journal.
func FuzzSecretInConfig(f *testing.F) {
	// Made up. The part that the test looks for has no other text in it.
	const core = "QxZw7KvJ3hYbN5tRmP9sLdF2"
	secrets := []string{
		"1234567890:" + core,
		"https://ping.example.com/" + core,
		"https://owner:" + core + "@git.example.com/x.git",
		"ssh://owner:" + core + "@git.example.com/x.git",
		core + "==",
	}
	keys := []struct {
		listener   bool
		start, end string
	}{
		{true, "instances = [\"a\"]\nowner_id = 1\nchat_id = 2\ntoken_file = ", "\n"},
		{true, fuzzListenerNew + "[host_check]\ncommand = [\"/usr/local/sbin/host-check\"]\nheartbeat_url_file = ", "\n"},
		{true, "instances = [\"a\"]\n[[channel]]\nname = \"telegram\"\nplugin = \"code6x.pullgate/channel-telegram\"\nsecret_file = ", "\nsettings = { chat_id = 42 }\n[[approver]]\nname = \"owner\"\nchannel = \"telegram\"\nid = \"1\"\n"},
		{true, "instances = [\"a\"]\nowner_id = 1\nchat_id = 2\napi_url = ", "\n"},
		{true, "instances = [\"a\"]\n[[channel]]\nname = \"telegram\"\nplugin = \"code6x.pullgate/channel-telegram\"\nsettings = { chat_id = 42, api_url = ", " }\n[[approver]]\nname = \"owner\"\nchannel = \"telegram\"\nid = \"1\"\n"},
		{false, "[commands]\napply = [\"/x\"]\n[repo]\nurl = \"ssh://git@git.example.com/x.git\"\ndeploy_key = ", "\n"},
		{false, "[commands]\napply = [\"/x\"]\n[repo]\nurl = ", "\n"},
		{false, fuzzInstance + "[[sink]]\nname = \"hooks\"\nplugin = \"code6x.pullgate/sink-http\"\nsecret_file = ", "\n"},
		{false, fuzzInstance + "[github]\nrepository = \"owner/config-repo\"\nenvironment = \"example-host\"\ntoken_file = ", "\n"},
	}
	for k := range keys {
		for s := range secrets {
			f.Add(uint8(k), uint8(s), `"`, `"`)
		}
		f.Add(uint8(k), uint8(k), ``, ``)
		f.Add(uint8(k), uint8(k+1), `"`, ``)
		f.Add(uint8(k), uint8(k+2), `["`, `"`)
		f.Add(uint8(k), uint8(k+3), `"\`, `"`)
		f.Add(uint8(k), uint8(k+4), `'`, `' x`)
		// The TOML decoder quotes the whole text before a bad escape.
		f.Add(uint8(k), uint8(k), `"`, `\uZZ"`)
		// The secret is the name of a key.
		f.Add(uint8(k), uint8(k), `"x", "`, `" = 1`)
		f.Add(uint8(k), uint8(k), `{"`, `" = 1}`)
	}
	f.Fuzz(func(t *testing.T, k, s uint8, before, after string) {
		if strings.ContainsAny(before+after, "\r\n") {
			return // another line is another key
		}
		key := keys[int(k)%len(keys)]
		text := key.start + before + secrets[int(s)%len(secrets)] + after + key.end
		var err error
		if key.listener {
			_, err = ParseListener(fuzzPath("listener.toml"), []byte(text))
		} else {
			_, err = Parse(fuzzPath("x.toml"), "x", []byte(text))
		}
		if err == nil {
			return
		}
		// Quotes can make the secret the name of a key. Names are shown.
		var all map[string]any
		if md, err := toml.Decode(text, &all); err == nil && slices.ContainsFunc(md.Keys(), func(k toml.Key) bool { return strings.Contains(strings.Join(k, "."), core) }) {
			return
		}
		// Also no part of it: 8 characters of a token are too many.
		for i := 0; i+8 <= len(core); i++ {
			if strings.Contains(err.Error(), core[i:i+8]) {
				t.Fatal("the error of this config shows the secret (not printed here)")
			}
		}
	})
}

// matches says whether the pattern matches the path, in another way than
// message.Match: ok[j] is whether the parts of the pattern until now match
// the first j parts of the path. An empty, "." or ".." part, which no path of
// git has, matches only itself.
func matches(pattern, p string) bool {
	one := func(pat, part string) bool {
		if part == "" || part == "." || part == ".." {
			return pat == part
		}
		m, err := path.Match(pat, part)
		return err == nil && (m || pat == "**")
	}
	parts := strings.Split(p, "/")
	if !strings.Contains(pattern, "/") && pattern != "**" && one(pattern, parts[len(parts)-1]) {
		return true
	}
	ok := make([]bool, len(parts)+1)
	ok[0] = true
	for _, pat := range strings.Split(pattern, "/") {
		next := make([]bool, len(parts)+1)
		for j := range next {
			next[j] = j > 0 && ok[j-1] && one(pat, parts[j-1])
			if pat == "**" {
				next[j] = ok[j] || j > 0 && next[j-1] && one(pat, parts[j-1])
			}
		}
		ok = next
	}
	return ok[len(parts)]
}

// FuzzWatch: a [watch] pattern of a config on a host never loses a path that
// it matches as it is written. The pattern that pullgate reads in place of a
// broken one is not broken, and covers what the owner meant (DESIGN.md
// section 5).
func FuzzWatch(f *testing.F) {
	for _, c := range [][2]string{
		{"policy/**", "policy/a/b.toml"}, {"*.toml", "a/b.toml"}, {"**", "a"}, {"**/units/*.service", "a/b/units/x.service"}, {"etc/*/conf", "etc/x/y/conf"},
		{"gate/", "gate/a"}, {"gate/[a", "gate/b"}, {"x/../gate/**", "gate/a"}, {"./a", "a"}, {"[z-a]", "z"}, {"**/..", "a"}, {"a//b", "a/b"}, {`\.\.`, ".."},
		{"**/a/**/b", "a/a/b/b"}, {"**/a/**/a/**/a/**/a/**/b", "a/a/a/a/a/a/a/a/a/a/a/x"}, {"[^a]*", "b"}, {"[a-c]/?", "b/\u00e9"}, {"a\\", "a"}, {"Gate/**", "gate/a"}, {"\x00", "\x00"}, {"[", "["}, {"..", ".."},
		{"gate/", "gate/"}, {"gate/.", "gate/."}, {"x/../gate", "x/../gate"}, {"**/../gate/x", "a/b/../gate/x"}, {"gate//*.toml", "gate//a.toml"}, {"a/b/..", "a/b/.."},
	} {
		f.Add(c[0], c[1])
	}
	f.Fuzz(func(t *testing.T, pattern, p string) {
		if pattern == "" || pattern[0] == '/' {
			return // a config error
		}
		if len(p) > 200 || len(pattern) > 200 {
			return
		}
		w := Watch{Paths: []string{pattern}}
		read := w.Patterns()[0]
		if read == "" || read[0] == '/' {
			t.Fatalf("%q is read as %q", pattern, read)
		}
		if (len(w.Problems()) == 0) != (read == pattern) {
			t.Fatalf("%q is read as %q, and its problems are %v", pattern, read, w.Problems())
		}
		if again := (Watch{Paths: []string{read}}).Problems(); len(again) > 0 {
			t.Fatalf("%q is read as %q, which can match nothing: %v", pattern, read, again)
		}
		if clean := path.Clean(p); clean != p {
			// p is written as the owner can write a pattern: "gate/" or
			// "x/../gate". The pattern that is read covers what p means, and
			// all below it when p names a folder.
			if p == "" || p[0] == '/' || clean == "." || strings.HasPrefix(clean, "..") || strings.Contains(p, "\x00") || !matches(pattern, p) {
				return
			}
			if !message.Match(read, clean) {
				t.Fatalf("%q means %q, but it is read as %q, which does not match it", pattern, clean, read)
			}
			if last := p[strings.LastIndex(p, "/")+1:]; (last == "" || last == "." || last == "..") && !message.Match(read, clean+"/x") {
				t.Fatalf("%q means the folder %q, but it is read as %q, which misses a file in it", pattern, clean, read)
			}
			return
		}
		if p == "." || p == ".." || strings.HasPrefix(p, "../") || p[0] == '/' || strings.Contains(p, "\x00") {
			return // no path of git
		}
		for _, q := range []string{pattern, read} {
			got, want := message.Match(q, p), matches(q, p)
			// On macOS and Windows it also matches in another letter case.
			if want && !got || got && !want && runtime.GOOS == "linux" {
				t.Fatalf("pattern %q, path %q: %v, want %v", q, p, got, want)
			}
		}
		if matches(pattern, p) && !message.Match(read, p) {
			t.Fatalf("%q matches %q, but it is read as %q, which does not", pattern, p, read)
		}
	})
}
