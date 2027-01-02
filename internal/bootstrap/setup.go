package bootstrap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/doctor"
	"github.com/code6x/pullgate/internal/gate"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// Setup is what steps 1 and 5 of bootstrap need (DESIGN.md section 17):
// the users, the directories and the units, then pullgate doctor and the
// enable. cmd/pullgate fills it; tests give fakes for root and systemd.
type Setup struct {
	StateDir, SpoolDir, UnitDir string
	UID                         uint32 // the owner of the directories: root (the test user in tests)

	Units  map[string]string // the units this binary carries
	Enable []string          // the units to enable; NAME is the instance

	ListenerUser string // the listener user (and its group), "pullgate"
	Useradd      string // the useradd program
	// Systemctl runs systemctl with args.
	Systemctl func(ctx context.Context, args ...string) (string, error)
	// UserExists and AddUser look up and make a user; nil is user.Lookup
	// and Useradd. Tests give fakes.
	UserExists func(name string) bool
	AddUser    func(ctx context.Context, name string) error
	// Doctor runs pullgate doctor and returns the number of problems.
	// names are the instances to check (with the listener): nil is every
	// instance of listener.toml. beforeEnable leaves out the checks that
	// the units are enabled and run.
	Doctor func(ctx context.Context, beforeEnable bool, names []string) int

	// Binary is the installed pullgate that the units start
	// (/usr/local/bin/pullgate), and Self the file that runs now (a stat
	// of /proc/self/exe at the start: the running file, also after an
	// update renamed a new one over its path). When Binary is set and
	// Self is not the same file, bootstrap writes no unit that differs:
	// the units of one version must start that version (DESIGN.md
	// section 17).
	Binary string
	Self   os.FileInfo
	// WasInstalled: Self was Binary at the start of this program.
	// cmd/pullgate sets it before any wait, with NoteStart. When it is not
	// Binary any more, an update ran, and this program writes no config
	// (CheckNoUpdate).
	WasInstalled bool
	// LockWait is the most time bootstrap waits for the lock of the
	// updates, and for the recipe locks; 0 is DefaultLockWait, and
	// DefaultRecipeWait for the recipe lock of recipe update and recipe use.
	LockWait time.Duration
	Command  string // the command that the errors name; "" is pullgate bootstrap
}

// DefaultLockWait is how long bootstrap waits for the lock of the
// updates (_update/lock): pullgate update, or another bootstrap, may hold
// it for some minutes.
const DefaultLockWait = 15 * time.Minute

// UpdateLockDir is the folder of the lock that pullgate update and every
// bootstrap take around their writes to listener.toml, the users and the
// units.
func (s *Setup) UpdateLockDir() string { return filepath.Join(s.StateDir, "_update") }

// withUpdateLock runs fn while it holds _update/lock: the lock of
// pullgate update (DESIGN.md section 15). So two bootstraps, or a
// bootstrap and /update, never write listener.toml, the users or the
// units at the same time. It takes no instance lock: the apply of an
// instance may run bootstrap while it holds its own lock. Without Setup
// (tests of the other steps) there is no lock.
//
// It does not run fn when an update replaced this program while it waited:
// the rules of the old version are not the ones of the host any more.
func (o *Options) withUpdateLock(ctx context.Context, fn func() error) error {
	return o.holdUpdateLock(ctx, func() error {
		if err := o.Setup.CheckNoUpdate(); err != nil {
			return err
		}
		return fn()
	})
}

// lockWait is the most time to wait for a lock: LockWait, or def.
func (o *Options) lockWait(def time.Duration) time.Duration {
	if o.Setup == nil {
		return def
	}
	return cmp.Or(o.Setup.LockWait, def)
}

