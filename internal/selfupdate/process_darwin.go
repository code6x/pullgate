package selfupdate

import (
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// process is an agent that runs.
type process struct {
	pid     uint32
	started int64
}

// thisProcess is the ID of this process, and when it was made.
func thisProcess() (pid uint32, started int64, err error) {
	pid = uint32(os.Getpid()) //nolint:gosec // a process ID
	started, err = processStart(pid)
	return pid, started, err
}

// openProcess finds the process pid, if it still runs and was made at
// started: another process can have the same ID later.
func openProcess(pid uint32, started int64) (process, bool) {
	p := process{pid, started}
	return p, p.runs()
}

func (process) close() {}

func (p process) runs() bool {
	t, err := processStart(p.pid)
	return err == nil && t == p.started
}

// staysUp waits for d, and is false when the process ends before.
func (p process) staysUp(d time.Duration) bool {
	for end := time.Now().Add(d); ; time.Sleep(200 * time.Millisecond) {
		if !p.runs() {
			return false
		}
		if time.Now().After(end) {
			return true
		}
	}
}

// zombie is SZOMB of sys/proc.h: the process ended, and its parent did not
// ask for its result yet.
const zombie = 5

func processStart(pid uint32) (int64, error) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", int(pid))
	if err != nil {
		return 0, fmt.Errorf("read the start time of the agent: %w", err)
	}
	if k.Proc.P_pid != int32(pid) || k.Proc.P_stat == zombie { //nolint:gosec // a process ID
		return 0, fmt.Errorf("the process %d does not run", pid)
	}
	return k.Proc.P_starttime.Nano(), nil
}
