//go:build linux

package recipes_test

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Tests of the compose recipe with several files, extends and hooks.
// docker compose follows extends inside each file first, then joins the
// files, and joins lists; so no part may hide another.

const twoFiles = "files = [\"compose.yaml\", \"compose.prod.yaml\"]\n"

// summaryOf runs check (it must pass) and summary for the change from old
// to files.
func (h *host) summaryOf(old, files map[string]string, changed ...string) string {
	h.t.Helper()
	env := map[string]string{"PULLGATE_TREE": h.tree(files), "PULLGATE_OLD_TREE": h.tree(old)}
	env["PULLGATE_CHANGED_FILES"] = h.changed(changed...)
	if out, code := h.run("check", env); code != 0 {
		h.t.Fatalf("check: code %d:\n%s", code, out)
	}
	out, code := h.run("summary", env)
	if code != 0 {
		h.t.Fatalf("summary: code %d:\n%s", code, out)
	}
	return out
}

func wantLines(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("no %q in:\n%s", w, out)
		}
	}
}

// riskyKeys are the lines of a service that give a warning, with a
// harmless value of the same key that the other part has.
var riskyKeys = []struct{ name, add, other, want string }{
	{"volumes", "    volumes: [\"/:/host\"]\n", "    volumes: [\"data:/data\"]\n", "a bind mount of /\n"},
	{"volumes, the same target", "    volumes: [\"/:/data\"]\n", "    volumes: [\"data:/data\"]\n", "a bind mount of /\n"},
	{"volumes, long form", "    volumes: [{type: bind, source: /etc, target: /e}]\n", "    volumes: [\"data:/data\"]\n", "a bind mount of /etc\n"},
	{"cap_add", "    cap_add: [SYS_ADMIN]\n", "    cap_add: []\n", "cap_add\n"},
	{"devices", "    devices: [\"/dev/sda\"]\n", "    devices: []\n", "devices\n"},
	{"security_opt", "    security_opt: [\"seccomp:unconfined\"]\n", "    security_opt: [\"no-new-privileges:true\"]\n", "security_opt: unconfined\n"},
	{"security_opt label", "    security_opt: [\"label:disable\"]\n", "    security_opt: [\"no-new-privileges:true\"]\n", "security_opt: label disabled\n"},
	{"security_opt profile", "    security_opt: [\"seccomp:./open.json\"]\n", "    security_opt: [\"no-new-privileges:true\"]\n", "security_opt: another seccomp profile\n"},
	{"security_opt type", "    security_opt: [\"label=type:spc_t\"]\n", "    security_opt: [\"no-new-privileges:true\"]\n", "security_opt: another label\n"},
	{"security_opt apparmor", "    security_opt: [\"apparmor=open\"]\n", "    security_opt: [\"apparmor=docker-default\", \"seccomp=builtin\"]\n", "security_opt: another setting\n"},
	{"security_opt privileges", "    security_opt: [\"no-new-privileges=false\"]\n", "    security_opt: [\"no-new-privileges:true\"]\n", "security_opt: another setting\n"},
	{"pid of a path", "    pid: \"ns:/proc/1/ns/pid\"\n", "    pid: \"\"\n", "pid: host\n"},
	{"device_cgroup_rules", "    device_cgroup_rules: [\"b 8:* rmw\"]\n", "    device_cgroup_rules: []\n", "device_cgroup_rules\n"},
	{"volumes_from", "    volumes_from: [\"container:x\"]\n", "    volumes_from: []\n", "volumes_from\n"},
	{"privileged", "    privileged: true\n", "    privileged: false\n", "privileged: true\n"},
	{"pid", "    pid: host\n", "    pid: \"\"\n", "pid: host\n"},
	{"runtime", "    runtime: nvidia\n", "    init: true\n", "runtime\n"},
	{"gpus", "    gpus: all\n", "    gpus: []\n", "gpus\n"},
	{"devices in deploy", "    deploy: {resources: {reservations: {devices: [{driver: cdi, capabilities: [gpu], device_ids: [\"example.com/disk=all\"]}]}}}\n", "    deploy: {resources: {limits: {cpus: \"1\"}}}\n", "devices in deploy\n"},
	{"annotations", "    annotations: {org.systemd.property.TimeoutStopUSec: \"uint64 1\"}\n", "    annotations: {org.opencontainers.image.title: web}\n", "annotations (the container runtime acts on them)\n"},
	{"annotations, a list with a variable", "    annotations: [\"${X}TimeoutStopUSec=uint64 1\"]\n", "    annotations: [\"org.opencontainers.image.title=web\"]\n", "annotations (the container runtime acts on them)\n"},
	{"post_start", "    post_start: [{command: [a], user: root, privileged: true}]\n", "    post_start: [{command: [b]}]\n", "privileged: true in post_start\n"},
	{"pre_stop", "    pre_stop: [{command: [a], privileged: \"true\"}]\n", "    pre_stop: [{command: [b], privileged: false}]\n", "privileged: true in pre_stop\n"},
}

const dataVolume = "volumes:\n  data: {}\n"

func TestComposeWarnsForEveryFile(t *testing.T) {
	t.Parallel()
	h := newHost(t, twoFiles)
	for _, c := range riskyKeys {
		for _, place := range []string{"the first file", "the last file"} {
			t.Run(c.name+" in "+place, func(t *testing.T) {
				h.t = t
				risky, other := "compose.yaml", "compose.prod.yaml"
				if place == "the last file" {
					risky, other = other, risky
				}
				files := func(add string) map[string]string {
					return map[string]string{
						risky: compose(web(d1) + add),
						other: compose("  web:\n"+c.other) + dataVolume,
					}
				}
				out := h.summaryOf(files(""), files(c.add), risky)
				wantLines(t, out, "WARN: service web: "+c.want, "~ web: changed ")
				if strings.Contains(out, "no change to the services") {
					t.Errorf("the change is hidden:\n%s", out)
				}
			})
		}
	}
}

func TestComposeWarnsForEveryBase(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	for _, c := range riskyKeys {
		t.Run(c.name, func(t *testing.T) {
			h.t = t
			files := func(add string) map[string]string {
				return map[string]string{"compose.yaml": compose("  deep:\n    image: example/app@sha256:"+d1+"\n"+add+
					"  base:\n    extends: {service: deep}\n"+
					"  web:\n    extends: base\n"+c.other) + dataVolume}
			}
			out := h.summaryOf(files(""), files(c.add), "compose.yaml")
			wantLines(t, out, "WARN: service web: "+c.want, "~ web: changed ", "WARN: service deep: "+c.want)
		})
	}
}

