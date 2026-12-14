package plugin

import (
	"fmt"
	"path/filepath"

	"github.com/code6x/pullgate/internal/config"
)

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
