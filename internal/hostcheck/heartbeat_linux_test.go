package hostcheck

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/state"
)

// The URLs of the tests. The fake server answers for this host name; no
// real service is ever called.
const (
	okURL   = "https://monitor.example.invalid/ping/EXAMPLE"
	failURL = "https://monitor.example.invalid/ping/EXAMPLE/fail"
)

// fakeBeat is a fake heartbeat service over HTTPS.
type fakeBeat struct {
	srv  *httptest.Server
	mu   sync.Mutex
	hits []string // method and path of each request
	code int
	down bool
}

func (b *fakeBeat) paths() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.hits...)
}

// withBeat starts the fake service, writes the URL files (root's
// private files: here the test user's, mode 0600) and points the client
// of the runner at the fake service.
func withBeat(t *testing.T, f *fx, fail bool) *fakeBeat {
	t.Helper()
	b := &fakeBeat{code: 200}
	b.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.hits = append(b.hits, r.Method+" "+r.URL.Path)
		code := b.code
		b.mu.Unlock()
		if r.ContentLength > 0 {
			t.Errorf("the ping has a body")
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "https://other.example.invalid/x", http.StatusFound)
			return
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(b.srv.Close)
	c := NewHTTPClient()
	tr := c.Transport.(*http.Transport)
	pool := x509.NewCertPool()
	pool.AddCert(b.srv.Certificate())
	tr.TLSClientConfig.RootCAs = pool
	tr.TLSClientConfig.ServerName = "example.com" // the name in the test certificate
	addr := b.srv.Listener.Addr().String()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		b.mu.Lock()
		down := b.down
		b.mu.Unlock()
		if down {
			return nil, errors.New("connection refused")
		}
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	f.r.HTTP = c
	f.r.Cfg.HeartbeatURLFile = filepath.Join(f.base, "etc", "heartbeat-url")
	writeURL(t, f.r.Cfg.HeartbeatURLFile, okURL)
	if fail {
		f.r.Cfg.HeartbeatFailURLFile = filepath.Join(f.base, "etc", "heartbeat-fail-url")
		writeURL(t, f.r.Cfg.HeartbeatFailURLFile, failURL)
	}
	f.alive(0)
	return b
}

func writeURL(t *testing.T, p, u string) {
	t.Helper()
	_ = os.Remove(p)
	if err := os.WriteFile(p, []byte(u+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// alive writes the listener's alive file, age old.
func (f *fx) alive(age time.Duration) {
	f.t.Helper()
	p := f.r.AliveFile
	if err := os.WriteFile(p, []byte("x\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
	m := f.now.Add(-age)
	if err := os.Chtimes(p, m, m); err != nil {
		f.t.Fatal(err)
	}
}

// noSecret fails when the secret part of a URL is in s.
func noSecret(t *testing.T, what, s string) {
	t.Helper()
	if strings.Contains(s, "/ping/EXAMPLE") || strings.Contains(s, "EXAMPLE") {
		t.Fatalf("%s holds the heartbeat URL:\n%s", what, s)
	}
}

// TestHeartbeatPingAfterOKWithLiveListener: one GET with no body after a
// run with exit 0 while the listener is alive. The journal has the host
// name only, never the URL; status does not show it either.
func TestHeartbeatPingAfterOKWithLiveListener(t *testing.T) {
	f := newFx(t, "")
	b := withBeat(t, f, true)
	if r := f.run(); r != OK {
		t.Fatalf("run: %s", r)
	}
	if got := b.paths(); len(got) != 1 || got[0] != "GET /ping/EXAMPLE" {
		t.Fatalf("requests %q", got)
	}
	if rec := f.rec(); rec.Ping != PingOK {
		t.Fatalf("record %+v", rec)
	}
	if !strings.Contains(f.logs.String(), "monitor.example.invalid") {
		t.Fatalf("the log does not name the host:\n%s", f.logs.String())
	}
	noSecret(t, "the log", f.logs.String())
	b2, _ := os.ReadFile(f.r.Dir().HostCheckFile())
	noSecret(t, "the record", string(b2))
	noSecret(t, "status", Status(f.r.Cfg, f.rec()))
}

// TestHeartbeatNoPingOnProblemsOrFailure: problems or a failed check
// send no heartbeat ping; the fail URL gets one when it is set, and
// nothing is sent without it (the silence is the alert).
func TestHeartbeatNoPingOnProblemsOrFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		exit int
		fail bool
		want []string
		ping string
	}{
		{"problems", 1, false, nil, PingSilent},
		{"failed", 4, false, nil, PingSilent},
		{"problems-fail-url", 1, true, []string{"GET /ping/EXAMPLE/fail"}, PingFail},
		{"failed-fail-url", 4, true, []string{"GET /ping/EXAMPLE/fail"}, PingFail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t, "")
			b := withBeat(t, f, tc.fail)
			f.set(tc.exit, "x\n")
			f.run()
			if got := b.paths(); strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("requests %q, want %q", got, tc.want)
			}
			if rec := f.rec(); rec.Ping != tc.ping {
				t.Fatalf("ping %q, want %q", rec.Ping, tc.ping)
			}
			noSecret(t, "the log", f.logs.String())
		})
	}
}

