package selfupdate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/source/sourcegithub"
	"github.com/code6x/pullgate/internal/spool"
)

// proxyRig is a host with the real check of verify-release and a gh that
// reaches Sigstore only through the proxy of https_proxy. The fake writes
// the proxy variables of each call to log.
func proxyRig(t *testing.T) (r *rig, log string) {
	t.Helper()
	r = newRig(t)
	real := releaseGH(t)
	gh := filepath.Join(filepath.Dir(real), "gh-net")
	log = filepath.Join(r.web, "gh-env")
	write(t, gh, `#!/bin/sh
echo "$1 $(env | grep -i proxy | sort | tr '\n' ' ')" >>'`+log+`'
if [ "$1" = attestation ] && [ -z "$https_proxy" ]; then
	echo 'dial tcp: no route to tuf-repo-cdn.example' >&2
	exit 1
fi
exec '`+real+`' "$@"
`, 0o700)
	r.u.Cfg.Updates.GH = gh
	write(t, r.bin, string(fakeBinRules("pullgate "+installed, r.unitsV, "old")), 0o755)
	r.publish(release{version: "0.3.0", rules: "old", bundle: signedBy(ReleasePolicy)})
	return r, log
}

func noProxy(t *testing.T) {
	t.Helper()
	for _, k := range []string{"https_proxy", "HTTPS_PROXY", "http_proxy", "HTTP_PROXY", "all_proxy", "ALL_PROXY", "no_proxy", "NO_PROXY"} {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
}

// With a proxy in the unit, gh gets it in verify-release, so /update asks.
func TestUpdateBehindAProxy(t *testing.T) {
	for _, name := range []string{"https_proxy", "HTTPS_PROXY", "all_proxy"} {
		t.Run(name, func(t *testing.T) {
			noProxy(t)
			t.Setenv(name, "http://192.0.2.1:3128")
			r, log := proxyRig(t)
			res, ms := r.update()
			b, _ := os.ReadFile(log)
			if res != ResAsked {
				t.Fatalf("got %q, want asked: %+v\ngh calls:\n%s", res, ms, b)
			}
			if !strings.Contains(string(b), "attestation ") || !strings.Contains(string(b), "https_proxy=http://192.0.2.1:3128") {
				t.Fatalf("gh calls:\n%s", b)
			}
		})
	}
}

// A gh that has no network: nothing is offered, and the notice does not
// blame the release alone.
func TestNoticeOfANetworkErrorOfGH(t *testing.T) {
	noProxy(t)
	r, _ := proxyRig(t)
	res, ms := r.update()
	if res != ResNoticed || r.binSays() != "pullgate "+installed {
		t.Fatalf("got %q: %+v", res, ms)
	}
	one(t, ms, spool.KindNotice, "could not be checked", "not offered", "can be a network error of this host", "or a release that is not genuine", "Do not install it by hand")
	if strings.Contains(ms[0].Text, "failed a check") {
		t.Fatalf("the notice blames the release: %s", ms[0].Text)
	}
}

// A proxy setting that is no proxy URL: the owner gets a notice that names
// the variable, also from the timer (else no notice of a security release
// comes, and nobody knows). It is short enough to be shown whole, and does
// not show the value.
func TestNoticeOfABadProxy(t *testing.T) {
	const good, bad = "http://192.0.2.1:3128", "http://made-up-user:12/34@192.0.2.1:3128"
	for _, tt := range []struct {
		name string // the variable that the notice names
		env  map[string]string
	}{
		{"https_proxy", map[string]string{"https_proxy": bad}},
		{"ALL_PROXY", map[string]string{"ALL_PROXY": bad}},
		// These go only to gh.
		{"http_proxy", map[string]string{"http_proxy": bad}},
		{"http_proxy", map[string]string{"https_proxy": good, "http_proxy": bad}},
		{"all_proxy", map[string]string{"https_proxy": good, "all_proxy": bad}},
	} {
		noProxy(t)
		for k, v := range tt.env {
			t.Setenv(k, v)
		}
		r, log := proxyRig(t)
		want := "Could not look for a new release: " + message.Code(sourcegithub.BadProxy{Name: tt.name}.Error()) + "." + logHint
		if strings.Contains(want, "…") || strings.Contains(want, "made-up-user") {
			t.Errorf("the notice: %s", want)
		}
		notice := func(who string, ms []spool.Message) {
			t.Helper()
			if m := one(t, ms, spool.KindNotice); !strings.HasSuffix(m.Text, want) {
				t.Errorf("%v, %s: %s", tt.env, who, m.Text)
			}
		}
		// From the timer once in 23 hours, for /update each time.
		if res := r.run(); res != ResChecked {
			t.Errorf("%v: %q", tt.env, res)
		}
		notice("the timer", r.outbox())
		if r.run(); len(r.outbox()) != 0 {
			t.Errorf("%v: a second notice from the timer", tt.env)
		}
		res, ms := r.update()
		if res != ResChecked {
			t.Errorf("%v, /update: %q", tt.env, res)
		}
		notice("/update", ms)
		r.now = r.now.Add(RepeatSecurity)
		r.run()
		notice("the timer, a day later", r.outbox())
		// The clock was ahead at the last notice.
		r.now = r.now.Add(-365 * 24 * time.Hour)
		r.run()
		notice("the timer, after a clock that was ahead", r.outbox())
		if b, err := os.ReadFile(log); err == nil && strings.Contains(string(b), "attestation") {
			t.Errorf("%v: gh ran:\n%s", tt.env, b)
		}
		// The setting is right again: the state has nothing of it, so the
		// pullgate before this one can read it too.
		if b, err := os.ReadFile(r.u.stateFile()); err != nil || !strings.Contains(string(b), "proxy_note") {
			t.Fatalf("the state: %v\n%s", err, b)
		}
		noProxy(t)
		t.Setenv("https_proxy", good)
		if res := r.run(); res != ResNoticed {
			t.Errorf("%v, repaired: %q", tt.env, res)
		}
		if b, err := os.ReadFile(r.u.stateFile()); err != nil || strings.Contains(string(b), "proxy_note") {
			t.Errorf("the state after the repair: %v\n%s", err, b)
		}
	}
}
