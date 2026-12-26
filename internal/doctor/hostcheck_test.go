package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/owned"
	"github.com/code6x/pullgate/internal/state"
)

// TestHostCheck: doctor checks [host_check] (DESIGN.md section 32): the
// program, the URL files (never printed), the timer, a heartbeat with
// interval = "off", and the age of the last run.
func TestHostCheck(t *testing.T) {
	f := newFix(t)
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "host check: none") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	lp := filepath.Join(f.base, "etc", "listener.toml")
	base, _ := os.ReadFile(lp)
	url := filepath.Join(f.base, "etc", "heartbeat-url")
	f.write("etc/heartbeat-url", "https://monitor.example.invalid/ping/EXAMPLE\n", 0o600)
	set := func(extra string) {
		f.write("etc/listener.toml", string(base)+"\n[host_check]\ncommand = [\""+filepath.Join(f.base, "bin/apply.sh")+"\"]\n"+extra, 0o600)
	}
	set("heartbeat_url_file = \"" + url + "\"\n")
	f.enabled[HostCheckTimer] = "enabled"
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "host check: not run yet") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	// The timer is off.
	delete(f.enabled, HostCheckTimer)
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), HostCheckTimer+" is not enabled") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	f.enabled[HostCheckTimer] = "enabled"
	// A heartbeat needs the timer runs.
	set("interval = \"off\"\nheartbeat_url_file = \"" + url + "\"\n")
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "heartbeat_url_file is set, but interval is \"off\"") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	// A URL file that others can read, or with http://: a problem, and
	// the URL is never printed.
	set("heartbeat_url_file = \"" + url + "\"\n")
	_ = os.Chmod(url, 0o644)
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "host_check.heartbeat_url_file") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	f.write("etc/heartbeat-url", "http://monitor.example.invalid/ping/EXAMPLE\n", 0o600)
	_ = os.Chmod(url, 0o600)
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "https://") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	if strings.Contains(f.out.String(), "EXAMPLE") {
		t.Fatalf("doctor printed the URL:\n%s", f.out.String())
	}
	f.write("etc/heartbeat-url", "https://monitor.example.invalid/ping/EXAMPLE\n", 0o600)
	// A program that others can write.
	_ = os.Chmod(filepath.Join(f.base, "bin/apply.sh"), 0o777)
	if n := f.run(); n < 1 || !strings.Contains(f.out.String(), "host_check.command") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	_ = os.Chmod(filepath.Join(f.base, "bin/apply.sh"), 0o700)
	// The age of the last run.
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	f.o.Now = func() time.Time { return now }
	hd := state.Dir{Path: filepath.Join(f.o.StateDir, state.HostDirName)}
	if err := os.Mkdir(hd.Path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := hd.SaveHostCheck(&state.HostCheck{RunAt: now.Add(-30 * time.Minute), Result: state.HostOK, Trigger: "timer", Ping: "ok", PingAt: now}); err != nil {
		t.Fatal(err)
	}
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "host check: OK (last run 2026-12-10 11:30 UTC, timer)") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	now = now.Add(2 * time.Hour)
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "more than 2 × interval ago") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	// In an apply of the config instance the interval may be a new one.
	b, err := owned.Load(f.o.StateDir, f.o.UID)
	if err != nil {
		t.Fatal(err)
	}
	if b == nil {
		b = map[string]string{}
	}
	f.o.Baseline = b
	if n := f.run(); n != 0 || strings.Contains(f.out.String(), "more than 2 × interval ago") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	if strings.Contains(f.out.String(), "EXAMPLE") {
		t.Fatalf("doctor printed the URL:\n%s", f.out.String())
	}
}
