//go:build windows || darwin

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
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/source"
	"github.com/code6x/pullgate/internal/verify"
	"github.com/code6x/pullgate/internal/verify/verifygh"
)

// PlatformUpdater is what an update with an update task needs.
type PlatformUpdater struct {
	Root  string // %ProgramData%\pullgate, /Library/pullgate
	Tasks Tasks
	// LockWait is how long the update task waits for a running apply,
	// StopWait for the agent to end, HealthWait for the new agent to
	// start; it must then run for StayUp.
	LockWait, StopWait, HealthWait, StayUp time.Duration
	// Healthy, when set, says what is wrong with a new agent that stayed
	// up. The way back does not ask it.
	Healthy func(ctx context.Context) error

	// seen is when this process first saw the update in progress with
	// the lock free (stillInstalling).
	seen time.Time
}

// waitForLock: the agent never waits for the update task, which holds the
// lock until the update ends.
const waitForLock = false

// lockRun has nothing to do: the agent keeps the lock of the updates.
func (u *Updater) lockRun() (*os.File, error) { return nil, nil }

// handOverTime is how long the update task may take to start and take the
// lock, also after a boot, before the update counts as cut off.
const handOverTime = 5 * time.Minute

// maxExe is the largest binary in an archive.
const maxExe = 128 << 20

// Tasks is what an update needs from the service manager of the system
// (Task Scheduler, launchd).
type Tasks interface {
	// Check fails when the task of the agent does not exist.
	Check(ctx context.Context) error
	StartAgent(ctx context.Context) error
	StopAgent(ctx context.Context) error
	// StartUpdate makes the update task, which runs "exe update-install"
	// as SYSTEM or root now and at each boot until RemoveUpdate.
	StartUpdate(ctx context.Context, exe string) error
	RemoveUpdate(ctx context.Context) error
}

// stillInstalling: an update is in the state while the lock is free. The
// update task starts in a moment (also after a boot), so it counts as cut
// off only when it did not come for handOverTime. When the installed binary
// may be the new one, that is no end: the update task starts again, to
// judge it or to put the old one back.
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
		u.Log.Error("the copy of the old "+binName+" cannot be used", "err", err)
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

// newest asks the release source for the newest version, and gets no file.
func (u *Updater) newest(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
	defer cancel()
	rel, err := u.resolve(ctx, source.Latest)
	return rel.Version, err
}

// CheckGH says why /update cannot check a release on this machine, or nil:
// the GitHub CLI must be 2.93.0 or newer, and only administrators may
// change it.
func (u *Updater) CheckGH(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	if err := verifygh.CheckGH(ctx, u.gh()); err != nil {
		return noGH(err, u.Version)
	}
	return nil
}

// errByHand: this machine cannot check a release now, so the owner
// installs it with the script.
var errByHand = errors.New("this machine cannot check a release")

var errAttestation = errors.New("the build attestation was not confirmed")

// checkFiles checks the archive of the release v in dir, with the checks
// of the install script: exactly one line of SHA256SUMS, the SHA-256, and the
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
		if errors.Is(err, errByHand) {
			// Only the version: nothing is downloaded or checked.
			ver, nerr := u.newest(ctx)
			if nerr != nil {
				return fail(nerr)
			}
			if f.Version = ver; !newer(ver, u.Version) {
				f.Upto = true
				return f
			}
			// The error can have its own way to fix it.
			why, _, _ := strings.Cut(plugin.CleanReason(err.Error()), ". Fix: ")
			f.ByHand = "pullgate " + message.Code(ver) + " is out. Installed: " + message.Code(u.Version) + ".\n" +
				"/update does not install it: " + message.Code(why) + ".\n" +
				"To install it, " + byHand(ver) + ".\n" +
				"Release notes: " + releaseURL(ver)
		}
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

// unpack returns the binary of a checked archive, and its CHANGELOG.md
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
		case binName:
			if exe != nil || h.Typeflag != tar.TypeReg || h.Size <= 0 || h.Size > maxExe {
				return bad(binName + " is there twice, is not a regular file, or is too large")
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
		return bad("it has no " + binName)
	}
	return exe, changelog, nil
}
