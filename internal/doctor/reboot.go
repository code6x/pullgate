package doctor

import (
	"strconv"
	"strings"

	"github.com/code6x/pullgate/internal/config"
)

// reboot checks /reboot (DESIGN.md section 33): the reboot command of
// [reboot] is a gate file, and who may send /reboot. The units are in the
// check of the units (Enable).
func (d *doc) reboot(lc *config.Listener) {
	const what = "reboot"
	if c := lc.Reboot.Command; len(c) > 0 {
		if err := config.CheckProgram(c[0], d.o.UID); err != nil {
			d.problem(what, "reboot.command: "+err.Error())
		}
	}
	var who []string
	for _, a := range lc.Approvers {
		if a.Reboot {
			who = append(who, a.Name+" ("+a.Channel+")")
		}
	}
	if len(who) == 0 {
		d.ok(what, "/reboot is off: no [[approver]] has reboot = true")
		return
	}
	if d.o.Public {
		// /doctor names no person.
		d.ok(what, "/reboot allowed for "+strconv.Itoa(len(who))+" approvers")
		return
	}
	d.ok(what, "/reboot allowed for "+strings.Join(who, ", "))
}
