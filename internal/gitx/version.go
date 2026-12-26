package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MinVersion is the oldest git that pullgate runs. GIT_CONFIG_GLOBAL came
// in git 2.32: an older git ignores it without a word, and could then read
// config from outside (DESIGN.md section 6).
const (
	MinVersion = "2.32"
	minMajor   = 2
	minMinor   = 32
)

// fixVersion ends each error. A message shows only the first
// message.MaxLine characters of an error, so keep the errors short: the
// owner must see the fix.
const fixVersion = "Fix: install git " + MinVersion + " or newer (README, \"The versions of git and systemd\")"

// versionTimeout is the most time for "git version"; tests set it.
var versionTimeout = 30 * time.Second

var (
	// "git version 2.43.0", "2.56.1.windows.2", "2.39.5 (Apple Git-154)",
	// "2.33.0.rc1".
	versionRE = regexp.MustCompile(`^git version (([0-9]{1,6})\.([0-9]{1,6})(?:[.-][0-9A-Za-z.+_-]*)?)(?: .*)?$`)
	// A test version of MinVersion itself, from before its release.
	preRE = regexp.MustCompile(`^` + regexp.QuoteMeta(MinVersion) + `\.0[.-]rc`)
)

// parseVersion returns the version in the output of "git version". A
// version that is too old or cannot be read is an error.
func parseVersion(out string) (string, error) {
	line, _, _ := strings.Cut(out, "\n")
	m := versionRE.FindStringSubmatch(strings.TrimSuffix(line, "\r"))
	if m == nil {
		return "", fmt.Errorf("the version of git cannot be read: \"git version\" said %.80q", line)
	}
	major, err1 := strconv.Atoi(m[2])
	minor, err2 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil {
		return "", fmt.Errorf("the version of git cannot be read: \"git version\" said %.80q", line)
	}
	if major < minMajor || (major == minMajor && minor < minMinor) || preRE.MatchString(m[1]) {
		return "", fmt.Errorf("git %.80s is too old", m[1])
	}
	return m[1], nil
}

// goodGit holds each git program that passed CheckVersion in this
// process: its path and the os.FileInfo it had. So a process asks once,
// and a long-running one (the Windows agent) asks again when the file was
// replaced.
var goodGit sync.Map

type goodVersion struct {
	fi   os.FileInfo
	text string
}

// Refused is the error of CheckVersion: nothing works until there is
// another git on the host.
type Refused struct{ err error }

func (r *Refused) Error() string { return r.err.Error() }
func (r *Refused) Unwrap() error { return r.err }

// CheckVersion refuses a git that is older than MinVersion, whose version
// cannot be read, or that does not run (fail closed). It returns the
// version and the path of the program. Every git command of this package
// calls it first; only the first call of a process starts git.
// The error is a *Refused.
func (g *Git) CheckVersion(ctx context.Context) (string, error) {
	text, err := g.checkVersion(ctx)
	if err != nil {
		return "", &Refused{err}
	}
	return text, nil
}

func (g *Git) checkVersion(ctx context.Context) (string, error) {
	if err := g.checkCommand(); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	g.checked = ""
	cmd := g.program(ctx, "version")
	path := cmd.Path
	fi, statErr := os.Stat(path)
	if statErr == nil {
		if v, ok := goodGit.Load(path); ok {
			if v := v.(goodVersion); os.SameFile(v.fi, fi) && v.fi.Size() == fi.Size() && v.fi.ModTime().Equal(fi.ModTime()) {
				g.checked = path
				return v.text, nil
			}
		}
	}
	out, errOut := &capWriter{n: 4096}, &capWriter{n: 1024}
	cmd.Stdout, cmd.Stderr = out, errOut
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if cerr := ctx.Err(); cerr != nil {
			err = cerr
		} else if errors.As(err, &ee) {
			// Without the *exec.ExitError: IsAncestor and HasCommit read
			// exit status 1 of their own command as "no", not as an error.
			err = errors.New(ee.Error())
		}
		said := strings.Join(strings.Fields(errOut.buf.String()), " ")
		if said != "" {
			said = fmt.Sprintf(" (it said %.60q)", said)
		}
		return "", fmt.Errorf("git does not run: %s version: %w%s. pullgate needs git %s or newer. %s", path, err, said, MinVersion, fixVersion)
	}
	v, err := parseVersion(out.buf.String())
	if err != nil {
		return "", fmt.Errorf("%w (%s). pullgate needs git %s or newer: an older one ignores GIT_CONFIG_GLOBAL. %s", err, path, MinVersion, fixVersion)
	}
	text := v + " (" + path + ")"
	if statErr == nil {
		goodGit.Store(path, goodVersion{fi: fi, text: text})
	}
	g.checked = path
	return text, nil
}
