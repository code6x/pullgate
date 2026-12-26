package doctor

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/code6x/pullgate/internal/gitx"
)

// MinSystemd is the oldest systemd that runs the shipped units as they
// are: the group @system-service of SystemCallFilter= came in systemd
// 239. An older one ignores the name and keeps an allow list that is
// nearly empty, so the unit dies with SIGSEGV and logs nothing
// (code6x/pullgate#233).
const MinSystemd = 239

// OldSystemdFix says what to do about the units of NeedDropin.
const OldSystemdFix = "Fix: update the host to systemd 239 or newer, or make a drop-in for each of these units, as the README says in its section on the versions of git and systemd, then run systemctl daemon-reload. The drop-in gives a weaker sandbox"

// NeedDropin returns the units of this version, by name, that cannot
// start on a systemd older than MinSystemd: they name @system-service in
// SystemCallFilter=, and no drop-in in unitDir/UNIT.d resets the list.
func NeedDropin(unitDir string, units map[string]string) []string {
	var need []string
	for n, text := range units {
		if !allowsSystemService(text) {
			continue
		}
		// systemd reads the drop-ins in the order of their names, as Glob
		// returns them. One that cannot be read resets nothing.
		files, _ := filepath.Glob(filepath.Join(unitDir, n+".d", "*.conf"))
		for _, p := range files {
			b, _ := os.ReadFile(p) //nolint:gosec // a drop-in of root, only compared
			text += "\n" + string(b)
		}
		if allowsSystemService(text) {
			need = append(need, n)
		}
	}
	slices.Sort(need)
	return need
}

// allowsSystemService reports whether the allow list of the unit text
// names @system-service. An empty SystemCallFilter= resets the list.
func allowsSystemService(text string) bool {
	allows := false
	for l := range strings.SplitSeq(text, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), "=")
		if !ok || strings.TrimSpace(k) != "SystemCallFilter" {
			continue
		}
		v = strings.TrimSpace(v)
		switch {
		case v == "":
			allows = false
		case !strings.HasPrefix(v, "~") && slices.Contains(strings.Fields(v), "@system-service"):
			allows = true
		}
	}
	return allows
}

// git checks the version of git, as every git command of pullgate does,
// and reports whether git can be used.
func (d *doc) git(ctx context.Context) bool {
	v, err := (&gitx.Git{Home: "/"}).CheckVersion(ctx)
	if err != nil {
		d.problem("git", err.Error())
		return false
	}
	d.ok("git", v+": pullgate needs "+gitx.MinVersion+" or newer")
	return true
}

// systemd checks that this systemd can start the shipped units.
func (d *doc) systemd(ctx context.Context) {
	v, err := systemdVersion(ctx)
	if err != nil {
		d.problem("systemd", "its version cannot be read ("+err.Error()+"), so it is not known whether the units start: they need systemd "+strconv.Itoa(MinSystemd)+" or newer. Fix: run systemctl show --property=Version as root and fix what it says")
		return
	}
	if v >= MinSystemd {
		d.ok("systemd", strconv.Itoa(v)+": the units need "+strconv.Itoa(MinSystemd)+" or newer")
		return
	}
	if need := NeedDropin(d.o.UnitDir, d.o.Units); len(need) > 0 {
		d.problem("systemd", OldSystemd(v, need))
		return
	}
	d.note("systemd", "systemd "+strconv.Itoa(v)+" is older than "+strconv.Itoa(MinSystemd)+" and does not know SystemCallFilter=@system-service. The drop-ins in "+d.o.UnitDir+" replace it, so the units start, with a weaker sandbox. Fix, when you can: update the host, then remove these drop-ins")
}

// OldSystemd says that the units need cannot start on systemd v.
func OldSystemd(v int, need []string) string {
	return "systemd " + strconv.Itoa(v) + " is older than " + strconv.Itoa(MinSystemd) + " and does not know SystemCallFilter=@system-service, so these units die at their start (SIGSEGV) and log nothing: " + strings.Join(need, ", ") + ". " + OldSystemdFix
}
