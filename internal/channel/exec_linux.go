package channel

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/spool"
)

// Exec is "pullgate channel-exec [NAME]" (DESIGN.md section 30): it
// runs the channel NAME of listener.toml (the one channel when NAME is
// empty). As root it checks the catalog entry, the plugin file and its
// pin on a file it holds open, the channel's user, and describe. Then it
// makes its own mount namespace that hides root's config, root's state
// and the spool but for the channel's own folders, drops to the
// channel's user with no other groups, and runs "PATH ARGS… serve" from
// the open file, with the data of serve on stdin.
type Exec struct {
	ConfigDir, StateDir, SpoolDir string
	Name                          string
	Version                       string // the version of this pullgate (a plugin pinned with sha256 = "pullgate")
	Log                           *slog.Logger
	// UID owns the config files: root. Tests set the test user; then
	// every user is the test user (plugin.Rules.SameUserOK).
	UID uint32
	// others are the state folders of the other channels, hidden too.
	others []string
}

// Prepared is a channel that passed every check and is ready to run.
type Prepared struct {
	Entry   *plugin.Entry
	File    *os.File // the checked plugin file, held open
	Cred    plugin.Cred
	Request []byte   // the request of serve, for stdin
	Env     []string // the environment of the channel
	Argv    []string
	// Spool are the channel's own folders of the spool (Base/NAME);
	// Keep are other paths that stay visible under a hidden folder (the
	// state folder, the secret file); Writable are the paths that the
	// channel may write (its spool folders and its state folder).
	Spool    []string
	Keep     []string
	Writable []string
}

