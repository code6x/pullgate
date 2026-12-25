package gate

import "log/slog"

// DrainUnused does nothing on Windows: a Windows host has one channel.
func DrainUnused(_, _ string, _ int, _ uint32, _ *slog.Logger) {}
