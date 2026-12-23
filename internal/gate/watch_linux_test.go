package gate

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWatchPatternThatMatchesNothing: an instance whose config has such a
// pattern goes on, warns for the paths that the owner meant, and says in
// the head of the question that the pattern is wrong.
func TestWatchPatternThatMatchesNothing(t *testing.T) {
	for _, p := range []string{"gate/", "./gate/**", "gate/[a", "../gate/"} {
		t.Run(strings.ReplaceAll(p, "/", "_"), func(t *testing.T) {
			f := newFixture(t, "", "")
			c := filepath.Join(f.cfg, name+".toml")
			b, err := os.ReadFile(c)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(c, []byte(strings.Replace(string(b), `"policy/**"`, fmt.Sprintf("%q", p), 1)), 0o600); err != nil {
				t.Fatal(err)
			}
			f.load()
			f.applyNew("one")
			more := map[string]string{"gate/a": "1", "gate/[a": "1"}
			for i := range 150 {
				more[fmt.Sprintf("docs/some/page-%03d.md", i)] = "x"
			}
			f.commit("x", "two", more)
			if r := f.run(); r != Sent {
				t.Fatal(r)
			}
			head := f.headOfAsk()
			for _, w := range []string{"⚠ Watched path changed: <code>gate/a</code>", "⚠ [watch] in the host config is wrong: <code>&#34;" + p + "&#34; can match no path"} {
				if !strings.Contains(head, w) {
					t.Errorf("no %q in the head:\n%s", w, head)
				}
			}
			var out strings.Builder
			if err := f.env.Status(&out, StatusFlags{}); err != nil || !strings.Contains(out.String(), "watch:") {
				t.Errorf("status: %v\n%s", err, out.String())
			}
		})
	}
	f := newFixture(t, "", "")
	f.applyNew("one")
	f.commit("x", "two", map[string]string{"policy/a": "1"})
	f.run()
	if head := f.headOfAsk(); strings.Contains(head, "[watch]") || !strings.Contains(head, "⚠ Watched path changed: <code>policy/a</code>") {
		t.Error(head)
	}
}
