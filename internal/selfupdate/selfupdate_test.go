//go:build linux

package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/testgit"
)

// The tests run the real install.sh (built into the binary) against a fake
// release, as the tests of install.sh do: a fake curl serves the files of
// the release from a directory, a fake gh says that the attestation is
// valid or not, and each fake pullgate is a small script. They never use
// the network. They do not run as root: as root, install.sh runs only the
// programs of the system.

// fakeVerify, when set (bridge_linux_test.go), is the verify-release of
// a fake pullgate with a rule set: the fake runs this test binary with
// PULLGATE_FAKE_VERIFY.
var fakeVerify func() int

func TestMain(m *testing.M) {
	if fakeVerify != nil && os.Getenv("PULLGATE_FAKE_VERIFY") != "" {
		os.Exit(fakeVerify())
	}
	syscall.Umask(0o022)
	os.Exit(m.Run())
}

const fakeCurl = `#!/bin/sh
# A fake curl: https://HOST/PATH is the file WEB/HOST/PATH.
out=
url=
while [ "$#" -gt 0 ]; do
	case $1 in
	--output) out=$2; shift ;;
	esac
	url=$1
	shift
done
case $url in
https://*) ;;
*) echo "fake curl: not HTTPS: $url" >&2; exit 1 ;;
esac
echo "$url" >>WEB/curl-calls
file=WEB/${url#https://}
if [ ! -f "$file" ]; then
	echo "curl: (22) The requested URL returned error: 404" >&2
	exit 22
fi
cp "$file" "$out"
`

const fakeGh = `#!/bin/sh
# A fake gh: the attestation is valid unless WEB/gh-exit says otherwise.
if [ "$1" = --version ]; then
	echo "gh version 2.102.0 (2026-09-30)"
	exit 0
fi
echo "$*" >>WEB/gh-calls
exit "$(cat WEB/gh-exit 2>/dev/null || echo 0)"
`

const fakeUname = `#!/bin/sh
case $1 in
-s) echo Linux ;;
-m) echo x86_64 ;;
*) exit 1 ;;
esac
`

// fakeCheckConfigs is "check-configs" of a fake pullgate: it writes its
// arguments to configs-calls, next to the file units, and runs the script
// configs-answer there; without that file it says "ok".
func fakeCheckConfigs(units string) string {
	dir := filepath.Dir(units)
	return "check-configs) echo \"$*\" >>'" + dir + "/configs-calls'; if [ -f '" + dir + "/configs-answer' ]; then . '" + dir + "/configs-answer'; else echo ok; fi ;;\n"
}

// fakeBin is a fake pullgate: "version" prints the line; "units" prints
// the file units; "verify-release" writes its arguments to
// verify-calls, next to the file units, and runs the gh of its --gh as
// the real one does.
func fakeBin(versionLine, units string) []byte {
	return fmt.Appendf(nil, "#!/bin/sh\ncase $1 in\nversion) echo '%s' ;;\nunits) cat '%s' ;;\n"+fakeCheckConfigs(units)+
		"verify-release) echo \"%s: $*\" >>'%s'; gh=; while [ $# -gt 0 ]; do [ \"$1\" = --gh ] && gh=$2; shift; done; exec \"$gh\" attestation verify ;;\n"+
		"*) exit 1 ;;\nesac\n", versionLine, units, versionLine, filepath.Join(filepath.Dir(units), "verify-calls"))
}

// fakeBinRules is fakeBin whose "verify-release" is the real check with
// the rule sets rules ("old" or "bridge"), run by this test binary.
func fakeBinRules(versionLine, units, rules string) []byte {
	self, err := os.Executable()
	if err != nil {
		panic(err)
	}
	return fmt.Appendf(nil, "#!/bin/sh\ncase $1 in\nversion) echo '%s' ;;\nunits) cat '%s' ;;\n"+fakeCheckConfigs(units)+
		"verify-release) PULLGATE_FAKE_VERIFY=%s PULLGATE_FAKE_VERIFY_LOG='%s' exec '%s' \"$@\" ;;\n"+
		"*) exit 1 ;;\nesac\n", versionLine, units, rules, filepath.Join(filepath.Dir(units), "verify-errors"), self)
}

type rig struct {
	t       *testing.T
	web     string // the fake GitHub
	fakes   string
	bin     string // DIR/pullgate
	etc     string // the configs of the host
	units   string // the unit directory
	unitsV  string // the units of the new versions (JSON)
	spool   spool.Dirs
	u       *Updater
	now     time.Time
	calls   []string // systemctl calls
	mu      sync.Mutex
	enabled map[string]bool
	// listenerDown: the listener is not active after its restart, while
	// the binary says it is this version.
	listenerDown string
}

const installed = "0.2.0"

func newRig(t *testing.T) *rig {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("as root, install.sh runs only the programs of the system; the fakes would not count")
	}
	base := t.TempDir()
	r := &rig{t: t, web: filepath.Join(base, "web"), fakes: filepath.Join(base, "fakes"), units: filepath.Join(base, "systemd"),
		now: time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC), enabled: map[string]bool{}}
	for _, d := range []string{r.web, r.fakes, r.units, filepath.Join(base, "bin"), filepath.Join(base, "state"), filepath.Join(r.units, "pullgate-listen.service.d")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(r.fakes, "curl"), strings.ReplaceAll(fakeCurl, "WEB", r.web), 0o755)
	write(t, filepath.Join(r.fakes, "uname"), fakeUname, 0o755)
	gh := filepath.Join(r.fakes, "gh")
	write(t, gh, strings.ReplaceAll(fakeGh, "WEB", r.web), 0o755)
	r.unitsV = filepath.Join(r.web, "units.json")
	r.setUnits(pullgate.Units(), pullgate.Enable)
	// The units of the host: the listener unit is old, and has a drop-in.
	// The other units are as shipped.
	for n, c := range pullgate.Units() {
		write(t, filepath.Join(r.units, n), c, 0o644)
	}
	write(t, filepath.Join(r.units, "pullgate-listen.service"), "# an old unit\n", 0o644)
	write(t, filepath.Join(r.units, "pullgate-listen.service.d", "override.conf"), "[Service]\nRestartSec=1s\n", 0o644)
	r.bin = filepath.Join(base, "bin", "pullgate")
	write(t, r.bin, string(fakeBin("pullgate "+installed, r.unitsV)), 0o755)
	for _, u := range []string{"pullgate-run@config-repo.timer", "pullgate-apply@config-repo.path", "pullgate-check@config-repo.path", "pullgate-update.timer", "pullgate-update.path"} {
		r.enabled[u] = true
	}
	yes := true
	r.etc = testgit.PrivateDir(t)
	for n, c := range map[string]string{"listener.toml": hostListener, "config-repo.toml": hostInstance} {
		write(t, filepath.Join(r.etc, n), c, 0o644)
	}
	cfg := &config.Listener{Path: filepath.Join(r.etc, "listener.toml"), Instances: []string{"config-repo"}, SpoolDir: filepath.Join(base, "spool"), Updates: config.Updates{Check: &yes, ListenerUser: "pullgate", GH: gh},
		Channels:  []config.Channel{{Name: "telegram", Plugin: config.ChannelTelegram}},
		Approvers: []config.Approver{{Name: "owner", Channel: "telegram", ID: testOwner, Update: true}, {Name: "helper", Channel: "telegram", ID: testHelper}}}
	r.spool = spool.Dirs{Base: cfg.SpoolDir, Name: spool.SelfName}
	r.u = &Updater{
		Cfg: cfg, StateDir: filepath.Join(base, "state", spool.SelfName), Spool: r.spool,
		Owners: spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}, UID: uint32(os.Geteuid()),
		Bin: r.bin, Version: installed, Script: pullgate.InstallScript, UnitDir: r.units, Host: "example-host",
		Path: r.fakes + ":" + os.Getenv("PATH"), Arch: "amd64", Systemctl: r.systemctl,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Out: io.Discard, Now: func() time.Time { return r.now },
	}
	// The fake GitHub of source-github (DESIGN.md section 31): the files
	// of WEB/github.com, and the API of WEB/api.github.com under /api/v3.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		p := filepath.Join(r.web, "github.com", filepath.FromSlash(q.URL.Path))
		if rest, ok := strings.CutPrefix(q.URL.Path, "/api/v3/"); ok {
			p = filepath.Join(r.web, "api.github.com", filepath.FromSlash(rest))
		}
		if strings.Contains(q.URL.Path, "..") {
			http.NotFound(w, q)
			return
		}
		http.ServeFile(w, q, p)
	}))
	t.Cleanup(srv.Close)
	r.u.Base = srv.URL
	if err := r.u.ensure(); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) setUnits(units map[string]string, enable []string) {
	b, err := json.Marshal(UnitList{Units: units, Enable: enable})
	if err != nil {
		r.t.Fatal(err)
	}
	write(r.t, r.unitsV, string(b), 0o644)
}

