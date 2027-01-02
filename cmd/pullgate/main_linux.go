// Command pullgate pulls a git repo, asks the owner in a chat (like Telegram) to apply one
// exact commit, and applies it as root. See DESIGN.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/code6x/pullgate"
	"github.com/code6x/pullgate/internal/bootstrap"
	"github.com/code6x/pullgate/internal/channel"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/doctor"
	"github.com/code6x/pullgate/internal/enroll"
	"github.com/code6x/pullgate/internal/gate"
	"github.com/code6x/pullgate/internal/hostcheck"
	"github.com/code6x/pullgate/internal/hostconfig"
	"github.com/code6x/pullgate/internal/listener"
	"github.com/code6x/pullgate/internal/manager"
	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/selfupdate"
	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/sink/firstparty"
	"github.com/code6x/pullgate/internal/source"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/telegram"
	"github.com/code6x/pullgate/internal/verify"
	"github.com/code6x/pullgate/internal/verify/verifygh"

	"golang.org/x/sys/unix"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `usage: pullgate [--config-dir DIR] [--state-dir DIR] [--spool-dir DIR] COMMAND
       pullgate --version | -version   print the version (same as: pullgate version)
       pullgate --help
commands:
  run NAME       fetch, check, and ask (the timer runs it, as root)
  apply NAME     act on approvals (the path unit runs it, as root)
  apply NAME --after-boot
                 health after the boot, when an apply ended with a reboot
                 (pullgate-boot@NAME.service runs it at each boot)
  deliver NAME   hand the queued events of NAME to its sinks, outside the
                 instance lock (pullgate-deliver@NAME.service runs it)
  drift NAME     run the drift command on the applied commit and report a
                 new drift once; it changes nothing (the drift timer runs
                 it, as root)
  status NAME [--ask-again] [--pause] [--resume]
                 --ask-again: ask about the last tip again; it also closes
                 an open question for it, so the next run sends a new one
  status --host  the last result of the host check, and its heartbeat
  status --reboot  who may send /reboot, the reboot command, an open
                 question, and the last reboot
  reboot         as root: /reboot, its question and the reboot after a tap,
                 and "Up again" after the boot (pullgate-reboot.service
                 runs it)
  status --add   who may send /add, the open add question, and the
                 requests that were skipped, failed or added
  add            as root: add an instance from a request in
                 /etc/pullgate/add after a tap (pullgate-add.service
                 runs it)
  host-check [--after-apply NAME]   run the host check of [host_check]
                 in listener.toml, and report a change once; it changes
                 nothing (its timer and the apply start it, as root)
  host-check --answer   as root: answer /host with the last result
                 (pullgate-host-status.path starts it)
  channel-wake             as root, from its timer: start the units that
                           take the files of the channels after the first
  channel-exec [NAME]      as root, from its unit: check the approval
                           channel of listener.toml, hide root's files,
                           and run it as its own user
  listen [--config FILE]   the Telegram listener of older units (its own user)
  update [--config FILE]   look for a new release of pullgate, and install
                 one after a tap (pullgate-update.service runs it, as root)
  units          print the units this binary carries, as JSON
  approver add NAME --channel CHANNEL --id ID [--config FILE]
                 as root: enroll a passkey of an [[approver]] for the
                 level "signed"; prints a link to the signing page, reads
                 the text the page shows, and appends a [[passkey]]
  approver pair NAME [--channel CHANNEL] [--update] [--config FILE]
                 as root: add an [[approver]] from a one-time code that
                 the person sends to the bot in a private chat (the unit
                 of the channel stops while the code is read)
  approver remove NAME [--channel CHANNEL] [--config FILE]
                 as root: remove the [[approver]] and [[passkey]] tables
                 of a person, and restart the running channel units
  listener accept
                 as root, in a terminal: after an edit of listener.toml by
                 hand, show its settings, ask, and record the file as it is
                 now, so doctor, bootstrap --add and /add accept it
  verify-release --file FILE --bundle FILE --sha256 HEX [--gh PATH]
                 check a Linux tarball of a pullgate release with its
                 bundle, through verify-gh, against the release workflow
                 of pullgate (install.sh --verify-with-installed runs it)
  check-configs --config-dir DIR --files A,B
                 say if this version refuses one of these configs; an
                 update asks the new version before it installs it
  recipe fetch URL [--gh PATH] [--bundle NAME] [--signer-workflow PATH]
                 [--dir DIR] [--verifier ID] [--source ID]   download a recipe
                 from a GitHub release, check its SHA-256 and build
                 attestation, and unpack it, as root; the last line is its
                 folder
  recipe fetch FILE.tar.gz --source ID --base URL --project OWNER/REPO
                 --version X.Y.Z [the flags above]   the same, from another
                 release source of the catalog
  recipe update NAME (--version X.Y.Z | --url URL) [--reinstall] [--gh PATH]
                 move an instance to a newer version of its recipe, with
                 the checks of the first install, as root (forward only)
  recipe use NAME X.Y.Z   switch an instance to a version that recipe
                 fetch unpacked; it counts from the next run
  doctor [NAME] [--telegram] [--github] [--config FILE] [--unit-dir DIR]
                 check the setup of the host, as root: one line per check,
                 and exit 1 on any problem. --telegram also checks the bot
                 token and the chat with Telegram; --github checks the
                 token of each GitHub sink with GitHub (GET only)
  bootstrap [--token-stdin] [--add] [--recipe URL [--gh PATH] [--bundle NAME]
                 [--signer-workflow PATH] [--replace-config]]
                 --instance NAME --repo URL [--branch B] [--apply PROGRAM]
                 [--known-hosts FILE] [--recipe-instance NAME] [--instance ...]
                 set up a host, as root: the bot token (with no echo),
                 the pairing with the owner's chat by a one-time code, the
                 deploy key and the host key of each instance. --recipe
                 sets the instances up from a checked recipe; --add adds
                 them to a paired host, with no token and no pairing
  bootstrap --from-repo URL [--repo-dir DIR] [--branch B] [--commit SHA]
            [--deploy-key FILE] [--known-hosts FILE] [--allow-auto NAME ...]
            [--token-stdin] [--gh PATH]
                 set up a new host, with every instance, from the folder DIR
                 (pullgate) of a git repo; a second run changes nothing
  bootstrap --manager [--add] [--token-stdin] --instance NAME --repo URL
                 [--repo-dir DIR] [--gh PATH] [--allow OWNER/REPO ...]
                 set up a manager instance: it adds instances from
                 DIR/instances.toml of the host repo, by a commit and a tap
  config check DIR
                 check a folder that holds the config of a host
                 (listener.toml, NAME.toml, NAME.recipe.toml …) with the
                 parsers of the host. It changes nothing and needs no root
  config diff OLD NEW
                 compare two such folders: each key as old → new, with
                 "⚠ GATE" at each key that guards the gate
  instances check|summary|apply|health
                 the commands of a manager instance; pullgate run and
                 pullgate apply start them
  version`

