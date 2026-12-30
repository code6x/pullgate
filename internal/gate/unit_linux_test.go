package gate

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/hostcheck"
)

// fakeSystemdRun is a systemd-run for the tests. It writes its arguments
// to CTRL/unit-args, and fails as the files in CTRL ask. Else it runs the
// command with the --setenv variables, with the bound paths mapped back
// to their sources (there is no mount here), and gives its exit status.
const fakeSystemdRun = `#!/bin/sh
printf '%s\n' "$@" > CTRL/unit-args
if [ -e CTRL/unit-fail ]; then echo "Failed to start transient service unit: Access denied" >&2; exit 1; fi
if [ -e CTRL/unit-quiet-fail ]; then exit 1; fi
if [ -e CTRL/unit-217 ]; then exit 217; fi
binds=""
wd=/
while [ $# -gt 0 ]; do
	case "$1" in
	--property=BindReadOnlyPaths=*) binds="$binds
${1#--property=BindReadOnlyPaths=}" ;;
	--property=WorkingDirectory=*) wd="${1#--property=WorkingDirectory=}" ;;
	--) shift; break ;;
	esac
	shift
done
map() {
	v="$1"
	IFS='
'
	for b in $binds; do
		if [ "$v" = "${b#*:}" ]; then v="${b%%:*}"; fi
	done
	unset IFS
	printf '%s' "$v"
}
# "$1" "$2" are /usr/bin/env -i, then the variables, then /bin/sh -c
# WRAPPER. The group and cgroup checks of the wrapper need a real unit
# (TestUnitWrapper and test/units test them), so the fake writes the
# start mark itself.
shift 2
vars=""
while [ "$1" != /bin/sh ]; do
	vars="$vars
${1%%=*}=$(map "${1#*=}")"
	shift
done
shift 3
cd "$(map "$wd")" || exit 200
printf 'pullgate: the sandbox started\n'
IFS='
'
# shellcheck disable=SC2086
env -i $vars "$@" 2>&1
`

func (f *fixture) useSystemd(extra string) {
	f.t.Helper()
	p := filepath.Join(f.cfg, name+".toml")
	b, err := os.ReadFile(p)
	if err != nil {
		f.t.Fatal(err)
	}
	text := strings.Replace(string(b), "[commands]\n", "[commands]\ncheck_sandbox = \"systemd\"\n"+extra, 1)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.script("systemd-run", strings.ReplaceAll(strings.TrimPrefix(fakeSystemdRun, "#!/bin/sh\n"), "CTRL", f.ctrl))
	old, oldGroups := SystemdRun, checkUserGroups
	SystemdRun = filepath.Join(f.base, "bin", "systemd-run")
	checkUserGroups = func(int) error { return nil }
	f.t.Cleanup(func() { SystemdRun, checkUserGroups = old, oldGroups })
	f.load()
}

func (f *fixture) unitArgs() []string {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.ctrl, "unit-args"))
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

func TestSystemdSandboxAsksTheSameQuestion(t *testing.T) {
	var texts [2]string
	for i, sys := range []bool{false, true} {
		f := newFixture(t, ``, "")
		if sys {
			f.useSystemd("")
		}
		f.commit("first", "one", nil)
		f.r.Commit("second", map[string]string{"value": "two\n"})
		if r := f.run(); r != Sent {
			t.Fatalf("systemd=%v: run: %s", sys, r)
		}
		texts[i] = f.ask().Text
		if _, err := os.Stat(filepath.Join(f.ctrl, "check-uid")); err != nil {
			t.Fatalf("systemd=%v: the check did not run", sys)
		}
		if sys {
			a := f.unitArgs()
			if !slices.Contains(a, "PULLGATE_TREE="+CheckMount+"/new") || !slices.Contains(a, "PULLGATE_CHANGED_FILES="+CheckMount+"/changed") {
				t.Fatalf("the unit does not name the bound tree:\n%s", strings.Join(a, "\n"))
			}
		}
	}
	// The SHAs differ between the two remotes; the rest is the same.
	if strip(texts[0]) != strip(texts[1]) || !strings.Contains(texts[1], "value two") {
		t.Fatalf("questions differ:\n%s\n---\n%s", texts[0], texts[1])
	}
}