// TestComposeTopLevelOfEveryFile: a volume that binds a host path, and the
// host network, also when a later file has the same name.
func TestComposeTopLevelOfEveryFile(t *testing.T) {
	t.Parallel()
	h := newHost(t, twoFiles)
	services := compose(web(d1) + "    volumes: [\"data:/data\"]\n")
	prod := compose("  web:\n    restart: always\n") + "volumes:\n  data:\n    driver_opts: {type: none}\nnetworks:\n  host: {}\n  n: {}\n"
	old := map[string]string{"compose.yaml": services + "volumes:\n  data: {}\n", "compose.prod.yaml": prod}
	files := map[string]string{"compose.prod.yaml": prod, "compose.yaml": services +
		"volumes:\n  data:\n    driver_opts: {device: /etc, o: bind}\nnetworks:\n  host: {external: true}\n  n: {external: {name: host}}\n"}
	out := h.summaryOf(old, files, "compose.yaml")
	wantLines(t, out, "WARN: volume data: it binds the host path /etc\n", "WARN: network host: the host network\n", "WARN: network n: the host network\n",
		"~ changed top-level networks, volumes (values not shown)")
	// The service that uses it warns too, when it changes itself.
	files["compose.yaml"] = strings.Replace(files["compose.yaml"], "data:/data", "data:/other", 1)
	wantLines(t, h.summaryOf(old, files, "compose.yaml"), "WARN: service web: the volume data binds the host path /etc\n")
}

// TestComposeChangeInAnEarlierFile: any key that a later file sets too.
func TestComposeChangeInAnEarlierFile(t *testing.T) {
	t.Parallel()
	h := newHost(t, twoFiles)
	prod := compose("  web:\n    image: example/app:2@sha256:" + d2 + "\n    ports: [\"80:80\"]\n    environment: {A: \"1\"}\n")
	files := func(digest, more string) map[string]string {
		return map[string]string{"compose.yaml": compose(web(digest) + more), "compose.prod.yaml": prod}
	}
	out := h.summaryOf(files(d1, ""), files(d1, "    ports: [\"22:22\"]\n    environment: {B: secret-b}\n"), "compose.yaml")
	wantLines(t, out, "~ web: changed environment, ports (values not shown)")
	if strings.Contains(out, "secret-b") {
		t.Errorf("a value is shown:\n%s", out)
	}
	// An image that a later file replaces does not run; it is a changed key.
	wantLines(t, h.summaryOf(files(d1, ""), files(d3, ""), "compose.yaml"), "~ web: changed image (values not shown)")
	if out := h.summaryOf(files(d1, ""), files(d1, ""), "compose.yaml"); !strings.Contains(out, "no change to the services") || strings.Contains(out, "WARN") {
		t.Errorf("the same files:\n%s", out)
	}
}

func TestComposeEveryImageIsPinned(t *testing.T) {
	t.Parallel()
	h := newHost(t, twoFiles)
	ok := "example/app@sha256:" + d1
	for name, files := range map[string]map[string]string{
		"extends before the join": {
			"compose.yaml":      compose("  base:\n    image: example/evil:latest\n  web:\n    extends: {service: base}\n"),
			"compose.prod.yaml": compose("  base:\n    image: " + ok + "\n")},
		"replaced by a later file": {
			"compose.yaml":      compose("  web:\n    image: example/evil:latest\n"),
			"compose.prod.yaml": compose("  web:\n    image: " + ok + "\n")},
		"in the last file": {
			"compose.yaml":      compose("  web:\n    image: " + ok + "\n"),
			"compose.prod.yaml": compose("  web:\n    image: example/evil:latest\n")},
		"replaced by the service that extends": {
			"compose.yaml":      compose("  base:\n    image: example/evil:latest\n  web:\n    extends: base\n    image: " + ok + "\n"),
			"compose.prod.yaml": compose("  base:\n    image: " + ok + "\n")},
	} {
		t.Run(name, func(t *testing.T) {
			h.t = t
			tr := h.tree(files)
			for _, script := range []string{"check", "apply"} {
				out, code := h.run(script, map[string]string{"PULLGATE_TREE": tr, "PULLGATE_SHA": sha1})
				if code != 1 || !strings.Contains(out, "'example/evil:latest' is not pinned by digest") {
					t.Fatalf("%s: code %d:\n%s", script, code, out)
				}
			}
			if log := h.dockerLog(); log != "" {
				t.Fatalf("docker ran:\n%s", log)
			}
		})
	}
	t.Run("extends of a service of another file", func(t *testing.T) {
		h.t = t
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(map[string]string{
			"compose.yaml":      compose("  web:\n    extends: base\n    image: " + ok + "\n"),
			"compose.prod.yaml": compose("  base:\n    image: " + ok + "\n")})})
		if code != 1 || !strings.Contains(out, "which is not a service of the same file") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("a loop in one file", func(t *testing.T) {
		h.t = t
		h := newHost(t, "")
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(map[string]string{
			"compose.yaml": compose("  a:\n    extends: b\n    image: " + ok + "\n  b:\n    extends: a\n    image: " + ok + "\n")})})
		if code != 1 || !strings.Contains(out, "extends makes a loop") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
}

// TestComposeImageThatRuns: extends over two files, with every image
// pinned. The question, the cosign check and the report name the image
// that docker compose runs: of web, the base of the first file.
func TestComposeImageThatRuns(t *testing.T) {
	t.Parallel()
	h := newHost(t, twoFiles+"verify = \"key\"\nverify_key = \"cosign.pub\"\n")
	write(t, filepath.Join(filepath.Dir(h.settings), "cosign.pub"), "k\n", 0o644)
	files := map[string]string{
		"compose.yaml":      compose("  base:\n    image: example/first@sha256:" + d1 + "\n  web:\n    extends: {service: base}\n"),
		"compose.prod.yaml": compose("  base:\n    image: example/last@sha256:" + d2 + "\n  web:\n    restart: always\n")}
	out := h.summaryOf(map[string]string{"compose.yaml": compose(web(d3))}, files, "compose.yaml")
	wantLines(t, out, "~ web: image example/app:1.4 "+d3[:12]+" -> example/first "+d1[:12], "+ new service base: example/last "+d2[:12])
	log := h.cosignLog()
	wantLines(t, log, "example/first@sha256:"+d1, "example/last@sha256:"+d2)
}

