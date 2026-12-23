package selfupdate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
