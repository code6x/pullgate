package doctor

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/hostcheck"
	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/state"
)

// HostCheckTimer is the timer of the host check (DESIGN.md section 32).
const HostCheckTimer = "pullgate-host-check.timer"

// hostCheck checks the [host_check] table of listener.toml (DESIGN.md
// section 32): the program of the check, the heartbeat URL files, the
// timer, and the age of the last run. It never prints a heartbeat URL.
// With Public (/doctor from Telegram), it checks the owner and mode of
// the URL files but does not read them.
func (d *doc) hostCheck(ctx context.Context, lc *config.Listener) {
	const what = "host check"
	h := lc.HostCheck
	if h == nil {
		d.ok(what, "none ([host_check] is not set in "+lc.Path+")")
		return
	}
	if !d.o.Public {
		// The program and both URL files, as root uses them; the errors
		// name the file, never the URL.
		if err := h.CheckFiles(d.o.UID); err != nil {
			d.problem(what, err.Error())
		}
	} else {
		// /doctor reads no secret: only the owner and mode of the files.
		if err := config.CheckProgram(h.Command[0], d.o.UID); err != nil {
			d.problem(what, "host_check.command: "+err.Error())
		}
		for key, f := range map[string]string{"heartbeat_url_file": h.HeartbeatURLFile, "heartbeat_fail_url_file": h.HeartbeatFailURLFile} {
			if f == "" {
				continue
			}
			err := safedir.CheckParents(filepath.Dir(f), d.o.UID)
			if err == nil {
				err = safedir.CheckFile(f, d.o.UID, true)
			}
			if err != nil {
				d.problem(what, "host_check."+key+": "+err.Error())
			}
		}
	}
	if h.HeartbeatURLFile != "" && h.Every == 0 {
		d.problem(what, "heartbeat_url_file is set, but interval is \"off\": the heartbeat needs the timer runs, or the watcher alerts after each quiet time. Fix: set host_check.interval in "+lc.Path+", such as \"1h\"")
	}
	if d.o.Systemctl != nil && !d.o.BeforeEnable {
		out, _ := d.o.Systemctl(ctx, "is-enabled", HostCheckTimer)
		// Only a state that systemctl names is known; no answer gives no
		// line (as for the drift timer).
		switch out {
		case "disabled", "masked", "masked-runtime", "static", "indirect", "linked", "linked-runtime", "alias", "generated", "transient", "not-found":
			d.problem(what, "[host_check] is set, but "+HostCheckTimer+" is not enabled (systemctl says "+out+"), so no run after a boot and no timer run happen. Fix: systemctl enable --now "+HostCheckTimer)
		}
	}
	rec, err := state.Dir{Path: filepath.Join(d.o.StateDir, state.HostDirName)}.LoadHostCheck()
	if err != nil {
		d.problem(what, err.Error())
		return
	}
	line, _, _ := strings.Cut(hostcheck.Status(h, rec), "\n")
	switch {
	case rec.RunAt.IsZero():
		d.note(what, "not run yet. It runs 3 minutes after a boot and after each apply. To run it now: systemctl start pullgate-host-check.service. If it still does not run: journalctl -u pullgate-host-check.service says which instance it waits for")
	case h.Every > 0 && d.o.Baseline == nil && // a new interval of the config instance: no run could be in time
		d.o.now().Sub(rec.RunAt) > 2*h.Every:
		d.problem(what, "the last run was at "+rec.RunAt.UTC().Format("2006-01-02 15:04 MST")+", more than 2 × interval ago. Fix: check systemctl status "+HostCheckTimer+" and journalctl -u pullgate-host-check.service, which also says which instance it waits for")
	case rec.Result == state.HostOK:
		d.ok(what, line)
	default:
		d.note(what, line+". Fix: pullgate status --host shows the lines of the check")
	}
}
