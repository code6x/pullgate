package hostconfig

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/owned"
	"github.com/code6x/pullgate/internal/state"
)

// journal is written before the first change, and removed when health finds
// that the change is done, or when it is undone.
type journal struct {
	Instance string            `json:"instance"` // the config instance
	Files    []journalFile     `json:"files"`
	Baseline map[string]string `json:"baseline"` // the old one of doctor
	Units    []string          `json:"units"`    // to restart after the files
}

type journalFile struct {
	Name string      `json:"name"`
	Old  []byte      `json:"old"`
	Had  bool        `json:"had"` // there was a file
	Mode os.FileMode `json:"mode"`
	GID  int         `json:"gid"`
	New  string      `json:"new"` // the hash of the new bytes; "" is no file
}

// Systemctl runs systemctl with args.
type Systemctl func(ctx context.Context, args ...string) (string, error)

// DefaultLockWait is how long an apply or a restore waits for the lock of
// the updates.
const DefaultLockWait = 15 * time.Minute

// lockUpdates takes _update/lock, also when a journal is there.
func lockUpdates(ctx context.Context, h Host, wait time.Duration, then string) (*os.File, error) {
	d := filepath.Join(h.State, state.UpdateLock)
	if err := os.Mkdir(d, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("make %s: %w", d, err)
	}
	return lock(ctx, state.Dir{Path: d, Restore: true}, wait, "an update, a bootstrap, an add or a reboot of pullgate runs", then)
}

