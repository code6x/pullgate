package bootstrap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/code6x/pullgate/internal/state"
)

// recipeLocks is the folder of the recipe locks in the state folder: one
// folder NAME with a file "lock" for each instance NAME.
const recipeLocks = "_recipe"

// DefaultRecipeWait is how long recipe update and recipe use wait for the
// recipe lock of the instance. It is short: the apply that calls them has a
// time limit. Bootstrap waits DefaultLockWait.
const DefaultRecipeWait = 5 * time.Minute

// ErrRecipeBusy is in the error of a recipe lock that did not come free.
var ErrRecipeBusy = errors.New("another program sets up its recipe now")

// lockRecipes takes the recipe lock of each instance of names: whoever runs
// the setup of a recipe, or writes NAME.toml and NAME.recipe of one, holds it
// from its compare of the two files to the last write
// (code6x/pullgate#288). So an older setup never runs after, or next to, the
// install of a newer version.
//
// It is no lock of the instance: the apply of an instance may run bootstrap
// or recipe use while it holds that one. The order is: the lock of an
// instance, its recipe lock, then the lock of the updates (DESIGN.md section
// 17). So the caller must not hold the lock of the updates. The names are
// taken in sorted order, so two bootstraps of the same instances never wait
// for each other.
//
// free lets every lock go; it is safe to call it again. Without Setup (tests
// of the other steps) there is no lock.
func (o *Options) lockRecipes(ctx context.Context, wait time.Duration, names ...string) (free func(), err error) {
	held := map[string]*os.File{}
	free = func() {
		for n, f := range held {
			_ = f.Truncate(0)
			// Not only a close: a daemon that the setup started may still
			// have the file open (runSetup).
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
			delete(held, n)
			delete(o.recipeLock, n)
		}
	}
	if o.recipeLock == nil {
		o.recipeLock = map[string]*os.File{}
	}
	if o.Setup == nil {
		return free, nil
	}
	until := time.Now().Add(wait)
	for _, n := range slices.Compact(slices.Sorted(slices.Values(names))) {
		f, err := o.lockRecipe(ctx, n, wait, until)
		if err != nil {
			free()
			return func() {}, err
		}
		held[n], o.recipeLock[n] = f, f
	}
	return free, nil
}

func (o *Options) lockRecipe(ctx context.Context, name string, wait time.Duration, until time.Time) (*os.File, error) {
	s := o.Setup
	d := filepath.Join(s.StateDir, recipeLocks)
	for _, p := range []string{d, filepath.Join(d, name)} {
		if err := rootFolder(p, s.UID); err != nil {
			return nil, err
		}
	}
	d = filepath.Join(d, name)
	file := filepath.Join(d, "lock")
	command := cmp.Or(s.Command, "pullgate bootstrap")
	for said := false; ; {
		f, err := state.Dir{Path: d}.Lock(false)
		if err == nil {
			// Only for the text of a program that waits: the lock is the flock.
			who := fmt.Sprintf("%s (process %d, since %s)", command, os.Getpid(), time.Now().UTC().Format("2006-01-02 15:04 UTC"))
			if err := f.Truncate(0); err == nil {
				_, _ = f.WriteAt([]byte(who), 0)
			}
			return f, nil
		}
		if !errors.Is(err, state.ErrBusy) {
			return nil, fmt.Errorf("the lock %s: %w. Nothing more was written. Fix: it must be a file of root, not a link; when nothing of pullgate runs, remove it", file, err)
		}
		if !time.Now().Before(until) {
			return nil, fmt.Errorf("instance %s: %w: %s holds %s, and it did not end in %s. Nothing more was written. Fix: wait until it ends (ps aux | grep -e pullgate -e recipes; the setup of a recipe may go on when its pullgate was killed), then run %s again", name, ErrRecipeBusy, holder(file), file, wait, command)
		}
		if !said {
			o.say("Instance %s: waiting for %s: %s sets up its recipe now…", name, file, holder(file))
			said = true
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// holder is the program that holds the recipe lock file, as it wrote itself
// into it.
func holder(file string) string {
	b, err := os.ReadFile(file) //nolint:gosec // a file in root's own folder
	if s := strings.TrimSpace(string(b)); err == nil && s != "" {
		return s
	}
	return "another pullgate"
}

// rootFolder makes the folder d when it is missing, and refuses one that
// another user than uid could write.
func rootFolder(d string, uid uint32) error {
	if err := os.Mkdir(d, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("make %s: %w. Fix: check that %s exists and that root can write it", d, err, filepath.Dir(d))
	}
	fi, err := os.Lstat(d)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || st.Uid != uid || fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is not a folder of root that only root can write. Nothing more was written. Fix: check what is in it, then chown root %s and chmod 700 %s", d, d, d)
	}
	return nil
}