// sinkCaller is the caller of the sinks of cfg: deliver hands them the
// events, and pullgate run asks the promotion sink (DESIGN.md sections
// 26 and 28).
func sinkCaller(cfg *config.Instance, configDir string, euid uint32) (*plugin.Caller, error) {
	cat, err := plugin.Load(filepath.Join(configDir, plugin.File), euid, plugin.Builtins)
	if err != nil {
		return nil, err
	}
	// The old [github] block runs as root, as before (DESIGN.md section 22).
	sink.Legacy(cat, cfg, euid)
	// No plugin runs as the listener user or a check user of any
	// instance of the host. Fail closed: without the list, no call.
	others, err := plugin.HostUsers(configDir, euid)
	if err != nil {
		return nil, err
	}
	others = append(others, cfg.Commands.CheckUser)
	return &plugin.Caller{Catalog: cat, UID: euid, Version: version,
		Rules: plugin.Rules{ListenerUser: cfg.Listener.User, Others: others, SameUserOK: euid != 0}}, nil
}

// lateCaller loads the catalog at the call. pullgate run calls under the
// lock of its instance: a catalog from before the lock may have gone away
// (DESIGN.md section 38).
type lateCaller func() (*plugin.Caller, error)

func (l lateCaller) Call(ctx context.Context, id, op string, in, out any) error {
	c, err := l()
	if err != nil {
		return fmt.Errorf("the plugin catalog: %w", err)
	}
	return c.Call(ctx, id, op, in, out)
}

// deliverCmd is pullgate deliver NAME: it hands the queued events to the
// sinks, outside the instance lock (DESIGN.md section 28).
func deliverCmd(ctx context.Context, log *slog.Logger, name, configDir, stateDir string, euid uint32) int {
	cfg, err := config.Load(configDir, name, euid)
	if err != nil {
		log.Error("config", "err", err)
		return 78
	}
	if len(cfg.Sinks) == 0 {
		return 0
	}
	c, err := sinkCaller(cfg, configDir, euid)
	if err != nil {
		log.Error("no delivery", "err", err)
		return 78
	}
	d := &sink.Deliverer{Cfg: cfg, Dir: sink.Dir(filepath.Join(stateDir, name)), UID: euid, Plugin: c, Log: log}
	if err := d.Run(ctx); err != nil {
		log.Error("deliver", "err", err)
		return 1
	}
	return 0
}