// TestHeartbeatNoPingWithDeadListener: exit 0, but the listener unit is
// not active, or its last good poll is too old, or it never polled: no
// heartbeat ping (the fail URL, when set).
func TestHeartbeatNoPingWithDeadListener(t *testing.T) {
	for _, tc := range []string{"inactive", "stale", "missing"} {
		t.Run(tc, func(t *testing.T) {
			f := newFx(t, "")
			b := withBeat(t, f, tc == "stale")
			switch tc {
			case "inactive":
				f.r.ListenerActive = func(context.Context) bool { return false }
			case "stale":
				f.alive(AliveMax + time.Minute)
			case "missing":
				_ = os.Remove(f.r.AliveFile)
			}
			if r := f.run(); r != OK {
				t.Fatalf("run: %s", r)
			}
			got := b.paths()
			if tc == "stale" {
				if len(got) != 1 || got[0] != "GET /ping/EXAMPLE/fail" {
					t.Fatalf("requests %q", got)
				}
				return
			}
			if len(got) != 0 {
				t.Fatalf("requests %q, want none", got)
			}
		})
	}
}

// TestHeartbeatNoPingWithAliveFileOfTheLastBoot: after a quick reboot the
// alive file can be fresh while the new listener never polled Telegram.
// It does not count until the listener writes it in this boot. With an
// uptime that cannot be read, nothing counts.
func TestHeartbeatNoPingWithAliveFileOfTheLastBoot(t *testing.T) {
	f := newFx(t, "")
	b := withBeat(t, f, false)
	f.write("uptime", "180.50 100.00\n") // booted 3 minutes ago
	f.alive(4 * time.Minute)
	for _, up := range []string{"180.50 100.00\n", "", "no number\n", "NaN 1\n"} {
		f.write("uptime", up)
		if r, err := f.r.AfterApply(context.Background(), "config-repo"); err != nil || r != OK {
			t.Fatalf("run: %s %v", r, err)
		}
		if got, rec := b.paths(), f.rec(); len(got) != 0 || rec.Ping != PingSilent {
			t.Fatalf("uptime %q: requests %q, ping %q; want none", up, got, rec.Ping)
		}
	}
	f.write("uptime", "180.50 100.00\n")
	f.alive(2 * time.Minute) // a poll of this boot
	if _, err := f.r.AfterApply(context.Background(), "config-repo"); err != nil {
		t.Fatal(err)
	}
	if got := b.paths(); len(got) != 1 {
		t.Fatalf("requests %q, want one", got)
	}
}

