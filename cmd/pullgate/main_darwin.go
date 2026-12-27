// Command pullgate asks the owner to approve an exact git commit.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gate"
	"github.com/code6x/pullgate/internal/macos"
	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/selfupdate"
	"github.com/code6x/pullgate/internal/state"
)

var version = "dev"

// macRoot is the folder of pullgate on macOS (DESIGN.md, "macOS").
const macRoot = "/Library/pullgate"

const usage = `usage: pullgate COMMAND (as root, with sudo)
  version        print the version
  install-binary make the folders in /Library/pullgate, and copy this
                 verified binary there (install-macos.sh runs it)
  setup --instance NAME --repo URL [--branch B] --apply SCRIPT
        [--deploy-key FILE --known-hosts FILE]
                 make the two system users, set up one instance, read the
                 bot token without echo, and pair with your Telegram
  start          make the launchd job of the agent and start it (again): now,
                 and at each boot. Run it after an edit of listener.toml
  stop           stop the agent, also in the middle of an apply, and remove its launchd job; the files in
                 /Library/pullgate stay
  doctor [NAME]  check the setup: one line per check, exit 1 on a problem
  status NAME [--ask-again] [--pause] [--resume]
  verify-release --file FILE --bundle FILE --sha256 HEX --gh PATH
                 check a release archive of pullgate (install-macos.sh)
  check-configs --config-dir DIR --files A,B
                 say if this version refuses one of these configs; an
                 update asks the new version before it installs it
  agent          run the instances and the listener (launchd starts it)
  listen         the Telegram listener, as its own user (the agent starts it)
  update-install end an approved /update (the agent starts it in its own job)`

func main() {
	// pullgate sets the mode of its own files itself. 022 is what the
	// owner's apply command expects (DESIGN.md section 11).
	syscall.Umask(0o022)
	sigs := []os.Signal{syscall.SIGTERM}
	// install-macos.sh ignores Ctrl-C while it swaps the program.
	if !signal.Ignored(syscall.SIGINT) {
		sigs = append(sigs, syscall.SIGINT)
	}
	ctx, stop := signal.NotifyContext(context.Background(), sigs...)
	defer stop()
	if err := runMacOS(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "pullgate:", err)
		os.Exit(1)
	}
}

func runMacOS(ctx context.Context, args []string, out, errOut io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		_, err := fmt.Fprintln(out, usage)
		return err
	}
	cmd, rest := args[0], args[1:]
	log := slog.New(slog.NewTextHandler(errOut, nil))
	switch cmd {
	case "version", "--version", "-version":
		_, err := fmt.Fprintln(out, "pullgate", version)
		return err
	case "listen":
		if len(rest) != 0 {
			return errors.New("unexpected arguments. Fix: let the agent start pullgate listen")
		}
		return listen(ctx, macRoot, os.Stdin, log)
	case "install-binary", "setup", "start", "stop", "doctor", "status", "agent", "verify-release", "update-install", selfupdate.CheckConfigsCommand:
	default:
		return fmt.Errorf("%q is not a command. Fix: run pullgate --help", cmd)
	}
	if os.Geteuid() != 0 {
		return fmt.Errorf("pullgate %s must run as root. Fix: run it with sudo", cmd)
	}
	// /tmp is a symlink on macOS, and other users can write there.
	if err := os.Setenv("TMPDIR", filepath.Join(macRoot, "tmp")); err != nil {
		return err
	}
	switch cmd {
	case "setup":
		return setup(ctx, macRoot, rest, os.Stdin, out)
	case "doctor":
		if len(rest) > 1 {
			return errors.New("unexpected arguments. Fix: run pullgate doctor [NAME]")
		}
		return doctorMacOS(ctx, macRoot, rest, out)
	case "verify-release":
		return verifyRelease(ctx, rest, out)
	case selfupdate.CheckConfigsCommand:
		return selfupdate.CheckConfigs(rest, selfupdate.ConfigReader{Listener: loadListener}, out)
	case "status":
		return status(macRoot, rest, log, out)
	}
	if len(rest) != 0 {
		return fmt.Errorf("unexpected arguments. Fix: run pullgate %s", cmd)
	}
	switch cmd {
	case "install-binary":
		return installBinary(macRoot, log)
	case "update-install":
		return updateInstall(ctx, macRoot, log, errOut)
	case "start":
		lc, err := loadListener(macRoot)
		if err != nil {
			return fmt.Errorf("there is no setup that can start: %w", err)
		}
		if err := checkProgram(macRoot); err != nil {
			return err
		}
		release, err := holdInstances(ctx, macRoot, lc, time.Minute)
		defer release()
		if err != nil {
			return err
		}
		if err := agentJob(macRoot).Start(ctx); err != nil {
			return err
		}
		// The agent runs. A lost terminal must not look like a failed start:
		// install-macos.sh would put the old version back.
		signal.Ignore(syscall.SIGPIPE)
		_, _ = fmt.Fprintln(out, "Started. pullgate also starts at each boot. Its log: "+logFile(macRoot))
		return nil
	case "stop":
		// First: it could start the agent again.
		if err := updateJob(macRoot).Stop(ctx); err != nil {
			return err
		}
		if err := agentJob(macRoot).Stop(ctx); err != nil {
			return err
		}
		// Again: the agent could make it until it ended.
		if err := updateJob(macRoot).Stop(ctx); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, "Stopped, and the launchd job is removed. The files are still in "+macRoot+".")
		return err
	}
	return agent(ctx, macRoot, log, errOut)
}