// strip takes out the words with a SHA in them.
func strip(s string) string {
	var out []string
	for _, w := range strings.Fields(s) {
		if !strings.Contains(w, "<code>") && !strings.Contains(w, "href") {
			out = append(out, w)
		}
	}
	return strings.Join(out, " ")
}

func TestSystemdSandboxExit3IsNothingToApply(t *testing.T) {
	f := newFixture(t, ``, "")
	f.useSystemd("")
	f.commit("docs", "one", map[string]string{"nothing-here": "x"})
	if r := f.run(); r != NothingToDo {
		t.Fatalf("run: %s, want %s", r, NothingToDo)
	}
	if contains(f.outbox(), "") {
		t.Fatal("exit 3 must send no message")
	}
}

func TestSystemdSandboxFailedCheck(t *testing.T) {
	f := newFixture(t, ``, "")
	f.useSystemd("")
	f.commit("bad", "one", map[string]string{"fail-check": "x"})
	if r := f.run(); r != CheckFailed {
		t.Fatalf("run: %s", r)
	}
	if !contains(f.outbox(), "bad config &lt;b&gt;") {
		t.Fatal("the notice must show the output of the check")
	}
}

func TestSystemdSandboxThatCannotStartIsAFailedCheck(t *testing.T) {
	for _, c := range []struct{ name, file string }{
		{"systemd-run fails", "unit-fail"},
		{"systemd-run fails with no text", "unit-quiet-fail"},
		{"the unit cannot start the command", "unit-217"},
		{"no systemd-run", ""},
		{"check_user has other groups", "groups"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, ``, "")
			f.useSystemd("")
			switch c.file {
			case "":
				SystemdRun = filepath.Join(f.base, "no-such-systemd-run")
			case "groups":
				checkUserGroups = func(int) error { return errors.New("check_user x is in other groups") }
			default:
				if err := os.WriteFile(filepath.Join(f.ctrl, c.file), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			f.commit("first", "one", nil)
			if r := f.run(); r != CheckFailed {
				t.Fatalf("run: %s, want %s", r, CheckFailed)
			}
			out := f.outbox()
			if !contains(out, "The check of") || !contains(out, "the sandbox did not start: systemd could not start the transient unit") {
				t.Fatalf("notice: %+v", out)
			}
			if contains(out, "Access denied") || contains(out, "other groups") {
				t.Fatal("the cause must not be in the notice: only the fixed reason")
			}
			if _, err := os.Stat(filepath.Join(f.ctrl, "check-uid")); err == nil {
				t.Fatal("the check ran")
			}
			if r := f.run(); r != Nothing {
				t.Fatalf("second run: %s: a failed check is not tried again", r)
			}
		})
	}
}

func TestSystemdSandboxSummaryThatCannotStart(t *testing.T) {
	f := newFixture(t, ``, "")
	f.useSystemd("")
	f.script("check.sh", "exit 0\n")
	f.load()
	f.script("systemd-run", "case \"$*\" in *summary.sh*) exit 1;; esac\n"+strings.ReplaceAll(strings.TrimPrefix(fakeSystemdRun, "#!/bin/sh\n"), "CTRL", f.ctrl))
	f.commit("first", "one", nil)
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	if q := f.ask(); !strings.Contains(q.Text, "the sandbox did not start") {
		t.Fatalf("question: %s", q.Text)
	}
}

