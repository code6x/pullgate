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

// The fake bootc keeps its state in FAKE_BOOTC: the files booted, staged
// and rollback hold "NAME@sha256:DIGEST" (no file: none), and the file
// queued means that a rollback is queued. It writes each call to
// FAKE_LOG.
const fakeBootc = `#!/bin/sh
printf 'bootc %s\n' "$*" >>"$FAKE_LOG"
s=$FAKE_BOOTC
entry() {
	if [ -f "$s/$1.json" ]; then
		cat "$s/$1.json"
	elif [ -f "$s/$1" ]; then
		r=$(cat "$s/$1")
		if [ -n "$FAKE_PLATFORM" ]; then
			# A multi-arch image: bootc keeps the reference as given, and
			# imageDigest is the digest of the platform's manifest.
			printf '{"image":{"image":{"image":"%s","transport":"registry"},"imageDigest":"sha256:%s"}}' "$r" "$FAKE_PLATFORM"
		else
			printf '{"image":{"image":{"image":"%s","transport":"registry"},"imageDigest":"%s"}}' "${r%@*}:latest" "${r#*@}"
		fi
	else
		printf 'null'
	fi
}
case "$1" in
status)
	[ -z "$FAKE_STATUS_FAIL" ] || { echo "no sysroot" >&2; exit 1; }
	q=false; [ ! -f "$s/queued" ] || q=true
	[ -z "$FAKE_QUEUED_RAW" ] || q=$FAKE_QUEUED_RAW
	printf '{"apiVersion":"org.containers.bootc/v1","kind":"BootcHost","spec":{},"status":{"staged":%s,"booted":%s,"rollback":%s,"rollbackQueued":%s}}\n' "$(entry staged)" "$(entry booted)" "$(entry rollback)" "$q"
	;;
switch)
	[ -z "$FAKE_SWITCH_FAIL" ] || { echo "pull failed: denied" >&2; exit 1; }
	for a; do ref=$a; done
	if [ -n "$FAKE_SWITCH_WRONG" ]; then ref="${ref%@*}@sha256:$FAKE_SWITCH_WRONG"; fi
	printf '%s\n' "$ref" >"$s/staged"
	;;
rollback)
	rm -f "$s/staged"
	if [ -f "$s/queued" ]; then rm -f "$s/queued"; else : >"$s/queued"; fi
	;;
esac
`

// The fake systemctl: is-system-running prints FAKE_SYSTEM (default
// running); is-active UNIT prints the file FAKE_ACTIVE/UNIT (default
// active).
const fakeBootcSystemctl = `#!/bin/sh
printf 'systemctl %s\n' "$*" >>"$FAKE_LOG"
case "$1" in
is-system-running) s=${FAKE_SYSTEM:-running}; echo "$s"; [ "$s" = running ] ;;
is-active) for a; do u=$a; done; if [ "$u" = bootc-fetch-apply-updates.timer ]; then echo "${FAKE_UPDATE_ACTIVE:-inactive}"; exit 0; fi; if [ -f "$FAKE_ACTIVE/$u" ]; then cat "$FAKE_ACTIVE/$u"; else echo active; fi ;;
--failed) echo "example-app.service loaded failed failed Example" ;;
is-enabled) echo "${FAKE_UPDATE_TIMER:-masked}" ;;
enable) [ -z "$FAKE_ENABLE_FAIL" ] || { echo "Unit file does not exist." >&2; exit 1; } ;;
esac
`

const osImage = "registry.example.com/example-org/example-os"

type bhost struct {
	*host
	bootc string
}

