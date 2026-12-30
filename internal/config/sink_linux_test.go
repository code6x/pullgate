package config

import (
	"strings"
	"testing"
)

func TestSinkBlocks(t *testing.T) {
	ok := "\n[[sink]]\nname = \"hooks\"\nplugin = \"code6x.pullgate/sink-http\"\nsecret_file = \"/etc/pullgate/x.hooks-secret\"\n[sink.settings]\nurl = \"https://hooks.example.com/x\"\n"
	c, err := Load(write(t, good+ok, 0o600), "x", uid())
	if err != nil || len(c.Sinks) != 1 || c.Sinks[0].Settings["url"] != "https://hooks.example.com/x" {
		t.Fatalf("%+v %v", c.Sinks, err)
	}
	if c.Sinks[0].Summary {
		t.Fatal("the summary of an apply is off by default")
	}
	c, err = Load(write(t, good+strings.Replace(ok, "[sink.settings]", "summary = true\n[sink.settings]", 1), 0o600), "x", uid())
	if err != nil || !c.Sinks[0].Summary {
		t.Fatalf("summary = true: %+v %v", c, err)
	}
	cases := []struct{ name, block, want string }{
		{"name", strings.Replace(ok, `"hooks"`, `"Hooks!"`, 1), "not a sink name"},
		{"twice", ok + strings.Replace(ok, "secret_file", "# ", 1), "used twice"},
		{"short id", strings.Replace(ok, "code6x.pullgate/sink-http", "sink-http", 1), "not a full plugin ID"},
		{"relative secret", strings.Replace(ok, "/etc/pullgate/x.hooks-secret", "x.hooks-secret", 1), "clean absolute path"},
		{"big settings", ok + "big = \"" + strings.Repeat("x", MaxSinkSettings) + "\"\n", "at most 4096"},
		{"summary is not a bool", strings.Replace(ok, "[sink.settings]", "summary = \"yes\"\n[sink.settings]", 1), "summary"},
		{"unknown key", strings.Replace(ok, "secret_file", "token_file", 1), "unknown key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(write(t, good+tc.block, 0o600), "x", uid()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
		})
	}
	many := ""
	for i := range MaxSinks + 1 {
		many += strings.Replace(ok, `"hooks"`, `"hooks-`+string(rune('a'+i))+`"`, 1)
	}
	if _, err := Load(write(t, good+many, 0o600), "x", uid()); err == nil || !strings.Contains(err.Error(), "at most 8") {
		t.Fatal(err)
	}
	// Eight [[sink]] blocks and an old [github] block: the sink of the old
	// block does not count.
	eight := ""
	for i := range MaxSinks {
		eight += strings.Replace(ok, `"hooks"`, `"hooks-`+string(rune('a'+i))+`"`, 1)
	}
	gh := "\n[github]\nrepository = \"owner/config-repo\"\nenvironment = \"example-host\"\ntoken_file = \"/etc/pullgate/x.github-token\"\n"
	if c, err := Load(write(t, good+eight+gh, 0o600), "x", uid()); err != nil || len(c.Sinks) != MaxSinks+1 {
		t.Fatalf("eight sinks and the old block: %v", err)
	}
}