func TestUnitArgs(t *testing.T) {
	f := newFixture(t, ``, "")
	f.useSystemd("check_memory = \"512M\"\ncheck_tasks = 64\n")
	c := cmdEnv{SHA: "a", OldSHA: "b", Tree: "/var/lib/pullgate/x/trees/p-1/run-new", OldTree: "/var/lib/pullgate/x/trees/p-1/run-old", Changed: "/var/lib/pullgate/x/trees/p-1/run-changed", Instances: "/var/lib/pullgate/x/trees/p-1/run-instances.json", Report: "/should/not/be/here"}
	a := f.env.unitArgs("pullgate-check-x-1.service", []string{"/usr/local/bin/check", "--flag"}, c)
	props := map[string]bool{}
	for _, s := range a {
		if v, ok := strings.CutPrefix(s, "--property="); ok {
			props[v] = true
		}
	}
	want := []string{
		"User=" + strconv.Itoa(f.env.Sandbox.UID), "Group=" + strconv.Itoa(f.env.Sandbox.GID),
		"PrivateNetwork=yes", "IPAddressDeny=any", "RestrictAddressFamilies=AF_UNIX",
		"PrivateIPC=yes", "MemoryMax=536870912", "TasksMax=64", "RuntimeMaxSec=300000ms", "KillMode=control-group", "KillSignal=SIGKILL", "TemporaryFileSystem=/run:ro",
		"CapabilityBoundingSet=", "ProtectProc=invisible", "ProcSubset=pid",
		"BindReadOnlyPaths=" + c.Tree + ":" + CheckMount + "/new",
		"BindReadOnlyPaths=" + c.OldTree + ":" + CheckMount + "/old",
		"BindReadOnlyPaths=" + c.Changed + ":" + CheckMount + "/changed",
		"BindReadOnlyPaths=" + c.Instances + ":" + CheckMount + "/instances.json",
		"InaccessiblePaths=-/etc/pullgate", "InaccessiblePaths=-/var/lib/pullgate", "InaccessiblePaths=-/var/spool/pullgate", "InaccessiblePaths=-" + ListenerStateDir,
		"InaccessiblePaths=-" + f.cfg, "InaccessiblePaths=-" + filepath.Join(f.base, "state"), "InaccessiblePaths=-" + filepath.Join(f.base, "spool"),
		"WorkingDirectory=" + CheckMount + "/new",
	}
	for _, w := range want {
		if !props[w] {
			t.Errorf("no --property=%s", w)
		}
	}
	for p := range props {
		if strings.HasPrefix(p, "InaccessiblePaths=-/etc/pullgate-recipes") || strings.Contains(p, "AF_INET") {
			t.Errorf("unwanted property %s", p)
		}
	}
	wantEnv := []string{"PULLGATE_INSTANCE=" + name, "PULLGATE_SHA=a", "PULLGATE_OLD_SHA=b", "PULLGATE_TREE=" + CheckMount + "/new", "PULLGATE_OLD_TREE=" + CheckMount + "/old",
		"PULLGATE_CHANGED_FILES=" + CheckMount + "/changed", "PULLGATE_FAILED_SHA=", "PULLGATE_ROLLBACK=", "PULLGATE_INSTANCES_FILE=" + CheckMount + "/instances.json", "PATH=" + cmdPath}
	cmdline := append(append([]string{"/usr/bin/env", "-i"}, wantEnv...), "/bin/sh", "-c", unitWrapper(f.env.Sandbox.GID, 512<<20, 64), "/usr/local/bin/check", "--flag")
	if i := slices.Index(a, "--"); i < 0 || !slices.Equal(a[i+1:], cmdline) {
		t.Errorf("command line:\n%s\nwant\n%s", strings.Join(a[i+1:], "\n"), strings.Join(cmdline, "\n"))
	}
	if slices.ContainsFunc(a, func(s string) bool { return strings.HasPrefix(s, "--setenv") }) {
		t.Error("the environment is in the command line (env -i), not --setenv")
	}
	for _, flag := range []string{"--wait", "--pipe", "--quiet", "--collect", "--unit=pullgate-check-x-1.service"} {
		if !slices.Contains(a, flag) {
			t.Errorf("no %s", flag)
		}
	}

	// With the network: no PrivateNetwork=, and the IP families.
	f.env.Cfg.Commands.SandboxNetwork = true
	a = f.env.unitArgs("u.service", []string{"/bin/true"}, cmdEnv{Tree: "/t"})
	if slices.Contains(a, "--property=PrivateNetwork=yes") || slices.Contains(a, "--property=IPAddressDeny=any") || slices.Contains(a, "--property=TemporaryFileSystem=/run:ro") || !slices.Contains(a, "--property=RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6") {
		t.Errorf("network: %v", a)
	}
	if slices.Contains(a, "PULLGATE_OLD_TREE="+CheckMount+"/old") || slices.ContainsFunc(a, func(s string) bool { return strings.Contains(s, ":"+CheckMount+"/old") }) {
		t.Errorf("no old tree, but it is bound: %v", a)
	}
}

