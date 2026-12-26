package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gate"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/listener"
	"github.com/code6x/pullgate/internal/safedir"
)

// finding is one check of the setup. The text of err can hold paths of
// the Mac: only pullgate doctor on the Mac shows it, never the chat.
type finding struct {
	what string
	err  error
	warn bool // a problem that stops nothing now
}

func (f finding) level() string {
	switch {
	case f.err == nil:
		return "OK"
	case f.warn:
		return "WARN"
	}
	return "FAIL"
}

// checkSetup runs the checks for the instances names (none: all). It reads
// the token only with secrets: a message of the chat never makes root read
// it.
func checkSetup(ctx context.Context, root string, names []string, secrets bool) []finding {
	var fs []finding
	add := func(what string, err error) { fs = append(fs, finding{what: what, err: err}) }

	add("the folders of pullgate", checkFolders(root))
	add("the program", checkProgram(root))
	job := agentJob(root)
	err := job.Check()
	loaded := false
	if err == nil {
		loaded, err = job.Loaded(ctx)
	}
	if err == nil && !loaded {
		err = errors.New("launchd has not loaded the job, so nothing runs. Fix: run pullgate start")
	}
	fs = append(fs, finding{what: "the launchd job", err: err, warn: true})
	v, err := (&gitx.Git{Home: root}).CheckVersion(ctx)
	what := "git"
	if err == nil {
		what = "git " + v
	}
	add(what, err)

	lc, err := loadListener(root)
	add("listener.toml", err)
	if err != nil {
		return fs
	}
	if fi, err := os.Stat(lc.Path); err != nil || fi.Mode().Perm()&0o004 == 0 {
		add("the mode of listener.toml", fmt.Errorf("the user of the listener cannot read it. Fix: chmod 644 %s (it holds no secret)", lc.Path))
	}
	if secrets {
		_, err = lc.ReadToken(0) // the error never holds the token
	} else {
		err = safedir.CheckFile(lc.TokenFile, 0, true)
	}
	add("the bot token", err)
	owners, err := gate.ResolveOwners(lc.Updates.ListenerUser)
	add("the user of the listener", err)
	if err == nil {
		add("the state folder of the listener", checkListenerDir(filepath.Dir(lc.StateFile), owners.ListenerUID))
	}
	if len(names) == 0 {
		names = lc.Instances
	}
	for _, n := range names {
		_, err := loadGate(root, n, lc, slog.New(slog.DiscardHandler), io.Discard)
		if err == nil && !slices.Contains(lc.Instances, n) {
			err = fmt.Errorf("listener.toml does not list it, so nobody is asked. Fix: add %q to instances, then run pullgate start", n)
		}
		add("the instance "+n+": its config, scripts, keys and users", err)
	}
	return fs
}

func checkFolders(root string) error {
	for _, f := range folders {
		p := filepath.Join(root, f.name)
		if err := safedir.CheckParents(p, 0); err != nil {
			return err
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if fi.Mode().Perm() != f.mode {
			return fmt.Errorf("%s has mode %04o, not %04o. Fix: chmod %o %s", p, fi.Mode().Perm(), f.mode, f.mode, p)
		}
	}
	return nil
}

// checkListenerDir: the agent makes it at its first start.
func checkListenerDir(p string, uid int) error {
	fi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || !fi.IsDir() || int(st.Uid) != uid || fi.Mode().Perm() != 0o700 {
		return fmt.Errorf("%s is not a folder of the listener's user with mode 0700. Fix: run pullgate start", p)
	}
	return nil
}

// doctorMacOS is "pullgate doctor [NAME]".
func doctorMacOS(ctx context.Context, root string, names []string, out io.Writer) error {
	for _, n := range names {
		if !config.ValidName(n) {
			return fmt.Errorf("%q is not an instance name", n)
		}
	}
	failed := 0
	for _, f := range checkSetup(ctx, root, names, true) {
		line := f.level() + " " + f.what
		if f.err != nil {
			line += ": " + f.err.Error()
		}
		if f.level() == "FAIL" {
			failed++
		}
		if _, err := fmt.Fprintln(out, line); err != nil {
			return err
		}
	}
	// The same lists as /help.
	_, err := fmt.Fprintf(out, "INFO works on macOS: check, summary, apply and health, the modes ask, auto and off, %s\nINFO not on macOS: %s\n",
		strings.Join(listener.MacOSCommands(), ", "), listener.MacOSMissing)
	if err == nil && failed > 0 {
		err = fmt.Errorf("doctor found %d problems. Fix: see the FAIL lines above", failed)
	}
	return err
}

// publicDoctor is the answer to /doctor: the same checks, with no path
// and no text of an error.
func publicDoctor(ctx context.Context, root, name string) string {
	var bad []string
	for _, f := range checkSetup(ctx, root, []string{name}, false) {
		if f.err != nil {
			bad = append(bad, f.level()+": "+f.what+".")
		}
	}
	if len(bad) == 0 {
		return "OK: every check of the setup passed."
	}
	return strings.Join(bad, "\n") + "\nFix: run sudo /Library/pullgate/bin/pullgate doctor on the Mac; it says what is wrong."
}
