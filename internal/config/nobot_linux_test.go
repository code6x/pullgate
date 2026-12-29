package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Only a plain instance in auto or off mode works on a host with no bot, and
// only when nothing of a bot is there (DESIGN.md section 13).
func TestNoBot(t *testing.T) {
	dir := t.TempDir()
	for _, mode := range []string{ModeAuto, ModeOff} {
		c := &Instance{Name: "x", Mode: mode, ApprovalLevel: LevelChat, Drift: Drift{Reapply: ReapplyOff}}
		if err := c.NoBot(dir); err != nil {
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
		if err := c.NoBot(dir); err == nil || !strings.HasSuffix(err.Error(), "needs it for "+want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	for _, n := range []string{"listener.toml", "bot-token"} {
		p := filepath.Join(dir, n)
		if err := os.Symlink(filepath.Join(dir, "nowhere"), p); err != nil {
			t.Fatal(err)
		}
		if err := (&Instance{Name: "x", Mode: ModeAuto}).NoBot(dir); err == nil || !strings.Contains(err.Error(), n+" is there") {
			t.Errorf("%s is a link to nowhere: %v", n, err)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
}
