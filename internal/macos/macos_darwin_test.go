package macos

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

// TestPlist: macOS can read the file of a job, also with characters that
// XML uses.
func TestPlist(t *testing.T) {
	j := Job{Label: AgentLabel, Args: []string{"/Library/pullgate/bin/pullgate", "a<b&c"}, Log: "/x/log", Tmp: "/x/tmp", KeepAlive: true}
	for _, keep := range []bool{true, false} {
		j.KeepAlive = keep
		p := filepath.Join(t.TempDir(), "job.plist")
		if err := os.WriteFile(p, j.Plist(), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("/usr/bin/plutil", "-lint", p).CombinedOutput(); err != nil {
			t.Fatalf("plutil: %v: %s", err, out)
		}
		out, err := exec.Command("/usr/bin/plutil", "-convert", "json", "-o", "-", p).Output()
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{`"a<b&c"`, `"RunAtLoad":true`, `"TMPDIR"`} {
			if !bytes.Contains(out, []byte(want)) {
				t.Errorf("no %s in %s", want, out)
			}
		}
		if got := bytes.Contains(out, []byte(`"KeepAlive":true`)); got != keep {
			t.Errorf("KeepAlive %v in %s", got, out)
		}
	}
}

func TestCapLog(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agent.log")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	write := func(s string) {
		t.Helper()
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}
	write(strings.Repeat("a", 100))
	if err := CapLog(f, p, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p + ".1"); err == nil {
		t.Fatal("a log that is not too long was cut")
	}
	write("b")
	if err := CapLog(f, p, 100); err != nil {
		t.Fatal(err)
	}
	write("after")
	now, _ := os.ReadFile(p)
	old, _ := os.ReadFile(p + ".1")
	if string(now) != "after" || string(old) != strings.Repeat("a", 100)+"b" {
		t.Fatalf("now %q, old %d bytes", now, len(old))
	}
}

// TestEnsureUserRefuses: no user is made from a bad name, and root's
// name is not taken for a system user.
func TestEnsureUserRefuses(t *testing.T) {
	for _, n := range []string{"", "root", "_", "_a b", "_x/../root", "-x"} {
		if err := EnsureUser(context.Background(), n); err == nil {
			t.Errorf("%q was accepted", n)
		}
	}
	if err := checkUser("root"); err == nil {
		t.Error("root was accepted")
	}
	// daemon has the group daemon of its own; nobody's group is not
	// named as wanted when the user is another one.
	if u, err := user.Current(); err == nil && u.Uid != "0" {
		if err := checkUser(u.Username); err == nil {
			t.Errorf("%s, with a group that others share, was accepted", u.Username)
		}
	}
}

func TestFreeID(t *testing.T) {
	id, err := freeID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if id < minID || id > maxID {
		t.Fatalf("ID %d", id)
	}
}
