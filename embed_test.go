package pullgate

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestEnableIsTheReadme: Enable, which pullgate bootstrap enables and
// pullgate update re-enables after an update, is the list of units of
// step 5 of bootstrap in the README.
func TestEnableIsTheReadme(t *testing.T) {
	b, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, block, ok := strings.Cut(string(b), "5. **Doctor, then the units.**")
	if !ok {
		t.Fatal("README.md has no step 5 of bootstrap (Doctor, then the units)")
	}
	block, _, _ = strings.Cut(block, "\n\n")
	re := regexp.MustCompile(`pullgate-[a-z-]+(@NAME)?\.(service|timer|path)`)
	var got []string
	for line := range strings.SplitSeq(block, "\n") {
		line, _, _ = strings.Cut(line, "#")
		got = append(got, re.FindAllString(line, -1)...)
	}
	slices.Sort(got)
	want := slices.Clone(Enable)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("the README bootstrap step 5 enables %q, Enable is %q. Fix: change both together", got, want)
	}
	units := Units()
	for _, e := range Enable {
		if _, ok := units[strings.Replace(e, "@NAME.", "@.", 1)]; !ok {
			t.Errorf("%s: no unit file in contrib/systemd", e)
		}
	}
}

// TestUnitsAreEmbedded: the binary carries every file of contrib/systemd.
func TestUnitsAreEmbedded(t *testing.T) {
	entries, err := os.ReadDir("contrib/systemd")
	if err != nil {
		t.Fatal(err)
	}
	units := Units()
	if len(units) != len(entries) {
		t.Fatalf("embedded %d units, contrib/systemd has %d files", len(units), len(entries))
	}
	for _, e := range entries {
		b, _ := os.ReadFile("contrib/systemd/" + e.Name())
		if units[e.Name()] != string(b) {
			t.Errorf("%s: the embedded copy differs", e.Name())
		}
	}
	if b, _ := os.ReadFile("install.sh"); InstallScript != string(b) {
		t.Error("the embedded install.sh differs")
	}
}

// unitKeys reads the key=value lines of a unit file, in order, without
// the comments.
func unitKeys(s string) map[string][]string {
	out := map[string][]string{}
	for line := range strings.SplitSeq(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		k, v, _ := strings.Cut(line, "=")
		out[k] = append(out[k], v)
	}
	return out
}

