//go:build unix

package config

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/message"
)

const watchBase = "[repo]\nurl = \"/srv/repo.git\"\nbranch = \"main\"\n[commands]\napply = [\"/usr/local/sbin/x\"]\n"

func watchConfig(ps ...string) []byte {
	q := make([]string, len(ps))
	for i, p := range ps {
		q[i] = fmt.Sprintf("%q", p)
	}
	return []byte(watchBase + "[watch]\npaths = [" + strings.Join(q, ", ") + "]\n")
}

// TestWatchPatternThatMatchesNothing: each such pattern is refused in a
// new config, with the right form; an existing config reads it as that
// form, which covers the path that its owner meant.
func TestWatchPatternThatMatchesNothing(t *testing.T) {
	for _, c := range []struct{ pattern, read, covers string }{
		{"gate/", "gate/**", "gate/a/b"},
		{"./gate/**", "gate/**", "gate/a"},
		{"./gate/a", "gate/a", "gate/a"},
		{"gate//a", "gate/a", "gate/a"},
		{"gate/./a", "gate/a", "gate/a"},
		{"gate/.", "gate/**", "gate/a"},
		{"gate/**/", "gate/**/**", "gate/a"},
		{"*/", "*/**", "gate/a"},
		{".", "**", "a"},
		{"./", "**", "a/b"},
		{"gate/[a", "gate/**", "gate/[a"},
		{"gate/[a/b", "gate/**", "gate/[a/b"},
		{"[gate/a]", "**", "gate/a"},
		{"gate/a\\", "gate/**", "gate/a"},
		{"gate/../policy/**", "policy/**", "policy/a"},
		{"../gate/**", "gate/**", "gate/a"},
		{"gate/**/../a", "**", "gate/x/a"},
		{"gate/..", "**", "gate/a"},
		{"gate/[z-a]*", "gate/**", "gate/a"},
		{"gate/a[^\x01-\U0010ffff]", "gate/**", "gate/a"},
		{"gate/\\../a", "gate/**", "gate/a"},
		{"gate/[.]/policy", "gate/**", "gate/policy"},
		{"gate/[.][.-.]/a", "gate/**", "gate/a"},
		{"gate/a\x00", "gate/**", "gate/a"},
	} {
		_, err := Parse("/etc/pullgate/x.toml", "x", watchConfig("ok.toml", c.pattern))
		if err == nil || !strings.Contains(err.Error(), "[watch] paths") || !strings.Contains(err.Error(), fmt.Sprintf("Fix: use %q", c.read)) {
			t.Errorf("%q in a new config: %v", c.pattern, err)
		}
		cfg, err := Load(write(t, string(watchConfig("ok.toml", c.pattern)), 0o600), "x", uid())
		if err != nil {
			t.Errorf("%q in an existing config: %v", c.pattern, err)
			continue
		}
		if got := cfg.Watch.Patterns(); !slices.Equal(got, []string{"ok.toml", c.read}) {
			t.Errorf("%q is read as %q, want %q", c.pattern, got[1], c.read)
		}
		if !message.Match(c.read, c.covers) {
			t.Errorf("%q does not match %q", c.read, c.covers)
		}
		if _, ok := readPattern(c.read); !ok {
			t.Errorf("the right form %q is not well formed", c.read)
		}
		if p := cfg.Watch.Problems(); len(p) != 1 || p[0] != (WatchProblem{c.pattern, c.read}) || !strings.Contains(cfg.Watch.ProblemText(), fmt.Sprintf("%q", c.pattern)) {
			t.Errorf("%q: problems %v, text %q", c.pattern, p, cfg.Watch.ProblemText())
		}
	}
	for _, p := range []string{"gate/[a-c]*", "gate/[^a-z]", `gate/[\]\-]\[x`, "gate/[z-ab]", "gate/[^\x00-\x1f]*", "gate/[.]*", "gate/[.a]", "gate/[.][.][.]", "gate/?", "gate/[.]gate", "gate/[^/x]"} {
		if r, ok := readPattern(p); p != "gate/[^/x]" && (!ok || r != p) {
			t.Errorf("the good pattern %q is read as %q", p, r)
		} else if p == "gate/[^/x]" && ok { // "/" splits the class, so it is broken
			t.Errorf("%q is taken as good", p)
		}
	}
	for _, p := range []string{"", "/gate/**", "/"} {
		if _, err := Load(write(t, string(watchConfig(p)), 0o600), "x", uid()); err == nil {
			t.Errorf("%q is accepted", p)
		}
	}
	w := Watch{Paths: []string{"a/", "b/", "c/"}}
	if s := w.ProblemText(); !strings.Contains(s, `"a/"`) || !strings.HasSuffix(s, "(and 2 more)") {
		t.Errorf("text %q", s)
	}
}

// TestGoodWatchPatterns: the forms of the docs, the examples and the
// recipes are taken as they are.
func TestGoodWatchPatterns(t *testing.T) {
	good := []string{"policy/**", "*.toml", "policy.toml", "**", "**/*", "gate", "ansible.cfg", "library/**", "**/*_plugins/**", "requirements.yml",
		"migrations/**", "bootc-image", "roles/pullgate/**", "**/sudoers*", "compose.yaml", "compose.*.yaml", ".env", ".github/**",
		"*.container", "**/kustomization.yaml", "a/[b-d]?.toml", "a..b/...", "\\[x\\]"}
	c, err := Parse("/etc/pullgate/x.toml", "x", watchConfig(good...))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.Watch.Patterns(), good) || c.Watch.Problems() != nil || c.Watch.ProblemText() != "" {
		t.Fatalf("%q %v", c.Watch.Patterns(), c.Watch.Problems())
	}
}