func newBootcHost(t *testing.T, extra string) *bhost {
	t.Helper()
	needPython(t)
	h := &host{t: t, recipe: unpack(t, recipeTarball(t, "bootc")), base: testgit.PrivateDir(t), env: map[string]string{}}
	b := &bhost{host: h, bootc: filepath.Join(h.base, "bootc-state")}
	bin := filepath.Join(h.base, "bin")
	write(t, filepath.Join(bin, "bootc"), fakeBootc, 0o755)
	write(t, filepath.Join(bin, "systemctl"), fakeBootcSystemctl, 0o755)
	for _, d := range []string{b.bootc, filepath.Join(h.base, "active")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h.log = filepath.Join(h.base, "calls.log")
	h.settings = filepath.Join(h.base, "etc", "example", "settings.toml")
	var sb strings.Builder
	for _, l := range []string{`bootc = "` + filepath.Join(bin, "bootc") + `"`, `systemctl = "` + filepath.Join(bin, "systemctl") + `"`,
		`python3 = "` + python + `"`, `allowed_images = ["` + osImage + `"]`, `health_timeout = 2`, `health_interval = 1`} {
		key, _, _ := strings.Cut(l, " ")
		if !strings.HasPrefix(extra, key+" ") && !strings.Contains(extra, "\n"+key+" ") {
			sb.WriteString(l + "\n")
		}
	}
	write(t, h.settings, sb.String()+extra, 0o644)
	h.env["FAKE_BOOTC"] = b.bootc
	h.env["FAKE_ACTIVE"] = filepath.Join(h.base, "active")
	return b
}

// set writes the deployment kind ("booted", "staged", "rollback") of the
// fake bootc; digest "" removes it.
func (b *bhost) set(kind, name, digest string) {
	b.t.Helper()
	p := filepath.Join(b.bootc, kind)
	if digest == "" {
		_ = os.Remove(p)
		return
	}
	write(b.t, p, name+"@sha256:"+digest+"\n", 0o644)
}

func (b *bhost) get(kind string) string {
	s, err := os.ReadFile(filepath.Join(b.bootc, kind))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(s))
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func img(digest string) map[string]string {
	return map[string]string{"bootc-image": osImage + "@sha256:" + digest + "\n", "README.md": "x"}
}

func TestBootcCheckRefuses(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, file, extra, want string }{
		{"no file", "", "", "the commit has no file bootc-image"},
		{"two lines", osImage + "@sha256:" + d1 + "\n" + osImage + "@sha256:" + d2 + "\n", "", "must hold exactly one line"},
		{"a space", " " + osImage + "@sha256:" + d1 + "\n", "", "must hold exactly one line"},
		{"an empty file", "", "", "must hold exactly one line"},
		{"a tag only", osImage + ":42\n", "", "has no digest"},
		{"a short digest", osImage + "@sha256:abc\n", "", "has no digest"},
		{"a tag and a digest", osImage + ":42@sha256:" + d1 + "\n", "", "is not REGISTRY/NAME"},
		{"a short name", "example-org/example-os@sha256:" + d1 + "\n", "allowed_images = [\"example-org/example-os\"]\n", "with a registry host"},
		{"upper case", "registry.example.com/Example/os@sha256:" + d1 + "\n", "", "is not REGISTRY/NAME"},
		{"not allowed", "registry.example.com/other/os@sha256:" + d1 + "\n", "", "is not in allowed_images"},
		{"a symlink", "->/etc/hostname", "", "is a symlink"},
		{"no allowed_images", osImage + "@sha256:" + d1 + "\n", "allowed_images = []\n", "allowed_images in"},
		{"a file name with a slash", osImage + "@sha256:" + d1 + "\n", "file = \"a/b\"\n", "Fix: give the name of a file at the top"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := newBootcHost(t, c.extra)
			files := map[string]string{"README.md": "x"}
			if c.name != "no file" {
				files["bootc-image"] = c.file
			}
			out, code := b.run("check", map[string]string{"PULLGATE_TREE": b.tree(files)})
			if code != 1 || !strings.Contains(out, c.want) {
				t.Fatalf("code %d, want 1 and %q:\n%s", code, c.want, out)
			}
		})
	}
}

func TestBootcCheckPassesAndNothingToApply(t *testing.T) {
	t.Parallel()
	b := newBootcHost(t, "")
	newT, oldT := b.tree(img(d2)), b.tree(img(d1))
	if out, code := b.run("check", map[string]string{"PULLGATE_TREE": newT}); code != 0 {
		t.Fatalf("first commit: code %d:\n%s", code, out)
	}
	if out, code := b.run("check", map[string]string{"PULLGATE_TREE": newT, "PULLGATE_OLD_TREE": oldT}); code != 0 {
		t.Fatalf("a new digest: code %d:\n%s", code, out)
	}
	same := b.tree(map[string]string{"bootc-image": osImage + "@sha256:" + d1, "README.md": "other"})
	if out, code := b.run("check", map[string]string{"PULLGATE_TREE": same, "PULLGATE_OLD_TREE": oldT}); code != 3 || !strings.Contains(out, "did not change") {
		t.Fatalf("the same image: code %d, want 3:\n%s", code, out)
	}
	// After a failed apply the same image is asked again.
	if out, code := b.run("check", map[string]string{"PULLGATE_TREE": same, "PULLGATE_OLD_TREE": oldT, "PULLGATE_FAILED_SHA": sha2}); code != 0 {
		t.Fatalf("after a failure: code %d:\n%s", code, out)
	}
	// check never calls bootc: the check user has no root.
	if strings.Contains(b.dockerLog(), "bootc") {
		t.Fatalf("check called bootc:\n%s", b.dockerLog())
	}
}

