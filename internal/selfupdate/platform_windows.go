package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/windows"

	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/source"
	"github.com/code6x/pullgate/internal/verify"
	"github.com/code6x/pullgate/internal/verify/verifygh"
	"github.com/code6x/pullgate/internal/winsecure"
)

// PlatformUpdater is what an update needs only on Windows.
type PlatformUpdater struct {
	Root  string // %ProgramData%\pullgate
	Tasks Tasks
	// LockWait is how long the update task waits for a running apply,
	// StopWait for the agent to end, HealthWait for the new agent to
	// start; it must then run for StayUp.
	LockWait, StopWait, HealthWait, StayUp time.Duration

	// seen is when this process first saw the update in progress with
	// the lock free (stillInstalling).
	seen time.Time
}

// waitForLock: the agent never waits for the update task, which holds the
// lock until the update ends.
const waitForLock = false

// The parts of the messages that differ between the systems. The agent
// has no journal: each message has the full reason.
const (
	logHint   = ""
	devFix    = "Install a release with <code>install.ps1</code> (README, section Windows)."
	applyLine = "The SHA-256 and the build attestation passed. Apply installs only this file, after the same checks again, and restarts the pullgate task. The old pullgate.exe comes back when the new one does not start."
)

// handOverTime is how long the update task may take to start and take the
// lock, also after a boot, before the update counts as cut off.
const handOverTime = 5 * time.Minute

// maxExe is the largest pullgate.exe in an archive.
const maxExe = 128 << 20

func cutOffFix(version string) string {
	return "Fix: send <code>/update</code>, or run " + message.Code("install.ps1 -Version "+version) + " on the PC as an administrator."
}

// stillInstalling: an update is in the state while the lock is free. The
// update task starts in a moment (also after a boot), so it counts as cut
// off only when it did not come for handOverTime. When pullgate.exe may be
// the new one, that is no end: the update task starts again, to judge it
// or to put the old one back.
func (u *Updater) stillInstalling(ctx context.Context, ip *InProgress) bool {
	if u.seen.IsZero() {
		u.seen = u.now()
	}
	if d := u.now().Sub(u.seen); d >= 0 && d < handOverTime {
		return true
	}
	u.seen = time.Time{}
	if ip.Phase != phaseSwap && ip.Phase != phaseBack {
		return false
	}
	if _, err := readSum(u.oldExe(), ip.OldSHA256); err != nil {
		u.Log.Error("the copy of the old pullgate.exe cannot be used", "err", err)
		return false
	}
	u.Log.Warn("the update is not finished, its task starts again", "version", ip.Version, "phase", ip.Phase)
	if err := u.Tasks.StartUpdate(ctx, u.oldExe()); err != nil {
		u.Log.Error("start the update task again; the next try is in a few minutes", "err", err)
	}
	return true
}

