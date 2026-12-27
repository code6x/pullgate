package selfupdate

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/code6x/pullgate/internal/message"
)

// The parts of the messages that differ between the systems. The owner
// reads them in the chat, so each message has the full reason.
const (
	logHint   = ""
	devFix    = "Install a release with <code>install-macos.sh</code> (README, section macOS)."
	applyLine = "The SHA-256 and the build attestation passed. Apply installs only this file, after the same checks again, and restarts the agent. The old pullgate comes back when the new one or its listener does not stay up."
)

// The names and words of the shared code (install_task.go). Every user of
// the Mac may run the binary, as the listener does.
const (
	binName   = "pullgate"
	binMode   = 0o755
	newName   = "new"
	oldName   = "pullgate-update"
	installer = "install-macos.sh"
	machine   = "Mac"
)

// osVersion is the version of macOS; "" when macOS does not say it.
var osVersion = func() string {
	v, _ := unix.Sysctl("kern.osproductversion")
	return v
}

// ghTooNew says whether the GitHub CLI does not run on the macOS v: on
// 10.15 and 11. A version that is not clear is no old one.
func ghTooNew(v string) bool {
	major, _, _ := strings.Cut(v, ".")
	n, err := strconv.Atoi(major)
	return err == nil && n < 12
}

// byHand is how to install a version without /update.
func byHand(version string) string {
	if ghTooNew(osVersion()) {
		return "check it on another computer, then run " + message.Code("sudo sh install-macos.sh --version "+version+" --sha256 THE_SHA256") + " on the Mac (README, \"An old macOS\")"
	}
	return "run " + message.Code("sudo sh install-macos.sh --version "+version) + " on the Mac"
}

func cutOffFix(version string) string {
	return "Fix: send <code>/update</code>, or " + byHand(version) + "."
}

// noGH is the error of a GitHub CLI that cannot be used: the script is the
// way then.
func noGH(err error, installed string) error {
	if ghTooNew(osVersion()) {
		return fmt.Errorf("%w: GitHub CLI does not run on macOS 10.15 and 11. Fix: use install-macos.sh with --sha256 (README, \"An old macOS\")", errByHand)
	}
	return fmt.Errorf("%w: %w. Fix: run install-macos.sh --version %s, which keeps a checked gh, or set gh in [updates] of listener.toml", errByHand, err, installed)
}

func (u *Updater) tarball(v string) string { return "pullgate_" + v + "_darwin_" + u.Arch + ".tar.gz" }

// gh is the GitHub CLI that checks a release: [updates] gh, or the one
// that install-macos.sh keeps. Never one of the PATH or of Homebrew, which
// a user who is not root can change.
func (u *Updater) gh() string {
	if u.Cfg != nil && u.Cfg.Updates.GH != "" {
		return u.Cfg.Updates.GH
	}
	return filepath.Join(u.Root, "bin", "gh")
}
