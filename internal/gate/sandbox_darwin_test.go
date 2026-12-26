package gate

import (
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/state"
)

// TestProcessesOf: a process that runs is counted, one that ended is not,
// also when nobody waited for it yet.
func TestProcessesOf(t *testing.T) {
	has := func(pid int) bool {
		t.Helper()
		ps, err := processesOf(os.Getuid())
		if err != nil {
			t.Fatal(err)
		}
		return ps[int32(pid)]
	}
	cmd := exec.Command("/bin/sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Wait() }()
	if !has(cmd.Process.Pid) {
		t.Error("a process that runs is not counted")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	for i := 0; has(cmd.Process.Pid); i++ {
		if i > 100 {
			t.Fatal("a killed process is still counted")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if ps, err := processesOf(399_999); err != nil || len(ps) != 0 {
		t.Errorf("a user with no process: %v, %v", ps, err)
	}
}

// TestStateACL: root does not use a state folder, a state file or a pause
// file that an ACL lets another user change.
func TestStateACL(t *testing.T) {
	acl := func(p string) {
		t.Helper()
		if out, err := exec.Command("/bin/chmod", "+a", "everyone allow write", p).CombinedOutput(); err != nil {
			t.Fatalf("chmod +a: %v %s", err, out)
		}
		t.Cleanup(func() { _ = exec.Command("/bin/chmod", "-N", p).Run() })
	}
	d := state.Dir{Path: t.TempDir() + "/x"}
	if err := d.Ensure(); err != nil {
		t.Fatal(err)
	}
	if err := d.Save(&state.State{Version: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Load(); err != nil {
		t.Fatal(err)
	}
	acl(d.Path + "/state.json")
	if _, err := d.Load(); err == nil {
		t.Error("a state file with an ACL was read")
	}
	acl(d.Path)
	if err := d.Ensure(); err == nil {
		t.Error("a state folder with an ACL passes")
	}
}
