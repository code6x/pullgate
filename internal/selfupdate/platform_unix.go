//go:build unix

package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/code6x/pullgate/internal/safedir"
)

func mkdirPrivate(p string) error { return os.Mkdir(p, 0o700) }

func readPrivate(p string) ([]byte, error) { return os.ReadFile(p) } //nolint:gosec // a file of root in its own state folder

func writePrivate(p string, b []byte) error { return os.WriteFile(p, b, 0o600) }

// ensure makes the state directory (root, 0700), its tmp directory, and
// the spool (DESIGN.md section 4).
func (u *Updater) ensure() error {
	if err := safedir.CheckParents(filepath.Dir(u.StateDir), u.UID); err != nil {
		return fmt.Errorf("the state directory is not safe: %w", err)
	}
	for _, p := range []string{u.StateDir, u.tmpDir()} {
		if err := os.Mkdir(p, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("make %s: %w", p, err)
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("%s is not a directory. Fix: remove it", p)
		}
		if err := os.Chmod(p, 0o700); err != nil {
			return err
		}
	}
	if err := safedir.CheckParents(u.tmpDir(), u.UID); err != nil {
		return fmt.Errorf("the state directory is not safe: %w", err)
	}
	for i, c := range u.chans() {
		if err := c.Spool.Ensure(u.UID, c.Owners); err != nil {
			if i == 0 {
				return err
			}
			u.Log.Error("the spool of a channel", "channel", c.Name, "err", err)
		}
	}
	return nil
}

// command makes a command with an empty environment (PATH and LC_ALL
// only, plus the proxy variables), in its own process group, which is
// killed when ctx ends.
func command(ctx context.Context, path string, extra []string, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // /bin/sh with the built-in install.sh, or the binary that install.sh checked
	cmd.Env = append([]string{"PATH=" + path, "LC_ALL=C"}, extra...)
	for _, k := range []string{"https_proxy", "HTTPS_PROXY", "http_proxy", "all_proxy", "ALL_PROXY", "no_proxy", "NO_PROXY"} {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	cmd.Dir = "/"
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 10 * time.Second
	return cmd
}

// run runs a program with no arguments from the network, at most
// runTimeout, and returns its standard output.
func (u *Updater) run(parent context.Context, max int, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, runTimeout)
	defer cancel()
	stdout := &capBuf{max: max}
	cmd := command(ctx, RootPath, nil, name, args...)
	cmd.Stdout = stdout
	cmd.Stderr = u.Out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	if stdout.cut {
		return "", fmt.Errorf("%s %s printed more than %d bytes", name, strings.Join(args, " "), max)
	}
	return string(stdout.b), nil
}

// binVersion runs FILE version, and returns what it printed, on one line.
func (u *Updater) binVersion(ctx context.Context, file string) (string, error) {
	out, err := u.run(ctx, 256, file, "version")
	return strings.TrimSpace(out), err
}