// Prepare makes every check of channel-exec that needs no namespace. It
// runs as root.
func (e *Exec) Prepare(ctx context.Context) (*Prepared, error) {
	lc, err := config.LoadListenerForUpdate(filepath.Join(e.ConfigDir, "listener.toml"), e.UID)
	if err != nil {
		return nil, err
	}
	name := e.Name
	if name == "" {
		name = lc.Channels[0].Name
	}
	i := slices.IndexFunc(lc.Channels, func(c config.Channel) bool { return c.Name == name })
	if i < 0 {
		return nil, fmt.Errorf("%s: there is no [[channel]] named %q. Fix: use the name of a [[channel]] of that file", lc.Path, name)
	}
	if i == 0 && e.Name != "" {
		return nil, fmt.Errorf("%s: %s is the first [[channel]]; it runs in pullgate-listen.service, not in pullgate-channel@%s.service. Fix: systemctl disable --now pullgate-channel@%s.service", lc.Path, name, name, name)
	}
	ch := lc.Channels[i]
	cat, err := plugin.Load(filepath.Join(e.ConfigDir, plugin.File), e.UID, plugin.Builtins)
	if err != nil {
		return nil, err
	}
	UseRunningBinary(cat)
	ent := cat.Find(ch.Plugin)
	chUser := lc.ChannelUser(i)
	if ent != nil && i > 0 {
		// Every channel but the first runs as the user of its
		// [[channel]], also when two channels use one plugin (DESIGN.md
		// section 30, "More than one channel").
		ent.User, ent.Users = chUser, nil
	}
	switch {
	case ent == nil:
		return nil, fmt.Errorf("the channel %s names the plugin %s, which is not in the catalog %s. Fix: add a [[plugin]] with this id and type = %q", name, ch.Plugin, cat.Path, Type)
	case ent.Type != Type:
		return nil, fmt.Errorf("the channel %s names the plugin %s, which is of the type %q, not %q. Fix: name a channel plugin in listener.toml", name, ch.Plugin, ent.Type, Type)
	}
	others, err := plugin.HostUsers(e.ConfigDir, e.UID)
	if err != nil {
		return nil, fmt.Errorf("the channel does not run: %w", err)
	}
	checks, err := plugin.HostCheckUsers(e.ConfigDir, e.UID)
	if err != nil {
		return nil, fmt.Errorf("the channel does not run: %w", err)
	}
	if e.UID == 0 {
		// The owner of a channel's files is how root tells the channels
		// apart: no two may share a uid or a group.
		if err := plugin.DistinctChannels(lc, checks, nil); err != nil {
			return nil, err
		}
	}
	for j := range lc.Channels {
		if j != i {
			e.others = append(e.others, filepath.Dir(lc.ChannelStateFile(j)))
		}
	}
	rules := plugin.Rules{ListenerUser: chUser, Others: others, CheckUsers: checks, Channel: ch.Plugin, SameUserOK: e.UID != 0}
	c := &plugin.Caller{Catalog: cat, UID: e.UID, Rules: rules, Version: e.Version}
	cred, err := ent.UserFor(OpServe, rules)
	if err != nil {
		return nil, err
	}
	describe := c.DescribeCheck
	if e.UID == 0 {
		// As root: describe runs as the channel's user in a namespace
		// that hides root's files, as serve does (DescribeHidden).
		describe = func(ctx context.Context, id string) (*plugin.Description, error) {
			return DescribeHidden(ctx, c, id, e.Hidden())
		}
	}
	desc, err := describe(ctx, ch.Plugin)
	if err != nil {
		return nil, err
	}
	if err := CheckCan(desc); err != nil {
		return nil, err
	}
	if !CanApprove(desc) {
		return nil, fmt.Errorf("plugin %s: describe says it cannot show a question and bring back a decision (can %v), so nobody could approve through the channel %s. Fix: name a channel plugin that can approve", ch.Plugin, desc.Can, name)
	}
	in, err := ServeInFor(lc, name)
	if err != nil {
		return nil, err
	}
	req, err := Request(OpServe, in)
	if err != nil {
		return nil, err
	}
	if len(req) > MaxServeIn {
		return nil, fmt.Errorf("%s: the data of the channel %s is %d bytes, at most %d. Fix: make its settings smaller", lc.Path, name, len(req), MaxServeIn)
	}
	if filepath.Clean(lc.SpoolDir) != filepath.Clean(e.SpoolDir) {
		return nil, fmt.Errorf("%s: spool_dir is %s, but root uses %s, so the channel would see no question. Fix: remove spool_dir from %s", lc.Path, lc.SpoolDir, e.SpoolDir, lc.Path)
	}
	if err := e.checkKept(in.StateFile, false); err != nil {
		return nil, fmt.Errorf("%s: state_file: %w", lc.Path, err)
	}
	if in.SecretFile != "" {
		if err := e.checkKept(in.SecretFile, true); err != nil {
			return nil, fmt.Errorf("%s: the secret_file of the channel %s: %w", lc.Path, name, err)
		}
	}
	p := &Prepared{Cred: cred, Request: req}
	base := config.ChannelSpool(e.SpoolDir, i)
	names := append(slices.Clone(in.Instances), spool.SelfName, spool.RebootName, spool.AddName) // /reboot and /add (DESIGN.md sections 33 and 34)
	if in.HostCheck {
		names = append(names, spool.HostName) // its notices (DESIGN.md section 32)
	}
	for _, n := range names {
		// Root makes the folders of the channel now, so that they are in
		// its namespace also before the first run of an instance.
		d := spool.Dirs{Base: base, Name: n}
		if err := d.Ensure(e.UID, spool.Owners{ListenerUID: cred.UID, ListenerGID: cred.GID}); err != nil {
			return nil, fmt.Errorf("the spool folder of %s: %w. Fix: run pullgate doctor", n, err)
		}
		p.Spool = append(p.Spool, filepath.Join(base, n))
	}
	stateDir := filepath.Dir(in.StateFile)
	p.Writable = append(slices.Clone(p.Spool), stateDir)
	p.Keep = []string{stateDir}
	if in.SecretFile != "" {
		p.Keep = append(p.Keep, in.SecretFile)
	}
	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"LC_ALL=C.UTF-8",
		"PULLGATE_PLUGIN_ID=" + ch.Plugin,
		"PULLGATE_PLUGIN_OP=" + OpServe,
	}
	if d := os.Getenv("CREDENTIALS_DIRECTORY"); d != "" && filepath.IsAbs(d) && strings.HasPrefix(in.SecretFile, d+"/") {
		// The systemd credential of the unit (LoadCredential=bot-token):
		// the channel reads it; root does not.
		env = append(env, "CREDENTIALS_DIRECTORY="+d)
	}
	p.Env = append(env, ent.Env...)
	_, f, err := c.Open(ch.Plugin)
	if err != nil {
		return nil, err
	}
	p.Entry, p.File = ent, f
	p.Argv = append(append([]string{ent.Path}, ent.Args...), OpServe)
	return p, nil
}