// TestComposeYAMLThatHides: YAML that the recipe and compose could read in
// different ways is refused.
func TestComposeYAMLThatHides(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	for name, c := range map[string][2]string{
		"a key twice in a merge": {compose(web(d1) + "    <<: {init: true, init: false}\n"), "the key 'init' is set twice"},
		"a binary mount":         {compose(web(d1) + "    volumes: [!!binary \"LzovaG9zdA==\"]\n"), "the YAML tag tag:yaml.org,2002:binary is not allowed"},
		"a reset":                {compose(web(d1) + "    volumes: !reset []\n"), "the YAML tag !reset is not allowed"},
		"a tag on a mapping":     {compose(web(d1) + "    labels: !!map {a: b}\n"), "is not allowed"},
		"two merge keys":         {"x-a: &a {privileged: true}\nx-b: &b {privileged: false}\n" + compose(web(d1)+"    <<: *a\n    <<: *b\n"), "'<<' is set twice"},
		"a hidden line end":      {compose("  web: {image: example/app@sha256:" + d1 + ", command: x\u2028# , privileged: true, x-y: z\n    }\n"), "line 2 holds a line end"},
		"a next line character":  {compose(web(d1) + "    command: x\u0085\n"), "holds a line end"},
		"not UTF-8":              {compose(web(d1) + "    command: \"\xff\"\n"), "is not UTF-8"},
	} {
		t.Run(name, func(t *testing.T) {
			h.t = t
			out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(map[string]string{"compose.yaml": c[0]})})
			if code != 1 || !strings.Contains(out, c[1]) || h.dockerLog() != "" {
				t.Fatalf("code %d, want 1 and %q:\n%s", code, c[1], out)
			}
		})
	}
}

// TestComposeNormalFilesPass: common shapes of two files still pass, with
// no warning for what is not risky.
func TestComposeNormalFilesPass(t *testing.T) {
	t.Parallel()
	h := newHost(t, twoFiles)
	files := func(d string) map[string]string {
		return map[string]string{
			"compose.yaml": "# Größe: ✓\nname: example\nx-common: &common\n  restart: unless-stopped\n  logging: {driver: local}\n" + compose(
				"  web:\n    <<: *common\n    image: example/app:1.4@sha256:"+d+"\n    env_file: [app.env]\n    ports: [\"${PORT:-80}:80\"]\n"+
					"    labels: {released: 2026-12-01, build: !!str 5}\n    security_opt: [\"no-new-privileges:true\"]\n    post_start: [{command: [\"/bin/true\"]}]\n"+
					"  worker:\n    extends: {service: web}\n    command: [work]\n    volumes:\n      - ./config:/config:ro\n      - {type: volume, source: data, target: /data}\n      - {type: tmpfs, target: /t}\n"+
					"  db:\n    <<: [*common]\n    image: example/db@sha256:"+d2+"\n    volumes: [\"data:/data\"]\n") + "volumes:\n  data:\nnetworks:\n  default: {name: example}\n",
			"compose.prod.yaml": compose("  web:\n    environment: {MODE: prod}\n    deploy: {replicas: 2}\n") + "volumes:\n  data: {external: true, name: example-data}\n",
			"app.env":           "A=1\n", "config/a": "x",
		}
	}
	out := h.summaryOf(files(d1), files(d3), "compose.yaml")
	wantLines(t, out, "compose: 3 services", "~ web: image example/app:1.4 "+d1[:12]+" -> "+d3[:12], "~ worker: image example/app:1.4 "+d1[:12]+" -> "+d3[:12])
	if strings.Contains(out, "WARN") || strings.Contains(out, "db") {
		t.Errorf("a normal change:\n%s", out)
	}
}

// TestComposeNumbersAreText: YAML readers do not agree on some plain
// values, so the summary compares the text.
func TestComposeNumbersAreText(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	for _, c := range [][3]string{
		{"    ports: [80]\n", "    ports: [1:20]\n", "~ web: changed ports"},
		{"    environment: {A: on}\n", "    environment: {A: yes}\n", "~ web: changed environment"},
		{"    environment: {A: 0x10}\n", "    environment: {A: \"0x10\"}\n", "~ web: changed environment"},
		{"    environment: {A: 010}\n", "    environment: {A: 8}\n", "~ web: changed environment"},
		{"    environment: {A: true}\n", "    environment: {A: \"True\"}\n", "~ web: changed environment"},
		{"    environment: {A: 2026-12-01}\n", "    environment: {A: \"2026-12-01\"}\n", "~ web: changed environment"},
		{"    privileged: no\n", "    privileged: yes\n", "WARN: service web: privileged: true\n"},
	} {
		wantLines(t, h.summaryOf(map[string]string{"compose.yaml": compose(web(d1) + c[0])}, map[string]string{"compose.yaml": compose(web(d1) + c[1])}, "compose.yaml"), c[2])
	}
}

// TestComposeTextIsNoNumber: quotes around plain text change nothing.
func TestComposeTextIsNoNumber(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	files := func(v string) map[string]string {
		return map[string]string{"compose.yaml": compose(web(d1) + "    environment: {L: " + v + "}\n")}
	}
	if out := h.summaryOf(files("info"), files("\"info\""), "compose.yaml"); !strings.Contains(out, "no change to the services") {
		t.Error(out)
	}
}

// TestComposeMergeBomb: merges of merges are refused before they grow.
func TestComposeMergeBomb(t *testing.T) {
	t.Parallel()
	h := newHost(t, "model_check = false\n")
	s := "x-0: &a0 {k: 1}\n"
	for i := 1; i < 12; i++ {
		s += fmt.Sprintf("x-%d: &a%d {<<: [%s]}\n", i, i, strings.TrimSuffix(strings.Repeat(fmt.Sprintf("*a%d, ", i-1), 9), ", "))
	}
	nested := "x-b:\n  - &b0 [1]\n"
	for i := 1; i < 600; i++ {
		nested += fmt.Sprintf("  - &b%d [*b%d]\n", i, i-1)
	}
	for name, c := range map[string][2]string{
		"merges":           {s + compose(web(d1)), "the merges (<<) make more than"},
		"a merge loop":     {"x-a: &a {<<: *a}\n" + compose(web(d1)), "the merges (<<) make more than"},
		"a merge of lists": {"x-0: &a0 [{k: 1}]\nx-1: &a1 [*a0, *a0]\nx-2: {<<: *a1}\n" + compose(web(d1)), "takes only mappings"},
		"nested by alias":  {nested + compose(web(d1)+"    x-d: *b599\n"), "nested too deep"},
		"nested too far":   {"x-a: " + strings.Repeat("[", 3000) + strings.Repeat("]", 3000) + "\n" + compose(web(d1)), "nested too deep"},
	} {
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(map[string]string{"compose.yaml": c[0]})})
		if code != 1 || !strings.Contains(out, c[1]) {
			t.Errorf("%s: code %d, no %q:\n%s", name, code, c[1], out)
		}
	}
}

// TestComposeKeysThatLookLikeBooleans: a mapping with such keys next to
// others is a normal file.
func TestComposeKeysThatLookLikeBooleans(t *testing.T) {
	t.Parallel()
	h := newHost(t, twoFiles)
	files := func(v string) map[string]string {
		return map[string]string{
			"compose.yaml":      compose(web(d1) + "    environment: {ON: x, MODE: y, true: z}\n"),
			"compose.prod.yaml": compose("  web:\n    environment: {COUNT: \"" + v + "\"}\n"),
		}
	}
	wantLines(t, h.summaryOf(files("1"), files("2"), "compose.prod.yaml"), "~ web: changed environment")
}