func (r *rig) systemctl(_ context.Context, args ...string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, strings.Join(args, " "))
	switch args[0] {
	case "is-enabled":
		if !r.enabled[args[len(args)-1]] {
			return errors.New("disabled")
		}
	case "is-active":
		out, _ := exec.Command(r.bin, "version").Output()
		if r.listenerDown != "" && strings.TrimSpace(string(out)) == "pullgate "+r.listenerDown {
			return errors.New("inactive")
		}
	}
	return nil
}

// release is one fake release.
type release struct {
	version  string
	binLine  string // what its pullgate version prints; default "pullgate VERSION"
	security bool
	badSum   bool // SHA256SUMS has another SHA-256
	license  string
	// changelog is CHANGELOG.md in the tarball; "" is none.
	changelog string
	// rules: its pullgate checks the next release with these rule sets
	// (fakeBinRules); "" is fakeBin.
	rules string
	// bundle makes the bundle from the tarball's name and SHA-256; nil
	// is "{}".
	bundle func(name, sum string) string
}

// publish puts a release on the fake GitHub, as the newest one, and
// returns the SHA-256 of its tarball.
func (r *rig) publish(rel release) string {
	r.t.Helper()
	if rel.binLine == "" {
		rel.binLine = "pullgate " + rel.version
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range []struct {
		name string
		body []byte
		mode int64
	}{{"pullgate", binOf(rel, r.unitsV), 0o755}, {"LICENSE", []byte("license\n" + rel.license), 0o644}, {"CHANGELOG.md", []byte(rel.changelog), 0o644}} {
		if f.name == "CHANGELOG.md" && rel.changelog == "" {
			continue
		}
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.body)), Typeflag: tar.TypeReg}); err != nil {
			r.t.Fatal(err)
		}
		_, _ = tw.Write(f.body)
	}
	_ = tw.Close()
	_ = gz.Close()
	sum := sha256.Sum256(buf.Bytes())
	hexSum := hex.EncodeToString(sum[:])
	listed := hexSum
	if rel.badSum {
		listed = strings.Repeat("0", 64)
	}
	dl := filepath.Join(r.web, "github.com/code6x/pullgate/releases/download/v"+rel.version)
	api := filepath.Join(r.web, "api.github.com/repos/code6x/pullgate/releases")
	for _, d := range []string{dl, filepath.Join(api, "tags")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			r.t.Fatal(err)
		}
	}
	tarball := "pullgate_" + rel.version + "_linux_amd64.tar.gz"
	write(r.t, filepath.Join(dl, tarball), buf.String(), 0o644)
	write(r.t, filepath.Join(dl, "SHA256SUMS"), listed+"  "+tarball+"\n", 0o644)
	bundle := "{}\n"
	if rel.bundle != nil {
		bundle = rel.bundle(tarball, hexSum)
	}
	write(r.t, filepath.Join(dl, "pullgate_"+rel.version+".sigstore.json"), bundle, 0o644)
	body := `## [` + rel.version + `](https://example.com)\n\n### Bug Fixes\n\n* a fix\n`
	if rel.security {
		body = `## [` + rel.version + `](https://example.com)\n\n### Security\n\n* a fix\n`
	}
	js := `{"tag_name": "v` + rel.version + `", "body": "` + body + `", "assets": [{"name": "` + tarball + `"}, {"name": "SHA256SUMS"}, {"name": "pullgate_` + rel.version + `.sigstore.json"}]}` + "\n"
	write(r.t, filepath.Join(api, "latest"), js, 0o644)
	write(r.t, filepath.Join(api, "tags", "v"+rel.version), js, 0o644)
	return hexSum
}

func binOf(rel release, units string) []byte {
	if rel.rules != "" {
		return fakeBinRules(rel.binLine, units, rel.rules)
	}
	return fakeBin(rel.binLine, units)
}

func (r *rig) run() Result {
	r.t.Helper()
	res, err := r.u.Run(context.Background())
	if err != nil {
		r.t.Fatalf("Run: %v", err)
	}
	return res
}

// outbox takes the messages that root wrote.
func (r *rig) outbox() []spool.Message {
	r.t.Helper()
	files, err := r.spool.ReadOutbox()
	if err != nil {
		r.t.Fatal(err)
	}
	var out []spool.Message
	for _, f := range files {
		if f.Err != nil {
			r.t.Fatalf("a bad outbox file: %v", f.Err)
		}
		out = append(out, f.Message)
		if err := r.spool.Done(f.Name); err != nil {
			r.t.Fatal(err)
		}
	}
	return out
}

// update sends /update and runs root.
func (r *rig) update() (Result, []spool.Message) {
	r.t.Helper()
	if err := r.spool.WriteCheck(testOwner); err != nil {
		r.t.Fatal(err)
	}
	r.now = r.now.Add(CheckInterval)
	res := r.run()
	return res, r.outbox()
}

// tap answers the open question as the listener does, and runs root.
func (r *rig) tap(code, action string) (Result, []spool.Message) {
	r.t.Helper()
	if err := r.spool.WriteApproval(spool.Approval{QuestionID: code, Action: action, Approver: testOwner}); err != nil {
		r.t.Fatal(err)
	}
	res := r.run()
	return res, r.outbox()
}

func (r *rig) binSays() string {
	r.t.Helper()
	out, err := exec.Command(r.bin, "version").Output()
	if err != nil {
		r.t.Fatalf("%s does not run: %v", r.bin, err)
	}
	return strings.TrimSpace(string(out))
}

