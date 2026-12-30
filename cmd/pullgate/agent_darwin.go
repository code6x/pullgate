package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gate"
	"github.com/code6x/pullgate/internal/listener"
	"github.com/code6x/pullgate/internal/macos"
	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/selfupdate"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/telegram"
)

const (
	fetchInterval = time.Minute     // between two fetches of an instance
	pollInterval  = 2 * time.Second // between two looks at the spool
	// The wait before the listener starts again: it doubles from the
	// first to the second.
	minRestart, maxRestart = 5 * time.Second, time.Minute
)

// agent runs every instance and the listener until ctx ends (DESIGN.md,
// "macOS", "The service"). launchd starts it as root.
func agent(ctx context.Context, root string, log *slog.Logger, out io.Writer) error {
	if err := safedir.CheckParents(root, 0); err != nil {
		return err
	}
	lock, err := (state.Dir{Path: root}).Lock(false)
	if err != nil {
		return fmt.Errorf("start the agent: %w. Fix: let only launchd start it (pullgate start)", err)
	}
	defer func() { _ = lock.Close() }()
	if err := initialize(root); err != nil {
		return err
	}
	lc, err := loadListener(root)
	if err != nil {
		return err
	}
	token, err := lc.ReadToken(0)
	if err != nil {
		return err
	}
	owners, err := gate.ResolveOwners(lc.Updates.ListenerUser)
	if err != nil {
		return err
	}
	if err := listenerDir(filepath.Dir(lc.StateFile), owners); err != nil {
		return err
	}
	// Every instance must load at the start: then its spool is there
	// before the listener looks for it.
	for _, name := range lc.Instances {
		e, err := loadGate(root, name, lc, log, out)
		if err != nil {
			return err
		}
		if err := e.Spool.Ensure(e.UID, e.Owners); err != nil {
			return err
		}
	}
	u := newUpdater(root, lc, log, out)
	u.Owners = owners
	// The setup is complete, and the spool of /update is there before the
	// listener looks for it. The update job of an older pullgate waits for
	// this file (DESIGN.md, "macOS", "`/update`").
	if err := u.AgentStarted(); err != nil {
		log.Error("/update does not work, and an update job cannot see that this agent runs", "err", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	var sl sleeps
	wg.Go(func() { sl.watch(ctx) })
	for _, name := range lc.Instances {
		wg.Go(func() { runInstance(ctx, root, name, lc, sl.at, log, out) })
	}
	wg.Go(func() { runListener(ctx, root, token, owners, log, out) })
	wg.Go(func() { runUpdates(ctx, u, log) })
	log.Info("the agent runs", "version", version, "instances", lc.Instances)
	for {
		if f, ok := out.(*os.File); ok {
			if err := macos.CapLog(f, logFile(root), macos.MaxLog); err != nil {
				log.Warn("cut the log", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Minute):
		}
	}
}

// listenerDir makes the state folder of the listener, which only its user
// can use.
func listenerDir(p string, o spool.Owners) error {
	if err := os.Mkdir(p, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0) //nolint:gosec // a folder in the checked root
	if err != nil {
		return fmt.Errorf("the state folder of the listener: %w. Fix: remove %s", err, p)
	}
	defer func() { _ = f.Close() }()
	return spool.FixMode(f, o.ListenerUID, o.ListenerGID, 0o700)
}

// sleeps keeps when the Mac slept.
type sleeps struct {
	mu    sync.Mutex
	last  time.Time
	spans [][2]time.Time
}

// look notes a sleep since the last look: the time of the clock went on by
// a minute more than the time that Go measures, which stands still in a
// sleep.
func (s *sleeps) look(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if from, to := s.last.Round(0), now.Round(0); !s.last.IsZero() && to.Sub(from)-now.Sub(s.last) > time.Minute {
		s.add(from, to)
	}
	s.last = now
}

func (s *sleeps) add(from, to time.Time) {
	s.spans = append(s.spans, [2]time.Time{from, to})
	if n := len(s.spans); n > 1000 { // a Mac that naps many times a day
		s.spans = s.spans[n-1000:]
	}
}

// at says whether the Mac slept at t.
func (s *sleeps) at(t time.Time) bool {
	s.look(time.Now())
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.spans, func(p [2]time.Time) bool { return !t.Before(p[0]) && !t.After(p[1]) })
}

// watch looks every few seconds until ctx ends.
func (s *sleeps) watch(ctx context.Context) {
	for ctx.Err() == nil {
		s.look(time.Now())
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
}

// runInstance takes the decisions and the requests of one instance, and
// fetches once a minute. It reads the config again each time, as the
// timer and the path unit do on Linux.
func runInstance(ctx context.Context, root, name string, lc *config.Listener, asleep func(time.Time) bool, log *slog.Logger, out io.Writer) {
	log = log.With("instance", name)
	files := spool.Dirs{Base: filepath.Join(root, "spool"), Name: name}
	auto := state.Dir{Path: filepath.Join(root, "state", name)}.AutoFile()
	var next time.Time
	for ctx.Err() == nil {
		wait := pollInterval
		_, autoErr := os.Lstat(auto)
		decided := files.HasInbox() || autoErr == nil
		if fetch := due(clock(), next, fetchInterval) || files.HasCheck(); decided || fetch {
			if fetch {
				next = clock().Add(fetchInterval)
			}
			if err := step(ctx, root, name, lc, log, out, asleep, decided, fetch); err != nil {
				if ctx.Err() == nil {
					log.Error("the instance", "err", err)
				}
				wait = 10 * time.Second // not again and again for the same file
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

func step(ctx context.Context, root, name string, lc *config.Listener, log *slog.Logger, out io.Writer, asleep func(time.Time) bool, decided, fetch bool) error {
	e, err := loadGate(root, name, lc, log, out)
	if err != nil {
		return err
	}
	e.Asleep = asleep
	if decided {
		if _, err := e.Apply(ctx); err != nil {
			return fmt.Errorf("apply: %w", err)
		}
	}
	if fetch {
		e.Doctor = func(ctx context.Context) string { return publicDoctor(ctx, root, name) }
		if _, err := e.Run(ctx); err != nil {
			return fmt.Errorf("run: %w", err)
		}
	}
	return nil
}

// runListener keeps "pullgate listen" running as the listener's user.
func runListener(ctx context.Context, root, token string, o spool.Owners, log *slog.Logger, out io.Writer) {
	wait := minRestart
	for {
		started := time.Now()
		err := startListener(ctx, root, token, o, out)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > maxRestart {
			wait = minRestart
		}
		log.Error("the listener ended; it starts again", "err", err, "in", wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, maxRestart)
	}
}

// platformUpdater is what /update needs of macOS. The jobs are those of
// this version.
func platformUpdater(root string) selfupdate.PlatformUpdater {
	return selfupdate.PlatformUpdater{
		Root: root, Tasks: selfupdate.Launchd{Agent: agentJob(root), Update: updateJob(root)},
		// The agent runs on when its listener ends again and again, but
		// then nobody can approve.
		Healthy: func(ctx context.Context) error { return listenerSettles(ctx, listenerNow(root), 10*time.Second) },
	}
}

func updateJob(root string) macos.Job {
	return macos.Job{Label: macos.UpdateLabel, Log: logFile(root), Tmp: filepath.Join(root, "tmp")}
}

// updateInstall is "pullgate update-install": the update job runs it from
// the copy of the old binary. It tries again until the update is over, or
// launchd ends the job; launchd starts it again when it fails.
func updateInstall(ctx context.Context, root string, log *slog.Logger, out io.Writer) error {
	for {
		res, err := finishUpdate(ctx, root, log, out)
		log.Info("update-install", "result", string(res), "err", err)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(5 * time.Minute):
		}
	}
}

func finishUpdate(ctx context.Context, root string, log *slog.Logger, out io.Writer) (selfupdate.Result, error) {
	// Not checkProgram: the way back also works with no program there.
	if err := safedir.CheckParents(filepath.Dir(binFile(root)), 0); err != nil {
		return "", err
	}
	listenerUser := config.DefaultListenerUser
	lc, err := loadListener(root)
	if err != nil {
		log.Error("listener.toml", "err", err) // FinishUpdate then installs nothing
	} else {
		listenerUser = lc.Updates.ListenerUser
	}
	u := newUpdater(root, lc, log, out)
	if u.Owners, err = gate.ResolveOwners(listenerUser); err != nil {
		return "", err
	}
	return u.FinishUpdate(ctx)
}

// startListener runs the listener once. It has no right of root: its own
// user and group only, a clean environment, and no open file but its
// pipes. The token goes through the pipe, which stays open: the listener
// ends when it closes. It stays in the process group of the agent, which
// launchd ends with the job.
func startListener(ctx context.Context, root, token string, o spool.Owners, out io.Writer) error {
	cmd := exec.CommandContext(ctx, binFile(root), "listen") //nolint:gosec // the installed pullgate
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(o.ListenerUID), Gid: uint32(o.ListenerGID), Groups: []uint32{}}} //nolint:gosec // checked ids
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	// Not the log itself: the listener could empty it.
	w := struct{ io.Writer }{out}
	cmd.Stdout, cmd.Stderr = w, w
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start the listener: %w", err)
	}
	_, werr := io.WriteString(in, token+"\n")
	err = cmd.Wait() // closes the pipe
	return errors.Join(err, werr)
}

// listen is "pullgate listen": the Telegram listener, as its own user. It
// reads the token from in, and ends when in closes: then the agent is
// gone.
func listen(ctx context.Context, root string, in io.Reader, log *slog.Logger) error {
	if os.Geteuid() == 0 {
		return errors.New("the listener must not run as root (rule 4). Fix: let the agent start it")
	}
	c, err := loadListener(root)
	if err != nil {
		return err
	}
	r := bufio.NewReaderSize(in, 4096)
	line, err := r.ReadSlice('\n')
	if err != nil {
		return errors.New("no bot token came through the pipe. Fix: let the agent start pullgate listen")
	}
	token := string(bytes.TrimSpace(line))
	if token == "" || strings.ContainsAny(token, " /\t") {
		return errors.New("the bot token is not valid. Fix: put the token of BotFather in " + filepath.Join(root, "bot-token"))
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, r)
		cancel()
	}()
	l := &listener.Listener{Cfg: c, TG: telegram.New(c.APIURL, token), Log: log.With("step", "listen"), MacOS: true}
	if err := l.Load(); err != nil {
		return err
	}
	l.Log.Info("listening", "instances", c.Instances)
	return l.Run(ctx)
}
