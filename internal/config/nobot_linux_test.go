package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Only a plain instance in auto or off mode works on a host with no bot, and
// only when nothing of a bot is there (DESIGN.md section 13).
func TestNoBot(t *testing.T) {
	base := t.TempDir()
	dir, state := filepath.Join(base, "etc"), filepath.Join(base, "state")
	if err := errors.Join(os.Mkdir(dir, 0o700), os.Mkdir(state, 0o700)); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{ModeAuto, ModeOff} {
		c := &Instance{Name: "x", Mode: mode, ApprovalLevel: LevelChat, Drift: Drift{Reapply: ReapplyOff}}
		if err := c.NoBot(dir, state); err != nil {
			t.Errorf("a plain instance, mode %s: %v", mode, err)
		}
	}
	for want, change := range map[string]func(c *Instance){
		`mode = "ask"`:              func(c *Instance) { c.Mode = ModeAsk },
		`mode = "new"`:              func(c *Instance) { c.Mode = "new" },
		"approvers":                 func(c *Instance) { c.Approvers = &[]string{} },
		`approval_level = "signed"`: func(c *Instance) { c.ApprovalLevel = LevelSigned },
		"[config]":                  func(c *Instance) { c.Config = &HostConfig{} },
		"[instances]":               func(c *Instance) { c.Instances = &Instances{} },
		"[promotion]":               func(c *Instance) { c.Promotion = &Promotion{} },
		"[[sink]]":                  func(c *Instance) { c.Sinks = []Sink{{Name: "hooks"}} },
		"[github]":                  func(c *Instance) { c.Sinks = []Sink{{Name: "github", Legacy: true}} },
		`[drift] reapply = "ask"`:   func(c *Instance) { c.Drift.Reapply = ReapplyAsk },
	} {
		c := &Instance{Name: "x", Mode: ModeAuto}
		change(c)
		if err := c.NoBot(dir, state); err == nil || !strings.HasSuffix(err.Error(), "needs it for "+want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	// What a bot leaves, each alone: a link to nowhere counts too.
	for _, n := range []string{"etc/listener.toml", "etc/bot-token", "state-listener", "state/bootstrap-owned.json"} {
		p := filepath.Join(base, n)
		if err := os.Symlink(filepath.Join(base, "nowhere"), p); err != nil {
			t.Fatal(err)
		}
		if err := (&Instance{Name: "x", Mode: ModeAuto}).NoBot(dir, state); err == nil || !strings.Contains(err.Error(), p+" is there") {
			t.Errorf("%s: %v", n, err)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
}
