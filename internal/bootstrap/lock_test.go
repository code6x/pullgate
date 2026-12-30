package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/state"
)

// holdUpdateLock takes _update/lock as pullgate update does, and returns
// the function that frees it.
func holdUpdateLock(t *testing.T, s *Setup) func() {
	t.Helper()
	if err := os.MkdirAll(s.UpdateLockDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := state.Dir{Path: s.UpdateLockDir()}.Lock(false)
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	free := func() { once.Do(func() { _ = f.Close() }) }
	t.Cleanup(free)
	return free
}

// A bootstrap waits for the lock of the updates before it writes the
// users, the units or listener.toml, and gives up with a fix when the
// lock stays taken.
func TestBootstrapWaitsForTheUpdateLockAndGivesUp(t *testing.T) {
	f := newSetupFx(t)
	f.o.Setup.LockWait = 300 * time.Millisecond
	holdUpdateLock(t, f.o.Setup)
	err := Run(context.Background(), f.o)
	if err == nil || !strings.Contains(err.Error(), "pullgate update or another bootstrap held") || !strings.Contains(err.Error(), "Fix:") {
		t.Fatalf("bootstrap: %v", err)
	}
	if len(f.added) != 0 || len(f.calls) != 0 {
		t.Fatalf("users or systemctl while the lock was taken: %v %v", f.added, f.calls)
	}
	if left, _ := os.ReadDir(f.o.Setup.UnitDir); len(left) != 0 {
		t.Fatalf("units written while the lock was taken: %v", left)
	}
	if !strings.Contains(f.out.String(), "Waiting for "+filepath.Join(f.o.Setup.UpdateLockDir(), "lock")) {
		t.Fatalf("output:\n%s", f.out.String())
	}
	f.nothingWritten()
}

// An --add that starts while pullgate update holds the lock writes
// listener.toml and enables its units only after the lock is free.
func TestAddWaitsForTheUpdateLock(t *testing.T) {
	f := newRecipeFx(t, recipeFiles(), "--add")
	f.o.TokenStdin, f.o.APIURL = false, DefaultAPI
	f.paired()
	free := holdUpdateLock(t, f.o.Setup)
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), f.o) }()
	lp := filepath.Join(f.etc, "listener.toml")
	before, _ := os.ReadFile(lp)
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(f.out.String(), "Waiting for") {
		select {
		case err := <-done:
			t.Fatalf("bootstrap ended while the lock was taken: %v\n%s", err, f.out.String())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("bootstrap did not wait for the lock:\n%s", f.out.String())
		}
	}
	time.Sleep(300 * time.Millisecond)
	if after, _ := os.ReadFile(lp); string(after) != string(before) {
		t.Fatal("listener.toml changed while the lock was taken")
	}
	f.mu.Lock()
	enabled := f.enabled()
	f.mu.Unlock()
	if enabled {
		t.Fatal("units were enabled while the lock was taken")
	}
	free()
	if err := wait(t, done); err != nil {
		t.Fatalf("bootstrap --add: %v\n%s", err, f.out.String())
	}
	l, err := config.LoadListenerForUpdate(lp, uint32(os.Geteuid()))
	if err != nil || !slices.Equal(l.Instances, []string{"other", "config-repo"}) {
		t.Fatalf("listener.toml: %+v %v", l, err)
	}
}