// holdUpdateLock is withUpdateLock also for a program that an update
// replaced: for a caller that puts back what it wrote before.
func (o *Options) holdUpdateLock(ctx context.Context, fn func() error) error {
	s := o.Setup
	if s == nil {
		return fn()
	}
	d := s.UpdateLockDir()
	if err := rootFolder(d, s.UID); err != nil {
		return err
	}
	wait := o.lockWait(DefaultLockWait)
	until := time.Now().Add(wait)
	said := false
	for {
		f, err := state.Dir{Path: d}.Lock(false)
		if err == nil {
			defer func() { _ = f.Close() }()
			return fn()
		}
		if !errors.Is(err, state.ErrBusy) {
			return fmt.Errorf("the lock %s: %w", filepath.Join(d, "lock"), err)
		}
		if !time.Now().Before(until) {
			return fmt.Errorf("pullgate update or another bootstrap held %s for more than %s. Nothing more was written. Fix: wait until it ends (systemctl status pullgate-update.service; ps aux | grep pullgate), then run %s again", filepath.Join(d, "lock"), wait, cmp.Or(s.Command, "pullgate bootstrap"))
		}
		if !said {
			o.say("Waiting for %s: pullgate update or another bootstrap runs now…", filepath.Join(d, "lock"))
			said = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

var userRE = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// checkUser is the check_user of the instance: of its config when it
// exists, else the one that minimalConfig writes.
func (o *Options) checkUser(name string) (string, error) {
	b, err := os.ReadFile(o.instanceConfig(name))
	if errors.Is(err, fs.ErrNotExist) {
		return "pullgate-check-" + name, nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", o.instanceConfig(name), err)
	}
	var c struct {
		Commands struct {
			CheckUser string `toml:"check_user"`
		} `toml:"commands"`
	}
	if err := toml.Unmarshal(b, &c); err != nil {
		return "", fmt.Errorf("%s: %w. Fix: correct the TOML, or move the file away so bootstrap writes a new one", o.instanceConfig(name), config.TOMLError(err))
	}
	if c.Commands.CheckUser == "" {
		return "pullgate-check", nil // the default of the config
	}
	return c.Commands.CheckUser, nil
}

// userNames are the listener user and the check user of each instance.
// It refuses a check user that is the listener user or, with --add, the
// user of a channel of the host, or a name that is not a user name:
// bootstrap checks this before it writes anything. Every way to add an
// instance (--add, a manager, /add) comes through here.
func (o *Options) userNames() ([]string, error) {
	s := o.Setup
	// Without --add, listener.toml is written anew, with the first channel
	// only: its user is the listener user.
	host := &config.Listener{}
	if o.Add {
		var err error
		if host, err = o.loadPaired(); err != nil {
			return nil, err
		}
	}
	names := []string{s.ListenerUser}
	insts := o.Instances
	if o.folder != nil {
		// The folder says the users, and its checks refused a check user
		// that is the user of a channel or a plugin.
		names, insts = append(names, o.folderUsers()...), nil
	}
	for _, in := range insts {
		u, err := o.checkUser(in.Name)
		if err != nil {
			return nil, err
		}
		if u == s.ListenerUser {
			return nil, fmt.Errorf("--instance %s: check_user is the listener user %s; a check that is taken over could write approvals (THREAT-MODEL.md T2). Fix: set [commands] check_user in %s to its own user", in.Name, u, o.instanceConfig(in.Name))
		}
		if ch, ok := host.ChannelOfUser(u); ok {
			fix := "give the instance another name"
			if _, err := os.Lstat(o.instanceConfig(in.Name)); err == nil {
				fix = "set [commands] check_user in " + o.instanceConfig(in.Name) + " to its own user"
			}
			return nil, fmt.Errorf("the instance %s cannot be added: its check user %s is the user of the channel %s; a check that is taken over could write approvals (THREAT-MODEL.md T2). Fix: %s", in.Name, u, ch, fix)
		}
		if !slices.Contains(names, u) {
			names = append(names, u)
		}
	}
	for _, n := range names {
		if !userRE.MatchString(n) {
			return nil, fmt.Errorf("%q is not a user name. Fix: use [a-z_][a-z0-9_-]{0,31}", n)
		}
	}
	return names, nil
}

// unitsDiffer are the units of this version that differ from those in
// the unit directory.
func (s *Setup) unitsDiffer() []string {
	var differ []string
	for _, n := range slices.Sorted(maps.Keys(s.Units)) {
		if b, err := os.ReadFile(filepath.Join(s.UnitDir, n)); err == nil && string(b) == s.Units[n] { //nolint:gosec // a unit file of pullgate
			continue
		}
		differ = append(differ, n)
	}
	return differ
}

// checkBinary refuses to write units that differ when the program that
// runs is not the installed one.
func (s *Setup) checkBinary(differ []string) error {
	if len(differ) > 0 && s.Binary != "" && !sameFile(s.Binary, s.Self) {
		return fmt.Errorf("the units of this pullgate differ from those in %s (%s), but the units start %s, which is another program (or a newer one: an update ran). Nothing was written. Fix: install this version as %s (README \"Install\"), then run %s bootstrap", s.UnitDir, strings.Join(differ, ", "), s.Binary, s.Binary, s.Binary)
	}
	return nil
}

// checkSetup is the part of step 1 that bootstrap checks before it
// writes anything: the users and the binary of the units.
func (o *Options) checkSetup() error {
	if o.Setup == nil {
		return nil
	}
	if _, err := o.userNames(); err != nil {
		return err
	}
	return o.Setup.checkBinary(o.Setup.unitsDiffer())
}

// systemdVersion is of gate; tests give a fake.
var systemdVersion = gate.SystemdVersion

// checkHost checks the versions of git and systemd, before bootstrap
// writes anything (code6x/pullgate#233): a git that pullgate refuses, and
// a systemd that cannot start the units, because they have no drop-in for
// it yet. A systemd version that cannot be read stops nothing here: doctor
// says it before the enable, and then no unit is enabled.
func (o *Options) checkHost(ctx context.Context) error {
	if _, err := (&gitx.Git{Home: "/"}).CheckVersion(ctx); err != nil {
		return fmt.Errorf("%w. Nothing was written", err)
	}
	if o.Setup == nil {
		return nil
	}
	v, err := systemdVersion(ctx)
	if err != nil || v >= doctor.MinSystemd {
		return nil
	}
	if need := doctor.NeedDropin(o.Setup.UnitDir, o.Setup.Units); len(need) > 0 {
		return fmt.Errorf("%s. Nothing was written. Run pullgate bootstrap again after that", doctor.OldSystemd(v, need))
	}
	return nil
}

// CheckNoUpdate is an error when this program was the installed pullgate, and
// an update replaced that file while it ran: the old version knows other keys,
// rules and units than the pullgate that reads the config from now on. The
// caller holds the lock of the updates, so no update can come after it.
func (s *Setup) CheckNoUpdate() error {
	if s == nil || s.Binary == "" {
		return nil
	}
	if s.Self == nil {
		return fmt.Errorf("cannot tell if this program is %s: /proc/self/exe cannot be read. Nothing more was written, and no unit was enabled. Fix: mount /proc, then run the command again", s.Binary)
	}
	if !s.WasInstalled || s.Installed() {
		return nil
	}
	again := "run pullgate bootstrap again with the same options: it goes on from what is there"
	if s.Command != "" {
		again = "run " + s.Command + " again"
	}
	return fmt.Errorf("an update replaced %s while this command ran, so this is the old version. Nothing more was written, and no unit was enabled. Fix: %s", s.Binary, again)
}

// NoteStart sets WasInstalled from the start of this process. A look at the
// file Binary is not enough: an update, or its way back, may have replaced it
// between the start and that look (code6x/pullgate#290). Two things still say
// what was started:
//
//   - arg0, the first argument of the process. systemd gives the path of
//     ExecStart=.
//   - exe, the link /proc/self/exe. Its path gets " (deleted)" at the end when
//     another file took the name of the running one. When Binary is a link,
//     or has one in its path, exe is the path behind it, and only arg0 tells it.
func (s *Setup) NoteStart(arg0, exe string) {
	s.WasInstalled = s.Installed() || arg0 == s.Binary || exe == s.Binary+" (deleted)"
}

// NoteInstalled notes that this program is Binary now. It never takes back
// what NoteStart found.
func (s *Setup) NoteInstalled() {
	if s != nil && s.Installed() {
		s.WasInstalled = true
	}
}

// users makes the listener user and the check user of each instance, as
// system users with their own group, no home and no shell, when they do
// not exist yet.
func (o *Options) users(ctx context.Context) error {
	s := o.Setup
	names, err := o.userNames()
	if err != nil {
		return err
	}
	exists, add := s.UserExists, s.AddUser
	if exists == nil {
		exists = func(n string) bool { _, err := user.Lookup(n); return err == nil }
	}
	if add == nil {
		add = s.useradd
	}
	for _, n := range names {
		if exists(n) {
			o.say("User %s: exists.", n)
			continue
		}
		if err := add(ctx, n); err != nil {
			return fmt.Errorf("make the user %s: %w. Fix: make it by hand (useradd --system --user-group %s), then run bootstrap again", n, err, n)
		}
		if !exists(n) {
			return fmt.Errorf("useradd %s ran, but the user is not there. Fix: check /etc/passwd and nsswitch", n)
		}
		o.say("User %s: made.", n)
	}
	return nil
}

// useradd makes a system user with its own group, no home and no shell.
func (s *Setup) useradd(ctx context.Context, n string) error {
	cmd := exec.CommandContext(ctx, s.Useradd, "--system", "--no-create-home", "--user-group", "--shell", "/usr/sbin/nologin", n) //nolint:gosec // a checked user name
	cmd.Env = childEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// dirs makes the base directories with the owner and the mode that doctor
// checks, and reads them back.
func (o *Options) dirs() error {
	for _, w := range doctor.BaseDirs(o.EtcDir, o.Setup.StateDir, o.Setup.SpoolDir, int(o.Setup.UID)) {
		if err := os.Mkdir(w.Path, w.Mode); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("make %s: %w. Fix: make the directories above it", w.Path, err)
		}
		// A directory that another user owns is not taken over: what that
		// user put in it would stay.
		if fi, err := os.Lstat(w.Path); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != w.UID {
				return fmt.Errorf("%s exists and is not owned by uid %d. Fix: check what is in it, then chown root %s, or remove it", w.Path, w.UID, w.Path)
			}
		}
		f, err := os.OpenFile(w.Path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return fmt.Errorf("open %s: %w. Fix: it must be a directory, not a link", w.Path, err)
		}
		err = f.Chown(w.UID, -1)
		if err == nil {
			err = f.Chmod(w.Mode)
		}
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("fix %s: %w", w.Path, err)
		}
		if err := doctor.ReadBack(w); err != nil {
			return err
		}
	}
	o.say("Directories: %s, %s and %s are in place.", o.EtcDir, o.Setup.StateDir, o.Setup.SpoolDir)
	return nil
}

// units writes the units of this version to the unit directory, and runs
// systemctl daemon-reload.
func (o *Options) units(ctx context.Context) error {
	s := o.Setup
	// Again under the lock: an update may have changed the units or the
	// binary since the checks.
	differ := s.unitsDiffer()
	if err := s.checkBinary(differ); err != nil {
		return err
	}
	changed := 0
	for _, n := range differ {
		p := filepath.Join(s.UnitDir, n)
		if err := writeOwned(p, []byte(s.Units[n]), 0o644, -1); err != nil {
			return fmt.Errorf("%w. Fix: check that %s exists and that root can write it", err, s.UnitDir)
		}
		changed++
	}
	o.say("Units: %d of %d written to %s (the others were the same).", changed, len(s.Units), s.UnitDir)
	if _, err := s.Systemctl(ctx, "daemon-reload"); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w. Fix: run it by hand and see its error", err)
	}
	return nil
}

