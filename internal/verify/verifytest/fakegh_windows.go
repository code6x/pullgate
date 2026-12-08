package verifytest

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"golang.org/x/sys/windows"
)

var (
	buildOnce sync.Once
	built     string
	buildErr  error
)

// FakeGH puts the fake gh of ./fakegh, as gh.exe with the version, into
// a new folder in Program Files, as GitHub CLI for all users is: only
// SYSTEM, Administrators and TrustedInstaller can change it. It returns
// the path of gh.exe and its folder, where the fake writes "args" and
// "env". The folder is removed at the end of the test. It needs an
// elevated test (the Windows CI job); else the test is skipped, or fails
// when CI is set.
func FakeGH(t *testing.T, version string) (gh, dir string) {
	t.Helper()
	buildOnce.Do(func() {
		out, err := os.MkdirTemp("", "pullgate-fakegh-")
		if err != nil {
			buildErr = err
			return
		}
		_, here, _, _ := runtime.Caller(0)
		built = filepath.Join(out, "gh.exe")
		cmd := exec.Command("go", "build", "-o", built, ".")
		cmd.Dir = filepath.Join(filepath.Dir(here), "fakegh")
		if b, err := cmd.CombinedOutput(); err != nil {
			buildErr = &buildError{err: err, out: string(b)}
		}
	})
	if buildErr != nil {
		t.Fatalf("cannot build the fake gh: %v", buildErr)
	}
	pf, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		t.Fatal(err)
	}
	var r [8]byte
	_, _ = rand.Read(r[:])
	dir = filepath.Join(pf, "pullgate-test-"+hex.EncodeToString(r[:]))
	if err := os.Mkdir(dir, 0o755); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("CI is set, so this test must run elevated, but: %v", err)
		}
		t.Skipf("the test needs an elevated prompt to write to Program Files: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	gh = filepath.Join(dir, "gh.exe")
	b, err := os.ReadFile(built)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gh, b, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "version"), []byte(version+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return gh, dir
}

type buildError struct {
	err error
	out string
}

func (e *buildError) Error() string { return e.err.Error() + ": " + e.out }