// unitSettings reads the [Service] settings of a unit file: each key with
// its values, in order.
func unitSettings(t *testing.T, path string) map[string][]string {
	t.Helper()
	fh, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fh.Close() }()
	m := map[string][]string{}
	in := false
	s := bufio.NewScanner(fh)
	for s.Scan() {
		l := strings.TrimSpace(s.Text())
		switch {
		case strings.HasPrefix(l, "["):
			in = l == "[Service]"
		case in && l != "" && !strings.HasPrefix(l, "#"):
			k, v, _ := strings.Cut(l, "=")
			m[k] = append(m[k], v)
		}
	}
	return m
}

// TestUnitSandboxIsNeverWeaker compares the transient unit with the
// sandbox of pullgate-run@.service: every setting that applies to a
// process of check_user is the same, or stronger as said here.
func TestUnitSandboxIsNeverWeaker(t *testing.T) {
	run := unitSettings(t, filepath.Join("..", "..", "contrib", "systemd", "pullgate-run@.service"))
	for _, network := range []bool{false, true} {
		t.Run(map[bool]string{false: "no network", true: "network"}[network], func(t *testing.T) { compareWithRunUnit(t, run, network) })
	}
}

func compareWithRunUnit(t *testing.T, run map[string][]string, network bool) {
	f := newFixture(t, ``, "")
	f.useSystemd("")
	f.env.Cfg.Commands.SandboxNetwork = network
	unit := map[string][]string{}
	for _, s := range f.env.unitArgs("u.service", []string{"/bin/true"}, cmdEnv{Tree: "/t"}) {
		if v, ok := strings.CutPrefix(s, "--property="); ok {
			k, val, _ := strings.Cut(v, "=")
			unit[k] = append(unit[k], val)
		}
	}
	// The settings of root's process, not of check_user's.
	notForCheck := map[string]string{
		"Type":                "the transient unit runs one command",
		"ExecStart":           "the transient unit runs check or summary",
		"SyslogIdentifier":    "the output goes to pullgate through the pipe, not the journal",
		"TimeoutStartSec":     "RuntimeMaxSec= is check_timeout",
		"StateDirectory":      "root's state; the unit cannot see it at all",
		"StateDirectoryMode":  "root's state; the unit cannot see it at all",
		"ReadWritePaths":      "root writes the spool; the unit cannot see it at all",
		"AmbientCapabilities": "checked below",
	}
	for k, want := range run {
		if why, ok := notForCheck[k]; ok {
			t.Logf("%s: not compared: %s", k, why)
			continue
		}
		got := unit[k]
		switch k {
		case "CapabilityBoundingSet":
			if !slices.Equal(got, []string{""}) {
				t.Errorf("CapabilityBoundingSet= must be empty, got %q", got)
			}
		case "RestrictAddressFamilies":
			if len(got) != 1 || len(strings.Fields(got[0])) > len(strings.Fields(want[0])) {
				t.Errorf("RestrictAddressFamilies: %q is not a part of %q", got, want)
			}
			for _, fam := range strings.Fields(got[0]) {
				if !slices.Contains(strings.Fields(want[0]), fam) {
					t.Errorf("RestrictAddressFamilies: %s is more than the run unit allows", fam)
				}
			}
		default:
			if !slices.Equal(got, want) {
				t.Errorf("%s: the transient unit has %q, the run unit %q", k, got, want)
			}
		}
	}
	if !slices.Equal(unit["AmbientCapabilities"], []string{""}) {
		t.Errorf("AmbientCapabilities= must be empty, got %q", unit["AmbientCapabilities"])
	}
	need := []string{"PrivateIPC", "MemoryMax", "TasksMax", "RuntimeMaxSec", "InaccessiblePaths", "BindReadOnlyPaths", "User", "Group"}
	if !network {
		need = append(need, "PrivateNetwork", "IPAddressDeny", "TemporaryFileSystem")
	}
	for _, k := range need {
		if len(unit[k]) == 0 {
			t.Errorf("no %s=", k)
		}
	}
}

