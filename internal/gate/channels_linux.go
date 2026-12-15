package gate

import (
	"fmt"
	"path/filepath"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/spool"
)

// resolveOwners finds the owners of a channel's spool; tests change it.
var resolveOwners = ResolveOwners

// UseChannels sets the spool of every channel of l (DESIGN.md section
// 30, "More than one channel"): the first channel keeps Spool and
// Owners, each other one has SPOOL/_channels/N (N its place in
// listener.toml) and its own user. As root: no two channels share a uid
// or a group, and no channel is, or shares a uid or group with, a check
// user of any instance of the host. So with more than one channel, a
// config of the host that cannot be read stops run and apply.
func (e *Env) UseChannels(l *config.Listener) error {
	if l == nil || len(l.Channels) <= 1 {
		e.Channels = nil
		return nil
	}
	chs := []ChannelSpool{{Name: l.Channels[0].Name, Spool: e.Spool, Owners: e.Owners}}
	for i := 1; i < len(l.Channels); i++ {
		name := l.Channels[i].Name
		o, err := resolveOwners(l.ChannelUser(i))
		if err != nil {
			// That channel is left out: no question goes there, and no
			// decision comes from it. The others go on.
			e.Log.Error("a channel is left out: its user cannot be looked up", "channel", name, "err", err)
			continue
		}
		chs = append(chs, ChannelSpool{Name: name, Spool: spool.Dirs{Base: config.ChannelSpool(e.Spool.Base, i), Name: e.Cfg.Name}, Owners: o})
	}
	if e.UID == 0 {
		for i, a := range chs {
			if a.Owners.ListenerUID == e.Sandbox.UID || a.Owners.ListenerGID == e.Sandbox.GID {
				return fmt.Errorf("%s: the user of the channel %s is the check user of %s or shares its group: a check that is taken over could write decisions (THREAT-MODEL.md T2). Fix: give the channel its own user", l.Path, a.Name, e.Cfg.Name)
			}
			if i == 0 {
				// The check users of every instance of the host: a
				// check of another instance must not write decisions
				// here either.
				checks, err := plugin.HostCheckUsers(filepath.Dir(e.Cfg.Path), e.UID)
				if err == nil {
					err = plugin.DistinctChannels(l, checks, nil)
				}
				if err != nil {
					return err
				}
			}
			for _, b := range chs[i+1:] {
				if a.Owners.ListenerUID == b.Owners.ListenerUID || a.Owners.ListenerGID == b.Owners.ListenerGID {
					return fmt.Errorf("%s: the channels %s and %s share a user or a group, so one could write the other's decisions. Fix: give each [[channel]] its own user, with its own group", l.Path, a.Name, b.Name)
				}
			}
		}
	}
	e.Channels = chs
	return nil
}
