package listener

import (
	"context"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/telegram"
)

// TestStartWithNoNetwork: systemd starts the listener of Linux again. On
// macOS it waits: install-macos.sh takes one that ends as a bad version.
func TestStartWithNoNetwork(t *testing.T) {
	run := func(macOS bool, url string, limit time.Duration) time.Duration {
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		defer cancel()
		l := &Listener{
			Cfg: &config.Listener{}, TG: telegram.New(url, "123:test"),
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)), MacOS: macOS,
		}
		start := time.Now()
		if err := l.Run(ctx); err == nil || strings.Contains(err.Error(), "123:test") {
			t.Errorf("no error with no network, or one with the token: %v", err)
		}
		return time.Since(start)
	}
	const down = "http://127.0.0.1:1"
	if d := run(false, down, time.Second); d >= time.Second {
		t.Errorf("Linux: it waited %s", d)
	}
	if d := run(true, down, time.Second); d < time.Second {
		t.Errorf("macOS: it ended after %s", d)
	}
	// A version that cannot check certificates is a bad one, also on macOS.
	s := httptest.NewUnstartedServer(http.NotFoundHandler())
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.StartTLS()
	defer s.Close()
	if d := run(true, s.URL, 20*time.Second); d >= 20*time.Second {
		t.Errorf("macOS, with a certificate that is not trusted: it waited %s", d)
	}
}
