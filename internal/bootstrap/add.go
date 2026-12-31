package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/owned"
	"github.com/code6x/pullgate/internal/safedir"
)

func (o *Options) listenerPath() string { return filepath.Join(o.EtcDir, "listener.toml") }

// loadPaired is the listener.toml of a host that is paired already
// (--add). It must pass the checks of the listener: owner, mode, keys.
func (o *Options) loadPaired() (*config.Listener, error) {
	l, err := config.LoadListenerForUpdate(o.listenerPath(), uint32(os.Geteuid())) //nolint:gosec // a uid fits in uint32
	if err != nil {
		return nil, fmt.Errorf("--add needs a host that is paired already, with a good %s: %w. Nothing was written. Fix: run pullgate doctor and fix what it says, or run bootstrap without --add to pair again", o.listenerPath(), err)
	}
	if l.Channels[0].Plugin != config.ChannelTelegram {
		return l, nil // its secret is not a bot token; pullgate doctor checks it
	}
	if _, err := os.Lstat(filepath.Join(o.EtcDir, "bot-token")); err != nil {
		return nil, fmt.Errorf("--add: %s is missing: %w. Nothing was written. Fix: run bootstrap without --add to pair again", filepath.Join(o.EtcDir, "bot-token"), err)
	}
	return l, nil
}

// checkBaseline refuses --add when listener.toml is not the file that
// bootstrap recorded, before anything is written or a setup runs. It
// reads both files under the update lock, so a command that writes them
// now is no drift. writeAddedInstances checks it again at the end.
func (o *Options) checkBaseline(ctx context.Context) error {
	if o.Setup == nil || !o.Add {
		return nil
	}
	if _, err := os.Lstat(o.Setup.StateDir); errors.Is(err, os.ErrNotExist) {
		return nil // no state yet, so no baseline
	}
	if err := safedir.CheckParents(o.Setup.StateDir, o.Setup.UID); err != nil {
		return err
	}
	return o.withUpdateLock(ctx, func() error {
		entries, err := owned.Load(o.Setup.StateDir, o.Setup.UID)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(o.listenerPath())
		if err != nil {
			return err
		}
		return o.sameListener(b, entries)
	})
}

// sameListener refuses a listener.toml that differs from the baseline.
func (o *Options) sameListener(b []byte, entries map[string]string) error {
	if want, ok := entries["listener.toml"]; ok {
		if got, err := owned.ListenerHashes(b); err != nil || !slices.Contains(got, want) {
			return fmt.Errorf("%s differs from what bootstrap recorded. Fix: if you made this edit yourself, run %s as root in a terminal, then run this again. If not, find the tool that wrote it, or run bootstrap without --add to pair again", o.listenerPath(), AcceptCommand)
		}
	}
	return nil
}

// addInstances writes listener.toml again with the new instance names
// added. Every other key stays as it was: the token, the IDs and the
// other instances are kept.
func (o *Options) addInstances(gid int) error {
	return o.trackLocked(func(entries map[string]string) error {
		return o.writeAddedInstances(gid, entries)
	})
}

func (o *Options) writeAddedInstances(gid int, entries map[string]string) error {
	p := o.listenerPath()
	l, err := o.loadPaired()
	if err != nil {
		return err
	}
	b, err := os.ReadFile(p) //nolint:gosec // root's own config folder, checked just above
	if err != nil {
		return err
	}
	if err := o.sameListener(b, entries); err != nil {
		return err
	}
	var t map[string]any
	if _, err := toml.Decode(string(b), &t); err != nil {
		return fmt.Errorf("%s: %w", p, config.TOMLError(err))
	}
	names := slices.Clone(l.Instances)
	for _, in := range o.Instances {
		if !slices.Contains(names, in.Name) {
			names = append(names, in.Name)
		}
	}
	if o.ReplaceSHA256 != "" && len(names) == len(l.Instances) {
		o.say("Kept %s: it lists the instance already.", p)
		return nil
	}
	t["instances"] = names
	var out bytes.Buffer
	fmt.Fprintf(&out, header, o.Now().Format("2006-01-02"))
	if err := toml.NewEncoder(&out).Encode(t); err != nil {
		return err
	}
	if err := writeOwned(p, out.Bytes(), 0o640, gid); err != nil {
		return err
	}
	h, err := owned.ListenerHash(out.Bytes())
	if err != nil {
		return err
	}
	entries["listener.toml"] = h
	o.say("Wrote %s: the instances are now %s.", p, strings.Join(names, ", "))
	return nil
}
