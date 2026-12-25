package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gate"
	"github.com/code6x/pullgate/internal/listener"
	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/selfupdate"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/telegram"
	"github.com/code6x/pullgate/internal/winsecure"
)

func loadListener(root string) (*config.Listener, error) {
	if err := winsecure.Check(root, true); err != nil {
		return nil, err
	}
	c, err := config.LoadListener(filepath.Join(root, "listener.toml"), 0)
	if err != nil {
		return nil, err
	}
	if c.SpoolDir != filepath.Join(root, "spool") ||
		c.StateFile != filepath.Join(root, "listener-state.json") ||
		c.TokenFile != filepath.Join(root, "bot-token.dpapi") {
		return nil, errors.New("unsupported listener path. Fix: remove custom spool_dir, state_file and token_file settings")
	}
	return c, nil
}

func agent(ctx context.Context, root string, log *slog.Logger, out io.Writer) error {
	git, err := gitExecutable()
	if err != nil {
		return err
	}
	return runAgent(ctx, root, git, log, out)
}

func runAgent(ctx context.Context, root, git string, log *slog.Logger, out io.Writer) error {
	lock, err := (state.Dir{Path: root}).Lock(false)
	if err != nil {
		return fmt.Errorf("start agent: %w. Fix: check that a single pullgate task is running", err)
	}
	defer func() { _ = lock.Close() }()
	c, err := loadListener(root)
	if err != nil {
		return err
	}
	token, err := c.ReadToken(0)
	if err != nil {
		return err
	}
	l := &listener.Listener{Cfg: c, Log: log, TG: telegram.New(c.APIURL, token), Windows: true}
	if err := winsecure.Check(c.StateFile, false); err != nil && !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return err
	}
	if err := l.Load(); err != nil {
		return err
	}
	var gates []*gate.Env
	seen := make(map[string]bool)
	for _, name := range c.Instances {
		if seen[name] {
			return fmt.Errorf("duplicate instance %q. Fix: list each instance once in listener.toml", name)
		}
		seen[name] = true
		e, err := loadGate(root, name, git, true, log, out)
		if err != nil {
			return err
		}
		if err := e.Spool.Ensure(e.UID, e.Owners); err != nil {
			return err
		}
		e.Doctor = func(_ context.Context) string {
			if _, err := loadGate(root, name, git, true, log, io.Discard); err != nil {
				return "FAIL: check the protected instance config and script on the host with pullgate doctor."
			}
			if c := e.Cfg.Commands; len(c.Check) > 0 || len(c.Summary) > 0 {
				a, err := winsecure.NewAccount()
				if err == nil {
					err = a.Close()
				}
				if err != nil {
					log.Error("the account of check and summary", "instance", name, "err", err)
					return "FAIL: Windows does not give the one-time account of check and summary, so these scripts do not run. A commit is not asked when check or summary_required is set. The log of the agent on the host says why."
				}
			}
			return "OK: the instance config and PowerShell scripts pass the ACL checks."
		}
		gates = append(gates, e)
	}
	gate.CleanSandboxes(log)
	u := newUpdater(root, c, log, out)
	// The setup is complete. The update task of an older pullgate waits
	// for this (DESIGN.md, "Windows", "/update").
	if err := u.AgentStarted(); err != nil {
		log.Error("the update task cannot see that this agent runs", "err", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	for _, e := range gates {
		wg.Go(func() { runInstance(ctx, e) })
	}
	wg.Go(func() { runUpdates(ctx, u, log) })
	return l.Run(ctx)
}

// newUpdater is /update on Windows. The agent looks, asks and stages the
// new pullgate.exe; the update task ends it ("pullgate update-install").
// lc is nil when listener.toml cannot be read.
func newUpdater(root string, lc *config.Listener, log *slog.Logger, out io.Writer) *selfupdate.Updater {
	host, _ := os.Hostname()
	var u *selfupdate.Updater
	u = &selfupdate.Updater{
		Cfg:      lc,
		StateDir: filepath.Join(root, "state", spool.SelfName),
		Spool:    spool.Dirs{Base: filepath.Join(root, "spool"), Name: spool.SelfName},
		Bin:      filepath.Join(root, "pullgate.exe"),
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
		PlatformUpdater: selfupdate.PlatformUpdater{
			Root: root, Tasks: selfupdate.Schtasks{},
			LockWait: time.Hour, StopWait: time.Minute, HealthWait: 90 * time.Second, StayUp: 10 * time.Second,
		},
	}
	if lc != nil {
		u.Base = lc.Updates.TestServer
	}
	return u
}

// runUpdates takes the requests and decisions of /update, and looks for a
// new release once a day.
func runUpdates(ctx context.Context, u *selfupdate.Updater, log *slog.Logger) {
	daily := time.Now().Add(firstLook)
	for {
		wait := 2 * time.Second
		look := time.Now().After(daily)
		if look {
			daily = time.Now().Add(24 * time.Hour)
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

// updateInstall is "pullgate update-install": the update task runs it
// from the copy of the old pullgate.exe.
func updateInstall(ctx context.Context, root string, log *slog.Logger, out io.Writer) error {
	c, err := loadListener(root)
	if err != nil {
		log.Error("listener.toml", "err", err) // FinishUpdate then installs nothing
	}
	u := newUpdater(root, c, log, out)
	// Again while it fails: maybe no agent runs that could start this task
	// again. The task may run for 3 hours, and one try takes about one.
	for end := time.Now().Add(90 * time.Minute); ; {
		res, err := u.FinishUpdate(ctx)
		log.Info("update-install", "result", string(res), "err", err)
		if err == nil || time.Now().After(end) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(5 * time.Minute):
		}
	}
}

func runInstance(ctx context.Context, e *gate.Env) {
	poll := time.NewTicker(2 * time.Second)
	defer poll.Stop()
	var next time.Time
	for ctx.Err() == nil {
		entries, err := os.ReadDir(e.Spool.Inbox())
		if err != nil {
			e.Log.Error("read approval inbox", "err", err)
		} else if len(entries) > 0 {
			if _, err := e.Apply(ctx); err != nil {
				e.Log.Error("apply", "err", err)
			}
		}
		if time.Now().After(next) || e.Spool.HasCheck() {
			if _, err := e.Run(ctx); err != nil {
				e.Log.Error("run", "err", err)
			}
			next = time.Now().Add(checkInterval)
		}
		select {
		case <-ctx.Done():
		case <-poll.C:
		}
	}
}
