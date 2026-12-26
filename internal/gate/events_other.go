//go:build !linux

package gate

// Sinks work only on Linux: the config refuses [[sink]] elsewhere.
func (e *Env) openEvents()         {}
func (e *Env) sinkLines() []string { return nil }
func (e *Env) sinkAlerts()         {}
