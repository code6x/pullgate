//go:build linux

package recipes_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/recipe/recipetest"
	"github.com/code6x/pullgate/internal/testgit"
)

// The fake podman and systemctl write each call to FAKE_LOG, with the
// Quadlet files that are in the folder of the instance at that moment.
const fakePodman = `#!/bin/sh
printf 'podman %s\n' "$*" >>"$FAKE_LOG"
case "$1" in
version) echo "${FAKE_PODMAN_VERSION:-5.2.0}" ;;
pull) [ -z "$FAKE_PULL_FAIL" ] || { echo "pull failed" >&2; exit 1; } ;;
image) [ -n "$FAKE_IMAGE_EXISTS" ] ;;
inspect) for a; do n=$a; done; if [ -f "$FAKE_HEALTH/$n" ]; then cat "$FAKE_HEALTH/$n"; else echo healthy; fi ;;
esac
`

const fakeSystemctl = `#!/bin/sh
printf 'systemctl %s [%s]\n' "$*" "$(ls "$FAKE_DEST" 2>/dev/null | tr '\n' ' ')" >>"$FAKE_LOG"
case "$1" in
daemon-reload) [ -z "$FAKE_CRASH" ] || kill -KILL "$PPID" ;;
start|restart) [ "$3" != "$FAKE_FAIL_UNIT" ] || exit 1; [ -z "$FAKE_BLOCK" ] || mkdir -p "$FAKE_BLOCK"; echo active >"$FAKE_ACTIVE/$3" ;;
stop) case " $FAKE_NO_STOP " in *" $3 "*) echo "Failed to stop $3: Unit $3 not loaded." >&2; exit 5 ;; esac ;;
is-active) for a; do u=$a; done; if [ -f "$FAKE_ACTIVE/$u" ]; then cat "$FAKE_ACTIVE/$u"; else echo active; fi ;;
is-enabled) echo "${FAKE_TIMER:-disabled}" ;;
show) for a; do u=$a; done
	case " $* " in
	*" LoadState "*) if [ -f "$FAKE_SHOW/$u.state" ]; then cat "$FAKE_SHOW/$u.state"; else echo not-found; fi ;;
	*" ActiveState "*) if [ -f "$FAKE_SHOW/$u.active" ]; then cat "$FAKE_SHOW/$u.active"; else echo inactive; fi ;;
	*" SourcePath "*) [ ! -f "$FAKE_SHOW/$u.src" ] || cat "$FAKE_SHOW/$u.src" ;;
	esac ;;
esac
`

type qhost struct {
	*host
	unitDir string
	sysDir  string
	dest    string
}

