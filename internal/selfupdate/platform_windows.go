package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/verify/verifygh"
	"github.com/code6x/pullgate/internal/winsecure"
)

// The parts of the messages that differ between the systems. The agent
// has no journal: each message has the full reason.
const (
	logHint   = ""
	devFix    = "Install a release with <code>install.ps1</code> (README, section Windows)."
	applyLine = "The SHA-256 and the build attestation passed. Apply installs only this file, after the same checks again, and restarts the pullgate task. The old pullgate.exe comes back when the new one does not start."
)

// The names and words of the shared code (install_task.go).
const (
	binName   = "pullgate.exe"
	binMode   = 0o700
	newName   = "new.exe"
	oldName   = "pullgate-update.exe"
	installer = "install.ps1"
	machine   = "PC"
)

// byHand is how to install a version without /update.
func byHand(version string) string {
	return "run " + message.Code("install.ps1 -Version "+version) + " on the PC as an administrator"
}

// noGH is the error of a GitHub CLI that cannot be used.
func noGH(err error, _ string) error {
	return fmt.Errorf("no GitHub CLI that can check a release: %w. Fix: install GitHub CLI 2.93.0 or newer for all users in Program Files", err)
}

func cutOffFix(version string) string {
	return "Fix: send <code>/update</code>, or " + byHand(version) + "."
}

func mkdirPrivate(p string) error { return winsecure.Mkdir(p) }

// readPrivate reads a file that only SYSTEM and Administrators can
// change. It checks the file that it opened, never follows a reparse
// point, and refuses a second name (a hard link).
func readPrivate(p string) ([]byte, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|int(windows.O_FILE_FLAG_OPEN_REPARSE_POINT), 0) //nolint:gosec // checked through the handle
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if err := winsecure.CheckFileHandle(f); err != nil {
		return nil, fmt.Errorf("check %s: %w. Fix: only SYSTEM and Administrators may have access to it", p, err)
	}
	return io.ReadAll(f)
}

func writePrivate(p string, b []byte) error {
	f, err := winsecure.CreateExclusive(p)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	return errors.Join(err, f.Close())
}

// ensure makes the state folder and the spool of the updates, with access
// for SYSTEM and Administrators only.
func (u *Updater) ensure() error {
	if err := winsecure.CheckManaged(u.Root, filepath.Dir(u.StateDir), true); err != nil {
		return err
	}
	for _, p := range []string{u.StateDir, u.tmpDir()} {
		if err := winsecure.Mkdir(p); err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return err
		}
		if err := winsecure.Check(p, true); err != nil {
			return err
		}
	}
	return u.Spool.Ensure(u.UID, u.Owners)
}

func (u *Updater) tarball(v string) string { return "pullgate_" + v + "_windows_" + u.Arch + ".tar.gz" }

// gh is the GitHub CLI that checks a release: [updates] gh, or the one in
// Program Files.
func (u *Updater) gh() string {
	if u.Cfg != nil && u.Cfg.Updates.GH != "" {
		return u.Cfg.Updates.GH
	}
	return verifygh.DefaultGH
}

// run runs a program of pullgate with an empty environment, at most
// runTimeout, and returns its standard output, at most max bytes.
func (u *Updater) run(parent context.Context, max int, file string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, runTimeout)
	defer cancel()
	sys, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, file, args...) //nolint:gosec // the installed binary, or one whose attestation is checked
	cmd.Env = []string{"SystemRoot=" + sys, "PATH=" + filepath.Join(sys, "System32")}
	cmd.Dir = u.StateDir
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	cmd.WaitDelay = 5 * time.Second
	out := &capBuf{max: max}
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	if out.cut {
		return "", fmt.Errorf("%s %s printed more than %d bytes", filepath.Base(file), args[0], max)
	}
	return string(out.b), nil
}

// binVersion runs FILE version, and returns what it printed, on one line.
func (u *Updater) binVersion(ctx context.Context, file string) (string, error) {
	out, err := u.run(ctx, 256, file, "version")
	return strings.TrimSpace(out), err
}