// verifyRelease is "pullgate verify-release": the check of a release of
// pullgate by the installed pullgate, for install.sh (DESIGN.md sections
// 16 and 29). It uses verify-gh in this process.
func verifyRelease(ctx context.Context, log *slog.Logger, args []string, euid uint32, stdout, stderr io.Writer) int {
	vf := flag.NewFlagSet("verify-release", flag.ContinueOnError)
	vf.SetOutput(io.Discard)
	file := vf.String("file", "", "")
	bundle := vf.String("bundle", "", "")
	sum := vf.String("sha256", "", "")
	gh := vf.String("gh", "", "")
	if err := vf.Parse(args); err != nil || vf.NArg() > 0 || *file == "" || *bundle == "" || *sum == "" {
		return usageErr(stderr, "give pullgate verify-release --file FILE --bundle FILE --sha256 HEX [--gh PATH]")
	}
	settings, _ := json.Marshal(verifygh.Settings{GH: *gh})
	ctx, cancel := context.WithTimeout(ctx, verify.BuiltinTimeout)
	defer cancel()
	claims, err := selfupdate.VerifyRelease(ctx, selfupdate.ReleaseVerifier(), verify.GH, settings, *file, *bundle, *sum, euid)
	if err != nil {
		log.Error("verify-release", "err", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "verified %s (SHA-256 %s): built by %s on a %s runner\n", claims.SubjectName, claims.SubjectSHA256, claims.Workflow, claims.Runner)
	return 0
}

// catalogVerifier is the caller of the verifiers and the release sources
// of the catalog (DESIGN.md sections 29 and 31). No plugin runs as the
// listener user or a check user of an instance of the host; fail closed
// without the list.
func catalogVerifier(configDir string, euid uint32) (*plugin.Caller, error) {
	cat, err := plugin.Load(filepath.Join(configDir, plugin.File), euid, plugin.Builtins)
	if err != nil {
		return nil, err
	}
	others, err := plugin.HostUsers(configDir, euid)
	if err != nil {
		return nil, fmt.Errorf("no plugin of the catalog runs: %w", err)
	}
	return &plugin.Caller{Catalog: cat, UID: euid, Version: version,
		Rules: plugin.Rules{Others: others, SameUserOK: euid != 0}}, nil
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// hostBootstrap fills the options of a bootstrap on this host: the
// folders, and the users, units, systemd and doctor of step 1 and 5.
func hostBootstrap(o *bootstrap.Options, configDir, stateDir, spoolDir string, stdout, stderr io.Writer) {
	o.EtcDir, o.Out, o.Err, o.Version = configDir, stdout, stderr, version
	o.Fetcher.UID = 0
	o.Setup = &bootstrap.Setup{
		StateDir: stateDir, SpoolDir: spoolDir, UnitDir: "/etc/systemd/system", UID: 0,
		Units: pullgate.Units(), Enable: pullgate.Enable,
		ListenerUser: o.ListenerGroup, Useradd: "/usr/sbin/useradd", Systemctl: doctor.Systemctl,
		Binary: bootstrap.DefaultBin, Self: self(),
		Doctor: func(ctx context.Context, before bool, names []string) int {
			return doctor.Run(ctx, &doctor.Options{
				Version: version, ConfigDir: configDir, StateDir: stateDir, SpoolDir: spoolDir,
				UnitDir: "/etc/systemd/system", Listener: filepath.Join(configDir, "listener.toml"), UID: 0, Names: names,
				Units: pullgate.Units(), Enable: pullgate.Enable, BeforeEnable: before,
				Systemctl: doctor.Systemctl, ReadAs: doctor.ReadAs, Out: stdout,
			})
		},
	}
	noteStart(o.Setup)
}

// lockSetup is what the command needs for the lock of the updates: also to
// see there that an update replaced this program since now.
func lockSetup(command, stateDir string, euid uint32) *bootstrap.Setup {
	s := &bootstrap.Setup{StateDir: stateDir, UID: euid, Command: command, Binary: bootstrap.DefaultBin, Self: self()}
	noteStart(s)
	return s
}

// noteStart notes in s if this process was started as s.Binary, also when
// that file was replaced since.
func noteStart(s *bootstrap.Setup) {
	exe, err := os.Readlink("/proc/self/exe")
	if err != nil {
		exe = ""
	}
	s.NoteStart(os.Args[0], exe)
}

// instancesCmd is "pullgate instances check|summary|apply|health", the
// commands of a manager instance (DESIGN.md section 23). pullgate run and
// pullgate apply start them with the environment of section 11.
func instancesCmd(ctx context.Context, log *slog.Logger, args []string, configDir, stateDir, spoolDir string, euid uint32, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		return usageErr(stderr, "give pullgate instances check, summary, apply or health")
	}
	c := &manager.Cmd{EtcDir: configDir, StateDir: stateDir, SpoolDir: spoolDir, UID: euid, Getenv: os.Getenv, Out: stdout, Systemctl: doctor.Systemctl}
	switch args[0] {
	case "check":
		return c.Check()
	case "summary":
		return c.Summary()
	case "apply", "health":
		if euid != 0 {
			log.Error("instances", "err", "pullgate instances "+args[0]+" must run as root, from pullgate apply. Fix: let pullgate-apply@NAME.service run it")
			return 1
		}
		if args[0] == "health" {
			return c.Health(ctx)
		}
		o, err := bootstrap.Parse(nil)
		if err != nil {
			return usageErr(stderr, err.Error())
		}
		hostBootstrap(o, configDir, stateDir, spoolDir, stdout, stderr)
		c.Bootstrap = o
		c.SourceFor = func(id string) (source.Caller, error) {
			cv, err := catalogVerifier(configDir, euid)
			if err == nil {
				err = source.CheckCatalog(cv.Catalog, cv.Rules, id)
			}
			if err != nil {
				return nil, err
			}
			return cv, nil
		}
		return c.Apply(ctx)
	}
	return usageErr(stderr, "pullgate instances "+args[0]+": give check, summary, apply or health")
}

// self is the file that runs now: a stat of /proc/self/exe follows the
// link to the running file, also when an update renamed a new file over
// its path. nil when it cannot be read (then bootstrap writes no unit
// that differs).
func self() os.FileInfo {
	fi, err := os.Stat("/proc/self/exe")
	if err != nil {
		return nil
	}
	return fi
}

func usageErr(stderr io.Writer, msg string) int {
	_, _ = fmt.Fprintf(stderr, "pullgate: %s; see \"pullgate --help\" (exit 64)\n", msg)
	return 64
}

func run(args []string, stdout, stderr io.Writer) int {
	// pullgate sets the mode of its own files itself. 022 is what the
	// owner's apply command expects (DESIGN.md section 11).
	syscall.Umask(0o022)
	fs := flag.NewFlagSet("pullgate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configDir := fs.String("config-dir", "/etc/pullgate", "")
	stateDir := fs.String("state-dir", "/var/lib/pullgate", "")
	spoolDir := fs.String("spool-dir", "/var/spool/pullgate", "")
	showVersion := fs.Bool("version", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintln(stdout, usage)
			return 0
		}
		return usageErr(stderr, err.Error())
	}
	if *showVersion {
		_, _ = fmt.Fprintln(stdout, "pullgate", version)
		return 0
	}
	rest := fs.Args()
	if len(rest) == 0 {
		return usageErr(stderr, "give a command: run, apply, drift, host-check, reboot, add, status, listen, update, units, bootstrap, doctor or version")
	}
	log := slog.New(slog.NewTextHandler(stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	euid := uint32(os.Geteuid()) //nolint:gosec // a uid fits in uint32

	// The shipped plugins report this version, also in this process.
	firstparty.SetVersion(version)
	switch cmd := rest[0]; cmd {
	case "version":
		_, _ = fmt.Fprintln(stdout, "pullgate", version)
		return 0
	case "plugin":
		// A plugin that pullgate ships, started by root through the
		// catalog as the plugin's own user (DESIGN.md section 27).
		return firstparty.Main(ctx, rest[1:], os.Stdin, stdout, stderr)
	case selfupdate.CheckConfigsCommand:
		// The installed pullgate asks the new one, before an update
		// installs it (DESIGN.md section 15).
		if err := selfupdate.CheckConfigs(rest[1:], selfupdate.ConfigReader{UID: euid}, stdout); err != nil {
			return usageErr(stderr, err.Error())
		}
		return 0
	case "verify-release":
		return verifyRelease(ctx, log, rest[1:], euid, stdout, stderr)
	case "deliver":
		if len(rest) != 2 {
			return usageErr(stderr, "give the instance name: pullgate deliver NAME")
		}
		return deliverCmd(ctx, log.With("instance", rest[1], "step", "deliver"), rest[1], *configDir, *stateDir, euid)
	case "host-check":
		return hostCheckCmd(ctx, log, rest[1:], *configDir, *stateDir, *spoolDir, euid, stderr)
	case "reboot":
		return rebootCmd(ctx, log, rest[1:], *configDir, *stateDir, *spoolDir, euid, stderr)
	case "add":
		return addCmd(ctx, log, rest[1:], *configDir, *stateDir, *spoolDir, euid, stdout, stderr)
	case "run", "apply", "status", "drift":
		if cmd == "status" && len(rest) == 2 && rest[1] == "--host" {
			return hostStatus(log.With("step", "status"), *configDir, *stateDir, euid, stdout)
		}
		if cmd == "status" && len(rest) == 2 && rest[1] == "--reboot" {
			return rebootStatus(log.With("step", "status"), *configDir, *stateDir, *spoolDir, euid, stdout)
		}
		if cmd == "status" && len(rest) == 2 && rest[1] == "--add" {
			return addStatus(log.With("step", "status"), *configDir, *stateDir, *spoolDir, euid, stdout, stderr)
		}
		sf := flag.NewFlagSet(cmd, flag.ContinueOnError)
		sf.SetOutput(io.Discard)
		var flags gate.StatusFlags
		afterBoot := false
		if cmd == "apply" {
			sf.BoolVar(&afterBoot, "after-boot", false, "")
		}
		if cmd == "status" {
			sf.BoolVar(&flags.AskAgain, "ask-again", false, "")
			sf.BoolVar(&flags.Pause, "pause", false, "")
			sf.BoolVar(&flags.Resume, "resume", false, "")
		}
		if len(rest) < 2 {
			return usageErr(stderr, "give the instance name: pullgate "+cmd+" NAME")
		}
		name := rest[1]
		if err := sf.Parse(rest[2:]); err != nil || sf.NArg() > 0 {
			return usageErr(stderr, "unknown arguments after pullgate "+cmd+" "+name)
		}
		log = log.With("instance", name, "step", cmd)
		if cmd != "status" {
			// Before any config is read (DESIGN.md section 38).
			if err := endConfigChange(ctx, log, cmd, name, *configDir, *stateDir, euid, startUnit); err != nil {
				log.Error("a change of the config of this host was cut off, and its old files are not back; nothing runs before that", "err", err)
				return 1
			}
		}
		cfg, err := config.Load(*configDir, name, euid)
		if err != nil {
			log.Error("config", "err", err)
			return 78
		}
		env, err := gate.New(cfg, *stateDir, *spoolDir, euid, log, stderr)
		if err != nil {
			log.Error("setup", "err", err)
			return 78
		}
		// Who may approve comes from root's listener.toml (DESIGN.md
		// section 30). A config that cannot approve is an error for run
		// and apply, which ask and decide. status (the pause, the
		// resume), drift and the apply after a boot do not need it: they
		// go on with no approvers, so every decision stays refused. So
		// does a plain instance in auto mode on a host that never had a
		// bot (config.NoBot): it asks nothing. A listener.toml that is
		// there must be good. When it does not list the instance, no channel
		// serves it, and UseChannels takes its approvers away.
		listener := filepath.Join(*configDir, "listener.toml")
		lc, err := config.LoadListenerForUpdate(listener, euid)
		switch {
		case err == nil:
			env.Approval, err = config.ApprovalFor(cfg, lc)
		case errors.Is(err, os.ErrNotExist) && config.NotThere(listener):
			noBot := func() error { return cfg.NoBot(*configDir, *stateDir) }
			if bot := noBot(); bot != nil {
				err = fmt.Errorf("%w; %w. Fix: put listener.toml back, or run pullgate bootstrap. A host with no bot: see the README", err, bot)
				break
			}
			log.Info("this host has no listener.toml, so no bot: going on without approvers", "mode", cfg.Mode)
			env.NoBot = noBot
			lc, err = nil, nil
		}
		if err == nil || lc != nil {
			// The spool and the user of each channel, and whether one serves
			// this instance: also with bad approvers, for the messages of
			// drift and of the apply after a boot.
			if cerr := env.UseChannels(lc); err == nil {
				err = cerr
			}
		}
		if err != nil {
			env.Approval = nil
			if cmd == "run" || (cmd == "apply" && !afterBoot) {
				log.Error("config: nobody can approve this instance", "err", err)
				return 78
			}
			log.Warn("config: nobody can approve this instance; going on without approvers", "err", err)
		}
		if cmd == "run" || cmd == "apply" {
			// After each apply and rollback (DESIGN.md section 32).
			env.RestoreConfig = func(ctx context.Context) error {
				return hostconfig.Restore(ctx, configHost(*configDir, *stateDir, euid), hostconfig.Systemctl(doctor.Systemctl), sayTo(stderr))
			}
			env.HostCheck = hostCheckHook(log, *configDir, *stateDir, name, euid)
		}
		switch cmd {
		case "run":
			// /doctor from the channel: root runs the checks that need no
			// secret, after it reads the request (code6x/pullgate#50).
			env.Doctor = func(ctx context.Context) string {
				return doctor.RunPublic(ctx, &doctor.Options{
					Version: version, ConfigDir: *configDir, StateDir: *stateDir, SpoolDir: *spoolDir,
					UnitDir: "/etc/systemd/system", Listener: filepath.Join(*configDir, "listener.toml"), Name: name, UID: euid,
					Units: pullgate.Units(), Enable: pullgate.Enable,
					Systemctl: doctor.Systemctl, ReadAs: doctor.ReadAs,
				})
			}
			// The promotion rule asks a sink (DESIGN.md section 26). A
			// catalog that cannot be loaded is no stop: the rule waits.
			if cfg.Promotion != nil {
				env.Plugins = lateCaller(func() (*plugin.Caller, error) { return sinkCaller(cfg, *configDir, euid) })
			}
			res, err := env.Run(ctx)
			return done(log, string(res), err)
		case "apply":
			if afterBoot {
				res, err := env.AfterBoot(ctx)
				return done(log, string(res), err)
			}
			res, err := env.Apply(ctx)
			return done(log, string(res), err)
		case "drift":
			// As root, the drift command runs only in the read-only unit
			// (DESIGN.md section 25): a run by hand would have no sandbox.
			if euid == 0 && os.Getenv("PULLGATE_DRIFT_UNIT") != "1" {
				log.Error("pullgate drift runs the drift command as root only in pullgate-drift@" + name + ".service, whose file system is read-only. Fix: systemctl start pullgate-drift@" + name + ".service, then journalctl -u pullgate-drift@" + name + ".service")
				return 64
			}
			res, err := env.Drift(ctx)
			return done(log, string(res), err)
		default:
			if err := env.Status(stdout, flags); err != nil {
				log.Error("status", "err", err)
				return 1
			}
			return 0
		}
	case "bootstrap":
		o, err := bootstrap.Parse(rest[1:])
		if err != nil {
			return usageErr(stderr, err.Error())
		}
		hostBootstrap(o, *configDir, *stateDir, *spoolDir, stdout, stderr)
		if euid != 0 {
			log.Error("bootstrap", "err", "it must run as root. Fix: run it with sudo, or as root")
			return 1
		}
		if err := bootstrap.Run(ctx, o); err != nil {
			log.Error("bootstrap", "err", err)
			return 1
		}
		return 0
	case "config":
		return configCmd(rest[1:], stdout, stderr)
	case config.HostConfigCommand:
		return hostConfigCmd(ctx, log, rest[1:], *configDir, *stateDir, *spoolDir, euid, stdout, stderr)
	case "instances":
		return instancesCmd(ctx, log, rest[1:], *configDir, *stateDir, *spoolDir, euid, stdout, stderr)
	case "channel-wake":
		// The files of the channels after the first (DESIGN.md section
		// 30): pullgate-channel-wake.timer runs it.
		if len(rest) != 1 {
			return usageErr(stderr, "pullgate channel-wake takes no arguments")
		}
		if euid != 0 {
			_, _ = fmt.Fprintln(stderr, "pullgate channel-wake must run as root. Fix: run it from pullgate-channel-wake.service")
			return 77
		}
		sc := systemctl(log)
		start := func(unit string) error { return sc(ctx, "start", "--no-block", unit) }
		if err := gate.Wake(*configDir, *spoolDir, euid, start, log.With("step", "channel-wake")); err != nil {
			log.Error("channel-wake", "err", err)
			return 1
		}
		return 0
	case "channel-exec":
		// The approval channel of listener.toml, checked and isolated by
		// root, then run as its own user (DESIGN.md section 30). The
		// unit pullgate-listen.service starts it (ExecStart=!…).
		if len(rest) > 2 || (len(rest) == 2 && !config.ValidName(rest[1])) {
			return usageErr(stderr, "give pullgate channel-exec [NAME]: NAME is the name of a [[channel]] of listener.toml")
		}
		e := &channel.Exec{ConfigDir: *configDir, StateDir: *stateDir, SpoolDir: *spoolDir, Version: version, Log: log.With("step", "channel-exec")}
		if len(rest) == 2 {
			e.Name = rest[1]
		}
		err := e.Run(ctx)
		log.Error("channel-exec", "err", err)
		return 78
	case "listen":
		lf := flag.NewFlagSet("listen", flag.ContinueOnError)
		lf.SetOutput(io.Discard)
		path := lf.String("config", "/etc/pullgate/listener.toml", "")
		ownConfig := lf.Bool("trust-own-config", false, "")
		if err := lf.Parse(rest[1:]); err != nil || lf.NArg() > 0 {
			return usageErr(stderr, "unknown arguments after pullgate listen")
		}
		log = log.With("step", "listen")
		configUID := uint32(0)
		if *ownConfig {
			configUID = euid // tests only: the config belongs to the test user
		}
		cfg, err := config.LoadListener(*path, configUID)
		if err != nil {
			log.Error("config", "err", err)
			return 78
		}
		if ch := cfg.Channels[0]; ch.Plugin != config.ChannelTelegram {
			log.Error("config: pullgate listen is the Telegram listener of older units, but the first [[channel]] is another plugin. Fix: use the pullgate-listen.service of this version, which runs pullgate channel-exec", "channel", ch.Name, "plugin", ch.Plugin)
			return 78
		}
		if euid == 0 {
			log.Error("the listener must not run as root (rule 4). Fix: run it as its own user, like the example unit")
			return 78
		}
		tok, err := cfg.ReadToken(euid)
		if err != nil {
			log.Error("token", "err", err)
			return 78
		}
		l := &listener.Listener{Cfg: cfg, TG: telegram.New(cfg.APIURL, tok), Log: log}
		if err := l.Load(); err != nil {
			log.Error("state", "err", err)
			return 1
		}
		log.Info("listening", "instances", cfg.Instances)
		if err := l.Run(ctx); err != nil {
			log.Error("listen", "err", err)
			return 1
		}
		return 0
	case doctor.ReadAsCommand: // started by pullgate doctor only
		if len(rest) != 2 {
			return usageErr(stderr, "pullgate "+doctor.ReadAsCommand+" takes one path")
		}
		if err := doctor.ReadOne(rest[1]); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	case "recipe":
		if len(rest) >= 3 && (rest[1] == "update" || rest[1] == "use") {
			if n, err := state.ConfigJournal(*stateDir); euid == 0 && (err != nil || n != "") {
				if err == nil {
					err = fmt.Errorf("a change of the config of this host is not done. Nothing was written. Fix: run systemctl start pullgate-apply@%s.service, then run this again", n)
				}
				_, _ = fmt.Fprintf(stderr, "pullgate recipe %s: %v\n", rest[1], err)
				return 1
			}
			return recipeUpdate(ctx, log, rest[1:], *configDir, *stateDir, euid, stdout, stderr)
		}
		if len(rest) < 3 || rest[1] != "fetch" {
			return usageErr(stderr, "give pullgate recipe fetch URL, recipe update NAME --version X.Y.Z, or recipe use NAME X.Y.Z")
		}
		rf := flag.NewFlagSet("recipe", flag.ContinueOnError)
		rf.SetOutput(io.Discard)
		f := &recipe.Fetcher{Dir: recipe.DefaultDir, UID: 0, Out: stdout}
		rf.StringVar(&f.GH, "gh", "", "")
		rf.StringVar(&f.Bundle, "bundle", "", "")
		rf.StringVar(&f.Workflow, "signer-workflow", "", "")
		rf.StringVar(&f.Dir, "dir", f.Dir, "")
		rf.StringVar(&f.VerifierID, "verifier", "", "")
		rf.StringVar(&f.SourceID, "source", "", "")
		base := rf.String("base", "", "")
		project := rf.String("project", "", "")
		ver := rf.String("version", "", "")
		if err := rf.Parse(rest[3:]); err != nil || rf.NArg() > 0 {
			return usageErr(stderr, "unknown arguments after pullgate recipe fetch URL")
		}
		set := map[string]bool{}
		rf.Visit(func(fl *flag.Flag) { set[fl.Name] = true })
		if set["verifier"] && !plugin.ValidID(f.VerifierID) {
			return usageErr(stderr, fmt.Sprintf("--verifier %q is not a plugin ID. Fix: give OWNER.PROJECT/NAME of a verifier in the catalog", f.VerifierID))
		}
		if set["verifier"] && set["gh"] {
			return usageErr(stderr, "--gh and --verifier together: a verifier of the catalog gets no --gh, it uses its own defaults (verify-gh: /usr/bin/gh). Give one of them")
		}
		if set["source"] && !plugin.ValidID(f.SourceID) {
			return usageErr(stderr, fmt.Sprintf("--source %q is not a plugin ID. Fix: give OWNER.PROJECT/NAME of a release source in the catalog", f.SourceID))
		}
		named := set["base"] || set["project"] || set["version"]
		if named && (!set["base"] || !set["project"] || !set["version"] || !set["source"]) {
			return usageErr(stderr, "--base, --project and --version name a recipe of a release source: give all three, with --source ID, and FILE.tar.gz in place of the URL")
		}
		var src recipe.Source
		if named {
			var err error
			if src, err = recipe.NewSource(f.SourceID, *base, *project, *ver, rest[2]); err != nil {
				return usageErr(stderr, err.Error())
			}
		} else {
			var err error
			if src, err = recipe.ParseURL(rest[2]); err != nil {
				return usageErr(stderr, err.Error())
			}
			src.Plugin = f.SourceID
		}
		if euid != 0 {
			log.Error("recipe", "err", "it must run as root: it writes to "+f.Dir+". Fix: run it with sudo, or as root")
			return 1
		}
		if set["verifier"] || set["source"] {
			c, err := catalogVerifier(*configDir, euid)
			if err == nil && set["verifier"] {
				err = verify.CheckCatalog(c.Catalog, c.Rules, f.VerifierID)
			}
			if err == nil && set["source"] {
				err = source.CheckCatalog(c.Catalog, c.Rules, f.SourceID)
			}
			if err != nil {
				log.Error("recipe", "err", err)
				return 78
			}
			if set["verifier"] {
				f.Verifier = c
			}
			// source-github of the binary runs in this process, as
			// without --source (doctor shows it so); a catalog entry
			// with its ID replaces it.
			if e := c.Catalog.Find(f.SourceID); set["source"] && (e == nil || !e.Builtin) {
				f.Source = c
			}
		}
		res, err := f.FetchSource(ctx, src)
		if err != nil {
			log.Error("recipe", "err", err)
			return 1
		}
		_, _ = fmt.Fprintln(stdout, res.Dir)
		return 0
	case "doctor":
		args := rest[1:]
		name := ""
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			name, args = args[0], args[1:]
		}
		df := flag.NewFlagSet("doctor", flag.ContinueOnError)
		df.SetOutput(io.Discard)
		tg := df.Bool("telegram", false, "")
		gh := df.Bool("github", false, "")
		path := df.String("config", filepath.Join(*configDir, "listener.toml"), "")
		unitDir := df.String("unit-dir", "/etc/systemd/system", "")
		if err := df.Parse(args); err != nil || df.NArg() > 0 {
			return usageErr(stderr, "unknown arguments after pullgate doctor")
		}
		if name != "" && !config.ValidName(name) {
			return usageErr(stderr, fmt.Sprintf("%q is not an instance name", name))
		}
		if euid != 0 {
			log.Error("doctor", "err", "it must run as root, to read the files of root and to read the outbox as the listener user. Fix: run it with sudo, or as root")
			return 1
		}
		n := doctor.Run(ctx, &doctor.Options{
			Version: version, ConfigDir: *configDir, StateDir: *stateDir, SpoolDir: *spoolDir,
			UnitDir: *unitDir, Listener: *path, Name: name, Telegram: *tg, GitHub: *gh, UID: 0,
			Units: pullgate.Units(), Enable: pullgate.Enable,
			Systemctl: doctor.Systemctl, ReadAs: doctor.ReadAs, Out: stdout,
		})
		if n > 0 {
			return 1
		}
		return 0
	case "units":
		if len(rest) > 1 {
			return usageErr(stderr, "pullgate units takes no arguments")
		}
		b, err := json.Marshal(selfupdate.UnitList{Units: pullgate.Units(), Enable: pullgate.Enable})
		if err != nil {
			log.Error("units", "err", err)
			return 1
		}
		_, _ = fmt.Fprintln(stdout, string(b))
		return 0
	case "listener":
		if len(rest) != 2 || rest[1] != "accept" {
			return usageErr(stderr, "give: pullgate listener accept")
		}
		if euid != 0 {
			_, _ = fmt.Fprintln(stderr, "pullgate listener accept: run it as root: it writes the baseline of bootstrap (exit 77)")
			return 77
		}
		s := lockSetup(bootstrap.AcceptCommand, *stateDir, euid)
		a := &bootstrap.Accept{EtcDir: *configDir, StateDir: *stateDir, UID: euid, Terminal: isTerminal(os.Stdin) && isTerminal(os.Stdout), In: os.Stdin, Out: stdout,
			Binary: s.Binary, Self: s.Self, WasInstalled: s.WasInstalled}
		if err := a.Run(ctx); err != nil {
			_, _ = fmt.Fprintln(stderr, "pullgate listener accept:", err)
			return 1
		}
		return 0
	case "approver":
		return approverCmd(rest[1:], *configDir, *stateDir, euid, stdout, stderr)
	case "update":
		uf := flag.NewFlagSet("update", flag.ContinueOnError)
		uf.SetOutput(io.Discard)
		path := uf.String("config", "/etc/pullgate/listener.toml", "")
		unitDir := uf.String("unit-dir", "/etc/systemd/system", "")
		if err := uf.Parse(rest[1:]); err != nil || uf.NArg() > 0 {
			return usageErr(stderr, "unknown arguments after pullgate update")
		}
		log = log.With("step", "update")
		return update(ctx, log, stderr, *path, *unitDir, *stateDir, *spoolDir, euid)
	default:
		return usageErr(stderr, fmt.Sprintf("unknown command %q", cmd))
	}
}

// recipeUpdate is "pullgate recipe update NAME ..." and "pullgate recipe
// use NAME X.Y.Z" (DESIGN.md section 21).
func recipeUpdate(ctx context.Context, log *slog.Logger, args []string, configDir, stateDir string, euid uint32, stdout, stderr io.Writer) int {
	u := &bootstrap.Update{EtcDir: configDir, Name: args[1], Use: args[0] == "use", Out: stdout, Now: time.Now,
		Fetcher: &recipe.Fetcher{Dir: recipe.DefaultDir, UID: 0, Out: stdout},
		Setup:   lockSetup("pullgate recipe "+args[0], stateDir, euid)}
	// A recipe of another release source than a GitHub URL goes through
	// that source of the catalog, after its checks (DESIGN.md sections
	// 21 and 31). source-github of the binary runs in this process.
	u.SourceFor = func(id string) (source.Caller, error) {
		cv, err := catalogVerifier(configDir, euid)
		if err == nil {
			err = source.CheckCatalog(cv.Catalog, cv.Rules, id)
		}
		if err != nil {
			return nil, err
		}
		if e := cv.Catalog.Find(id); e != nil && e.Builtin {
			return nil, nil
		}
		return cv, nil
	}
	flags := args[2:]
	if u.Use {
		if len(args) < 3 {
			return usageErr(stderr, "give pullgate recipe use NAME X.Y.Z")
		}
		u.Version, flags = args[2], args[3:]
	}
	rf := flag.NewFlagSet("recipe", flag.ContinueOnError)
	rf.SetOutput(io.Discard)
	rf.StringVar(&u.Fetcher.Dir, "dir", u.Fetcher.Dir, "")
	if !u.Use {
		rf.StringVar(&u.Version, "version", "", "")
		rf.StringVar(&u.URL, "url", "", "")
		rf.BoolVar(&u.Reinstall, "reinstall", false, "")
		rf.StringVar(&u.Fetcher.GH, "gh", "", "")
	}
	if err := rf.Parse(flags); err != nil || rf.NArg() > 0 || (!u.Use && (u.Version == "") == (u.URL == "")) {
		return usageErr(stderr, "usage: "+strings.ReplaceAll(bootstrap.UpdateUsage, "\n", " or "))
	}
	if euid != 0 {
		log.Error("recipe", "err", "it must run as root: it writes "+configDir+" and "+u.Fetcher.Dir+". Fix: run it with sudo, or as root")
		return 1
	}
	if err := u.Run(ctx); err != nil {
		log.Error("recipe", "err", err)
		return 1
	}
	return 0
}

// badChannels is plugin.BadChannels for the files of this host.
func badChannels(configDir string, euid uint32) func(*config.Listener) map[string]error {
	return func(l *config.Listener) map[string]error { return plugin.BadChannels(configDir, euid, l) }
}

func done(log *slog.Logger, res string, err error) int {
	if err != nil {
		log.Error("failed", "result", res, "err", err)
		if refused := (*plugin.RefusedError)(nil); errors.As(err, &refused) {
			return 78 // the config of the host, as in the checks before
		}
		return 1
	}
	log.Info("done", "result", res)
	return 0
}

// update is "pullgate update" (DESIGN.md section 15).
func update(ctx context.Context, log *slog.Logger, stderr io.Writer, path, unitDir, stateDir, spoolDir string, euid uint32) int {
	cfg, err := config.LoadListenerForUpdate(path, euid)
	if err != nil {
		log.Error("config", "err", err)
		return 78
	}
	owners, err := gate.ResolveOwners(cfg.Updates.ListenerUser)
	if err != nil {
		log.Error("setup", "err", err)
		return 78
	}
	bin, err := os.Executable()
	if err != nil || filepath.Base(bin) != "pullgate" || !filepath.IsAbs(bin) {
		log.Error("setup: cannot tell where this binary is, or it is not named pullgate. Fix: install it as /usr/local/bin/pullgate, as the README says", "path", bin)
		return 78
	}
	host, _ := os.Hostname()
	still := lockSetup("pullgate update", stateDir, euid)
	still.Binary = bin
	noteStart(still)
	reload := func() (*config.Listener, string) {
		// listener.toml and every instance config, read again: the
		// approvers, the passkeys, and the level of an update, the
		// highest of the host (DESIGN.md section 30). A file that cannot
		// be read counts as signed.
		lc, err := config.LoadListenerForUpdate(path, euid)
		if err != nil {
			log.Warn("listener.toml cannot be read again, so every decision on an update is refused", "err", err)
			return nil, config.LevelSigned
		}
		level, lerrs := lc.UpdateLevel(euid)
		for _, e := range lerrs {
			log.Warn("update level", "err", e)
		}
		return lc, level
	}
	_, level := reload()
	u := &selfupdate.Updater{
		Level:        level,
		Reload:       reload,
		Still:        still.CheckNoUpdate,
		BadChannels:  badChannels(filepath.Dir(path), euid),
		Counts:       passkey.Counts{Dir: stateDir},
		Base:         cfg.Updates.TestServer,
		Cfg:          cfg,
		StateDir:     filepath.Join(stateDir, spool.SelfName),
		Spool:        spool.Dirs{Base: cfg.SpoolDir, Name: spool.SelfName},
		Owners:       owners,
		UID:          euid,
		Bin:          bin,
		Version:      version,
		Script:       pullgate.InstallScript,
		UnitDir:      unitDir,
		Host:         host,
		Path:         selfupdate.RootPath,
		Arch:         runtime.GOARCH,
		Systemctl:    systemctl(log),
		Log:          log,
		Out:          stderr,
		ListenerWait: 5 * time.Second,
	}
	if spoolDir != "/var/spool/pullgate" {
		u.Spool.Base = spoolDir
	}
	if len(cfg.Channels) > 1 {
		// The update spool of every channel (DESIGN.md section 30). No
		// two channels may share a uid or a group, nor a check user's:
		// root tells them apart by the owner of their files.
		if euid == 0 {
			checks, err := plugin.HostCheckUsers(filepath.Dir(path), euid)
			if err == nil {
				err = plugin.DistinctChannels(cfg, checks, nil)
			}
			if err != nil {
				log.Error("setup: the channels of listener.toml", "err", err)
				return 78
			}
		}
		u.Channels = []selfupdate.Channel{{Name: cfg.Channels[0].Name, Spool: u.Spool, Owners: owners}}
		for i := 1; i < len(cfg.Channels); i++ {
			o, err := gate.ResolveOwners(cfg.ChannelUser(i))
			if err != nil {
				// Left out: the other channels go on.
				log.Error("setup: a channel is left out: its user cannot be looked up", "channel", cfg.Channels[i].Name, "err", err)
				continue
			}
			u.Channels = append(u.Channels, selfupdate.Channel{Name: cfg.Channels[i].Name, Spool: spool.Dirs{Base: config.ChannelSpool(u.Spool.Base, i), Name: spool.SelfName}, Owners: o})
		}
	}
	res, err := u.Run(ctx)
	return done(log, string(res), err)
}

// approverPairRemove is "pullgate approver pair NAME [--channel CHANNEL]
// [--update]" and "pullgate approver remove NAME [--channel CHANNEL]".
func approverPairRemove(args []string, configDir, stateDir string, euid uint32, stdout, stderr io.Writer) int {
	op := args[0]
	use := "give: pullgate approver pair NAME [--channel CHANNEL] [--update]"
	if op == "remove" {
		use = "give: pullgate approver remove NAME [--channel CHANNEL]"
	}
	af := flag.NewFlagSet("approver", flag.ContinueOnError)
	af.SetOutput(io.Discard)
	ch := af.String("channel", "", "")
	upd := af.Bool("update", false, "")
	path := af.String("config", filepath.Join(configDir, "listener.toml"), "")
	if err := af.Parse(args[2:]); err != nil || af.NArg() > 0 || (op == "remove" && *upd) {
		return usageErr(stderr, use)
	}
	if euid != 0 {
		_, _ = fmt.Fprintf(stderr, "pullgate approver %s: run it as root: it writes listener.toml (exit 77)\n", op)
		return 77
	}
	log := slog.New(slog.NewTextHandler(stderr, nil))
	sc := enroll.Systemctl(systemctl(log))
	still := lockSetup("pullgate approver "+op, stateDir, euid).CheckNoUpdate
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	if op == "pair" {
		p := &enroll.Pair{Path: *path, ConfigDir: configDir, StateDir: stateDir, Name: args[1], Channel: *ch, Update: *upd, UID: euid, Out: stdout, Systemctl: sc,
			Active: unitRunning, Still: still}
		err = p.Run(ctx)
	} else {
		r := &enroll.Remove{Path: *path, ConfigDir: configDir, StateDir: stateDir, Name: args[1], Channel: *ch, UID: euid, Out: stdout, Systemctl: sc, Still: still}
		err = r.Run(ctx)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "pullgate approver %s: %v\n", op, err)
		return 1
	}
	return 0
}

// unitRunning reports whether a unit runs or is about to: active,
// activating (also the wait of Restart=), reloading or refreshing. Any
// error counts as running, so that pair starts it again after.
func unitRunning(parent context.Context, unit string) bool {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, hostcheck.Systemctl(), "show", "--property=ActiveState", unit) //nolint:gosec // systemctl of the system, with a unit name from pullgate
	cmd.Env = []string{"PATH=" + selfupdate.RootPath, "LC_ALL=C"}
	out, err := cmd.Output()
	if err != nil {
		return true
	}
	return runningState(string(out))
}

