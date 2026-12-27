package selfupdate

import (
	"fmt"
	"time"

	"golang.org/x/sys/windows"
)

// process is an agent that runs.
type process struct{ h windows.Handle }

// thisProcess is the ID of this process, and when it was made.
func thisProcess() (pid uint32, started int64, err error) {
	started, err = processStart(windows.CurrentProcess())
	return windows.GetCurrentProcessId(), started, err
}

// openProcess opens the process pid, if it still runs and was made at
// started: another process can have the same ID later.
func openProcess(pid uint32, started int64) (process, bool) {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return process{}, false
	}
	t, err := processStart(h)
	ev, werr := windows.WaitForSingleObject(h, 0)
	if err != nil || werr != nil || t != started || ev != uint32(windows.WAIT_TIMEOUT) {
		_ = windows.CloseHandle(h)
		return process{}, false
	}
	return process{h}, true
}

func (p process) close() { _ = windows.CloseHandle(p.h) }

// staysUp waits for d, and is false when the process ends before.
func (p process) staysUp(d time.Duration) bool {
	ev, err := windows.WaitForSingleObject(p.h, uint32(d.Milliseconds())) //nolint:gosec // a few seconds
	return err == nil && ev == uint32(windows.WAIT_TIMEOUT)
}

func processStart(h windows.Handle) (int64, error) {
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return 0, fmt.Errorf("read the start time of the agent: %w", err)
	}
	return created.Nanoseconds(), nil
}
