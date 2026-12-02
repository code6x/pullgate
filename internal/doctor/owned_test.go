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
				hash, err := owned.FileHash(filepath.Join(f.o.ConfigDir, file), f.o.UID)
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
			if tc.file == name+".toml" {
				b = append([]byte("mode = \"auto\"\n"), b...)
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

func TestDoctorRejectsUnsafeBaseline(t *testing.T) {
	for _, kind := range []string{"symlink", "public", "invalid"} {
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
			}
			if f.run() != 1 || !strings.Contains(f.out.String(), "bootstrap baseline:") ||
				!strings.Contains(f.out.String(), "Fix:") || strings.Contains(f.out.String(), token) {
				t.Fatal("unsafe baseline was not reported safely")
			}
		})
	}
}
