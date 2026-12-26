package hostcheck

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"github.com/code6x/pullgate/internal/config"
)

// The values of the record's ping field. None of them holds the URL.
const (
	PingOK      = "ok"       // the heartbeat URL answered 2xx
	PingFail    = "fail"     // the fail URL answered 2xx
	PingNone    = "none"     // no heartbeat_url_file
	PingSilent  = "silent"   // no ping, on purpose: the watcher alerts
	PingFailed  = "failed"   // a ping was tried and did not get 2xx
	PingBadFile = "bad-file" // a URL file did not pass its check
)

// errRedirect refuses every redirect: a redirect could send the ping,
// and so the secret path, to another host.
var errRedirect = errors.New("redirect refused")

// NewHTTPClient is the client of the heartbeat: no proxy from the
// environment, TLS 1.2 or newer, no redirects, PingTimeout.
func NewHTTPClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	return &http.Client{
		Transport:     t,
		Timeout:       PingTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect },
	}
}

// heartbeat pings the heartbeat URL after a run with exit 0, while the
// listener is alive. Else it pings the fail URL, when one is set, and
// stays silent otherwise: the watcher outside the host alerts on the
// silence. It returns what it did, for the record. A failed ping is only
// logged, with the host name of the URL and never the URL: it never
// changes the result of the run, or of an apply.
func (r *Runner) heartbeat(ctx context.Context, ok bool) string {
	if r.Cfg.HeartbeatURLFile == "" {
		return PingNone
	}
	alive, why := false, "the check did not end with exit 0"
	if ok {
		alive, why = r.listenerAlive(ctx)
	}
	if alive {
		return r.ping(ctx, r.Cfg.HeartbeatURLFile, PingOK)
	}
	if r.Cfg.HeartbeatFailURLFile == "" {
		r.Log.Warn("no heartbeat ping: " + why + "; the watcher alerts on the silence")
		return PingSilent
	}
	r.Log.Warn("heartbeat: a fail ping, because " + why)
	return r.ping(ctx, r.Cfg.HeartbeatFailURLFile, PingFail)
}

// ping sends one HTTPS GET with no body to the URL in file. The URL is
// read only after the check of its file (root, 0600, not a symlink).
func (r *Runner) ping(ctx context.Context, file, done string) string {
	u, err := config.ReadHeartbeatURL(file, r.UID)
	if err != nil {
		// The error names the file and never the URL.
		r.Log.Error("heartbeat: the URL file did not pass its check; no ping", "err", err)
		return PingBadFile
	}
	host := u.Hostname()
	c := r.HTTP
	if c == nil {
		c = NewHTTPClient()
	}
	ctx, cancel := context.WithTimeout(ctx, PingTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		r.Log.Error("heartbeat: the request could not be made; no ping", "host", host)
		return PingFailed
	}
	req.Header.Set("User-Agent", "pullgate")
	resp, err := c.Do(req)
	if err != nil {
		// err is a *url.Error that holds the whole URL: never log it.
		r.Log.Warn("heartbeat: the ping failed (no answer, a TLS error, a redirect or the timeout); the watcher alerts if this goes on", "host", host)
		return PingFailed
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		r.Log.Warn("heartbeat: the ping got an error status; the watcher alerts if this goes on", "host", host, "status", strconv.Itoa(resp.StatusCode))
		return PingFailed
	}
	r.Log.Info("heartbeat: ping sent", "host", host, "kind", done)
	return done
}

// listenerAlive says whether the listener can send notices: its unit is
// active, and its alive file (written after each good contact of the channel with its service)
// is less than AliveMax old and was written in this boot. why says what is
// wrong. The time of the boot is now minus the uptime, not a boot ID in the
// file: the units of the listener hide /proc/sys (ProcSubset=pid), so it
// cannot read the boot ID.
func (r *Runner) listenerAlive(ctx context.Context) (bool, string) {
	if r.Refused != nil {
		return false, "nobody can approve: the first channel is refused: " + r.Refused.Error()
	}
	active := r.ListenerActive
	if active == nil {
		active = systemctlActive
	}
	if !active(ctx) {
		return false, ListenerUnit + " is not active"
	}
	fi, err := os.Lstat(r.AliveFile)
	if err != nil || !fi.Mode().IsRegular() {
		return false, "the listener has no alive file " + r.AliveFile + " (the channel never reached its service)"
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != r.Owners.ListenerUID {
		return false, "the alive file " + r.AliveFile + " is not owned by the listener user"
	}
	age := r.now().Sub(fi.ModTime())
	if age > AliveMax || age < -time.Minute {
		return false, "the channel's last good contact with its service is " + age.Round(time.Second).String() + " old (more than " + AliveMax.String() + ")"
	}
	up, ok := r.uptime()
	if !ok {
		return false, "the uptime of the host cannot be read, so the alive file may be from before the last boot"
	}
	if up < age {
		return false, "the channel did not reach its service since the last boot"
	}
	return true, ""
}

func systemctlActive(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, Systemctl(), "is-active", "--quiet", ListenerUnit) //nolint:gosec // systemctl of the system, fixed arguments
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	return cmd.Run() == nil
}

// SystemctlPaths are the places where a system has its systemctl; the
// first one that exists counts. Ubuntu 18.04 has only the second one. Only
// tests change it.
var SystemctlPaths = []string{"/usr/bin/systemctl", "/bin/systemctl"}

// Systemctl is the path of the system's systemctl. Every command of
// pullgate that runs systemctl takes it from here.
func Systemctl() string {
	p := ""
	for _, p = range SystemctlPaths {
		if _, err := os.Stat(p); err == nil {
			break
		}
	}
	return p
}
