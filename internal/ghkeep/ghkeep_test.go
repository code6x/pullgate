//go:build linux

package ghkeep_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/ghkeep"
	"github.com/code6x/pullgate/internal/ghkeep/ghkeeptest"
	"github.com/code6x/pullgate/internal/testgit"
)

// The rule: the host's gh when it passes; else the kept pinned gh; a host
// gh that another user can change, or a link, stops; a kept copy that is a
// link, that another user can change, or whose file changed is not used
// and does not run.
func TestPick(t *testing.T) {
	good := ghkeeptest.Script("2.106.1", "")
	for _, tt := range []struct {
		name    string
		setup   func(t *testing.T, r ghkeep.Rule, marker string)
		kept    bool   // the kept gh is picked
		err     string // a part of the error; "" is no error
		badCopy bool
	}{
		{"a good host gh", func(t *testing.T, r ghkeep.Rule, _ string) {
			ghkeeptest.Host(t, r, good)
			ghkeeptest.Keep(t, r, good)
		}, false, "", false},
		{"no host gh", func(t *testing.T, r ghkeep.Rule, _ string) { ghkeeptest.Keep(t, r, good) }, true, "", false},
		{"a too old host gh", func(t *testing.T, r ghkeep.Rule, _ string) {
			ghkeeptest.Host(t, r, ghkeeptest.Script("2.45.0", ""))
			ghkeeptest.Keep(t, r, good)
		}, true, "", false},
		{"a host gh with no version", func(t *testing.T, r ghkeep.Rule, _ string) {
			ghkeeptest.Host(t, r, "#!/bin/sh\nexit 3\n")
			ghkeeptest.Keep(t, r, good)
		}, true, "", false},
		{"an unsafe host gh stops", func(t *testing.T, r ghkeep.Rule, m string) {
			ghkeeptest.Host(t, r, ghkeeptest.Script("2.106.1", "")+"touch "+m+"\n")
			ghkeeptest.Keep(t, r, good)
			if err := os.Chmod(r.HostGH, 0o777); err != nil {
				t.Fatal(err)
			}
		}, false, "the host's gh cannot be used", false},
		{"a host gh that is a link stops", func(t *testing.T, r ghkeep.Rule, _ string) {
			gh := ghkeeptest.Keep(t, r, good)
			if err := os.Symlink(gh, r.HostGH); err != nil {
				t.Fatal(err)
			}
		}, false, "the host's gh cannot be used", false},
		{"no kept copy", func(*testing.T, ghkeep.Rule, string) {}, false, "there is no kept copy of the pinned gh " + ghkeep.Version, false},
		{"a changed kept copy", func(t *testing.T, r ghkeep.Rule, m string) {
			gh := ghkeeptest.Keep(t, r, good)
			if err := os.WriteFile(gh, []byte(ghkeeptest.Script("2.106.1", "touch "+m)), 0o755); err != nil {
				t.Fatal(err)
			}
		}, false, "the file changed after it was kept", true},
		{"a kept copy that others can change", func(t *testing.T, r ghkeep.Rule, m string) {
			gh := ghkeeptest.Keep(t, r, ghkeeptest.Script("2.106.1", "touch "+m))
			if err := os.Chmod(gh, 0o777); err != nil {
				t.Fatal(err)
			}
		}, false, "which other users can change", true},
		{"a kept folder that others can change", func(t *testing.T, r ghkeep.Rule, m string) {
			ghkeeptest.Keep(t, r, ghkeeptest.Script("2.106.1", "touch "+m))
			if err := os.Chmod(filepath.Join(r.Dir, ghkeep.Version), 0o777); err != nil {
				t.Fatal(err)
			}
		}, false, "can be written by group or others", true},
		{"a kept gh that is a link", func(t *testing.T, r ghkeep.Rule, m string) {
			gh := ghkeeptest.Keep(t, r, ghkeeptest.Script("2.106.1", "touch "+m))
			other := filepath.Join(filepath.Dir(r.Dir), "other-gh")
			if err := os.Rename(gh, other); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, gh); err != nil {
				t.Fatal(err)
			}
		}, false, "not a regular file", true},
		{"a kept folder that is a link", func(t *testing.T, r ghkeep.Rule, m string) {
			ghkeeptest.Keep(t, r, ghkeeptest.Script("2.106.1", "touch "+m))
			dir := filepath.Join(r.Dir, ghkeep.Version)
			other := filepath.Join(filepath.Dir(r.Dir), "other")
			if err := os.Rename(dir, other); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, dir); err != nil {
				t.Fatal(err)
			}
		}, false, "is a symlink", true},
		{"a kept gh that is not a program", func(t *testing.T, r ghkeep.Rule, _ string) {
			gh := ghkeeptest.Keep(t, r, good)
			if err := os.Chmod(gh, 0o644); err != nil {
				t.Fatal(err)
			}
		}, false, "not a program", true},
		{"a record with more lines", func(t *testing.T, r ghkeep.Rule, _ string) {
			gh := ghkeeptest.Keep(t, r, good)
			sum := filepath.Join(filepath.Dir(gh), "gh.sha256")
			b, err := os.ReadFile(sum)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(sum, append(b, "more\n"...), 0o644); err != nil {
				t.Fatal(err)
			}
		}, false, "holds no SHA-256", true},
		{"a record with no newline", func(t *testing.T, r ghkeep.Rule, _ string) {
			gh := ghkeeptest.Keep(t, r, good)
			sum := filepath.Join(filepath.Dir(gh), "gh.sha256")
			b, err := os.ReadFile(sum)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(sum, b[:64], 0o644); err != nil {
				t.Fatal(err)
			}
		}, false, "holds no SHA-256", true},
		{"a bad record", func(t *testing.T, r ghkeep.Rule, _ string) {
			ghkeeptest.Keep(t, r, good)
			if err := os.WriteFile(filepath.Join(r.Dir, ghkeep.Version, "gh.sha256"), []byte("not a sum\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, false, "holds no SHA-256", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := testgit.PrivateDir(t)
			r := ghkeeptest.Rule(t, dir)
			marker := filepath.Join(dir, "ran")
			tt.setup(t, r, marker)
			c, err := r.Pick(t.Context())
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) || !strings.Contains(err.Error(), "Fix:") {
					t.Fatalf("Pick: %+v, %v; want an error with %q and a fix", c, err, tt.err)
				}
				if got := errors.Is(err, ghkeep.ErrBadCopy); got != tt.badCopy {
					t.Errorf("ErrBadCopy: %v, want %v", got, tt.badCopy)
				}
				if _, err := os.Stat(marker); err == nil {
					t.Error("a gh that fails a check ran")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := r.HostGH
			if tt.kept {
				want = r.KeptPath()
			}
			if c.Path != want || c.Kept != tt.kept {
				t.Errorf("picked %+v, want %s", c, want)
			}
		})
	}
}

