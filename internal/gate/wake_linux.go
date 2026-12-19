package gate

import (
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
)

// Wake is "pullgate channel-wake" (DESIGN.md section 30, "More than one
// channel"): it starts the unit that takes the files of a channel after
// the first. The path units watch only the first channel's spool (each
// watched path costs systemd an inotify instance, and a host has a
// limited number of them), so pullgate-channel-wake.timer runs this every
// few seconds. For each instance and each such channel: a decision in
// the inbox starts pullgate-apply@NAME.service, a request in check
// starts pullgate-run@NAME.service, and in the update spool either one
// starts pullgate-update.service. It reads only the names of files;
// the units check each file. start starts a unit without waiting.
func Wake(configDir, spoolDir string, uid uint32, start func(unit string) error, log *slog.Logger) error {
	lc, err := config.LoadListenerForUpdate(filepath.Join(configDir, "listener.toml"), uid)
	if err != nil {
		return err
	}
	if len(lc.Channels) < 2 {
		return nil
	}
	names, err := config.InstanceNames(configDir)
	if err != nil {
		return err
	}
	for _, n := range lc.Instances {
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	units := map[string]bool{}
	for i := 1; i < len(lc.Channels); i++ {
		base := config.ChannelSpool(spoolDir, i)
		for _, n := range names {
			d := spool.Dirs{Base: base, Name: n}
			if d.HasInbox() {
				units["pullgate-apply@"+n+".service"] = true
			}
			if d.HasCheck() {
				units["pullgate-run@"+n+".service"] = true
			}
		}
		u := spool.Dirs{Base: base, Name: spool.SelfName}
		if u.HasInbox() || u.HasCheck() {
			units["pullgate-update.service"] = true
		}
		rb := spool.Dirs{Base: base, Name: spool.RebootName}
		if rb.HasInbox() || rb.HasCheck() {
			units["pullgate-reboot.service"] = true
		}
		ad := spool.Dirs{Base: base, Name: spool.AddName}
		if ad.HasInbox() || ad.HasCheck() {
			units["pullgate-add.service"] = true
		}
	}
	var failed []string
	for _, unit := range slices.Sorted(maps.Keys(units)) {
		if err := start(unit); err != nil {
			log.Error("start a unit for a channel's files", "unit", unit, "err", err)
			failed = append(failed, unit)
			continue
		}
		log.Info("started for a channel's files", "unit", unit)
	}
	if len(failed) > 0 {
		return fmt.Errorf("%d units did not start: %v. Fix: see journalctl -u for each", len(failed), failed)
	}
	return nil
}