func TestShortTreesInTheUnit(t *testing.T) {
	if got := shortTrees("error in "+CheckMount+"/new/a.yaml, was "+CheckMount+"/old/a.yaml", "/x", "/y"); got != "error in NEW/a.yaml, was OLD/a.yaml" {
		t.Fatal(got)
	}
}

func TestCheckUserGroups(t *testing.T) {
	// The test user: the result depends on its groups, but it must not
	// fail on a lookup.
	err := checkUserGroups(os.Getuid())
	if err != nil && !strings.Contains(err.Error(), "Fix:") {
		t.Fatalf("no fix in %v", err)
	}
	if checkUserGroups(1<<30) == nil {
		t.Fatal("an unknown user passed")
	}
}

// It asks the systemctl that is there: Ubuntu 18.04 has only
// /bin/systemctl. It does not use --value, which systemd before 230 does
// not know.
func TestSystemdVersion(t *testing.T) {
	d := t.TempDir()
	old := hostcheck.SystemctlPaths
	t.Cleanup(func() { hostcheck.SystemctlPaths = old })
	prog := filepath.Join(d, "systemctl")
	hostcheck.SystemctlPaths = []string{filepath.Join(d, "usr", "systemctl"), prog}
	if _, err := SystemdVersion(context.Background()); err == nil || !strings.Contains(err.Error(), prog) {
		t.Fatalf("no systemctl: %v", err)
	}
	for out, want := range map[string]int{"Version=255.4-1ubuntu8.18": 255, "Version=237": 237, "Version=248~rc1": 248, "248": 248, "Version=": 0, "Version=nothing": 0, "nothing": 0, "": 0, "Version=1234567": 0, "Tainted=255": 0} {
		if err := os.WriteFile(prog, []byte("#!/bin/sh\n[ \"$*\" = 'show --property=Version' ] || exit 1\necho '"+out+"'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		v, err := SystemdVersion(context.Background())
		if v != want || (want == 0) != (err != nil) {
			t.Errorf("%q: %d, %v", out, v, err)
		}
	}
}

func TestUnitWrapper(t *testing.T) {
	d := t.TempDir()
	prog := filepath.Join(d, "prog")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\necho out; echo err >&2; env | sort; exit 3\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	var groups []string
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "Groups:"); ok {
			groups = strings.Fields(v)
		}
	}
	run := func(w string, env ...string) (int, string) {
		cmd := exec.Command("/bin/sh", "-c", w, prog)
		cmd.Env = env
		var buf strings.Builder
		cmd.Stdout = &buf
		err := cmd.Run()
		return exitCode(err), buf.String()
	}
	w := unitWrapper(1, 1, 8)
	if strings.Contains(w, "exec ") || !strings.HasPrefix(w, "trap 'exit 1' HUP INT TERM PIPE; printf '"+strings.TrimSuffix(StartMark, "\n")+"\\n'; ") || strings.Contains(w, "${") || strings.Contains(w, "$$") {
		t.Fatalf("the wrapper must keep the shell as the main process, trap the clean signals, and hold nothing systemd expands: %s", w)
	}
	// A group that the test process does not have: the wrapper refuses.
	if code, out := run(unitWrapper(1<<30, 1<<30, 256)); len(groups) > 0 && (code != GroupStatus || out != StartMark) {
		t.Fatalf("other groups: exit %d %q, want %d and only the start mark", code, out, GroupStatus)
	}
	if len(groups) > 1 {
		t.Skipf("the test user has %d groups; only the refusal is tested", len(groups))
	}
	gid := os.Getgid()
	if len(groups) == 1 {
		gid, _ = strconv.Atoi(groups[0])
	}
	// The cgroup of the test has other limits: the wrapper refuses.
	if code, out := run(unitWrapper(gid, 12345<<20, 7)); code != CgroupStatus || out != StartMark {
		t.Fatalf("cgroup limits: exit %d %q, want %d", code, out, CgroupStatus)
	}
}

