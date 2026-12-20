package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestReboot: doctor shows who may send /reboot, and checks the reboot
// command of [reboot] as a gate file (DESIGN.md section 33).
func TestReboot(t *testing.T) {
	f := newFix(t)
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "reboot: /reboot allowed for owner") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	lp := filepath.Join(f.base, "etc", "listener.toml")
	base, _ := os.ReadFile(lp)
	f.write("bin/reboot.sh", "#!/bin/sh\nexit 0\n", 0o755)
	f.write("etc/listener.toml", string(base)+"\n[reboot]\ncommand = [\""+filepath.Join(f.base, "bin/reboot.sh")+"\", \"now\"]\n", 0o600)
	if n := f.run(); n != 0 {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	_ = os.Chmod(filepath.Join(f.base, "bin/reboot.sh"), 0o777)
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "reboot.command") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
}
