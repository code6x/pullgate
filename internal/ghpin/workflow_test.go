package ghpin

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestWorkflow checks .github/workflows/gh-pin.yml: it runs only on
// schedule and workflow_dispatch, has only contents: read and
// issues: write, uses no secrets, and pins each action by its commit.
func TestWorkflow(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "gh-pin.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(string(data), "\n") {
		if s := strings.TrimSpace(l); s != "" && !strings.HasPrefix(s, "#") {
			lines = append(lines, l)
		}
	}
	text := strings.Join(lines, "\n")

	// Top-level keys and the triggers.
	block := func(key string) []string {
		var out []string
		in := false
		for _, l := range lines {
			if !strings.HasPrefix(l, " ") {
				in = l == key+":"
				continue
			}
			if in && strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "   ") {
				out = append(out, strings.TrimSpace(l))
			}
		}
		return out
	}
	if got := strings.Join(block("on"), ","); got != "schedule:,workflow_dispatch:" {
		t.Errorf("triggers %q, want only schedule and workflow_dispatch", got)
	}
	if got := strings.Join(block("permissions"), ","); got != "contents: read,issues: write" {
		t.Errorf("permissions %q, want contents: read and issues: write", got)
	}
	if strings.Count(text, "permissions:") != 1 {
		t.Error("a job sets its own permissions; keep only the top-level ones")
	}
	if strings.Contains(text, "secrets.") {
		t.Error("the workflow uses a secret")
	}
	if strings.Contains(text, "${{ github.event") {
		t.Error("the workflow puts event text into the workflow")
	}
	uses := regexp.MustCompile(`(?m)^\s*-?\s*uses:\s*(\S+)`).FindAllStringSubmatch(text, -1)
	if len(uses) == 0 {
		t.Fatal("no actions found")
	}
	pinned := regexp.MustCompile(`^[\w.-]+/[\w.-]+@[0-9a-f]{40}$`)
	for _, u := range uses {
		if !pinned.MatchString(u[1]) {
			t.Errorf("action %s is not pinned by a commit", u[1])
		}
	}
	if !strings.Contains(text, "persist-credentials: false") {
		t.Error("checkout keeps the token in .git")
	}
}
