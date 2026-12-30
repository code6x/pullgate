package verifygh

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/verify/verifytest"
	"github.com/code6x/pullgate/internal/winsecure"
)

// fakeGH is the fake gh of verifytest, in a folder of Program Files.
func fakeGH(t *testing.T, version string) (gh, dir string) {
	t.Helper()
	return verifytest.FakeGH(t, version)
}

// TestRefusesAGHUsersCanChange: a gh.exe that the group Users may change
// is refused, and it does not run.
func TestRefusesAGHUsersCanChange(t *testing.T) {
	gh, dir := fakeGH(t, MinGH)
	if out, err := exec.Command("icacls", gh, "/grant", "*S-1-5-32-545:(M)").CombinedOutput(); err != nil {
		t.Fatalf("icacls: %v: %s", err, out)
	}
	err := call(t, settingsOf(gh))
	if err == nil || !strings.Contains(err.Error(), "check system path") {
		t.Fatalf("err = %v, want a refusal of a gh that users can change", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "args")); err == nil {
		t.Fatal("a gh that users can change ran")
	}
}

// TestRefusesAGHInAUserFolder: a gh.exe in a folder of the user (not
// SYSTEM or Administrators) is refused.
func TestRefusesAGHInAUserFolder(t *testing.T) {
	gh, _ := fakeGH(t, MinGH)
	b, err := os.ReadFile(gh)
	if err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(t.TempDir(), "gh.exe")
	if err := os.WriteFile(mine, b, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := call(t, settingsOf(mine)); err == nil {
		t.Fatal("a gh in a folder of the user was used")
	}
}

// TestDefaultGH: without settings, verify-gh uses GitHub CLI in Program
// Files.
func TestDefaultGH(t *testing.T) {
	s, err := settings(nil)
	if err != nil || s.GH != "" {
		t.Fatalf("no settings give the gh %q (%v), want none", s.GH, err)
	}
	gh, err := defaultGH(t.Context())
	if err != nil || !strings.HasSuffix(gh, `\GitHub CLI\gh.exe`) || !filepath.IsAbs(gh) {
		t.Fatalf("the default gh is %q (%v)", gh, err)
	}
}

// TestHomeIsProtected: the home of gh is a new folder that only SYSTEM
// and Administrators can use.
func TestHomeIsProtected(t *testing.T) {
	home, err := makeHome()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(home) }()
	if err := winsecure.Check(home, true); err != nil {
		t.Fatalf("the home of gh: %v", err)
	}
}
