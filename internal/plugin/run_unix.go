//go:build unix

package plugin

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func openNoFollow(p string) (*os.File, error) {
	return os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // a checked plugin file
}

// run starts argv as cred, in its own process group, in /. As root it
// switches to the user of the operation with no extra groups. Not as
// root, it can only run as the user that runs pullgate (tests).
func run(ctx context.Context, argv, env []string, cred Cred, stdin io.Reader, stdout, stderr io.Writer) error {
	attr := &syscall.SysProcAttr{Setpgid: true}
	switch euid := os.Geteuid(); {
	case euid == 0:
		attr.Credential = &syscall.Credential{Uid: uint32(cred.UID), Gid: uint32(cred.GID), Groups: []uint32{}} //nolint:gosec // checked ids
	case cred.UID != euid:
		return fmt.Errorf("pullgate does not run as root, so it cannot run the plugin as %q. Fix: run pullgate as root", cred.Name)
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // argv comes from root's catalog (rule 1)
	cmd.Env = env
	cmd.Dir = "/"
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.SysProcAttr = attr
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	return cmd.Run()
}

// checkOpen checks an open plugin file: a regular file, owned by uid,
// not writable by group or others.
func checkOpen(f *os.File, uid uint32) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case !fi.Mode().IsRegular():
		return fmt.Errorf("not a regular file")
	case !ok || st.Uid != uid:
		return fmt.Errorf("not owned by uid %d", uid)
	case fi.Mode().Perm()&0o022 != 0:
		return fmt.Errorf("writable by group or others (mode %04o)", fi.Mode().Perm())
	}
	return nil
}