// runningState reads "ActiveState=…". It is false only for inactive or
// failed.
func runningState(out string) bool {
	switch strings.TrimPrefix(strings.TrimSpace(out), "ActiveState=") {
	case "inactive", "failed":
		return false
	}
	return true
}

// systemctl runs systemctl, at most 2 minutes.
func systemctl(log *slog.Logger) selfupdate.Systemctl {
	return func(parent context.Context, args ...string) error {
		ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, hostcheck.Systemctl(), args...) //nolint:gosec // systemctl of the system, with fixed arguments from pullgate
		cmd.Env = []string{"PATH=" + selfupdate.RootPath, "LC_ALL=C"}
		out, err := cmd.CombinedOutput()
		if err != nil && len(args) > 0 && args[0] != "is-enabled" && args[0] != "is-active" {
			log.Warn("systemctl failed", "args", args, "err", err, "output", string(out))
		}
		return err
	}
}

// isTerminal reports whether f is a terminal.
func isTerminal(f *os.File) bool {
	_, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
	return err == nil
}

// approverCmd is "pullgate approver add NAME --channel CHANNEL --id ID"
// (DESIGN.md section 30, "Enrollment of a passkey"), and "pullgate
// approver pair|remove NAME" ("Pairing an approver", "Removing an
// approver").
func approverCmd(args []string, configDir, stateDir string, euid uint32, stdout, stderr io.Writer) int {
	if len(args) >= 2 && (args[0] == "pair" || args[0] == "remove") {
		return approverPairRemove(args, configDir, stateDir, euid, stdout, stderr)
	}
	if len(args) < 2 || args[0] != "add" {
		return usageErr(stderr, "give: pullgate approver add NAME --channel CHANNEL --id ID, pullgate approver pair NAME [--channel CHANNEL] [--update], or pullgate approver remove NAME [--channel CHANNEL]")
	}
	af := flag.NewFlagSet("approver", flag.ContinueOnError)
	af.SetOutput(io.Discard)
	ch := af.String("channel", "", "")
	id := af.String("id", "", "")
	path := af.String("config", filepath.Join(configDir, "listener.toml"), "")
	if err := af.Parse(args[2:]); err != nil || af.NArg() > 0 || *ch == "" || *id == "" {
		return usageErr(stderr, "give: pullgate approver add NAME --channel CHANNEL --id ID")
	}
	if euid != 0 {
		_, _ = fmt.Fprintln(stderr, "pullgate approver add: run it as root: it writes listener.toml (exit 77)")
		return 77
	}
	host, _ := os.Hostname()
	a := &enroll.Add{Path: *path, StateDir: stateDir, Host: host, Name: args[1], Channel: *ch, ID: *id, UID: euid, In: os.Stdin, Out: stdout,
		Still: lockSetup("pullgate approver add", stateDir, euid).CheckNoUpdate}
	if err := a.Run(); err != nil {
		_, _ = fmt.Fprintln(stderr, "pullgate approver add:", err)
		return 1
	}
	return 0
}
