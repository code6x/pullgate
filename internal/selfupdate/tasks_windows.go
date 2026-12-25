package selfupdate

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"

	"github.com/code6x/pullgate/internal/state"
)

// The tasks in Task Scheduler. install.ps1 makes AgentTask.
const (
	AgentTask  = `\pullgate`
	UpdateTask = `\pullgate-update`
)

// Tasks is what an update needs from Task Scheduler.
type Tasks interface {
	// Check fails when the task of the agent does not exist.
	Check(ctx context.Context) error
	StartAgent(ctx context.Context) error
	StopAgent(ctx context.Context) error
	// StartUpdate makes the update task, which runs "exe update-install"
	// as SYSTEM now and at each boot until RemoveUpdate.
	StartUpdate(ctx context.Context, exe string) error
	RemoveUpdate(ctx context.Context) error
}

// Schtasks is Tasks with the schtasks.exe of Windows.
type Schtasks struct{}

func schtasks(ctx context.Context, args ...string) error {
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return fmt.Errorf("find Task Scheduler: %w. Fix: check the Windows installation", err)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(system, "schtasks.exe"), args...) //nolint:gosec // the program of Windows, with fixed arguments and paths of pullgate
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("schtasks %s %s: %w: %s", args[0], args[2], err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Check implements Tasks.
func (Schtasks) Check(ctx context.Context) error {
	if err := schtasks(ctx, "/Query", "/TN", AgentTask); err != nil {
		return fmt.Errorf("the pullgate boot task does not exist: %w. Fix: run install.ps1 as an administrator", err)
	}
	return nil
}

// StartAgent implements Tasks.
func (Schtasks) StartAgent(ctx context.Context) error { return schtasks(ctx, "/Run", "/TN", AgentTask) }

// StopAgent implements Tasks.
func (Schtasks) StopAgent(ctx context.Context) error { return schtasks(ctx, "/End", "/TN", AgentTask) }

// RemoveUpdate implements Tasks.
func (Schtasks) RemoveUpdate(ctx context.Context) error {
	return schtasks(ctx, "/Delete", "/TN", UpdateTask, "/F")
}

// StartUpdate implements Tasks.
func (Schtasks) StartUpdate(ctx context.Context, exe string) error {
	p := filepath.Join(filepath.Dir(exe), "update-task.xml")
	if err := state.WriteFileAtomic(p, taskXML(exe), 0o600); err != nil {
		return err
	}
	defer func() { _ = os.Remove(p) }()
	// Always a new task: a task with this name that is there already is
	// removed, never changed, so nothing of it stays (such as who may
	// change it). Without /F, /Create fails when one is still there.
	_ = Schtasks{}.RemoveUpdate(ctx)
	if err := schtasks(ctx, "/Create", "/TN", UpdateTask, "/XML", p); err != nil {
		return err
	}
	return schtasks(ctx, "/Run", "/TN", UpdateTask)
}

// taskXML is the update task: as SYSTEM, at boot, also on battery (the
// defaults of schtasks /Create do not start a task on battery).
func taskXML(exe string) []byte {
	var name, dir bytes.Buffer
	_ = xml.EscapeText(&name, []byte(exe))
	_ = xml.EscapeText(&dir, []byte(filepath.Dir(exe)))
	text := `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>Finishes an approved update of pullgate, then removes itself.</Description></RegistrationInfo>
  <Triggers><BootTrigger><Enabled>true</Enabled></BootTrigger></Triggers>
  <Principals><Principal id="Author"><UserId>S-1-5-18</UserId><RunLevel>HighestAvailable</RunLevel></Principal></Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowHardTerminate>true</AllowHardTerminate>
    <StartWhenAvailable>true</StartWhenAvailable>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
    <ExecutionTimeLimit>PT3H</ExecutionTimeLimit>
  </Settings>
  <Actions Context="Author"><Exec><Command>` + name.String() + `</Command><Arguments>update-install</Arguments><WorkingDirectory>` + dir.String() + `</WorkingDirectory></Exec></Actions>
</Task>
`
	out := []byte{0xff, 0xfe}
	for _, c := range utf16.Encode([]rune(text)) {
		out = binary.LittleEndian.AppendUint16(out, c)
	}
	return out
}
