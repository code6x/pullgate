//go:build unix

package gate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestConfigChangedWhileWaiting: a start that read NAME.toml before a
// replace (pullgate add, DESIGN.md section 34) and got the lock after it
// does nothing with the old config: no question, no apply, and the tap
// stays in the inbox for the next start.
func TestConfigChangedWhileWaiting(t *testing.T) {
	f := newFixture(t, "", "")
	f.commit("one", "1", nil)
	ctx := context.Background()
	p := filepath.Join(f.cfg, f.name+".toml")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	other := []byte(strings.Replace(string(b), "[watch]", "# replaced\n[watch]", 1))
	if err := os.WriteFile(p, other, 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err := f.env.Run(ctx); err != nil || res != Busy {
		t.Fatalf("run: %s %v", res, err)
	}
	if st, err := f.env.Dir.Load(); err != nil || len(st.Questions) != 0 {
		t.Fatalf("the old config asked: %+v %v", st, err)
	}
	f.load()
	if res := f.run(); res != Sent {
		t.Fatalf("run with the new config: %s", res)
	}
	f.tap(f.ask().Code, "apply")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if res, err := f.env.Apply(ctx); err != nil || res != Busy {
		t.Fatalf("apply: %s %v", res, err)
	}
	if !f.env.Spool.HasInbox() {
		t.Fatal("the tap was taken")
	}
	if _, err := os.Stat(filepath.Join(f.ctrl, "log")); err == nil {
		t.Fatal("the apply of the old config ran")
	}
}