func one(t *testing.T, ms []spool.Message, kind string, want ...string) spool.Message {
	t.Helper()
	if len(ms) != 1 || ms[0].Kind != kind {
		t.Fatalf("want one %s message, got %+v", kind, ms)
	}
	// Of all notices, only that of a release that can be installed has a
	// button (code6x/pullgate#307).
	if button := !ms[0].Expires.IsZero(); kind == spool.KindNotice && button != strings.Contains(ms[0].Text, "Send <code>/update</code> to install it.") {
		t.Fatalf("a button: %v, on the notice:\n%s", button, ms[0].Text)
	}
	for _, w := range want {
		if !strings.Contains(ms[0].Text, w) {
			t.Fatalf("the %s must hold %q:\n%s", kind, w, ms[0].Text)
		}
	}
	return ms[0]
}

// ask publishes the release and sends /update; it returns the question.
func (r *rig) ask(rel release) spool.Message {
	r.t.Helper()
	sum := r.publish(rel)
	res, ms := r.update()
	if res != ResAsked {
		r.t.Fatalf("/update: got %q, want %q (%+v)", res, ResAsked, ms)
	}
	return one(r.t, ms, spool.KindAsk, "<code>"+rel.version+"</code>", "<code>"+sum+"</code>",
		"https://github.com/code6x/pullgate/releases/tag/v"+rel.version, "pullgate_"+rel.version+"_linux_amd64.tar.gz")
}

func TestUpdateAsksAndInstalls(t *testing.T) {
	r := newRig(t)
	q := r.ask(release{version: "0.3.0"})
	if r.binSays() != "pullgate "+installed {
		t.Fatal("a question must install nothing")
	}
	res, ms := r.tap(q.Code, "apply")
	if res != ResInstalled {
		t.Fatalf("got %q, want %q: %+v", res, ResInstalled, ms)
	}
	m := one(t, ms, spool.KindReply, "updated", "<code>0.2.0</code> → <code>0.3.0</code>", "<code>pullgate-listen.service</code>",
		"<code>pullgate-listen.service.d/override.conf</code>")
	if m.Question != q.Question {
		t.Fatal("the report must answer the question")
	}
	if r.binSays() != "pullgate 0.3.0" {
		t.Fatalf("the binary says %q, want 0.3.0", r.binSays())
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(r.bin), ".pullgate.prev")); err == nil {
		t.Fatal("the old binary must be removed after a good update")
	}
	// The unit that differed is the shipped one now, and the drop-in is
	// untouched.
	got, _ := os.ReadFile(filepath.Join(r.units, "pullgate-listen.service"))
	if string(got) != pullgate.Units()["pullgate-listen.service"] {
		t.Fatal("the listener unit must be the one of the new version")
	}
	if got, _ := os.ReadFile(filepath.Join(r.units, "pullgate-listen.service.d", "override.conf")); string(got) != "[Service]\nRestartSec=1s\n" {
		t.Fatal("a drop-in must not be changed")
	}
	for _, want := range []string{"daemon-reload", "reenable pullgate-run@config-repo.timer", "restart pullgate-run@config-repo.timer",
		"reenable pullgate-update.path", "reenable pullgate-listen.service", "restart pullgate-listen.service", "is-active --quiet pullgate-listen.service"} {
		if !slices.Contains(r.calls, want) {
			t.Errorf("systemctl %s was not called: %q", want, r.calls)
		}
	}
	if i, j := slices.Index(r.calls, "daemon-reload"), slices.Index(r.calls, "restart pullgate-listen.service"); i < 0 || j < i ||
		r.calls[len(r.calls)-1] != "is-active --quiet pullgate-listen.service" {
		t.Errorf("the reload comes first and the listener last: %q", r.calls)
	}
	// The code works once.
	if res, ms := r.tap(q.Code, "apply"); res != ResNothing || len(ms) != 1 || strings.Contains(ms[0].Text, "updated") {
		t.Fatalf("a second tap must install nothing: %q %+v", res, ms)
	}
}

