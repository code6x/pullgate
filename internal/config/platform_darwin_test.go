package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const macBase = `[repo]
url = "ssh://git@git.example.com/config-repo.git"
deploy_key = "/Library/pullgate/deploy-key"
known_hosts = "/Library/pullgate/known-hosts"
`

// TestMacOSRefusesKeys: each key that does nothing on macOS is an error
// that names it.
func TestMacOSRefusesKeys(t *testing.T) {
	cmds := "[commands]\napply = [\"/bin/sh\", \"/Library/pullgate/apply.sh\"]\n"
	c, err := Parse("example.toml", "example", []byte("mode = \"auto\"\n"+macBase+cmds+"check = [\"/Library/pullgate/check.sh\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Commands.CheckUser != "_pullgatecheck" || c.Listener.User != "_pullgate" {
		t.Fatalf("users %q and %q", c.Commands.CheckUser, c.Listener.User)
	}
	for _, tc := range []struct{ key, top, commands, end string }{
		{key: "[commands] drift:", commands: `drift = ["/bin/x"]`},
		{key: "[commands] drift_timeout:", commands: `drift_timeout = "2m"`},
		{key: "[commands] drift_timeout:", commands: `drift_timeout = "0s"`},
		{key: "[commands] check_sandbox:", commands: `check_sandbox = ""`},
		{key: "[limits] drift_notices_per_day:", end: "[limits]\ndrift_notices_per_day = 0"},
		{key: "[commands] reboot:", commands: `reboot = ["/sbin/reboot"]`},
		{key: "[commands] boot_timeout:", commands: `boot_timeout = "5m"`},
		{key: "[commands] check_sandbox:", commands: `check_sandbox = "systemd"`},
		{key: "[commands] check_sandbox:", commands: `check_sandbox = "default"`},
		{key: "[commands] check_network:", commands: `check_network = false`},
		{key: "[commands] check_memory:", commands: `check_memory = "1G"`},
		{key: "[commands] check_tasks:", commands: `check_tasks = 64`},
		{key: "approval_level:", top: `approval_level = "signed"`},
		{key: "[drift]:", end: "[drift]\nreapply = \"ask\""},
		{key: "[limits] drift_notices_per_day:", end: "[limits]\ndrift_notices_per_day = 5"},
		{key: "[github]:", end: "[github]\nrepository = \"owner/config-repo\"\nenvironment = \"example-host\"\ntoken_file = \"/Library/pullgate/t\""},
		{key: "[[sink]]:", end: "[[sink]]\nname = \"a\"\nplugin = \"example.org/a\""},
		{key: "[promotion]:", end: "[promotion]\nfrom = \"staging\""},
		{key: "[instances]:", end: "[instances]"},
	} {
		_, err := Parse("example.toml", "example", []byte(tc.top+"\n"+macBase+cmds+tc.commands+"\n"+tc.end+"\n"))
		if err == nil || !strings.Contains(err.Error(), tc.key) || !strings.Contains(err.Error(), "Fix: ") {
			t.Errorf("%s %s: got %v", tc.key, tc.commands, err)
		}
	}
}

func TestMacOSListenerKeys(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{filepath.Dir(dir), dir} {
		if err := os.Chmod(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	p := filepath.Join(dir, "listener.toml")
	load := func(text string) (*Listener, error) {
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return LoadListener(p, uint32(os.Getuid()))
	}
	const ch = "[[channel]]\nname = \"telegram\"\nplugin = \"code6x.pullgate/channel-telegram\"\n[channel.settings]\nchat_id = 11\n"
	const ap = "[[approver]]\nname = \"owner\"\nchannel = \"telegram\"\nid = \"11\"\n"
	const inst = "instances = [\"example\"]\n"
	c, err := load(inst + ch + ap)
	if err != nil {
		t.Fatal(err)
	}
	if c.TokenFile != filepath.Join(dir, "bot-token") || c.SpoolDir != filepath.Join(dir, "spool") ||
		c.StateFile != filepath.Join(dir, "listener", "state.json") || c.Updates.ListenerUser != "_pullgate" {
		t.Fatalf("defaults: %+v", c)
	}
	if _, err := load(inst + "owner_id = 11\nchat_id = 11\n"); err != nil {
		t.Fatalf("the old keys: %v", err)
	}
	c, err = load(inst + ch + ap + "update = true\n[updates]\ncheck = false\ngh = \"/x/gh\"\ntest_server = \"http://127.0.0.1:1\"\n")
	if err != nil {
		t.Fatalf("the keys of the updates: %v", err)
	}
	if _, ok := c.UpdateApprover("telegram", "11"); !ok || c.Updates.Notices() || c.Updates.GH != "/x/gh" || c.Updates.TestServer == "" {
		t.Fatalf("the keys of the updates do not count: %+v", c.Updates)
	}
	for _, tc := range []struct{ key, text string }{
		{"[host_check]:", inst + ch + ap + "[host_check]\ncommand = [\"/bin/x\"]\n"},
		{"[reboot]:", inst + ch + ap + "[reboot]\nnotice = true\n"},
		{"[reboot]:", inst + ch + ap + "[reboot]\nnotice = false\n"},
		{"[add]:", inst + ch + ap + "[add]\ntelegram = false\n"},
		{"[add]:", inst + ch + ap + "[add]\ntelegram = true\n"},
		{"approval_level:", "approval_level = \"signed\"\n" + inst + ch + ap},
		{"[signing]:", inst + ch + ap + "[signing]\n"},
		{"[[passkey]]:", inst + ch + ap + "[[passkey]]\n"},
		{"updates.gh:", inst + ch + ap + "[updates]\ngh = \"gh\"\n"},
		{"updates.test_server", inst + ch + ap + "[updates]\ntest_server = \"http://git.example.com\"\n"},
		{"[[approver]] reboot:", inst + ch + ap + "reboot = true\n"},
		{"[[approver]] reboot:", inst + ch + ap + "reboot = false\n"},
		{"the second [[channel]]:", inst + ch + ap + "[[channel]]\nname = \"b\"\nplugin = \"example.org/b\"\n"},
		{"channel 1, plugin:", inst + "[[channel]]\nname = \"b\"\nplugin = \"example.org/b\"\n"},
	} {
		if _, err := load(tc.text); err == nil || !strings.Contains(err.Error(), tc.key) || !strings.Contains(err.Error(), "Fix: ") {
			t.Errorf("%s got %v", tc.key, err)
		}
	}
}
