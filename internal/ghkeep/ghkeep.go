//go:build linux

// Package ghkeep picks the gh that checks a recipe when no gh is given
// (DESIGN.md sections 16 and 19): the gh of the host when it passes the
// rule of install.sh, else the copy of the pinned gh that install.sh keeps
// at Dir/Version/gh. It runs no gh that fails a check: a kept copy is
// used only when its SHA-256 is the one that install.sh recorded.
package ghkeep

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/code6x/pullgate/internal/safedir"
)

// Version is the pinned gh of install.sh (gh_version). A test checks that
// both agree, so the pin is moved in install.sh and here together.
const Version = "2.102.0"

// MinVersion is the oldest gh that may check a recipe (gh_min_version of
// install.sh).
const MinVersion = "2.93.0"

// The defaults of Rule.
const (
	HostGH = "/usr/bin/gh"
	Dir    = "/usr/local/lib/pullgate/gh"
)

// Rule says where the gh of the host and the kept copies are, and which
// user may own them besides root. The zero Rule is the host's: HostGH,
// Dir, and root only. Tests give other paths and their own user.
type Rule struct {
	HostGH string
	Dir    string
	UID    uint32
}

// Choice is the gh that the rule picked, and why, in words for doctor and
// the output of a fetch.
type Choice struct {
	Path string
	Why  string
	Kept bool // the kept pinned gh, not the host's
}

// ErrNoGH is in the error when neither gh can be used.
var ErrNoGH = errors.New("no gh can check a recipe")

// ErrBadCopy is in the error when a kept copy is there but fails a check:
// a link, a file that another user can change, or a file that changed.
var ErrBadCopy = errors.New("the kept copy is not used")

func (r Rule) host() string {
	if r.HostGH != "" {
		return r.HostGH
	}
	return HostGH
}

func (r Rule) dir() string {
	if r.Dir != "" {
		return r.Dir
	}
	return Dir
}

// KeptPath is the path of the kept copy of the pinned gh.
func (r Rule) KeptPath() string { return filepath.Join(r.dir(), Version, "gh") }

// Pick picks the gh. The host's gh when it is there, a file that only
// root can change in folders that only root can change, and MinVersion or
// newer. A host gh that is there but is a link, not a file, or that
// another user can change stops the pick (as install.sh stops): that is a
// broken host, not a reason to use another gh. A host gh that is missing,
// too old or prints no version gives the kept copy, when Kept passes.
func (r Rule) Pick(ctx context.Context) (Choice, error) {
	host := r.host()
	var why string
	if _, err := os.Lstat(host); errors.Is(err, fs.ErrNotExist) {
		why = "there is no " + host
	} else {
		real := realFolder(host)
		if err := r.checkFile(real); err != nil {
			return Choice{}, fmt.Errorf("the host's gh cannot be used, and pullgate uses no other gh while it is there: %w. Fix: as root, make %s a file of root that only root can change (chown root:root, chmod 755), or remove it", err, host)
		}
		v, err := version(ctx, real)
		switch {
		case err != nil:
			why = "the host's gh " + host + " prints no version that pullgate can read"
		case !AtLeast(v, MinVersion):
			why = "the host's gh " + host + " is gh " + v + ", older than " + MinVersion
		default:
			return Choice{Path: real, Why: "the host's gh " + real + ", gh " + v}, nil
		}
	}
	kept, err := r.Kept()
	if err != nil {
		return Choice{}, fmt.Errorf("%w: %s, and %w", ErrNoGH, why, err)
	}
	v, err := version(ctx, kept)
	if err != nil || !AtLeast(v, MinVersion) {
		return Choice{}, fmt.Errorf("%w: %s, and the kept pinned gh %s does not run as gh %s or newer. %s", ErrNoGH, why, kept, MinVersion, FixBadCopy)
	}
	return Choice{Path: kept, Why: "the pinned gh " + filepath.Base(filepath.Dir(kept)) + " that install.sh keeps at " + kept + " (" + why + ")", Kept: true}, nil
}

// FixNoCopy and FixBadCopy are the fixes when there is no kept copy, or
// one that fails a check. /update keeps the pinned gh at its check of a
// new release; install.sh --check-only --reinstall, as root, keeps it at
// once and installs nothing.
const (
	FixNoCopy  = "Fix: send /update in the channel (with no root shell: its check of the next release keeps the pinned gh), or now, as root, run install.sh --check-only --reinstall (it keeps the pinned gh and installs nothing). A command on the host also takes --gh PATH"
	FixBadCopy = "Fix: as root, run install.sh --check-only --reinstall: it does not run this copy, and replaces it with a new download that passed the SHA-256 of the pin (the check of the next release by /update does the same)"
)

// Kept checks the kept copy of the pinned gh, and runs nothing: the
// folder Dir/Version and its files gh and gh.sha256 are not links, only
// root can change them and every folder above them, and the SHA-256 of gh
// is the one in gh.sha256. It returns the path of gh.
//
// When there is no folder Dir/Version, the newest other version that
// install.sh kept is checked the same way. That is the case after an
// update that moved the pin: the install.sh of the old version kept its
// own pin, and the pin of this version is kept only at the next check of
// a release.
func (r Rule) Kept() (string, error) {
	dirs := []string{filepath.Join(r.dir(), Version)}
	if _, err := os.Lstat(dirs[0]); errors.Is(err, fs.ErrNotExist) {
		dirs = r.others()
		if len(dirs) == 0 {
			return "", fmt.Errorf("there is no kept copy of the pinned gh %s at %s. %s", Version, r.KeptPath(), FixNoCopy)
		}
	}
	return r.keptIn(dirs[0])
}

