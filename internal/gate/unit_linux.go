package gate

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/code6x/pullgate/internal/hostcheck"
)

// The "systemd" sandbox of check and summary (check_sandbox = "systemd",
// DESIGN.md section 11). Root asks systemd for a transient unit for each
// command, with systemd-run. The unit runs under systemd itself, outside
// the run unit, with its own sandbox: no network, only the trees, limits
// on memory and tasks, and none of pullgate's own folders.

// ListenerStateDir is the state folder of the listener
// (StateDirectory=pullgate-listener of pullgate-listen.service).
const ListenerStateDir = "/var/lib/pullgate-listener"

// ChannelStateDir is the state folder of a channel after the first
// (StateDirectory=pullgate-channel-%i of pullgate-channel@.service).
func ChannelStateDir(name string) string { return "/var/lib/pullgate-channel-" + name }

// SystemdRun is the systemd-run program.
var SystemdRun = "/usr/bin/systemd-run"

// MinSystemd is the oldest systemd that has every property of the unit:
// PrivateIPC= came in systemd 248.
const MinSystemd = 248

// ErrSandboxStart is the fixed reason of a failed check whose transient
// unit did not start. The text of systemd-run goes to the journal only.
var ErrSandboxStart = errors.New("the sandbox did not start: systemd could not start the transient unit of check_sandbox = \"systemd\". Fix: see the journal of pullgate-run@NAME.service and run pullgate doctor")

// unsetEnv are the variables that systemd itself gives a service. They are
// taken out. The command line starts with env -i too, so the wrapper and
// the command get the environment of DESIGN.md section 11 and PATH. Only
// the wrapper shell itself may add PWD (and SHLVL and _ for bash).
var unsetEnv = []string{"HOME", "USER", "LOGNAME", "SHELL", "INVOCATION_ID", "SYSTEMD_EXEC_PID", "MEMORY_PRESSURE_WATCH", "MEMORY_PRESSURE_WRITE", "JOURNAL_STREAM", "LANG", "MANAGERPID", "NOTIFY_SOCKET", "MAINPID", "RUNTIME_DIRECTORY", "STATE_DIRECTORY", "CREDENTIALS_DIRECTORY", "TERM"}

// UnitSandbox is the sandbox of the transient unit: the settings that are
// the same for every command. Each setting of pullgate-run@.service that
// applies to a process of check_user is here, the same or stronger; a test
// compares the two.
var UnitSandbox = []string{
	"UMask=0077",
	"NoNewPrivileges=yes",
	"CapabilityBoundingSet=",
	"AmbientCapabilities=",
	"ProtectSystem=strict",
	"ProtectHome=yes",
	"PrivateTmp=yes",
	"PrivateDevices=yes",
	"PrivateIPC=yes",
	"ProtectKernelTunables=yes",
	"ProtectKernelModules=yes",
	"ProtectKernelLogs=yes",
	"ProtectControlGroups=yes",
	"ProtectClock=yes",
	"ProtectHostname=yes",
	"ProtectProc=invisible",
	"ProcSubset=pid",
	"RestrictNamespaces=yes",
	"RestrictRealtime=yes",
	"RestrictSUIDSGID=yes",
	"LockPersonality=yes",
	"MemoryDenyWriteExecute=yes",
	"RemoveIPC=yes",
	"SystemCallArchitectures=native",
	"SystemCallFilter=@system-service",
	"SystemCallFilter=~@resources @mount @swap @reboot @module @raw-io @clock @debug @cpu-emulation @obsolete",
	"SystemCallErrorNumber=EPERM",
	"DevicePolicy=closed",
	"KillMode=control-group",
	"MemorySwapMax=0",
}

// unitName is a new random name of a transient unit.
func (e *Env) unitName(what string) (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "pullgate-" + what + "-" + e.Cfg.Name + "-" + hex.EncodeToString(b) + ".service", nil
}