func TestRunnable(t *testing.T) {
	d := t.TempDir()
	for body, ok := range map[string]bool{"#!/bin/sh\nexit 0\n": true, "#! /bin/sh\n": true, "\x7fELF\x02\x01": true, "": false, "exit 0\n": false, "#": false, "#!": false, "#!\n": false, "#!  \n": false, "#!sh\n": false} {
		p := filepath.Join(d, "p")
		if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := runnable(p); (err == nil) != ok {
			t.Errorf("%q: %v", body, err)
		}
	}
	if runnable(filepath.Join(d, "missing")) == nil {
		t.Error("a missing program passed")
	}
}

func TestSafeProperty(t *testing.T) {
	for v, ok := range map[string]bool{
		"--property=BindReadOnlyPaths=/var/lib/pullgate/x/t:/run/pullgate-check/new": true,
		"--property=BindReadOnlyPaths=/var/lib/a b/t:/run/pullgate-check/new":        false,
		"--property=BindReadOnlyPaths=/var/lib/a:b/t:/run/pullgate-check/new":        false,
		"--property=InaccessiblePaths=-/etc/pullgate":                                true,
		"--property=InaccessiblePaths=-/etc/pull%hgate":                              false,
		"--property=InaccessiblePaths=-/etc/\"x":                                     false,
		"--property=WorkingDirectory=/run/pullgate-check/new":                        true,
		"--property=SystemCallFilter=~@resources @mount":                             true,
	} {
		if safeProperty(v) != ok {
			t.Errorf("%s: want %v", v, ok)
		}
	}
}

func TestSystemdSandboxRefusesAnUnsafePath(t *testing.T) {
	f := newFixture(t, ``, "")
	f.useSystemd("")
	f.env.Spool.Base = filepath.Join(f.base, "spool dir")
	f.commit("first", "one", nil)
	if r := f.run(); r != CheckFailed {
		t.Fatalf("run: %s", r)
	}
	if _, err := os.Stat(filepath.Join(f.ctrl, "unit-args")); err == nil {
		t.Fatal("systemd-run ran")
	}
}

func TestHiddenProgram(t *testing.T) {
	f := newFixture(t, ``, "")
	f.useSystemd("")
	d := t.TempDir()
	link := filepath.Join(d, "check")
	if err := os.WriteFile(filepath.Join(f.cfg, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(f.cfg, "x"), link); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{"/usr/local/lib/x/check": "", "/etc/pullgate/check": "/etc/pullgate", "/run/check": "/run", "/run/pullgate-check/new/check": "/run", link: f.cfg} {
		if got := f.env.HiddenProgram(p); got != want {
			t.Errorf("%s: %q, want %q", p, got, want)
		}
	}
	f.env.Cfg.Commands.SandboxNetwork = true
	if got := f.env.HiddenProgram("/run/check"); got != "" {
		t.Errorf("with the network /run stays: %q", got)
	}
	if got := f.env.HiddenProgram("/run/pullgate-check/new/check"); got != CheckMount {
		t.Errorf("the tree mount: %q", got)
	}
}