// TestTheInstalledPullgateChecksTheNewOne: the check before the question
// and the install after the tap both go through "verify-release" of the
// installed (old) pullgate, with the SHA-256 of the tarball and the gh of
// the config; never through the new binary.
func TestTheInstalledPullgateChecksTheNewOne(t *testing.T) {
	r := newRig(t)
	sum := r.publish(release{version: "0.3.0"})
	calls := func() []string {
		b, err := os.ReadFile(filepath.Join(r.web, "verify-calls"))
		if err != nil {
			t.Fatal("verify-release of the installed pullgate was not called")
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	q := r.ask(release{version: "0.3.0"})
	if got := calls(); len(got) != 1 {
		t.Fatalf("want one check before the question, got %q", got)
	}
	if res, ms := r.tap(q.Code, "apply"); res != ResInstalled {
		t.Fatalf("got %q: %+v", res, ms)
	}
	lines := calls()
	if len(lines) != 2 {
		t.Fatalf("want one more check before the install, got %q", lines)
	}
	for _, l := range lines {
		if len(strings.Fields(l)) != 11 || !strings.HasPrefix(l, "pullgate "+installed+": verify-release ") {
			t.Fatalf("the check must run in the installed pullgate %s: %q", installed, l)
		}
		for _, want := range []string{"verify-release --file /", "/pullgate_0.3.0_linux_amd64.tar.gz --bundle /", "/pullgate_0.3.0.sigstore.json --sha256 " + sum + " --gh " + r.u.Cfg.Updates.GH} {
			if !strings.Contains(l, want) {
				t.Errorf("the call %q has no %q", l, want)
			}
		}
	}
}

// TestUnitUpdate: a new unit is installed and enabled; a unit that the
// owner turned off stays off; a masked unit is left alone.
func TestUnitUpdate(t *testing.T) {
	r := newRig(t)
	units := pullgate.Units()
	units["pullgate-new.timer"] = "[Timer]\nOnCalendar=daily\n\n[Install]\nWantedBy=timers.target\n"
	units["pullgate-run@.service"] += "# changed\n"
	r.setUnits(units, append(slices.Clone(pullgate.Enable), "pullgate-new.timer"))
	r.enabled["pullgate-update.timer"] = false
	if err := os.Remove(filepath.Join(r.units, "pullgate-check@.path")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/null", filepath.Join(r.units, "pullgate-check@.path")); err != nil {
		t.Fatal(err)
	}
	q := r.ask(release{version: "0.3.0"})
	res, ms := r.tap(q.Code, "apply")
	if res != ResInstalled {
		t.Fatalf("got %q: %+v", res, ms)
	}
	one(t, ms, spool.KindReply, "<code>pullgate-new.timer</code>", "<code>pullgate-run@.service</code>", "links", "<code>pullgate-check@.path</code>")
	if got, _ := os.ReadFile(filepath.Join(r.units, "pullgate-new.timer")); string(got) != units["pullgate-new.timer"] {
		t.Fatal("a new unit must be installed")
	}
	if l, err := os.Readlink(filepath.Join(r.units, "pullgate-check@.path")); err != nil || l != "/dev/null" {
		t.Fatal("a masked unit must stay masked")
	}
	if !slices.Contains(r.calls, "reenable pullgate-new.timer") {
		t.Errorf("a new unit must be enabled: %q", r.calls)
	}
	if slices.Contains(r.calls, "reenable pullgate-update.timer") {
		t.Errorf("a unit that the owner turned off must stay off: %q", r.calls)
	}
}

func TestUpdateDenyPaths(t *testing.T) {
	for _, tt := range []struct {
		name string
		rel  release
		gh   string // the exit of gh attestation verify
		head string
		want string
	}{
		{name: "wrong SHA-256", rel: release{version: "0.3.0", badSum: true}, head: "failed a check", want: "SHA-256"},
		{name: "failed attestation", rel: release{version: "0.3.0"}, gh: "1", head: "could not be checked", want: "attestation"},
	} {
		t.Run(tt.name+" before the question", func(t *testing.T) {
			r := newRig(t)
			r.publish(tt.rel)
			if tt.gh != "" {
				write(t, filepath.Join(r.web, "gh-exit"), tt.gh+"\n", 0o644)
			}
			res, ms := r.update()
			if res != ResNoticed {
				t.Fatalf("got %q: %+v", res, ms)
			}
			one(t, ms, spool.KindNotice, tt.head, "not offered", tt.want)
			if strings.Contains(ms[0].Text, "/update</code> to install") {
				t.Fatal("a release that failed a check must never get the /update hint")
			}
			// The daily look warns once, not every day.
			r.now = r.now.Add(24 * time.Hour)
			if res := r.run(); res != ResNoticed || len(r.outbox()) != 0 {
				t.Fatal("the warning must come once")
			}
			if r.binSays() != "pullgate "+installed {
				t.Fatal("nothing must be installed")
			}
		})
		t.Run(tt.name+" on Apply", func(t *testing.T) {
			r := newRig(t)
			q := r.ask(release{version: "0.3.0"})
			// The release changes after the question.
			r.publish(tt.rel)
			if tt.gh != "" {
				write(t, filepath.Join(r.web, "gh-exit"), tt.gh+"\n", 0o644)
			}
			res, ms := r.tap(q.Code, "apply")
			if res != ResFailed {
				t.Fatalf("got %q: %+v", res, ms)
			}
			one(t, ms, spool.KindReply, "failed", "Nothing was installed")
			if r.binSays() != "pullgate "+installed {
				t.Fatal("nothing must be installed")
			}
			if _, err := os.Lstat(filepath.Join(filepath.Dir(r.bin), ".pullgate.prev")); err == nil {
				t.Fatal("the kept old binary must be removed when nothing was installed")
			}
		})
	}
}

// TestApplyInstallsOnlyTheApprovedFile: a release whose tarball changed
// after the question (and still passes every other check) is refused.
func TestApplyInstallsOnlyTheApprovedFile(t *testing.T) {
	r := newRig(t)
	q := r.ask(release{version: "0.3.0"})
	r.publish(release{version: "0.3.0", license: "changed\n"}) // another file, same version
	res, ms := r.tap(q.Code, "apply")
	if res != ResFailed {
		t.Fatalf("got %q: %+v", res, ms)
	}
	one(t, ms, spool.KindReply, "not the one that was approved")
	if r.binSays() != "pullgate "+installed {
		t.Fatal("nothing must be installed")
	}
}

func TestOlderVersionIsNeverInstalled(t *testing.T) {
	r := newRig(t)
	r.publish(release{version: "0.1.1"})
	res, ms := r.update()
	if res != ResChecked {
		t.Fatalf("got %q", res)
	}
	one(t, ms, spool.KindNotice, "It is the newest release")
	// A question for an older version in root's state (the state is
	// root's own; this stands for a bug) is refused on Apply.
	r.publish(release{version: "0.3.0"})
	q := r.ask(release{version: "0.3.0"})
	r.u.Version = "0.4.0"
	res, ms = r.tap(q.Code, "apply")
	if res != ResFailed {
		t.Fatalf("got %q", res)
	}
	one(t, ms, spool.KindReply, "Refused", "never installs an older version")
	if r.binSays() != "pullgate "+installed {
		t.Fatal("nothing must be installed")
	}
}

func TestNewerReleaseClosesTheOpenQuestion(t *testing.T) {
	r := newRig(t)
	q1 := r.ask(release{version: "0.3.0"})
	sum := r.publish(release{version: "0.4.0"})
	// The daily look finds it, closes the old question and asks again.
	r.now = r.now.Add(time.Hour)
	if res := r.run(); res != ResAsked {
		t.Fatalf("got %q", res)
	}
	ms := r.outbox()
	if len(ms) != 2 || ms[0].Kind != spool.KindEdit || ms[0].Question != q1.Question || ms[1].Kind != spool.KindAsk ||
		!strings.Contains(ms[1].Text, sum) {
		t.Fatalf("want the edit of the old question and a new one: %+v", ms)
	}
	// A tap on the old question installs nothing.
	if res, ms := r.tap(q1.Code, "apply"); res != ResNothing || len(ms) != 1 || !strings.Contains(ms[0].Text, "closed") {
		t.Fatalf("a tap on the closed question must install nothing: %q %+v", res, ms)
	}
	if res, _ := r.tap(ms[1].Code, "apply"); res != ResInstalled || r.binSays() != "pullgate 0.4.0" {
		t.Fatalf("the new question installs 0.4.0: %q %s", res, r.binSays())
	}
}

func TestSkip(t *testing.T) {
	r := newRig(t)
	q := r.ask(release{version: "0.3.0"})
	res, ms := r.tap(q.Code, "skip")
	if res != ResSkipped {
		t.Fatalf("got %q", res)
	}
	one(t, ms, spool.KindReply, "Skipped", "nothing was installed")
	if r.binSays() != "pullgate "+installed || len(r.calls) != 0 {
		t.Fatal("Skip must install and restart nothing")
	}
}

func TestExpiredQuestion(t *testing.T) {
	r := newRig(t)
	q := r.ask(release{version: "0.3.0"})
	r.now = r.now.Add(QuestionTTL)
	res, ms := r.tap(q.Code, "apply")
	if res != ResNothing || r.binSays() != "pullgate "+installed {
		t.Fatalf("an expired question must install nothing: %q", res)
	}
	if len(ms) != 2 || ms[0].Kind != spool.KindEdit || !strings.Contains(ms[0].Text, "Expired") {
		t.Fatalf("want the edit that it expired: %+v", ms)
	}
}

// TestNewBinaryDoesNotStart: the listener of the new version does not
// stay active, so the old binary and the old units come back.
func TestNewBinaryDoesNotStart(t *testing.T) {
	r := newRig(t)
	r.listenerDown = "0.3.0"
	before, _ := os.ReadFile(filepath.Join(r.units, "pullgate-listen.service"))
	q := r.ask(release{version: "0.3.0"})
	res, ms := r.tap(q.Code, "apply")
	if res != ResFailed {
		t.Fatalf("got %q: %+v", res, ms)
	}
	one(t, ms, spool.KindReply, "failed", "is not active", "pullgate <code>0.2.0</code> is back")
	if r.binSays() != "pullgate "+installed {
		t.Fatalf("the old binary must be back: %s", r.binSays())
	}
	if got, _ := os.ReadFile(filepath.Join(r.units, "pullgate-listen.service")); !bytes.Equal(got, before) {
		t.Fatal("the old units must be back")
	}
	if n := strings.Count(strings.Join(r.calls, "\n"), "restart pullgate-listen.service"); n != 2 {
		t.Fatalf("the listener must be restarted again with the old binary: %q", r.calls)
	}
	st, _ := r.u.load()
	if st.InProgress != nil {
		t.Fatal("the rollback must clear the update in progress")
	}
}

// TestCrashInTheSwap (THREAT-MODEL.md T10): after a crash at each step,
// the binary is the old file or the new one, never none or a part of one,
// and the next start reports the cut-off update.
func TestCrashInTheSwap(t *testing.T) {
	for _, step := range []string{"kept", "installed", "units"} {
		t.Run(step, func(t *testing.T) {
			r := newRig(t)
			q := r.ask(release{version: "0.3.0"})
			r.u.Crash = func(s string) bool { return s == step }
			if err := r.spool.WriteApproval(spool.Approval{QuestionID: q.Code, Action: "apply", Approver: testOwner}); err != nil {
				t.Fatal(err)
			}
			if _, err := r.u.Run(context.Background()); !errors.Is(err, errCrash) {
				t.Fatalf("want the crash, got %v", err)
			}
			if says := r.binSays(); says != "pullgate 0.2.0" && says != "pullgate 0.3.0" {
				t.Fatalf("after a crash the binary says %q", says)
			}
			// No temporary file of the swap is left as the binary.
			r.u.Crash = nil
			res := r.run()
			ms := r.outbox()
			if res != ResChecked && res != ResNothing && res != ResNoticed {
				t.Fatalf("got %q", res)
			}
			if len(ms) == 0 || !strings.Contains(ms[0].Text, "was cut off") {
				t.Fatalf("the next start must report the cut-off update: %+v", ms)
			}
			if st, _ := r.u.load(); st.InProgress != nil {
				t.Fatal("the report must clear the update in progress")
			}
		})
	}
}

func TestDailyNotice(t *testing.T) {
	r := newRig(t)
	// Up to date: no notice.
	r.publish(release{version: installed})
	if res := r.run(); res != ResChecked || len(r.outbox()) != 0 {
		t.Fatalf("up to date must send nothing: %q", res)
	}
	r.publish(release{version: "0.3.0"})
	if res := r.run(); res != ResNoticed {
		t.Fatalf("got %q", res)
	}
	m := one(t, r.outbox(), spool.KindNotice, "<code>0.3.0</code> is out", "https://github.com/code6x/pullgate/releases/tag/v0.3.0", "<code>/update</code>")
	if m.Code != "" || strings.Contains(m.Text, "Security") {
		t.Fatalf("a notice asks nothing: %+v", m)
	}
	// One notice per release.
	r.now = r.now.Add(25 * time.Hour)
	if res := r.run(); res != ResChecked || len(r.outbox()) != 0 {
		t.Fatal("a release gets one notice")
	}
	// A security release: it says so first, and comes again each day.
	r.publish(release{version: "0.3.1", security: true, changelog: "## [0.3.1](x) (2026-12-02)\n\n### Security\n\n* a security fix\n"})
	r.run()
	m = one(t, r.outbox(), spool.KindNotice, "Security release", "<code>0.3.1</code> is out")
	if strings.Index(m.Text, "Security release") > strings.Index(m.Text, "is out") {
		t.Fatal("a security release must say so first")
	}
	r.now = r.now.Add(time.Hour)
	if r.run(); len(r.outbox()) != 0 {
		t.Fatal("not again within a day")
	}
	r.now = r.now.Add(RepeatSecurity)
	r.run()
	one(t, r.outbox(), spool.KindNotice, "Security release")
	// Also when the clock was ahead at the last notice.
	r.now = r.now.Add(-time.Hour)
	r.run()
	one(t, r.outbox(), spool.KindNotice, "Security release")
	// check = false stops the notice.
	no := false
	r.u.Cfg.Updates.Check = &no
	r.publish(release{version: "0.4.0"})
	r.now = r.now.Add(RepeatSecurity)
	if res := r.run(); res != ResNothing || len(r.outbox()) != 0 {
		t.Fatal("check = false must stop the notices")
	}
	if _, err := os.Stat(filepath.Join(r.web, "gh-calls")); err != nil {
		t.Fatal("the notice must come only after the attestation check")
	}
}

func TestUpdateRequestLimit(t *testing.T) {
	r := newRig(t)
	r.publish(release{version: installed})
	r.update()
	if err := r.spool.WriteCheck(testOwner); err != nil {
		t.Fatal(err)
	}
	r.now = r.now.Add(time.Second)
	if res := r.run(); res != ResNothing {
		t.Fatalf("a second /update within a minute must be dropped: %q", res)
	}
	one(t, r.outbox(), spool.KindNotice, "less than a minute ago")
}

func TestDevBuildDoesNotUpdate(t *testing.T) {
	r := newRig(t)
	r.u.Version = "dev"
	r.publish(release{version: "0.3.0"})
	res, ms := r.update()
	if res != ResDev {
		t.Fatalf("got %q", res)
	}
	one(t, ms, spool.KindNotice, "build from the source")
	if _, err := os.Stat(filepath.Join(r.web, "gh-calls")); err == nil {
		t.Fatal("a dev build must not look for a release")
	}
}

func TestUnitListCheck(t *testing.T) {
	for _, tt := range []UnitList{
		{},
		{Units: map[string]string{"../evil.service": "x"}},
		{Units: map[string]string{"sshd.service": "x"}},
		{Units: map[string]string{"pullgate-a.service": "x\x00"}},
		{Units: map[string]string{"pullgate-a.service": "x"}, Enable: []string{"pullgate-b.service"}},
		{Units: map[string]string{"pullgate-a@.service": "x"}, Enable: []string{"pullgate-a@x;y.service"}},
	} {
		if err := tt.check(); err == nil {
			t.Errorf("%+v must be refused", tt)
		}
	}
	ok := UnitList{Units: pullgate.Units(), Enable: pullgate.Enable}
	if err := ok.check(); err != nil {
		t.Fatalf("the units of this version must pass: %v", err)
	}
}

func TestNewer(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want bool
	}{{"0.3.0", "0.2.0", true}, {"0.10.0", "0.9.0", true}, {"1.0.0", "0.99.99", true}, {"0.2.0", "0.2.0", false},
		{"0.1.9", "0.2.0", false}, {"dev", "0.1.0", false}, {"0.3.0", "dev", false}, {"0.3", "0.2.0", false}, {"01.0.0", "0.2.0", false}} {
		if got := newer(tt.a, tt.b); got != tt.want {
			t.Errorf("newer(%q, %q) = %v", tt.a, tt.b, got)
		}
	}
}

// TestWrongVersion: no code of a release runs before the tap; on Apply, a
// binary that does not say it is the version asked for is not installed.
func TestWrongVersion(t *testing.T) {
	r := newRig(t)
	q := r.ask(release{version: "0.3.0", binLine: "pullgate 0.2.9"})
	res, ms := r.tap(q.Code, "apply")
	if res != ResFailed {
		t.Fatalf("got %q: %+v", res, ms)
	}
	one(t, ms, spool.KindReply, "does not say that it is pullgate 0.3.0", "Nothing was installed")
	if r.binSays() != "pullgate "+installed {
		t.Fatal("nothing must be installed")
	}
}

// TestRollbackOfANewTemplate: a template unit that is new in the release
// is disabled per instance and removed when the update rolls back.
func TestRollbackOfANewTemplate(t *testing.T) {
	r := newRig(t)
	r.listenerDown = "0.3.0"
	units := pullgate.Units()
	units["pullgate-x@.path"] = "[Path]\nPathExists=/x\n\n[Install]\nWantedBy=paths.target\n"
	r.setUnits(units, append(slices.Clone(pullgate.Enable), "pullgate-x@NAME.path"))
	q := r.ask(release{version: "0.3.0"})
	if res, _ := r.tap(q.Code, "apply"); res != ResFailed {
		t.Fatalf("got %q", res)
	}
	if !slices.Contains(r.calls, "disable --now pullgate-x@config-repo.path") {
		t.Errorf("the new instance must be disabled: %q", r.calls)
	}
	if _, err := os.Lstat(filepath.Join(r.units, "pullgate-x@.path")); err == nil {
		t.Error("the new template must be removed")
	}
}

func TestCapBuf(t *testing.T) {
	c := &capBuf{max: 10}
	_, _ = c.Write([]byte("123456789"))
	if c.cut {
		t.Fatal("9 bytes fit in 10")
	}
	_, _ = c.Write([]byte("ab"))
	if !c.cut || len(c.b) != 10 {
		t.Fatalf("11 bytes do not fit: %v %d", c.cut, len(c.b))
	}
}

// TestNotesInTheQuestionAndTheNotice: the notes of the versions between
// the installed one and the new one, from CHANGELOG.md in the checked
// tarball, escaped, after the "Installed" line (code6x/pullgate#70).
func TestNotesInTheQuestionAndTheNotice(t *testing.T) {
	r := newRig(t)
	text := strings.NewReplacer("0.6.0", "0.4.0", "0.5.0", "0.3.0", "0.4.0", "0.2.0").Replace(changelog)
	// The daily notice.
	r.publish(release{version: "0.4.0", changelog: text})
	if res := r.run(); res != ResNoticed {
		t.Fatalf("got %q", res)
	}
	m := one(t, r.outbox(), spool.KindNotice, "What changed", "<b>0.4.0</b>", "<b>0.3.0</b>", "• listener: /doctor from Telegram (#73)",
		"&lt;b&gt;bold&lt;/b&gt;", "• an entry with no pull request link")
	checkNotesPlace(t, m.Text, "Installed: ")
	// The question.
	r.now = r.now.Add(time.Hour)
	res, ms := r.update()
	if res != ResAsked {
		t.Fatalf("/update: %q", res)
	}
	q := one(t, ms, spool.KindAsk, "What changed", "<b>0.4.0</b>", "(#73)")
	checkNotesPlace(t, q.Text, "Installed now: ")
	if strings.Contains(strings.SplitN(q.Text, "\n", 2)[0], "What changed") {
		t.Fatal("the notes are never in the first line")
	}
	// The question sent again for /update while it is open.
	r.now = r.now.Add(time.Hour)
	_, ms = r.update()
	if len(ms) != 2 || ms[1].Kind != spool.KindReply {
		t.Fatalf("want the question again and a reply: %+v", ms)
	}
	again := one(t, ms[:1], spool.KindAsk, "What changed", "(#73)")
	checkNotesPlace(t, again.Text, "Installed now: ")
}

// checkNotesPlace: the notes come right after the line with after, hold
// no link, commit id or version that is installed, and the release body
// never shows.
func checkNotesPlace(t *testing.T, text, after string) {
	t.Helper()
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, after) || strings.Contains(l, ". "+after) {
			if i+1 >= len(lines) || !strings.HasPrefix(lines[i+1], "<b>What changed</b>") {
				t.Fatalf("the notes must follow %q:\n%s", after, text)
			}
			for _, bad := range []string{"9a0179d", "abc1234", "def5678", "old feature", "a doc change", "a fix\n", "https://example.com", "(https://github.com/code6x/pullgate/compare"} {
				if strings.Contains(text, bad) {
					t.Fatalf("the text holds %q:\n%s", bad, text)
				}
			}
			return
		}
	}
	t.Fatalf("no line with %q:\n%s", after, text)
}