// unitArgs is the argument list of systemd-run for one command in its
// transient unit. The paths of the trees in c are bound read-only under
// CheckMount, and the environment names those paths.
func (e *Env) unitArgs(unit string, argv []string, c cmdEnv) []string {
	k := &e.Cfg.Commands
	inner := c
	var binds []string
	bind := func(src *string, name string) {
		if *src == "" {
			return
		}
		dst := CheckMount + "/" + name
		binds = append(binds, "BindReadOnlyPaths="+*src+":"+dst)
		*src = dst
	}
	bind(&inner.Tree, "new")
	bind(&inner.OldTree, "old")
	bind(&inner.Changed, "changed")
	bind(&inner.Instances, "instances.json")
	inner.Report, inner.Summary = "", ""

	a := []string{SystemdRun, "--wait", "--pipe", "--quiet", "--collect", "--unit=" + unit, "--service-type=exec"}
	p := func(s string) { a = append(a, "--property="+s) }
	p("User=" + strconv.Itoa(e.Sandbox.UID))
	p("Group=" + strconv.Itoa(e.Sandbox.GID))
	for _, s := range UnitSandbox {
		p(s)
	}
	if k.SandboxNetwork {
		p("RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6")
	} else {
		p("PrivateNetwork=yes")
		p("IPAddressDeny=any")
		p("RestrictAddressFamilies=AF_UNIX")
		// The sockets in /run (systemd-resolved, D-Bus, nscd) could
		// still send a DNS query out. An empty /run hides them; the
		// trees are bound into it.
		p("TemporaryFileSystem=/run:ro")
	}
	p("MemoryMax=" + strconv.FormatInt(k.SandboxMemory, 10))
	p("TasksMax=" + strconv.Itoa(k.SandboxTasks))
	p("RuntimeMaxSec=" + strconv.FormatInt(k.CheckTimeout.Milliseconds(), 10) + "ms")
	// A stop (RuntimeMaxSec=, a kill) is SIGKILL: systemd counts a
	// command that SIGTERM ends as a success.
	p("KillSignal=SIGKILL")
	p("TimeoutStopSec=10")
	for _, d := range e.hiddenDirs() {
		p("InaccessiblePaths=-" + d)
	}
	for _, b := range binds {
		p(b)
	}
	p("WorkingDirectory=" + inner.Tree)
	p("UnsetEnvironment=" + strings.Join(unsetEnv, " "))
	// The command line: env -i with only the environment of section 11
	// and PATH (so the wrapper itself has nothing else either), then the
	// wrapper, then the command.
	a = append(a, "--", "/usr/bin/env", "-i")
	a = append(a, e.environ(inner)...)
	a = append(a, "PATH="+cmdPath, "/bin/sh", "-c", unitWrapper(e.Sandbox.GID, k.SandboxMemory, k.SandboxTasks))
	return append(a, argv...)
}

// The exit statuses of the wrapper when the unit is not as it must be.
// They are systemd's own start errors, so the check fails as a sandbox
// that did not start.
const (
	GroupStatus  = 216 // EXIT_GROUP: a group other than check_user's own
	CgroupStatus = 219 // EXIT_CGROUP: MemoryMax=, MemorySwapMax= or TasksMax= is not set
)

// StartMark is the first line that the wrapper writes, before anything of
// the command. Output without it means that the unit did not start.
const StartMark = "pullgate: the sandbox started\n"

// unitWrapper is the shell text that runs the command in the unit.
//   - First it traps SIGHUP, SIGINT, SIGTERM and SIGPIPE: systemd counts
//     a main process that one of these ends as a clean end (exit 0). So
//     the shell stays the main process (no exec) and exits 1 on them.
//   - It writes StartMark.
//   - It checks the groups that the process really has (systemd adds the
//     groups of the user, also from NSS): only check_user's own group.
//   - It checks that the kernel set the memory, swap and task limits of
//     the unit's cgroup (cgroup v2). A host without these fails.
//   - It runs the command as its child, with its stderr in its stdout, so
//     that the stderr of systemd-run holds only what systemd-run says
//     itself. A signal that ends the command gives 128+N.
//
// It uses no "${", no "$$" and no word that is only "$NAME", which
// systemd would expand.
func unitWrapper(gid int, memory int64, tasks int) string {
	g, fail := strconv.Itoa(gid), strconv.Itoa(GroupStatus)
	return `trap 'exit 1' HUP INT TERM PIPE; printf 'pullgate: the sandbox started\n'; ` +
		`ok=; while read -r k v; do if [ "$k" = Groups: ]; then ok=1; for x in $v; do [ "$x" = ` + g + ` ] || exit ` + fail + `; done; fi; done </proc/self/status; [ -n "$ok" ] || exit ` + fail + `; ` +
		`c="$(cut -d: -f3 /proc/self/cgroup)"; [ "$(cat "/sys/fs/cgroup$c/memory.max" 2>/dev/null)" = ` + strconv.FormatInt(memory, 10) + ` ] && [ "$(cat "/sys/fs/cgroup$c/memory.swap.max" 2>/dev/null)" = 0 ] && [ "$(cat "/sys/fs/cgroup$c/pids.max" 2>/dev/null)" = ` + strconv.Itoa(tasks) + ` ] || exit ` + strconv.Itoa(CgroupStatus) + `; ` +
		`"$0" "$@" 2>&1; exit $?`
}

