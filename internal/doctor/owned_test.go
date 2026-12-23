package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/owned"
)

func TestDoctorReportsOwnedDrift(t *testing.T) {
	for _, tc := range []struct {
		file, label string
		critical    bool
	}{
		{"listener.toml", "listener.toml", true},
		{"bot-token", "bot-token", true},
		{name + ".key", name + ".key", false},
		{name + ".known_hosts", name + ".known_hosts", false},
		{name + ".toml", name + ".toml mode", false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			f := newFix(t)
			entries := map[string]string{name + ".toml": config.ModeAsk}
			for _, file := range []string{name + ".key", name + ".known_hosts"} {
				f.write("etc/"+file, "test bytes\n", 0o600)
			}
			for _, file := range []string{"listener.toml", "bot-token", name + ".key", name + ".known_hosts"} {
				hashFile := owned.FileHash
				if file == "listener.toml" {
					hashFile = owned.ListenerFileHash
				}
				hash, err := hashFile(filepath.Join(f.o.ConfigDir, file), f.o.UID)
				if err != nil {
					t.Fatal(err)
				}
				entries[file] = hash
			}
			if err := owned.Save(f.o.StateDir, entries); err != nil {
				t.Fatal(err)
			}
			if f.run() != 0 || strings.Contains(f.out.String(), "bootstrap drift") {
				t.Fatalf("unchanged baseline should pass: %s", f.out.String())
			}
			b, err := os.ReadFile(filepath.Join(f.o.ConfigDir, tc.file))
			if err != nil {
				t.Fatal(err)
			}
			switch tc.file {
			case name + ".toml":
				b = append([]byte("mode = \"auto\"\n"), b...)
			case "listener.toml":
				b = []byte(strings.Replace(string(b), "owner_id = 42", "owner_id = 43", 1))
			}
			f.write("etc/"+tc.file, string(b)+"\n", 0o600)
			n := f.run()
			label := "note "
			if tc.critical {
				label = "PROBLEM "
			}
			found := false
			for line := range strings.SplitSeq(f.out.String(), "\n") {
				if strings.HasPrefix(line, label) && strings.Contains(line, tc.label+ownedFix) {
					found = true
				}
			}
			if named := strings.Contains(f.out.String(), "run pullgate listener accept"); named != (tc.file == "listener.toml") {
				t.Fatalf("the command that accepts an edit: named %v\n%s", named, f.out.String())
			}
			if !found || (n > 0) != tc.critical {
				t.Fatal("wrong drift report or exit status")
			}
			if strings.Contains(f.out.String(), token) ||
				(tc.file != name+".toml" && strings.Contains(f.out.String(), entries[tc.file])) {
				t.Fatal("drift report disclosed protected data")
			}
		})
	}
}

// The owner edits [updates] by hand (DESIGN.md section 15): that, and a
// comment, is not drift.
func TestDoctorAcceptsUpdatesEdit(t *testing.T) {
	f := newFix(t)
	path := filepath.Join(f.o.ConfigDir, "listener.toml")
	hash, err := owned.ListenerFileHash(path, f.o.UID)
	if err != nil {
		t.Fatal(err)
	}
	if err := owned.Save(f.o.StateDir, map[string]string{"listener.toml": hash}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f.write("etc/listener.toml", "# a comment\n"+string(b)+"check = false\n", 0o600)
	if f.run() != 0 || strings.Contains(f.out.String(), "bootstrap drift") {
		t.Fatalf("an [updates] edit was reported as drift: %s", f.out.String())
	}
}

// Before the first run there is no state directory, so no baseline.
func TestDoctorWithoutStateDir(t *testing.T) {
	f := newFix(t)
	if err := os.RemoveAll(f.o.StateDir); err != nil {
		t.Fatal(err)
	}
	f.run()
	if strings.Contains(f.out.String(), "bootstrap baseline") {
		t.Fatalf("a missing state directory was reported as a bad baseline: %s", f.out.String())
	}
}

func TestDoctorRejectsUnsafeBaseline(t *testing.T) {
	for _, kind := range []string{"symlink", "public", "invalid", "null", "public-dir"} {
		t.Run(kind, func(t *testing.T) {
			f := newFix(t)
			path := filepath.Join(f.o.StateDir, owned.Filename)
			switch kind {
			case "symlink":
				if err := os.Symlink(filepath.Join(f.o.ConfigDir, "bot-token"), path); err != nil {
					t.Fatal(err)
				}
			case "public":
				f.write("state/"+owned.Filename, "{}", 0o644)
			case "invalid":
				f.write("state/"+owned.Filename, "not JSON", 0o600)
			case "null":
				f.write("state/"+owned.Filename, "null", 0o600)
			case "public-dir":
				f.write("state/"+owned.Filename, "{}", 0o600)
				if err := os.Chmod(f.o.StateDir, 0o777); err != nil {
					t.Fatal(err)
				}
			}
			if f.run() < 1 || !strings.Contains(f.out.String(), "bootstrap baseline:") ||
				!strings.Contains(f.out.String(), "Fix:") || strings.Contains(f.out.String(), token) {
				t.Fatalf("unsafe baseline was not reported safely: %s", f.out.String())
			}
		})
	}
}