func binFile(root string) string { return filepath.Join(root, "bin", "pullgate") }
func logFile(root string) string { return filepath.Join(root, "log", "agent.log") }

func agentJob(root string) macos.Job {
	return macos.Job{Label: macos.AgentLabel, Args: []string{binFile(root), "agent"}, Log: logFile(root), Tmp: filepath.Join(root, "tmp"), KeepAlive: true}
}

// folders are the folders of pullgate below its root, with their modes.
// The listener's user must pass through state and spool, as on Linux.
var folders = []struct {
	name string
	mode os.FileMode
}{{".", 0o755}, {"bin", 0o755}, {"state", 0o711}, {"spool", 0o755}, {"log", 0o700}, {"tmp", 0o700}}

// initialize makes the folders. One that is there already must be safe;
// only its mode is set again.
func initialize(root string) error {
	if err := safedir.CheckParents(filepath.Dir(root), 0); err != nil {
		return err
	}
	for _, f := range folders {
		p := filepath.Join(root, f.name)
		if err := os.Mkdir(p, f.mode); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("make %s: %w", p, err)
		}
		if err := safedir.CheckParents(p, 0); err != nil {
			return err
		}
		if err := os.Chmod(p, f.mode); err != nil {
			return err
		}
	}
	return nil
}

// checkProgram: only root can change the installed pullgate and its
// folders.
func checkProgram(root string) error {
	if err := safedir.CheckParents(filepath.Dir(binFile(root)), 0); err != nil {
		return err
	}
	return safedir.CheckFile(binFile(root), 0, false)
}