// HiddenProgram returns the folder that hides the program path from the
// transient unit (also through a symlink), or "".
func (e *Env) HiddenProgram(path string) string {
	hidden := e.hiddenDirs()
	if e.Cfg.Commands.SandboxNetwork {
		hidden = append(hidden, CheckMount)
	} else {
		hidden = append(hidden, "/run")
	}
	paths := []string{path}
	if r, err := filepath.EvalSymlinks(path); err == nil && r != path {
		paths = append(paths, r)
	}
	for _, p := range paths {
		for _, h := range hidden {
			if p == h || strings.HasPrefix(p, h+"/") {
				return h
			}
		}
	}
	return ""
}

// cmdPath is the PATH of every command.
const cmdPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// HiddenDirs are the folders that the transient unit cannot see.
func (e *Env) HiddenDirs() []string { return e.hiddenDirs() }

// hiddenDirs are pullgate's own folders, which the transient unit cannot
// see: the configs, root's state, the spool, and the listener's state.
// The settings of the recipes (/etc/pullgate-recipes) stay readable.
func (e *Env) hiddenDirs() []string {
	d := []string{"/etc/pullgate", "/var/lib/pullgate", "/var/spool/pullgate", ListenerStateDir}
	if e.listener != nil {
		for i, c := range e.listener.Channels {
			if i > 0 {
				// The state folder of each other channel (DESIGN.md
				// section 30), also of one that is refused or left out.
				d = append(d, ChannelStateDir(c.Name))
			}
		}
	}
	if e.Cfg.Path != "" {
		d = append(d, filepath.Dir(e.Cfg.Path))
	}
	d = append(d, filepath.Dir(e.Dir.Path), e.Spool.Base)
	var out []string
	for _, p := range d {
		if p == "" {
			continue
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if p != "/" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// checkUserGroups refuses a check_user with supplementary groups: systemd
// gives a service the groups of its user, and check and summary run with
// no groups but their own (rule 3).
var checkUserGroups = CheckUserGroups

// CheckUserGroups is the check of checkUserGroups, for doctor.
func CheckUserGroups(uid int) error {
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return err
	}
	g, err := u.GroupIds()
	if err != nil {
		return err
	}
	for _, id := range g {
		if id != u.Gid {
			return fmt.Errorf("check_user %s is in other groups than its own (%s). systemd gives these groups to the transient unit. Fix: remove the user from them (gpasswd -d %s GROUP), or use check_sandbox = \"default\"", u.Username, strings.Join(g, ", "), u.Username)
		}
	}
	return nil
}

// runUnit runs check or summary in its own transient unit and returns its
// output, and whether its end was lost (runSandboxed). Exit status 3 stays
// 3 (systemd-run --wait gives the status of the command).
func (e *Env) runUnit(parent context.Context, argv []string, c cmdEnv) (string, bool, error) {
	// The notice gets the fixed reason only; the cause goes to the
	// journal.
	if err := checkUserGroups(e.Sandbox.UID); err != nil {
		e.Log.Warn("sandbox: not started", "err", err)
		return "", false, ErrSandboxStart
	}
	if h := e.HiddenProgram(argv[0]); h != "" {
		e.Log.Warn("sandbox: not started: the program is in a folder that the unit cannot see", "program", argv[0], "folder", h)
		return "", false, ErrSandboxStart
	}
	if err := runnable(argv[0]); err != nil {
		e.Log.Warn("sandbox: not started", "err", err)
		return "", false, ErrSandboxStart
	}
	a := e.unitArgs("", argv, c)
	cmdline := false
	for _, v := range a {
		if v == "--" {
			cmdline = true
		}
		if cmdline && strings.Contains(v, "${") {
			e.Log.Warn("sandbox: not started: an argument holds ${, which systemd would expand")
			return "", false, ErrSandboxStart
		}
		if strings.HasPrefix(v, "--property=") && !safeProperty(v) {
			e.Log.Warn("sandbox: not started: a path has a character that systemd would read in another way", "property", v)
			return "", false, ErrSandboxStart
		}
	}
	unit, err := e.unitName("check")
	if err != nil {
		return "", false, err
	}
	// A unit that a killed pullgate left must not touch this command.
	e.killSandbox()
	ctx, cancel := context.WithTimeout(parent, e.Cfg.Commands.CheckTimeout.Duration+30*time.Second)
	defer cancel()
	a = e.unitArgs(unit, argv, c)
	cmd := exec.CommandContext(ctx, a[0], a[1:]...) //nolint:gosec // fixed program; argv comes from the host config (rule 1)
	cmd.Env = []string{"PATH=" + cmdPath, "LC_ALL=C"}
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		e.stopUnit(unit)
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 5 * time.Second
	out, sys := &capBuf{extra: len(StartMark)}, &capBuf{}
	cmd.Stdout, cmd.Stderr = out, sys
	start := time.Now()
	err = cmd.Run()
	e.killSandbox()
	if err != nil && parent.Err() != nil {
		return "", false, fmt.Errorf("stopped: %w", parent.Err())
	}
	if msg := strings.TrimSpace(sys.b.String()); msg != "" {
		e.Log.Warn("sandbox: systemd-run said", "unit", unit, "text", msg)
	}
	if ctx.Err() != nil || time.Since(start) >= e.Cfg.Commands.CheckTimeout.Duration {
		// RuntimeMaxSec= stopped the unit, or the context systemd-run.
		return strings.TrimPrefix(out.b.String(), StartMark), out.cut, fmt.Errorf("timed out after %s", e.Cfg.Commands.CheckTimeout.Duration)
	}
	text, started := strings.CutPrefix(out.b.String(), StartMark)
	if !started {
		// The wrapper never ran: systemd did not start the unit.
		e.Log.Warn("sandbox: the unit did not start", "unit", unit, "err", err)
		return "", false, ErrSandboxStart
	}
	if err == nil {
		return text, out.cut, nil
	}
	code := exitCode(err)
	switch {
	case code < 0:
		// systemd-run did not run, or it died.
		e.Log.Warn("sandbox: systemd-run failed", "unit", unit, "err", err)
		return "", false, ErrSandboxStart
	case code == 1 && sys.b.Len() > 0:
		// systemd-run itself failed: it could not make the unit.
		return "", false, ErrSandboxStart
	case code >= 200 && code <= 243:
		// systemd's own exit statuses of a failed start (EXIT_USER,
		// EXIT_NAMESPACE, ...): the command did not run.
		e.Log.Warn("sandbox: the unit could not start the command", "unit", unit, "status", code)
		return text, out.cut, ErrSandboxStart
	}
	return text, out.cut, err
}

// safeProperty reports whether a path property (BindReadOnlyPaths=,
// InaccessiblePaths=, WorkingDirectory=) holds only characters that
// systemd reads as they are: no space, quote, backslash, % (a specifier),
// $ or another ":". A path in the config or a flag with such a character
// fails the check (fail closed). Other properties are pullgate's own.
func safeProperty(v string) bool {
	v = strings.TrimPrefix(v, "--property=")
	k, val, _ := strings.Cut(v, "=")
	colons := 0
	switch k {
	case "BindReadOnlyPaths":
		colons = 1
	case "InaccessiblePaths", "WorkingDirectory":
	default:
		return true
	}
	return !strings.ContainsAny(val, " \t\n\r\v\f\"'\\%$") && strings.Count(val, ":") == colons
}

// runnable refuses a program that is not an ELF binary or a script with
// "#!": the shell in the unit would run such a file (an empty or cut
// file, ENOEXEC) as a shell script, where the default sandbox fails.
func runnable(path string) error {
	f, err := os.Open(path) //nolint:gosec // the program of the host config, checked by config.CheckGateFiles
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, 64)
	n, _ := io.ReadFull(f, b)
	if n >= 4 && string(b[:4]) == "\x7fELF" {
		return nil
	}
	if n >= 3 && string(b[:2]) == "#!" && strings.TrimLeft(string(b[2:n]), " \t") != "" && strings.TrimLeft(string(b[2:n]), " \t")[0] == '/' {
		return nil
	}
	return fmt.Errorf("%s is not an ELF program or a script that starts with #!/ and its interpreter. Fix: give it a #! line like #!/bin/sh", path)
}

// stopUnit kills a transient unit that is still running.
func (e *Env) stopUnit(unit string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, hostcheck.Systemctl(), "kill", "--signal=KILL", unit) //nolint:gosec // fixed program, our own unit name
	cmd.Env = []string{"PATH=" + cmdPath}
	cmd.Dir = "/"
	_ = cmd.Run()
}

// SystemdVersion reads the version of the running systemd manager
// (systemctl show --property=Version: "Version=255.4-1ubuntu8"). The
// manager, not the systemd-run program, must know every property of the
// unit. It does not use --value: that came in systemd 230.
func SystemdVersion(ctx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	prog := hostcheck.Systemctl()
	cmd := exec.CommandContext(ctx, prog, "show", "--property=Version") //nolint:gosec // systemctl of the system, fixed arguments
	cmd.Env = []string{"PATH=" + cmdPath, "LC_ALL=C"}
	b, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("%s show --property=Version: %w", prog, err)
	}
	v := strings.TrimPrefix(strings.TrimSpace(string(b)), "Version=")
	i := 0
	for i < len(v) && v[i] >= '0' && v[i] <= '9' {
		i++
	}
	n, err := strconv.Atoi(v[:i])
	if err != nil || i > 6 {
		return 0, fmt.Errorf("%s show --property=Version: no version in its output", prog)
	}
	return n, nil
}
