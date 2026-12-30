package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gate"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/reboot"
	"github.com/code6x/pullgate/internal/spool"
)

// rebooter reads listener.toml as root and builds the root side of
// /reboot (DESIGN.md section 33), with the spool of /reboot of every
// channel.
func rebooter(log *slog.Logger, configDir, stateDir, spoolDir string, euid uint32) (*reboot.Rebooter, error) {
	// Before the lock of the updates: an update may replace this program
	// while it waits.
	still := lockSetup("systemctl start pullgate-reboot.service", stateDir, euid).CheckNoUpdate
	path := filepath.Join(configDir, "listener.toml")
	cfg, err := config.LoadListenerForUpdate(path, euid)
	if err != nil {
		return nil, err
	}
	owners, err := gate.ResolveOwners(cfg.Updates.ListenerUser)
	if err != nil {
		return nil, err
	}
	base := cfg.SpoolDir
	if spoolDir != "/var/spool/pullgate" {
		base = spoolDir
	}
	reload := func() (*config.Listener, string) {
		// listener.toml and every instance config, read again under the
		// lock: the approvers and the level of the host. A file that
		// cannot be read refuses every request and decision.
		lc, err := config.LoadListenerForUpdate(path, euid)
		if err != nil {
			log.Warn("listener.toml cannot be read again, so every reboot request and decision is refused", "err", err)
			return nil, config.LevelSigned
		}
		level, lerrs := lc.UpdateLevel(euid)
		for _, e := range lerrs {
			log.Warn("host level", "err", e)
		}
		return lc, level
	}
	host, _ := os.Hostname()
	r := &reboot.Rebooter{
		Cfg: cfg, Reload: reload, BadChannels: badChannels(configDir, euid), Still: still, StateBase: stateDir, ConfigDir: configDir, UID: euid, Host: host, Log: log,
		Channels: []reboot.Channel{{Name: cfg.Channels[0].Name, Spool: spool.Dirs{Base: base, Name: spool.RebootName}, Owners: owners}},
	}
	if len(cfg.Channels) > 1 {
		// No two channels may share a uid or a group: root tells them
		// apart by the owner of their files (DESIGN.md section 30).
		if euid == 0 {
			checks, err := plugin.HostCheckUsers(configDir, euid)
			if err == nil {
				err = plugin.DistinctChannels(cfg, checks, nil)
			}
			if err != nil {
				return nil, err
			}
		}
		for i := 1; i < len(cfg.Channels); i++ {
			o, err := gate.ResolveOwners(cfg.ChannelUser(i))
			if err != nil {
				log.Error("setup: a channel is left out: its user cannot be looked up", "channel", cfg.Channels[i].Name, "err", err)
				continue
			}
			r.Channels = append(r.Channels, reboot.Channel{Name: cfg.Channels[i].Name, Spool: spool.Dirs{Base: config.ChannelSpool(base, i), Name: spool.RebootName}, Owners: o})
		}
	}
	return r, nil
}

// rebootCmd is "pullgate reboot" (pullgate-reboot.service runs it, as
// root).
func rebootCmd(ctx context.Context, log *slog.Logger, args []string, configDir, stateDir, spoolDir string, euid uint32, stderr io.Writer) int {
	if len(args) > 0 {
		return usageErr(stderr, "use: pullgate reboot (pullgate-reboot.service runs it, as root); pullgate status --reboot shows its state")
	}
	log = log.With("step", "reboot")
	if euid != 0 {
		log.Error("pullgate reboot runs as root, from pullgate-reboot.service. Fix: systemctl start pullgate-reboot.service")
		return 77
	}
	r, err := rebooter(log, configDir, stateDir, spoolDir, euid)
	if err != nil {
		log.Error("config", "err", err)
		return 78
	}
	res, err := r.Run(ctx)
	return done(log, string(res), err)
}

// rebootStatus is "pullgate status --reboot".
func rebootStatus(log *slog.Logger, configDir, stateDir, spoolDir string, euid uint32, stdout io.Writer) int {
	r, err := rebooter(log, configDir, stateDir, spoolDir, euid)
	if err != nil {
		log.Error("config", "err", err)
		return 78
	}
	st, err := r.Load()
	if err != nil {
		log.Error("status", "err", err)
		return 1
	}
	_, _ = io.WriteString(stdout, r.Status(st))
	return 0
}