// TestComposeAppliedFilesThatCannotBeRead: the rules got stricter, so the
// applied files may break them. The question says so, and shows every
// warning; the commit that repairs it can be asked.
func TestComposeAppliedFilesThatCannotBeRead(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	worker := "  worker:\n    image: example/w@sha256:" + d2 + "\n"
	now := map[string]string{"compose.yaml": compose(web(d1) + "    cap_add: [SYS_ADMIN]\n")}
	for name, old := range map[string]string{
		"a tag":   compose(web(d1) + "    cap_add: [SYS_ADMIN]\n    read_only: !!bool true\n" + worker),
		"a loop":  compose(web(d1) + "    extends: worker\n" + worker + "    extends: web\n"),
		"no YAML": "a: [\n",
	} {
		t.Run(name, func(t *testing.T) {
			h.t = t
			out := h.summaryOf(map[string]string{"compose.yaml": old}, now, "compose.yaml")
			wantLines(t, out, "WARN: service web: cap_add\n", "+ new service web: example/app:1.4 "+d1[:12], "the applied files: ")
			if !strings.HasPrefix(out, "WARN: the applied compose files cannot be compared") {
				t.Error(out)
			}
		})
	}
	// A file that is new in the settings is no such case.
	h = newHost(t, twoFiles)
	both := map[string]string{"compose.yaml": compose(web(d1)), "compose.prod.yaml": compose("  web:\n    init: true\n")}
	if out := h.summaryOf(map[string]string{"compose.yaml": compose(web(d1))}, both, "compose.prod.yaml"); strings.Contains(out, "WARN") || !strings.Contains(out, "~ web: changed init") {
		t.Error(out)
	}
}

func TestComposeHostNetworkOfAService(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	project := func(nets, add string) map[string]string {
		return map[string]string{"compose.yaml": compose(web(d1)+add) + "networks:\n  " + nets + "\n"}
	}
	const local = "localnet: {name: host, external: true}"
	for _, add := range []string{"    networks: [localnet]\n", "    networks: {localnet: {priority: 1}}\n"} {
		wantLines(t, h.summaryOf(project(local, ""), project(local, add), "compose.yaml"), "WARN: service web: the network localnet is the host network\n")
	}
	// A service that names no network is in the network "default".
	const def = "default: {name: host, external: true}"
	wantLines(t, h.summaryOf(project(def, "    network_mode: none\n"), project(def, ""), "compose.yaml"), "WARN: service web: the network default is the host network\n")
	if out := h.summaryOf(project(local, ""), project(local, "    init: true\n"), "compose.yaml"); strings.Contains(out, "WARN") {
		t.Error(out)
	}
	for _, k := range []string{"network_mode", "pid", "ipc"} {
		wantLines(t, h.summaryOf(project(local, ""), project(local, "    "+k+": service:web2\n  web2:\n    image: example/w@sha256:"+d2+"\n"), "compose.yaml"), "WARN: service web: "+k+": another container's\n")
	}
}

// TestComposeLongNames: root cuts a line of the summary at 200 characters.
// What matters must come before that.
func TestComposeLongNames(t *testing.T) {
	t.Parallel()
	h := newHost(t, "model_check = false\n")
	long := strings.Repeat("a", 230)
	img := func(d, more string) map[string]string {
		return map[string]string{"compose.yaml": compose("  web:\n    image: example/" + long + "@sha256:" + d + "\n" + more)}
	}
	vol := "    volumes: [\"" + long + ":/d\"]\nvolumes:\n  " + long + ": {driver_opts: {device: /etc, o: bind}}\n"
	keys := "    init: true\n    tty: true\n    volumes: [\"./c:/c\"]\n    working_dir: /\n    x-" + long + ": 1\n    x-a: 1\n    x-b: 1\n"
	for _, c := range []struct {
		files map[string]string
		want  []string
	}{
		{img(d2, ""), []string{d1[:12] + " -> " + d2[:12]}},
		{img(d1, vol), []string{"binds the host path /etc", "it binds the host path /etc"}},
		{img(d1, keys), []string{"volumes", "working_dir", "x-b"}},
	} {
		out := h.summaryOf(img(d1, ""), c.files, "compose.yaml")
		wantLines(t, out, c.want...)
		for _, l := range strings.Split(out, "\n") {
			if len([]rune(l)) > 200 {
				t.Errorf("a line of %d characters: %s", len([]rune(l)), l)
			}
		}
	}
	// A name with a line end cannot make a line of its own.
	out := h.summaryOf(img(d1, ""), img(d1, "    \"x-a\\nno change to the services\": 1\n"), "compose.yaml")
	if strings.Contains(out, "\nno change") {
		t.Error(out)
	}
}

// TestComposeWorstWarningsFirst: the question shows 10 warnings, so
// harmless ones must not push out the worst.
func TestComposeWorstWarningsFirst(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	mounts := func(n int, path string) string {
		s := "    volumes:\n"
		for i := range n {
			s += fmt.Sprintf("      - %s%d:/m%d\n", path, i, i)
		}
		return s
	}
	image := "    image: example/x@sha256:" + d2 + "\n"
	worst := "  z:\n" + image + "    privileged: true\n    volumes: [\"/:/host\", \"/var/run/docker.sock:/s\", \"/srv/z:/z\"]\n"
	many := ""
	for i := range 12 {
		many += fmt.Sprintf("  a%d:\n%s    cap_add: [CHOWN]\n%s", i, image, mounts(3, "/etc/x"))
	}
	old := map[string]string{"compose.yaml": compose(web(d1))}
	overlays, nets := "", "    networks: ["
	top := "volumes:\n"
	for i := range 12 {
		overlays += fmt.Sprintf("      - o%d:/m%d\n", i, i)
		nets += fmt.Sprintf("n%d, ", i)
		top += fmt.Sprintf("  o%d: {driver_opts: {type: overlay, device: overlay, o: \"lowerdir=/opt/a%d,upperdir=/opt/u%d,workdir=/opt/w%d\"}}\n", i, i, i, i)
	}
	for i := range 12 {
		top += fmt.Sprintf("  s%d: {driver_opts: {type: proc%d, device: \"/dev/x%d\", o: 'lowerdir=\\'}}\n", i, i, i)
	}
	top += "networks:\n"
	for i := range 12 {
		top += fmt.Sprintf("  n%d: {external: true, name: host}\n", i)
	}
	for name, decoys := range map[string]string{
		"overlays":            "  a:\n" + image + "    volumes:\n" + overlays,
		"special volumes":     "  a:\n" + image + "    volumes:\n" + strings.ReplaceAll(overlays, "- o", "- s"),
		"host networks":       "  a:\n" + image + strings.TrimSuffix(nets, ", ") + "]\n",
		"few":                 "  a:\n" + image + mounts(3, "/srv/a"),
		"mounts of a service": "  a:\n" + image + mounts(30, "/usr/share/a"),
		"many services":       many,
		"the same folder":     "  z0:\n" + image + "    volumes: [\"/var/lib/docker:/a\", \"/var/lib/docker:/b\", \"/var/lib/docker:/c\", \"/var/lib/docker:/d\"]\n" + many,
		"other sockets":       "  a:\n" + image + mounts(30, "/srv/docker.sock/podman"),
	} {
		t.Run(name, func(t *testing.T) {
			h.t = t
			out := h.summaryOf(old, map[string]string{"compose.yaml": compose(web(d1)+decoys+worst) + top}, "compose.yaml")
			lines := strings.Split(out, "\n")
			shown := strings.Join(lines[:min(10, len(lines))], "\n")
			for _, re := range []string{`WARN: .*privileged: true.*`, `WARN: .*a bind mount of /(:.*z)?$`, `WARN: .*/var/run/docker\.sock(:.*z)?$`} {
				if !regexp.MustCompile("(?m)^" + re).MatchString(shown) {
					t.Errorf("no %s in the first 10 lines of:\n%s", re, out)
				}
			}
			if strings.Count(out, "WARN: ") < 4 {
				t.Error(out)
			}
		})
	}
}

