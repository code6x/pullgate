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
	for _, bad := range []string{"test_server = \"yes\"", "telegram = true", "allow = [\"a\"]"} {
		write("[add]\n" + bad + "\n")
		if _, err := LoadListenerForUpdate(p, uid()); err == nil {
			t.Errorf("%q: accepted", bad)
		}
	}
}