// TestSecurityFlagFromTheNotes: with notes, the flag comes from them, never
// from the release body, which is not signed.
func TestSecurityFlagFromTheNotes(t *testing.T) {
	r := newRig(t)
	plain := "## [0.3.0](x) (2026-12-01)\n\n### Bug Fixes\n\n* a fix that is not a security fix\n"
	r.publish(release{version: "0.3.0", security: true, changelog: plain})
	r.run()
	if m := one(t, r.outbox(), spool.KindNotice, "is out", "a fix that is not a security fix"); strings.Contains(m.Text, "Security release") {
		t.Fatalf("a release body that says security while the notes do not must not set the flag:\n%s", m.Text)
	}
	r.publish(release{version: "0.3.1", changelog: "## [0.3.1](x) (2026-12-02)\n\n### Security\n\n* a security fix\n\n" + plain})
	r.run()
	m := one(t, r.outbox(), spool.KindNotice, "Security release", "Security:", "• a security fix")
	if strings.Index(m.Text, "Security release") > strings.Index(m.Text, "is out") {
		t.Fatal("a security release says so first")
	}
	// Without CHANGELOG.md the release body does not count: the release
	// source gives no body (DESIGN.md section 31), and it is not signed.
	r.publish(release{version: "0.3.2", security: true})
	r.run()
	if m := one(t, r.outbox(), spool.KindNotice, "is out"); strings.Contains(m.Text, "Security release") || strings.Contains(m.Text, "What changed") {
		t.Fatalf("without notes, a release is not a security release:\n%s", m.Text)
	}
}

