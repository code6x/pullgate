package listener

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/telegram"
)

// TestStartWithNoNetwork: systemd starts the listener of Linux again. On
// macOS it waits: install-macos.sh takes one that ends as a bad version.
func TestStartWithNoNetwork(t *testing.T) {
	run := func(macOS bool) time.Duration {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		l := &Listener{
			Cfg: &config.Listener{}, TG: telegram.New("http://127.0.0.1:1", "123:test"),
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)), MacOS: macOS,
		}
		start := time.Now()
		if err := l.Run(ctx); err == nil {
			t.Error("no error with no network")
		}
		return time.Since(start)
	}
	if d := run(false); d >= time.Second {
		t.Errorf("Linux: it waited %s", d)
	}
	if d := run(true); d < time.Second {
		t.Errorf("macOS: it ended after %s", d)
	}
}