// TestHostCheckUnitsHaveTheDriftSandbox: both units of the host check
// (DESIGN.md section 32) have every sandbox setting of
// pullgate-drift@.service, with the same value: a read-only file system,
// no CAP_SYS_ADMIN, no mount calls. Only the writable paths differ:
// the folder of the host check and its outbox, nothing of an instance.
func TestHostCheckUnitsHaveTheDriftSandbox(t *testing.T) {
	units := Units()
	drift := unitKeys(units["pullgate-drift@.service"])
	sandbox := []string{
		"ProtectSystem", "ProtectHome", "PrivateTmp", "PrivateDevices", "ProtectKernelTunables",
		"ProtectKernelModules", "ProtectKernelLogs", "ProtectControlGroups", "ProtectClock",
		"ProtectHostname", "NoNewPrivileges", "RestrictSUIDSGID", "RestrictRealtime",
		"LockPersonality", "RestrictNamespaces", "RestrictAddressFamilies",
		"SystemCallArchitectures", "CapabilityBoundingSet", "AmbientCapabilities",
		"SystemCallFilter", "SystemCallErrorNumber", "KillMode", "UMask", "Type",
	}
	for _, k := range sandbox {
		if len(drift[k]) == 0 {
			t.Fatalf("pullgate-drift@.service has no %s; fix this test", k)
		}
	}
	for name, exec := range map[string]string{
		"pullgate-host-check.service":  "/usr/local/bin/pullgate host-check",
		"pullgate-host-check@.service": "/usr/local/bin/pullgate host-check --after-apply %i",
	} {
		u, ok := units[name]
		if !ok {
			t.Fatalf("%s is not in contrib/systemd", name)
		}
		got := unitKeys(u)
		for _, k := range sandbox {
			if !slices.Equal(got[k], drift[k]) {
				t.Errorf("%s: %s=%q, pullgate-drift@.service has %q", name, k, got[k], drift[k])
			}
		}
		if want := []string{"-/var/lib/pullgate/_host -/var/spool/pullgate/_host/outbox"}; !slices.Equal(got["ReadWritePaths"], want) {
			t.Errorf("%s: ReadWritePaths=%q, want %q", name, got["ReadWritePaths"], want)
		}
		if !slices.Equal(got["ExecStart"], []string{exec}) {
			t.Errorf("%s: ExecStart=%q, want %q", name, got["ExecStart"], exec)
		}
		if !slices.Equal(got["Environment"], []string{"PULLGATE_HOST_CHECK_UNIT=1"}) {
			t.Errorf("%s: Environment=%q", name, got["Environment"])
		}
		// Only the fixed prepare step runs outside the sandbox ("+").
		if !slices.Equal(got["ExecStartPre"], []string{"+/usr/local/bin/pullgate host-check --prepare"}) {
			t.Errorf("%s: ExecStartPre=%q", name, got["ExecStartPre"])
		}
		for _, k := range []string{"User", "ExecStartPost", "ExecStopPost", "CapabilityBoundingSet"} {
			if k == "CapabilityBoundingSet" {
				if strings.Contains(strings.Join(got[k], " "), "CAP_SYS_ADMIN") {
					t.Errorf("%s: it keeps CAP_SYS_ADMIN", name)
				}
				continue
			}
			if len(got[k]) > 0 {
				t.Errorf("%s: %s is set", name, k)
			}
		}
	}
	timer := unitKeys(units["pullgate-host-check.timer"])
	if len(timer["OnUnitInactiveSec"]) != 1 || len(timer["OnBootSec"]) != 1 || len(timer["Unit"]) != 0 {
		t.Errorf("pullgate-host-check.timer: %q", timer)
	}
	if !slices.Contains(Enable, "pullgate-host-check.timer") {
		t.Error("pullgate-host-check.timer is not in Enable, so /update does not enable it")
	}
}

// TestHostStatusUnits: the units of /host (DESIGN.md section 32). The path
// unit watches only the request; the service answers from the record, with
// no network, and can write only the folder and the spool of the host
// check. The path unit is in Enable.
func TestHostStatusUnits(t *testing.T) {
	units := Units()
	path := unitKeys(units["pullgate-host-status.path"])
	if !slices.Equal(path["PathExists"], []string{"/var/spool/pullgate/_host/check/request"}) || len(path["DirectoryNotEmpty"]) != 0 ||
		!slices.Equal(path["Unit"], []string{"pullgate-host-status.service"}) || len(path["TriggerLimitBurst"]) != 1 {
		t.Errorf("pullgate-host-status.path: %q", path)
	}
	svc := unitKeys(units["pullgate-host-status.service"])
	for k, want := range map[string]string{
		"ExecStart": "/usr/local/bin/pullgate host-check --answer", "ExecStartPre": "-+/usr/local/bin/pullgate host-check --prepare", "Type": "oneshot",
		"ProtectSystem": "strict", "ReadWritePaths": "-/var/lib/pullgate/_host -/var/spool/pullgate/_host",
		"PrivateNetwork": "yes", "NoNewPrivileges": "yes", "RestrictAddressFamilies": "AF_UNIX",
		"CapabilityBoundingSet": "CAP_CHOWN CAP_FOWNER CAP_DAC_OVERRIDE", "KillMode": "control-group",
	} {
		if !slices.Equal(svc[k], []string{want}) {
			t.Errorf("pullgate-host-status.service: %s=%q, want %q", k, svc[k], want)
		}
	}
	for _, k := range []string{"User", "ExecStartPost", "ExecStopPost", "Environment"} {
		if len(svc[k]) > 0 {
			t.Errorf("pullgate-host-status.service: %s is set", k)
		}
	}
	if !slices.Contains(Enable, "pullgate-host-status.path") || slices.Contains(Enable, "pullgate-host-status.service") {
		t.Error("Enable must have pullgate-host-status.path, and not its service")
	}
}