// TestNoNotesFileLeft: the notes file is removed after each look, and a
// file there before does not count.
func TestNoNotesFileLeft(t *testing.T) {
	r := newRig(t)
	stale := filepath.Join(r.u.tmpDir(), "notes.md")
	write(t, stale, "## [0.3.0](x)\n\n### Security\n\n* planted\n", 0o600)
	r.publish(release{version: "0.3.0"})
	r.run()
	if m := one(t, r.outbox(), spool.KindNotice, "is out"); strings.Contains(m.Text, "planted") || strings.Contains(m.Text, "What changed") {
		t.Fatalf("an old notes file must not count:\n%s", m.Text)
	}
	if _, err := os.Lstat(stale); err == nil {
		t.Fatal("the notes file must be removed")
	}
}

// TestCleanHostThenUpdateThroughTheSource: a host with no pullgate and
// no plugins installs with the built-in first fetch of install.sh (the
// fake curl), and the next /update gets its files through the release
// source, source-github (the fake GitHub server): curl is not used for
// it (DESIGN.md sections 16 and 31).
func TestCleanHostThenUpdateThroughTheSource(t *testing.T) {
	r := newRig(t)
	if err := os.Remove(r.bin); err != nil {
		t.Fatal(err)
	}
	r.publish(release{version: installed})
	cmd := exec.Command("/bin/sh", "-c", pullgate.InstallScript, "install.sh", "--bin-dir", filepath.Dir(r.bin), "--gh", r.u.Cfg.Updates.GH)
	tmp := filepath.Join(filepath.Dir(r.bin), "..", "first-tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd.Env = []string{"PATH=" + r.u.Path, "TMPDIR=" + tmp, "HOME=" + tmp}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the first install: %v\n%s", err, out)
	}
	if r.binSays() != "pullgate "+installed {
		t.Fatalf("after the first install: %q", r.binSays())
	}
	calls, err := os.ReadFile(filepath.Join(r.web, "curl-calls"))
	if err != nil || !strings.Contains(string(calls), "https://github.com/code6x/pullgate/releases/download/v"+installed+"/") {
		t.Fatalf("the first install did not use its built-in fetch: %q %v", calls, err)
	}
	if err := os.Remove(filepath.Join(r.web, "curl-calls")); err != nil {
		t.Fatal(err)
	}
	q := r.ask(release{version: "0.3.0"})
	if res, ms := r.tap(q.Code, "apply"); res != ResInstalled {
		t.Fatalf("got %q: %+v", res, ms)
	}
	if r.binSays() != "pullgate 0.3.0" {
		t.Fatalf("after /update: %q", r.binSays())
	}
	if calls, err := os.ReadFile(filepath.Join(r.web, "curl-calls")); err == nil {
		t.Fatalf("/update used curl, not the release source: %q", calls)
	}
}

