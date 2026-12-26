package plugin

import (
	"fmt"
	"log/slog"
	"path/filepath"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
)

// BadChannels checks the plugin of each [[channel]] of l, as pullgate
// channel-exec does before it starts it: it is in the catalog, it is of
// the type channel, and its file has the owner, the mode and the SHA-256
// that the catalog needs. It returns the error of each channel that
// fails, by name.
//
// Root calls it under the lock, before it asks on a channel or takes a
// decision from it (DESIGN.md section 30): a channel that was started
// before the owner removed or changed its plugin may still run, and must
// decide nothing. The channel-telegram that is part of pullgate is not
// checked: it is this binary. A [[plugin]] of the catalog with that ID
// replaces it, and is checked as any other. So the catalog is read on
// every host: none is fine, and one that cannot be read refuses every
// channel, because it may replace channel-telegram.
func BadChannels(configDir string, uid uint32, l *config.Listener) map[string]error {
	bad := map[string]error{}
	if l == nil {
		return bad
	}
	var c *Caller
	cat, err := Load(filepath.Join(configDir, File), uid, Builtins)
	if err == nil {
		c = &Caller{Catalog: cat, UID: uid}
	}
	for _, ch := range l.Channels {
		if err := channelPlugin(c, err, ch); err != nil {
			bad[ch.Name] = err
		}
	}
	return bad
}

// RefusedError is the error of a start whose first channel has a refused
// plugin.
type RefusedError struct{ Err error }

func (e *RefusedError) Error() string {
	return e.Err.Error() + ". Until it is fixed, nothing is asked and no decision is taken"
}

func (e *RefusedError) Unwrap() error { return e.Err }

// FirstRefused is the RefusedError of the first channel of l, or nil.
func FirstRefused(l *config.Listener, bad map[string]error) error {
	if l == nil || len(l.Channels) == 0 || bad[l.Channels[0].Name] == nil {
		return nil
	}
	return &RefusedError{Err: bad[l.Channels[0].Name]}
}

// DropRefused logs each refused channel of l (bad, from BadChannels), and
// removes the decisions and the requests that wait in its spool: name (an
// instance, _update, _reboot, _add) under base. So a file that it wrote
// while its plugin was refused never counts later, and never starts a
// unit again and again. The caller holds the lock of name. It returns how
// many files it removed.
func DropRefused(log *slog.Logger, base, name string, l *config.Listener, bad map[string]error) (inbox, checks int) {
	if l == nil {
		return 0, 0
	}
	for i, ch := range l.Channels {
		why := bad[ch.Name]
		if why == nil {
			continue
		}
		in, ck, err := spool.Dirs{Base: config.ChannelSpool(base, i), Name: name}.Drop()
		log.Error("a channel is refused: its plugin did not pass its checks. It gets no question, and nothing that it wrote counts", "channel", ch.Name, "removed_decisions", in, "removed_requests", ck, "err", why)
		if err != nil {
			log.Error("the files of a refused channel cannot be removed", "channel", ch.Name, "err", err)
		}
		inbox, checks = inbox+in, checks+ck
	}
	return inbox, checks
}

// StillAsked returns the channels of an open question without the refused
// ones. asked is what the question holds: none means the first channel of
// l. An empty result means that nobody can answer the question any more.
func StillAsked(asked []string, l *config.Listener, bad map[string]error) []string {
	if len(asked) == 0 && l != nil && len(l.Channels) > 0 {
		asked = []string{l.Channels[0].Name}
	}
	var left []string
	for _, ch := range asked {
		if bad[ch] == nil {
			left = append(left, ch)
		}
	}
	return left
}

func channelPlugin(c *Caller, lerr error, ch config.Channel) error {
	if lerr != nil {
		return fmt.Errorf("the plugin of the channel %s cannot be checked: %w", ch.Name, lerr)
	}
	if err := ChannelEntry(c.Catalog, ch); err != nil {
		return err
	}
	if c.Catalog.Find(ch.Plugin).Builtin {
		return nil // this binary, which runs now
	}
	if _, err := c.Check(ch.Plugin); err != nil {
		return fmt.Errorf("the channel %s: %w", ch.Name, err)
	}
	return nil
}

// ChannelEntry checks that the plugin of ch is in the catalog, and of the
// type channel.
func ChannelEntry(cat *Catalog, ch config.Channel) error {
	switch p := cat.Find(ch.Plugin); {
	case p == nil:
		return fmt.Errorf("the channel %s names the plugin %s, which is not in the catalog %s. Fix: add a [[plugin]] with this id and type = %q, or name %s in the [[channel]]", ch.Name, ch.Plugin, cat.Path, ChannelType, config.ChannelTelegram)
	case p.Type != ChannelType:
		return fmt.Errorf("the channel %s names the plugin %s, which is of the type %q, not %q. Fix: name a channel plugin in listener.toml", ch.Name, ch.Plugin, p.Type, ChannelType)
	}
	return nil
}
