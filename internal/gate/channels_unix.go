//go:build unix

package gate

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"slices"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/safedir"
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
// config of the host that cannot be read stops run and apply. A channel
// whose plugin does not pass its checks (plugin.BadChannels) keeps its
// place here, but it gets no message and decides nothing: run and apply
// look again under the lock (refuseChannels). An instance that l does not
// list has no approvers: no channel serves it, so no decision and no command
// of one counts.
func (e *Env) UseChannels(l *config.Listener) error {
	e.privateFirst = nil
	e.unserved = l != nil && !slices.Contains(l.Instances, e.Cfg.Name)
	if e.unserved {
		e.Approval = nil
	}
	if l != nil && l.PrivateChats && len(l.Channels) > 0 {
		for _, a := range l.Approvers {
			if a.Channel == l.Channels[0].Name {
				e.privateFirst = append(e.privateFirst, a.ID)
			}
		}
	}
	e.listener, e.badChannels = l, nil
	if l == nil || len(l.Channels) == 0 {
		e.Channels, e.configured = nil, 0
		return nil
	}
	e.checkPlugins = func() map[string]error {
		return badChannels(filepath.Dir(e.Cfg.Path), e.UID, l)
	}
	e.badChannels = e.checkPlugins()
	for name, err := range e.badChannels {
		e.Log.Error("a channel is refused: its plugin did not pass its checks. It gets no message", "channel", name, "err", err)
	}
	if len(l.Channels) == 1 {
		e.Channels, e.configured = nil, 0
		return nil
	}
	e.configured = len(l.Channels)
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
				// here either. The owners that root really checks are
				// compared, the first channel's included.
				checks, err := plugin.HostCheckUsers(filepath.Dir(e.Cfg.Path), e.UID)
				if err != nil {
					return err
				}
				for _, c := range checks {
					co, err := resolveOwners(c)
					if err != nil {
						return checkUserErr(c, err)
					}
					for _, b := range chs {
						if b.Owners.ListenerUID == co.ListenerUID || b.Owners.ListenerGID == co.ListenerGID {
							return fmt.Errorf("%s: the user of the channel %s is, or shares a uid or group with, the check user %s: a check runs code of a commit before the tap, and could write decisions. Fix: give the check its own user", l.Path, b.Name, c)
						}
					}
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

// DrainUnused removes the spool name (an instance, or _update) at each
// place of SPOOL/_channels after the configured channels (a channel
// removed): no one takes its files, and its path units would start again
// and again. A channel that is only left out (its user missing) keeps its
// place. The places and the folders in them are root's; they are checked
// before the removal, and RemoveAll never follows a link inside.
func DrainUnused(base, name string, configured int, uid uint32, log *slog.Logger) {
	for n := max(configured, 1) + 1; n <= config.MaxChannels; n++ {
		place := config.ChannelSpool(base, n-1)
		dir := filepath.Join(place, name)
		if _, err := os.Lstat(dir); err != nil {
			continue
		}
		if err := safedir.CheckParents(dir, uid); err != nil {
			log.Error("the spool of a place that no channel uses is not safe to remove", "dir", dir, "err", err)
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			log.Error("the spool of a place that no channel uses cannot be removed", "dir", dir, "err", err)
			continue
		}
		log.Warn("removed the spool of a place that no channel uses; its files were refused", "dir", dir)
	}
}

// checkUserErr is err of resolveOwners for a check user: its own text says
// how to fix the listener user.
func checkUserErr(name string, err error) error {
	switch {
	case errors.As(err, new(user.UnknownUserError)):
		return fmt.Errorf("the check user %q is not there. Fix: make the user (%s), or set [commands] check_user of its instance", name, makeUser(name))
	case errors.Is(err, errRoot):
		return fmt.Errorf("the check user %q %w. Fix: set [commands] check_user of its instance to a user of its own", name, errRoot)
	case errors.Is(err, config.ErrID):
		return fmt.Errorf("the check user %q: %w. %s", name, config.ErrID, config.FixID)
	}
	return fmt.Errorf("the check user %q cannot be used (%w)", name, err)
}