// TestUpdateThroughTheSourceDenies: what the source gives is checked as
// before; a release without one of its files, or a server that does not
// answer, installs nothing and asks nothing.
func TestUpdateThroughTheSourceDenies(t *testing.T) {
	t.Run("no bundle", func(t *testing.T) {
		r := newRig(t)
		r.publish(release{version: "0.3.0"})
		api := filepath.Join(r.web, "api.github.com/repos/code6x/pullgate/releases/latest")
		write(t, api, `{"tag_name": "v0.3.0", "assets": [{"name": "pullgate_0.3.0_linux_amd64.tar.gz"}, {"name": "SHA256SUMS"}]}`, 0o644)
		res, ms := r.update()
		if res == ResAsked || r.binSays() != "pullgate "+installed {
			t.Fatalf("got %q: %+v", res, ms)
		}
		one(t, ms, spool.KindNotice, "Could not look for a new release", "no file pullgate_0.3.0.sigstore.json")
	})
	t.Run("a changed tarball", func(t *testing.T) {
		r := newRig(t)
		r.publish(release{version: "0.3.0", badSum: true})
		res, ms := r.update()
		if res == ResAsked || r.binSays() != "pullgate "+installed {
			t.Fatalf("got %q: %+v", res, ms)
		}
		one(t, ms, spool.KindNotice, "failed a check")
	})
	t.Run("no server", func(t *testing.T) {
		r := newRig(t)
		r.publish(release{version: "0.3.0"})
		r.u.Base = "http://127.0.0.1:1"
		res, ms := r.update()
		if res == ResAsked || r.binSays() != "pullgate "+installed {
			t.Fatalf("got %q: %+v", res, ms)
		}
		one(t, ms, spool.KindNotice, "Could not look for a new release")
	})
	t.Run("the release is gone after the tap", func(t *testing.T) {
		r := newRig(t)
		q := r.ask(release{version: "0.3.0"})
		if err := os.RemoveAll(filepath.Join(r.web, "api.github.com/repos/code6x/pullgate/releases/tags/v0.3.0")); err != nil {
			t.Fatal(err)
		}
		res, ms := r.tap(q.Code, "apply")
		if res == ResInstalled || r.binSays() != "pullgate "+installed {
			t.Fatalf("got %q: %+v", res, ms)
		}
		one(t, ms, spool.KindReply, "cannot get the files of the release")
		if _, err := os.Lstat(filepath.Join(filepath.Dir(r.bin), ".pullgate.prev")); err == nil {
			t.Fatal("the old binary is kept after a failure before the install")
		}
	})
}

// TestUpdateWithoutUpdatesGH: with no [updates] gh, install.sh picks the
// gh itself (DESIGN.md section 15). A good gh of the host checks the
// release, and no gh is downloaded. With no gh on the host, install.sh
// downloads the pinned gh; here the fake GitHub does not have it, so the
// look fails and nothing is offered.
func TestUpdateWithoutUpdatesGH(t *testing.T) {
	hostGH := func(r *rig, path string) {
		t.Helper()
		line := regexp.MustCompile(`(?m)^host_gh=/usr/bin/gh$`)
		if n := len(line.FindAllString(r.u.Script, -1)); n != 1 {
			t.Fatalf("install.sh has %d lines host_gh=/usr/bin/gh, want 1", n)
		}
		r.u.Script = line.ReplaceAllString(r.u.Script, "host_gh="+path)
		r.u.Cfg.Updates.GH = ""
	}
	t.Run("the host's gh", func(t *testing.T) {
		r := newRig(t)
		gh := r.u.Cfg.Updates.GH
		hostGH(r, gh)
		r.publish(release{version: "0.3.0"})
		q := r.ask(release{version: "0.3.0"})
		if res, ms := r.tap(q.Code, "apply"); res != ResInstalled {
			t.Fatalf("got %q: %+v", res, ms)
		}
		b, err := os.ReadFile(filepath.Join(r.web, "verify-calls"))
		if err != nil {
			t.Fatal("verify-release of the installed pullgate was not called")
		}
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		if len(lines) != 2 {
			t.Fatalf("want a check before the question and one on Apply, got %q", lines)
		}
		for _, l := range lines {
			if !strings.HasSuffix(l, " --gh "+gh) {
				t.Errorf("the check %q does not use the host's gh %s", l, gh)
			}
		}
	})
	t.Run("no gh on the host", func(t *testing.T) {
		r := newRig(t)
		hostGH(r, filepath.Join(t.TempDir(), "missing", "gh"))
		r.publish(release{version: "0.3.0"})
		res, ms := r.update()
		if res != ResChecked {
			t.Fatalf("got %q: %+v", res, ms)
		}
		one(t, ms, spool.KindNotice, "Could not look for a new release", "cannot download gh_2.102.0_linux_amd64.tar.gz")
		if _, err := os.Stat(filepath.Join(r.web, "verify-calls")); err == nil {
			t.Error("verify-release ran without a gh")
		}
	})
}

// testOwner is the Telegram ID of the approver with update = true;
// testHelper is an approver without it.
const (
	testOwner  = "111"
	testHelper = "333"
)