// TestRebootUnits: the units of /reboot (DESIGN.md section 33): the
// service runs pullgate reboot as root, the path unit watches only the
// request and the inbox of /reboot, the timer runs after a boot, and both
// are in Enable, so bootstrap and /update enable them.
func TestRebootUnits(t *testing.T) {
	units := Units()
	svc := unitKeys(units["pullgate-reboot.service"])
	if !slices.Equal(svc["ExecStart"], []string{"/usr/local/bin/pullgate reboot"}) || !slices.Equal(svc["Type"], []string{"oneshot"}) {
		t.Errorf("pullgate-reboot.service: %q", svc)
	}
	for _, k := range []string{"User", "ExecStartPre", "ExecStartPost", "ExecStopPost", "Environment"} {
		if len(svc[k]) > 0 {
			t.Errorf("pullgate-reboot.service: %s is set", k)
		}
	}
	path := unitKeys(units["pullgate-reboot.path"])
	if !slices.Equal(path["PathExists"], []string{"/var/spool/pullgate/_reboot/check/request"}) ||
		!slices.Equal(path["DirectoryNotEmpty"], []string{"/var/spool/pullgate/_reboot/inbox"}) ||
		!slices.Equal(path["Unit"], []string{"pullgate-reboot.service"}) || len(path["TriggerLimitBurst"]) != 1 {
		t.Errorf("pullgate-reboot.path: %q", path)
	}
	timer := unitKeys(units["pullgate-reboot.timer"])
	if len(timer["OnBootSec"]) != 1 || len(timer["OnUnitInactiveSec"]) != 1 || len(timer["Unit"]) != 0 {
		t.Errorf("pullgate-reboot.timer: %q", timer)
	}
	for _, u := range []string{"pullgate-reboot.timer", "pullgate-reboot.path"} {
		if !slices.Contains(Enable, u) {
			t.Errorf("%s is not in Enable, so bootstrap and /update do not enable it", u)
		}
	}
	if slices.Contains(Enable, "pullgate-reboot.service") {
		t.Error("pullgate-reboot.service must not be enabled: its path and timer start it")
	}
}

// TestAddUnits: the units of pullgate add (DESIGN.md section 34). The
// service runs pullgate add as root, the path unit watches the request
// and the inbox of /add and the folder of the add requests, the timer
// runs after a boot, and both are in Enable.
func TestAddUnits(t *testing.T) {
	units := Units()
	svc := unitKeys(units["pullgate-add.service"])
	if !slices.Equal(svc["ExecStart"], []string{"/usr/local/bin/pullgate add"}) || !slices.Equal(svc["Type"], []string{"oneshot"}) {
		t.Errorf("pullgate-add.service: %q", svc)
	}
	for _, k := range []string{"User", "ExecStartPre", "ExecStartPost", "ExecStopPost", "Environment"} {
		if len(svc[k]) > 0 {
			t.Errorf("pullgate-add.service: %s is set", k)
		}
	}
	path := unitKeys(units["pullgate-add.path"])
	if !slices.Equal(path["PathExists"], []string{"/var/spool/pullgate/_add/check/request", "/var/spool/pullgate/_add/check/add-request"}) ||
		!slices.Equal(path["DirectoryNotEmpty"], []string{"/var/spool/pullgate/_add/inbox"}) ||
		!slices.Equal(path["PathChanged"], []string{"/etc/pullgate/add"}) ||
		!slices.Equal(path["Unit"], []string{"pullgate-add.service"}) || len(path["TriggerLimitBurst"]) != 1 {
		t.Errorf("pullgate-add.path: %q", path)
	}
	timer := unitKeys(units["pullgate-add.timer"])
	if len(timer["OnBootSec"]) != 1 || len(timer["OnUnitInactiveSec"]) != 1 || len(timer["Unit"]) != 0 {
		t.Errorf("pullgate-add.timer: %q", timer)
	}
	for _, u := range []string{"pullgate-add.timer", "pullgate-add.path"} {
		if !slices.Contains(Enable, u) {
			t.Errorf("%s is not in Enable, so bootstrap and /update do not enable it", u)
		}
	}
	if slices.Contains(Enable, "pullgate-add.service") {
		t.Error("pullgate-add.service must not be enabled: its path and timer start it")
	}
}
