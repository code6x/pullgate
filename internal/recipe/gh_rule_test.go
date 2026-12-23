package recipe

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/ghkeep"
	"github.com/code6x/pullgate/internal/ghkeep/ghkeeptest"
	"github.com/code6x/pullgate/internal/recipe/recipetest"
	"github.com/code6x/pullgate/internal/testgit"
)

// A fetch with no --gh picks gh by the rule of install.sh (DESIGN.md
// section 19): the host's gh when it passes, else the kept pinned gh. The
// fake gh of recipetest checks the attestation of the fake release. An
// unsafe host gh stops the fetch, and no gh at all is a clear error with
// its fix; neither writes anything.
func TestFetchPicksGH(t *testing.T) {
	for _, tt := range []struct {
		name string
		host string // the host's gh: "" none, "good", "old", "unsafe"
		kept bool   // a kept copy of the pinned gh
		want string // "host" or "kept"; else a part of the error
	}{
		{"a good host gh", "good", true, "host"},
		{"no host gh", "", true, "kept"},
		{"a too old host gh", "old", true, "kept"},
		{"an unsafe host gh stops", "unsafe", true, "the host's gh cannot be used"},
		{"no kept copy", "", false, "there is no kept copy of the pinned gh"},
		{"a too old host gh and no kept copy", "old", false, "older than 2.93.0, and there is no kept copy"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rel := recipetest.New(t)
			u := rel.Publish("1.2.3", "example_1.2.3_recipe.tar.gz", tarball(t, good()))
			fake, err := os.ReadFile(rel.GH)
			if err != nil {
				t.Fatal(err)
			}
			base := testgit.PrivateDir(t)
			rule := ghkeeptest.Rule(t, base)
			marker := filepath.Join(base, "ran")
			switch tt.host {
			case "good":
				ghkeeptest.Host(t, rule, string(fake))
			case "old":
				ghkeeptest.Host(t, rule, ghkeeptest.Script("2.45.0", "touch "+marker))
			case "unsafe":
				ghkeeptest.Host(t, rule, string(fake)+"\ntouch "+marker+"\n")
				if err := os.Chmod(rule.HostGH, 0o777); err != nil {
					t.Fatal(err)
				}
			}
			if tt.kept {
				ghkeeptest.Keep(t, rule, string(fake))
			}
			var out strings.Builder
			f := &Fetcher{Dir: filepath.Join(testgit.PrivateDir(t), "recipes"), UID: uint32(os.Geteuid()), GHRule: rule, Out: &out,
				Look: func(n string) (string, error) {
					if n == "sh" {
						return "/bin/sh", nil
					}
					return "", errors.New("not found")
				}}
			_, err = f.Fetch(context.Background(), u)
			switch tt.want {
			case "host", "kept":
				if err != nil {
					t.Fatalf("fetch: %v\n%s", err, out.String())
				}
				want := map[string]string{"host": rule.HostGH, "kept": rule.KeptPath()}[tt.want]
				if f.GHPath() != want || !strings.Contains(out.String(), "Checking with ") || !strings.Contains(out.String(), want) {
					t.Errorf("checked with %s, want %s:\n%s", f.GHPath(), want, out.String())
				}
				if tt.want == "kept" && !strings.Contains(out.String(), "the pinned gh "+ghkeep.Version+" that install.sh keeps") {
					t.Errorf("the output does not say the kept gh is used:\n%s", out.String())
				}
			default:
				if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "Fix:") {
					t.Fatalf("fetch: %v; want an error with %q and a fix", err, tt.want)
				}
				if ents, _ := os.ReadDir(f.Dir); len(ents) != 0 {
					t.Errorf("written: %v", ents)
				}
				if _, err := os.Stat(marker); err == nil && tt.host == "unsafe" {
					t.Error("an unsafe host gh ran")
				}
			}
		})
	}
}
