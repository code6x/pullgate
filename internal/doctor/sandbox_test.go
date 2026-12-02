package doctor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func (f *fix) sandbox(extra string) {
	f.t.Helper()
	p := filepath.Join(f.base, "etc", name+".toml")
	b, err := os.ReadFile(p)
	if err != nil {
		f.t.Fatal(err)
	}
	f.write("etc/"+name+".toml", strings.Replace(string(b), "[commands]\n", "[commands]\n"+extra, 1), 0o600)
}

func withSystemd(t *testing.T, v int, err error) {
	t.Helper()
	old := systemdVersion
	systemdVersion = func(context.Context) (int, error) { return v, err }
	t.Cleanup(func() { systemdVersion = old })
}

func TestCheckSandboxLine(t *testing.T) {
	for _, c := range []struct {
		name, extra string
		v           int
		err         error
		problems    int
		want        string
	}{
		{"default", "", 255, nil, 0, "note     check sandbox: default (the check user can read the whole system and use the network)"},
		{"systemd", "check_sandbox = \"systemd\"\n", 255, nil, 0, "ok       check sandbox: systemd (no network, 1G, 256 tasks)"},
		{"systemd with network", "check_sandbox = \"systemd\"\ncheck_network = true\ncheck_memory = \"512M\"\ncheck_tasks = 64\n", 248, nil, 0, "ok       check sandbox: systemd (with network (check_network = true), 512M, 64 tasks)"},
		{"systemd too old", "check_sandbox = \"systemd\"\n", 247, nil, 1, "PROBLEM  check sandbox: systemd: this host has systemd 247, but check_sandbox = \"systemd\" needs systemd 248 or newer"},
		{"no systemd", "check_sandbox = \"systemd\"\n", 0, errors.New("no systemd-run"), 1, "PROBLEM  check sandbox: systemd: its version cannot be read"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFix(t)
			f.sandbox(c.extra)
			withSystemd(t, c.v, c.err)
			n := f.run()
			if n != c.problems || !strings.Contains(f.out.String(), c.want) {
				t.Fatalf("%d problems, want %d, and %q:\n%s", n, c.problems, c.want, f.out.String())
			}
			if c.problems > 0 && !strings.Contains(f.out.String(), "Fix: ") {
				t.Fatal("the problem says no fix")
			}
			// /doctor shows the same line.
			pub := RunPublic(context.Background(), f.o)
			if !strings.Contains(pub, c.want) {
				t.Fatalf("/doctor has no %q:\n%s", c.want, pub)
			}
		})
	}
}
