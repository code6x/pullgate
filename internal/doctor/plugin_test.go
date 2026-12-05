package doctor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/testgit"
)

func init() {
	plugin.Register("doctortest", plugin.Contract{Version: 1, Ops: map[string]plugin.Op{"send": {}}})
}

func TestPluginCatalog(t *testing.T) {
	f := newFix(t)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\necho '{\"id\":\"example.tools/doctor-one\",\"version\":\"1.0.0\",\"contract\":\"doctortest\",\"contract_version\":1,\"operations\":[\"describe\",\"send\"]}'\n"
	f.write("etc/doctor-one", body, 0o755)
	sum := sha256.Sum256([]byte(body))
	entry := "[[plugin]]\nid = \"example.tools/doctor-one\"\ntype = \"doctortest\"\npath = \"" + filepath.Join(f.base, "etc", "doctor-one") + "\"\nversion = \"1.0.0\"\nuser = \"" + me.Username + "\"\nsha256 = \""
	f.write("etc/"+plugin.File, entry+hex.EncodeToString(sum[:])+"\"\n", 0o644)
	if n := f.run(); n != 0 {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	if out := f.out.String(); !strings.Contains(out, "ok       plugin example.tools/doctor-one: ") || !strings.Contains(out, "version 1.0.0, doctortest contract 1") {
		t.Fatal(out)
	}
	// The builtin verifier is shown with its version; its gh is only a
	// note when it is missing.
	if out := f.out.String(); !strings.Contains(out, "verifier code6x.pullgate/verify-gh: builtin, version ") || !strings.Contains(out, "verifier contract 1: recipe fetch checks each recipe with it") {
		t.Fatal(out)
	}
	// A wrong SHA-256 is a problem, and the plugin does not run.
	f.write("etc/"+plugin.File, entry+strings.Repeat("0", 64)+"\"\n", 0o644)
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "PROBLEM  plugin example.tools/doctor-one: plugin example.tools/doctor-one: the SHA-256 of") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
	// A bad catalog is a problem.
	f.write("etc/"+plugin.File, "[[plugin]]\nid = \"short\"\n", 0o644)
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "PROBLEM  plugins: ") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
}

func TestBuiltinVerifierGH(t *testing.T) {
	f := newFix(t)
	old := verifierGH
	t.Cleanup(func() { verifierGH = old })
	verifierGH = filepath.Join(f.base, "no-gh")
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "a recipe fetch cannot use its gh") {
		t.Fatalf("a missing gh: %d problems:\n%s", n, f.out.String())
	}
	dir := testgit.PrivateDir(t)
	verifierGH = filepath.Join(dir, "gh")
	if err := os.WriteFile(verifierGH, []byte("#!/bin/sh\necho 'gh version 2.100.0 (2026-01-01)'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "recipe fetch checks each recipe with it, with gh "+verifierGH) {
		t.Fatalf("a good gh: %d problems:\n%s", n, f.out.String())
	}
	// Too old, or writable by others: a note, and no problem.
	if err := os.WriteFile(verifierGH, []byte("#!/bin/sh\necho 'gh version 2.0.0 (2020-01-01)'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "is not gh 2.93.0 or newer") {
		t.Fatalf("an old gh: %d problems:\n%s", n, f.out.String())
	}
	marker := filepath.Join(dir, "ran")
	if err := os.WriteFile(verifierGH, []byte("#!/bin/sh\ntouch "+marker+"\necho 'gh version 2.100.0 (2026-01-01)'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(verifierGH, 0o777); err != nil {
		t.Fatal(err)
	}
	if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "Fix: install it as a file of root") {
		t.Fatalf("a gh others can write: %d problems:\n%s", n, f.out.String())
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a gh that others can write was run")
	}
	// The public doctor (/doctor) never runs gh.
	if err := os.Chmod(verifierGH, 0o700); err != nil {
		t.Fatal(err)
	}
	if out := RunPublic(context.Background(), f.o); strings.Contains(out, "with gh") {
		t.Fatalf("public doctor: %s", out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the public doctor ran gh")
	}
}

// A gh that hangs does not hold doctor longer than its time limit.
func TestBuiltinVerifierGHHangs(t *testing.T) {
	f := newFix(t)
	oldGH, oldLimit := verifierGH, verifierGHLimit
	t.Cleanup(func() { verifierGH, verifierGHLimit = oldGH, oldLimit })
	verifierGH, verifierGHLimit = filepath.Join(testgit.PrivateDir(t), "gh"), 300*time.Millisecond
	if err := os.WriteFile(verifierGH, []byte("#!/bin/sh\nsleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	f.run()
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("doctor waited %s for a gh that hangs", d)
	}
	if !strings.Contains(f.out.String(), "a recipe fetch cannot use its gh") {
		t.Fatal(f.out.String())
	}
}

// The shipped verifier is shown also when the catalog replaces its entry
// or cannot be read: recipe fetch uses it from the binary.
func TestBuiltinVerifierWithoutTheCatalog(t *testing.T) {
	f := newFix(t)
	f.write("etc/"+plugin.File, "[[plugin]]\nid = \"short\"\n", 0o644)
	if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "verifier code6x.pullgate/verify-gh: builtin, version ") {
		t.Fatalf("%d problems:\n%s", n, f.out.String())
	}
}
