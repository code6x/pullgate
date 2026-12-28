package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/owned"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/state"
)

// undo is what a replace needs to put the old instance back: the old
// config and record, and the mode that bootstrap recorded for it.
type undo struct {
	name    string
	old     []byte // NAME.toml before
	newSum  string // the SHA-256 of the one after
	perm    os.FileMode
	record  []byte // NAME.recipe before; nil for none
	mode    string // the recorded mode of NAME.toml
	hadMode bool
}

// checkOld refuses a replace when NAME.toml is not there, or is not the
// file with the SHA-256 ReplaceSHA256.
func (o *Options) checkOld(name string) error {
	p := o.instanceConfig(name)
	h, err := owned.FileHash(p, uint32(os.Geteuid())) //nolint:gosec // a uid fits in uint32
	if err != nil {
		return fmt.Errorf("instance %s cannot be replaced: %s cannot be read safely: %w. It was not changed. Fix: run pullgate doctor %s", name, p, err, name)
	}
	if h != o.ReplaceSHA256 {
		return fmt.Errorf("instance %s is not replaced: %s changed since the question. It is kept as it is now. Fix: ask again, so that the question shows the config of now", name, p)
	}
	return nil
}

// replaceConfig writes the config b over the NAME.toml of the question,
// with copies of the old config and of an old record. It checks the old
// file again right before the write. The caller holds the lock of the
// updates; entries is the baseline. It prints no diff: pullgate add logs
// the output, and the old config may hold a secret (an argument of a
// command, the URL of a sink).
func (o *Options) replaceConfig(name string, b []byte, entries map[string]string) error {
	p, rec := o.instanceConfig(name), recipe.RecordPath(o.EtcDir, name)
	if err := o.checkOld(name); err != nil {
		return err
	}
	old, err := os.ReadFile(p) //nolint:gosec // root's own config folder
	if err != nil {
		return err
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return err
	}
	u := &undo{name: name, old: old, newSum: owned.Hash(b), perm: fi.Mode().Perm()}
	if u.record, err = os.ReadFile(rec); err != nil && !errors.Is(err, fs.ErrNotExist) { //nolint:gosec // root's own config folder
		return err
	}
	u.mode, u.hadMode = entries[filepath.Base(p)]
	o.undo = u
	if bytes.Equal(old, b) {
		o.say("Instance %s: %s is the same as the recipe's config.", name, p)
		return nil
	}
	// The copy of the record first: PutBackCutOff takes a copy of
	// the config as the sign that a replace got this far.
	at := bakMark + o.Now().Format("20060102-150405")
	if u.record != nil {
		if err := state.WriteFileAtomic(rec+at, u.record, 0o600); err != nil {
			return err
		}
		o.BackupRecord = rec + at
	}
	if err := state.WriteFileAtomic(p+at, old, 0o600); err != nil {
		return err
	}
	o.Backup = p + at
	if err := state.WriteFileAtomic(p, b, 0o600); err != nil {
		return err
	}
	entries[filepath.Base(p)] = config.ModeAsk
	o.say("Instance %s: wrote %s from the recipe (mode = \"ask\"). The old config is kept as %s.", name, p, o.Backup)
	return nil
}

// bakMark is between the name of a config or record and the time of its
// copy.
const bakMark = ".bak-"

// Copies are the copies of the old configs of an instance, the newest
// last.
func Copies(etc, name string) []string {
	l, _ := filepath.Glob(filepath.Join(etc, name+".toml"+bakMark+"*")) // sorted by name: by time
	return l
}

