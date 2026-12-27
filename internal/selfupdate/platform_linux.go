package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/source"
	"github.com/code6x/pullgate/internal/state"
)

// PlatformUpdater is empty on Linux.
type PlatformUpdater struct{}

// waitForLock: pullgate update runs alone in its unit, so it waits.
const waitForLock = true

// lockRun keeps another pullgate update out until this one ends, also while it
// does not hold the lock of the updates (offLock).
func (u *Updater) lockRun() (*os.File, error) {
	d := state.Dir{Path: filepath.Join(filepath.Dir(u.StateDir), state.UpdateRun)}
	if err := os.Mkdir(d.Path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("make %s: %w. Fix: check that root can write %s", d.Path, err, u.StateDir)
	}
	return d.Lock(true)
}

// The parts of the messages that differ between the systems.
const (
	logHint   = " See the journal: <code>journalctl -u pullgate-update.service</code>"
	devFix    = "Install a release with <code>install.sh</code> (README, section Install)."
	applyLine = "The SHA-256 and the build attestation passed. Apply installs only this file, after the same checks again, then the units of the new version, and restarts them."
)

// cutOffFix is the end of the message of cutOff.
func cutOffFix(version string) string {
	return "The units may be the old ones or the new ones. Check the host: " + message.Code("systemctl status 'pullgate-*'") +
		". Fix: run " + message.Code("install.sh --version "+version) + " as root, or send <code>/update</code>."
}

// stillInstalling is false: the lock is free, so no update runs.
func (u *Updater) stillInstalling(context.Context, *InProgress) bool { return false }

func (u *Updater) checkRelease(ctx context.Context) found {
	notesFile := filepath.Join(u.tmpDir(), "notes.md")
	_ = os.Remove(notesFile)
	defer func() { _ = os.Remove(notesFile) }()
	var f found
	// The release source finds the newest release and gets its files
	// (DESIGN.md section 31); install.sh checks them and downloads
	// nothing.
	ver, dir, err := u.getRelease(ctx, source.Latest)
	if dir != "" {
		defer func() { _ = os.RemoveAll(dir) }()
	}
	f.Version = ver
	if err != nil {
		f.Err, f.Reason = err, plugin.CleanReason(err.Error())
		return f
	}
	if dir == "" {
		f.Upto = true
		return f
	}
	// The installed pullgate checks the attestation of the new release
	// (DESIGN.md sections 15 and 29): the old version checks the new one.
	args := []string{"--check-only", "--from-dir", dir, "--version", ver, "--bin-dir", filepath.Dir(u.Bin), "--notes-out", notesFile, "--verify-with-installed"}
	if u.Cfg.Updates.GH != "" {
		args = append(args, "--gh", u.Cfg.Updates.GH)
	}
	tell, reason, err := u.script(ctx, args...)
	if v := tell["version"]; len(v) == 2 && ValidVersion(v[0]) {
		f.Version, f.Security = v[0], v[1] == "security"
	}
	_, f.Fetched = tell["fetched"]
	_, f.Unproven = tell["attestation-failed"]
	if err != nil {
		f.Err, f.Reason = err, reason
		return f
	}
	if _, ok := tell["up-to-date"]; ok {
		f.Upto = true
		return f
	}
	c := tell["checked"]
	if len(c) != 3 || c[0] != f.Version || !sha256RE.MatchString(c[1]) {
		f.Err, f.Reason = errors.New("install.sh --check-only gave no result"), "install.sh gave no result. This is a bug in pullgate"
		return f
	}
	f.Checked, f.SHA256 = true, c[1]
	if !newer(f.Version, u.Version) {
		f.Checked, f.Upto = false, true
		return f
	}
	// The notes: only from the file that install.sh wrote after every
	// check passed, never from the release body (code6x/pullgate#70).
	if n := tell["notes"]; len(n) == 1 && n[0] == f.Version {
		if text, ok := readNotes(notesFile); ok {
			if nt, ok := parseNotes(text, u.Version, f.Version); ok {
				f.Notes, f.Security = nt.Lines, nt.Security
				u.Log.Info("release notes read from the checked tarball", "version", f.Version, "lines", len(nt.Lines), "security", nt.Security)
			} else {
				u.Log.Info("CHANGELOG.md of the checked tarball has no section for the new version; no notes", "version", f.Version)
			}
		}
	}
	return f
}

// readNotes reads the notes file that install.sh wrote: a regular file,
// at most NotesFile bytes. Anything else is no notes.
func readNotes(p string) (string, bool) {
	fh, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0) //nolint:gosec // root's own notes file in _update/tmp (0700)
	if err != nil {
		return "", false
	}
	defer func() { _ = fh.Close() }()
	if fi, err := fh.Stat(); err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	b, err := io.ReadAll(io.LimitReader(fh, NotesFile+1))
	if err != nil || len(b) > NotesFile || !utf8.Valid(b) {
		return "", false
	}
	return string(b), true
}

// script runs the built-in install.sh with args. It returns the
// "@pullgate WORD VALUES" lines by WORD, and the reason of a failure: the
// last line of install.sh, without "pullgate: " and "(exit 1)".
func (u *Updater) script(parent context.Context, args ...string) (map[string][]string, string, error) {
	ctx, cancel := context.WithTimeout(parent, scriptTimeout)
	defer cancel()
	out := u.Out
	if out == nil {
		out = io.Discard
	}
	stdout := &capBuf{max: maxOutput, w: out}
	stderr := &capBuf{max: maxOutput, w: out}
	tmp := u.tmpDir()
	cmd := command(ctx, u.Path, []string{"TMPDIR=" + tmp, "HOME=" + tmp}, "/bin/sh", append([]string{"-c", u.Script, "install.sh"}, args...)...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	tell := map[string][]string{}
	for line := range strings.SplitSeq(string(stdout.b), "\n") {
		if rest, ok := strings.CutPrefix(line, "@pullgate "); ok {
			f := strings.Fields(rest)
			if len(f) > 0 {
				tell[f[0]] = f[1:]
			}
		}
	}
	if err == nil {
		return tell, "", nil
	}
	reason := "install.sh failed: " + err.Error()
	if ctx.Err() != nil {
		reason = "install.sh ran longer than " + scriptTimeout.String()
	}
	lines := strings.Split(strings.TrimSpace(string(stderr.b)), "\n")
	if last := strings.TrimSpace(lines[len(lines)-1]); strings.HasPrefix(last, "pullgate: ") {
		last = strings.TrimPrefix(last, "pullgate: ")
		last = strings.TrimSuffix(last, " (exit 1)")
		last = strings.TrimSuffix(last, "; nothing was installed")
		reason = last
	}
	return tell, reason, fmt.Errorf("install.sh %s: %w", strings.Join(args, " "), err)
}

func (u *Updater) tarball(v string) string { return "pullgate_" + v + "_linux_" + u.Arch + ".tar.gz" }

var sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// errCrash is what a step returns after Crash said so.
var errCrash = errors.New("crash (test)")

func (u *Updater) crash(step string) bool { return u.Crash != nil && u.Crash(step) }