// Installed reports whether the file that runs now is Binary. When it was
// and is not any more, an update replaced it.
func (s *Setup) Installed() bool { return sameFile(s.Binary, s.Self) }

// sameFile reports whether the file at path is self. An error is "no".
func sameFile(path string, self os.FileInfo) bool {
	if self == nil {
		return false
	}
	x, err := os.Stat(path)
	return err == nil && os.SameFile(x, self)
}

// instanceDirs makes the state and the spool of an instance, as a run
// does, so that doctor can check them before the first run.
func (o *Options) instanceDirs(name string) error {
	ow, err := gate.ResolveOwners(o.Setup.ListenerUser)
	if err != nil {
		return err
	}
	if err := (state.Dir{Path: filepath.Join(o.Setup.StateDir, name)}).Ensure(); err != nil {
		return err
	}
	return spool.Dirs{Base: o.Setup.SpoolDir, Name: name}.Ensure(o.Setup.UID, ow)
}

// enable runs doctor, and enables and starts the units only when it finds
// no problem. Then doctor runs again, with the units.
func (o *Options) enable(ctx context.Context) error {
	s := o.Setup
	// With --add, doctor checks only the new instances and the listener:
	// a problem of another instance must not stop the add.
	var names []string
	if o.Add {
		for _, in := range o.Instances {
			names = append(names, in.Name)
		}
		o.say("Checking the setup with pullgate doctor (the listener and %s):", strings.Join(names, ", "))
	} else {
		o.say("Checking the setup with pullgate doctor:")
	}
	if n := s.Doctor(ctx, true, names); n > 0 {
		return fmt.Errorf("pullgate doctor found %d problem(s) (above), so no unit was enabled. Fix them, then run pullgate bootstrap again", n)
	}
	var units []string
	for _, e := range s.Enable {
		if !strings.Contains(e, "NAME") {
			units = append(units, e)
			continue
		}
		for _, in := range o.Instances {
			units = append(units, strings.ReplaceAll(e, "NAME", in.Name))
		}
	}
	more, boot := o.folderUnits()
	units = append(units, more...)
	// The listener is enabled, not started here: the restart below starts
	// it once. A start and then a restart would kill the first listener in
	// its first request, and it would log an error.
	var now, later []string
	for _, u := range units {
		if u == "pullgate-listen.service" {
			later = append(later, u)
		} else {
			now = append(now, u)
		}
	}
	later, units = append(later, boot...), append(units, boot...)
	if len(later) > 0 {
		if _, err := s.Systemctl(ctx, append([]string{"enable"}, later...)...); err != nil {
			return fmt.Errorf("systemctl enable %s: %w. Fix: see journalctl -xe, fix the unit, then run pullgate bootstrap again", strings.Join(later, " "), err)
		}
	}
	if _, err := s.Systemctl(ctx, append([]string{"enable", "--now"}, now...)...); err != nil {
		return fmt.Errorf("systemctl enable --now %s: %w. Fix: see journalctl -xe, fix the unit, then run pullgate bootstrap again", strings.Join(now, " "), err)
	}
	// A listener that ran before has the old listener.toml: restart it.
	if _, err := s.Systemctl(ctx, "restart", "pullgate-listen.service"); err != nil {
		return fmt.Errorf("systemctl restart pullgate-listen.service: %w. Fix: see journalctl -u pullgate-listen.service", err)
	}
	if o.Add || o.folder != nil {
		// So did every other channel that runs: it sees the folders of
		// the instances that it read when it started.
		l, err := config.LoadListenerForUpdate(o.listenerPath(), s.UID)
		if err != nil {
			return fmt.Errorf("the instance is added and its units are enabled, but the other channels were not restarted, so they do not ask for it yet: %w. Fix: correct %s, run pullgate doctor, then restart pullgate-channel@NAME.service of each other channel", err, o.listenerPath())
		}
		for _, ch := range l.Channels[min(1, len(l.Channels)):] {
			unit := "pullgate-channel@" + ch.Name + ".service"
			if _, err := s.Systemctl(ctx, "try-restart", unit); err != nil {
				return fmt.Errorf("systemctl try-restart %s: %w. Until it restarts, the channel %s does not ask for the new instance. Fix: see journalctl -u %s, then restart it", unit, err, ch.Name, unit)
			}
		}
	}
	o.say("Enabled and started: %s.", strings.Join(units, ", "))
	o.say("Checking again, with the units running:")
	if n := s.Doctor(ctx, false, names); n > 0 {
		return fmt.Errorf("the units are enabled, but pullgate doctor found %d problem(s) (above). Fix them, then run pullgate doctor", n)
	}
	return nil
}
