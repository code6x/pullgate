package selfupdate

import (
	"context"
	"errors"

	"github.com/code6x/pullgate/internal/macos"
	"github.com/code6x/pullgate/internal/safedir"
)

// Launchd is Tasks with the launchd of macOS.
type Launchd struct {
	Agent macos.Job
	// Update is the job of the update; StartUpdate sets its Args. launchd
	// starts it at each boot, and again when it fails.
	Update macos.Job
}

// Check implements Tasks.
func (l Launchd) Check(ctx context.Context) error {
	if err := safedir.CheckFile(l.Agent.Path(), 0, false); err != nil {
		return err
	}
	loaded, err := l.Agent.Loaded(ctx)
	if err == nil && !loaded {
		err = errors.New("launchd does not have the job of the agent. Fix: run pullgate start on the Mac")
	}
	return err
}

// StartAgent implements Tasks. launchd starts a job that it has again by
// itself, so one that is loaded is left alone: a new start would end an
// agent that is about to say that it runs.
func (l Launchd) StartAgent(ctx context.Context) error {
	loaded, err := l.Agent.Loaded(ctx)
	if err != nil || loaded {
		return err
	}
	return l.Agent.Start(ctx)
}

// StopAgent implements Tasks. The file of the job stays: after a power cut
// here, the next boot starts the agent.
func (l Launchd) StopAgent(ctx context.Context) error { return l.Agent.Unload(ctx) }

// StartUpdate implements Tasks. A job of before is ended first.
func (l Launchd) StartUpdate(ctx context.Context, exe string) error {
	l.Update.Args = []string{exe, "update-install"}
	return l.Update.Start(ctx)
}

// RemoveUpdate implements Tasks. Its file goes first. Then launchd ends
// the job: this process itself, when it is the update.
func (l Launchd) RemoveUpdate(ctx context.Context) error {
	err := l.Update.Stop(ctx)
	if ctx.Err() != nil {
		return nil
	}
	return err
}