// checkKept checks a path that stays visible to the channel: the state
// file (its folder stays writable) or the secret file (read-only). It is
// a clean absolute path; it is not /, a hidden folder or a parent of one;
// and only the secret file may be inside a hidden folder (for example
// /etc/pullgate/bot-token), as a file that is bound back alone.
func (e *Exec) checkKept(p string, secret bool) error {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return fmt.Errorf("%q is not a clean absolute path. Fix: give the full path", p)
	}
	dir := p
	if !secret {
		dir = filepath.Dir(p)
	}
	for _, h := range e.Hidden() {
		switch {
		case dir == "/" || under(h, dir):
			return fmt.Errorf("%s would show %s, which channel-exec hides from the channel. Fix: use a path outside it, such as /var/lib/pullgate-listener/state.json", p, h)
		case under(dir, h) && !secret:
			return fmt.Errorf("%s is inside %s, which channel-exec hides from the channel. Fix: use a path outside it, such as /var/lib/pullgate-listener/state.json", p, h)
		}
	}
	return nil
}

// DescribeHidden calls describe of the channel id on a thread of its
// own, in a mount namespace that hides the folders hidden (root's
// config, state and spool), with / read-only: so the channel's user never
// runs outside such a namespace, not even for describe (a channel that
// runs could read the files of another process of its user). The thread
// ends with the call. It needs root.
func DescribeHidden(ctx context.Context, c *plugin.Caller, id string, hidden []string) (*plugin.Description, error) {
	type result struct {
		d   *plugin.Description
		err error
	}
	ch := make(chan result, 1)
	go func() {
		// Never unlocked: the runtime ends the thread with this goroutine,
		// so its namespace never runs other code.
		runtime.LockOSThread()
		if err := isolate(hidden, &Prepared{}); err != nil {
			ch <- result{err: fmt.Errorf("plugin %s: the namespace for describe: %w", id, err)}
			return
		}
		// Per thread, and inherited by the process of describe.
		if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
			ch <- result{err: fmt.Errorf("plugin %s: no new privileges for describe: %w", id, err)}
			return
		}
		d, err := c.DescribeCheck(ctx, id)
		ch <- result{d, err}
	}()
	r := <-ch
	return r.d, r.err
}

// UseRunningBinary points the builtin channel entries (pinned with
// sha256 = "pullgate") at the running pullgate binary, wherever it is
// installed (install.sh --bin-dir): their pin is the running binary
// anyway. An entry of the catalog file is left as it is.
func UseRunningBinary(cat *plugin.Catalog) {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	for i := range cat.Plugins {
		if e := &cat.Plugins[i]; e.Builtin && e.Type == Type && e.SHA256 == plugin.SelfSHA {
			e.Path = exe
		}
	}
}

// Hidden are the folders that channel-exec hides from the channel: root's
// config, root's state and the spool.
func (e *Exec) Hidden() []string {
	return append([]string{e.ConfigDir, e.StateDir, e.SpoolDir}, e.others...)
}

// Run makes the checks of Prepare, then isolates and runs the channel.
// It returns only on an error: on success the process becomes the
// channel.
func (e *Exec) Run(ctx context.Context) error {
	if os.Geteuid() != 0 || e.UID != 0 {
		return errors.New("pullgate channel-exec must run as root, to check the channel and to make its namespace. Fix: run it from its unit (ExecStart=!…)")
	}
	p, err := e.Prepare(ctx)
	if err != nil {
		return err
	}
	e.Log.Info("the channel passed its checks", "plugin", p.Entry.ID, "user", p.Cred.Name)
	// The namespace, the drop of rights and the exec are on one thread:
	// a mount namespace made by unshare belongs to the thread that made
	// it, and execve keeps only the thread that calls it. The thread is
	// never unlocked.
	runtime.LockOSThread()
	if err := isolate(e.Hidden(), p); err != nil {
		return fmt.Errorf("the namespace of the channel: %w. The channel does not run", err)
	}
	return execChannel(p)
}

const (
	hideFlags = unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC
)

