//go:build linux

// Package recipes_test tests the recipes that pullgate ships
// (contrib/recipes/). It builds them with build.sh, as the release does,
// and runs their scripts the way pullgate runs them: with the fixed PATH,
// the PULLGATE_* variables and a tree of files. The tools that do the
// work (docker, cosign) are fakes that write what they were asked to a
// log.
//
// The tests run in parallel. A test that measures time, or that needs a
// step to end within a short time (a health_timeout of 2 seconds, or a
// connection that the conformance suite must count), does not.
package recipes_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/recipe/recipetest"
	"github.com/code6x/pullgate/internal/testgit"
)

const (
	version = "9.9.9"
	sysPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	python  = "/usr/bin/python3"
	sha1    = "1111111111111111111111111111111111111111"
	sha2    = "2222222222222222222222222222222222222222"
	sha3    = "3333333333333333333333333333333333333333"
)

var (
	d1 = strings.Repeat("a", 64)
	d2 = strings.Repeat("b", 64)
	d3 = strings.Repeat("c", 64)
)

var built struct {
	once sync.Once
	dir  string
	err  error
	out  []byte
}

func TestMain(m *testing.M) {
	code := m.Run()
	if built.dir != "" {
		_ = os.RemoveAll(built.dir)
	}
	os.Exit(code)
}

// tarball builds every recipe with build.sh (once) and returns the
// compose tarball.
func tarball(t *testing.T) []byte {
	t.Helper()
	return recipeTarball(t, "compose")
}

// recipeTarball builds every recipe with build.sh (once) and returns the
// tarball of the recipe name.
func recipeTarball(t *testing.T, name string) []byte {
	t.Helper()
	built.once.Do(func() {
		built.dir, built.err = os.MkdirTemp("", "recipes-build-")
		if built.err != nil {
			return
		}
		cmd := exec.Command("sh", "build.sh", version, built.dir)
		built.out, built.err = cmd.CombinedOutput()
	})
	if built.err != nil {
		t.Fatalf("build.sh: %v\n%s", built.err, built.out)
	}
	b, err := os.ReadFile(filepath.Join(built.dir, "pullgate_"+version+"_recipe_"+name+".tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// unpack writes the tarball into a private folder, as recipe fetch does.
func unpack(t *testing.T, b []byte) string {
	t.Helper()
	dir := filepath.Join(testgit.PrivateDir(t), "recipe")
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, filepath.Clean(h.Name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
		case tar.TypeReg:
			body, _ := io.ReadAll(tr)
			write(t, p, string(body), os.FileMode(h.Mode)&0o755)
		default:
			t.Fatalf("the tarball holds %s of type %c", h.Name, h.Typeflag)
		}
	}
	return dir
}

func needPython(t *testing.T) {
	t.Helper()
	if err := exec.Command(python, "-I", "-c", "import yaml").Run(); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("%s with PyYAML is needed: %v", python, err)
		}
		t.Skipf("%s with PyYAML is needed: %v", python, err)
	}
}

const fakeDocker = `#!/bin/sh
printf '%s\n' "$*" >>"$FAKE_LOG"
case "$1" in
compose)
	case " $* " in
	*" pull "*) [ -z "$FAKE_PULL_FAIL" ] || { echo "pull failed" >&2; exit 1; } ;;
	*" up "*) printf 'current=%s\n' "$(readlink "$FAKE_STATE/example/current")" >>"$FAKE_LOG"
		[ -z "$FAKE_UP_FAIL" ] || exit 1 ;;
	*" config "*) [ -z "$FAKE_CONFIG_FAIL" ] || { echo "bad model" >&2; exit 1; } ;;
	*" version "*) echo "Docker Compose version v2.30.0" ;;
	esac ;;
ps) [ -z "$FAKE_IDS" ] || echo "$FAKE_IDS" ;;
inspect)
	n=$(cat "$FAKE_COUNT" 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" >"$FAKE_COUNT"
	f="$FAKE_INSPECT.$n"; [ -f "$f" ] || f="$FAKE_INSPECT"; cat "$f" ;;
esac
`

const fakeCosign = `#!/bin/sh
printf '%s\n' "$*" >>"$FAKE_COSIGN_LOG"
[ -z "$FAKE_COSIGN_FAIL" ] || { echo "no matching signatures" >&2; exit 1; }
`

type host struct {
	t        *testing.T
	recipe   string
	base     string
	settings string
	log      string
	cosign   string
	state    string
	docker   string
	env      map[string]string
	trees    int
}

// newHost unpacks the built recipe and writes the settings, with the fake
// docker and cosign, and the lines of extra.
func newHost(t *testing.T, extra string) *host {
	t.Helper()
	needPython(t)
	h := &host{t: t, recipe: unpack(t, tarball(t)), base: testgit.PrivateDir(t), env: map[string]string{}}
	bin := filepath.Join(h.base, "bin")
	set := filepath.Join(h.base, "etc", "example")
	for _, d := range []string{bin, set} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h.docker = filepath.Join(bin, "docker")
	cosign := filepath.Join(bin, "cosign")
	write(t, h.docker, fakeDocker, 0o755)
	write(t, cosign, fakeCosign, 0o755)
	h.log = filepath.Join(h.base, "docker.log")
	h.cosign = filepath.Join(h.base, "cosign.log")
	h.state = filepath.Join(h.base, "state")
	h.settings = filepath.Join(set, "settings.toml")
	// A line of extra replaces the line of the same key.
	var b strings.Builder
	for _, l := range []string{`runtime = "docker"`, `docker = "` + h.docker + `"`, `python3 = "` + python + `"`,
		`cosign = "` + cosign + `"`, `state_dir = "` + h.state + `"`, `health_timeout = 2`, `health_interval = 1`} {
		key, _, _ := strings.Cut(l, " ")
		if !strings.HasPrefix(extra, key+" ") && !strings.Contains(extra, "\n"+key+" ") {
			b.WriteString(l + "\n")
		}
	}
	write(t, h.settings, b.String()+extra, 0o644)
	h.env["FAKE_INSPECT"] = filepath.Join(h.base, "inspect.json")
	h.env["FAKE_COUNT"] = filepath.Join(h.base, "inspect.count")
	return h
}

// write writes a file and its folder. It holds syscall.ForkLock while the
// file is open, so that no script that a parallel test starts at that time
// gets a copy of the descriptor: then running the file would fail with
// "text file busy" (go.dev/issue/22315).
func write(t *testing.T, p, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	syscall.ForkLock.RLock()
	err := os.WriteFile(p, []byte(body), mode)
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

// tree writes a tree of files (path: body; a body "->X" is a symlink to X).
func (h *host) tree(files map[string]string) string {
	h.t.Helper()
	h.trees++
	d := filepath.Join(h.base, "trees", strconv.Itoa(h.trees))
	for p, body := range files {
		full := filepath.Join(d, p)
		if target, ok := strings.CutPrefix(body, "->"); ok {
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				h.t.Fatal(err)
			}
			if err := os.Symlink(target, full); err != nil {
				h.t.Fatal(err)
			}
			continue
		}
		write(h.t, full, body, 0o644)
	}
	if err := os.MkdirAll(d, 0o755); err != nil {
		h.t.Fatal(err)
	}
	return d
}

// changed writes a PULLGATE_CHANGED_FILES list.
func (h *host) changed(paths ...string) string {
	h.t.Helper()
	p := filepath.Join(h.base, "changed-"+strconv.Itoa(h.trees))
	var b strings.Builder
	for _, x := range paths {
		b.WriteString(x + "\x00")
	}
	write(h.t, p, b.String(), 0o644)
	return p
}

