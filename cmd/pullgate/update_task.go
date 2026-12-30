//go:build !linux

package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/selfupdate"
	"github.com/code6x/pullgate/internal/spool"
)

// newUpdater is /update on Windows and macOS. The agent looks, asks and
// stages the new binary; the update task ends it ("pullgate
// update-install").
// lc is nil when listener.toml cannot be read.
func newUpdater(root string, lc *config.Listener, log *slog.Logger, out io.Writer) *selfupdate.Updater {
	host, _ := os.Hostname()
	var u *selfupdate.Updater
	u = &selfupdate.Updater{
		Cfg:      lc,
		StateDir: filepath.Join(root, "state", spool.SelfName),
		Spool:    spool.Dirs{Base: filepath.Join(root, "spool"), Name: spool.SelfName},
		Bin:      binFile(root),
		Version:  version,
		Host:     host,
		Arch:     runtime.GOARCH,
		Log:      log,
		Out:      out,
		Counts:   passkey.Counts{Dir: filepath.Join(root, "state")},
		Level:    config.LevelSigned, // until Reload reads it
		// The approvers and the level as they are now, for each decision.
		// A listener.toml that cannot be read refuses every decision.
		Reload: func() (*config.Listener, string) {
			c, err := loadListener(root)
			if err != nil {
				log.Warn("listener.toml cannot be read again, so every decision on an update is refused", "err", err)
				return nil, config.LevelSigned
			}
			u.Base = c.Updates.TestServer
			level, errs := c.UpdateLevel(0)
			for _, e := range errs {
				log.Warn("update level", "err", e)
			}
			return c, level
		},
		ReadListener:    loadListener,
		PlatformUpdater: platformUpdater(root),
	}
	u.LockWait, u.StopWait, u.HealthWait, u.StayUp = time.Hour, time.Minute, 90*time.Second, 10*time.Second
	if lc != nil {
		u.Base = lc.Updates.TestServer
	}
	return u
}

// runUpdates takes the requests and decisions of /update, and looks for a
// new release once a day.
func runUpdates(ctx context.Context, u *selfupdate.Updater, log *slog.Logger) {
	daily := clock().Add(firstLook)
	for {
		wait := 2 * time.Second
		look := due(clock(), daily, dailyLook)
		if look {
			daily = clock().Add(dailyLook)
		}
		if look || u.HasWork() {
			if _, err := u.Run(ctx); err != nil && ctx.Err() == nil {
				log.Error("update", "err", err)
				wait = time.Minute
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// firstLook is how long after its start the agent first looks for a new
// release by itself.
const firstLook = 10 * time.Minute

const dailyLook = 24 * time.Hour

// due reports whether the time next has come. Both are times of the
// clock: the time that Go measures can stand still while the machine sleeps. A
// clock that was set back does not delay the next one.
func due(now, next time.Time, interval time.Duration) bool {
	return !now.Before(next) || next.Sub(now) > interval
}

func clock() time.Time { return time.Now().Round(0) }
