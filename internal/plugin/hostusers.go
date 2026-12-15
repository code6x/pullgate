package plugin

import (
	"fmt"
	"path/filepath"

	"github.com/code6x/pullgate/internal/config"
)

// DistinctChannels checks the users of the channels of l (DESIGN.md
// section 30): no two share a uid or a group, and none is, or shares a
// uid or group with, a user of checks. lookup nil is os/user. Root
// calls it before it trusts the owner of a channel's files.
func DistinctChannels(l *config.Listener, checks []string, lookup func(string) (int, int, error)) error {
	r := Rules{Lookup: lookup}
	type ids struct{ uid, gid int }
	seen := map[string]ids{}
	for i, ch := range l.Channels {
		u := l.ChannelUser(i)
		uid, gid, err := r.lookup(u)
		if err != nil {
			return fmt.Errorf("%s: the user %s of the channel %s cannot be looked up: %w. Fix: useradd --system --no-create-home %s", l.Path, u, ch.Name, err, u)
		}
		for other, o := range seen {
			if o.uid == uid || o.gid == gid {
				return fmt.Errorf("%s: the channels %s and %s share a uid or a group, so one could write the other's decisions. Fix: give each channel a user of its own, with its own group", l.Path, other, ch.Name)
			}
		}
		seen[ch.Name] = ids{uid, gid}
		for _, c := range checks {
			cuid, cgid, err := r.lookup(c)
			if err != nil {
				return fmt.Errorf("the check user %s cannot be looked up: %w. Fix: make the user, or fix check_user", c, err)
			}
			if cuid == uid || cgid == gid {
				return fmt.Errorf("%s: the user of the channel %s is, or shares a uid or group with, the check user %s: a check runs code of a commit before the tap, and could write decisions. Fix: give the check its own user", l.Path, ch.Name, c)
			}
		}
	}
	return nil
}

// HostUsers are the users that no plugin may run as, from the whole
// host: the listener user of listener.toml, and the listener user and the
// check user of every instance config in configDir and of every instance
// that listener.toml lists. Any config that cannot be read is an error:
// fail closed, no plugin runs (DESIGN.md section 27).
func HostUsers(configDir string, uid uint32) ([]string, error) {
	lc, err := config.LoadListenerForUpdate(filepath.Join(configDir, "listener.toml"), uid)
	if err != nil {
		return nil, fmt.Errorf("the listener config cannot be read, so the users that no plugin may run as are not known: %w", err)
	}
	all, err := config.InstanceNames(configDir)
	if err != nil {
		return nil, fmt.Errorf("the config folder cannot be read, so the users that no plugin may run as are not known: %w", err)
	}
	users := []string{lc.Updates.ListenerUser}
	for i := range lc.Channels {
		// No other plugin runs as the user of a channel (DESIGN.md
		// section 30).
		if u := lc.ChannelUser(i); u != lc.Updates.ListenerUser {
			users = append(users, u)
		}
	}
	for _, n := range append(all, lc.Instances...) {
		ic, err := config.Load(configDir, n, uid)
		if err != nil {
			return nil, fmt.Errorf("the config of instance %s cannot be read, so its check user is not known; until it is fixed, no plugin runs on this host. Fix: run pullgate doctor: %w", n, err)
		}
		users = append(users, ic.Listener.User, ic.Commands.CheckUser)
	}
	return users, nil
}

// HostCheckUsers are the check users of every instance config in
// configDir and of every instance that listener.toml lists: a channel
// never runs as one of them or in its group (DESIGN.md section 30). Any
// config that cannot be read is an error: fail closed.
func HostCheckUsers(configDir string, uid uint32) ([]string, error) {
	lc, err := config.LoadListenerForUpdate(filepath.Join(configDir, "listener.toml"), uid)
	if err != nil {
		return nil, fmt.Errorf("the listener config cannot be read, so the check users of the host are not known: %w", err)
	}
	all, err := config.InstanceNames(configDir)
	if err != nil {
		return nil, fmt.Errorf("the config folder cannot be read, so the check users of the host are not known: %w", err)
	}
	var users []string
	for _, n := range append(all, lc.Instances...) {
		ic, err := config.Load(configDir, n, uid)
		if err != nil {
			return nil, fmt.Errorf("the config of instance %s cannot be read, so its check user is not known; until it is fixed, no channel runs on this host. Fix: run pullgate doctor: %w", n, err)
		}
		users = append(users, ic.Commands.CheckUser)
	}
	return users, nil
}