// TestComposeTopLevelOfAnUnchangedService: a volume or a network of a
// service that did not change becomes the host's, next to many warnings.
func TestComposeTopLevelOfAnUnchangedService(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	project := func(more, top string) map[string]string {
		return map[string]string{"compose.yaml": compose(web(d1)+"    volumes: [\"data:/data\"]\n"+more) + top}
	}
	more := ""
	for i := range 12 {
		more += fmt.Sprintf("  a%d:\n    image: example/x@sha256:%s\n    network_mode: none\n    volumes: [\"/srv/x%d/y:/y\"]\n", i, d2, i)
	}
	for top, want := range map[string]string{
		"volumes:\n  data: {name: d2, driver_opts: {type: none, o: bind, device: /}}\n":                   "WARN: it binds the host path /: volume data",
		"volumes:\n  data: {name: d2, driver_opts: {type: none, o: bind, device: /var/lib/pullgate/x}}\n": "WARN: top-level volumes: mounts of the host: /var/lib/pullgate/x",
		"volumes:\n  data: {}\nnetworks:\n  default: {name: host, external: true}\n":                      "WARN: the host network: network default",
	} {
		out := h.summaryOf(project("", "volumes:\n  data: {}\n"), project(more, top), "compose.yaml")
		if !strings.HasPrefix(out, want+"\n") {
			t.Errorf("the first line is not %q:\n%s", want, out)
		}
	}
}

// TestComposeOverlayVolume: the folders of an overlay are in its options,
// also when two files give a part each. No other option is shown.
func TestComposeOverlayVolume(t *testing.T) {
	t.Parallel()
	h := newHost(t, twoFiles)
	for _, c := range [][3]string{
		{"type: overlay, o: \"lowerdir=/etc,upperdir=/srv/u\"", "device: overlay", "WARN: service web: the volume data binds the host path /etc\n"},
		{"type: overlay, device: overlay", "o: \"ro,lowerdir=/srv:/etc\"", "WARN: service web: the volume data binds the host path /etc\n"},
		{"type: cifs, device: //192.0.2.1/s", "o: \"username=u,password=s3cret,prefixpath=dir=x\"", "WARN: service web: the volume data binds the host path //192.0.2.1/s\n"},
	} {
		files := func(add string) map[string]string {
			return map[string]string{
				"compose.yaml":      compose(web(d1)+add) + "volumes:\n  data: {driver_opts: {" + c[0] + "}}\n",
				"compose.prod.yaml": compose("  web:\n    init: true\n") + "volumes:\n  data: {driver_opts: {" + c[1] + "}}\n",
			}
		}
		out := h.summaryOf(files(""), files("    volumes: [\"data:/d\"]\n"), "compose.yaml")
		wantLines(t, out, c[2])
		if strings.Contains(out, "s3cret") {
			t.Error("the summary shows an option")
		}
	}
	h = newHost(t, "")
	files := func(add string) map[string]string {
		return map[string]string{"compose.yaml": compose(web(d1)+add) + "volumes:\n  data: {driver_opts: {type: overlay, device: overlay, o: \"lowerdir=/root:/etc\"}}\n"}
	}
	wantLines(t, h.summaryOf(files(""), files("    volumes: [\"data:/d\"]\n"), "compose.yaml"), "WARN: service web: the volume data binds the host path /root\n", "WARN: service web: the volume data binds the host path /etc\n")
}

func TestComposeWindowsPaths(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	for _, v := range []string{`"c:/../../..:/host"`, `"c:data:/host"`, `"c:/data:ro"`, `"C:\\x:/host"`, `"\\\\srv\\x:/host"`, `{type: volume, source: "c:/etc", target: /e}`, `{type: bind, source: "c:x", target: /e}`, `"a\\b:/host"`} {
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(map[string]string{"compose.yaml": compose(web(d1) + "    volumes: [" + v + "]\n")})})
		if code != 1 || !strings.Contains(out, "is a Windows path for compose") {
			t.Errorf("%s: code %d:\n%s", v, code, out)
		}
	}
	// A \ on the side of the container, or in a Linux path, is fine.
	out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(map[string]string{"compose.yaml": compose(web(d1)+"    volumes: ['data:/mnt/a\\b', '/srv/a\\b:/x']\n") + dataVolume})})
	if code != 0 {
		t.Errorf("code %d:\n%s", code, out)
	}
}

// TestComposeNamesWithALineEnd: "$" in a Python pattern also matches
// before a last line end.
func TestComposeNamesWithALineEnd(t *testing.T) {
	t.Parallel()
	h := newHost(t, "model_check = false\n")
	for _, f := range []string{
		compose("  \"w\\n\":\n    image: example/w@sha256:" + d2 + "\n"),
		compose("  w:\n    image: \"example/w@sha256:" + d2 + "\\n\"\n"),
	} {
		if out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(map[string]string{"compose.yaml": f})}); code != 1 {
			t.Errorf("code %d:\n%s", code, out)
		}
	}
}

// TestComposeExternalNetworkWithAName: the name counts, not the key.
func TestComposeExternalNetworkWithAName(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	files := map[string]string{"compose.yaml": compose(web(d1)+"    networks: [host]\n") + "networks:\n  host: {external: true, name: example-bridge}\n"}
	if out := h.summaryOf(map[string]string{"compose.yaml": compose(web(d1))}, files, "compose.yaml"); strings.Contains(out, "WARN") {
		t.Error(out)
	}
}