// holdInstances takes the lock of each instance, so that a new start does
// not cut off an apply that runs. The function that it returns lets them
// go. It waits at most max.
func holdInstances(ctx context.Context, root string, lc *config.Listener, max time.Duration) (func(), error) {
	var locks []*os.File
	release := func() {
		for _, l := range locks {
			_ = l.Close()
		}
	}
	end := time.Now().Add(max)
	// Also an instance that listener.toml no longer names: the agent still
	// runs it, with the list of its start.
	names := slices.Clone(lc.Instances)
	dirs, err := os.ReadDir(filepath.Join(root, "state"))
	if err != nil {
		return release, fmt.Errorf("read the state folder: %w. Fix: run pullgate doctor", err)
	}
	for _, e := range dirs {
		if n := e.Name(); e.IsDir() && config.ValidName(n) && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	for _, name := range names {
		d := state.Dir{Path: filepath.Join(root, "state", name)}
		if err := d.Ensure(); err != nil {
			return release, err
		}
		for {
			l, err := d.Lock(false)
			if err == nil {
				locks = append(locks, l)
				break
			}
			if !errors.Is(err, state.ErrBusy) || time.Now().After(end) || ctx.Err() != nil {
				return release, fmt.Errorf("the instance %s: %w. Fix: wait until its run or apply ends, then try again (sudo pullgate stop ends it at once)", name, err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	return release, nil
}

// installBinary copies this program, which the installer verified, to its
// place. The rename is atomic, and works while the old one runs. An update
// that is not finished ends first (install-macos.sh ended its job): the
// version that the administrator installs stays.
func installBinary(root string, log *slog.Logger) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	b, err := os.ReadFile(exe) //nolint:gosec // the installer verified this program
	if err != nil {
		return err
	}
	if err := initialize(root); err != nil {
		return err
	}
	if err := newUpdater(root, nil, log, io.Discard).Forget(); err != nil {
		return err
	}
	return state.WriteFileAtomic(binFile(root), b, 0o755)
}

// loadListener reads listener.toml. The paths are fixed on macOS: the
// agent makes them and starts the listener with them.
func loadListener(root string) (*config.Listener, error) {
	c, err := config.LoadListener(filepath.Join(root, "listener.toml"), 0)
	if err != nil {
		return nil, err
	}
	for key, v := range map[string][2]string{
		"spool_dir":   {c.SpoolDir, filepath.Join(root, "spool")},
		"state_file":  {c.StateFile, filepath.Join(root, "listener", "state.json")},
		"secret_file": {c.TokenFile, filepath.Join(root, "bot-token")},
	} {
		if v[0] != v[1] {
			return nil, fmt.Errorf("%s: %s: on macOS it is always %s. Fix: remove the key", c.Path, key, v[1])
		}
	}
	for i, name := range c.Instances {
		if slices.Contains(c.Instances[:i], name) {
			return nil, fmt.Errorf("%s: instances: %q is listed twice. Fix: list each instance once", c.Path, name)
		}
	}
	return c, nil
}

// loadGate makes the gate of the instance name, with the approvers of lc.
// Without lc nobody can approve.
func loadGate(root, name string, lc *config.Listener, log *slog.Logger, out io.Writer) (*gate.Env, error) {
	c, err := config.Load(root, name, 0)
	if err != nil {
		return nil, err
	}
	if lc != nil && c.Listener.User != lc.Updates.ListenerUser {
		return nil, fmt.Errorf("%s: [listener] user: %q, but the listener runs as %q (updates.listener_user of listener.toml). Fix: remove the key", c.Path, c.Listener.User, lc.Updates.ListenerUser)
	}
	e, err := gate.New(c, filepath.Join(root, "state"), filepath.Join(root, "spool"), 0, log.With("instance", name), out)
	if err != nil || lc == nil {
		return e, err
	}
	if e.Approval, err = config.ApprovalFor(c, lc); err != nil {
		return nil, err
	}
	return e, e.UseChannels(lc)
}

func status(root string, args []string, log *slog.Logger, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("the instance name is missing. Fix: run pullgate status NAME")
	}
	sf := flag.NewFlagSet("status", flag.ContinueOnError)
	sf.SetOutput(io.Discard)
	var f gate.StatusFlags
	sf.BoolVar(&f.AskAgain, "ask-again", false, "")
	sf.BoolVar(&f.Pause, "pause", false, "")
	sf.BoolVar(&f.Resume, "resume", false, "")
	if err := sf.Parse(args[1:]); err != nil || sf.NArg() != 0 {
		return errors.New("unknown arguments after pullgate status NAME. Fix: run pullgate --help")
	}
	// The pause and the resume work without a good listener.toml.
	lc, err := loadListener(root)
	if err != nil {
		log.Warn("nobody can approve", "err", err)
	}
	e, err := loadGate(root, args[0], lc, log, io.Discard)
	if err != nil {
		return err
	}
	return e.Status(out, f)
}
