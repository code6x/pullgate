package doctor

import (
	"errors"
	"io/fs"
	"strings"

	"github.com/code6x/pullgate/internal/state"
)

// updateLock checks what keeps the lock of the updates from everybody
// (code6x/pullgate#285): a folder _update that others can write, and a change
// of the host's config that was cut off and is not put back (DESIGN.md
// section 38). While one of them stays, /add, /reboot and bootstrap do nothing.
func (d *doc) updateLock() {
	const what = "lock of the updates"
	const stops = ". Until then an add, a reboot from the chat and a bootstrap do nothing" // no "/add": /doctor would show it as a path
	if d.o.StateDir == "" {
		return
	}
	bad := false
	look := func(err error) {
		if err == nil {
			return
		}
		bad = true
		if errors.Is(err, fs.ErrPermission) {
			d.note(what, "not checked: only root can read it. Fix: run pullgate doctor as root")
			return
		}
		text := err.Error()
		if !strings.Contains(text, "Fix: ") { // the plain error of a read
			text += ". Fix: check the disk, and that " + d.o.StateDir + " and the folders in it are folders of root"
		}
		d.problem(what, text+stops)
	}
	look(state.CheckUpdateLock(d.o.StateDir, d.o.UID))
	name, alive, err := state.ConfigChange(d.o.StateDir)
	if err == nil && name != "" && !alive {
		err = state.ConfigCutOff(name)
	}
	look(err)
	switch {
	case bad:
	case alive:
		d.ok(what, "a change of the config of this host by "+name+" runs now")
	case state.UpdateLockHeld(d.o.StateDir):
		// No problem: doctor also runs while a bootstrap holds it.
		d.note(what, "a command of pullgate holds it now, so an add and a reboot from the chat wait. When this stays, see what runs: systemctl status pullgate-update.service; ps aux | grep pullgate")
	default:
		d.ok(what, "its folder is safe, and no change of the config of this host was cut off")
	}
}
