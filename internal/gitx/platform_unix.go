//go:build unix

package gitx

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/code6x/pullgate/internal/safedir"
)

const gitNull = "/dev/null"

func (g *Git) checkDir(path string) error  { return safedir.CheckParents(path, g.UID) }
func (g *Git) checkTree(path string) error { return safedir.CheckTree(path, g.UID) }
func (g *Git) makeRepoDir() error          { return os.Mkdir(g.Dir, 0o700) }
func (g *Git) sshAllowed() bool            { return g.Key != "" && SafePath(g.Key) && SafePath(g.KnownHosts) }

func (g *Git) env() []string {
	env := []string{
		"PATH=" + toolPath(),
		"HOME=" + g.Home,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
		"LC_ALL=C",
	}
	if g.Key != "" {
		env = append(env, "GIT_SSH_COMMAND="+sshCommand(g.Key, g.KnownHosts))
	}
	return env
}

// sshCommand is the ssh command line for git. The paths come from the host
// config; they are quoted for the shell that git uses for GIT_SSH_COMMAND.
//
// CheckHostIP=no: before OpenSSH 8.5 the default is yes, and ssh then writes a
// line into KnownHosts for each new IP address of the server. The file is the
// owner's. The key is checked for the name in any case.
func sshCommand(key, knownHosts string) string {
	return "ssh -F /dev/null -i " + shellQuote(key) +
		" -o IdentitiesOnly=yes -o IdentityAgent=none" +
		" -o UserKnownHostsFile=" + shellQuote(knownHosts) +
		" -o GlobalKnownHostsFile=/dev/null" +
		" -o StrictHostKeyChecking=yes -o CheckHostIP=no -o BatchMode=yes"
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// program is git with exactly args. With no git, its path is empty and it
// does not start (never a name that Go looks up in the PATH of this process).
func (g *Git) program(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, g.find(), args...) //nolint:gosec // a git of gitpath.Path, args built here
	cmd.Env = g.env()
	cmd.Dir = g.Home
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

var pathRE = regexp.MustCompile(`^/[A-Za-z0-9._/-]*$`)

// SafePath reports whether p is an absolute path with only A-Za-z0-9._/-,
// so it can be given to the shell that runs GIT_SSH_COMMAND.
func SafePath(p string) bool { return pathRE.MatchString(p) && !strings.Contains(p, "..") }

// sshURLRE is ssh://[USER@]HOST[:PORT]/PATH, as git reads it: also an IPv6
// address without [ ], and [USER@HOST:PORT]. A URL with a password is not
// one: ssh takes no password from it, and an error of git would show it.
var sshURLRE = regexp.MustCompile(`^ssh://(?:[^:/]+@)?(?:\[(?:[^:@/\]]+@)?[^@/\]]+\]|[^:/@\[\]]+|[0-9A-Fa-f]*:[0-9A-Fa-f]*:[0-9A-Fa-f:.]*)(?::[0-9]*)?/`)

// scpPasswordRE is USER:PASSWORD@HOST:PATH. git would read USER as the host.
var scpPasswordRE = regexp.MustCompile(`^[^/\s@:]*:\S*@[^\s@:/]+:`)

// sshURL says whether url is an SSH URL that holds no password.
func sshURL(url string) bool {
	host, _, _ := strings.Cut(strings.TrimPrefix(url, "ssh://"), "/")
	return sshURLRE.MatchString(url) && !strings.Contains(strings.ToLower(host), "%3a") // git decodes it to ":"
}

// LocalPath returns the directory of a local repo URL ("/path" or
// "file:///path"), or "" for an SSH URL. Other URLs are an error, which
// never shows the URL: it may hold a password or a token.
func LocalPath(url string) (string, error) {
	switch {
	case url == "" || strings.HasPrefix(url, "-"):
		return "", errors.New("the repo url is empty or starts with '-'. Fix: set [repo] url in the config")
	case strings.HasPrefix(url, "file://"):
		p := strings.TrimPrefix(url, "file://")
		if !strings.HasPrefix(p, "/") {
			return "", errors.New("the repo url is not an absolute file:// url. Fix: use file:///path")
		}
		return filepath.Clean(p), nil
	case strings.HasPrefix(url, "/"):
		return filepath.Clean(url), nil
	case sshURL(url):
		return "", nil
	case strings.HasPrefix(url, "ssh://"):
		return "", errors.New("the repo url (not shown: it may hold a password) is not ssh://USER@HOST/PATH or ssh://USER@HOST:PORT/PATH. Fix: write it like that (an IPv6 address in [ ]), with no password: pullgate uses only the deploy key")
	case strings.Contains(url, "://"):
		return "", errors.New("the repo url (not shown: it may hold a password) uses a protocol that pullgate does not allow. Fix: use an ssh:// url or user@host:path")
	case scpPasswordRE.MatchString(url):
		return "", errors.New("the repo url (not shown) holds a password. Fix: write USER@HOST:PATH: pullgate uses only the deploy key")
	case strings.Contains(url, ":") && !strings.Contains(strings.SplitN(url, ":", 2)[0], "/"):
		return "", nil // user@host:path
	default:
		return "", errors.New("the repo url (not shown: it may hold a password) is not an ssh url or an absolute path. Fix: use an ssh:// url, user@host:path, or /path")
	}
}

func (g *Git) checkNewRepo() error {
	// git follows the umask; nobody else may write here.
	if err := filepath.WalkDir(g.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		return os.Chmod(p, fi.Mode().Perm()&^0o077) //nolint:gosec // a new directory that git just made, under checked parents
	}); err != nil {
		return fmt.Errorf("git init: %w", err)
	}
	return safedir.CheckTree(g.Dir, g.UID)
}

func checkExportPath(path, _ string) error { return CheckPath(path) }

// seal makes every directory of the tree read-only (0555), and the top
// directory 0750 with group gid.
func seal(dest string, gid int) error {
	var dirs []string
	err := filepath.WalkDir(dest, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && p != dest {
			dirs = append(dirs, p)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("seal the tree: %w", err)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dirs)))
	for _, d := range dirs {
		if err := os.Chmod(d, 0o555); err != nil {
			return fmt.Errorf("seal the tree: %w", err)
		}
	}
	if gid >= 0 && gid != os.Getegid() {
		if err := os.Lchown(dest, -1, gid); err != nil {
			return fmt.Errorf("seal the tree: %w", err)
		}
	}
	if err := os.Chmod(dest, 0o750); err != nil {
		return fmt.Errorf("seal the tree: %w", err)
	}
	return nil
}

func (g *Git) fetchURL(url, _ string) string { return url }
