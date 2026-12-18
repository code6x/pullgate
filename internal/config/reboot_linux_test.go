package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/testgit"
)

// TestRebootTable: [reboot] of listener.toml (DESIGN.md section 33): off
// by default, its form checked, and an unknown key refused.
func TestRebootTable(t *testing.T) {
	d := testgit.PrivateDir(t)
	p := filepath.Join(d, "listener.toml")
	body := "owner_id = 1\nchat_id = 1\ninstances = [\"a\"]\n"
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body+s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("")
	c, err := LoadListenerForUpdate(p, uid())
	if err != nil {
		t.Fatal(err)
	}
	if c.Reboot.Command != nil || c.Reboot.Notice {
		t.Fatalf("the defaults: %+v", c.Reboot)
	}
	write("[reboot]\ncommand = [\"/usr/sbin/shutdown\", \"-r\", \"now\"]\nnotice = true\n")
	if c, err = LoadListenerForUpdate(p, uid()); err != nil || strings.Join(c.Reboot.Command, " ") != "/usr/sbin/shutdown -r now" || !c.Reboot.Notice {
		t.Fatalf("set: %+v %v", c, err)
	}
	for _, bad := range []string{
		"command = []",
		"command = [\"\"]",
		"command = [\"systemctl\", \"reboot\"]",
		"command = [\"/usr/bin/../bin/systemctl\", \"reboot\"]",
		"command = [\"/usr/bin/systemctl\", \"a\\u0000b\"]",
		"command = \"/usr/bin/systemctl reboot\"",
		"notice = \"yes\"",
		"allow = [\"second-admin\"]",
	} {
		write("[reboot]\n" + bad + "\n")
		if _, err := LoadListenerForUpdate(p, uid()); err == nil {
			t.Errorf("%q: accepted", bad)
		} else if !strings.Contains(err.Error(), "Fix") && !strings.Contains(err.Error(), "reboot") {
			t.Errorf("%q: the error does not say where: %v", bad, err)
		}
	}
}

// TestRebootFlagOfApprovers: reboot = true is off by default; the owner
// of the old keys gets it, as it gets update = true, and the new form
// that doctor prints keeps it (DESIGN.md section 33).
func TestRebootFlagOfApprovers(t *testing.T) {
	d := testgit.PrivateDir(t)
	p := filepath.Join(d, "listener.toml")
	if err := os.WriteFile(p, []byte("owner_id = 123456789\nchat_id = 1\ninstances = [\"a\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadListenerForUpdate(p, uid())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.RebootApprover(LegacyChannel, "123456789"); !ok {
		t.Fatal("the owner of the old keys must get reboot = true")
	}
	if !strings.Contains(c.NewForm(), "\nreboot = true\n") {
		t.Fatalf("the new form must keep reboot = true:\n%s", c.NewForm())
	}
	newForm := "instances = [\"a\"]\n[[channel]]\nname = \"telegram\"\nplugin = \"" + ChannelTelegram + "\"\nsecret_file = \"/etc/pullgate/bot-token\"\n[channel.settings]\nchat_id = 1\n" +
		"[[approver]]\nname = \"owner\"\nchannel = \"telegram\"\nid = \"123456789\"\nupdate = true\n" +
		"[[approver]]\nname = \"second-admin\"\nchannel = \"telegram\"\nid = \"987654321\"\nreboot = true\n"
	if err := os.WriteFile(p, []byte(newForm), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err = LoadListenerForUpdate(p, uid()); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.RebootApprover("telegram", "123456789"); ok {
		t.Fatal("update = true must not allow /reboot")
	}
	if _, ok := c.RebootApprover("telegram", "987654321"); !ok {
		t.Fatal("reboot = true must allow /reboot")
	}
	if _, ok := c.UpdateApprover("telegram", "987654321"); ok {
		t.Fatal("reboot = true must not allow /update")
	}
	if _, ok := c.RebootApprover("other", "987654321"); ok {
		t.Fatal("the flag holds only on its own channel")
	}
}