func TestBootcSummary(t *testing.T) {
	t.Parallel()
	b := newBootcHost(t, "allowed_images = [\""+osImage+"\", \"registry.example.com/example-org/other-os\"]\n")
	out, code := b.run("summary", map[string]string{"PULLGATE_TREE": b.tree(img(d2)), "PULLGATE_OLD_TREE": b.tree(img(d1))})
	if code != 0 || !strings.Contains(out, "digest: sha256:"+d1+" → sha256:"+d2) || strings.Contains(out, "WARN: ") ||
		!strings.Contains(out, "Apply stages the image. The host then reboots. pullgate reports after the boot.") {
		t.Fatalf("code %d:\n%s", code, out)
	}
	other := b.tree(map[string]string{"bootc-image": "registry.example.com/example-org/other-os@sha256:" + d2})
	out, code = b.run("summary", map[string]string{"PULLGATE_TREE": other, "PULLGATE_OLD_TREE": b.tree(img(d1))})
	if code != 0 || !strings.HasPrefix(out, "WARN: the image name changes: "+osImage+" → registry.example.com/example-org/other-os\n") {
		t.Fatalf("a new name: code %d:\n%s", code, out)
	}
	// The old name is no longer allowed on the host: still shown, with the
	// warning.
	b2 := newBootcHost(t, "allowed_images = [\"registry.example.com/example-org/other-os\"]\n")
	out, code = b2.run("summary", map[string]string{"PULLGATE_TREE": b2.tree(map[string]string{"bootc-image": "registry.example.com/example-org/other-os@sha256:" + d2}), "PULLGATE_OLD_TREE": b2.tree(img(d1))})
	if code != 0 || !strings.HasPrefix(out, "WARN: the image name changes: "+osImage+" → ") || !strings.Contains(out, "digest: sha256:"+d1+" → sha256:"+d2) {
		t.Fatalf("an old name that is no longer allowed: code %d:\n%s", code, out)
	}
	out, code = b.run("summary", map[string]string{"PULLGATE_TREE": b.tree(img(d2))})
	if code != 0 || !strings.Contains(out, "digest: (none) → sha256:"+d2) {
		t.Fatalf("first commit: code %d:\n%s", code, out)
	}
}

