package config

import (
	"fmt"
	"path/filepath"

	"github.com/BurntSushi/toml"
)

// DefaultListenerUser is the [listener] user when the config sets none,
// and DefaultCheckUser the [commands] check_user. pullgate setup makes
// both. The names of system users of macOS start with "_".
const (
	DefaultListenerUser = "_pullgate"
	DefaultCheckUser    = "_pullgatecheck"
)

// onlyLinux are the keys of NAME.toml that do nothing on macOS, each with
// what it belongs to.
var onlyLinux = []struct {
	key  []string
	name string // as the errors write it
	why  string
}{
	{[]string{"promotion"}, "[promotion]", "promotion works only on Linux"},
	{[]string{"sink"}, "[[sink]]", "sinks work only on Linux"},
	{[]string{"github"}, "[github]", "GitHub deployment reports work only on Linux"},
	{[]string{"instances"}, "[instances]", "a manager instance works only on Linux"},
	{[]string{"config"}, "[config]", "a config instance works only on Linux"},
	{[]string{"drift"}, "[drift]", "the drift report works only on Linux"},
	{[]string{"commands", "drift"}, "[commands] drift", "the drift report works only on Linux"},
	{[]string{"commands", "drift_timeout"}, "[commands] drift_timeout", "the drift report works only on Linux"},
	{[]string{"limits", "drift_notices_per_day"}, "[limits] drift_notices_per_day", "the drift report works only on Linux"},
	{[]string{"commands", "reboot"}, "[commands] reboot", "an apply that ends with a reboot works only on Linux"},
	{[]string{"commands", "boot_timeout"}, "[commands] boot_timeout", "an apply that ends with a reboot works only on Linux"},
	{[]string{"commands", "check_sandbox"}, "[commands] check_sandbox", "there is no systemd on macOS: check and summary run as check_user"},
	{[]string{"commands", "check_network"}, "[commands] check_network", "it needs the systemd sandbox of Linux"},
	{[]string{"commands", "check_memory"}, "[commands] check_memory", "it needs the systemd sandbox of Linux"},
	{[]string{"commands", "check_tasks"}, "[commands] check_tasks", "it needs the systemd sandbox of Linux"},
}

// validateKeys refuses each key of the file that does nothing on macOS,
// by its name (DESIGN.md, "macOS"), whatever its value is.
func validateKeys(c *Instance, md toml.MetaData) error {
	for _, u := range onlyLinux {
		if md.IsDefined(u.key...) {
			return c.errf(u.name, "%s. Fix: remove it from the config of this Mac", u.why)
		}
	}
	if c.ApprovalLevel == LevelSigned {
		return c.errf("approval_level", "the level \"signed\" works only on Linux. Fix: remove it from the config of this Mac")
	}
	return nil
}

const noUpdate = "the bot does not update pullgate on macOS; run install-macos.sh for that"

// validateListenerKeys is validateKeys for listener.toml.
func validateListenerKeys(c *Listener, md toml.MetaData) error {
	refuse := func(key, why string) error {
		return fmt.Errorf("%s: %s: %s. Fix: remove it from the config of this Mac", c.Path, key, why)
	}
	switch {
	case md.IsDefined("host_check"):
		return refuse("[host_check]", "the host check works only on Linux")
	case md.IsDefined("reboot"):
		return refuse("[reboot]", "/reboot works only on Linux")
	case md.IsDefined("add"):
		return refuse("[add]", "/add works only on Linux")
	case c.ApprovalLevel == LevelSigned:
		return refuse("approval_level", "the level \"signed\" works only on Linux")
	case md.IsDefined("signing"):
		return refuse("[signing]", "the level \"signed\" works only on Linux")
	case md.IsDefined("passkey"):
		return refuse("[[passkey]]", "the level \"signed\" works only on Linux")
	case len(c.Channels) > 1:
		return refuse("the second [[channel]]", "the agent of macOS has one channel")
	}
	for i, ch := range c.Channels {
		if ch.Plugin != ChannelTelegram {
			return refuse(fmt.Sprintf("channel %d, plugin", i+1), fmt.Sprintf("%q does not run on macOS, only %q", ch.Plugin, ChannelTelegram))
		}
	}
	for _, k := range md.Keys() { // also a key that is false
		switch s := k.String(); s {
		case "approver.reboot":
			return refuse("[[approver]] reboot", "/reboot works only on Linux")
		case "approver.update":
			return refuse("[[approver]] update", noUpdate)
		case "updates.check", "updates.gh", "updates.test_server":
			return refuse(s, noUpdate)
		}
	}
	return nil
}

func listenerDefaults(c *Listener) {
	root := filepath.Dir(c.Path)
	if c.SpoolDir == "" {
		c.SpoolDir = filepath.Join(root, "spool")
	}
	if c.StateFile == "" {
		c.StateFile = filepath.Join(root, "listener", "state.json")
	}
	if c.TokenFile == "" {
		c.TokenFile = filepath.Join(root, "bot-token")
	}
	if c.APIURL == "" {
		c.APIURL = "https://api.telegram.org"
	}
}
