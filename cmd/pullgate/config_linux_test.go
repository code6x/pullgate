package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigCheck(t *testing.T) {
	const example = "../../contrib/examples/host-folder/pullgate"
	run1 := func(args ...string) (int, string, string) {
		var out, errOut strings.Builder
		return run(append([]string{"config"}, args...), &out, &errOut), out.String(), errOut.String()
	}
	code, out, _ := run1("check", example)
	if code != 0 || !strings.Contains(out, "is good. Nothing was changed.") || !strings.Contains(out, "example-app.toml: mode ask, recipe example-org/example-recipe v1.2.3") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	d := t.TempDir()
	if err := os.CopyFS(d, os.DirFS(example)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "config-repo.toml"), []byte("mode = \"yes\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, _ = run1("check", d); code != 1 || !strings.Contains(out, "PROBLEM  config-repo.toml: mode") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if err := os.WriteFile(filepath.Join(d, "plugins.toml"), []byte("[[plugin]]\nid = \"example.tools/x\"\ntype = \"sink\"\npath = \"/usr/x\\n::notice::hi\\u001b[2J\"\nversion = \"1\"\nsha256 = \"x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, _ = run1("check", d); code != 1 || !strings.Contains(out, "plugins.toml") || strings.Contains(out, "\n::notice") || strings.Contains(out, "\x1b") {
		t.Fatalf("a value writes its own line: exit %d: %q", code, out)
	}
	if code, out, _ = run1("check", d+"/none"); code != 1 || !strings.Contains(out, "PROBLEM") {
		t.Fatalf("no folder: exit %d:\n%s", code, out)
	}
	for _, args := range [][]string{{}, {"check"}, {"check", "--x"}, {"apply", d}, {"check", d, d}, {"diff", d}, {"diff", d, "-x"}, {"diff", d, ""}} {
		if code, _, errOut := run1(args...); code != 64 || !strings.Contains(errOut, "pullgate config check DIR") {
			t.Fatalf("%v: exit %d: %s", args, code, errOut)
		}
	}
}

func TestConfigDiff(t *testing.T) {
	const example = "../../contrib/examples/host-folder/pullgate"
	d := t.TempDir()
	if err := os.CopyFS(d, os.DirFS(example)); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(d, "config-repo.toml")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	set := func(s string) {
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	diff := func(a, b string) (int, string) {
		var out, errOut strings.Builder
		return run([]string{"config", "diff", a, b}, &out, &errOut), out.String()
	}
	if code, out := diff(example, d); code != 0 || out != "0 change(s), 0 of them of the gate.\n" {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	set(strings.Replace(string(b), `mode = "ask"`, `mode = "auto"`, 1))
	if code, out := diff(example, d); code != 0 || out != "⚠ GATE config-repo.toml: mode: \"ask\" → \"auto\"\n1 change(s), 1 of them of the gate.\n" {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	// An output that is cut off is no good comparison.
	if full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0); err == nil {
		defer func() { _ = full.Close() }()
		var errOut strings.Builder
		if code := run([]string{"config", "diff", example, d}, full, &errOut); code != 1 || !strings.Contains(errOut.String(), "could not be written") {
			t.Fatalf("a full disk: exit %d: %s", code, errOut.String())
		}
	}
	set("mode = 1\n")
	for _, dirs := range [][2]string{{example, d}, {d, example}} {
		if code, out := diff(dirs[0], dirs[1]); code != 1 || !strings.Contains(out, "PROBLEM  config-repo.toml") || strings.Contains(out, "change(s)") {
			t.Fatalf("a bad folder: exit %d:\n%s", code, out)
		}
	}
}