func TestBootcApply(t *testing.T) {
	report := func(b *bhost) (string, map[string]string) {
		p := filepath.Join(b.base, "report")
		write(t, p, "", 0o600)
		return p, map[string]string{"PULLGATE_TREE": b.tree(img(d2)), "PULLGATE_OLD_TREE": b.tree(img(d1)), "PULLGATE_REPORT_FILE": p}
	}
	t.Run("stages and exits 10", func(t *testing.T) {
		b := newBootcHost(t, "")
		b.set("booted", osImage, d1)
		p, env := report(b)
		out, code := b.run("apply", env)
		if code != 10 || b.get("staged") != osImage+"@sha256:"+d2 {
			t.Fatalf("code %d, staged %q:\n%s", code, b.get("staged"), out)
		}
		if !strings.Contains(b.dockerLog(), "bootc switch --transport registry --enforce-container-sigpolicy -- "+osImage+"@sha256:"+d2) || strings.Contains(b.dockerLog(), "--apply") {
			t.Fatalf("calls:\n%s", b.dockerLog())
		}
		if r, _ := os.ReadFile(p); string(r) != "staged "+osImage+"@sha256:"+d2+"\n" {
			t.Fatalf("report: %q", r)
		}
	})
	t.Run("no sigpolicy", func(t *testing.T) {
		b := newBootcHost(t, "sigpolicy = false\n")
		b.set("booted", osImage, d1)
		_, env := report(b)
		if _, code := b.run("apply", env); code != 10 || strings.Contains(b.dockerLog(), "sigpolicy") {
			t.Fatalf("code %d:\n%s", code, b.dockerLog())
		}
	})
	t.Run("booted already", func(t *testing.T) {
		b := newBootcHost(t, "")
		b.set("booted", osImage, d2)
		_, env := report(b)
		out, code := b.run("apply", env)
		if code != 0 || strings.Contains(b.dockerLog(), "switch") || !strings.Contains(out, "is booted already") {
			t.Fatalf("code %d:\n%s\n%s", code, out, b.dockerLog())
		}
	})
	t.Run("a wrong staged image fails", func(t *testing.T) {
		b := newBootcHost(t, "")
		b.set("booted", osImage, d1)
		_, env := report(b)
		b.env["FAKE_SWITCH_WRONG"] = d3
		out, code := b.run("apply", env)
		if code != 1 || !strings.Contains(out, "the next boot is not "+osImage+"@sha256:"+d2) {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("a failed switch fails", func(t *testing.T) {
		b := newBootcHost(t, "")
		b.set("booted", osImage, d1)
		_, env := report(b)
		b.env["FAKE_SWITCH_FAIL"] = "1"
		out, code := b.run("apply", env)
		if code != 1 || !strings.Contains(out, "bootc switch to") || !strings.Contains(out, "pull failed: denied") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("the rules again as root", func(t *testing.T) {
		b := newBootcHost(t, "")
		b.set("booted", osImage, d1)
		tree := b.tree(map[string]string{"bootc-image": "registry.example.com/other/os@sha256:" + d2})
		out, code := b.run("apply", map[string]string{"PULLGATE_TREE": tree})
		if code != 1 || !strings.Contains(out, "is not in allowed_images") || strings.Contains(b.dockerLog(), "bootc status") || strings.Contains(b.dockerLog(), "bootc switch") {
			t.Fatalf("code %d:\n%s\n%s", code, out, b.dockerLog())
		}
	})
	t.Run("a multi-arch image", func(t *testing.T) {
		b := newBootcHost(t, "")
		b.set("booted", osImage, d1)
		_, env := report(b)
		b.env["FAKE_PLATFORM"] = strings.Repeat("e", 64)
		if out, code := b.run("apply", env); code != 10 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		// The reboot: the staged image is booted.
		b.set("booted", osImage, d2)
		b.set("staged", osImage, "")
		if out, code := b.run("health", map[string]string{"PULLGATE_TREE": env["PULLGATE_TREE"], "PULLGATE_AFTER_BOOT": "1"}); code != 0 {
			t.Fatalf("health: code %d:\n%s", code, out)
		}
	})
	t.Run("bootc's own update timer", func(t *testing.T) {
		b := newBootcHost(t, "")
		b.set("booted", osImage, d1)
		_, env := report(b)
		b.env["FAKE_UPDATE_TIMER"] = "enabled"
		out, code := b.run("apply", env)
		if code != 1 || !strings.Contains(out, "systemctl mask --now bootc-fetch-apply-updates.timer") || strings.Contains(b.dockerLog(), "switch") {
			t.Fatalf("code %d:\n%s", code, out)
		}
		b.env["FAKE_UPDATE_TIMER"] = "disabled"
		b.env["FAKE_UPDATE_ACTIVE"] = "active"
		if out, code := b.run("apply", env); code != 1 || !strings.Contains(out, "timer is active") {
			t.Fatalf("a disabled timer that still runs: code %d:\n%s", code, out)
		}
	})
	for what, entry := range map[string]string{
		"not from a registry": `{"image":{"image":{"image":"` + osImage + `@sha256:` + d2 + `","transport":"containers-storage"},"imageDigest":"sha256:` + d2 + `"}}`,
		"no image":            `{"image":null,"incompatible":true}`,
		"a sha512 digest":     `{"image":{"image":{"image":"` + osImage + `","transport":"registry"},"imageDigest":"sha512:` + d2 + d2 + `"}}`,
		"incompatible":        `{"image":{"image":{"image":"` + osImage + `@sha256:` + d2 + `","transport":"registry"},"imageDigest":"sha256:` + d2 + `"},"incompatible":true}`,
	} {
		t.Run("a staged deployment that the recipe cannot read: "+what, func(t *testing.T) {
			b := newBootcHost(t, "")
			b.set("booted", osImage, d2)
			write(t, filepath.Join(b.bootc, "staged.json"), entry, 0o644)
			_, env := report(b)
			if out, code := b.run("apply", env); code != 1 || !strings.Contains(out, "the next boot is not") {
				t.Fatalf("code %d:\n%s", code, out)
			}
			if out, code := b.run("health", map[string]string{"PULLGATE_TREE": env["PULLGATE_TREE"]}); code != 1 || !strings.Contains(out, "the next boot is another deployment") {
				t.Fatalf("health: code %d:\n%s", code, out)
			}
		})
	}
	t.Run("rollbackQueued is not a bool", func(t *testing.T) {
		b := newBootcHost(t, "")
		b.set("booted", osImage, d1)
		_, env := report(b)
		b.env["FAKE_QUEUED_RAW"] = `"false"`
		if out, code := b.run("apply", env); code != 1 || !strings.Contains(out, "has no rollbackQueued") || strings.Contains(b.dockerLog(), "switch") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("an unreadable booted deployment", func(t *testing.T) {
		b := newBootcHost(t, "")
		write(t, filepath.Join(b.bootc, "booted.json"), `{"image":{"image":{"image":"`+osImage+`@sha256:`+d2+`","transport":"containers-storage"},"imageDigest":"sha256:`+d2+`"}}`, 0o644)
		_, env := report(b)
		if out, code := b.run("health", map[string]string{"PULLGATE_TREE": env["PULLGATE_TREE"]}); code != 1 || !strings.Contains(out, "the boot loader fell back, or another image booted") {
			t.Fatalf("health: code %d:\n%s", code, out)
		}
		cmd := exec.Command(filepath.Join(b.recipe, "setup"), "--settings", b.settings)
		cmd.Env = []string{"PATH=" + sysPath, "PULLGATE_INSTANCE=example", "FAKE_LOG=" + b.log, "FAKE_BOOTC=" + b.bootc}
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "no booted image from a registry") {
			t.Fatalf("setup: %v:\n%s", err, out)
		}
	})
	t.Run("bootc's own update timer in an unknown state", func(t *testing.T) {
		b := newBootcHost(t, "")
		b.set("booted", osImage, d1)
		_, env := report(b)
		b.env["FAKE_UPDATE_TIMER"] = "generated"
		if out, code := b.run("apply", env); code != 1 || !strings.Contains(out, "is generated") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("bootc status fails", func(t *testing.T) {
		b := newBootcHost(t, "")
		_, env := report(b)
		b.env["FAKE_STATUS_FAIL"] = "1"
		if out, code := b.run("apply", env); code != 1 || !strings.Contains(out, "bootc status failed") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
}

// TestBootcRollback: in a rollback, apply uses bootc rollback when the
// old image is the rollback deployment (no download), with no report
// file; else it switches.
func TestBootcRollback(t *testing.T) {
	t.Parallel()
	old := map[string]string{"PULLGATE_TREE": "", "PULLGATE_OLD_TREE": "", "PULLGATE_ROLLBACK": "1", "PULLGATE_REPORT_FILE": ""}
	t.Run("bootc rollback", func(t *testing.T) {
		b := newBootcHost(t, "")
		b.set("booted", osImage, d2)
		b.set("rollback", osImage, d1)
		old["PULLGATE_TREE"], old["PULLGATE_OLD_TREE"] = b.tree(img(d1)), b.tree(img(d2))
		out, code := b.run("apply", old)
		if code != 10 || !strings.Contains(b.dockerLog(), "bootc rollback") || strings.Contains(b.dockerLog(), "switch") {
			t.Fatalf("code %d:\n%s\n%s", code, out, b.dockerLog())
		}
		// Queued already: a second apply does not swap it back.
		b.resetLogs()
		if _, code := b.run("apply", old); code != 10 || strings.Contains(b.dockerLog(), "bootc rollback") {
			t.Fatalf("a second rollback swapped the order back: code %d\n%s", code, b.dockerLog())
		}
	})
	t.Run("switch when the old image is not the rollback deployment", func(t *testing.T) {
		b := newBootcHost(t, "")
		b.set("booted", osImage, d2)
		b.set("rollback", osImage, d3)
		old["PULLGATE_TREE"], old["PULLGATE_OLD_TREE"] = b.tree(img(d1)), b.tree(img(d2))
		if out, code := b.run("apply", old); code != 10 || !strings.Contains(b.dockerLog(), "bootc switch") || b.get("staged") != osImage+"@sha256:"+d1 {
			t.Fatalf("code %d:\n%s\n%s", code, out, b.dockerLog())
		}
	})
	t.Run("the failed image is staged, the old one booted", func(t *testing.T) {
		// bootc switch stages the booted image again: one more reboot,
		// but the failed image is no longer the next boot.
		b := newBootcHost(t, "")
		b.set("booted", osImage, d1)
		b.set("staged", osImage, d2)
		old["PULLGATE_TREE"], old["PULLGATE_OLD_TREE"] = b.tree(img(d1)), b.tree(img(d2))
		out, code := b.run("apply", old)
		if code != 10 || b.get("staged") != osImage+"@sha256:"+d1 {
			t.Fatalf("the staged failed image must go: code %d, staged %q:\n%s", code, b.get("staged"), out)
		}
	})
	t.Run("the boot loader fell back: the old image is booted, the failed one queued", func(t *testing.T) {
		b := newBootcHost(t, "")
		b.set("booted", osImage, d1)
		b.set("rollback", osImage, d2)
		write(t, filepath.Join(b.bootc, "queued"), "", 0o644)
		old["PULLGATE_TREE"], old["PULLGATE_OLD_TREE"] = b.tree(img(d1)), b.tree(img(d2))
		out, code := b.run("apply", old)
		if code != 0 || !strings.Contains(b.dockerLog(), "bootc rollback") || fileExists(filepath.Join(b.bootc, "queued")) {
			t.Fatalf("the failed image must not stay the next boot: code %d:\n%s\n%s", code, out, b.dockerLog())
		}
	})
	t.Run("a queued rollback and a staged image", func(t *testing.T) {
		b := newBootcHost(t, "")
		b.set("booted", osImage, d2)
		b.set("rollback", osImage, d1)
		b.set("staged", osImage, d3)
		write(t, filepath.Join(b.bootc, "queued"), "", 0o644)
		old["PULLGATE_TREE"], old["PULLGATE_OLD_TREE"] = b.tree(img(d1)), b.tree(img(d2))
		out, code := b.run("apply", old)
		if code != 10 || strings.Contains(b.dockerLog(), "bootc rollback") || b.get("staged") != osImage+"@sha256:"+d1 {
			t.Fatalf("code %d:\n%s\n%s", code, out, b.dockerLog())
		}
	})
}

func TestBootcHealth(t *testing.T) {
	env := func(b *bhost, afterBoot bool) map[string]string {
		e := map[string]string{"PULLGATE_TREE": b.tree(img(d2))}
		if afterBoot {
			e["PULLGATE_AFTER_BOOT"] = "1"
		}
		return e
	}
	t.Run("after a boot with the right image", func(t *testing.T) {
		b := newBootcHost(t, "post_boot_units = [\"example-app.service\"]\n")
		b.set("booted", osImage, d2)
		if out, code := b.run("health", env(b, true)); code != 0 || !strings.Contains(b.dockerLog(), "systemctl is-system-running --wait") {
			t.Fatalf("code %d:\n%s\n%s", code, out, b.dockerLog())
		}
	})
	t.Run("a fallback image", func(t *testing.T) {
		b := newBootcHost(t, "")
		b.set("booted", osImage, d1)
		if out, code := b.run("health", env(b, true)); code != 1 || !strings.Contains(out, "the boot loader fell back, or another image booted") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("a degraded system", func(t *testing.T) {
		b := newBootcHost(t, "")
		b.set("booted", osImage, d2)
		b.env["FAKE_SYSTEM"] = "degraded"
		out, code := b.run("health", env(b, true))
		if code != 1 || !strings.Contains(out, "the system is \"degraded\", not running") || !strings.Contains(out, "example-app.service loaded failed") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("a unit that is not active", func(t *testing.T) {
		b := newBootcHost(t, "post_boot_units = [\"example-app.service\", \"example-db.service\"]\n")
		b.set("booted", osImage, d2)
		write(t, filepath.Join(b.base, "active", "example-db.service"), "activating\n", 0o644)
		if out, code := b.run("health", env(b, true)); code != 1 || !strings.Contains(out, "not active after 2 seconds: example-db.service:activating") {
			t.Fatalf("code %d:\n%s", code, out)
		}
		write(t, filepath.Join(b.base, "active", "example-db.service"), "failed\n", 0o644)
		if out, code := b.run("health", env(b, false)); code != 1 || !strings.Contains(out, "the unit example-db.service failed") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("health_timeout 0", func(t *testing.T) {
		b := newBootcHost(t, "health_timeout = 0\n")
		b.set("booted", osImage, d2)
		if out, code := b.run("health", env(b, true)); code != 1 || !strings.Contains(out, "Fix: set it to 1 or more seconds") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("no boot: no wait for the system", func(t *testing.T) {
		b := newBootcHost(t, "")
		b.set("booted", osImage, d2)
		b.env["FAKE_SYSTEM"] = "degraded"
		if out, code := b.run("health", env(b, false)); code != 0 || strings.Contains(b.dockerLog(), "is-system-running") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
}

func TestBootcSetup(t *testing.T) {
	t.Parallel()
	b := newBootcHost(t, "")
	run := func(env ...string) (string, int) {
		cmd := exec.Command(filepath.Join(b.recipe, "setup"), "--settings", b.settings)
		cmd.Env = append([]string{"PATH=" + sysPath, "PULLGATE_INSTANCE=example", "FAKE_LOG=" + b.log, "FAKE_BOOTC=" + b.bootc}, env...)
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
	if out, code := run(); code != 1 || !strings.Contains(out, "no booted image") {
		t.Fatalf("setup on a host with no bootc image: code %d:\n%s", code, out)
	}
	b.set("booted", osImage, d1)
	if out, code := run(); code != 0 || !strings.Contains(b.dockerLog(), "systemctl enable pullgate-boot@example.service") {
		t.Fatalf("setup: code %d:\n%s", code, out)
	}
	if out, code := run("FAKE_UPDATE_TIMER=enabled"); code != 1 || !strings.Contains(out, "systemctl mask --now bootc-fetch-apply-updates.timer") {
		t.Fatalf("setup with the update timer: code %d:\n%s", code, out)
	}
	if out, code := run("FAKE_ENABLE_FAIL=1"); code != 1 || !strings.Contains(out, "systemctl enable pullgate-boot@example.service failed") {
		t.Fatalf("setup with no boot unit: code %d:\n%s", code, out)
	}
}

func TestBootcFetch(t *testing.T) {
	t.Parallel()
	b := recipeTarball(t, "bootc")
	rel := recipetest.New(t)
	u := rel.Publish(version, "pullgate_"+version+"_recipe_bootc.tar.gz", b)
	var out bytes.Buffer
	f := &recipe.Fetcher{Dir: filepath.Join(testgit.PrivateDir(t), "recipes"), UID: uint32(os.Geteuid()), GH: rel.GH, Out: &out,
		Look: func(n string) (string, error) { return "/usr/bin/" + n, nil }}
	res, err := f.Fetch(context.Background(), u)
	if err != nil {
		t.Fatalf("fetch: %v\n%s", err, out.String())
	}
	tpl := must(os.ReadFile(filepath.Join(res.Dir, "bootc.toml.in")))
	filled := strings.NewReplacer("@NAME@", "example-os", "@HOST@", "example-host", "@REPO_URL@", "ssh://git@git.example.com/config-repo.git",
		"@BRANCH@", "main", "@RECIPE_DIR@", res.Dir).Replace(string(tpl))
	filled = "mode = \"ask\"\n" + strings.Replace(filled, "[repo]\n", "[repo]\ndeploy_key = \"/etc/pullgate/k\"\nknown_hosts = \"/etc/pullgate/h\"\n", 1)
	c, err := config.Parse("example-os.toml", "example-os", []byte(filled))
	if err != nil {
		t.Fatalf("the template is not a valid config: %v", err)
	}
	if len(c.Commands.Reboot) == 0 || c.OnFailure != config.OnFailureRollback {
		t.Fatalf("the template must set reboot and on_failure = \"rollback\": %+v", c.Commands)
	}
	for _, p := range []string{"check", "summary", "apply", "health", "setup", "lib/common.sh", "bootc.py", "bootc.sh", "settings.default.toml", "settings.schema"} {
		if _, err := os.Stat(filepath.Join(res.Dir, p)); err != nil {
			t.Fatal(err)
		}
	}
}