// lock waits for the lock of d. who may hold it, and then is what to do after
// that: to wait alone does not try the commit again.
func lock(ctx context.Context, d state.Dir, wait time.Duration, who, then string) (*os.File, error) {
	until := time.Now().Add(wait)
	for {
		f, err := d.Lock(false)
		if err == nil || !errors.Is(err, state.ErrBusy) {
			return f, err
		}
		if !time.Now().Before(until) {
			return nil, errf("%s: it held the lock of %s for more than %s. Fix: wait until it ends, then %s", who, d.Path, wait, then)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Restore ends a change that was cut off: it puts the old files back. It
// does nothing without a journal. It waits for an apply that is alive.
func Restore(ctx context.Context, h Host, sc Systemctl, say func(format string, a ...any)) error {
	if _, err := os.Lstat(state.ConfigJournalFile(h.State)); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	ctx = context.WithoutCancel(ctx) // a half state is worse than a late end
	f, err := lockUpdates(ctx, h, DefaultLockWait, "start pullgate-run@NAME.service of any instance, which tries again")
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return restoreLocked(ctx, h, sc, say)
}

// restoreLocked is Restore under the lock of the updates.
func restoreLocked(ctx context.Context, h Host, sc Systemctl, say func(format string, a ...any)) error {
	p := state.ConfigJournalFile(h.State)
	if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := config.CheckConfigFile(p, h.UID); err != nil {
		return err
	}
	b, err := os.ReadFile(p) //nolint:gosec // checked just above
	if err != nil {
		return err
	}
	var j journal
	if err := json.Unmarshal(b, &j); err != nil {
		return fmt.Errorf("%s: %w. Fix: compare %s with the last good commit by hand, then remove this file", p, err, h.Etc)
	}
	stays := func(name string) {
		say("%s was changed by somebody else, so it stays as it is. Look at it.", filepath.Join(h.Etc, name))
	}
	for _, x := range j.Files {
		cur, there, err := h.current(x.Name)
		if err != nil {
			return err
		}
		old := ""
		if x.Had {
			old = owned.Hash(x.Old)
		}
		switch now := hashOf(cur, there); now {
		case old:
			continue
		case x.New:
		default:
			stays(x.Name)
			continue
		}
		err = h.put(x.Name, content{cur, there}, content{x.Old, x.Had}, x.Mode, x.GID)
		if errors.Is(err, errChanged) {
			stays(x.Name)
			continue
		}
		if err != nil {
			return err
		}
	}
	if err := owned.Save(h.State, j.Baseline); err != nil {
		return err
	}
	// The restart comes first, so that a kill here ends with a new restore.
	// But the files are whole now: a unit that does not start must not stop
	// every instance of the host.
	rerr := restart(ctx, sc, j.Units)
	if err := h.dropJournal(); err != nil {
		return err
	}
	say("The old config of the host is back.")
	if rerr != nil {
		return fmt.Errorf("%w: %w", errUnits, rerr)
	}
	return nil
}

// errUnits: the old files are back, but a unit does not run.
var errUnits = errors.New("the old files are back, but a unit did not start again")

// activeUnits are the units that run or are about to. The others were
// stopped or broken before the change, so it does not need them. Any answer
// that is not clear counts as running.
func activeUnits(ctx context.Context, sc Systemctl, units []string, say func(format string, a ...any)) []string {
	var out []string
	for _, u := range units {
		if s, err := sc(ctx, "is-active", u); err != nil && (s == "inactive" || s == "failed") {
			say("%s does not run now, so it is not restarted.", u)
			continue
		}
		out = append(out, u)
	}
	return out
}

// changedNow: the file name is not the one that the question showed.
func (h Host) changedNow(name string) error {
	return errf("%s %w, and the question did not show that. Fix: push a new commit; its question shows the host as it is now", filepath.Join(h.Etc, name), errChanged)
}

var errChanged = errors.New("was changed by somebody else just now")

// hashOf is "" for no file.
func hashOf(b []byte, there bool) string {
	if !there {
		return ""
	}
	return owned.Hash(b)
}

// current reads a file of the config as it is now.
func (h Host) current(name string) (b []byte, there bool, err error) {
	p := filepath.Join(h.Etc, name)
	if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err := config.CheckConfigFile(p, h.UID); err != nil {
		return nil, false, err
	}
	b, err = os.ReadFile(p) //nolint:gosec // checked just above
	return b, err == nil, err
}

// content is a file, or that there is none.
type content struct {
	data  []byte
	there bool
}

// put writes a file of the config, or removes it. was is the file that the
// caller saw. When it is another one now, put changes nothing and returns
// changedNow. The sync of the new text takes time, so put looks just before
// the rename: what is left is the moment between the two.
func (h Host) put(name string, was, to content, mode os.FileMode, gid int) error {
	p := filepath.Join(h.Etc, name)
	same := func() error {
		cur, there, err := h.current(name)
		if err == nil && (there != was.there || !bytes.Equal(cur, was.data)) {
			err = h.changedNow(name)
		}
		return err
	}
	if !to.there {
		if err := same(); err != nil {
			return err
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return h.syncDir(h.Etc)
	}
	f, err := os.CreateTemp(h.Etc, ".tmp-")
	if err != nil {
		return fmt.Errorf("write %s: %w", p, err)
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	_, err = f.Write(to.data)
	for _, step := range []func() error{
		func() error { return f.Chown(-1, gid) }, func() error { return f.Chmod(mode) }, f.Sync,
	} {
		if err == nil {
			err = step()
		}
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", p, err)
	}
	h.did("written " + name)
	if err := same(); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		return fmt.Errorf("write %s: %w", p, err)
	}
	return h.syncDir(h.Etc)
}

func (h Host) syncDir(p string) error {
	d, err := os.Open(p) //nolint:gosec // a folder of root
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil {
		return err
	}
	h.did("synced " + p)
	return nil
}

// dropJournal ends a change. When only the sync of the folder fails, the
// journal is gone for every process, so the change is done: a crash could at
// most bring the journal back, and then the old files.
func (h Host) dropJournal() error {
	if err := os.Remove(state.ConfigJournalFile(h.State)); err != nil {
		return err
	}
	_ = h.syncDir(h.dir())
	return nil
}

// writeJournal records the old files, which must be those of the view v that
// the question showed. want are the new ones; nil removes a file.
func (h Host) writeJournal(v *View, want map[string][]byte, baseline map[string]string, units []string) (*journal, error) {
	j := &journal{Instance: v.Instance, Baseline: baseline, Units: units}
	for _, n := range sortedKeys(want) {
		b, there, err := h.current(n)
		if err != nil {
			return nil, err
		}
		if shown, had := v.Files[n]; there != had || !bytes.Equal(b, shown) {
			return nil, h.changedNow(n)
		}
		x := journalFile{Name: n, Old: b, Had: there, Mode: newMode(n), GID: -1, New: hashOf(want[n], want[n] != nil)}
		if there {
			fi, err := os.Lstat(filepath.Join(h.Etc, n))
			if err != nil {
				return nil, err
			}
			x.Mode = fi.Mode().Perm()
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				x.GID = int(st.Gid)
			}
		}
		j.Files = append(j.Files, x)
	}
	b, err := json.Marshal(j)
	if err != nil {
		return nil, err
	}
	if err := h.ensureDir(); err != nil {
		return nil, err
	}
	if err := state.WriteFileAtomic(state.ConfigJournalFile(h.State), b, 0o600); err != nil {
		return nil, err
	}
	return j, h.syncDir(h.dir())
}

// restart restarts units, and waits until each one is active. It tries
// every unit, also after an error.
func restart(ctx context.Context, sc Systemctl, units []string) error {
	var errs []error
	for _, u := range units {
		if out, err := sc(ctx, "restart", u); err != nil {
			errs = append(errs, fmt.Errorf("systemctl restart %s: %s %w. Fix: see journalctl -u %s", u, out, err, u))
		} else if out, err := sc(ctx, "is-active", u); err != nil {
			errs = append(errs, fmt.Errorf("%s does not run after its restart: %s %w. Fix: see journalctl -u %s", u, out, err, u))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	// In one line: the report shows only the first one.
	err := errs[0]
	for _, e := range errs[1:] {
		err = fmt.Errorf("%w; %w", err, e)
	}
	return err
}
