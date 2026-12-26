package config

import (
	"fmt"
	"path/filepath"
)

// DefaultListenerUser is the [listener] user when the config sets none,
// and DefaultCheckUser the [commands] check_user. pullgate setup makes
// both. The names of system users of macOS start with "_".
const (
	DefaultListenerUser = "_pullgate"
	DefaultCheckUser    = "_pullgatecheck"
)

// validateKeys refuses each key that does nothing on macOS, by its name
// (DESIGN.md, "macOS").
func validateKeys(c *Instance) error {
	k := &c.Commands
	for _, u := range []struct {
		set      bool
		key, why string
	}{
		{c.Promotion != nil, "[promotion]", "promotion works only on Linux"},
		{len(c.Sinks) > 0, "[[sink]]", "sinks work only on Linux"},
		{c.GitHub != nil, "[github]", "GitHub deployment reports work only on Linux"},
		{c.Instances != nil, "[instances]", "a manager instance works only on Linux"},
		{k.Drift != nil, "[commands] drift", "the drift report works only on Linux"},
		{k.DriftTimeout.Duration != 0, "[commands] drift_timeout", "the drift report works only on Linux"},
		{c.Drift.Reapply != "", "[drift] reapply", "the drift report works only on Linux"},
		{c.Limits.DriftNoticesPerDay != 0, "[limits] drift_notices_per_day", "the drift report works only on Linux"},
		{k.Reboot != nil, "[commands] reboot", "an apply that ends with a reboot works only on Linux"},
		{k.BootTimeout.Duration != 0, "[commands] boot_timeout", "an apply that ends with a reboot works only on Linux"},
		{k.CheckSandbox != "", "[commands] check_sandbox", "there is no systemd on macOS: check and summary run as check_user"},
		{k.CheckNetwork != nil, "[commands] check_network", "it needs the systemd sandbox of Linux"},
		{k.CheckMemory != "", "[commands] check_memory", "it needs the systemd sandbox of Linux"},
		{k.CheckTasks != nil, "[commands] check_tasks", "it needs the systemd sandbox of Linux"},
		{c.ApprovalLevel == LevelSigned, "approval_level", "the level \"signed\" works only on Linux"},
	} {
		if u.set {
			return c.errf(u.key, "%s. Fix: remove it from the config of this Mac", u.why)
		}
	}
	return nil
}

// validateListenerKeys is validateKeys for listener.toml. It runs
// on the file as it was read.
func validateListenerKeys(c *Listener) error {
	refuse := func(key, why string) error {
		return fmt.Errorf("%s: %s: %s. Fix: remove it from the config of this Mac", c.Path, key, why)
	}
	switch {
	case c.HostCheck != nil:
		return refuse("[host_check]", "the host check works only on Linux")
	case c.Reboot.Command != nil || c.Reboot.Notice:
		return refuse("[reboot]", "/reboot works only on Linux")
	case c.Add.TestServer || c.Add.Telegram || c.Add.TelegramAllow != nil:
		return refuse("[add]", "/add works only on Linux")
	case c.ApprovalLevel == LevelSigned:
		return refuse("approval_level", "the level \"signed\" works only on Linux")
	case c.Signing != nil:
		return refuse("[signing]", "the level \"signed\" works only on Linux")
	case len(c.Passkeys) > 0:
		return refuse("[[passkey]]", "the level \"signed\" works only on Linux")
	case len(c.Channels) > 1:
		return refuse("the second [[channel]]", "the agent of macOS has one channel")
	}
	for i, ch := range c.Channels {
		if ch.Plugin != ChannelTelegram {
			return refuse(fmt.Sprintf("channel %d, plugin", i+1), fmt.Sprintf("%q does not run on macOS, only %q", ch.Plugin, ChannelTelegram))
		}
	}
	for i, a := range c.Approvers {
		if a.Reboot {
			return refuse(fmt.Sprintf("approver %d, reboot", i+1), "/reboot works only on Linux")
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