// run runs a script of the recipe with the environment of pullgate.
func (h *host) run(script string, env map[string]string) (string, int) {
	h.t.Helper()
	cmd := exec.Command(filepath.Join(h.recipe, script), "--settings", h.settings)
	cmd.Env = []string{"PATH=" + sysPath, "PULLGATE_INSTANCE=example", "FAKE_LOG=" + h.log,
		"FAKE_COSIGN_LOG=" + h.cosign, "FAKE_STATE=" + h.state}
	for k, v := range h.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Dir = h.base
	if t, ok := env["PULLGATE_TREE"]; ok {
		cmd.Dir = t
	}
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			h.t.Fatal(err)
		}
		code = ee.ExitCode()
	}
	return string(out), code
}

func (h *host) dockerLog() string {
	b, err := os.ReadFile(h.log)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		h.t.Fatal(err)
	}
	return string(b)
}

func (h *host) cosignLog() string {
	b, _ := os.ReadFile(h.cosign)
	return string(b)
}

func (h *host) resetLogs() {
	_ = os.Remove(h.log)
	_ = os.Remove(h.cosign)
}

// current is the folder that the link "current" of the project names.
func current(t *testing.T, base string) string {
	t.Helper()
	l, err := os.Readlink(filepath.Join(base, "current"))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func compose(services string) string { return "services:\n" + services }

func web(digest string) string {
	return "  web:\n    image: example/app:1.4@sha256:" + digest + "\n"
}

// --- the settings and the shared lib ---

func TestSettings(t *testing.T) {
	t.Parallel()
	tree := map[string]string{"compose.yaml": compose(web(d1))}
	cases := []struct{ name, extra, want string }{
		{"unknown key", "colour = \"blue\"\n", `unknown key "colour"`},
		{"bad type int", "health_timeout = \"soon\"\n", `"health_timeout" must be a whole number`},
		{"bad type bool", "model_check = \"yes\"\n", `"model_check" must be true or false`},
		{"bad type list", "files = \"compose.yaml\"\n", `"files" must be a list of strings`},
		{"program not absolute", "docker = \"docker\"\n", `must be an absolute path`},
		{"a table", "[extra]\n", `one level only`},
		{"a key twice", "verify = \"off\"\nverify = \"off\"\n", `is set twice`},
		{"a backslash", "verify_key = \"a\\b\"\n", `a backslash`},
		{"bad runtime", "runtime = \"lxc\"\n", `runtime = "docker" or runtime = "podman"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHost(t, c.extra)
			out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(tree)})
			if code == 0 || !strings.Contains(out, c.want) {
				t.Fatalf("code %d, want a failure with %q:\n%s", code, c.want, out)
			}
			if h.dockerLog() != "" {
				t.Fatalf("docker ran with bad settings:\n%s", h.dockerLog())
			}
		})
	}
	t.Run("good, with comments and a list", func(t *testing.T) {
		h := newHost(t, "# a comment\nfiles = [\"compose.yaml\", 'other.yaml'] # two files\n")
		tr := h.tree(map[string]string{"compose.yaml": compose(web(d1)), "other.yaml": compose(web(d2))})
		if out, code := h.run("check", map[string]string{"PULLGATE_TREE": tr}); code != 0 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		if !strings.Contains(h.dockerLog(), "-f "+tr+"/compose.yaml -f "+tr+"/other.yaml") {
			t.Fatalf("both files not passed:\n%s", h.dockerLog())
		}
	})
	t.Run("a symlink", func(t *testing.T) {
		h := newHost(t, "")
		real := h.settings + ".real"
		if err := os.Rename(h.settings, real); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, h.settings); err != nil {
			t.Fatal(err)
		}
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(tree)})
		if code == 0 || !strings.Contains(out, "is a symlink") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("writable by group", func(t *testing.T) {
		h := newHost(t, "")
		if err := os.Chmod(h.settings, 0o664); err != nil {
			t.Fatal(err)
		}
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(tree)})
		if code == 0 || !strings.Contains(out, "can be written by group or others") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("a folder writable by others", func(t *testing.T) {
		h := newHost(t, "")
		if err := os.Chmod(filepath.Dir(h.settings), 0o757); err != nil {
			t.Fatal(err)
		}
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(tree)})
		if code == 0 || !strings.Contains(out, "can be written by group or others") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("a settings file that is not root's", func(t *testing.T) {
		h := newHost(t, "")
		h.env["PULLGATE_RECIPE_TEST_UID"] = strconv.Itoa(os.Geteuid() + 1)
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(tree)})
		if code == 0 || !strings.Contains(out, "not by root") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
}

// libSh runs a line of shell with lib/common.sh sourced.
func libSh(t *testing.T, recipeDir string, env []string, script string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("sh", append([]string{"-c", ". \"$0/lib/common.sh\"; PG_SETTINGS=settings.toml; " + script, recipeDir}, args...)...)
	cmd.Env = append([]string{"PATH=" + sysPath}, env...)
	out, err := cmd.CombinedOutput()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

func TestProgram(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	other := "PULLGATE_RECIPE_TEST_UID=" + strconv.Itoa(os.Geteuid()+1)
	if out, code := libSh(t, h.recipe, nil, `pg_program "$1" docker`, h.docker); code != 0 {
		t.Fatalf("the fake docker of the test user: code %d: %s", code, out)
	}
	if out, code := libSh(t, h.recipe, []string{other}, `pg_program "$1" docker`, h.docker); code == 0 || !strings.Contains(out, "not by root") {
		t.Fatalf("a program that is not root's: code %d: %s", code, out)
	}
	if out, code := libSh(t, h.recipe, []string{other}, `pg_program "$1" python3`, python); code != 0 {
		t.Fatalf("%s of root, through its symlink: code %d: %s", python, code, out)
	}
	link := filepath.Join(h.base, "bin", "docker-link")
	if err := os.Symlink(h.docker, link); err != nil {
		t.Fatal(err)
	}
	if out, code := libSh(t, h.recipe, []string{other}, `pg_program "$1" docker`, link); code == 0 || !strings.Contains(out, "not of root") {
		t.Fatalf("a symlink that is not root's: code %d: %s", code, out)
	}
	if out, code := libSh(t, h.recipe, nil, `pg_program "$1" docker`, filepath.Join(h.base, "bin", "none")); code == 0 || !strings.Contains(out, "does not exist") {
		t.Fatalf("a missing program: code %d: %s", code, out)
	}
	if err := os.Chmod(h.docker, 0o775); err != nil {
		t.Fatal(err)
	}
	if out, code := libSh(t, h.recipe, nil, `pg_program "$1" docker`, h.docker); code == 0 || !strings.Contains(out, "can be written by group") {
		t.Fatalf("a program that the group can write: code %d: %s", code, out)
	}
}

func TestReport(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	if out, code := libSh(t, h.recipe, nil, `set -eu; pg_report "a line"; echo ok`); code != 0 || !strings.Contains(out, "ok") {
		t.Fatalf("pg_report with no PULLGATE_REPORT_FILE must do nothing and not fail: code %d: %s", code, out)
	}
	p := filepath.Join(h.base, "report")
	write(t, p, "", 0o600)
	if _, code := libSh(t, h.recipe, []string{"PULLGATE_REPORT_FILE=" + p}, `set -eu; pg_report "a line"`); code != 0 {
		t.Fatal(code)
	}
	if b, _ := os.ReadFile(p); string(b) != "a line\n" {
		t.Fatalf("report %q", b)
	}
}

// --- check ---

func TestCheckRefuses(t *testing.T) {
	t.Parallel()
	good := web(d1)
	cases := []struct {
		name  string
		files map[string]string
		extra string
		want  string
	}{
		{"no image", map[string]string{"compose.yaml": compose("  web:\n    command: [\"x\"]\n")}, "", "has no image"},
		{"build", map[string]string{"compose.yaml": compose(good + "    build: .\n")}, "", "has build:"},
		{"pull_policy build", map[string]string{"compose.yaml": compose(good + "    pull_policy: build\n")}, "", "pull_policy: build"},
		{"a tag only", map[string]string{"compose.yaml": compose("  web:\n    image: example/app:1.4\n")}, "", "is not pinned by digest"},
		{"a short digest", map[string]string{"compose.yaml": compose("  web:\n    image: example/app@sha256:abc\n")}, "", "is not pinned by digest"},
		{"a variable in the image", map[string]string{"compose.yaml": compose("  web:\n    image: example/app@sha256:${D}\n")}, "", `image uses "$"`},
		{"include of an absolute path", map[string]string{"compose.yaml": "include:\n  - /etc/other/compose.yaml\n" + compose(good)}, "", "include is not allowed"},
		{"include of a URL", map[string]string{"compose.yaml": "include:\n  - https://example.com/compose.yaml\n" + compose(good)}, "", "include is not allowed"},
		{"extends with file", map[string]string{"compose.yaml": compose(good + "    extends:\n      file: /etc/x.yaml\n      service: a\n")}, "", "extends with file:"},
		{"env_file absolute", map[string]string{"compose.yaml": compose(good + "    env_file: /etc/shadow\n")}, "", "is outside the repo"},
		{"env_file with ..", map[string]string{"compose.yaml": compose(good + "    env_file:\n      - path: ../x.env\n")}, "", `holds ".."`},
		{"env_file a symlink", map[string]string{"compose.yaml": compose(good + "    env_file: app.env\n"), "app.env": "->/etc/hostname"}, "", "is a symlink"},
		{"env_file a variable", map[string]string{"compose.yaml": compose(good + "    env_file: ${P}\n")}, "", `env_file uses "$"`},
		{"secret file absolute", map[string]string{"compose.yaml": compose(good) + "secrets:\n  s:\n    file: /root/key\n"}, "", "is outside the repo"},
		{"config file with ..", map[string]string{"compose.yaml": compose(good) + "configs:\n  c:\n    file: conf/../../x\n"}, "", `holds ".."`},
		{"config file in a symlinked folder", map[string]string{"compose.yaml": compose(good) + "configs:\n  c:\n    file: conf/app.conf\n", "conf": "->/etc"}, "", "is a symlink"},
		{"a bind mount with ..", map[string]string{"compose.yaml": compose(good + "    volumes:\n      - ../../:/host\n")}, "", `holds ".."`},
		{"a bind mount in a symlink", map[string]string{"compose.yaml": compose(good + "    volumes:\n      - ./data:/data\n"), "data": "->/"}, "", "is a symlink"},
		{"an unknown service key", map[string]string{"compose.yaml": compose(good + "    imagee: x\n")}, "", `the key 'imagee' is not a key of the compose file format`},
		{"an unknown top key", map[string]string{"compose.yaml": compose(good) + "servics: {}\n"}, "", "is not a key of the compose file format"},
		{"a key twice", map[string]string{"compose.yaml": compose(good + "    image: example/app@sha256:" + d2 + "\n")}, "", "is set twice"},
		{"a compose file that is a symlink", map[string]string{"compose.yaml": "->real.yaml", "real.yaml": compose(good)}, "", "is a symlink"},
		{".env sets COMPOSE_FILE", map[string]string{"compose.yaml": compose(good), ".env": "A=1\nCOMPOSE_FILE=/etc/x.yaml\n"}, "", "COMPOSE_FILE"},
		{"a YAML tag", map[string]string{"compose.yaml": compose(good + "    command: !!python/object:os.system ls\n")}, "", "the YAML tag tag:yaml.org,2002:python/object:os.system is not allowed"},
		{"no healthcheck when required", map[string]string{"compose.yaml": compose(good)}, "require_healthcheck = true\n", "has no healthcheck"},
		{"no compose file", map[string]string{"other.yaml": compose(good)}, "", "is not in the commit"},
		{"a top-level volumes that is a list", map[string]string{"compose.yaml": compose(good) + "volumes: [v]\n"}, "model_check = false\n", "volumes must be a mapping"},
		{"a value of the wrong type", map[string]string{"compose.yaml": compose(good + "    volumes: 5\n")}, "", "has the wrong type"},
		{"an image volume", map[string]string{"compose.yaml": compose(good + "    volumes:\n      - type: image\n        source: example/tools:latest\n        target: /x\n")}, "", "a volume of type 'image'"},
		{"provider", map[string]string{"compose.yaml": compose(good + "    provider:\n      type: /bin/sh\n")}, "", "has provider:, which runs a program on the host"},
		{"models", map[string]string{"compose.yaml": compose(good) + "models:\n  m:\n    model: ai/x\n"}, "", "the top key 'models' is not a key"},
		{"x-podman", map[string]string{"compose.yaml": compose(good + "    x-podman:\n      rootfs: /\n")}, "", "x-podman is not allowed"},
		{"a variable in a volume type", map[string]string{"compose.yaml": compose(good + "    volumes:\n      - type: ${T}\n        source: /\n        target: /h\n")}, "", `volumes uses "$"`},
		{"a variable in network_mode", map[string]string{"compose.yaml": compose(good + "    network_mode: ${NM}\n")}, "", `network_mode uses "$"`},
		{"a variable in a top-level volume", map[string]string{"compose.yaml": compose(good) + "volumes:\n  v:\n    driver_opts:\n      device: ${D}\n"}, "", `volumes uses "$"`},
		{"a bind mount of the project", map[string]string{"compose.yaml": compose(good + "    volumes:\n      - .:/app\n")}, "", "a container could change the files that compose reads"},
		{"a bind mount of a compose file", map[string]string{"compose.yaml": compose(good + "    volumes:\n      - ./compose.yaml:/c\n")}, "", "a container could change the files that compose reads"},
		{".env with KEY: value", map[string]string{"compose.yaml": compose(good), ".env": "COMPOSE_PROFILES: evil\n"}, "", ".env line 1 is not KEY=value"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHost(t, c.extra)
			out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(c.files)})
			if code != 1 {
				t.Fatalf("code %d, want 1:\n%s", code, out)
			}
			lines := strings.Split(strings.TrimSpace(out), "\n")
			if last := lines[len(lines)-1]; !strings.Contains(last, c.want) {
				t.Fatalf("the last line %q does not say %q:\n%s", last, c.want, out)
			}
			// The raw check comes first: no compose tool read the files.
			if log := h.dockerLog(); log != "" {
				t.Fatalf("docker ran before the raw check refused:\n%s", log)
			}
		})
	}
}

func TestCheckHealthcheckNone(t *testing.T) {
	t.Parallel()
	active := web(d1) + "    healthcheck: {test: [CMD, \"true\"]}\n"
	required := newHost(t, "require_healthcheck = true\n")
	// NONE counts only as the first item: here it is an argument, and a part of a command.
	for _, test := range []string{`[CMD, "true"]`, `[CMD, check, NONE]`, `[CMD-SHELL, "check || exit 1"]`, `[CMD, curl, "http://localhost:${PORT}"]`, "check NONE"} {
		tree := required.tree(map[string]string{"compose.yaml": compose(web(d1) + "    healthcheck: {test: " + test + "}\n")})
		if out, code := required.run("check", map[string]string{"PULLGATE_TREE": tree}); code != 0 {
			t.Fatalf("active healthcheck %s: code %d:\n%s", test, code, out)
		}
	}
	for _, test := range []string{"NONE", `["NONE"]`, `["NONE", "x"]`, `["${HC:-NONE}", "x"]`, `["$KIND", "x"]`, `["", "NONE"]`, `[none]`, `[["NONE"]]`, "{NONE: x}", "true", "[]", `""`} {
		off := "    healthcheck: {test: " + test + "}\n"
		for _, c := range []struct {
			name     string
			files    map[string]string
			settings string
			where    string
		}{
			{"direct", map[string]string{"compose.yaml": compose(web(d1) + off)}, "", "compose.yaml: service web"},
			{"override", map[string]string{
				"compose.yaml": compose(active),
				"other.yaml":   compose("  web:\n" + off),
			}, "files = [\"compose.yaml\", \"other.yaml\"]\n", "other.yaml: service web"},
			{"extends", map[string]string{
				"compose.yaml": compose(active + "    extends: base\n  base:\n    image: example/app@sha256:" + d1 + "\n" + off),
			}, "", "compose.yaml: service base"},
		} {
			t.Run(c.name+"/"+test, func(t *testing.T) {
				h := newHost(t, c.settings+"require_healthcheck = true\n")
				out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(c.files)})
				if code != 1 || !strings.Contains(out, c.where+" has no healthcheck") || h.dockerLog() != "" {
					t.Fatalf("required healthcheck: code %d, docker log %q:\n%s", code, h.dockerLog(), out)
				}
				if test != "NONE" && test != `["NONE"]` {
					return // the rule is the same; a compose tool may refuse the odd ones by itself
				}
				optional := newHost(t, c.settings)
				if out, code := optional.run("check", map[string]string{"PULLGATE_TREE": optional.tree(c.files)}); code != 0 {
					t.Fatalf("optional healthcheck: code %d:\n%s", code, out)
				}
			})
		}
	}
}

func TestCheckPasses(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	files := map[string]string{
		"compose.yaml": compose(web(d1)+"    env_file: app.env\n    volumes:\n      - ./config:/config:ro\n      - data:/data\n"+
			"    healthcheck:\n      test: [\"CMD\", \"true\"]\n"+
			"  job:\n    image: example/job@sha256:"+d2+"\n    restart: \"no\"\n  base:\n    extends: job\n") +
			"volumes:\n  data: {}\nx-note: a comment\n",
		"app.env":         "A=1\n",
		"config/app.conf": "x\n",
		".env":            "TAG=1\n",
	}
	tr := h.tree(files)
	out, code := h.run("check", map[string]string{"PULLGATE_TREE": tr})
	if code != 0 {
		t.Fatalf("code %d:\n%s", code, out)
	}
	// A merge key with an override of one of its keys is good YAML.
	merge := h.tree(map[string]string{"compose.yaml": "x-base: &base\n  restart: always\n  image: example/app@sha256:" + d1 + "\n" +
		compose("  web:\n    <<: *base\n    restart: \"no\"\n")})
	if out, code := h.run("check", map[string]string{"PULLGATE_TREE": merge}); code != 0 {
		t.Fatalf("a merge key with an override: code %d:\n%s", code, out)
	}
	if want := "compose -p example --project-directory " + tr + " -f " + tr + "/compose.yaml config --no-interpolate --quiet"; !strings.Contains(h.dockerLog(), want) {
		t.Fatalf("the model check did not run as %q:\n%s", want, h.dockerLog())
	}

	t.Run("the model check refuses", func(t *testing.T) {
		h.resetLogs()
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": tr, "FAKE_CONFIG_FAIL": "1"})
		if code != 1 || !strings.Contains(out, "compose config refused") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("model_check off", func(t *testing.T) {
		h2 := newHost(t, "model_check = false\n")
		if out, code := h2.run("check", map[string]string{"PULLGATE_TREE": h2.tree(files)}); code != 0 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		if h2.dockerLog() != "" {
			t.Fatalf("docker ran with model_check = false:\n%s", h2.dockerLog())
		}
	})
}

func TestCheckNothingToApply(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	files := map[string]string{
		"compose.yaml":    compose(web(d1) + "    volumes:\n      - ./config:/config\n"),
		"config/app.conf": "x\n",
		"README.md":       "docs\n",
	}
	old := h.tree(files)
	tr := h.tree(files)
	cases := []struct {
		changed []string
		want    int
	}{
		{[]string{"README.md", "docs/x.md"}, 3},
		{[]string{"compose.yaml"}, 0},
		{[]string{"config/app.conf"}, 0},
		{[]string{".env"}, 0},
		{[]string{"configs"}, 3},
	}
	for _, c := range cases {
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_OLD_TREE": old,
			"PULLGATE_CHANGED_FILES": h.changed(c.changed...)})
		if code != c.want {
			t.Fatalf("%v: code %d, want %d:\n%s", c.changed, code, c.want, out)
		}
	}
	// A bad tree is refused even when the change is not in the project.
	bad := h.tree(map[string]string{"compose.yaml": compose("  web:\n    image: example/app:1.4\n")})
	if out, code := h.run("check", map[string]string{"PULLGATE_TREE": bad, "PULLGATE_OLD_TREE": old,
		"PULLGATE_CHANGED_FILES": h.changed("README.md")}); code != 1 {
		t.Fatalf("a bad tree: code %d:\n%s", code, out)
	}
	// The first apply has no old tree: never exit 3.
	if out, code := h.run("check", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_CHANGED_FILES": h.changed("README.md")}); code != 0 {
		t.Fatalf("the first apply: code %d:\n%s", code, out)
	}
}

// --- cosign ---

func TestCosign(t *testing.T) {
	t.Parallel()
	files := map[string]string{"compose.yaml": compose(web(d1) + "  db:\n    image: registry.example.com:5000/db:16@sha256:" + d2 + "\n")}
	t.Run("off", func(t *testing.T) {
		h := newHost(t, "")
		if out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(files)}); code != 0 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		if h.cosignLog() != "" {
			t.Fatalf("cosign ran with verify = off:\n%s", h.cosignLog())
		}
	})
	t.Run("key", func(t *testing.T) {
		h := newHost(t, "verify = \"key\"\nverify_key = \"cosign.pub\"\n")
		write(t, filepath.Join(filepath.Dir(h.settings), "cosign.pub"), "a public key\n", 0o644)
		if out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(files)}); code != 0 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		key := filepath.Join(filepath.Dir(h.settings), "cosign.pub")
		want := "verify --key " + key + " -- registry.example.com:5000/db@sha256:" + d2 + "\nverify --key " + key + " -- example/app@sha256:" + d1 + "\n"
		if got := h.cosignLog(); got != want {
			t.Fatalf("cosign calls:\n%s\nwant:\n%s", got, want)
		}
	})
	t.Run("key file missing", func(t *testing.T) {
		h := newHost(t, "verify = \"key\"\nverify_key = \"cosign.pub\"\n")
		if out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(files)}); code == 0 || !strings.Contains(out, "cosign.pub") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("keyless", func(t *testing.T) {
		h := newHost(t, "verify = \"keyless\"\nverify_identity = \"https://github.com/example-org/app/.github/workflows/release.yml@refs/heads/main\"\nverify_issuer = \"https://token.actions.githubusercontent.com\"\n")
		if out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(files)}); code != 0 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		if got := h.cosignLog(); !strings.Contains(got, "verify --certificate-identity https://github.com/example-org/app/.github/workflows/release.yml@refs/heads/main --certificate-oidc-issuer https://token.actions.githubusercontent.com -- example/app@sha256:"+d1) {
			t.Fatalf("cosign calls:\n%s", got)
		}
	})
	t.Run("keyless with no identity", func(t *testing.T) {
		h := newHost(t, "verify = \"keyless\"\n")
		if out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(files)}); code == 0 || !strings.Contains(out, "needs verify_identity") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("a failed verify fails check", func(t *testing.T) {
		h := newHost(t, "verify = \"key\"\nverify_key = \"cosign.pub\"\n")
		write(t, filepath.Join(filepath.Dir(h.settings), "cosign.pub"), "k\n", 0o644)
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(files), "FAKE_COSIGN_FAIL": "1"})
		if code != 1 || !strings.Contains(out, "cosign verify failed for registry.example.com:5000/db@sha256:"+d2) {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("verify_in apply", func(t *testing.T) {
		h := newHost(t, "verify = \"key\"\nverify_key = \"cosign.pub\"\nverify_in = \"apply\"\n")
		write(t, filepath.Join(filepath.Dir(h.settings), "cosign.pub"), "k\n", 0o644)
		tr := h.tree(files)
		if out, code := h.run("check", map[string]string{"PULLGATE_TREE": tr}); code != 0 {
			t.Fatalf("check: code %d:\n%s", code, out)
		}
		if h.cosignLog() != "" {
			t.Fatalf("cosign ran in check with verify_in = apply:\n%s", h.cosignLog())
		}
		out, code := h.run("apply", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_SHA": sha1, "FAKE_COSIGN_FAIL": "1"})
		if code != 1 || !strings.Contains(out, "cosign verify failed") {
			t.Fatalf("apply with a failed verify: code %d:\n%s", code, out)
		}
		if strings.Contains(h.dockerLog(), "pull") || strings.Contains(h.dockerLog(), " up ") {
			t.Fatalf("apply went on after a failed verify:\n%s", h.dockerLog())
		}
		if out, code := h.run("apply", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_SHA": sha1}); code != 0 {
			t.Fatalf("apply: code %d:\n%s", code, out)
		}
		if !strings.Contains(h.cosignLog(), "example/app@sha256:"+d1) {
			t.Fatalf("cosign did not run in apply:\n%s", h.cosignLog())
		}
	})
}

// --- summary ---

func TestSummary(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	old := h.tree(map[string]string{
		"compose.yaml": compose(web(d1) + "    environment:\n      PASSWORD: hunter2\n" +
			"  gone:\n    image: example/gone@sha256:" + d3 + "\n" +
			"  same:\n    image: example/same@sha256:" + d3 + "\n"),
		".env": "TOKEN=old-secret\n",
	})
	tr := h.tree(map[string]string{
		"compose.yaml": compose(web(d2)+"    environment:\n      PASSWORD: s3cret-new\n    ports: [\"80:80\"]\n"+
			"  same:\n    image: example/same@sha256:"+d3+"\n"+
			"  root:\n    image: example/root@sha256:"+d3+"\n    privileged: true\n    cap_add: [NET_ADMIN]\n"+
			"    network_mode: host\n    pid: host\n    ipc: host\n    userns_mode: host\n    devices: [\"/dev/kmsg\"]\n"+
			"    security_opt: [\"seccomp:unconfined\"]\n    volumes:\n      - /:/host\n      - /etc:/hetc:ro\n"+
			"      - /root:/r\n      - /var/run/docker.sock:/var/run/docker.sock\n      - type: bind\n        source: /run/podman/podman.sock\n        target: /p\n"+
			"      - /srv/data:/d\n    uts: host\n    device_cgroup_rules: [\"b 8:* rmw\"]\n    volumes_from: [\"container:other\"]\n"+
			"  joiner:\n    image: example/j@sha256:"+d3+"\n    network_mode: \"container:other\"\n    volumes: [\"rawdisk:/disk\"]\n"+
			"  child:\n    extends: base\n  base:\n    image: example/b@sha256:"+d3+"\n    privileged: true\n    volumes: [\"//:/host\"]\n") +
			"volumes:\n  rawdisk:\n    driver_opts:\n      type: none\n      o: bind\n      device: /dev/sda\nnetworks:\n  hostnet:\n    name: host\n    external: true\n",
		".env": "TOKEN=new-secret\n",
	})
	out, code := h.run("summary", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_OLD_TREE": old})
	if code != 0 {
		t.Fatalf("code %d:\n%s", code, out)
	}
	for _, want := range []string{
		"~ web: image example/app:1.4 " + d1[:12] + " -> " + d2[:12],
		"~ web: changed environment, ports (values not shown)",
		"+ new service root: example/root " + d3[:12],
		"- removed service gone",
		".env changed (values not shown)",
		"WARN: privileged: true: service base, service child, service root\n",
		"WARN: a bind mount of /: service base, service child, service root\n",
		"WARN: a bind mount of /var/run/docker.sock: service root\n",
		"WARN: a bind mount of /run/podman/podman.sock: service root\n",
		"WARN: cap_add: service root\n",
		"WARN: network_mode: host: service root\n",
		"WARN: pid: host: service root\n",
		"WARN: ipc: host: service root\n",
		"WARN: userns_mode: host: service root\n",
		"WARN: uts: host: service root\n",
		"WARN: devices: service root\n",
		"WARN: device_cgroup_rules: service root\n",
		"WARN: volumes_from: service root\n",
		"WARN: security_opt: unconfined: service root\n",
		"WARN: network_mode: another container's: service joiner\n",
		"WARN: service root: mounts of the host: /etc, /root\n",
		"WARN: service root: mounts of the host: /srv/data\n",
		"WARN: service joiner: mounts of the host: /dev/sda\n",
		"WARN: top-level volumes: mounts of the host: /dev/sda\n",
		"WARN: the host network: network hostnet\n",
		"~ changed top-level networks, volumes (values not shown)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	for _, secret := range []string{"hunter2", "s3cret-new", "old-secret", "new-secret", "same"} {
		if strings.Contains(out, secret) {
			t.Errorf("the summary shows %q:\n%s", secret, out)
		}
	}
	// The recipe's own warnings come first.
	lines := strings.Split(out, "\n")
	seenOther := false
	for _, l := range lines {
		if l == "" {
			continue
		}
		if strings.HasPrefix(l, "WARN: ") {
			if seenOther {
				t.Fatalf("a WARN line after other lines:\n%s", out)
			}
		} else {
			seenOther = true
		}
	}
	// A compose file that the old tree does not have counts as empty there.
	h2 := newHost(t, "files = [\"compose.yaml\", \"compose.override.yaml\"]\n")
	o2 := h2.tree(map[string]string{"compose.yaml": compose(web(d1))})
	n2 := h2.tree(map[string]string{"compose.yaml": compose(web(d1)), "compose.override.yaml": compose("  web:\n    privileged: true\n")})
	if out, code := h2.run("summary", map[string]string{"PULLGATE_TREE": n2, "PULLGATE_OLD_TREE": o2}); code != 0 || !strings.Contains(out, "WARN: service web: privileged: true") {
		t.Fatalf("a new compose file: code %d:\n%s", code, out)
	}
	// The first apply: every service is new.
	out, code = h.run("summary", map[string]string{"PULLGATE_TREE": old})
	if code != 0 || !strings.Contains(out, "+ new service web: example/app:1.4 "+d1[:12]) || !strings.Contains(out, ".env is new (values not shown)") {
		t.Fatalf("the first summary: code %d:\n%s", code, out)
	}
}

// --- apply ---

func TestApply(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	t1 := h.tree(map[string]string{"compose.yaml": compose(web(d1)), "config/a": "1\n"})
	t2 := h.tree(map[string]string{"compose.yaml": compose(web(d2)), "config/a": "2\n"})
	t3 := h.tree(map[string]string{"compose.yaml": compose(web(d3)), "config/a": "3\n"})
	report := filepath.Join(h.base, "report")
	apply := func(tree, old, sha string, extra map[string]string) (string, int) {
		write(t, report, "", 0o600)
		env := map[string]string{"PULLGATE_TREE": tree, "PULLGATE_OLD_TREE": old, "PULLGATE_SHA": sha, "PULLGATE_REPORT_FILE": report}
		for k, v := range extra {
			env[k] = v
		}
		return h.run("apply", env)
	}
	base := filepath.Join(h.state, "example")

	if out, code := apply(t1, "", sha1, nil); code != 0 {
		t.Fatalf("first apply: code %d:\n%s", code, out)
	}
	cur1 := current(t, base)
	if !strings.HasPrefix(cur1, sha1+"-") {
		t.Fatalf("current is %q, want a folder of %s", cur1, sha1[:7])
	}
	dir1 := filepath.Join(base, cur1)
	want := "compose -p example --project-directory " + dir1 + " -f " + dir1 + "/compose.yaml pull\n" +
		"compose -p example --project-directory " + dir1 + " -f " + dir1 + "/compose.yaml up -d --remove-orphans --pull never\n" +
		"current=" + cur1 + "\n"
	if got := h.dockerLog(); got != want {
		t.Fatalf("the steps:\n%s\nwant (pull, then the link, then up):\n%s", got, want)
	}
	if b, _ := os.ReadFile(filepath.Join(dir1, "config", "a")); string(b) != "1\n" {
		t.Fatalf("the copy of the project: %q", b)
	}
	if b, _ := os.ReadFile(report); !strings.Contains(string(b), "new web: example/app:1.4 "+d1[:12]) {
		t.Fatalf("report: %q", b)
	}

	t.Run("a failed pull changes nothing", func(t *testing.T) {
		h.resetLogs()
		out, code := apply(t2, t1, sha2, map[string]string{"FAKE_PULL_FAIL": "1"})
		if code != 1 || !strings.Contains(out, "Nothing that runs was changed") {
			t.Fatalf("code %d:\n%s", code, out)
		}
		if l := current(t, base); l != cur1 {
			t.Fatalf("current is %q after a failed pull", l)
		}
		if strings.Contains(h.dockerLog(), " up ") {
			t.Fatalf("up ran after a failed pull:\n%s", h.dockerLog())
		}
		if m, _ := filepath.Glob(filepath.Join(base, sha2+"*")); len(m) != 0 {
			t.Fatalf("the folder of the failed pull is still there: %v", m)
		}
	})

	t.Run("apply checks the rules again", func(t *testing.T) {
		h.resetLogs()
		bad := h.tree(map[string]string{"compose.yaml": compose(web(d2) + "    build: .\n")})
		out, code := apply(bad, t1, sha2, nil)
		if code != 1 || !strings.Contains(out, "fails the rules of check") {
			t.Fatalf("code %d:\n%s", code, out)
		}
		if h.dockerLog() != "" {
			t.Fatalf("docker ran on a bad tree:\n%s", h.dockerLog())
		}
	})

	t.Run("the folder before is kept, older ones go", func(t *testing.T) {
		if out, code := apply(t2, t1, sha2, nil); code != 0 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		if b, _ := os.ReadFile(report); !strings.Contains(string(b), "web: example/app:1.4 "+d1[:12]+" -> "+d2[:12]) {
			t.Fatalf("report: %q", b)
		}
		cur2 := current(t, base)
		if out, code := apply(t3, t2, sha3, nil); code != 0 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		cur3 := current(t, base)
		ents, _ := os.ReadDir(base)
		var names []string
		for _, e := range ents {
			names = append(names, e.Name())
		}
		if strings.Join(names, " ") != cur2+" "+cur3+" current" || !strings.HasPrefix(cur3, sha3+"-") {
			t.Fatalf("folders %v, want the one before (%s), the new one and current", names, cur2)
		}
	})

	t.Run("the same SHA again gets a fresh copy", func(t *testing.T) {
		before := current(t, base)
		// A container that mounts the project could change its folder.
		write(t, filepath.Join(base, before, "compose.yaml"), compose(web(d3)+"    privileged: true\n"), 0o644)
		if out, code := apply(t3, t3, sha3, nil); code != 0 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		after := current(t, base)
		if after == before {
			t.Fatalf("apply ran from the old folder %s", before)
		}
		if b, _ := os.ReadFile(filepath.Join(base, after, "compose.yaml")); strings.Contains(string(b), "privileged") {
			t.Fatalf("apply used the changed file:\n%s", b)
		}
	})

	t.Run("a state folder that others can write", func(t *testing.T) {
		if err := os.Chmod(base, 0o777); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(base, 0o755) }()
		out, code := apply(t1, t3, sha1, nil)
		if code != 1 || !strings.Contains(out, "can be written by group or others") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
}

// --- health ---

func inspect(service, status, health string, exit, restarts int, restart string) string {
	h := ""
	if health != "" {
		h = `,"Health":{"Status":"` + health + `"}`
	}
	return `{"Id":"id-` + service + `","Name":"/example-` + service + `-1","RestartCount":` + strconv.Itoa(restarts) +
		`,"Config":{"Labels":{"com.docker.compose.project":"example","com.docker.compose.service":"` + service +
		`","com.docker.compose.project.working_dir":"/x"}},"State":{"Status":"` + status + `","ExitCode":` + strconv.Itoa(exit) + h + `}}`
}

func TestHealth(t *testing.T) {
	files := map[string]string{"compose.yaml": compose(web(d1) + "  job:\n    image: example/job@sha256:" + d2 + "\n    restart: \"no\"\n  extra:\n    image: example/x@sha256:" + d3 + "\n    profiles: [debug]\n")}
	cases := []struct {
		name  string
		polls []string // the inspect output of each poll; the last one repeats
		code  int
		want  string
	}{
		{"healthy", []string{"[" + inspect("web", "running", "starting", 0, 0, "") + "," + inspect("job", "running", "", 0, 0, "") + "]",
			"[" + inspect("web", "running", "healthy", 0, 0, "") + "," + inspect("job", "exited", "", 0, 0, "") + "]"}, 0, "is well"},
		{"no healthcheck", []string{"[" + inspect("web", "running", "", 0, 0, "") + "," + inspect("job", "exited", "", 0, 0, "") + "]"}, 0, "is well"},
		{"unhealthy", []string{"[" + inspect("web", "running", "unhealthy", 0, 0, "") + "," + inspect("job", "exited", "", 0, 0, "") + "]"}, 1, "service web: unhealthy"},
		{"a restart loop", []string{"[" + inspect("web", "running", "", 0, 0, "") + "," + inspect("job", "running", "", 0, 0, "") + "]",
			"[" + inspect("web", "running", "", 0, 2, "") + "," + inspect("job", "exited", "", 0, 0, "") + "]"}, 1, "service web: it restarts"},
		{"restarting", []string{"[" + inspect("web", "restarting", "", 1, 0, "") + "]"}, 1, "service web: it restarts"},
		{"a one-shot that failed", []string{"[" + inspect("web", "running", "", 0, 0, "") + "," + inspect("job", "exited", "", 3, 0, "") + "]"}, 1, "service job: exited with code 3"},
		{"the timeout", []string{"[" + inspect("web", "running", "starting", 0, 0, "") + "," + inspect("job", "exited", "", 0, 0, "") + "]"}, 1, "was not well after 2 seconds"},
		{"no container", []string{"[" + inspect("job", "exited", "", 0, 0, "") + "]"}, 1, "service web: no container yet"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHost(t, "")
			h.env["FAKE_IDS"] = "id-web id-job"
			for i, p := range c.polls {
				write(t, h.env["FAKE_INSPECT"]+"."+strconv.Itoa(i+1), p, 0o644)
			}
			write(t, h.env["FAKE_INSPECT"], c.polls[len(c.polls)-1], 0o644)
			out, code := h.run("health", map[string]string{"PULLGATE_TREE": h.tree(files)})
			if code != c.code {
				t.Fatalf("code %d, want %d:\n%s", code, c.code, out)
			}
			if !strings.Contains(out, c.want) {
				t.Fatalf("no %q in:\n%s", c.want, out)
			}
			if c.code != 0 && strings.Contains(out, "service extra") {
				t.Fatalf("a service of a profile was waited for:\n%s", out)
			}
			if !strings.Contains(h.dockerLog(), "ps -a -q --filter label=com.docker.compose.project=example --filter label=com.docker.compose.oneoff=False") {
				t.Fatalf("docker calls:\n%s", h.dockerLog())
			}
		})
	}
}

// The health check waits for each service that compose starts, and for no
// other one. The cases follow what "docker compose config" makes of them.
func TestHealthOfServicesThatAreOff(t *testing.T) {
	t.Parallel()
	img := "image: example/x@sha256:" + d2
	x := func(keys string) string { return "  x: {" + img + keys + "}\n" }
	ext := func(baseKeys, keys string) string {
		return "  base: {" + img + baseKeys + "}\n  x: {extends: base" + keys + "}\n"
	}
	cases := []struct {
		name, first, second string
		waits               bool
	}{
		{"profiles in one file", x(", profiles: [debug]"), "", false},
		{"profiles in a second file", x(""), "  x: {profiles: [debug]}\n", false},
		{"profiles in an extended service", ext(", profiles: [debug]", ""), "", false},
		{"profiles: a later empty list does not take them away", x(", profiles: [debug]"), "  x: {profiles: []}\n", false},
		{"profiles: an own empty list does not take away those of the base", ext(", profiles: [debug]", ", profiles: []"), "", false},
		{"profiles: an empty name in a later file turns it on", x(", profiles: [debug]"), "  x: {profiles: [\"\"]}\n", true},
		{"profiles: an empty list", x(", profiles: []"), "", true},
		{"profiles: not a list", x(", profiles: debug"), "", true},
		{"profiles: an entry that is not text", x(", profiles: [null]"), "", true},

		{"scale in one file", x(", scale: 0"), "", false},
		{"scale in a second file", x(", scale: 2"), "  x: {scale: 0}\n", false},
		{"scale in an extended service", ext(", scale: 0", ""), "", false},
		{"scale: a later empty value changes nothing", x(", scale: 0"), "  x: {scale: }\n", false},
		{"scale: turned on again by a later file", x(", scale: 0"), "  x: {scale: 1}\n", true},
		{"scale: turned on again by the service that extends", ext(", scale: 0", ", scale: 1"), "", true},
		{"scale: 0 with a prefix in upper case", ext(", scale: 0B0", ", deploy: {replicas: 0O0}"), "", false},
		{"scale: a hex number that is not 0", x(", scale: 0xe1"), "", true},

		{"replicas in one file", x(", deploy: {replicas: 0}"), "", false},
		{"replicas in a second file", x(", deploy: {replicas: 2}"), "  x: {deploy: {replicas: 0}}\n", false},
		{"replicas in an extended service", ext(", deploy: {replicas: 0}", ""), "", false},
		{"replicas: kept when a later file sets another key of deploy", x(", deploy: {replicas: 0}"), "  x: {deploy: {labels: {a: b}}}\n", false},
		{"replicas: kept when the service that extends sets another key of deploy", ext(", deploy: {replicas: 0}", ", deploy: {labels: {a: b}}"), "", false},
		{"replicas: turned on again by a later file", x(", deploy: {replicas: 0}"), "  x: {deploy: {replicas: 1}}\n", true},

		{"scale and replicas are both 0", x(", scale: 0, deploy: {replicas: 0}"), "", false},
		{"scale and replicas differ", x(", scale: 0"), "  x: {deploy: {replicas: 1}}\n", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			timeout := "30" // two looks always fit
			if c.waits {
				timeout = "1"
			}
			h := newHost(t, "files = [\"compose.yaml\", \"second.yaml\"]\nhealth_timeout = "+timeout+"\n")
			h.env["FAKE_IDS"] = "id-web"
			write(t, h.env["FAKE_INSPECT"], "["+inspect("web", "running", "", 0, 0, "")+","+inspect("base", "running", "", 0, 0, "")+"]", 0o644)
			second := "{}\n"
			if c.second != "" {
				second = compose(c.second)
			}
			out, code := h.run("health", map[string]string{"PULLGATE_TREE": h.tree(map[string]string{"compose.yaml": compose(web(d1) + c.first), "second.yaml": second})})
			if c.waits {
				if code != 1 || !strings.Contains(out, "service x: no container yet") {
					t.Fatalf("code %d, want 1 and a wait for x:\n%s", code, out)
				}
			} else if code != 0 || !strings.Contains(out, "is well") {
				t.Fatalf("code %d, want 0:\n%s", code, out)
			}
		})
	}
}

// Only a service that may stop is done when it exited with 0. The restart
// policy counts as in compose: through extends, and deploy.restart_policy
// goes before restart.
func TestHealthRestartPolicy(t *testing.T) {
	t.Parallel()
	img := "image: example/x@sha256:" + d2
	policy := func(c string) string { return "deploy: {restart_policy: {condition: " + c + "}}" }
	for _, c := range []struct {
		name, base, x string
		done          bool
	}{
		{"none", "", "", true},
		{"no in the base", ", restart: \"no\"", "", true},
		{"always in the base", ", restart: always", "", false},
		{"always in the base, no in the service", ", restart: always", ", restart: \"no\"", true},
		{"an empty restart is no", "", ", restart: \"\"", true},
		{"a policy of the base goes before restart", ", " + policy("any"), ", restart: \"no\"", false},
		{"a policy none goes before restart", ", restart: always", ", " + policy("none"), true},
		{"a policy on-failure", "", ", " + policy("on-failure"), true},
		{"a policy with no condition", ", restart: always", ", deploy: {restart_policy: {max_attempts: 2}}", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHost(t, "health_timeout = 30\n")
			h.env["FAKE_IDS"] = "id-web"
			write(t, h.env["FAKE_INSPECT"], "["+inspect("web", "running", "", 0, 0, "")+","+inspect("base", "running", "", 0, 0, "")+","+inspect("x", "exited", "", 0, 0, "")+"]", 0o644)
			out, code := h.run("health", map[string]string{"PULLGATE_TREE": h.tree(map[string]string{"compose.yaml": compose(web(d1) + "  base: {" + img + c.base + "}\n  x: {extends: base" + c.x + "}\n")})})
			if c.done && code != 0 || !c.done && (code != 1 || !strings.Contains(out, "service x: exited with code 0")) {
				t.Fatalf("code %d, want done %v:\n%s", code, c.done, out)
			}
		})
	}
}

// --- rollback ---

// TestRollback runs the steps of pullgate's rollback (DESIGN.md section
// 10): the apply of the new tree, a failed health, then apply again with
// the last good tree, PULLGATE_ROLLBACK=1 and no PULLGATE_REPORT_FILE.
func TestRollback(t *testing.T) {
	h := newHost(t, "")
	t1 := h.tree(map[string]string{"compose.yaml": compose(web(d1))})
	t2 := h.tree(map[string]string{"compose.yaml": compose(web(d2))})
	report := filepath.Join(h.base, "report")
	write(t, report, "", 0o600)
	if out, code := h.run("apply", map[string]string{"PULLGATE_TREE": t1, "PULLGATE_SHA": sha1, "PULLGATE_REPORT_FILE": report}); code != 0 {
		t.Fatalf("apply 1: code %d:\n%s", code, out)
	}
	if out, code := h.run("apply", map[string]string{"PULLGATE_TREE": t2, "PULLGATE_OLD_TREE": t1, "PULLGATE_SHA": sha2, "PULLGATE_OLD_SHA": sha1, "PULLGATE_REPORT_FILE": report}); code != 0 {
		t.Fatalf("apply 2: code %d:\n%s", code, out)
	}
	h.env["FAKE_IDS"] = "id-web"
	write(t, h.env["FAKE_INSPECT"], "["+inspect("web", "running", "unhealthy", 0, 0, "")+"]", 0o644)
	if out, code := h.run("health", map[string]string{"PULLGATE_TREE": t2}); code != 1 {
		t.Fatalf("health 2: code %d, want 1:\n%s", code, out)
	}
	h.resetLogs()
	out, code := h.run("apply", map[string]string{"PULLGATE_TREE": t1, "PULLGATE_OLD_TREE": t2, "PULLGATE_SHA": sha1,
		"PULLGATE_OLD_SHA": sha2, "PULLGATE_ROLLBACK": "1", "PULLGATE_REPORT_FILE": ""})
	if code != 0 {
		t.Fatalf("the rollback apply: code %d:\n%s", code, out)
	}
	cur := current(t, filepath.Join(h.state, "example"))
	if !strings.HasPrefix(cur, sha1+"-") {
		t.Fatalf("current is %q after the rollback", cur)
	}
	dir1 := filepath.Join(h.state, "example", cur)
	want := "compose -p example --project-directory " + dir1 + " -f " + dir1 + "/compose.yaml up -d --remove-orphans --pull missing\ncurrent=" + cur + "\n"
	if got := h.dockerLog(); got != want {
		t.Fatalf("the rollback steps:\n%s\nwant (no pull; the old images are on the host):\n%s", got, want)
	}
	if b, _ := os.ReadFile(filepath.Join(dir1, "compose.yaml")); !strings.Contains(string(b), d1) {
		t.Fatalf("the rollback does not run the old digest: %s", b)
	}
	write(t, h.env["FAKE_INSPECT"], "["+inspect("web", "running", "healthy", 0, 0, "")+"]", 0o644)
	if out, code := h.run("health", map[string]string{"PULLGATE_TREE": t1}); code != 0 {
		t.Fatalf("health after the rollback: code %d:\n%s", code, out)
	}
}

// --- setup ---

func TestSetup(t *testing.T) {
	t.Parallel()
	h := newHost(t, "")
	fresh := filepath.Join(filepath.Dir(h.settings), "..", "new", "settings.toml")
	cmd := exec.Command(filepath.Join(h.recipe, "setup"), "--settings", fresh)
	// The test uid makes the new file "not root's", so setup stops right
	// after it wrote the file, before it runs any tool of the defaults.
	cmd.Env = []string{"PATH=" + sysPath, "PULLGATE_INSTANCE=example", "PULLGATE_RECIPE_DIR=" + h.recipe,
		"PULLGATE_RECIPE_TEST_UID=" + strconv.Itoa(os.Geteuid()+1)}
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "not by root") {
		t.Fatalf("setup did not stop at the settings check: %v\n%s", err, out)
	}
	if b, rerr := os.ReadFile(fresh); rerr != nil || !strings.Contains(string(b), `runtime = "docker"`) {
		t.Fatalf("no default settings: %v %v\n%s", rerr, err, out)
	}
	if fi, _ := os.Stat(fresh); fi.Mode().Perm() != 0o644 {
		t.Fatalf("settings mode %o", fi.Mode().Perm())
	}

	run := func(env ...string) (string, int) {
		cmd := exec.Command(filepath.Join(h.recipe, "setup"), "--settings", h.settings)
		cmd.Env = append([]string{"PATH=" + sysPath, "PULLGATE_INSTANCE=example", "FAKE_LOG=" + h.log,
			"FAKE_INSPECT=" + h.env["FAKE_INSPECT"], "FAKE_COUNT=" + h.env["FAKE_COUNT"]}, env...)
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
	before, _ := os.ReadFile(h.settings)
	if out, code := run(); code != 0 {
		t.Fatalf("setup on an empty host: code %d:\n%s", code, out)
	}
	if after, _ := os.ReadFile(h.settings); !bytes.Equal(before, after) {
		t.Fatal("setup changed a settings file that was there")
	}
	ours := strings.Replace(inspect("web", "running", "", 0, 0, ""), `"/x"`, `"`+filepath.Join(h.state, "example", sha1)+`"`, 1)
	write(t, h.env["FAKE_INSPECT"], "["+ours+"]", 0o644)
	if out, code := run("FAKE_IDS=id-web"); code != 0 {
		t.Fatalf("setup with a project of this recipe: code %d:\n%s", code, out)
	}
	write(t, h.env["FAKE_INSPECT"], "["+inspect("web", "running", "", 0, 0, "")+"]", 0o644)
	if out, code := run("FAKE_IDS=id-web"); code != 1 || !strings.Contains(out, "this recipe did not make it") {
		t.Fatalf("setup with another project of the same name: code %d:\n%s", code, out)
	}
}

// --- the tarball through pullgate recipe fetch ---

func TestFetch(t *testing.T) {
	t.Parallel()
	b := tarball(t)
	rel := recipetest.New(t)
	file := "pullgate_" + version + "_recipe_compose.tar.gz"
	u := rel.Publish(version, file, b)
	var out bytes.Buffer
	f := &recipe.Fetcher{Dir: filepath.Join(testgit.PrivateDir(t), "recipes"), UID: uint32(os.Geteuid()), GH: rel.GH, Out: &out,
		Look: func(n string) (string, error) {
			if n == "python3" {
				return python, nil
			}
			return "", errors.New("not found")
		}}
	res, err := f.Fetch(context.Background(), u)
	if err != nil {
		t.Fatalf("fetch: %v\n%s", err, out.String())
	}
	if res.Manifest.Version != version || len(res.Manifest.Instances) != 1 || res.Manifest.Instances[0].Name != "compose" {
		t.Fatalf("manifest %+v", res.Manifest)
	}
	// The template, filled as bootstrap fills it, is a valid instance
	// config, with the scripts of the recipe and on_failure = "rollback".
	tpl, err := os.ReadFile(filepath.Join(res.Dir, "compose.toml.in"))
	if err != nil {
		t.Fatal(err)
	}
	filled := strings.NewReplacer("@NAME@", "example-app", "@HOST@", "example-host", "@REPO_URL@", "ssh://git@git.example.com/config-repo.git",
		"@BRANCH@", "main", "@RECIPE_DIR@", res.Dir).Replace(string(tpl))
	filled = "mode = \"ask\"\n" + filled
	filled = strings.Replace(filled, "[repo]\n", "[repo]\ndeploy_key = \"/etc/pullgate/example-app.key\"\nknown_hosts = \"/etc/pullgate/example-app.known_hosts\"\n", 1)
	c, err := config.Parse("example-app.toml", "example-app", []byte(filled))
	if err != nil {
		t.Fatalf("the template is not a valid config: %v\n%s", err, filled)
	}
	if c.OnFailure != "rollback" || len(c.Commands.Apply) != 1 || c.Commands.Apply[0] != filepath.Join(res.Dir, "apply") {
		t.Fatalf("config %+v", c)
	}
	for _, p := range []string{"check", "summary", "apply", "health", "setup", "lib/common.sh", "lib/settings.awk", "compose.py", "compose.toml.in"} {
		fi, err := os.Stat(filepath.Join(res.Dir, p))
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		exe := fi.Mode().Perm()&0o111 != 0
		if want := !strings.Contains(p, "."); exe != want {
			t.Fatalf("%s: mode %o", p, fi.Mode().Perm())
		}
	}
}
