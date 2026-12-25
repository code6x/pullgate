package gate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ProcThreadAttributeValue(13, FALSE, TRUE, FALSE) from the Windows SDK.
const procThreadAttributeJobList = 0x0002000d

// sandbox is what differs for check and summary: the token of the process
// (never the one of pullgate), and the limits of its job.
type sandbox struct {
	token     windows.Token
	memory    uintptr
	processes uint32
	// end ends every process of the token, also outside the job.
	end func() error
}

// errOutputOpen: a process still has the output of a command open.
var errOutputOpen = errors.New("a process kept the output of the command open after its end")

// waitOutput waits for the end of the output. After limit (0: none) it
// gives up: then the output is still written to, and nobody may read it.
func waitOutput(drained <-chan error, limit time.Duration) error {
	var late <-chan time.Time
	if limit > 0 {
		late = time.After(limit)
	}
	select {
	case err := <-drained:
		return err
	case <-late:
		return errOutputOpen
	}
}

// psExit is the exit status of PowerShell, not 0.
type psExit uint32

func (e psExit) Error() string { return fmt.Sprintf("PowerShell exit status %d", uint32(e)) }

// ExitCode is the status, as of an *exec.ExitError.
func (e psExit) ExitCode() int { return int(e) }

// Windows assigns the process to its job when creating the process. It
// never has a chance to start children outside the job.
func runInJob(ctx context.Context, prog string, args, env []string, dir string, out io.Writer, sb *sandbox) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("create PowerShell process job: %w", err)
	}
	defer func() {
		if job != 0 {
			_ = windows.CloseHandle(job)
		}
	}()
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if sb != nil {
		if sb.token == 0 || sb.end == nil {
			return errors.New("the sandbox has no token or no end. This is a bug in pullgate")
		}
		limits.BasicLimitInformation.LimitFlags |= windows.JOB_OBJECT_LIMIT_JOB_MEMORY | windows.JOB_OBJECT_LIMIT_ACTIVE_PROCESS | windows.JOB_OBJECT_LIMIT_DIE_ON_UNHANDLED_EXCEPTION
		limits.JobMemoryLimit = sb.memory
		limits.BasicLimitInformation.ActiveProcessLimit = sb.processes
		ui := windows.JOBOBJECT_BASIC_UI_RESTRICTIONS{UIRestrictionsClass: windows.JOB_OBJECT_UILIMIT_DESKTOP | windows.JOB_OBJECT_UILIMIT_DISPLAYSETTINGS |
			windows.JOB_OBJECT_UILIMIT_EXITWINDOWS | windows.JOB_OBJECT_UILIMIT_GLOBALATOMS | windows.JOB_OBJECT_UILIMIT_HANDLES |
			windows.JOB_OBJECT_UILIMIT_READCLIPBOARD | windows.JOB_OBJECT_UILIMIT_SYSTEMPARAMETERS | windows.JOB_OBJECT_UILIMIT_WRITECLIPBOARD}
		if _, err := windows.SetInformationJobObject(job, windows.JobObjectBasicUIRestrictions,
			uintptr(unsafe.Pointer(&ui)), uint32(unsafe.Sizeof(ui))); err != nil { //nolint:gosec // documented Win32 job structure
			return fmt.Errorf("set the limits of the sandbox: %w", err)
		}
	}
	_, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))) //nolint:gosec // documented Win32 job structure
	if err != nil {
		return fmt.Errorf("set PowerShell process job limits: %w", err)
	}

	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	open := false
	defer func() {
		_ = w.Close()
		if !open { // a Close would wait for the read of the open output
			_ = r.Close()
		}
	}()
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	defer func() { _ = stdin.Close() }()
	handles := make([]windows.Handle, 2)
	for i, f := range []*os.File{stdin, w} {
		process := windows.CurrentProcess()
		if err := windows.DuplicateHandle(process, windows.Handle(f.Fd()), process, &handles[i], 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
			return err
		}
		defer func() { _ = windows.CloseHandle(handles[i]) }()
	}
	pi, err := startInJob(job, handles, prog, args, env, dir, sb)
	if err != nil {
		return fmt.Errorf("start PowerShell in its process job: %w. Fix: check the script and the task's permissions", err)
	}
	_ = windows.CloseHandle(pi.Thread)
	_ = w.Close()
	// The parent must close its copy before waiting for pipe EOF.
	_ = windows.CloseHandle(handles[1])
	handles[1] = 0
	defer func() { _ = windows.CloseHandle(pi.Process) }()
	drained := make(chan error, 1)
	go func() {
		_, err := io.Copy(out, r)
		drained <- err
	}()
	finished := make(chan error, 1)
	go func() {
		_, err := windows.WaitForSingleObject(pi.Process, windows.INFINITE)
		finished <- err
	}()
	cancelled := false
	select {
	case err = <-finished:
	case <-ctx.Done():
		err = ctx.Err()
		cancelled = true
	}
	// Closing the job stops the leader on cancellation and also stops
	// descendants it left running after a normal exit.
	if closeErr := windows.CloseHandle(job); closeErr != nil {
		_ = r.Close()
		return fmt.Errorf("close PowerShell process job: %w", closeErr)
	}
	job = 0
	if cancelled {
		<-finished
	}
	var limit time.Duration
	if sb != nil {
		// A process outside the job can have a copy of the output: without
		// its end here, the output would never end.
		limit = 10 * time.Second
		if err := sb.end(); err != nil {
			open = true
			return errors.Join(errOutputOpen, err)
		}
	}
	copyErr := waitOutput(drained, limit)
	if errors.Is(copyErr, errOutputOpen) {
		open = true
		return copyErr
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return err
	}
	var code uint32
	if err := windows.GetExitCodeProcess(pi.Process, &code); err != nil {
		return err
	}
	if code != 0 {
		return psExit(code)
	}
	return copyErr
}