// TestComposeLongPathsThatLookTheSame: a path that is cut is still counted.
func TestComposeLongPathsThatLookTheSame(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	add := "    volumes:\n"
	for i := range 12 {
		add += fmt.Sprintf("      - /srv/%s%02d%s:/m%d\n", strings.Repeat("a", 40), i, strings.Repeat("b", 40), i)
	}
	wantLines(t, h.summaryOf(map[string]string{"compose.yaml": compose(web(d1))}, map[string]string{"compose.yaml": compose(web(d1) + add)}, "compose.yaml"), "WARN: service web: mounts of the host: /srv/", " more\n")
}

// hiddenVolumes are driver_opts of a volume in which one value could hide
// what another brings in: the options, and the warnings after "WARN: service
// web: ". Checked with Docker 29.8.0: with bind, or a disk, it mounts device
// and ignores lowerdir; for tmpfs, proc and the like device is a label.
var hiddenVolumes = []struct {
	name, a, b string
	want       []string
}{
	{"lowerdir next to a bind", "type: none, device: /", "o: \"bind,lowerdir=/srv\"", []string{"the volume data binds the host path /\n", "the volume data binds the host path /srv\n"}},
	{"lowerdir next to a disk", "type: ext4, device: /dev/sda1", "o: \"lowerdir=/srv\"", []string{"the volume data binds the host path /dev/sda1\n"}},
	{"an overlay with a path as device", "type: overlay, device: /etc", "o: \"lowerdir=/srv\"", []string{"the volume data binds the host path /etc\n", "the volume data binds the host path /srv\n"}},
	{"a bind with the type overlay", "type: overlay, device: /etc", "o: \"lowerdir=/srv, rbind\"", []string{"the volume data binds the host path /etc\n"}},
	{"device in the options", "type: btrfs, device: /dev/sdb", "o: \"device=/dev/sda1\"", []string{"the volume data binds the host path /dev/sdb\n", "the volume data binds the host path /dev/sda1\n"}},
	{"a data folder of an overlay", "type: overlay, device: overlay", "o: \"lowerdir+=/srv,datadir+=/etc\"", []string{"the volume data binds the host path /etc\n"}},
	{"a comma in an overlay path", "type: overlay, device: overlay", "o: 'lowerdir=/srv\\,x:/etc'", []string{"a volume has overlay folders with \"\\\" (driver_opts.o)\n"}},
	{"a special file system", "type: proc, device: tmpfs", "o: ro", []string{"a volume mounts a special file system of the host (driver_opts.type)\n"}},
	{"a path with ..", "type: none, device: /var/run/../etc", "o: bind", []string{"the volume data binds the host path /var/run/../etc (with \"..\")\n"}},
	{"a path with /./", "type: none, device: /./././etc//", "o: bind", []string{"the volume data binds the host path /etc\n"}},
}

// TestComposeVolumeOptionsHideNothing: each case in one file, joined from
// two files in both orders, through extends, and on the old side.
func TestComposeVolumeOptionsHideNothing(t *testing.T) {
	t.Parallel()
	const use = "    volumes: [\"data:/d\"]\n"
	vol := func(opts string) string { return "volumes:\n  data: {driver_opts: {" + opts + "}}\n" }
	for _, c := range hiddenVolumes {
		all := c.a + ", " + c.b
		harmless := compose("  web:\n    init: true\n")
		for name, f := range map[string]func(add string) map[string]string{
			"one file": func(add string) map[string]string {
				return map[string]string{"compose.yaml": compose(web(d1)+add) + vol(all), "compose.prod.yaml": harmless}
			},
			"two files": func(add string) map[string]string {
				return map[string]string{"compose.yaml": compose(web(d1)+add) + vol(c.a), "compose.prod.yaml": harmless + vol(c.b)}
			},
			"two files, the other order": func(add string) map[string]string {
				return map[string]string{"compose.yaml": compose(web(d1)+add) + vol(c.b), "compose.prod.yaml": harmless + vol(c.a)}
			},
			"extends": func(add string) map[string]string {
				return map[string]string{"compose.yaml": compose("  base:\n    image: example/app@sha256:"+d1+"\n"+add+"  web:\n    extends: base\n") + vol(all), "compose.prod.yaml": harmless}
			},
		} {
			t.Run(c.name+", "+name, func(t *testing.T) {
				h := newHost(t, twoFiles+"model_check = false\n")
				out := h.summaryOf(f(""), f(use), "compose.yaml")
				for _, w := range c.want {
					wantLines(t, out, "WARN: service web: "+w)
				}
				// The volume was there, and only the service changes.
				out = h.summaryOf(f(use), f(use+"    tty: true\n"), "compose.yaml")
				for _, w := range c.want {
					wantLines(t, out, "WARN: service web: "+w)
				}
				// The service was there, and only the volume changes.
				old := f(use)
				for k, v := range old {
					old[k] = strings.Split(v, "volumes:\n  data: {driver")[0]
				}
				old["compose.yaml"] += dataVolume
				out = h.summaryOf(old, f(use), "compose.yaml")
				for _, w := range c.want {
					w = strings.TrimPrefix(strings.TrimPrefix(w, "the volume data "), "a volume ")
					wantLines(t, out, "WARN: volume data: it "+w)
				}
				wantLines(t, out, "~ changed top-level volumes (values not shown)")
			})
		}
	}
}

// TestComposeRelativeDevice: compose makes a relative device of a bind a
// path in the project, where a symlink of the commit can lead anywhere.
func TestComposeRelativeDevice(t *testing.T) {
	t.Parallel()
	h := newHost(t, twoFiles)
	for _, c := range [][2]string{
		{"driver: local, driver_opts: {type: none, o: bind, device: ./sub/data}", "driver_opts: {}"},
		{"driver: local, driver_opts: {type: none, device: .}", "driver_opts: {o: \"ro, rbind\"}"},
		{"driver_opts: {o: bind}", "driver_opts: {type: none, device: \"~/q\"}"},
		{"driver_opts: {type: overlay, device: overlay}", "driver_opts: {o: \"lowerdir=/srv,bind\"}"},
		{"driver: local, driver_opts: {type: none, o: bind, device: \"\"}", "driver_opts: {}"},
		{"driver: local, driver_opts: {type: none, o: bind}", "driver_opts: {device: \"\"}"},
		{"driver_opts: {type: none, o: bind, device: sub}", "driver_opts: {device: /srv}"},
	} {
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(map[string]string{
			"compose.yaml":      compose(web(d1)+"    volumes: [\"data:/d\"]\n") + "volumes:\n  data: {" + c[0] + "}\n",
			"compose.prod.yaml": compose("  web:\n    init: true\n") + "volumes:\n  data: {" + c[1] + "}\n"})})
		if code != 1 || !strings.Contains(out, "of a bind is not an absolute path") || h.dockerLog() != "" {
			t.Errorf("%s: code %d:\n%s", c, code, out)
		}
	}
}