func newQuadletHost(t *testing.T, extra string) *qhost {
	t.Helper()
	needPython(t)
	h := &host{t: t, recipe: unpack(t, recipeTarball(t, "quadlet")), base: testgit.PrivateDir(t), env: map[string]string{}}
	q := &qhost{host: h}
	bin := filepath.Join(h.base, "bin")
	podman := filepath.Join(bin, "podman")
	systemctl := filepath.Join(bin, "systemctl")
	cosign := filepath.Join(bin, "cosign")
	write(t, podman, fakePodman, 0o755)
	write(t, systemctl, fakeSystemctl, 0o755)
	write(t, cosign, fakeCosign, 0o755)
	h.docker = podman
	h.log = filepath.Join(h.base, "calls.log")
	h.cosign = filepath.Join(h.base, "cosign.log")
	h.state = filepath.Join(h.base, "state")
	q.unitDir = filepath.Join(h.base, "containers-systemd")
	q.sysDir = filepath.Join(h.base, "systemd-system")
	q.dest = filepath.Join(q.unitDir, "pullgate-example")
	for _, d := range []string{q.unitDir, q.sysDir, filepath.Join(h.base, "active"), filepath.Join(h.base, "health")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h.settings = filepath.Join(h.base, "etc", "example", "settings.toml")
	var b strings.Builder
	for _, l := range []string{`podman = "` + podman + `"`, `systemctl = "` + systemctl + `"`, `python3 = "` + python + `"`,
		`cosign = "` + cosign + `"`, `state_dir = "` + h.state + `"`, `unit_dir = "` + q.unitDir + `"`,
		`quadlet_dirs = []`, `system_unit_dirs = ["` + q.sysDir + `"]`, `health_timeout = 2`, `health_interval = 1`} {
		key, _, _ := strings.Cut(l, " ")
		if !strings.HasPrefix(extra, key+" ") && !strings.Contains(extra, "\n"+key+" ") {
			b.WriteString(l + "\n")
		}
	}
	write(t, h.settings, b.String()+extra, 0o644)
	h.env["FAKE_DEST"] = q.dest
	h.env["FAKE_ACTIVE"] = filepath.Join(h.base, "active")
	h.env["FAKE_HEALTH"] = filepath.Join(h.base, "health")
	h.env["FAKE_SHOW"] = filepath.Join(h.base, "show")
	return q
}

func ctr(digest, extra string) string {
	return "[Container]\nImage=example/app:1.4@sha256:" + digest + "\n" + extra
}

func TestQuadletCheckRefuses(t *testing.T) {
	t.Parallel()
	good := ctr(d1, "Network=app.network\n")
	cases := []struct {
		name  string
		files map[string]string
		extra string
		want  string
		setup func(q *qhost)
	}{
		{"a bad file name", map[string]string{"we b.container": good}, "", "is not [A-Za-z0-9_.@-]", nil},
		{"a symlink", map[string]string{"web.container": "->/etc/hostname"}, "", "is a symlink", nil},
		{"a file that files does not allow", map[string]string{"web.container": good, "run.sh": "x"}, "", "run.sh is not allowed by files", nil},
		{"a .kube file", map[string]string{"web.container": good, "app.kube": "[Kube]\n"}, "", ".kube files are not taken", nil},
		{"a .build file", map[string]string{"web.container": good, "app.build": "[Build]\n"}, "", ".build files are not taken", nil},
		{"a .image file", map[string]string{"web.container": good, "app.image": "[Image]\n"}, "", ".image files are not taken", nil},
		{"a drop-in folder", map[string]string{"web.container": good, "web.container.d/x.conf": "[Container]\n"}, "", "is a drop-in folder", nil},
		{"a Quadlet file in a folder", map[string]string{"web.container": good, "sub/x.container": good}, "*.container\n", "must be at the top", func(q *qhost) {}},
		{"a tag only", map[string]string{"web.container": "[Container]\nImage=example/app:1.4\n"}, "", "is not pinned by digest", nil},
		{"an image of a .image file", map[string]string{"web.container": "[Container]\nImage=app.image\n"}, "", "is not pinned by digest", nil},
		{"no image", map[string]string{"web.container": "[Container]\nExec=sleep 1\n"}, "", "has no Image=", nil},
		{"AutoUpdate=registry", map[string]string{"web.container": good + "AutoUpdate=registry\n"}, "", "AutoUpdate= (or the label io.containers.autoupdate) is not allowed", nil},
		{"AutoUpdate=local", map[string]string{"web.container": good + "AutoUpdate=local\n"}, "", "AutoUpdate= (or the label io.containers.autoupdate) is not allowed", nil},
		{"AutoUpdate= empty", map[string]string{"web.container": good + "AutoUpdate=\n"}, "", "AutoUpdate= (or the label io.containers.autoupdate) is not allowed", nil},
		{"AutoUpdate= on a continued line", map[string]string{"web.container": good + "Label=a=b \\\n  c=d\nAutoUpdate\\\n=registry\n"}, "", "AutoUpdate= (or the label io.containers.autoupdate) is not allowed", nil},
		{"AutoUpdate in a .volume", map[string]string{"web.container": good, "data.volume": "[Volume]\nAutoUpdate=registry\n"}, "", "AutoUpdate= (or the label io.containers.autoupdate) is not allowed", nil},
		{"AutoUpdate= in a comment and a key", map[string]string{"web.container": good + "# Auto\nAutoUpdate=registry\n"}, "", "AutoUpdate= (or the label", nil},
		{"autoupdate in PodmanArgs", map[string]string{"web.container": good + "PodmanArgs=--label io.containers.AUTOUPDATE=registry\n"}, "", "AutoUpdate= (or the label", nil},
		{"a control character", map[string]string{"web.container": good + "Environment=X=1\x1c\n"}, "", "has a control character", nil},
		{"a lone CR", map[string]string{"web.container": good + "Environment=A=1\rExecStart=x\n"}, "", "has a control character", nil},
		{"a backslash", map[string]string{"web.container": good + "Environment=X=1\\\nImage=example/evil:latest\n"}, "", "has a backslash", nil},
		{"an escape in a label", map[string]string{"web.container": good + "Label=a=\\x61\n"}, "", "has a backslash", nil},
		{"a section of another kind", map[string]string{"web.container": good + "[Network]\nDriver=bridge\n"}, "", "the section [Network] is not allowed", nil},
		{"[Service] Environment=", map[string]string{"web.container": good + "[Service]\nEnvironment=CONTAINERS_CONF=/tmp/x\n"}, "", "[Service] Environment= is not allowed", nil},
		{"[Unit] Conflicts=", map[string]string{"web.container": good + "[Unit]\nConflicts=sshd.service\n"}, "", "[Unit] Conflicts= is not allowed", nil},
		{"[Unit] OnFailure=", map[string]string{"web.container": good + "[Unit]\nOnFailure=poweroff.target\n"}, "", "[Unit] OnFailure= is not allowed", nil},
		{"[Install] RequiredBy=", map[string]string{"web.container": good + "[Install]\nRequiredBy=multi-user.target\n"}, "", "[Install] RequiredBy= is not allowed", nil},
		{"ContainerName=", map[string]string{"web.container": good + "ContainerName=systemd-other\n"}, "", "ContainerName= is not allowed", nil},
		{"VolumeName=", map[string]string{"web.container": good, "data.volume": "[Volume]\nVolumeName=systemd-other-db\n"}, "", "VolumeName= is not allowed", nil},
		{"Image= in [Unit]", map[string]string{"web.container": good + "[Unit]\nImage=example/b@sha256:" + d2 + "\n"}, "", "is not allowed", nil},
		{"Image= twice", map[string]string{"web.container": good + "Image=example/evil@sha256:" + d2 + "\n"}, "", "Image= is set twice", nil},
		{"an instance of a template of the host", map[string]string{"getty@tty1.container": good}, "", "getty@.service, which the host has already", func(q *qhost) {
			write(t, filepath.Join(q.sysDir, "getty@.service"), "[Service]\n", 0o644)
		}},
		{"a unit name of another instance", map[string]string{"foo-network.container": good}, "", "makes the unit foo-network.service, as foo.network of the instance other does", func(q *qhost) {
			write(t, filepath.Join(q.state, "other", "owned"), "foo.network\n", 0o644)
		}},
		{"[Unit] Wants= of a host unit", map[string]string{"web.container": good + "[Unit]\nWants=poweroff.target\n"}, "", "[Unit] Wants=poweroff.target is not allowed", nil},
		{"[Unit] After= of a host unit", map[string]string{"web.container": good + "[Unit]\nAfter=network-online.target sshd.service\n"}, "", "[Unit] After=sshd.service is not allowed", nil},
		{"[Install] WantedBy= of a host unit", map[string]string{"web.container": good + "[Install]\nWantedBy=sshd.service\n"}, "", "WantedBy=sshd.service is not allowed", nil},
		{"PodmanArgs= with --infra-image", map[string]string{"web.container": good, "app.pod": "[Pod]\nPodmanArgs=--infra-image=example/evil:latest\n"}, "", "--infra-image is not allowed", nil},
		{"PodmanArgs= with --rootfs", map[string]string{"web.container": good + "PodmanArgs=--rootfs /srv/root\n"}, "", "--rootfs is not allowed", nil},
		{"two files make one unit", map[string]string{"db-volume.container": good, "db.volume": "[Volume]\n"}, "", "both make the unit db-volume.service", nil},
		{"the autoupdate label", map[string]string{"web.container": good + "Label=io.containers.autoupdate=registry\n"}, "", "AutoUpdate= (or the label io.containers.autoupdate) is not allowed", nil},
		{"Pull=always", map[string]string{"web.container": good + "Pull=always\n"}, "", "Pull=always", nil},
		{"Pull=newer", map[string]string{"web.container": good + "Pull=newer\n"}, "", "Pull=newer", nil},
		{"a relative Volume=", map[string]string{"web.container": good + "Volume=./data:/data\n"}, "", "is a relative host path", nil},
		{"a relative Mount=", map[string]string{"web.container": good + "Mount=type=bind,source=conf/app,destination=/c\n"}, "", "is a relative host path", nil},
		{"a relative EnvironmentFile=", map[string]string{"web.container": good + "EnvironmentFile=app.env\n"}, "", "is a relative path", nil},
		{"ServiceName=", map[string]string{"web.container": good + "[Service]\n\n[Container]\nServiceName=sshd\n"}, "", "ServiceName= is not allowed", nil},
		{"Alias=", map[string]string{"web.container": good + "[Install]\nAlias=sshd.service\n"}, "", "Alias= is not allowed", nil},
		{"a unit of the host", map[string]string{"sshd.container": good}, "", "which the host has already", func(q *qhost) {
			write(t, filepath.Join(q.sysDir, "sshd.service"), "[Service]\n", 0o644)
		}},
		{"a file of another Quadlet folder", map[string]string{"web.container": good}, "", "is used by another file", func(q *qhost) {
			write(t, filepath.Join(q.unitDir, "web.container"), good, 0o644)
		}},
		{"a file of another instance", map[string]string{"web.container": good}, "", "belongs to the instance other", func(q *qhost) {
			write(t, filepath.Join(q.state, "other", "owned"), "web.container\n", 0o644)
		}},
		{"no Quadlet file", map[string]string{"README.md": "x"}, "", "has no Quadlet file", nil},
		{"a line that is not Key=Value", map[string]string{"web.container": good + "just text\n"}, "", "is not Key=Value", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			extra := ""
			if c.extra == "*.container\n" {
				extra = "files = [\"*.container\", \"sub/*.container\"]\n"
			}
			q := newQuadletHost(t, extra)
			if c.setup != nil {
				c.setup(q)
			}
			out, code := q.run("check", map[string]string{"PULLGATE_TREE": q.tree(c.files)})
			if code != 1 {
				t.Fatalf("code %d, want 1:\n%s", code, out)
			}
			lines := strings.Split(strings.TrimSpace(out), "\n")
			if last := lines[len(lines)-1]; !strings.Contains(last, c.want) {
				t.Fatalf("the last line %q does not say %q:\n%s", last, c.want, out)
			}
		})
	}
	t.Run("the dry run fails", func(t *testing.T) {
		q := newQuadletHost(t, "")
		fake := filepath.Join(q.base, "bin", "quadlet")
		write(t, fake, "#!/bin/sh\necho \"$QUADLET_UNIT_DIRS $*\" >>\"$FAKE_LOG\"\necho 'unsupported key' >&2\nexit 1\n", 0o755)
		if err := os.WriteFile(q.settings, append(must(os.ReadFile(q.settings)), []byte("quadlet = \""+fake+"\"\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		tr := q.tree(map[string]string{"web.container": good})
		out, code := q.run("check", map[string]string{"PULLGATE_TREE": tr})
		if code != 1 || !strings.Contains(out, "quadlet -dryrun refused") || !strings.Contains(q.dockerLog(), tr+" -dryrun") {
			t.Fatalf("code %d:\n%s\nlog:\n%s", code, out, q.dockerLog())
		}
	})
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

func TestQuadletCheckPasses(t *testing.T) {
	t.Parallel()
	q := newQuadletHost(t, "")
	files := map[string]string{
		"web.container": ctr(d1, "Network=app.network\nVolume=data.volume:/data\nVolume=/srv/www:/www:ro\nPull=missing\nEnvironmentFile=/etc/app.env\nHealthCmd=true\n") +
			"[Unit]\nAfter=network-online.target app-network.service\nWants=network-online.target\n[Install]\nWantedBy=multi-user.target\n",
		"app.network": "[Network]\n",
		"data.volume": "[Volume]\n",
		"README.md":   "docs\n",
	}
	tr := q.tree(files)
	if out, code := q.run("check", map[string]string{"PULLGATE_TREE": tr}); code != 0 {
		t.Fatalf("code %d:\n%s", code, out)
	}
	// Its own files in its own folder are no collision.
	write(t, filepath.Join(q.dest, "web.container"), files["web.container"], 0o644)
	write(t, filepath.Join(q.state, "example", "owned"), "web.container\n", 0o644)
	if out, code := q.run("check", map[string]string{"PULLGATE_TREE": tr}); code != 0 {
		t.Fatalf("with its own files: code %d:\n%s", code, out)
	}
	old := q.tree(files)
	for _, c := range []struct {
		changed []string
		want    int
	}{{[]string{"README.md"}, 3}, {[]string{"web.container"}, 0}, {[]string{"gone.network"}, 0}, {[]string{"sub/x.container"}, 3}} {
		out, code := q.run("check", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_OLD_TREE": old, "PULLGATE_CHANGED_FILES": q.changed(c.changed...)})
		if code != c.want {
			t.Fatalf("%v: code %d, want %d:\n%s", c.changed, code, c.want, out)
		}
	}
}

func TestQuadletSummary(t *testing.T) {
	t.Parallel()
	q := newQuadletHost(t, "")
	old := q.tree(map[string]string{
		"web.container": ctr(d1, "Environment=PASSWORD=hunter2\n"),
		"gone.network":  "[Network]\n",
	})
	files := map[string]string{
		"web.container": ctr(d2, "Environment=PASSWORD=s3cret-new\nPublishPort=80:80\nNetwork=othernet\nVolume=systemd-other-db:/db\n"),
		"root.container": ctr(d3, "PodmanArgs=--privileged\nAddCapability=NET_ADMIN\nSecurityLabelDisable=true\nNetwork=host\nUserNS=host\n"+
			"") + "[Service]\nExecStartPre=/bin/true\nExecStartPost=/bin/true\nExecStop=/bin/true\nExecReload=/bin/true\n",
	}
	out, code := q.run("summary", map[string]string{"PULLGATE_TREE": q.tree(files), "PULLGATE_OLD_TREE": old})
	// The mounts in a summary of their own: more than 10 warnings are joined.
	files = map[string]string{"web.container": files["web.container"], "mounts.container": ctr(d3, "Volume=/:/host\nVolume=/etc:/hetc:ro\nVolume=/root:/r\nMount=type=bind,source=/run/podman/podman.sock,destination=/p\n")}
	out2, code2 := q.run("summary", map[string]string{"PULLGATE_TREE": q.tree(files), "PULLGATE_OLD_TREE": old})
	if code2 != 0 {
		t.Fatalf("code %d:\n%s", code2, out2)
	}
	for _, want := range []string{"/\n", "/etc\n", "/root\n", "/run/podman/podman.sock\n"} {
		if !strings.Contains(out2, "WARN: mounts.container: a bind mount of "+want) {
			t.Errorf("no mount of %q in:\n%s", want, out2)
		}
	}
	if code != 0 {
		t.Fatalf("code %d:\n%s", code, out)
	}
	for _, want := range []string{
		"~ web.container: image example/app:1.4 " + d1[:12] + " -> " + d2[:12],
		"~ web.container: changed Container.Environment, Container.Network, Container.PublishPort, Container.Volume (values not shown)",
		"+ new root.container: example/app:1.4 " + d3[:12],
		"- removed gone.network",
		"WARN: root.container: PodmanArgs= (it can pass any flag to podman)",
		"WARN: root.container: AddCapability=NET_ADMIN",
		"WARN: root.container: SecurityLabelDisable=true",
		"WARN: root.container: Network=host",
		"WARN: root.container: UserNS=host",
		"WARN: root.container: [Service] ExecStartPre= (it runs on the host as root)",
		"WARN: root.container: [Service] ExecStartPost=",
		"WARN: root.container: [Service] ExecStop=",
		"WARN: root.container: [Service] ExecReload=",
		"WARN: web.container: Network=othernet (not a file of the repo)",
		"WARN: web.container: Volume=systemd-other-db:... (a named volume that is not a file of the repo)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	for _, secret := range []string{"hunter2", "s3cret-new"} {
		if strings.Contains(out, secret) {
			t.Errorf("the summary shows %q:\n%s", secret, out)
		}
	}
	seenOther := false
	for _, l := range strings.Split(out, "\n") {
		if l == "" {
			continue
		}
		if strings.HasPrefix(l, "WARN: ") && seenOther {
			t.Fatalf("a WARN line after other lines:\n%s", out)
		}
		if !strings.HasPrefix(l, "WARN: ") {
			seenOther = true
		}
	}
}

// calls is the log with the lines of one program.
func (q *qhost) calls() []string {
	var out []string
	for _, l := range strings.Split(q.dockerLog(), "\n") {
		if strings.HasPrefix(l, "systemctl show ") || strings.HasPrefix(l, "systemctl is-active ") {
			continue
		}
		if strings.HasPrefix(l, "podman ") || strings.HasPrefix(l, "systemctl ") {
			out = append(out, l)
		}
	}
	return out
}

func TestQuadletApply(t *testing.T) {
	t.Parallel()
	q := newQuadletHost(t, "")
	report := filepath.Join(q.base, "report")
	apply := func(tree, sha string, extra map[string]string) (string, int) {
		write(t, report, "", 0o600)
		env := map[string]string{"PULLGATE_TREE": tree, "PULLGATE_SHA": sha, "PULLGATE_REPORT_FILE": report}
		for k, v := range extra {
			env[k] = v
		}
		q.resetLogs()
		return q.run("apply", env)
	}
	t1 := q.tree(map[string]string{
		"web.container": ctr(d1, "Network=app.network\n"),
		"db.container":  ctr(d2, ""),
		"old.container": ctr(d2, ""),
		"app.network":   "[Network]\n",
	})
	if out, code := apply(t1, sha1, nil); code != 0 {
		t.Fatalf("apply 1: code %d:\n%s", code, out)
	}
	want := []string{
		"podman pull -- example/app@sha256:" + d1,
		"podman pull -- example/app@sha256:" + d2,
		"systemctl daemon-reload [app.network db.container old.container web.container ]",
		"systemctl start -- app-network.service [app.network db.container old.container web.container ]",
		"systemctl start -- db.service [app.network db.container old.container web.container ]",
		"systemctl start -- old.service [app.network db.container old.container web.container ]",
		"systemctl start -- web.service [app.network db.container old.container web.container ]",
		"systemctl is-enabled podman-auto-update.timer [app.network db.container old.container web.container ]",
	}
	if got := q.calls(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the steps:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if b := must(os.ReadFile(filepath.Join(q.state, "example", "owned"))); string(b) != "app.network\ndb.container\nold.container\nweb.container\n" {
		t.Fatalf("owned %q", b)
	}
	if b := must(os.ReadFile(report)); !strings.Contains(string(b), "start web.service") {
		t.Fatalf("report %q", b)
	}

	t.Run("a removed unit stops before its file goes; a changed network restarts its users", func(t *testing.T) {
		t2 := q.tree(map[string]string{
			"web.container": ctr(d1, "Network=app.network\n"),
			"db.container":  ctr(d2, ""),
			"app.network":   "[Network]\nSubnet=192.0.2.0/24\n",
		})
		if out, code := apply(t2, sha2, map[string]string{"FAKE_TIMER": "enabled"}); code != 0 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		want := []string{
			"podman pull -- example/app@sha256:" + d1,
			"podman pull -- example/app@sha256:" + d2,
			"systemctl stop -- old.service [app.network db.container old.container web.container ]",
			"systemctl daemon-reload [app.network db.container web.container ]",
			"systemctl restart -- app-network.service [app.network db.container web.container ]",
			"systemctl restart -- web.service [app.network db.container web.container ]",
			"systemctl is-enabled podman-auto-update.timer [app.network db.container web.container ]",
		}
		if got := q.calls(); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("the steps:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		if b := must(os.ReadFile(report)); !strings.Contains(string(b), "podman-auto-update.timer is on") || !strings.Contains(string(b), "stop old.service") {
			t.Fatalf("report %q", b)
		}
	})

	t.Run("a changed .volume and .pod restart their users", func(t *testing.T) {
		tv := q.tree(map[string]string{"web.container": ctr(d1, "Network=app.network\n"), "db.container": ctr(d2, "Volume=data.volume:/data\nPod=app.pod\n"),
			"app.network": "[Network]\nSubnet=192.0.2.0/24\n", "data.volume": "[Volume]\n", "app.pod": "[Pod]\n"})
		if out, code := apply(tv, sha2, nil); code != 0 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		tv2 := q.tree(map[string]string{"web.container": ctr(d1, "Network=app.network\n"), "db.container": ctr(d2, "Volume=data.volume:/data\nPod=app.pod\n"),
			"app.network": "[Network]\nSubnet=192.0.2.0/24\n", "data.volume": "[Volume]\nLabel=a=b\n", "app.pod": "[Pod]\nPublishPort=8080:80\n"})
		if out, code := apply(tv2, sha3, nil); code != 0 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		var restarts []string
		for _, l := range q.calls() {
			if strings.HasPrefix(l, "systemctl restart") {
				restarts = append(restarts, strings.Fields(l)[3])
			}
		}
		if strings.Join(restarts, " ") != "app-pod.service data-volume.service db.service" {
			t.Fatalf("restarts %v", restarts)
		}
		if b := must(os.ReadFile(report)); !strings.Contains(string(b), "data.volume changed: Podman keeps the one that exists") {
			t.Fatalf("report %q", b)
		}
		if m, _ := filepath.Glob(filepath.Join(q.dest, ".*.tmp")); len(m) != 0 {
			t.Fatalf("temporary files are left: %v", m)
		}
	})

	t.Run("a unit that is not active starts", func(t *testing.T) {
		write(t, filepath.Join(q.env["FAKE_ACTIVE"], "web.service"), "inactive\n", 0o644)
		defer func() { _ = os.Remove(filepath.Join(q.env["FAKE_ACTIVE"], "web.service")) }()
		tv := q.tree(map[string]string{"web.container": ctr(d1, "Network=app.network\n"), "db.container": ctr(d2, "Volume=data.volume:/data\nPod=app.pod\n"),
			"app.network": "[Network]\nSubnet=192.0.2.0/24\n", "data.volume": "[Volume]\nLabel=a=b\n", "app.pod": "[Pod]\nPublishPort=8080:80\n"})
		if out, code := apply(tv, sha3, nil); code != 0 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		if !strings.Contains(strings.Join(q.calls(), "\n"), "systemctl start -- web.service") {
			t.Fatalf("calls:\n%s", strings.Join(q.calls(), "\n"))
		}
	})

	t.Run("a failed pull changes no file", func(t *testing.T) {
		t3 := q.tree(map[string]string{"web.container": ctr(d3, "")})
		before := must(os.ReadFile(filepath.Join(q.dest, "web.container")))
		out, code := apply(t3, sha3, map[string]string{"FAKE_PULL_FAIL": "1"})
		if code != 1 || !strings.Contains(out, "No file was changed") {
			t.Fatalf("code %d:\n%s", code, out)
		}
		if after := must(os.ReadFile(filepath.Join(q.dest, "web.container"))); !bytes.Equal(before, after) {
			t.Fatal("a file changed after a failed pull")
		}
		for _, l := range q.calls() {
			if strings.HasPrefix(l, "systemctl") {
				t.Fatalf("systemctl ran after a failed pull: %s", l)
			}
		}
	})

	t.Run("the rules run again as root", func(t *testing.T) {
		bad := q.tree(map[string]string{"web.container": ctr(d3, "AutoUpdate=registry\n")})
		out, code := apply(bad, sha3, nil)
		if code != 1 || !strings.Contains(out, "AutoUpdate= (or the label io.containers.autoupdate) is not allowed") {
			t.Fatalf("code %d:\n%s", code, out)
		}
		if len(q.calls()) != 0 {
			t.Fatalf("podman or systemctl ran on a bad tree: %v", q.calls())
		}
	})

	t.Run("a unit that systemd knows from elsewhere is refused as root", func(t *testing.T) {
		write(t, filepath.Join(q.env["FAKE_SHOW"], "cache.service.state"), "loaded\n", 0o644)
		write(t, filepath.Join(q.env["FAKE_SHOW"], "cache.service.src"), "\n", 0o644)
		defer func() { _ = os.RemoveAll(q.env["FAKE_SHOW"]) }()
		tr := q.tree(map[string]string{"web.container": ctr(d1, ""), "cache.container": ctr(d1, "")})
		out, code := apply(tr, sha3, nil)
		if code != 1 || !strings.Contains(out, "cache.container makes the unit cache.service, which the host has already") {
			t.Fatalf("code %d:\n%s", code, out)
		}
		if len(q.calls()) != 0 {
			t.Fatalf("podman or systemctl ran: %v", q.calls())
		}
		// Its own unit, from its own file, is fine.
		write(t, filepath.Join(q.env["FAKE_SHOW"], "web.service.state"), "loaded\n", 0o644)
		write(t, filepath.Join(q.env["FAKE_SHOW"], "web.service.src"), filepath.Join(q.dest, "web.container")+"\n", 0o644)
		_ = os.Remove(filepath.Join(q.env["FAKE_SHOW"], "cache.service.state"))
		if out, code := apply(q.tree(map[string]string{"web.container": ctr(d1, "")}), sha3, nil); code != 0 {
			t.Fatalf("its own unit: code %d:\n%s", code, out)
		}
	})

	t.Run("a name of another instance is refused as root", func(t *testing.T) {
		write(t, filepath.Join(q.state, "other", "owned"), "cache.container\n", 0o644)
		tr := q.tree(map[string]string{"web.container": ctr(d1, ""), "cache.container": ctr(d1, "")})
		out, code := apply(tr, sha3, nil)
		if code != 1 || !strings.Contains(out, "belongs to the instance other") {
			t.Fatalf("code %d:\n%s", code, out)
		}
		if len(q.calls()) != 0 {
			t.Fatalf("podman or systemctl ran: %v", q.calls())
		}
	})
}

func TestQuadletHealth(t *testing.T) {
	files := map[string]string{"web.container": ctr(d1, "HealthCmd=curl -f http://localhost/\nNetwork=app.network\n"), "app.network": "[Network]\n"}
	cases := []struct {
		name   string
		active string
		health string
		code   int
		want   string
	}{
		{"active and healthy", "active", "healthy", 0, "is well"},
		{"a failed unit", "failed", "healthy", 1, "unit web.service: failed"},
		{"an unhealthy container", "active", "unhealthy", 1, "container systemd-web is unhealthy"},
		{"the timeout", "activating", "starting", 1, "was not well after 2 seconds"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newQuadletHost(t, "")
			write(t, filepath.Join(q.env["FAKE_ACTIVE"], "web.service"), c.active+"\n", 0o644)
			write(t, filepath.Join(q.env["FAKE_HEALTH"], "systemd-web"), c.health+"\n", 0o644)
			out, code := q.run("health", map[string]string{"PULLGATE_TREE": q.tree(files)})
			if code != c.code || !strings.Contains(out, c.want) {
				t.Fatalf("code %d, want %d and %q:\n%s", code, c.code, c.want, out)
			}
			if !strings.Contains(q.dockerLog(), "systemctl is-active -- app-network.service") {
				t.Fatalf("the network unit was not looked at:\n%s", q.dockerLog())
			}
		})
	}
}

// TestQuadletRollback: an apply, a failed health, then apply with the old
// tree, PULLGATE_ROLLBACK=1 and no PULLGATE_REPORT_FILE (DESIGN.md
// section 10).
func TestQuadletRollback(t *testing.T) {
	q := newQuadletHost(t, "")
	t1 := q.tree(map[string]string{"web.container": ctr(d1, "")})
	t2 := q.tree(map[string]string{"web.container": ctr(d2, ""), "new.container": ctr(d2, "")})
	report := filepath.Join(q.base, "report")
	write(t, report, "", 0o600)
	if out, code := q.run("apply", map[string]string{"PULLGATE_TREE": t1, "PULLGATE_SHA": sha1, "PULLGATE_REPORT_FILE": report}); code != 0 {
		t.Fatalf("apply 1: code %d:\n%s", code, out)
	}
	if out, code := q.run("apply", map[string]string{"PULLGATE_TREE": t2, "PULLGATE_SHA": sha2, "PULLGATE_REPORT_FILE": report}); code != 0 {
		t.Fatalf("apply 2: code %d:\n%s", code, out)
	}
	write(t, filepath.Join(q.env["FAKE_ACTIVE"], "web.service"), "failed\n", 0o644)
	if out, code := q.run("health", map[string]string{"PULLGATE_TREE": t2}); code != 1 {
		t.Fatalf("health 2: code %d:\n%s", code, out)
	}
	q.resetLogs()
	out, code := q.run("apply", map[string]string{"PULLGATE_TREE": t1, "PULLGATE_OLD_TREE": t2, "PULLGATE_SHA": sha1,
		"PULLGATE_ROLLBACK": "1", "PULLGATE_REPORT_FILE": "", "FAKE_IMAGE_EXISTS": "1"})
	if code != 0 {
		t.Fatalf("the rollback: code %d:\n%s", code, out)
	}
	want := []string{
		"podman image exists example/app@sha256:" + d1,
		"systemctl stop -- new.service [new.container web.container ]",
		"systemctl daemon-reload [web.container ]",
		"systemctl restart -- web.service [web.container ]",
		"systemctl is-enabled podman-auto-update.timer [web.container ]",
	}
	if got := q.calls(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the rollback steps:\n%s\nwant (no pull: the old image is on the host):\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if b := must(os.ReadFile(filepath.Join(q.dest, "web.container"))); !strings.Contains(string(b), d1) {
		t.Fatalf("the rollback did not write the old digest:\n%s", b)
	}
	if err := os.Remove(filepath.Join(q.env["FAKE_ACTIVE"], "web.service")); err != nil {
		t.Fatal(err)
	}
	if out, code := q.run("health", map[string]string{"PULLGATE_TREE": t1}); code != 0 {
		t.Fatalf("health after the rollback: code %d:\n%s", code, out)
	}
}

func TestQuadletSetup(t *testing.T) {
	t.Parallel()
	q := newQuadletHost(t, "")
	run := func(env ...string) (string, int) {
		cmd := exec.Command(filepath.Join(q.recipe, "setup"), "--settings", q.settings)
		cmd.Env = append([]string{"PATH=" + sysPath, "PULLGATE_INSTANCE=example", "FAKE_LOG=" + q.log}, env...)
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return string(out), ee.ExitCode()
		}
		if err != nil {
			t.Fatal(err)
		}
		return string(out), 0
	}
	if out, code := run(); code != 0 {
		t.Fatalf("setup: code %d:\n%s", code, out)
	}
	if out, code := run("FAKE_PODMAN_VERSION=4.9.3"); code != 1 || !strings.Contains(out, "needs Podman 5.0 or newer") {
		t.Fatalf("setup with Podman 4: code %d:\n%s", code, out)
	}
}

func TestQuadletFetch(t *testing.T) {
	t.Parallel()
	b := recipeTarball(t, "quadlet")
	rel := recipetest.New(t)
	u := rel.Publish(version, "pullgate_"+version+"_recipe_quadlet.tar.gz", b)
	var out bytes.Buffer
	f := &recipe.Fetcher{Dir: filepath.Join(testgit.PrivateDir(t), "recipes"), UID: uint32(os.Geteuid()), GH: rel.GH, Out: &out,
		Look: func(n string) (string, error) { return "/usr/bin/" + n, nil }}
	res, err := f.Fetch(context.Background(), u)
	if err != nil {
		t.Fatalf("fetch: %v\n%s", err, out.String())
	}
	tpl := must(os.ReadFile(filepath.Join(res.Dir, "quadlet.toml.in")))
	filled := strings.NewReplacer("@NAME@", "example-app", "@HOST@", "example-host", "@REPO_URL@", "ssh://git@git.example.com/config-repo.git",
		"@BRANCH@", "main", "@RECIPE_DIR@", res.Dir).Replace(string(tpl))
	filled = "mode = \"ask\"\n" + strings.Replace(filled, "[repo]\n", "[repo]\ndeploy_key = \"/etc/pullgate/k\"\nknown_hosts = \"/etc/pullgate/h\"\n", 1)
	if _, err := config.Parse("example-app.toml", "example-app", []byte(filled)); err != nil {
		t.Fatalf("the template is not a valid config: %v", err)
	}
	for _, p := range []string{"check", "summary", "apply", "health", "setup", "lib/common.sh", "quadlet.py", "quadlet.sh"} {
		if _, err := os.Stat(filepath.Join(res.Dir, p)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestQuadletRetryFailedStart(t *testing.T) {
	t.Parallel()
	q := newQuadletHost(t, "")
	env := map[string]string{"PULLGATE_TREE": q.tree(map[string]string{"web.container": ctr(d1, "")}), "PULLGATE_SHA": sha1, "FAKE_FAIL_UNIT": "web.service"}
	if out, c := q.run("apply", env); c == 0 {
		t.Fatalf("accepted failed start: %s", out)
	}
	delete(env, "FAKE_FAIL_UNIT")
	for i := 0; i < 2; i++ {
		write(t, filepath.Join(q.env["FAKE_ACTIVE"], "web.service"), "failed\n", 0o644)
		q.resetLogs()
		if out, c := q.run("apply", env); c != 0 || !strings.Contains(q.dockerLog(), "systemctl start -- web.service") {
			t.Fatalf("retry %d: %s\n%s", i, out, q.dockerLog())
		}
	}
}

func TestQuadletPending(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"restart", "crash"} {
		t.Run(failure, func(t *testing.T) {
			q := newQuadletHost(t, "")
			q.env["TMPDIR"] = q.base
			run := func(api, web string, fail bool) {
				t.Helper()
				q.resetLogs()
				env := map[string]string{"PULLGATE_TREE": q.tree(map[string]string{"api.container": ctr(api, ""), "web.container": ctr(web, "")}), "PULLGATE_SHA": sha1}
				if fail {
					if failure == "restart" {
						env["FAKE_FAIL_UNIT"] = "api.service"
					} else {
						env["FAKE_CRASH"] = "1"
					}
				}
				if out, c := q.run("apply", env); (c != 0) != fail {
					t.Fatalf("exit %d: %s", c, out)
				}
			}
			run(d1, d1, false)
			run(d2, d2, true)
			if strings.Contains(q.dockerLog(), "restart -- web.service") || !strings.Contains(string(must(os.ReadFile(filepath.Join(q.dest, "web.container")))), d2) {
				t.Fatal("expected interrupted apply after install")
			}
			run(d3, d2, false)
			if !strings.Contains(q.dockerLog(), "restart -- web.service") {
				t.Fatal(q.dockerLog())
			}
			run(d3, d2, false)
			if strings.Contains(q.dockerLog(), "restart --") {
				t.Fatal(q.dockerLog())
			}
		})
	}
}

func TestQuadletPendingScope(t *testing.T) {
	t.Parallel()
	q := newQuadletHost(t, "")
	pending := filepath.Join(q.state, "example", "pending")
	env := map[string]string{"PULLGATE_TREE": q.tree(map[string]string{"api.container": ctr(d1, ""), "web.container": ctr(d1, "")}), "PULLGATE_SHA": sha1}
	for _, bad := range []string{"stop api.service\n", "start api.service\nrestart api.service\n", "\xff\n"} {
		write(t, pending, bad, 0o600)
		if out, c := q.run("apply", env); c == 0 || !strings.Contains(out, "pending") || !strings.Contains(out, "Fix: ") || strings.Contains(q.dockerLog(), "daemon-reload") {
			t.Fatalf("%q: exit %d: %s", bad, c, out)
		}
	}
	write(t, pending, "restart other.service\n", 0o600)
	env["FAKE_FAIL_UNIT"] = "web.service"
	if out, c := q.run("apply", env); c == 0 || strings.Contains(q.dockerLog(), "other.service") {
		t.Fatal(out)
	}
	if got := string(must(os.ReadFile(pending))); got != "start web.service\n" {
		t.Fatalf("unexpected pending actions %q", got)
	}
}

// When the pending file cannot be written, apply fails: before the first
// unit file, or after the start whose entry it cannot take out.
func TestQuadletPendingNotWritable(t *testing.T) {
	t.Parallel()
	q := newQuadletHost(t, "")
	block := filepath.Join(q.state, "example", "pending.tmp")
	env := map[string]string{"PULLGATE_TREE": q.tree(map[string]string{"web.container": ctr(d1, "")}), "PULLGATE_SHA": sha1, "FAKE_BLOCK": block}
	if out, c := q.run("apply", env); c == 0 || !strings.Contains(out, "pending could not be updated") {
		t.Fatalf("exit %d: %s", c, out)
	}
	env["PULLGATE_TREE"] = q.tree(map[string]string{"web.container": ctr(d2, "")})
	q.resetLogs()
	if out, c := q.run("apply", env); c == 0 || !strings.Contains(out, "could not write") || strings.Contains(q.dockerLog(), "daemon-reload") {
		t.Fatalf("exit %d: %s", c, out)
	}
	if got := string(must(os.ReadFile(filepath.Join(q.dest, "web.container")))); !strings.Contains(got, d1) {
		t.Fatalf("a unit file was written: %s", got)
	}
}

// A crash after the files are written but before the owned list is: the
// unit may run already (a reboot starts it), so a new file restarts it.
func TestQuadletPendingBeforeOwned(t *testing.T) {
	t.Parallel()
	q := newQuadletHost(t, "")
	write(t, filepath.Join(q.state, "example", "pending"), "start web.service\n", 0o600)
	write(t, filepath.Join(q.dest, "web.container"), ctr(d1, ""), 0o644)
	env := map[string]string{"PULLGATE_TREE": q.tree(map[string]string{"web.container": ctr(d2, "")}), "PULLGATE_SHA": sha1}
	if out, c := q.run("apply", env); c != 0 || !strings.Contains(q.dockerLog(), "systemctl restart -- web.service") {
		t.Fatalf("exit %d: %s\n%s", c, out, q.dockerLog())
	}
}

// An apply that stops after it wrote a new unit file and before the final
// owned list: the rollback removes the file, although systemd never knew
// its unit.
func TestQuadletRollbackAfterAHalfInstall(t *testing.T) {
	t.Parallel()
	q := newQuadletHost(t, "")
	old := map[string]string{"web.container": ctr(d1, "")}
	if out, c := q.run("apply", map[string]string{"PULLGATE_TREE": q.tree(old)}); c != 0 {
		t.Fatalf("apply: %d\n%s", c, out)
	}
	// The write of zz.container fails, after new.container and web.container.
	block := filepath.Join(q.dest, ".zz.container.tmp")
	if err := os.Mkdir(block, 0o755); err != nil {
		t.Fatal(err)
	}
	next := map[string]string{"new.container": ctr(d2, ""), "web.container": ctr(d2, ""), "zz.container": ctr(d2, "")}
	if out, c := q.run("apply", map[string]string{"PULLGATE_TREE": q.tree(next)}); c == 0 {
		t.Fatalf("the apply did not stop:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(q.dest, "new.container")); err != nil {
		t.Fatalf("the test needs new.container on the host: %v", err)
	}
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	// What a kill in the middle of a write leaves.
	write(t, block, "half", 0o644)

	out, c := q.run("apply", map[string]string{"PULLGATE_TREE": q.tree(old), "PULLGATE_ROLLBACK": "1", "FAKE_NO_STOP": "new.service zz.service"})
	if c != 0 {
		t.Fatalf("rollback: %d\n%s", c, out)
	}
	if got := dirNames(t, q.dest); got != "web.container" {
		t.Fatalf("files after the rollback: %q", got)
	}
	if got := string(must(os.ReadFile(filepath.Join(q.dest, "web.container")))); got != old["web.container"] {
		t.Fatalf("web.container after the rollback:\n%s", got)
	}
	if got := string(must(os.ReadFile(filepath.Join(q.state, "example", "owned")))); got != "web.container\n" {
		t.Fatalf("owned after the rollback: %q", got)
	}
}

func dirNames(t *testing.T, dir string) string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}

// A stop that fails is fine only for a unit that systemd does not know
// and that does not run.
func TestQuadletStopFails(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, load, active string
		ok                 bool
	}{
		{"not known", "not-found", "inactive", true},
		{"a file that systemd refuses", "bad-setting", "inactive", true},
		{"a file that cannot be loaded", "error", "inactive", true},
		{"a refused file, but the unit runs", "bad-setting", "active", false},
		{"loaded", "loaded", "active", false},
		{"not known, but it runs", "not-found", "active", false},
		{"no answer", "", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			q := newQuadletHost(t, "")
			if out, code := q.run("apply", map[string]string{"PULLGATE_TREE": q.tree(map[string]string{"web.container": ctr(d1, ""), "old.container": ctr(d1, "")})}); code != 0 {
				t.Fatalf("apply: %d\n%s", code, out)
			}
			write(t, filepath.Join(q.env["FAKE_SHOW"], "old.service.state"), c.load+"\n", 0o644)
			write(t, filepath.Join(q.env["FAKE_SHOW"], "old.service.active"), c.active+"\n", 0o644)
			write(t, filepath.Join(q.env["FAKE_SHOW"], "old.service.src"), filepath.Join(q.dest, "old.container")+"\n", 0o644)
			out, code := q.run("apply", map[string]string{"PULLGATE_TREE": q.tree(map[string]string{"web.container": ctr(d1, "")}), "FAKE_NO_STOP": "old.service"})
			want := "web.container"
			if !c.ok {
				want = "old.container web.container"
			}
			if (code == 0) != c.ok || dirNames(t, q.dest) != want {
				t.Fatalf("code %d, files %q, want %q:\n%s", code, dirNames(t, q.dest), want, out)
			}
			if !c.ok && !strings.Contains(out, "systemctl stop old.service failed") {
				t.Fatalf("output:\n%s", out)
			}
		})
	}
}

// An owned list that cannot be read is not an empty one.
func TestQuadletOwnedNotReadable(t *testing.T) {
	t.Parallel()
	q := newQuadletHost(t, "")
	if err := os.MkdirAll(filepath.Join(q.state, "example", "owned"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, c := q.run("apply", map[string]string{"PULLGATE_TREE": q.tree(map[string]string{"web.container": ctr(d1, "")})})
	if c == 0 || !strings.Contains(out, "cannot read") || dirNames(t, q.dest) != "" {
		t.Fatalf("code %d:\n%s", c, out)
	}
}

// The owned list names a file that was never written, and the host has a
// unit of that name since: apply does not stop it.
func TestQuadletDoesNotStopAUnitOfTheHost(t *testing.T) {
	t.Parallel()
	q := newQuadletHost(t, "")
	write(t, filepath.Join(q.state, "example", "owned"), "old.container\nweb.container\n", 0o644)
	write(t, filepath.Join(q.env["FAKE_SHOW"], "old.service.state"), "loaded\n", 0o644)
	write(t, filepath.Join(q.env["FAKE_SHOW"], "old.service.active"), "active\n", 0o644)
	out, c := q.run("apply", map[string]string{"PULLGATE_TREE": q.tree(map[string]string{"web.container": ctr(d1, "")})})
	if c != 0 {
		t.Fatalf("apply: %d\n%s", c, out)
	}
	if strings.Contains(q.dockerLog(), "systemctl stop") {
		t.Fatalf("a unit of the host was stopped:\n%s", q.dockerLog())
	}
	if got := string(must(os.ReadFile(filepath.Join(q.state, "example", "owned")))); got != "web.container\n" {
		t.Fatalf("owned: %q", got)
	}
}

// unit_dir with slashes too many is the same folder: the unit of a removed
// file is still ours, and it is stopped.
func TestQuadletStopsWithSlashesInUnitDir(t *testing.T) {
	t.Parallel()
	q := newQuadletHost(t, "")
	b := string(must(os.ReadFile(q.settings)))
	write(t, q.settings, strings.Replace(b, `unit_dir = "`+q.unitDir+`"`, `unit_dir = "`+filepath.Dir(q.unitDir)+"//"+filepath.Base(q.unitDir)+`/"`, 1), 0o644)
	write(t, filepath.Join(q.state, "example", "owned"), "old.container\nweb.container\n", 0o644)
	write(t, filepath.Join(q.env["FAKE_SHOW"], "old.service.state"), "loaded\n", 0o644)
	write(t, filepath.Join(q.env["FAKE_SHOW"], "old.service.src"), filepath.Join(q.dest, "old.container")+"\n", 0o644)
	out, c := q.run("apply", map[string]string{"PULLGATE_TREE": q.tree(map[string]string{"web.container": ctr(d1, "")})})
	if c != 0 || !strings.Contains(q.dockerLog(), "systemctl stop -- old.service") {
		t.Fatalf("apply: %d\n%s\n%s", c, out, q.dockerLog())
	}
}
