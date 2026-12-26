package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/code6x/pullgate/internal/add"
	"github.com/code6x/pullgate/internal/bootstrap"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gate"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/spool"
)

// adder reads listener.toml as root and builds the root side of /add
// (DESIGN.md section 34), with the spool of /add of every channel.
func adder(log *slog.Logger, configDir, stateDir, spoolDir string, euid uint32, stdout, stderr io.Writer) (*add.Adder, error) {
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
			log.Warn("listener.toml cannot be read again, so every add request and decision is refused", "err", err)
			return nil, config.LevelSigned
		}
		level, lerrs := lc.UpdateLevel(euid)
		for _, e := range lerrs {
			log.Warn("host level", "err", e)
		}
		return lc, level
	}
	o, err := bootstrap.Parse(nil)
	if err != nil {
		return nil, err
	}
	hostBootstrap(o, configDir, stateDir, spoolDir, stdout, stderr)
	host, _ := os.Hostname()
	a := &add.Adder{
		Cfg: cfg, Reload: reload, BadChannels: badChannels(configDir, euid), StateBase: stateDir, SpoolBase: base, ConfigDir: configDir, UID: euid, Host: host, Log: log,
		Bootstrap: o, SSHKeygen: o.SSHKeygen,
		Channels: []add.Channel{{Name: cfg.Channels[0].Name, Spool: spool.Dirs{Base: base, Name: spool.AddName}, Owners: owners}},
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
			ow, err := gate.ResolveOwners(cfg.ChannelUser(i))
			if err != nil {
				log.Error("setup: a channel is left out: its user cannot be looked up, so no Apply of an add counts", "channel", cfg.Channels[i].Name, "err", err)
				a.ChannelLeftOut = true
				continue
			}
			a.Channels = append(a.Channels, add.Channel{Name: cfg.Channels[i].Name, Spool: spool.Dirs{Base: config.ChannelSpool(base, i), Name: spool.AddName}, Owners: ow})
		}
	}
	return a, nil
}

// addCmd is "pullgate add" (pullgate-add.service runs it, as root).
func addCmd(ctx context.Context, log *slog.Logger, args []string, configDir, stateDir, spoolDir string, euid uint32, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		return usageErr(stderr, "use: pullgate add (pullgate-add.service runs it, as root; it reads the requests in "+filepath.Join(configDir, add.DirName)+"); pullgate status --add shows its state")
	}
	log = log.With("step", "add")
	if euid != 0 {
		log.Error("pullgate add runs as root, from pullgate-add.service. Fix: systemctl start pullgate-add.service")
		return 77
	}
	a, err := adder(log, configDir, stateDir, spoolDir, euid, stdout, stderr)
	if err != nil {
		log.Error("config", "err", err)
		return 78
	}
	res, err := a.Run(ctx)
	return done(log, string(res), err)
}

// addStatus is "pullgate status --add".
func addStatus(log *slog.Logger, configDir, stateDir, spoolDir string, euid uint32, stdout, stderr io.Writer) int {
	a, err := adder(log, configDir, stateDir, spoolDir, euid, io.Discard, stderr)
	if err != nil {
		log.Error("config", "err", err)
		return 78
	}
	st, err := a.Load()
	if err != nil {
		log.Error("status", "err", err)
		return 1
	}
	_, _ = io.WriteString(stdout, a.Status(st))
	return 0
}
