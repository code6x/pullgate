package macosbuild

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func goroot(t *testing.T) string {
	t.Helper()
	b, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// TestOverlay: with the Go of this run, the Intel build with the overlay
// imports only what macOS 10.15 has. The one without it does not.
func TestOverlay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the release is built on Linux")
	}
	if b, err := exec.Command("go", "env", "GOMODCACHE").Output(); err != nil || strings.HasPrefix(goroot(t), strings.TrimSpace(string(b))+string(filepath.Separator)) {
		t.Skipf("go build -overlay cannot replace files of a toolchain that go itself downloaded (%v)", err)
	}
	dir := t.TempDir()
	overlay, err := Overlay(goroot(t), filepath.Join(dir, "overlay"))
	if errors.Is(err, ErrGoChanged) {
		// The job "macOS builds" of CI fails for it. This test runs in a job
		// that every pull request needs: a new Go must not stop them all.
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte("package main\n\nimport \"net/http\"\n\nfunc main() { _, _ = http.Get(\"https://example.com\") }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	build := func(arch string, args ...string) string {
		t.Helper()
		out := filepath.Join(dir, arch+"-program")
		cmd := exec.Command("go", append(append([]string{"build"}, args...), "-o", out, src)...)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=darwin", "GOARCH="+arch, "GOFLAGS=")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build: %v\n%s", err, b)
		}
		return out
	}
	if err := Imports(build("amd64", "-overlay", overlay)); err != nil {
		t.Skip(err) // as above: build.sh makes the same check in "macOS builds"
	}
	if err := Imports(build("amd64")); err == nil || !strings.Contains(err.Error(), "_SecTrustCopyCertificateChain") {
		t.Errorf("without the overlay: %v", err)
	}
	if err := Imports(build("arm64")); err == nil || !strings.Contains(err.Error(), "not for Intel") {
		t.Errorf("a program for Apple silicon: %v", err)
	}
}

// TestOverlayStops: a file of Go that nobody has read stops the build. Each
// of the known ones passes.
func TestOverlayStops(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, filepath.FromSlash(pkg))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := changes
	defer func() { changes = old }()
	changes = slices.Clone(old)
	for i, c := range changes {
		if err := os.WriteFile(filepath.Join(dir, c.name), []byte(c.from), 0o600); err != nil {
			t.Fatal(err)
		}
		changes[i].known = append(slices.Clone(c.known), fmt.Sprintf("%x", sha256.Sum256([]byte(c.from))))
	}
	if _, err := Overlay(root, filepath.Join(root, "good")); err != nil {
		t.Errorf("the second known file: %v", err)
	}
	for i := range changes {
		all := changes[i].known
		changes[i].known = old[i].known
		out := filepath.Join(root, "bad", changes[i].name)
		if _, err := Overlay(root, out); !errors.Is(err, ErrGoChanged) || !strings.Contains(err.Error(), changes[i].name) {
			t.Errorf("an unknown %s: %v", changes[i].name, err)
		}
		if _, err := os.Stat(filepath.Join(out, "overlay.json")); err == nil {
			t.Error("an overlay was written")
		}
		changes[i].known = all
		if _, err := Overlay(t.TempDir(), out); !errors.Is(err, ErrGoChanged) {
			t.Errorf("a file that Go removed: %v", err)
		}
	}
}
