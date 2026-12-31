//go:build unix

package gate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

const reportReadFlags = syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK

func (e *Env) runApplyCommand(ctx context.Context, argv []string, c cmdEnv, w io.Writer) error {
	cmd := e.command(ctx, argv, c, false)
	cmd.Stdout, cmd.Stderr = w, w
	err := cmd.Run()
	endApply(cmd)
	return err
}

// lookupUser finds a user. Only a test changes it.
var lookupUser = user.Lookup

// idsOf are the uid and the gid of u, checked: a number that the kernel
// would cut to 32 bits could be root's.
func idsOf(u *user.User) (uid, gid int, err error) {
	if uid, err = config.ParseID(u.Uid); err != nil {
		return 0, 0, fmt.Errorf("uid: %w. %s", err, config.FixID)
	}
	if gid, err = config.ParseID(u.Gid); err != nil {
		return 0, 0, fmt.Errorf("gid: %w. %s", err, config.FixID)
	}
	return uid, gid, nil
}

// ResolveSandbox finds check_user. As root (euid 0), the user must not be
// root, and the commands switch to it. Not as root, pullgate cannot switch
// user, so check_user must be the user that runs pullgate.
func ResolveSandbox(euid int, name string) (Sandbox, error) {
	u, err := lookupUser(name)
	if err != nil {
		return Sandbox{}, fmt.Errorf("check_user %q: %w. Fix: make the user (%s), or set [commands] check_user", name, err, makeUser(name))
	}
	uid, gid, err := idsOf(u)
	if err != nil {
		return Sandbox{}, fmt.Errorf("check_user %q: %w", name, err)
	}
	if uid == 0 || gid == 0 {
		return Sandbox{}, fmt.Errorf("check_user %q is root (uid or gid 0); check and summary must never run as root (rule 3). Fix: set [commands] check_user to an unprivileged user", name)
	}
	if euid == 0 {
		return Sandbox{UID: uid, GID: gid, Switch: true}, nil
	}
	if uid != euid {
		return Sandbox{}, fmt.Errorf("pullgate does not run as root, so it cannot run check as %q. Fix: run it as root, or set check_user to the user that runs it", name)
	}
	return Sandbox{UID: uid, GID: gid}, nil
}

// errRoot is a user that must not be root and is it.
var errRoot = errors.New("is root")

// ResolveOwners finds the listener user, for the spool.
func ResolveOwners(name string) (spool.Owners, error) {
	u, err := lookupUser(name)
	if err != nil {
		return spool.Owners{}, fmt.Errorf("listener user %q: %w. Fix: make the user (%s), or set [listener] user", name, err, makeUser(name))
	}
	uid, gid, err := idsOf(u)
	if err != nil {
		return spool.Owners{}, fmt.Errorf("listener user %q: %w", name, err)
	}
	if uid == 0 && os.Geteuid() == 0 {
		return spool.Owners{}, fmt.Errorf("the listener user %q %w; the listener must run as its own user (rule 4). Fix: set [listener] user", name, errRoot)
	}
	return spool.Owners{ListenerUID: uid, ListenerGID: gid}, nil
}

// New makes an Env. Paths: the state of NAME is stateBase/NAME, the spool
// is spoolBase/NAME.
func New(cfg *config.Instance, stateBase, spoolBase string, uid uint32, log *slog.Logger, cmdOut io.Writer) (*Env, error) {
	sb, err := ResolveSandbox(int(uid), cfg.Commands.CheckUser)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cfg.Path, err)
	}
	owners, err := ResolveOwners(cfg.Listener.User)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cfg.Path, err)
	}
	if uid == 0 && (sb.UID == owners.ListenerUID || sb.GID == owners.ListenerGID) {
		return nil, fmt.Errorf("%s: check_user and the listener user must be different users with different groups: a check that is taken over could write approvals (THREAT-MODEL.md T2). Fix: set [commands] check_user to its own user", cfg.Path)
	}
	if err := cfg.CheckGateFiles(uid); err != nil {
		return nil, err
	}
	dir := state.Dir{Path: filepath.Join(stateBase, cfg.Name)}
	return &Env{
		Cfg: cfg, Dir: dir, Spool: spool.Dirs{Base: spoolBase, Name: cfg.Name},
		UID: uid, Owners: owners, Sandbox: sb, Log: log, CmdOut: cmdOut,
		Git: &gitx.Git{Dir: dir.Repo(), Home: dir.Path, UID: uid, Key: cfg.Repo.DeployKey, KnownHosts: cfg.Repo.KnownHosts, Folder: cfg.Repo.Dir},
	}, nil
}

