package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/code6x/pullgate/internal/testgit"
)

// TestAddTable: [add] of listener.toml (DESIGN.md section 34): off by
// default, and an unknown key or a wrong type refused.
func TestAddTable(t *testing.T) {
	d := testgit.PrivateDir(t)
	p := filepath.Join(d, "listener.toml")
	body := "owner_id = 1\nchat_id = 1\ninstances = [\"a\"]\n"
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body+s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("")
	c, err := LoadListenerForUpdate(p, uid())
	if err != nil || c.Add.TestServer {
		t.Fatalf("the default: %+v %v", c, err)
	}
	write("[add]\ntest_server = true\n")
	if c, err = LoadListenerForUpdate(p, uid()); err != nil || !c.Add.TestServer {
		t.Fatalf("set: %+v %v", c, err)
	}
	if c.Add.Telegram || c.Add.TelegramAllows("example-org/example-recipe", DefaultSignerWorkflow) {
		t.Fatal("the opt-in [add] telegram is off by default")
	}
	write("[add]\ntelegram = true\ntelegram_allow = [{ repo = \"example-org/example-recipe\" }, { repo = \"example-org/other\", signer_workflow = \".github/workflows/build.yaml\" }]\n")
	if c, err = LoadListenerForUpdate(p, uid()); err != nil || !c.Add.Telegram {
		t.Fatalf("the opt-in: %+v %v", c, err)
	}
	for _, tt := range []struct {
		slug, wf string
		want     bool
	}{
		{"example-org/example-recipe", DefaultSignerWorkflow, true},
		{"example-org/other", ".github/workflows/build.yaml", true},
		{"example-org/other", DefaultSignerWorkflow, false},
		{"Example-Org/example-recipe", DefaultSignerWorkflow, false},
		{"other-org/example-recipe", DefaultSignerWorkflow, false},
	} {
		if got := c.Add.TelegramAllows(tt.slug, tt.wf); got != tt.want {
			t.Errorf("TelegramAllows(%q, %q) = %v", tt.slug, tt.wf, got)
		}
	}
	for _, bad := range []string{
		"test_server = \"yes\"", "telegram = true", "allow = [\"a\"]", "telegram = \"yes\"",
		"telegram = true\ntelegram_allow = []",
		"telegram = true\ntelegram_allow = [{ repo = \"no-slash\" }]",
		"telegram = true\ntelegram_allow = [{ repo = \"a/b\", signer_workflow = \"release.yml\" }]",
		"telegram = true\ntelegram_allow = [{ repo = \"a/b\", ref = \"main\" }]",
	} {
		write("[add]\n" + bad + "\n")
		if _, err := LoadListenerForUpdate(p, uid()); err == nil {
			t.Errorf("%q: accepted", bad)
		}
	}
}