// others lists the folders of other versions in Dir, MinVersion or newer,
// the newest first.
func (r Rule) others() []string {
	ents, err := os.ReadDir(r.dir())
	if err != nil {
		return nil
	}
	var vs []string
	for _, e := range ents {
		n := e.Name()
		if n != Version && versionNameRE.MatchString(n) && AtLeast(n, MinVersion) {
			vs = append(vs, n)
		}
	}
	slices.SortFunc(vs, func(a, b string) int {
		switch {
		case a == b:
			return 0
		case AtLeast(a, b):
			return -1
		}
		return 1
	})
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = filepath.Join(r.dir(), v)
	}
	return out
}

var versionNameRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)

// CheckIfKept checks a gh that a flag or a config names: when it is a
// file in a kept folder (Dir/X.Y.Z/gh), it must pass the checks of a kept
// copy too, so a changed copy never runs, also when it is named. Any
// other path passes.
func (r Rule) CheckIfKept(gh string) error {
	dir := filepath.Dir(gh)
	if filepath.Dir(dir) != filepath.Clean(r.dir()) {
		return nil
	}
	got, err := r.keptIn(dir)
	if err != nil {
		return err
	}
	if got != gh {
		return fmt.Errorf("%s is in the folder of the kept pinned gh but is not its gh; give the kept gh or another path", gh)
	}
	return nil
}

func (r Rule) keptIn(dir string) (string, error) {
	gh := filepath.Join(dir, "gh")
	sumFile := filepath.Join(dir, "gh.sha256")
	bad := func(err error) (string, error) {
		return "", fmt.Errorf("%w: the pinned gh at %s fails a check, so it does not run: %w. %s", ErrBadCopy, gh, err, FixBadCopy)
	}
	if err := safedir.CheckParents(dir, r.UID); err != nil {
		return bad(err)
	}
	for _, f := range []string{gh, sumFile} {
		if err := r.checkFile(f); err != nil {
			return bad(err)
		}
	}
	if fi, err := os.Lstat(gh); err != nil || fi.Mode().Perm()&0o111 == 0 {
		return bad(errors.New("it is not a program (no x bit)"))
	}
	want, err := readSum(sumFile)
	if err != nil {
		return bad(err)
	}
	got, err := fileSHA256(gh)
	if err != nil {
		return bad(err)
	}
	if got != want {
		return bad(errors.New("its SHA-256 is not the one that install.sh recorded in gh.sha256, so the file changed after it was kept"))
	}
	return gh, nil
}

// checkFile checks a regular file of root (or of r.UID), that group and
// others cannot write, in folders that only root can change.
func (r Rule) checkFile(path string) error {
	err := safedir.CheckFile(path, 0, false)
	if err != nil && r.UID != 0 {
		err = safedir.CheckFile(path, r.UID, false)
	}
	if err != nil {
		return err
	}
	return safedir.CheckParents(filepath.Dir(path), r.UID)
}

func readSum(path string) (string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // a file of root, checked
	if err != nil {
		return "", err
	}
	// Exactly 64 hex digits and a newline, as install.sh writes it and
	// reads it.
	s, ok := strings.CutSuffix(string(b), "\n")
	if !ok || len(s) != 64 || strings.Trim(s, "0123456789abcdef") != "" {
		return "", fmt.Errorf("%s holds no SHA-256", path)
	}
	return s, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // a file of root, checked
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// realFolder returns path with the links in its folder resolved, as
// real_dir of install.sh does; the file itself stays as it is.
func realFolder(path string) string {
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return path
	}
	return filepath.Join(dir, filepath.Base(path))
}

var versionRE = regexp.MustCompile(`^gh version ([0-9]+\.[0-9]+\.[0-9]+)[ \n]`)

// version runs gh --version, with no token, an empty home and a time
// limit of one minute, and returns the version X.Y.Z.
func version(ctx context.Context, gh string) (string, error) {
	home, err := os.MkdirTemp("", "pullgate-gh-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(home) }()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, gh, "--version")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "HOME=" + home, "GH_CONFIG_DIR=" + home, "GH_NO_UPDATE_NOTIFIER=1", "GH_PROMPT_DISABLED=1", "NO_COLOR=1"}
	cmd.Dir = home
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	m := versionRE.FindStringSubmatch(out.String() + " ")
	if m == nil {
		return "", errors.New("no version")
	}
	return m[1], nil
}

// AtLeast reports whether the version have (X.Y.Z) is want or newer.
func AtLeast(have, want string) bool {
	h, w := strings.Split(have, "."), strings.Split(want, ".")
	if len(h) != 3 || len(w) != 3 {
		return false
	}
	for i := range 3 {
		a, err1 := strconv.Atoi(h[i])
		b, err2 := strconv.Atoi(w[i])
		if err1 != nil || err2 != nil {
			return false
		}
		if a != b {
			return a > b
		}
	}
	return true
}