// under reports whether p is dir or inside it.
func under(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// isolate makes the mount namespace of the channel, on this thread.
func isolate(hidden []string, p *Prepared) error {
	if err := unix.Unshare(unix.CLONE_NEWNS); err != nil {
		return fmt.Errorf("unshare: %w", err)
	}
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make / private: %w", err)
	}
	// Open the paths to keep before they are hidden.
	type kept struct {
		path    string
		fd      int
		dir, rw bool
	}
	var keep []kept
	defer func() {
		for _, k := range keep {
			_ = unix.Close(k.fd)
		}
	}()
	for _, path := range slices.Concat(p.Spool, p.Keep) {
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			if errors.Is(err, fs.ErrNotExist) && !slices.Contains(p.Spool, path) {
				continue // a state folder that systemd has not made, or no secret
			}
			return fmt.Errorf("%s: %w", path, err)
		}
		if st.Mode&unix.S_IFMT == unix.S_IFLNK {
			return fmt.Errorf("%s is a symlink. Fix: give the real path", path)
		}
		fd, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("open %s: %w", path, err)
		}
		// No symlink anywhere on the way: the open file must be at
		// exactly this path, so a kept path can never be another name
		// of a hidden folder.
		if real, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd)); err != nil || real != path {
			_ = unix.Close(fd)
			return fmt.Errorf("%s is reached through a symlink (it is %s). Fix: give the real path in listener.toml", path, real)
		}
		k := kept{path: path, fd: fd, dir: st.Mode&unix.S_IFMT == unix.S_IFDIR, rw: slices.Contains(p.Writable, path)}
		keep = append(keep, k)
		if !k.dir && (k.rw || slices.Contains(p.Spool, path)) {
			return fmt.Errorf("%s is not a folder", path)
		}
		if k.dir && !k.rw {
			return fmt.Errorf("%s is a folder, not a file. Fix: give the path of the secret file", path)
		}
	}
	// Mount points are made with mode 0755 (the unit's UMask is 0077);
	// execChannel sets the umask of the channel back to 0077.
	unix.Umask(0o022)
	var tmpfs []string
	for _, h := range hidden {
		if _, err := os.Lstat(h); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := unix.Mount("tmpfs", h, "tmpfs", hideFlags, "mode=0755,size=1m,nr_inodes=1024"); err != nil {
			return fmt.Errorf("hide %s: %w", h, err)
		}
		tmpfs = append(tmpfs, h)
	}
	// A path to keep under a hidden folder gets an empty mount point in
	// its tmpfs.
	for _, k := range keep {
		if slices.ContainsFunc(tmpfs, func(h string) bool { return under(k.path, h) && k.path != h }) {
			if err := mountPoint(k.path, k.dir); err != nil {
				return err
			}
		}
	}
	// Every mount read-only and without setuid (also /var or /home when
	// they are file systems of their own), before the paths that the
	// channel may write are bound back.
	if err := readOnly(tmpfs); err != nil {
		return err
	}
	for _, k := range keep {
		if err := unix.Mount("/proc/self/fd/"+strconv.Itoa(k.fd), k.path, "", unix.MS_BIND, ""); err != nil {
			return fmt.Errorf("bind %s: %w", k.path, err)
		}
		flags := uintptr(unix.MS_REMOUNT | unix.MS_BIND | hideFlags)
		if !k.rw {
			flags |= unix.MS_RDONLY
		}
		if err := unix.Mount("", k.path, "", flags, ""); err != nil {
			return fmt.Errorf("set the flags of %s: %w", k.path, err)
		}
	}
	// A private /tmp and /var/tmp (inside the unit, PrivateTmp=yes too).
	for _, t := range []string{"/tmp", "/var/tmp"} {
		if _, err := os.Lstat(t); err != nil {
			continue
		}
		if err := unix.Mount("tmpfs", t, "tmpfs", hideFlags, "mode=1777,size=16m"); err != nil {
			return fmt.Errorf("a private %s: %w", t, err)
		}
	}
	return nil
}