// TestComposeVolumeReplacedByAnotherFile: a device in memory in one file and
// a bind of a full path in the other is a normal pair.
func TestComposeVolumeReplacedByAnotherFile(t *testing.T) {
	t.Parallel()
	h := newHost(t, twoFiles)
	memory, bind := "{driver_opts: {type: tmpfs, device: tmpfs, o: size=64m}}", "{driver_opts: {type: none, device: /srv/cache, o: bind}}"
	for _, c := range [][2]string{{memory, bind}, {bind, memory}} {
		files := func(add string) map[string]string {
			return map[string]string{
				"compose.yaml":      compose(web(d1)+add) + "volumes:\n  data: " + c[0] + "\n",
				"compose.prod.yaml": compose("  web:\n    init: true\n") + "volumes:\n  data: " + c[1] + "\n"}
		}
		wantLines(t, h.summaryOf(files(""), files("    volumes: [\"data:/d\"]\n"), "compose.yaml"), "WARN: service web: the volume data binds the host path /srv/cache\n")
	}
}

// TestComposeSmallFileWithMuchWork: extends and aliases that would keep the
// summary busy until its time is over.
func TestComposeSmallFileWithMuchWork(t *testing.T) {
	t.Parallel()
	h := newHost(t, "model_check = false\n")
	device := "x-o: &o {type: tmpfs, device: \"" + strings.Repeat("a", 300000) + "\"}\n" + compose(web(d1)) + "volumes:\n"
	mounts := compose(web(d1) + "    volumes:\n" + strings.Repeat("      - /srv/a:/a\n", 2000))
	shared := compose(web(d1))
	top := "volumes:\n"
	for i := range 1000 {
		device += fmt.Sprintf("  v%d: {driver_opts: *o}\n", i)
		mounts += fmt.Sprintf("  s%d: {extends: web}\n", i)
		shared += fmt.Sprintf("  s%d: {image: example/x@sha256:%s, volumes: [\"v1:/v\"]}\n", i, d2)
		top += fmt.Sprintf("  v%d: {name: a, driver_opts: {type: none, o: bind, device: /srv/%d}}\n", i, i)
	}
	for name, c := range map[string][2]string{
		"a long device":           {device, "the file has more than"},
		"many mounts and extends": {mounts, "with those they extend"},
		"many names of a volume":  {shared + top, "with those they extend"},
	} {
		if out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(map[string]string{"compose.yaml": c[0]})}); code != 1 || !strings.Contains(out, c[1]) {
			t.Errorf("%s: code %d:\n%s", name, code, out)
		}
	}
}

// TestComposeManyNetworks: the summary works out the networks once.
func TestComposeManyNetworks(t *testing.T) {
	h := newHost(t, "model_check = false\n")
	s := "x-e: &e {external: true, name: host}\n" + compose(web(d1)+"    privileged: true\n")
	nets := "networks:\n"
	for i := range 5000 {
		s += fmt.Sprintf("  s%d: {extends: web}\n", i)
		nets += fmt.Sprintf("  n%d: *e\n", i)
	}
	start := time.Now()
	out := h.summaryOf(map[string]string{"compose.yaml": compose(web(d1))}, map[string]string{"compose.yaml": s + nets}, "compose.yaml")
	wantLines(t, strings.SplitN(out, "\n", 2)[0], "privileged: true")
	if d := time.Since(start); d > time.Minute {
		t.Errorf("it took %s", d)
	}
}

// TestComposeManyVolumeOptions: long options are refused before anything
// walks them.
func TestComposeManyVolumeOptions(t *testing.T) {
	t.Parallel()
	h := newHost(t, "model_check = false\n")
	long := func(n int) string { return "\"lowerdir=" + strings.Repeat("/a:", n) + "/a\"" }
	many := "x-o: &o {type: overlay, device: overlay, o: " + long(1300) + "}\n" + compose(web(d1)) + "volumes:\n"
	for i := range 100 {
		many += fmt.Sprintf("  v%d: {driver_opts: *o}\n", i)
	}
	for _, f := range []string{many, compose(web(d1)) + "volumes:\n  data: {driver_opts: {type: overlay, device: overlay, o: " + long(2000) + "}}\n"} {
		if out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(map[string]string{"compose.yaml": f})}); code != 1 || !strings.Contains(out, "driver_opts.o is longer than") {
			t.Errorf("code %d:\n%s", code, out)
		}
	}
}

// TestComposeLabelsDoNotHideAMount: device is only a label in memory.
func TestComposeLabelsDoNotHideAMount(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	image, services, top := "    image: example/x@sha256:"+d2+"\n", "", "volumes:\n"
	for i := range 11 {
		services += fmt.Sprintf("  a%d:\n%s    volumes: [\"t%d:/t\"]\n", i, image, i)
		top += fmt.Sprintf("  t%d: {driver_opts: {type: tmpfs, device: /dev/t%d}}\n", i, i)
	}
	// The same in one service, next to a normal folder.
	one := compose(web(d1) + "    volumes:\n")
	for i := range 11 {
		one += fmt.Sprintf("      - t%d:/t%d\n", i, i)
	}
	one += "      - /srv/site:/site\n" + top
	wantLines(t, h.summaryOf(map[string]string{"compose.yaml": compose(web(d1))}, map[string]string{"compose.yaml": one}, "compose.yaml"), "WARN: service web: mounts of the host: /srv/site\n")
	services += "  zz:\n" + image + "    volumes: [\"/proc/self/root:/x\"]\n"
	out := h.summaryOf(map[string]string{"compose.yaml": compose(web(d1))}, map[string]string{"compose.yaml": compose(web(d1)+services) + top}, "compose.yaml")
	if !strings.HasPrefix(out, "WARN: service zz: mounts of the host: /proc/self/root\n") {
		t.Error(out)
	}
}

// TestComposeVolumeOptionOnTheOldSide: a value that a warning did not show
// before is a change when it changes, also next to one that stays.
func TestComposeVolumeOptionOnTheOldSide(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	files := func(device, o string) map[string]string {
		return map[string]string{"compose.yaml": compose(web(d1)+"    volumes: [\"data:/d\"]\n") + "volumes:\n  data: {driver_opts: {type: none, device: " + device + ", o: \"" + o + "\"}}\n"}
	}
	out := h.summaryOf(files("/srv", "bind,lowerdir=/srv"), files("/", "bind,lowerdir=/srv"), "compose.yaml")
	wantLines(t, out, "WARN: volume data: it binds the host path /\n", "~ changed top-level volumes")
	out = h.summaryOf(files("/", "bind,lowerdir=/srv"), files("/srv", "bind"), "compose.yaml")
	wantLines(t, out, "WARN: volume data: it binds the host path /srv\n", "~ changed top-level volumes")
	if strings.Contains(out, "host path /\n") {
		t.Errorf("a path that is gone still warns:\n%s", out)
	}
}

