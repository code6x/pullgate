package macosbuild

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
		t.Error(err)
	}
	if err := Imports(build("amd64")); err == nil || !strings.Contains(err.Error(), "_SecTrustCopyCertificateChain") {
		t.Errorf("without the overlay: %v", err)
	}
	if err := Imports(build("arm64")); err == nil || !strings.Contains(err.Error(), "not for Intel") {
		t.Errorf("a program for Apple silicon: %v", err)
	}
}

// TestOverlayStops: another file of Go stops the build.
func TestOverlayStops(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, filepath.FromSlash(pkg))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, c := range changes {
		b, err := os.ReadFile(filepath.Join(goroot(t), filepath.FromSlash(pkg), c.name))
		if err != nil {
			t.Fatal(err)
		}
		if c.name == "security.s" {
			b = append(b, '\n')
		}
		if err := os.WriteFile(filepath.Join(dir, c.name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(root, "overlay")
	if _, err := Overlay(root, out); err == nil || !strings.Contains(err.Error(), "security.s is not the file") {
		t.Errorf("a changed file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "overlay.json")); err == nil {
		t.Error("an overlay was written")
	}
}
