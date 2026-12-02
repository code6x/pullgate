package bootstrap

import (
	"context"
	"path/filepath"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/owned"
	"github.com/code6x/pullgate/internal/state"
)

// trackWrite runs a short local write under the same lock as its baseline
// update. The caller of trackLocked already holds the lock.
func (o *Options) trackWrite(ctx context.Context, write func(map[string]string) error) error {
	return o.withUpdateLock(ctx, func() error { return o.trackLocked(write) })
}

func (o *Options) trackLocked(write func(map[string]string) error) error {
	if o.Setup == nil {
		return write(make(map[string]string))
	}
	entries, err := owned.Load(o.Setup.StateDir, o.Setup.UID)
	if err != nil {
		return err
	}
	if err := write(entries); err != nil {
		return err
	}
	return owned.Save(o.Setup.StateDir, entries)
}

// writeInstanceMode records the effective mode written by bootstrap. Recipe
// updates have no Setup and preserve the mode, including any earlier drift.
func (o *Options) writeInstanceMode(ctx context.Context, path string, data []byte) error {
	return o.trackWrite(ctx, func(entries map[string]string) error {
		if err := state.WriteFileAtomic(path, data, 0o600); err != nil {
			return err
		}
		entries[filepath.Base(path)] = config.ModeAsk
		return nil
	})
}