// TestComposeRealOverlayShowsNoDevice: the plain word overlay is no path.
func TestComposeRealOverlayShowsNoDevice(t *testing.T) {
	t.Parallel()
	h := newHost(t, twoFiles)
	files := func(add string) map[string]string {
		return map[string]string{
			"compose.yaml":      compose(web(d1)+add) + "volumes:\n  data: {driver_opts: {device: overlay, o: \"lowerdir=/srv/a,upperdir=/srv/u,workdir=/srv/w\"}}\n",
			"compose.prod.yaml": compose("  web:\n    init: true\n") + "volumes:\n  data: {driver_opts: {type: overlay}}\n",
		}
	}
	out := h.summaryOf(files(""), files("    volumes: [\"data:/d\"]\n"), "compose.yaml")
	wantLines(t, out, "host path /srv/a\n", "host path /srv/u\n", "host path /srv/w\n")
	if strings.Contains(out, "path overlay") {
		t.Error(out)
	}
}

// TestComposeTwoNamesOfOneVolume: Docker makes the volume once, with the
// options of one of the two keys.
func TestComposeTwoNamesOfOneVolume(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	const bind = "driver_opts: {type: none, o: bind, device: /etc}"
	for name, top := range map[string]string{
		"the same name":            "  a: {name: example-shared, " + bind + "}\n  data: {name: example-shared}\n",
		"the name of the project":  "  a: {" + bind + "}\n  data: {name: example-app_a}\n",
		"the other way round":      "  a: {name: example-app_data, " + bind + "}\n  data: {}\n",
		"an external key":          "  data: {" + bind + "}\n  example_data: {external: true}\n",
		"an external one":          "  a: {name: data, " + bind + "}\n  data: {external: true}\n",
		"the old external form":    "  a: {name: example-shared, " + bind + "}\n  data: {external: {name: example-shared}}\n",
		"a name with a line below": "  a_b: {" + bind + "}\n  data: {name: example_app_a_b, external: true}\n",
	} {
		t.Run(name, func(t *testing.T) {
			h.t = t
			files := func(add string) map[string]string {
				return map[string]string{"compose.yaml": compose(web(d1)+add) + "volumes:\n" + top}
			}
			key := "data"
			if name == "an external key" {
				key = "example_data"
			}
			wantLines(t, h.summaryOf(files(""), files("    volumes: [\""+key+":/d\"]\n"), "compose.yaml"), "WARN: service web: the volume "+key+" binds the host path /etc\n")
		})
	}
	files := func(add string) map[string]string {
		return map[string]string{"compose.yaml": compose(web(d1)+add) + "volumes:\n  a: {name: example-a, " + bind + "}\n  data: {name: example-data}\n"}
	}
	if out := h.summaryOf(files(""), files("    volumes: [\"data:/d\"]\n"), "compose.yaml"); strings.Contains(out, "WARN") {
		t.Errorf("another volume:\n%s", out)
	}
	// A name: that is the key of another volume is not that volume.
	files = func(add string) map[string]string {
		return map[string]string{"compose.yaml": compose(web(d1)+add) + "volumes:\n  data: {name: web-data}\n  store: {name: data, " + bind + "}\n"}
	}
	if out := h.summaryOf(files(""), files("    volumes: [\"data:/d\"]\n"), "compose.yaml"); strings.Contains(out, "WARN") {
		t.Errorf("another volume:\n%s", out)
	}
	// One volume by two names in two files gives one warning.
	h = newHost(t, twoFiles)
	two := func(d string) map[string]string {
		return map[string]string{
			"compose.yaml":      compose(web(d)+"    volumes: [\"data:/d\"]\n") + "volumes:\n  data: {name: archive}\n  store: {name: archive, " + bind + "}\n",
			"compose.prod.yaml": compose("  web:\n    volumes: [\"store:/s\"]\n")}
	}
	if out := h.summaryOf(two(d1), two(d3), "compose.yaml"); strings.Count(out, "WARN: ") != 1 {
		t.Error(out)
	}
	h = newHost(t, "")
	// One volume gives one warning, and a label is no path.
	one := func(add string) map[string]string {
		return map[string]string{"compose.yaml": compose(web(d1)+add) + "volumes:\n  data: {name: a_data, driver_opts: {type: tmpfs, device: tmpfs}}\n"}
	}
	if out := h.summaryOf(one(""), one("    volumes: [\"data:/d\"]\n"), "compose.yaml"); strings.Count(out, "WARN: service web: the volume data binds the host path tmpfs\n") != 1 {
		t.Error(out)
	}
	many := ""
	for i := range 12 {
		many += fmt.Sprintf("  t%d: {driver_opts: {type: tmpfs, device: tmpfs}}\n  u%d: {driver_opts: {type: none, o: bind, device: /srv/%d}}\n", i, i, i)
	}
	out := h.summaryOf(map[string]string{"compose.yaml": compose(web(d1))}, map[string]string{"compose.yaml": compose(web(d1)) + "volumes:\n" + many}, "compose.yaml")
	if strings.Contains(out, "/tmpfs") || !strings.Contains(out, "mounts of the host: ") {
		t.Error(out)
	}
}

func TestComposeVolumeDriver(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	files := func(driver, add string) map[string]string {
		return map[string]string{"compose.yaml": compose(web(d1)+add) + "volumes:\n  data: {driver: " + driver + ", driver_opts: {mountpoint: /etc}}\n"}
	}
	const use = "    volumes: [\"data:/d\"]\n"
	wantLines(t, h.summaryOf(files("local-persist", ""), files("local-persist", use), "compose.yaml"), "WARN: service web: a volume uses another volume driver\n")
	wantLines(t, h.summaryOf(files("local", use), files("local-persist", use), "compose.yaml"), "WARN: volume data: it uses another volume driver\n")
	if out := h.summaryOf(files("local", ""), files("local", use), "compose.yaml"); strings.Contains(out, "WARN") {
		t.Error(out)
	}
}

// TestComposeVolumeNameThatIsNoText: compose reads the key true as the
// text "true"; the recipe refuses it, so both see the same name.
func TestComposeVolumeNameThatIsNoText(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	f := compose(web(d1)+"    volumes: [\"true:/d\"]\n") + "volumes:\n  %s: {driver_opts: {type: none, o: bind, device: /etc}}\n"
	out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(map[string]string{"compose.yaml": fmt.Sprintf(f, "true")})})
	if code != 1 || !strings.Contains(out, "the name true is not text") {
		t.Errorf("code %d:\n%s", code, out)
	}
	if out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(map[string]string{"compose.yaml": fmt.Sprintf(f, "\"true\"")})}); code != 0 {
		t.Errorf("code %d:\n%s", code, out)
	}
}
