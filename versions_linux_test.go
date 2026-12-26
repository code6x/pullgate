package pullgate

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/doctor"
	"github.com/code6x/pullgate/internal/gitx"
)

func readme(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestReadmeNamesTheVersions: the README names the oldest git and the
// oldest systemd that the code takes (code6x/pullgate#233), and has the
// section that the errors name.
func TestReadmeNamesTheVersions(t *testing.T) {
	text := strings.Join(strings.Fields(readme(t)), " ")
	sd := strconv.Itoa(doctor.MinSystemd)
	for _, w := range []string{
		"needs `git` " + gitx.MinVersion + " or newer and `ssh`, and on Linux systemd " + sd + " or newer",
		"### The versions of git and systemd",
		"**git " + gitx.MinVersion + " or newer.**",
		"**systemd " + sd + " or newer.**",
		"Git for Windows (" + gitx.MinVersion + " or newer)",
	} {
		if !strings.Contains(text, w) {
			t.Errorf("README.md has no %q", w)
		}
	}
}

// TestOldSystemdDropins runs the commands of the README for a systemd
// before 239, and compares each drop-in with its unit: it resets the
// filter and keeps every "~" line of the unit. Then no unit needs one more.
func TestOldSystemdDropins(t *testing.T) {
	_, block, ok := strings.Cut(readme(t), "<!-- old-systemd -->\n```sh\n")
	if !ok {
		t.Fatal("README.md has no block <!-- old-systemd -->")
	}
	block, _, _ = strings.Cut(block, "```\n")
	const dir, reload = "/etc/systemd/system", "\nsystemctl daemon-reload\n"
	if !strings.HasSuffix(block, reload) || strings.Count(block, dir) != 2 {
		t.Fatalf("the block changed; fix this test:\n%s", block)
	}
	d := t.TempDir()
	script := strings.ReplaceAll(strings.TrimSuffix(block, reload), dir, d)
	if strings.Contains(script, "/etc") || strings.Contains(script, "systemctl ") {
		t.Fatalf("the test would change this machine:\n%s", script)
	}
	units := Units()
	need := doctor.NeedDropin(d, units)
	if len(need) == 0 {
		t.Fatal("no unit has @system-service; fix this test")
	}
	if out, err := exec.Command("sh", "-euc", script).CombinedOutput(); err != nil {
		t.Fatalf("the block of the README: %v\n%s", err, out)
	}
	if left := doctor.NeedDropin(d, units); len(left) != 0 {
		t.Errorf("still without a drop-in: %q", left)
	}
	made, err := filepath.Glob(filepath.Join(d, "*", "*"))
	if err != nil || len(made) != len(need) {
		t.Errorf("made %q (%v), want one for each of %q", made, err, need)
	}
	for _, n := range need {
		b, err := os.ReadFile(filepath.Join(d, n+".d", "50-old-systemd.conf"))
		if err != nil {
			t.Error(err)
			continue
		}
		text := string(b)
		lines := unitKeys(text)["SystemCallFilter"]
		if !strings.HasPrefix(text, "[Service]\n") || strings.Count(text, "\n") != 3 || len(lines) != 2 || lines[0] != "" || !strings.HasPrefix(lines[1], "~@") {
			t.Errorf("%s: the drop-in must reset the list and then only block groups:\n%s", n, text)
			continue
		}
		var deny []string
		for _, l := range unitKeys(units[n])["SystemCallFilter"] {
			if strings.HasPrefix(l, "~") {
				deny = append(deny, l)
			}
		}
		switch len(deny) {
		case 1:
			if lines[1] != deny[0] {
				t.Errorf("%s: the drop-in blocks %q, the unit %q", n, lines[1], deny[0])
			}
		case 0:
			// The wake unit only: the groups of the run unit, without
			// @resources, which @system-service allows.
			run := unitKeys(units["pullgate-run@.service"])["SystemCallFilter"][1]
			if want := strings.Replace(run, "~@resources ", "~", 1); n != "pullgate-channel-wake.service" || lines[1] != want {
				t.Errorf("%s: the drop-in blocks %q, want %q", n, lines[1], want)
			}
		default:
			t.Errorf("%s has %d \"~\" lines; the drop-in of the README keeps one", n, len(deny))
		}
	}
}