// PutBackCutOff puts the old instance back after a replace that was
// killed after it wrote the new config: oldSum and newSum are the SHA-256
// of the two configs, and recipeSum the one of the recipe. It is safe to
// run again. It reports whether the old config is in place now; false
// with no error: NAME.toml is another file, which is kept.
func PutBackCutOff(ctx context.Context, o *Options, name, oldSum, newSum, recipeSum string) (bool, error) {
	p, rec := o.instanceConfig(name), recipe.RecordPath(o.EtcDir, name)
	// No wait: with ErrRecipeBusy the caller tries again at its next start.
	free, err := o.lockRecipes(ctx, 0, name)
	if err != nil {
		return false, err
	}
	defer free()
	b, err := os.ReadFile(p) //nolint:gosec // root's own config folder
	if err != nil {
		return false, err
	}
	sum := owned.Hash(b)
	if sum != oldSum && sum != newSum {
		return false, nil
	}
	u := &undo{name: name, newSum: newSum, perm: 0o600}
	at := ""
	for _, c := range Copies(o.EtcDir, name) {
		if x, err := os.ReadFile(c); err == nil && owned.Hash(x) == oldSum { //nolint:gosec // root's own config folder
			u.old, at = x, strings.TrimPrefix(c, p)
		}
	}
	if u.old == nil {
		if sum == oldSum {
			return true, nil // it was killed before it wrote anything
		}
		return false, fmt.Errorf("there is no copy of the old config of %s in %s", name, o.EtcDir)
	}
	// The record goes only when it is the one of the recipe that was cut
	// off.
	now, err := os.ReadFile(rec) //nolint:gosec // root's own config folder
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	u.record = now
	if r, err := recipe.ReadInstanceRecord(rec); err == nil && r.SHA256 == recipeSum {
		if u.record, err = os.ReadFile(rec + at); err != nil && !errors.Is(err, fs.ErrNotExist) { //nolint:gosec // root's own config folder
			return false, err
		}
	}
	if c, err := config.Parse(p, name, u.old); err == nil {
		u.mode, u.hadMode = c.Mode, true
	}
	c := *o
	c.undo, c.Backup, c.BackupRecord = u, p+at, ""
	if u.record != nil {
		if _, err := os.Lstat(rec + at); err == nil {
			c.BackupRecord = rec + at
		}
	}
	if err := c.putBack(ctx, errCutOff); !errors.Is(err, errCutOff) || err.Error() != errCutOff.Error() {
		return false, err
	}
	return true, nil
}

var errCutOff = errors.New("the replace was cut off")

// putBack writes the old config and the old record again after a replace
// that failed with cause. The caller holds the recipe lock. It never writes over a NAME.toml that someone
// else changed in the meantime. It also works when ctx was stopped.
func (o *Options) putBack(ctx context.Context, cause error) error {
	u := o.undo
	p, rec := o.instanceConfig(u.name), recipe.RecordPath(o.EtcDir, u.name)
	left := func(err error) error {
		where := ""
		if o.Backup != "" {
			where = " from " + o.Backup
		}
		return fmt.Errorf("%w. ALSO: the old config of %s could not be put back: %w. Fix: as root, put %s back%s, then run pullgate doctor %s", cause, u.name, err, p, where, u.name)
	}
	now, err := os.ReadFile(p) //nolint:gosec // root's own config folder
	if err != nil {
		return left(err)
	}
	if owned.Hash(now) != u.newSum && !bytes.Equal(now, u.old) {
		return left(errors.New("it changed while the replace ran, and that change is kept"))
	}
	if !bytes.Equal(now, u.old) {
		if err := state.WriteFileAtomic(p, u.old, u.perm); err != nil {
			return left(err)
		}
	}
	if u.record != nil {
		err = state.WriteFileAtomic(rec, u.record, 0o644)
	} else if err = os.Remove(rec); errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return fmt.Errorf("%w. The old config of %s is back, but not its recipe record %s: %w. Fix: as root, remove that file", cause, u.name, rec, err)
	}
	// NAME.toml and NAME.recipe are those files again.
	for _, c := range []*string{&o.Backup, &o.BackupRecord} {
		if *c != "" && os.Remove(*c) == nil {
			*c = ""
		}
	}
	o.say("Instance %s: the old %s is back.", u.name, p)
	if o.Setup == nil {
		return cause
	}
	// Last: it waits for the lock of the updates, and only doctor reads it.
	// Also when an update replaced this program: it takes back its own entry.
	if err := o.holdUpdateLock(context.WithoutCancel(ctx), func() error {
		return o.trackLocked(func(entries map[string]string) error {
			if u.hadMode {
				entries[filepath.Base(p)] = u.mode
			} else {
				delete(entries, filepath.Base(p))
			}
			return nil
		})
	}); err != nil {
		o.say("Instance %s: the mode that bootstrap recorded could not be put back (doctor may show a note): %v", u.name, err)
	}
	return cause
}
