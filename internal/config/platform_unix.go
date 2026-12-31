//go:build unix

package config

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/code6x/pullgate/internal/safedir"
)

func validatePlatform(*Instance) error { return nil }

// checkProgram checks a program file like a gate file. A symlink on the
// way (such as /bin -> usr/bin) is allowed only when the directory that
// holds it passes the check too, and the target passes it.
// On macOS no symlink is allowed: its /bin and /usr/bin are real folders.
func checkProgram(p string, uid uint32) error {
	if runtime.GOOS == "darwin" {
		if err := checkFile(p, uid, false); err != nil {
			return fmt.Errorf("the program %s: %w", p, err)
		}
		return nil
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return fmt.Errorf("the program %s: %w. Fix: install it, or fix the path", p, err)
	}
	if real != p {
		if err := safedir.CheckParents(filepath.Dir(p), uid); err != nil && !errors.Is(err, safedir.ErrSymlink) {
			return fmt.Errorf("the program %s: %w", p, err)
		}
		if err := checkLinks(p, uid); err != nil {
			return err
		}
	}
	return checkFile(real, uid, false)
}

// checkLinks checks that each symlink on the way to p is owned by uid
// (or root) and that the directory that holds it passes the check.
func checkLinks(p string, uid uint32) error {
	cur := "/"
	for _, part := range strings.Split(strings.TrimPrefix(filepath.Clean(p), "/"), "/") {
		next := filepath.Join(cur, part)
		fi, err := os.Lstat(next)
		if err != nil {
			return fmt.Errorf("the program %s: %w", p, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			real, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return err
			}
			if err := safedir.CheckParents(real, uid); err != nil {
				return fmt.Errorf("the program %s: the symlink %s is in an unsafe directory: %w", p, next, err)
			}
			if err := safedir.CheckOwner(fi, uid); err != nil {
				return fmt.Errorf("the program %s: the symlink %s: %w", p, next, err)
			}
		}
		if r, err := filepath.EvalSymlinks(next); err == nil {
			cur = r
		} else {
			return err
		}
	}
	return nil
}

// checkFile checks a file and the directories above it.
func checkFile(path string, uid uint32, private bool) error {
	if err := safedir.CheckParents(filepath.Dir(path), uid); err != nil {
		return err
	}
	if err := safedir.CheckFile(path, uid, private); err != nil {
		return err
	}
	return nil
}

// readSmall reads a regular file of at most max bytes. It follows no
// symlink and does not wait on a FIFO, so a file that is swapped after
// the check cannot make root read another file or hang.
// With owner >= 0 the open file must also be owned by owner and be
// readable by nobody else, checked on the file that is read.
func readSmall(path string, max int64, owner int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // the checked token file
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if owner >= 0 {
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || int64(st.Uid) != owner || fi.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("the file changed after its check: it is not owned by uid %d with mode 0600", owner)
		}
	}
	if fi.Size() > max {
		return nil, fmt.Errorf("larger than %d bytes", max)
	}
	return io.ReadAll(io.LimitReader(f, max+1))
}

// ReadToken reads the bot token. The file must be owned by uid (the
// listener user) and readable by nobody else. The token is never printed.
func (c *Listener) ReadToken(uid uint32) (string, error) {
	owner := int64(uid)
	if err := safedir.CheckFile(c.TokenFile, uid, true); err != nil {
		owner = -1 // a systemd credential: its directory is safe, its owner may differ
		if runtime.GOOS != "linux" || !strings.HasPrefix(c.TokenFile, os.Getenv("CREDENTIALS_DIRECTORY")+"/") || os.Getenv("CREDENTIALS_DIRECTORY") == "" {
			return "", fmt.Errorf("token_file: %w", err)
		}
	}
	if runtime.GOOS == "darwin" {
		if err := safedir.CheckParents(filepath.Dir(c.TokenFile), uid); err != nil {
			return "", fmt.Errorf("token_file: %w", err)
		}
	}
	b, err := readSmall(c.TokenFile, 4096, owner)
	if err != nil {
		return "", fmt.Errorf("read the token file %s: %w. Fix: make it a regular file with the token on one line", c.TokenFile, err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" || strings.ContainsAny(tok, " /\n\t") {
		return "", errors.New("the token file holds no valid bot token. Fix: put the token from BotFather in it, on one line")
	}
	return tok, nil
}

// CheckFiles checks the files that [host_check] names (DESIGN.md section
// 32): the program of command is a gate file, and each heartbeat URL file
// is a private file of uid (root, mode 0600, not a symlink) that holds one
// https URL. The errors never hold the URL.
func (h *HostCheck) CheckFiles(uid uint32) error {
	if err := checkProgram(h.Command[0], uid); err != nil {
		return fmt.Errorf("host_check.command: %w", err)
	}
	for key, f := range map[string]string{"heartbeat_url_file": h.HeartbeatURLFile, "heartbeat_fail_url_file": h.HeartbeatFailURLFile} {
		if f == "" {
			continue
		}
		if _, err := ReadHeartbeatURL(f, uid); err != nil {
			return fmt.Errorf("host_check.%s: %w", key, err)
		}
	}
	return nil
}

// MaxHeartbeatURL is the largest heartbeat URL file that is read.
const MaxHeartbeatURL = 2048

// ReadHeartbeatURL reads a heartbeat URL file of [host_check]. The URL is
// a secret: whoever has it can send "OK" pings and hide a dead host. So
// the file is read only after its check (owned by uid, mode 0600 or less,
// not a symlink, in safe folders), and the open file is checked again. It
// must hold one https:// URL with a host, and no user info or fragment.
// No error holds the URL or a part of it.
func ReadHeartbeatURL(path string, uid uint32) (*url.URL, error) {
	if err := checkFile(path, uid, true); err != nil {
		return nil, err
	}
	b, err := readSmall(path, MaxHeartbeatURL, int64(uid))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	s := strings.TrimSpace(string(b))
	u, err := url.Parse(s)
	switch {
	case s == "" || strings.ContainsAny(s, " \t\r\n"):
		return nil, fmt.Errorf("%s does not hold one URL. Fix: write only the https URL of the heartbeat, on one line", path)
	case err != nil:
		return nil, fmt.Errorf("%s does not hold a URL that can be read. Fix: write only the https URL of the heartbeat, on one line", path)
	case u.Scheme != "https":
		return nil, fmt.Errorf("%s does not hold an https:// URL. Fix: use the https URL of the heartbeat; http:// would send the secret in clear text", path)
	case u.Hostname() == "" || u.Opaque != "":
		return nil, fmt.Errorf("%s holds a URL with no host. Fix: write the full https URL of the heartbeat", path)
	case u.User != nil || u.Fragment != "":
		return nil, fmt.Errorf("%s holds a URL with user info or a fragment. Fix: write the https URL of the heartbeat without them", path)
	}
	return u, nil
}
