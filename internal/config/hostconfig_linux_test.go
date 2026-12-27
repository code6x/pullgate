package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config/configtest"
	"github.com/code6x/pullgate/internal/testgit"
)

const configExample = "testdata/host-config.toml"

// TestConfigInstance: the example loads, and a config instance that could
// apply without a full question is a config error (DESIGN.md section 38).
func TestConfigInstance(t *testing.T) {
	t.Cleanup(configtest.ConfigInstance())
	b, err := os.ReadFile(configExample)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse("/etc/pullgate/host-config.toml", "host-config", b)
	if err != nil {
		t.Fatal(err)
	}
	if c.Config == nil || len(c.Config.AllowAuto)+len(c.Config.AllowEmptyWatch) != 0 || c.Config.AllowHostCheckOff {
		t.Fatalf("the example allows something: %+v", c.Config)
	}
	for name, r := range map[string][3]string{
		"auto":                {`mode = "ask"`, `mode = "auto"`, "always asks"},
		"rollback":            {`on_failure = "pause"`, `on_failure = "rollback"`, "on_failure"},
		"no dir":              {`dir = "pullgate"`, ``, "[repo] dir"},
		"summary not needed":  {`summary_required = true`, ``, "summary_required"},
		"no summary":          {`summary = ["/usr/local/bin/pullgate", "host-config", "summary"]`, ``, "summary"},
		"another check":       {`"host-config", "check"]`, `"host-config", "summary"]`, "[commands] check"},
		"a check that is not": {`check = ["/usr/local/bin/pullgate", "host-config", "check"]`, `check = ["/usr/bin/true"]`, "[commands] check"},
		"another program":     {`health = ["/usr/local/bin/pullgate"`, `health = ["/usr/local/bin/other"`, "must be one program"},
		"one argument more":   {`"host-config", "apply"]`, `"host-config", "apply", "--force"]`, "[commands] apply"},
		"a drift command":     {`check_user =`, "drift = [\"/usr/bin/true\"]\ncheck_user =", "no drift"},
		"its own name":        {`allow_auto = []`, `allow_auto = ["host-config"]`, "allow_auto"},
		"a bad name":          {`allow_empty_watch = []`, `allow_empty_watch = ["*"]`, "allow_empty_watch"},
		"an older commit":     {"[config]", "[limits]\nallow_older = true\n[config]", "allow_older"},
		"a manager too":       {"[config]", "[instances]\nallow = [{ repo = \"example-org/example-recipe\" }]\n[config]", ""},
		"an unknown key":      {"[config]", "[config]\nallow_all = true", "allow_all"},
	} {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(string(b), r[0]) {
				t.Fatalf("the example has no %q", r[0])
			}
			_, err := Parse("/etc/pullgate/host-config.toml", "host-config", []byte(strings.Replace(string(b), r[0], r[1], 1)))
			if err == nil || !strings.Contains(err.Error(), r[2]) {
				t.Fatalf("got %v, want %q", err, r[2])
			}
		})
	}
}

// TestConfigInstanceIsNotLoaded: Load, which root and the listener use,
// refuses the example too.
func TestConfigInstanceIsNotLoaded(t *testing.T) {
	b, err := os.ReadFile(configExample)
	if err != nil {
		t.Fatal(err)
	}
	d := testgit.PrivateDir(t)
	if err := os.WriteFile(filepath.Join(d, "host-config.toml"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(d, "host-config", uint32(os.Geteuid()))
	if c != nil || err == nil || !strings.Contains(err.Error(), "not in this version of pullgate") {
		t.Fatalf("got %+v, %v", c, err)
	}
}

// TestConfigInstanceApprovers: only approvers with update = true.
func TestConfigInstanceApprovers(t *testing.T) {
	t.Cleanup(configtest.ConfigInstance())
	b, err := os.ReadFile(configExample)
	if err != nil {
		t.Fatal(err)
	}
	l, err := loadL(t, newForm)
	if err != nil {
		t.Fatal(err)
	}
	inst := func(top string) *Instance {
		c, err := Parse("/etc/pullgate/host-config.toml", "host-config", []byte(top+string(b)))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if _, err := ApprovalFor(inst(""), l); err == nil || !strings.Contains(err.Error(), "helper") || !strings.Contains(err.Error(), "update = true") {
		t.Fatalf("the helper has no update = true: %v", err)
	}
	if _, err := ApprovalFor(inst("approvers = [\"helper\"]\n"), l); err == nil {
		t.Fatal("the helper alone")
	}
	a, err := ApprovalFor(inst("approvers = [\"owner\"]\n"), l)
	if err != nil || a == nil {
		t.Fatalf("the owner: %v", err)
	}
}
