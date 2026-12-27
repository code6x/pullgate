package macos

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/state"
)

// AgentLabel is the launchd job of the agent.
const AgentLabel = "io.github.code6x.pullgate"

// UpdateLabel is the launchd job that ends an approved /update.
const UpdateLabel = AgentLabel + "-update"

// JobsDir is where launchd finds the jobs of the system.
const JobsDir = "/Library/LaunchDaemons"

// systemPath is the PATH of the jobs and of the tools of macOS.
const systemPath = "/usr/bin:/bin:/usr/sbin:/sbin"

// Job is one launchd job of root.
type Job struct {
	Label string
	Args  []string // the program, an absolute path, and its arguments
	Log   string   // the file of its output
	Tmp   string   // TMPDIR; /tmp is a symlink on macOS
	// KeepAlive starts it again whenever it ends; else only when it
	// fails.
	KeepAlive bool
}

// Path is the file of the job.
func (j Job) Path() string { return filepath.Join(JobsDir, j.Label+".plist") }

// Plist is the text of the file.
func (j Job) Plist() []byte {
	var b bytes.Buffer
	str := func(s string) string {
		var e bytes.Buffer
		_ = xml.EscapeText(&e, []byte(s))
		return "<string>" + e.String() + "</string>"
	}
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>` + str(j.Label) + `
	<key>ProgramArguments</key>
	<array>
`)
	for _, a := range j.Args {
		b.WriteString("\t\t" + str(a) + "\n")
	}
	keep := "<true/>"
	if !j.KeepAlive {
		keep = "<dict><key>SuccessfulExit</key><false/></dict>"
	}
	b.WriteString(`	</array>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key>` + str(systemPath) + `
		<key>TMPDIR</key>` + str(j.Tmp) + `
	</dict>
	<key>WorkingDirectory</key><string>/</string>
	<key>StandardOutPath</key>` + str(j.Log) + `
	<key>StandardErrorPath</key>` + str(j.Log) + `
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key>` + keep + `
	<key>ExitTimeOut</key><integer>60</integer>
</dict>
</plist>
`)
	return b.Bytes()
}

func launchctl(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/launchctl", args...) //nolint:gosec // the program of macOS, with fixed arguments and names of pullgate
	cmd.Env = []string{"PATH=" + systemPath}
	cmd.Dir = "/"
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("launchctl %s: %w: %.300s", args[0], err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// notFound is the exit code of launchctl print for a job that launchd does
// not have.
const notFound = 113

// Loaded reports whether launchd has the job. An error that does not say
// it is an error here.
func (j Job) Loaded(ctx context.Context) (bool, error) {
	_, err := launchctl(ctx, "print", "system/"+j.Label)
	var ee *exec.ExitError
	switch {
	case err == nil:
		return true, nil
	case ctx.Err() != nil:
		return false, ctx.Err()
	case errors.As(err, &ee) && ee.ExitCode() == notFound:
		return false, nil
	}
	return false, fmt.Errorf("ask launchd for the job %s: %w. Fix: try again, or restart the Mac", j.Label, err)
}

// Check checks the file of the job: root's, not writable by others, and
// with the text that this pullgate writes.
func (j Job) Check() error {
	fix := "run pullgate start"
	if err := safedir.CheckFile(j.Path(), 0, false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("the launchd job %s does not exist, so pullgate does not start at boot. Fix: %s", j.Path(), fix)
		}
		return err
	}
	b, err := os.ReadFile(j.Path())
	if err != nil {
		return err
	}
	if !bytes.Equal(b, j.Plist()) {
		return fmt.Errorf("the launchd job %s is not the one of this pullgate. Fix: %s", j.Path(), fix)
	}
	return nil
}

// Start writes the file of the job and loads it: launchd starts it now
// and at each boot. A job that is loaded is stopped first, so the new
// file counts.
func (j Job) Start(ctx context.Context) error {
	if err := safedir.CheckParents(JobsDir, 0); err != nil {
		return err
	}
	if err := j.Unload(ctx); err != nil {
		return err
	}
	if err := state.WriteFileAtomic(j.Path(), j.Plist(), 0o644); err != nil {
		return fmt.Errorf("write the launchd job: %w", err)
	}
	// "launchctl disable" stays over a boot, and bootstrap then fails.
	if _, err := launchctl(ctx, "enable", "system/"+j.Label); err != nil {
		return err
	}
	// launchd can still clean up after the job that ended.
	var err error
	for range 20 {
		if _, err = launchctl(ctx, "bootstrap", "system", j.Path()); err == nil {
			return nil
		}
		if !sleep(ctx, 500*time.Millisecond) {
			break
		}
	}
	return fmt.Errorf("start the launchd job: %w", err)
}

// Stop ends the job, and removes its file: it does not start at boot.
func (j Job) Stop(ctx context.Context) error {
	// The file first: when this is cut off, the job does not come back at
	// the next boot.
	if err := os.Remove(j.Path()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return j.Unload(ctx)
}

// Unload takes the job out of launchd, and waits until it is gone. Its file
// stays, so launchd starts it at the next boot.
func (j Job) Unload(ctx context.Context) error {
	var err error
	for i := range 180 {
		if loaded, lerr := j.Loaded(ctx); lerr != nil || !loaded {
			return lerr
		}
		if i%20 == 0 {
			_, err = launchctl(ctx, "bootout", "system/"+j.Label)
		}
		if !sleep(ctx, 500*time.Millisecond) {
			return ctx.Err()
		}
	}
	return errors.Join(fmt.Errorf("the launchd job %s did not stop", j.Label), err)
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
