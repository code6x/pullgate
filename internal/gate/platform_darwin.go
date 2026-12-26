package gate

import (
	"context"
	"errors"
	"os/exec"
	"syscall"
)

// cmdPath is the PATH of every command: only folders of macOS itself. On
// many Macs a user who is not root can change /usr/local/bin (Homebrew).
const cmdPath = "/usr/bin:/bin:/usr/sbin:/sbin"

// runLog says where the log of a run is.
func runLog(string) string {
	return "See the log on the Mac: <code>sudo tail -n 50 /Library/pullgate/log/agent.log</code>"
}

// makeUser says how to make the system user name.
func makeUser(string) string { return "pullgate setup makes its users" }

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

// writeView: a manager instance is not supported on macOS.
func (e *Env) writeView(*trees, string) (string, error) {
	return "", errors.New("a manager instance ([instances]) is not supported on macOS. Fix: remove [instances] from " + e.Cfg.Path)
}

// DriftLine is the drift line of pullgate status: there is no drift
// report on macOS.
func (e *Env) DriftLine() string { return "" }
