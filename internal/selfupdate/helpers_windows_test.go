package selfupdate

import (
	"context"
	"os"
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/code6x/pullgate/internal/spool"
)

// Windows has no such IDs.
var (
	testUID    uint32
	testOwners spool.Owners
)

func protectedTemp(t *testing.T) string { return t.TempDir() }

// openFolder lets every user change the folder p.
func openFolder(t *testing.T, p string) {
	t.Helper()
	if out, err := exec.Command("icacls.exe", p, "/grant", "*S-1-5-32-545:(OI)(CI)(M)").CombinedOutput(); err != nil {
		t.Fatalf("icacls: %v: %s", err, out)
	}
}

// shortProcess starts a process that ends after about a second.
func shortProcess(t *testing.T) (pid uint32, started int64) {
	cmd := exec.Command("ping.exe", "-n", "2", "-w", "100", "127.0.0.1")
	if err := cmd.Start(); err != nil {
		t.Error(err)
		return 0, 0
	}
	pid = uint32(cmd.Process.Pid)
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		t.Error(err)
		return 0, 0
	}
	defer func() { _ = windows.CloseHandle(h) }()
	started, _ = processStart(h)
	go func() { _ = cmd.Wait() }()
	return pid, started
}

// TestUnsafeState: a state file that others can change is refused.
func TestUnsafeState(t *testing.T) {
	r := newSwapRig(t, phaseReady)
	if out, err := exec.Command("icacls.exe", r.u.stateFile(), "/grant", "*S-1-5-32-545:(M)").CombinedOutput(); err != nil {
		t.Fatalf("icacls: %v: %s", err, out)
	}
	if _, err := r.u.FinishUpdate(context.Background()); err == nil {
		t.Fatal("a state file that every user can change was used")
	}
	if b, _ := os.ReadFile(r.u.Bin); string(b) != "old" {
		t.Fatalf("pullgate.exe is %q", b)
	}
}
