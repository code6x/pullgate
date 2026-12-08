package gate

import (
	"path/filepath"

	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/sink"
)

// openEvents sets the emitter of the sinks; without [[sink]] there is
// none, and no folder is made.
func (e *Env) openEvents() {
	if len(e.Cfg.Sinks) == 0 {
		return
	}
	e.events = &sink.Emitter{Cfg: e.Cfg, Dir: sink.Dir(e.Dir.Path), UID: e.UID, Log: e.Log, Now: e.now}
}

// sinkLines are the lines of the sinks in pullgate status and /status.
func (e *Env) sinkLines() []string {
	if len(e.Cfg.Sinks) == 0 {
		return nil
	}
	return sink.Lines(e.Cfg, filepath.Clean(e.Dir.Path))
}

// sinkAlerts sends the alerts of the sinks (a refused token) as notices,
// at most one a day for each sink. The caller holds the instance lock.
func (e *Env) sinkAlerts() {
	if len(e.Cfg.Sinks) == 0 {
		return
	}
	for _, a := range sink.Alerts(e.Cfg, filepath.Clean(e.Dir.Path), e.now()) {
		e.notice("⚠ " + message.Reason(a) + ".")
	}
}