func startInJob(job windows.Handle, handles []windows.Handle, prog string, args, env []string, dir string, sb *sandbox) (windows.ProcessInformation, error) {
	var pi windows.ProcessInformation
	attrs, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		return pi, err
	}
	defer attrs.Delete()
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]), uintptr(len(handles))*unsafe.Sizeof(handles[0])); err != nil { //nolint:gosec // Windows receives only the two intended pipe handles
		return pi, err
	}
	if err := attrs.Update(procThreadAttributeJobList, unsafe.Pointer(&job), unsafe.Sizeof(job)); err != nil { //nolint:gosec // Windows receives one job handle
		return pi, err
	}
	app, err := windows.UTF16PtrFromString(prog)
	if err != nil {
		return pi, err
	}
	argv, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(append([]string{prog}, args...)))
	if err != nil {
		return pi, err
	}
	cwd, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return pi, err
	}
	block, err := windowsEnvironment(env)
	if err != nil {
		return pi, err
	}
	si := windows.StartupInfoEx{
		StartupInfo: windows.StartupInfo{
			Cb: uint32(unsafe.Sizeof(windows.StartupInfoEx{})), Flags: windows.STARTF_USESTDHANDLES,
			StdInput: handles[0], StdOutput: handles[1], StdErr: handles[1],
		},
		ProcThreadAttributeList: attrs.List(),
	}
	const flags = windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NO_WINDOW
	if sb == nil {
		err = windows.CreateProcess(app, argv, nil, nil, true, flags, &block[0], cwd, &si.StartupInfo, &pi)
		return pi, err
	}
	// "": Windows gives the account a desktop of its own, not the one of
	// SYSTEM.
	var desktop uint16
	si.Desktop = &desktop
	err = windows.CreateProcessAsUser(sb.token, app, argv, nil, nil, true, flags, &block[0], cwd, &si.StartupInfo, &pi)
	return pi, err
}

func windowsEnvironment(env []string) ([]uint16, error) {
	slices.SortFunc(env, func(a, b string) int { return strings.Compare(strings.ToUpper(a), strings.ToUpper(b)) })
	var block []uint16
	for _, entry := range env {
		s, err := windows.UTF16FromString(entry)
		if err != nil {
			return nil, errors.New("invalid PowerShell environment. Fix: check the host config")
		}
		block = append(block, s...)
	}
	return append(block, 0), nil
}
