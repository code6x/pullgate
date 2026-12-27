package gate

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/code6x/pullgate/internal/config"
)

// cmdPath is the PATH of every command: only folders of macOS itself. On
// many Macs a user who is not root can change /usr/local/bin (Homebrew).
const cmdPath = "/usr/bin:/bin:/usr/sbin:/sbin"

const agentLog = "/Library/pullgate/log/agent.log"

// badChannels: macOS has no plugins. The agent itself starts the one
// channel, and the config refuses any other (config.LoadListener).
func badChannels(string, uint32, *config.Listener) map[string]error { return nil }

// seeLog says where the log is.
const seeLog = "See the log on the Mac, " + agentLog + "."

// listenerLog is the log of the listener, for a fix.
const listenerLog = agentLog

// runLog says where the log of a run is.
func runLog(string) string {
	return "See the log on the Mac: <code>sudo tail -n 50 " + agentLog + "</code>"
}

// makeUser says how to make the system user name.
func makeUser(string) string { return "pullgate setup makes its users" }

// endSandbox kills every process of check_user, before and after each
// command, and waits until none is left: macOS has no cgroup, and what
// stays could change a later check. When one stays, the command fails.
func (e *Env) endSandbox() error {
	if !e.Sandbox.Switch {
		return nil
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		ps, err := processesOf(e.Sandbox.UID)
		if err != nil {
			return fmt.Errorf("the processes of check_user cannot be listed: %w", err)
		}
		if len(ps) == 0 {
			return nil
		}
		if time.Now().After(end) {
			return fmt.Errorf("%d processes of check_user do not end. Fix: end them (sudo pkill -KILL -u %d), or restart the Mac", len(ps), e.Sandbox.UID)
		}
		e.killSandbox()
	}
}

// processesOf returns the processes that run as uid or were started by it.
func processesOf(uid int) (map[int32]bool, error) {
	pids := map[int32]bool{}
	for _, name := range []string{"kern.proc.uid", "kern.proc.ruid"} {
		ps, err := unix.SysctlKinfoProcSlice(name, uid)
		if err != nil {
			return nil, err
		}
		for _, p := range ps {
			if p.Proc.P_stat != zombie {
				pids[p.Proc.P_pid] = true
			}
		}
	}
	return pids, nil
}

// zombie is SZOMB of <sys/proc.h>: a process that ended.
const zombie = 5

// endApply kills what apply or health left in its process group. macOS
// has no cgroup: a process that moved to another group or session lives
// on (DESIGN.md, "macOS").
func endApply(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// runUnit: there is no systemd on macOS, and the config refuses
// check_sandbox there.
func (e *Env) runUnit(context.Context, []string, cmdEnv) (string, bool, error) {
	return "", false, errors.New("check_sandbox = \"systemd\" is not supported on macOS. Fix: remove check_sandbox from " + e.Cfg.Path)
}

func (e *Env) showRecipe(func(string, string)) {}

func (e *Env) noConfigInstance() error {
	return errors.New("a config instance ([config]) is not supported on macOS. Fix: remove [config] from " + e.Cfg.Path)
}

// writeConfigView: a config instance is not supported on macOS.
func (e *Env) writeConfigView(*trees, string) (string, string, error) {
	return "", "", e.noConfigInstance()
}

func (e *Env) configToken(string, string) string { return "" }

func (e *Env) sameConfig(string) error { return e.noConfigInstance() }

// changeOpen: there is no config instance on macOS.
func (e *Env) changeOpen() bool { return false }

// autoEnded: the agent of macOS reads the config once.
func (e *Env) autoEnded() bool { return false }

func (e *Env) undoConfig(_ context.Context, err error) error { return err }

// writeView: a manager instance is not supported on macOS.
func (e *Env) writeView(*trees, string) (string, error) {
	return "", errors.New("a manager instance ([instances]) is not supported on macOS. Fix: remove [instances] from " + e.Cfg.Path)
}

// DriftLine is the drift line of pullgate status: there is no drift
// report on macOS.
func (e *Env) DriftLine() string { return "" }