// An --add restarts the other channels that run: a channel sees only the
// instances that listener.toml had when it started.
func TestAddRestartsEveryChannel(t *testing.T) {
	f := newRecipeFx(t, recipeFiles(), "--add")
	f.o.TokenStdin, f.o.APIURL = false, DefaultAPI
	f.paired()
	lp := filepath.Join(f.etc, "listener.toml")
	if err := os.WriteFile(lp, []byte(`instances = ["other"]
[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
[channel.settings]
chat_id = 123456789
[[channel]]
name = "backup"
plugin = "code6x.pullgate/channel-telegram"
secret_file = "/etc/pullgate/channel-backup.secret"
[channel.settings]
chat_id = 123456789
[[approver]]
name = "owner"
channel = "telegram"
id = "123456789"
update = true
[[approver]]
name = "owner"
channel = "backup"
id = "123456789"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), f.o); err != nil {
		t.Fatalf("bootstrap --add: %v\n%s", err, f.out.String())
	}
	if !slices.ContainsFunc(f.calls, func(c []string) bool {
		return slices.Equal(c, []string{"try-restart", "pullgate-channel@backup.service"})
	}) {
		t.Fatalf("the other channel was not restarted: %v", f.calls)
	}
}

// Two --add at the same time: both instances are in listener.toml.
func TestTwoAddsAtTheSameTimeKeepBothInstances(t *testing.T) {
	a := newRecipeFx(t, recipeFiles(), "--add")
	a.o.TokenStdin, a.o.APIURL = false, DefaultAPI
	a.paired()
	b, err := Parse([]string{"--add", "--recipe", a.url, "--gh", a.rel.GH, "--instance", "second", "--repo", a.r.Bare, "--recipe-instance", "example"})
	if err != nil {
		t.Fatal(err)
	}
	b.EtcDir, b.ListenerGroup, b.Out, b.Setup, b.Host = a.o.EtcDir, a.o.ListenerGroup, a.o.Out, a.o.Setup, a.o.Host
	b.PairTTL, b.PollSeconds, b.RemoteWait, b.RemoteEvery = a.o.PairTTL, a.o.PollSeconds, a.o.RemoteWait, a.o.RemoteEvery
	b.Fetcher.Dir, b.Fetcher.UID, b.Fetcher.Look = a.o.Fetcher.Dir, a.o.Fetcher.UID, a.o.Fetcher.Look
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, o := range []*Options{a.o, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = Run(context.Background(), o)
		}()
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("bootstraps: %v, %v\n%s", errs[0], errs[1], a.out.String())
	}
	l, err := config.LoadListenerForUpdate(filepath.Join(a.etc, "listener.toml"), uint32(os.Geteuid()))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(l.Instances, "config-repo") || !slices.Contains(l.Instances, "second") || !slices.Contains(l.Instances, "other") {
		t.Fatalf("listener.toml lost an instance: %v", l.Instances)
	}
}

// Bootstrap writes no unit that differs when the program that runs is
// not the pullgate that the units start.
func TestUnitsOnlyFromTheInstalledBinary(t *testing.T) {
	dir := t.TempDir()
	installed, other := filepath.Join(dir, "pullgate"), filepath.Join(dir, "pullgate-other")
	for _, p := range []string{installed, other} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stat := func(p string) os.FileInfo {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return fi
	}
	t.Run("another binary", func(t *testing.T) {
		f := newSetupFx(t)
		f.o.Setup.Binary, f.o.Setup.Self = installed, stat(other)
		err := Run(context.Background(), f.o)
		if err == nil || !strings.Contains(err.Error(), "Nothing was written") || !strings.Contains(err.Error(), "Fix: install this version as "+installed) {
			t.Fatalf("bootstrap: %v", err)
		}
		if left, _ := os.ReadDir(f.o.Setup.UnitDir); len(left) != 0 {
			t.Fatalf("units written: %v", left)
		}
		// Checks first: no user, no folder.
		if len(f.added) != 0 || len(f.calls) != 0 {
			t.Fatalf("users or systemctl: %v %v", f.added, f.calls)
		}
		if _, err := os.Lstat(f.o.Setup.StateDir); err == nil {
			t.Fatal("the state folder was made")
		}
		f.nothingWritten()
	})
	t.Run("no installed binary", func(t *testing.T) {
		f := newSetupFx(t)
		f.o.Setup.Binary, f.o.Setup.Self = filepath.Join(dir, "missing"), stat(other)
		if err := Run(context.Background(), f.o); err == nil || !strings.Contains(err.Error(), "Nothing was written") {
			t.Fatalf("bootstrap: %v", err)
		}
	})
	t.Run("the installed binary", func(t *testing.T) {
		f := newSetupFx(t)
		f.o.Setup.Binary, f.o.Setup.Self = installed, stat(installed)
		if err := f.pair(); err != nil {
			t.Fatalf("bootstrap: %v\n%s", err, f.out.String())
		}
	})
	// An update renamed a new binary over the path while this one runs:
	// the path is the same, the file is not.
	t.Run("replaced while it runs", func(t *testing.T) {
		f := newSetupFx(t)
		old := stat(installed)
		next := filepath.Join(dir, ".next")
		if err := os.WriteFile(next, []byte("#!/bin/sh\n# new\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, installed); err != nil {
			t.Fatal(err)
		}
		f.o.Setup.Binary, f.o.Setup.Self = installed, old
		if err := Run(context.Background(), f.o); err == nil || !strings.Contains(err.Error(), "Nothing was written") {
			t.Fatalf("bootstrap: %v", err)
		}
	})
	t.Run("not known", func(t *testing.T) {
		f := newSetupFx(t)
		f.o.Setup.Binary, f.o.Setup.Self = installed, nil
		if err := Run(context.Background(), f.o); err == nil || !strings.Contains(err.Error(), "Nothing was written") {
			t.Fatalf("bootstrap: %v", err)
		}
	})
	t.Run("the same units", func(t *testing.T) {
		f := newSetupFx(t)
		for n, body := range f.o.Setup.Units {
			if err := os.WriteFile(filepath.Join(f.o.Setup.UnitDir, n), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		f.o.Setup.Binary, f.o.Setup.Self = installed, stat(other)
		if err := f.pair(); err != nil {
			t.Fatalf("bootstrap with units that are the same: %v\n%s", err, f.out.String())
		}
	})
}

// With --add, doctor checks only the new instances and the listener;
// without it, every instance of listener.toml.
func TestDoctorChecksOnlyTheAddedInstances(t *testing.T) {
	var got [][]string
	a := newRecipeFx(t, recipeFiles(), "--add")
	a.o.TokenStdin, a.o.APIURL = false, DefaultAPI
	a.paired()
	a.o.Setup.Doctor = func(_ context.Context, _ bool, names []string) int {
		got = append(got, names)
		return 0
	}
	if err := Run(context.Background(), a.o); err != nil {
		t.Fatalf("bootstrap --add: %v\n%s", err, a.out.String())
	}
	if len(got) != 2 || !slices.Equal(got[0], []string{"config-repo"}) || !slices.Equal(got[1], []string{"config-repo"}) {
		t.Fatalf("doctor names with --add: %v", got)
	}
	got = nil
	f := newSetupFx(t)
	f.o.Setup.Doctor = a.o.Setup.Doctor
	if err := f.pair(); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if len(got) != 2 || got[0] != nil || got[1] != nil {
		t.Fatalf("doctor names without --add: %v", got)
	}
}

// A lock folder that is not root's own folder is refused before anything
// is written, and a cancel stops the wait.
func TestUpdateLockFolderDeny(t *testing.T) {
	for name, make := range map[string]func(t *testing.T, d string){
		"a symlink": func(t *testing.T, d string) {
			if err := os.Symlink(t.TempDir(), d); err != nil {
				t.Fatal(err)
			}
		},
		"a file": func(t *testing.T, d string) {
			if err := os.WriteFile(d, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"writable by others": func(t *testing.T, d string) {
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(d, 0o777); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSetupFx(t)
			if err := os.MkdirAll(f.o.Setup.StateDir, 0o711); err != nil {
				t.Fatal(err)
			}
			make(t, f.o.Setup.UpdateLockDir())
			err := Run(context.Background(), f.o)
			if err == nil || !strings.Contains(err.Error(), "Fix:") {
				t.Fatalf("bootstrap: %v", err)
			}
			if len(f.added) != 0 || len(f.calls) != 0 {
				t.Fatalf("users or systemctl: %v %v", f.added, f.calls)
			}
			f.nothingWritten()
		})
	}
	t.Run("cancel", func(t *testing.T) {
		f := newSetupFx(t)
		holdUpdateLock(t, f.o.Setup)
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(300*time.Millisecond, cancel)
		if err := Run(ctx, f.o); !errors.Is(err, context.Canceled) {
			t.Fatalf("bootstrap: %v", err)
		}
		f.nothingWritten()
	})
}

// The binary is checked again under the lock: an update that ran while
// bootstrap waited replaced the units.
func TestUnitsCheckedAgainUnderTheLock(t *testing.T) {
	dir := t.TempDir()
	installed := filepath.Join(dir, "pullgate")
	if err := os.WriteFile(installed, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(installed)
	if err != nil {
		t.Fatal(err)
	}
	f := newSetupFx(t)
	for n, body := range f.o.Setup.Units {
		if err := os.WriteFile(filepath.Join(f.o.Setup.UnitDir, n), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.o.Setup.Binary, f.o.Setup.Self = installed, fi
	if err := f.o.check(); err != nil {
		t.Fatalf("check: %v", err)
	}
	// Now the update: a new binary and its units.
	next := filepath.Join(dir, ".next")
	if err := os.WriteFile(next, []byte("#!/bin/sh\n# new\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, installed); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(f.o.Setup.UnitDir, "pullgate-run@.timer")
	if err := os.WriteFile(p, []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.o.units(context.Background()); err == nil || !strings.Contains(err.Error(), "an update ran") {
		t.Fatalf("units: %v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != "new\n" {
		t.Fatalf("the unit of the update was replaced: %q", b)
	}
}

// An update that replaced the binary while bootstrap waited for the
// pairing: the last step (listener.toml and the enable) stops.
func TestNoEnableAfterAnUpdateReplacedTheBinary(t *testing.T) {
	dir := t.TempDir()
	installed := filepath.Join(dir, "pullgate")
	if err := os.WriteFile(installed, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(installed)
	if err != nil {
		t.Fatal(err)
	}
	a := newRecipeFx(t, recipeFiles(), "--add")
	a.o.TokenStdin, a.o.APIURL = false, DefaultAPI
	a.paired()
	a.o.Setup.Binary, a.o.Setup.Self = installed, fi
	lp := filepath.Join(a.etc, "listener.toml")
	before, _ := os.ReadFile(lp)
	// git ls-remote runs between the locks: the update comes then.
	next := filepath.Join(dir, ".next")
	if err := os.WriteFile(next, []byte("#!/bin/sh\n# new\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a.o.Probe = func(context.Context, string, string, string, string) error {
		return os.Rename(next, installed)
	}
	err = Run(context.Background(), a.o)
	if err == nil || !strings.Contains(err.Error(), "an update replaced") || !strings.Contains(err.Error(), "Fix:") {
		t.Fatalf("bootstrap: %v\n%s", err, a.out.String())
	}
	if after, _ := os.ReadFile(lp); string(after) != string(before) {
		t.Fatal("listener.toml changed")
	}
	if a.enabled() {
		t.Fatal("units were enabled")
	}
}

// TestAllowedIsAskedUnderTheLock: pullgate add looks again who may approve
// while bootstrap holds the lock of the updates, so no config apply is in
// the middle; with an error, no user, unit, config or setup came.
func TestAllowedIsAskedUnderTheLock(t *testing.T) {
	no := errors.New("the approver may not add any more")
	for _, replace := range []bool{false, true} {
		var f *recipeFx
		var rep *replaceFx
		if replace {
			rep = newReplaceFx(t, recipeFiles())
			f = rep.recipeFx
		} else {
			f = newRecipeFx(t, recipeFiles(), "--add")
			f.o.TokenStdin, f.o.APIURL, f.o.Stdin = false, DefaultAPI, strings.NewReader("")
			f.paired()
		}
		answer, asked := no, 0
		f.o.Allowed = func() error {
			asked++
			if l, err := (state.Dir{Path: f.o.Setup.UpdateLockDir()}).Lock(false); !errors.Is(err, state.ErrBusy) {
				_ = l.Close()
				t.Errorf("replace %v: asked without the lock: %v", replace, err)
			}
			return answer
		}
		if err := Run(context.Background(), f.o); !errors.Is(err, no) || asked != 1 {
			t.Fatalf("replace %v: %v, asked %d times", replace, err, asked)
		}
		left, _ := os.ReadDir(f.o.Setup.UnitDir)
		if _, err := os.Lstat(filepath.Join(f.o.Fetcher.Dir, "..", "setup.out")); err == nil || len(left) != 0 || len(f.added) != 0 || len(f.calls) != 0 {
			t.Fatalf("replace %v: the setup ran (%v), units %v, users %v or systemctl %v", replace, err == nil, left, f.added, f.calls)
		}
		if replace {
			rep.same(rep.old)
		} else if _, err := os.Lstat(f.o.instanceConfig("config-repo")); err == nil {
			t.Fatal("the config was written")
		}
		answer = nil
		if err := Run(context.Background(), f.o); err != nil || asked != 2 {
			t.Fatalf("replace %v: %v, asked %d times\n%s", replace, err, asked, f.out.String())
		}
	}
}

// An update replaces the program while the setup of the recipe runs: the old
// bootstrap writes no config and no record any more. The setup was the last
// step of it.
func TestNoConfigAfterAnUpdateReplacedTheBinary(t *testing.T) {
	dir := t.TempDir()
	installed, next := filepath.Join(dir, "pullgate"), filepath.Join(dir, ".next")
	for _, p := range []string{installed, next} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fi, err := os.Stat(installed)
	if err != nil {
		t.Fatal(err)
	}
	files := recipeFiles()
	files["setup.sh"] = "#!/bin/sh\nmv '" + next + "' '" + installed + "'\n"
	f := newRecipeFx(t, files, "--add")
	f.o.TokenStdin, f.o.APIURL = false, DefaultAPI
	f.paired()
	f.o.Setup.Binary, f.o.Setup.Self = installed, fi
	lp := filepath.Join(f.etc, "listener.toml")
	before, _ := os.ReadFile(lp)
	err = Run(context.Background(), f.o)
	if err == nil || !strings.Contains(err.Error(), "an update replaced") || !strings.Contains(err.Error(), "Fix: ") {
		t.Errorf("bootstrap: %v\n%s", err, f.out.String())
	}
	for _, p := range []string{f.o.instanceConfig("config-repo"), recipe.RecordPath(f.etc, "config-repo")} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("the old program wrote %s", p)
		}
	}
	if after, _ := os.ReadFile(lp); string(after) != string(before) || f.enabled() {
		t.Error("listener.toml changed, or the units are enabled")
	}
}

// The same with a replace: the old config stays, and nothing has to go back.
func TestNoReplaceAfterAnUpdateReplacedTheBinary(t *testing.T) {
	dir := t.TempDir()
	installed, next := filepath.Join(dir, "pullgate"), filepath.Join(dir, ".next")
	for _, p := range []string{installed, next} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fi, err := os.Stat(installed)
	if err != nil {
		t.Fatal(err)
	}
	files := recipeFiles()
	files["setup.sh"] = "#!/bin/sh\nmv '" + next + "' '" + installed + "'\n"
	f := newReplaceFx(t, files)
	f.o.Setup.Binary, f.o.Setup.Self = installed, fi
	err = Run(context.Background(), f.o)
	if err == nil || !strings.Contains(err.Error(), "an update replaced") || strings.Contains(f.out.String(), "is back") {
		t.Errorf("bootstrap: %v\n%s", err, f.out.String())
	}
	f.same(f.old)
}