// TestUpdateNeedsAnUpdateApprover: only an [[approver]] with update =
// true may approve an update (DESIGN.md section 30). Any other decision
// is refused, installs nothing and leaves the question open.
func TestUpdateNeedsAnUpdateApprover(t *testing.T) {
	r := newRig(t)
	q := r.ask(release{version: "0.3.0"})
	for _, bad := range []spool.Approval{
		{QuestionID: q.Code, Action: "apply", Approver: testHelper}, // an approver without update = true
		{QuestionID: q.Code, Action: "apply", Approver: "999"},      // not an approver
		{QuestionID: q.Code, Action: "apply", Approver: testOwner, Evidence: []byte(`{"sig":"x"}`)},
	} {
		if err := r.spool.WriteApproval(bad); err != nil {
			t.Fatal(err)
		}
		if res := r.run(); res != ResNothing {
			t.Fatalf("%+v: got %q, want nothing", bad, res)
		}
		if r.binSays() != "pullgate "+installed || len(r.calls) != 0 {
			t.Fatalf("%+v must install nothing", bad)
		}
	}
	if res, ms := r.tap(q.Code, "apply"); res != ResInstalled {
		t.Fatalf("the owner's tap must still install: %q %+v", res, ms)
	}
}

// TestUpdateRequestNeedsAnUpdateApprover: /update names its approver, and
// root takes it only from an approver with update = true (DESIGN.md
// section 30). Another approver's request, or a stranger's, is removed
// and does nothing.
func TestUpdateRequestNeedsAnUpdateApprover(t *testing.T) {
	for _, who := range []string{testHelper, "999"} {
		r := newRig(t)
		r.u.Version = "dev"
		if err := r.spool.WriteCheck(who); err != nil {
			t.Fatal(err)
		}
		r.now = r.now.Add(CheckInterval)
		if res := r.run(); res != ResDev {
			t.Fatalf("%s: got %q", who, res)
		}
		if ms := r.outbox(); len(ms) != 0 {
			t.Fatalf("%s: a refused /update must get no answer: %d messages", who, len(ms))
		}
		if r.spool.HasCheck() {
			t.Fatalf("%s: the refused request must be removed", who)
		}
	}
	r := newRig(t)
	r.u.Version = "dev"
	if _, ms := r.update(); len(ms) != 1 {
		t.Fatalf("the owner's /update gets the answer: %d messages", len(ms))
	}
}

// TestRefusedUpdateRequestLooksForNothing: a refused /update ends the run
// that the path unit started for it: root does not look for a release.
func TestRefusedUpdateRequestLooksForNothing(t *testing.T) {
	r := newRig(t)
	r.publish(release{version: "0.3.0"})
	if err := r.spool.WriteCheck(testHelper); err != nil {
		t.Fatal(err)
	}
	r.now = r.now.Add(CheckInterval)
	if res := r.run(); res != ResNothing {
		t.Fatalf("got %q", res)
	}
	if _, err := os.Stat(filepath.Join(r.web, "gh-calls")); err == nil {
		t.Fatal("a refused /update must not look for a release")
	}
	if ms := r.outbox(); len(ms) != 0 {
		t.Fatalf("no notice: %d messages", len(ms))
	}
}

// TestUpdateSpoolTakesOnlyUpdate: in the spool of the updates only the
// command update counts; a status file there, also of an update
// approver, is refused and makes root look for nothing.
func TestUpdateSpoolTakesOnlyUpdate(t *testing.T) {
	r := newRig(t)
	r.publish(release{version: "0.3.0"})
	if err := os.WriteFile(filepath.Join(r.spool.CheckDir(), spool.RequestStatus), []byte(`{"command":"status","approvers":["`+testOwner+`"]}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.now = r.now.Add(CheckInterval)
	if res := r.run(); res != ResNothing {
		t.Fatalf("got %q", res)
	}
	if _, err := os.Stat(filepath.Join(r.web, "gh-calls")); err == nil {
		t.Fatal("a status file in the spool of the updates must not look for a release")
	}
}

// TestUpdateConfigsOfTheHost: the new pullgate reads the configs of the
// host before it is installed. When it refuses one, or gives no clear
// answer, nothing is installed, and the owner reads why.
func TestUpdateConfigsOfTheHost(t *testing.T) {
	refused := `refused: /etc/pullgate/config-repo.toml: [watch] paths: "gate/" can match no path. Fix: use "gate/**"`
	for _, tc := range []struct{ name, script, want string }{
		{"refused", "echo '" + refused + "'", `pullgate 0.3.0 refuses a config of this host: /etc/pullgate/config-repo.toml: [watch] paths: &#34;gate/&#34; can match no path. Fix: use &#34;gate/**&#34;`},
		{"no such command", "exit 1", "could not check the configs of this host"},
		{"no answer", ":", "no clear answer"},
		{"ok and more", "echo ok; echo more", "no clear answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			write(t, filepath.Join(filepath.Dir(r.unitsV), "configs-answer"), tc.script+"\n", 0o644)
			q := r.ask(release{version: "0.3.0"})
			calls := filepath.Join(filepath.Dir(r.unitsV), "configs-calls")
			if _, err := os.Stat(calls); err == nil {
				t.Fatal("the new pullgate ran before the tap")
			}
			res, ms := r.tap(q.Code, "apply")
			if res != ResFailed {
				t.Fatalf("got %q, want %q: %+v", res, ResFailed, ms)
			}
			one(t, ms, spool.KindReply, tc.want, "Nothing was installed")
			if r.binSays() != "pullgate "+installed {
				t.Fatal("a new version was installed")
			}
			if len(r.calls) != 0 {
				t.Fatalf("the units were touched: %q", r.calls)
			}
			if b, _ := os.ReadFile(calls); string(b) != "check-configs --config-dir "+r.etc+" --files listener.toml,config-repo.toml\n" {
				t.Fatalf("the check got %q", b)
			}
			// After the fix, the same release installs.
			if err := os.Remove(filepath.Join(filepath.Dir(r.unitsV), "configs-answer")); err != nil {
				t.Fatal(err)
			}
			r.now = r.now.Add(time.Hour)
			if res, ms := r.tap(r.ask(release{version: "0.3.0"}).Code, "apply"); res != ResInstalled {
				t.Fatalf("after the fix: %q %+v", res, ms)
			}
		})
	}
	t.Run("no config that the installed pullgate reads", func(t *testing.T) {
		r := newRig(t)
		q := r.ask(release{version: "0.3.0"})
		for _, n := range []string{"listener.toml", "config-repo.toml"} {
			write(t, filepath.Join(r.etc, n), "x = 1\n", 0o644)
		}
		res, ms := r.tap(q.Code, "apply")
		if res != ResFailed || r.binSays() != "pullgate "+installed {
			t.Fatalf("got %q: %+v", res, ms)
		}
		one(t, ms, spool.KindReply, "reads no config", "Nothing was installed")
	})
	t.Run("a listener config with another name", func(t *testing.T) {
		r := newRig(t)
		q := r.ask(release{version: "0.3.0"})
		r.u.Cfg.Path = filepath.Join(r.etc, "main.toml")
		res, ms := r.tap(q.Code, "apply")
		if res != ResFailed || r.binSays() != "pullgate "+installed {
			t.Fatalf("got %q: %+v", res, ms)
		}
		one(t, ms, spool.KindReply, "name it listener.toml", "Nothing was installed")
	})
}