// readOnly makes every mount of this namespace read-only and without
// setuid. Without mount_setattr (a kernel before Linux 5.12, or a
// systemd that blocks it) it makes / and the hidden folders read-only,
// one mount each.
func readOnly(tmpfs []string) error {
	err := unix.MountSetattr(-1, "/", unix.AT_RECURSIVE, &unix.MountAttr{Attr_set: unix.MOUNT_ATTR_RDONLY | unix.MOUNT_ATTR_NOSUID})
	if err == nil {
		return nil
	}
	// ENOSYS: a kernel before 5.12. EPERM: a systemd that does not know
	// the call yet blocks it (SystemCallErrorNumber=EPERM); there the
	// unit's ProtectSystem=strict covers the other mounts.
	if !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EPERM) {
		return fmt.Errorf("make the mounts read-only: %w", err)
	}
	for _, h := range tmpfs {
		if err := unix.Mount("", h, "", unix.MS_REMOUNT|unix.MS_RDONLY|hideFlags, ""); err != nil {
			return fmt.Errorf("make %s read-only: %w", h, err)
		}
	}
	if err := unix.Mount("", "/", "", unix.MS_REMOUNT|unix.MS_BIND|unix.MS_RDONLY|unix.MS_NOSUID, ""); err != nil {
		return fmt.Errorf("make / read-only: %w", err)
	}
	return nil
}

// mountPoint makes an empty folder or file at path, with its parents, in
// a tmpfs that channel-exec just mounted.
func mountPoint(path string, dir bool) error {
	if dir {
		if err := os.MkdirAll(path, 0o755); err != nil {
			return fmt.Errorf("a mount point for %s: %w", path, err)
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("a mount point for %s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // a mount point in channel-exec's own tmpfs
	if err != nil {
		return fmt.Errorf("a mount point for %s: %w", path, err)
	}
	return f.Close()
}

// execChannel drops to the channel's user and runs it from its open
// file, with the request on stdin. It returns only on an error.
func execChannel(p *Prepared) error {
	in, err := unix.MemfdCreate("pullgate-channel-request", 0)
	if err != nil {
		return fmt.Errorf("the request of serve: %w", err)
	}
	if _, err := unix.Write(in, p.Request); err != nil {
		return fmt.Errorf("the request of serve: %w", err)
	}
	if _, err := unix.Seek(in, 0, 0); err != nil {
		return fmt.Errorf("the request of serve: %w", err)
	}
	if err := unix.Dup3(in, 0, 0); err != nil {
		return fmt.Errorf("the request of serve on stdin: %w", err)
	}
	_ = unix.Close(in)
	fd := int(p.File.Fd())
	// Keep the plugin file open across exec, so that a script plugin
	// can read its own file through /dev/fd.
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, 0); err != nil {
		return err
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("no new privileges: %w", err)
	}
	for c := 0; c <= 63; c++ {
		if err := unix.Prctl(unix.PR_CAPBSET_DROP, uintptr(c), 0, 0, 0); err != nil {
			if errors.Is(err, unix.EINVAL) {
				break // past the last capability of this kernel
			}
			return fmt.Errorf("drop the capability %d: %w", c, err)
		}
	}
	// The syscall package changes the ids of every thread of the process.
	if err := syscall.Setgroups([]int{}); err != nil {
		return fmt.Errorf("drop the groups: %w", err)
	}
	if err := syscall.Setresgid(p.Cred.GID, p.Cred.GID, p.Cred.GID); err != nil {
		return fmt.Errorf("switch to the group %d: %w", p.Cred.GID, err)
	}
	if err := syscall.Setresuid(p.Cred.UID, p.Cred.UID, p.Cred.UID); err != nil {
		return fmt.Errorf("switch to the user %s: %w", p.Cred.Name, err)
	}
	if os.Getuid() != p.Cred.UID || os.Geteuid() != p.Cred.UID || os.Getgid() != p.Cred.GID || os.Getegid() != p.Cred.GID {
		return errors.New("the switch to the channel's user did not hold")
	}
	if gs, err := os.Getgroups(); err != nil || len(gs) > 1 || (len(gs) == 1 && gs[0] != p.Cred.GID) {
		return errors.New("the channel's process still has other groups")
	}
	if err := os.Chdir("/"); err != nil {
		return err
	}
	unix.Umask(0o077)
	// The kernel lets a process read its own /proc/self/fd, also after
	// it dropped its rights.
	err = syscall.Exec("/proc/self/fd/"+strconv.Itoa(fd), p.Argv, p.Env) //nolint:gosec // the checked plugin file, held open
	// The file must stay open (not closed by its finalizer) up to exec.
	runtime.KeepAlive(p.File)
	return fmt.Errorf("run the channel: %w", err)
}