// The version that ghkeep looks for is the pin of install.sh.
func TestVersionIsThePin(t *testing.T) {
	b, err := os.ReadFile("../../install.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "\ngh_version="+ghkeep.Version+"\n") {
		t.Errorf("install.sh does not pin gh %s; move ghkeep.Version with gh_version", ghkeep.Version)
	}
	if !strings.Contains(string(b), "\ngh_min_version="+ghkeep.MinVersion+"\n") {
		t.Errorf("install.sh has another gh_min_version than %s", ghkeep.MinVersion)
	}
	if !strings.Contains(string(b), "\ngh_keep_dir="+ghkeep.Dir+"\n") {
		t.Errorf("install.sh keeps gh in another folder than %s", ghkeep.Dir)
	}
}

func TestAtLeast(t *testing.T) {
	for _, tt := range []struct {
		have string
		ok   bool
	}{{"2.93.0", true}, {"2.102.0", true}, {"3.0.0", true}, {"2.92.9", false}, {"2.9.100", false}, {"x.y.z", false}, {"2.93", false}} {
		if got := ghkeep.AtLeast(tt.have, "2.93.0"); got != tt.ok {
			t.Errorf("AtLeast(%s) = %v", tt.have, got)
		}
	}
}

// After an update that moved the pin, the folder of this pin is missing:
// the newest other kept version, 2.93.0 or newer, is used after the same
// checks. One that fails a check stops, and an older one is not used.
func TestKeptAfterThePinMoved(t *testing.T) {
	good := ghkeeptest.Script("2.100.0", "")
	keepAs := func(t *testing.T, r ghkeep.Rule, v, script string) string {
		t.Helper()
		dir := filepath.Join(r.Dir, v)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		other := ghkeep.Rule{HostGH: r.HostGH, Dir: filepath.Join(filepath.Dir(r.Dir), "stage"), UID: r.UID}
		src := ghkeeptest.Keep(t, other, script)
		for _, n := range []string{"gh", "gh.sha256"} {
			if err := os.Rename(filepath.Join(filepath.Dir(src), n), filepath.Join(dir, n)); err != nil {
				t.Fatal(err)
			}
		}
		return filepath.Join(dir, "gh")
	}
	t.Run("the newest other version", func(t *testing.T) {
		r := ghkeeptest.Rule(t, testgit.PrivateDir(t))
		keepAs(t, r, "2.95.0", good)
		want := keepAs(t, r, "2.100.0", good)
		keepAs(t, r, "2.50.0", good)
		c, err := r.Pick(t.Context())
		if err != nil || c.Path != want || !strings.Contains(c.Why, "the pinned gh 2.100.0 that install.sh keeps") {
			t.Fatalf("Pick: %+v, %v; want %s", c, err, want)
		}
	})
	t.Run("a changed one stops", func(t *testing.T) {
		r := ghkeeptest.Rule(t, testgit.PrivateDir(t))
		gh := keepAs(t, r, "2.100.0", good)
		if err := os.WriteFile(gh, []byte(good+"# changed\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Pick(t.Context()); !errors.Is(err, ghkeep.ErrBadCopy) {
			t.Fatalf("Pick: %v, want ErrBadCopy", err)
		}
	})
	t.Run("too old", func(t *testing.T) {
		r := ghkeeptest.Rule(t, testgit.PrivateDir(t))
		keepAs(t, r, "2.50.0", good)
		if _, err := r.Pick(t.Context()); err == nil || !strings.Contains(err.Error(), "there is no kept copy") {
			t.Fatalf("Pick: %v, want no kept copy", err)
		}
	})
}

// A gh that a flag names in the kept folder is checked as a kept copy;
// another path passes.
func TestCheckIfKept(t *testing.T) {
	r := ghkeeptest.Rule(t, testgit.PrivateDir(t))
	gh := ghkeeptest.Keep(t, r, ghkeeptest.Script("2.102.0", ""))
	if err := r.CheckIfKept(gh); err != nil {
		t.Fatal(err)
	}
	if err := r.CheckIfKept("/opt/gh/bin/gh"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gh, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.CheckIfKept(gh); !errors.Is(err, ghkeep.ErrBadCopy) {
		t.Fatalf("a changed copy named by a flag: %v", err)
	}
}
