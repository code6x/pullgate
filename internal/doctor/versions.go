package doctor

import (
	"context"
	"maps"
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

// reloadUnits makes the units run without an old drop-in: a listener or a
// channel that runs keeps its filter until it starts again.
const reloadUnits = "run systemctl daemon-reload, and restart pullgate-listen.service and each running pullgate-channel@NAME.service"

// OldSystemdFix says what to do about the units of NeedDropin.
const OldSystemdFix = "Fix: update the host to systemd 239 or newer, or make a drop-in for each of these units, as the README says in its section on the versions of git and systemd, then run systemctl daemon-reload. The drop-in gives a weaker sandbox"

// NeedDropin returns the units of this version, by name, that cannot
// start on a systemd older than MinSystemd: they name @system-service in
// SystemCallFilter=, and no drop-in in unitDir/UNIT.d resets the list.
func NeedDropin(unitDir string, units map[string]string) []string {
	var need []string
	for _, u := range filteredUnits(unitDir, units) {
		if u.filter.service {
			need = append(need, u.name)
		}
	}
	return need
}

// filteredUnit is a unit of this version that names @system-service, with
// the filter that its drop-ins leave.
type filteredUnit struct {
	name   string
	filter syscallFilter
	resets []string // the names of the drop-ins that reset the list
}

// text names the unit and its drop-ins that reset the list, with more
// after them. No path: a reply to /doctor would hide it.
func (u filteredUnit) text(more string) string {
	return u.name + " (" + strings.Join(u.resets, ", ") + more + ")"
}

func filteredUnits(unitDir string, units map[string]string) []filteredUnit {
	var found []filteredUnit
	for _, n := range slices.Sorted(maps.Keys(units)) {
		u := filteredUnit{name: n}
		if u.filter.read(units[n]); !u.filter.service {
			continue
		}
		// systemd reads the drop-ins in the order of their names, as Glob
		// returns them. One that cannot be read resets nothing.
		files, _ := filepath.Glob(filepath.Join(unitDir, n+".d", "*.conf"))
		for _, p := range files {
			b, _ := os.ReadFile(p) //nolint:gosec // a drop-in of root, only compared
			if u.filter.read(string(b)) {
				u.resets = append(u.resets, filepath.Base(p))
			}
		}
		found = append(found, u)
	}
	return found
}

// syscallFilter is what the SystemCallFilter= lines of a unit and its
// drop-ins leave. The first line, or the first one after a reset, sets the
// type of the list: calls that are allowed, or, with "~", calls that are
// blocked. A later line of the other type only takes calls off the list.
type syscallFilter struct {
	set     bool // a line set the type
	allow   bool // the type is "allowed"
	service bool // a list of allowed calls, and it names @system-service
	blocks  bool // a list of blocked calls, and it is not empty
}

// open reports that no system call is blocked.
func (f syscallFilter) open() bool { return !f.allow && !f.blocks }

// read adds one file, as systemd reads it: only the lines of [Service], a
// line that ends in a backslash goes on in the next one, and quotes do
// not count. An empty SystemCallFilter= is a reset; read reports whether
// the file has one.
func (f *syscallFilter) read(text string) (resets bool) {
	section, line := "", ""
	for l := range strings.SplitSeq(text+"\n", "\n") {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "#") || strings.HasPrefix(t, ";") {
			continue // a comment, also between two parts of one line
		}
		line += l
		if n := len(line) - len(strings.TrimRight(line, `\`)); n%2 == 1 {
			line = line[:len(line)-1] + " "
			continue
		}
		t := strings.TrimSpace(line)
		line = ""
		if strings.HasPrefix(t, "[") {
			section = t
			continue
		}
		k, v, ok := strings.Cut(t, "=")
		if !ok || section != "[Service]" || strings.TrimSpace(k) != "SystemCallFilter" {
			continue
		}
		v = strings.TrimSpace(v)
		if v == "" { // "" in quotes is not empty: it resets nothing
			*f, resets = syscallFilter{}, true
			continue
		}
		v, block := strings.CutPrefix(v, "~")
		if !f.set {
			f.set, f.allow = true, !block
		}
		for w := range strings.FieldsSeq(strings.NewReplacer(`"`, "", "'", "").Replace(v)) {
			name, _, _ := strings.Cut(w, ":") // "GROUP:ERRNO"
			switch {
			case f.allow && !block && name == "@system-service":
				f.service = true
			case !f.allow && block:
				f.blocks = true
			}
		}
	}
	return resets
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
	// One note for all units: a reply to /doctor keeps only its last lines.
	var weak, open []string
	for _, u := range filteredUnits(d.o.UnitDir, d.o.Units) {
		switch {
		case u.filter.open():
			open = append(open, u.text(""))
			weak = append(weak, u.text(": blocks nothing at all"))
		case !u.filter.allow:
			weak = append(weak, u.text(""))
		}
	}
	if v >= MinSystemd {
		d.ok("systemd", strconv.Itoa(v)+": the units need "+strconv.Itoa(MinSystemd)+" or newer")
		if len(weak) > 0 {
			d.note("systemd", "drop-ins for a systemd older than "+strconv.Itoa(MinSystemd)+" are still there and make the sandbox of these units weaker for nothing: "+strings.Join(weak, ", ")+". Fix: remove each file from the folder UNIT.d in "+d.o.UnitDir+", "+reloadUnits)
		}
		return
	}
	// The more serious line comes later, for the same reason.
	need := NeedDropin(d.o.UnitDir, d.o.Units)
	if len(need) == 0 {
		d.note("systemd", "systemd "+strconv.Itoa(v)+" is older than "+strconv.Itoa(MinSystemd)+" and does not know SystemCallFilter=@system-service. The drop-ins in "+d.o.UnitDir+" replace it, so the units start, with a weaker sandbox. Fix, when you can: update the host, then remove these drop-ins, "+reloadUnits)
	}
	if len(open) > 0 {
		d.note("systemd", "with no line SystemCallFilter=~ after the empty one, the drop-ins of these units block no system call at all: "+strings.Join(open, ", ")+". Fix: write them again as the README says in its section on the versions of git and systemd, "+reloadUnits)
	}
	if len(need) > 0 {
		d.problem("systemd", OldSystemd(v, need))
	}
}

// OldSystemd says that the units need cannot start on systemd v.
func OldSystemd(v int, need []string) string {
	return "systemd " + strconv.Itoa(v) + " is older than " + strconv.Itoa(MinSystemd) + " and does not know SystemCallFilter=@system-service, so these units die at their start (SIGSEGV) and log nothing: " + strings.Join(need, ", ") + ". " + OldSystemdFix
}
