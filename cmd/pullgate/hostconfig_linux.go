package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/code6x/pullgate"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/doctor"
	"github.com/code6x/pullgate/internal/enroll"
	"github.com/code6x/pullgate/internal/hostconfig"
	"github.com/code6x/pullgate/internal/state"
)

func sayTo(w io.Writer) func(string, ...any) {
	return func(format string, a ...any) { _, _ = fmt.Fprintf(w, format+"\n", a...) }
}

func configHost(configDir, stateDir string, euid uint32) hostconfig.Host {
	return hostconfig.Host{Etc: configDir, State: stateDir, UID: euid, Now: time.Now()}
}

// endConfigChange looks for a change of the host's config that was cut
// off, before pullgate run or apply reads any config. The unit of apply can
// write /etc/pullgate, the unit of run cannot. So the apply of the config
// instance puts the old files back, and everybody else starts that unit and
// waits: also for a change that is alive and will end by itself.
func endConfigChange(ctx context.Context, log *slog.Logger, cmd, name, configDir, stateDir string, euid uint32, start func(context.Context, string) error) error {
	inst, err := state.ConfigJournal(stateDir)
	if err != nil || inst == "" {
		return err
	}
	if !config.ValidName(inst) {
		return fmt.Errorf("the journal names no instance: %q", inst)
	}
	if cmd == "apply" && name == inst {
		// An apply that is alive holds this lock also between its apply and
		// its health, and ends the change itself.
		d := state.Dir{Path: filepath.Join(stateDir, inst)}
		if err := d.Ensure(); err != nil {
			return err
		}
		l, err := d.Lock(true)
		if err != nil {
			return err
		}
		defer func() { _ = l.Close() }()
		if left, err := state.ConfigJournal(stateDir); err != nil || left == "" {
			return err
		}
		log.Warn("a change of the config of this host was cut off; putting the old files back")
		rerr := hostconfig.Restore(ctx, configHost(configDir, stateDir, euid), hostconfig.Systemctl(doctor.Systemctl), func(format string, a ...any) { log.Warn(fmt.Sprintf(format, a...)) })
		if left, err := state.ConfigJournal(stateDir); rerr != nil && err == nil && left == "" {
			// The files are whole; the apply goes on, and pauses with its notice.
			log.Error("the old config is back, but not every unit runs", "err", rerr)
			return nil
		}
		return rerr
	}
	unit := "pullgate-apply@" + inst + ".service"
	log.Info("a change of the config of this host is not done; waiting for "+unit, "config-instance", inst)
	serr := start(ctx, unit)
	// What counts is the journal: the unit may end with another error.
	if inst, err := state.ConfigJournal(stateDir); err != nil || inst != "" {
		return fmt.Errorf("the journal is still there after systemctl start %s (%w). Fix: see journalctl -u %s", unit, errors.Join(serr, err), unit)
	}
	return nil
}

var commitRE = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// hostConfigCmd is "pullgate host-config check|summary|apply|health", the
// commands of the config instance (DESIGN.md section 38), and "pullgate
// host-config pair", which root runs by hand.
func hostConfigCmd(ctx context.Context, log *slog.Logger, args []string, configDir, stateDir, spoolDir string, euid uint32, stdout, stderr io.Writer) int {
	if err := config.HostConfigOff(); err != nil {
		log.Error("host-config", "err", err)
		return 1
	}
	const give = "give pullgate host-config check, summary, apply or health (the commands of the config instance), or pullgate host-config pair --commit SHA [--channel NAME]"
	if len(args) == 0 || (args[0] != "pair" && len(args) != 1) {
		return usageErr(stderr, give)
	}
	c := &hostconfig.Cmd{
		Host: configHost(configDir, stateDir, euid), Getenv: os.Getenv, Out: stdout, Systemctl: doctor.Systemctl, Self: self(),
		Doctor: func(ctx context.Context, baseline map[string]string, out io.Writer) int {
			return doctor.Run(ctx, &doctor.Options{
				Version: version, ConfigDir: configDir, StateDir: stateDir, SpoolDir: spoolDir,
				UnitDir: "/etc/systemd/system", Listener: filepath.Join(configDir, "listener.toml"), UID: euid,
				Units: pullgate.Units(), Enable: pullgate.Enable, Baseline: baseline,
				Systemctl: doctor.Systemctl, ReadAs: doctor.ReadAs, Out: out,
			})
		},
	}
	switch args[0] {
	case "check":
		return c.Check()
	case "summary":
		return c.Summary()
	case "apply", "health", "pair":
		if euid != 0 {
			log.Error("host-config", "err", "pullgate host-config "+args[0]+" must run as root. Fix: apply and health run from pullgate-apply@NAME.service; run pair with sudo")
			return 1
		}
	default:
		return usageErr(stderr, give)
	}
	switch args[0] {
	case "apply":
		return c.Apply(ctx)
	case "health":
		return c.Health(ctx)
	}
	pf := flag.NewFlagSet("host-config pair", flag.ContinueOnError)
	pf.SetOutput(io.Discard)
	commit := pf.String("commit", "", "")
	channel := pf.String("channel", "", "")
	if err := pf.Parse(args[1:]); err != nil || pf.NArg() > 0 || !commitRE.MatchString(*commit) {
		return usageErr(stderr, "give pullgate host-config pair --commit SHA [--channel NAME]: the full commit ID of the change that needs this person or chat")
	}
	p := &enroll.Pair{
		Path: filepath.Join(configDir, "listener.toml"), ConfigDir: configDir, StateDir: stateDir, Channel: *channel, UID: euid, Out: stdout,
		Systemctl: func(ctx context.Context, args ...string) error { _, err := doctor.Systemctl(ctx, args...); return err },
		Active: func(ctx context.Context, unit string) bool {
			_, err := doctor.Systemctl(ctx, "is-active", "--quiet", unit)
			return err == nil
		},
		Command: "pullgate host-config pair --commit " + *commit,
		Still:   lockSetup("pullgate host-config pair --commit "+*commit, stateDir, euid).CheckNoUpdate,
		Record: func(channel, id string) error {
			h := configHost(configDir, stateDir, euid)
			return hostconfig.SavePairing(h, hostconfig.Pairing{Commit: *commit, Channel: channel, ID: id, At: h.Now})
		},
	}
	if err := p.Run(ctx); err != nil {
		log.Error("host-config pair", "err", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "Paired for the commit %s, for 24 hours. No config was changed. Now run pullgate status NAME --ask-again for the config instance NAME: its next question can add this person or chat, or give this person another name or reboot = true, and somebody who may approve now must tap Apply.\n", *commit)
	return 0
}