// HasWork is true when a request or a decision waits, or an update is in
// progress: then the agent calls Run.
func (u *Updater) HasWork() bool {
	if u.hasCheck() || u.Spool.HasInbox() {
		return true
	}
	st, err := u.load()
	if err != nil || st.InProgress == nil {
		u.seen = time.Time{}
		return false
	}
	return true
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

// CheckGH says why /update cannot check a release on this PC, or nil: the
// GitHub CLI must be 2.93.0 or newer, and only administrators may change it.
func (u *Updater) CheckGH(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	if err := verifygh.CheckGH(ctx, u.gh()); err != nil {
		return fmt.Errorf("no GitHub CLI that can check a release: %w. Fix: install GitHub CLI 2.93.0 or newer for all users in Program Files", err)
	}
	return nil
}

var errAttestation = errors.New("the build attestation was not confirmed")

// checkFiles checks the archive of the release v in dir, with the checks
// of install.ps1: exactly one line of SHA256SUMS, the SHA-256, and the
// build attestation by the verify-release of this pullgate. It returns
// the bytes that it checked and their SHA-256.
func (u *Updater) checkFiles(ctx context.Context, dir, v string) ([]byte, string, error) {
	name := u.tarball(v)
	sums, err := os.ReadFile(filepath.Join(dir, source.SumsFile)) //nolint:gosec // a file that getRelease wrote in the protected folder
	if err != nil {
		return nil, "", err
	}
	line := regexp.MustCompile(`^([0-9a-f]{64})  ` + regexp.QuoteMeta(name) + `$`)
	want := ""
	for l := range strings.SplitSeq(strings.ReplaceAll(string(sums), "\r\n", "\n"), "\n") {
		if m := line.FindStringSubmatch(l); m != nil {
			if want != "" {
				return nil, "", fmt.Errorf("SHA256SUMS has more than one line for %s", name)
			}
			want = m[1]
		}
	}
	if want == "" {
		return nil, "", fmt.Errorf("SHA256SUMS has no line for %s", name)
	}
	file := filepath.Join(dir, name)
	b, err := os.ReadFile(file) //nolint:gosec // a file that getRelease wrote in the protected folder
	if err != nil {
		return nil, "", err
	}
	if got := sumOf(b); got != want {
		return nil, "", fmt.Errorf("the SHA-256 of %s is %s, not the %s of SHA256SUMS", name, got, want)
	}
	settings, _ := json.Marshal(verifygh.Settings{GH: u.gh()})
	ctx, cancel := context.WithTimeout(ctx, verify.BuiltinTimeout)
	defer cancel()
	if _, err := VerifyRelease(ctx, ReleaseVerifier(), verify.GH, settings, file, filepath.Join(dir, "pullgate_"+v+".sigstore.json"), want, 0); err != nil {
		return nil, "", fmt.Errorf("%w: %w", errAttestation, err)
	}
	return b, want, nil
}

func sumOf(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// checkRelease finds the newest release, and checks it when it is newer.
// It runs nothing of the new release.
func (u *Updater) checkRelease(ctx context.Context) found {
	var f found
	fail := func(err error) found {
		f.Err, f.Reason = err, plugin.CleanReason(err.Error())
		return f
	}
	if err := u.CheckGH(ctx); err != nil {
		return fail(err)
	}
	ver, dir, err := u.getRelease(ctx, source.Latest)
	if dir != "" {
		defer func() { _ = os.RemoveAll(dir) }()
	}
	f.Version = ver
	if err != nil {
		return fail(err)
	}
	if dir == "" {
		f.Upto = true
		return f
	}
	f.Fetched = true
	b, sum, err := u.checkFiles(ctx, dir, ver)
	if err != nil {
		f.Unproven = errors.Is(err, errAttestation)
		return fail(err)
	}
	_, changelog, err := unpack(b)
	if err != nil {
		return fail(err)
	}
	f.Checked, f.SHA256 = true, sum
	// The notes come only from the checked archive (DESIGN.md section 15).
	if nt, ok := parseNotes(changelog, u.Version, ver); ok {
		f.Notes, f.Security = nt.Lines, nt.Security
	}
	return f
}

// unpack returns pullgate.exe of a checked archive, and its CHANGELOG.md
// ("" when it has none that can be shown).
func unpack(archive []byte) (exe []byte, changelog string, err error) {
	bad := func(why string) ([]byte, string, error) {
		return nil, "", errors.New("the archive is not one of a pullgate release: " + why)
	}
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return bad(err.Error())
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return bad(err.Error())
		}
		switch h.Name {
		case "pullgate.exe":
			if exe != nil || h.Typeflag != tar.TypeReg || h.Size <= 0 || h.Size > maxExe {
				return bad("pullgate.exe is there twice, is not a regular file, or is too large")
			}
			if exe, err = io.ReadAll(io.LimitReader(tr, maxExe+1)); err != nil {
				return bad(err.Error())
			}
		case "CHANGELOG.md":
			if h.Typeflag != tar.TypeReg || h.Size > NotesFile {
				continue
			}
			b, err := io.ReadAll(io.LimitReader(tr, NotesFile+1))
			if err != nil {
				return bad(err.Error())
			}
			if utf8.Valid(b) {
				changelog = string(b)
			}
		}
	}
	if exe == nil {
		return bad("it has no pullgate.exe")
	}
	return exe, changelog, nil
}

// binVersion runs FILE version with an empty environment, and returns what
// it printed, on one line.
func (u *Updater) binVersion(parent context.Context, file string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, runTimeout)
	defer cancel()
	sys, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, file, "version")
	cmd.Env = []string{"SystemRoot=" + sys, "PATH=" + filepath.Join(sys, "System32")}
	cmd.Dir = u.StateDir
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	cmd.WaitDelay = 5 * time.Second
	out := &capBuf{max: 256}
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	if out.cut {
		return "", fmt.Errorf("%s version printed too much", filepath.Base(file))
	}
	return strings.TrimSpace(string(out.b)), nil
}
