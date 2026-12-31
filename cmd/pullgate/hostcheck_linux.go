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
	"os/exec"
	"path/filepath"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gate"
	"github.com/code6x/pullgate/internal/hostcheck"
	"github.com/code6x/pullgate/internal/listener"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// hostRunner reads listener.toml as root and builds the runner of the
// host check (DESIGN.md section 32).
func hostRunner(log *slog.Logger, configDir, stateDir string, euid uint32) (*hostcheck.Runner, error) {
	lc, err := config.LoadListenerForUpdate(filepath.Join(configDir, "listener.toml"), euid)
	if err != nil {
		return nil, err
	}
	owners, err := gate.ResolveOwners(lc.Updates.ListenerUser)
	if err != nil {
		return nil, err
	}
	// A config that listener.toml does not list may run too, as in /reboot.
	names, err := config.InstanceNames(configDir)
	if err != nil {
		return nil, fmt.Errorf("the instances of the host cannot be listed: %w. Fix: check %s", err, configDir)
	}
	host, _ := os.Hostname()
	return &hostcheck.Runner{
		Refused: plugin.FirstRefused(lc, plugin.BadChannels(configDir, euid, lc)),
		Cfg:     lc.HostCheck, Instances: append(names, lc.Instances...), AliveFile: listener.AliveFile(lc.StateFile),
		StateBase: stateDir, Spool: spool.Dirs{Base: lc.SpoolDir, Name: spool.HostName},
		Owners: owners, UID: euid, Host: host, Log: log,
		Approver: func(id string) (string, bool) {
			if len(lc.Channels) == 0 {
				return "", false
			}
			a, ok := lc.ApproverFor(lc.Channels[0].Name, id)
			return a.Name, ok
		},
	}, nil
}

// hostCheckCmd is "pullgate host-check [--after-apply NAME | --prepare |
// --answer]".
func hostCheckCmd(ctx context.Context, log *slog.Logger, args []string, configDir, stateDir, spoolDir string, euid uint32, stderr io.Writer) int {
	sf := flag.NewFlagSet("host-check", flag.ContinueOnError)
	sf.SetOutput(io.Discard)
	after := sf.String("after-apply", "", "")
	prepare := sf.Bool("prepare", false, "")
	answer := sf.Bool("answer", false, "")
	if err := sf.Parse(args); err != nil || sf.NArg() > 0 || (*prepare && *after != "") || (*answer && (*prepare || *after != "")) {
		return usageErr(stderr, "use: pullgate host-check [--after-apply NAME | --prepare | --answer]")
	}
	log = log.With("step", "host-check")
	r, err := hostRunner(log, configDir, stateDir, euid)
	if err == nil && *answer && filepath.Clean(r.Spool.Base) != filepath.Clean(spoolDir) {
		err = fmt.Errorf("spool_dir of listener.toml is %s, but root and pullgate-host-status.path use %s. Fix: remove spool_dir, then restart the listener", r.Spool.Base, spoolDir)
	}
	if err != nil {
		log.Error("config", "err", err)
		if *answer {
			// Nobody can be checked, or the request is not in the spool of
			// listener.toml, so every request is refused. It must not stay: pullgate-host-status.path would start this again
			// and again, until systemd stops the path unit for good.
			_, bad, terr := spool.Dirs{Base: spoolDir, Name: spool.HostName}.TakeRequests(-1, nil)
			log.Warn("the requests of /host are removed with no answer. Fix: repair listener.toml, then send /host again", "removed", len(bad), "err", terr)
		}
		return 78
	}
	if *prepare {
		if r.Cfg == nil {
			return 0 // no [host_check]: the run does nothing, so no folders
		}
		if err := r.Prepare(); err != nil {
			log.Error("prepare", "err", err)
			return 1
		}
		return 0
	}
	if *answer {
		res, err := r.Answer() // it never runs the check
		return done(log, string(res), err)
	}
	// As root, the check runs only in its read-only unit: a run by hand
	// would have no sandbox.
	if euid == 0 && os.Getenv(hostcheck.UnitEnv) != "1" {
		log.Error("pullgate host-check runs the check as root only in pullgate-host-check.service, whose file system is read-only. Fix: systemctl start pullgate-host-check.service, then journalctl -u pullgate-host-check.service")
		return 64
	}
	var res hostcheck.Result
	if *after != "" {
		res, err = r.AfterApply(ctx, *after)
	} else {
		res, err = r.Run(ctx)
	}
	return done(log, string(res), err)
}

// hostStatus is "pullgate status --host".
func hostStatus(log *slog.Logger, configDir, stateDir string, euid uint32, stdout io.Writer) int {
	r, err := hostRunner(log, configDir, stateDir, euid)
	if err != nil {
		log.Error("config", "err", err)
		return 78
	}
	rec := &state.HostCheck{}
	if r.Cfg != nil {
		if rec, err = r.Dir().LoadHostCheck(); err != nil {
			log.Error("status", "err", err)
			return 1
		}
	}
	_, _ = io.WriteString(stdout, hostcheck.Status(r.Cfg, rec))
	return 0
}

// hostCheckHook is the HostCheck of an instance: after an apply or a
// rollback it starts pullgate-host-check@NAME.service, waits for it, and
// returns the lines of its result for the message. It never fails the
// apply: a missing result is a line that says so.
func hostCheckHook(log *slog.Logger, configDir, stateDir, name string, euid uint32) func(ctx context.Context, room int) (string, func(context.Context)) {
	return func(ctx context.Context, room int) (string, func(context.Context)) {
		r, err := hostRunner(log, configDir, stateDir, euid)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			log.Warn("host check: listener.toml cannot be read; no host check after this apply", "err", err)
			return "⚠ host check: listener.toml cannot be read. Fix: run pullgate doctor", nil
		}
		if r.Cfg == nil {
			return "", nil
		}
		return hostcheck.Message(ctx, r, name, room, startUnit)
	}
}

// startUnit starts a unit and waits for its end (Type=oneshot).
func startUnit(ctx context.Context, unit string) error {
	cmd := exec.CommandContext(ctx, hostcheck.Systemctl(), "start", unit) //nolint:gosec // systemctl of the system, a unit name from pullgate
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	cmd.WaitDelay = 5 * time.Second
	return cmd.Run()
}