// command builds the exec.Cmd of argv. With sandbox it runs as check_user
// with no extra groups (rule 3).
func (e *Env) command(ctx context.Context, argv []string, c cmdEnv, sandbox bool) *exec.Cmd {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // argv comes from the host config (rule 1)
	cmd.Env = append(e.environ(c), "PATH="+cmdPath)
	cmd.Dir = c.Tree
	attr := &syscall.SysProcAttr{Setpgid: true}
	if sandbox && e.Sandbox.Switch {
		attr.Credential = &syscall.Credential{Uid: uint32(e.Sandbox.UID), Gid: uint32(e.Sandbox.GID), Groups: []uint32{}} //nolint:gosec // checked ids
	}
	cmd.SysProcAttr = attr
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// sandboxMu keeps one check or summary at a time in this process: each
// ends with killSandbox, which would also end the one of another instance
// with the same check_user. The macOS agent runs every instance in one
// process.
var sandboxMu sync.Mutex

// runSandboxed runs check or summary as check_user and returns its output,
// and whether the output was longer than MaxCmdOutput and lost its end.
// With check_sandbox = "systemd", each runs in its own transient unit.
func (e *Env) runSandboxed(parent context.Context, argv []string, c cmdEnv) (string, bool, error) {
	if e.Cfg.Commands.Systemd() {
		return e.runUnit(parent, argv, c)
	}
	sandboxMu.Lock()
	defer sandboxMu.Unlock()
	ctx, cancel := context.WithTimeout(parent, e.Cfg.Commands.CheckTimeout.Duration)
	defer cancel()
	cmd := e.command(ctx, argv, c, true)
	out := &capBuf{}
	cmd.Stdout = out
	cmd.Stderr = out
	if runtime.GOOS == "darwin" { // a run that was cut off can leave some
		if err := e.endSandbox(); err != nil {
			return "", false, err
		}
	}
	err := cmd.Run()
	if kerr := e.endSandbox(); kerr != nil { // counts more than the exit code
		err = kerr
	}
	if err != nil && parent.Err() != nil {
		return "", false, fmt.Errorf("stopped: %w", parent.Err())
	}
	if ctx.Err() != nil && err != nil {
		err = fmt.Errorf("timed out after %s", e.Cfg.Commands.CheckTimeout.Duration)
	}
	return out.b.String(), out.cut, err
}

// killSandbox stops every process of check_user, so that nothing of a
// check lives on to change a later check or summary.
func (e *Env) killSandbox() {
	if !e.Sandbox.Switch {
		return
	}
	kill, err := exec.LookPath("kill")
	if err != nil {
		e.Log.Warn("no kill program; processes of check_user may live on", "err", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, kill, "-KILL", "-1") //nolint:gosec // fixed program
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(e.Sandbox.UID), Gid: uint32(e.Sandbox.GID), Groups: []uint32{}}} //nolint:gosec // checked ids
	_ = cmd.Run()
}

// takeAuto reads and removes the auto approval: a root-owned regular file.
func (e *Env) takeAuto() (*spool.Approval, error) {
	p := e.Dir.AutoFile()
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // root's own state directory
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		_ = os.Remove(p)
		return nil, fmt.Errorf("read the auto approval: %w", err)
	}
	defer func() { _ = f.Close() }()
	_ = os.Remove(p)
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.Mode().IsRegular() || !ok || st.Uid != e.UID || fi.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("the auto approval is not a private file of root; ignored")
	}
	b, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil {
		return nil, err
	}
	return &spool.Approval{QuestionID: strings.TrimSpace(string(b)), Action: "apply"}, nil
}