// TestHeartbeatBadURLFile: a URL file that is not root's private file,
// a symlink, or holds an http:// URL is never used, and the error does
// not show the URL.
func TestHeartbeatBadURLFile(t *testing.T) {
	for _, tc := range []string{"mode", "symlink", "http", "two-lines", "user-info"} {
		t.Run(tc, func(t *testing.T) {
			f := newFx(t, "")
			b := withBeat(t, f, false)
			p := f.r.Cfg.HeartbeatURLFile
			switch tc {
			case "mode":
				if err := os.Chmod(p, 0o644); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				real := p + ".real"
				writeURL(t, real, okURL)
				_ = os.Remove(p)
				if err := os.Symlink(real, p); err != nil {
					t.Fatal(err)
				}
			case "http":
				writeURL(t, p, "http://monitor.example.invalid/ping/EXAMPLE")
			case "two-lines":
				writeURL(t, p, okURL+"\n"+okURL)
			case "user-info":
				writeURL(t, p, "https://user:EXAMPLE@monitor.example.invalid/ping/x")
			}
			if r := f.run(); r != OK {
				t.Fatalf("run: %s", r)
			}
			if got := b.paths(); len(got) != 0 {
				t.Fatalf("requests %q, want none", got)
			}
			if rec := f.rec(); rec.Ping != PingBadFile {
				t.Fatalf("ping %q", rec.Ping)
			}
			noSecret(t, "the log", f.logs.String())
		})
	}
}

// TestHeartbeatFailures: a redirect is not followed, an error status, a
// service that is down: the ping failed, it is only logged (with the host
// name, never the URL), and the result of the run stays OK.
func TestHeartbeatFailures(t *testing.T) {
	for _, tc := range []string{"redirect", "status", "down"} {
		t.Run(tc, func(t *testing.T) {
			f := newFx(t, "")
			b := withBeat(t, f, false)
			switch tc {
			case "redirect":
				writeURL(t, f.r.Cfg.HeartbeatURLFile, "https://monitor.example.invalid/redirect")
			case "status":
				b.code = 500
			case "down":
				b.down = true
			}
			if r := f.run(); r != OK {
				t.Fatalf("run: %s, want OK: a failed ping never changes it", r)
			}
			if got := b.paths(); len(got) > 1 {
				t.Fatalf("requests %q: a redirect was followed", got)
			}
			if rec := f.rec(); rec.Ping != PingFailed || rec.Result != state.HostOK {
				t.Fatalf("record %+v", rec)
			}
			noSecret(t, "the log", f.logs.String())
			if !strings.Contains(f.logs.String(), "monitor.example.invalid") {
				t.Fatalf("the log does not name the host:\n%s", f.logs.String())
			}
		})
	}
}

// TestHeartbeatNotSet: with no URL file, no ping and no error.
func TestHeartbeatNotSet(t *testing.T) {
	f := newFx(t, "")
	f.run()
	if rec := f.rec(); rec.Ping != PingNone {
		t.Fatalf("ping %q", rec.Ping)
	}
}

// TestSystemctlPath: the first systemctl that is there. Ubuntu 18.04 has
// only /bin/systemctl.
func TestSystemctlPath(t *testing.T) {
	if len(SystemctlPaths) != 2 || SystemctlPaths[0] != "/usr/bin/systemctl" || SystemctlPaths[1] != "/bin/systemctl" {
		t.Fatalf("paths %q", SystemctlPaths)
	}
	old := SystemctlPaths
	t.Cleanup(func() { SystemctlPaths = old })
	d := t.TempDir()
	usr, bin := filepath.Join(d, "usr-bin"), filepath.Join(d, "bin")
	SystemctlPaths = []string{usr, bin}
	if p := Systemctl(); p != bin {
		t.Fatalf("no systemctl: %s, want the last path, which then fails", p)
	}
	for _, p := range []string{bin, usr} { // only /bin, then both
		if err := os.WriteFile(p, []byte("#!/bin/sh\n[ \"$1\" = is-active ]\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if got := Systemctl(); got != p {
			t.Fatalf("got %s, want %s", got, p)
		}
		if !systemctlActive(context.Background()) {
			t.Fatalf("%s did not run", p)
		}
	}
}
