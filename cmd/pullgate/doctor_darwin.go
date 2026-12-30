package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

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
	// Not for /doctor: the listener that got it runs.
	runs := false // long enough that Telegram had to answer
	if loaded && secrets {
		var young bool
		young, err = listenerStays(ctx, binFile(root), logFile(root))
		add("the listener", err)
		runs = err == nil && !young
	}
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
	if runs {
		fs = append(fs, finding{what: "the last answer of Telegram", err: checkAlive(listener.AliveFile(lc.StateFile), time.Now()), warn: true})
	}
	if secrets {
		_, err = lc.ReadToken(0) // the error never holds the token
	} else {
		err = safedir.CheckFile(lc.TokenFile, 0, true)
	}
	add("the bot token", err)
	if secrets { // not for /doctor: a message of the chat starts no gh
		u := newUpdater(root, lc, slog.New(slog.DiscardHandler), io.Discard)
		fs = append(fs, finding{what: "the GitHub CLI for the check of /update", err: u.CheckGH(ctx), warn: true})
		if t := lc.Updates.TestServer; t != "" {
			fs = append(fs, finding{what: "the release server of /update", err: fmt.Errorf("it is the test server %s, and not GitHub. Fix: remove test_server from [updates] of listener.toml", t), warn: true})
		}
		if !slices.ContainsFunc(lc.Approvers, func(a config.Approver) bool { return a.Update }) {
			fs = append(fs, finding{what: "the approvers of /update", err: errors.New("no [[approver]] has update = true, so nobody can send /update. Fix: add it to your [[approver]] in listener.toml, then run pullgate start"), warn: true})
		}
	}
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

// listenerStays checks that the listener of the agent runs, and is the same
// at the next look. The agent starts a listener that ended again after
// minRestart, so one that ends again and again is not. young: it runs for less than two
// minutes.
func listenerStays(ctx context.Context, bin, log string) (young bool, err error) {
	last := ""
	for range 5 {
		pid, age, err := lookListener(ctx, bin)
		if err != nil {
			return false, err
		}
		if pid != "" && pid == last {
			// [[DD-]HH:]MM:SS
			return len(age) == len("00:00") && age < "02:00", nil
		}
		last = pid
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
	return false, fmt.Errorf("it does not run, or ends again and again: no question is sent and no tap counts. Fix: read the last lines of %s", log)
}

// lookListener finds the listener of the agent that runs now.
func lookListener(ctx context.Context, bin string) (pid, age string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ps", "-axww", "-o", "pid=,ppid=,uid=,etime=,command=")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		return "", "", fmt.Errorf("list the processes: %w. Fix: try again", err)
	}
	pid, age = listenerPID(string(out), bin)
	return pid, age, nil
}

func listenerNow(root string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		pid, _, err := lookListener(ctx, binFile(root))
		return pid, err
	}
}

// listenerSettles waits for the listener of a new agent (now is its
// process, "" for none), and checks that the same one still runs after
// stay, as install-macos.sh does.
func listenerSettles(ctx context.Context, now func(context.Context) (string, error), stay time.Duration) error {
	first := ""
	for end := time.Now().Add(stay); first == ""; {
		pid, err := now(ctx)
		if err != nil {
			return err
		}
		if first = pid; first != "" {
			break
		}
		if time.Now().After(end) {
			return errors.New("the listener of the new pullgate does not run")
		}
		if err := pause(ctx, stay/10); err != nil {
			return err
		}
	}
	if err := pause(ctx, stay); err != nil {
		return err
	}
	if pid, err := now(ctx); err != nil || pid != first {
		return errors.Join(errors.New("the listener of the new pullgate did not stay up"), err)
	}
	return nil
}

func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// checkAlive looks at the time of the file that the listener writes after a
// good poll, at most once a minute. A poll takes less than a minute.
func checkAlive(p string, now time.Time) error {
	fi, err := os.Lstat(p)
	if err == nil && now.Sub(fi.ModTime()) < 5*time.Minute {
		return nil
	}
	return errors.New("the listener got none in the last 5 minutes (a Mac that just woke up needs a minute). Fix: check the network and the bot token, and read the log of pullgate")
}

// listenerPID finds the listener in the output of ps: "BIN listen", a child
// of root's "BIN agent" that launchd started.
func listenerPID(ps, bin string) (pid, age string) {
	agent, listeners := "", map[string][2]string{} // by their parent
	for l := range strings.Lines(ps) {
		f := strings.Fields(l)
		if len(f) != 6 || f[4] != bin {
			continue
		}
		switch {
		case f[5] == "agent" && f[1] == "1" && f[2] == "0":
			agent = f[0]
		case f[5] == "listen":
			listeners[f[1]] = [2]string{f[0], f[3]}
		}
	}
	l := listeners[agent]
	return l[0], l[1]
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
