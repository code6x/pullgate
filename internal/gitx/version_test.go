package gitx

import (
	"fmt"
	"strings"
	"testing"
)

// The version texts of real gits, and texts that say no version. A git
// that is too old, or whose version is not clear, is refused.
func TestParseVersion(t *testing.T) {
	if want := fmt.Sprintf("%d.%d", minMajor, minMinor); MinVersion != want {
		t.Fatalf("MinVersion is %s, but the check uses %s", MinVersion, want)
	}
	for _, c := range []struct{ out, want string }{
		{"git version 2.32.0\n", "2.32.0"},
		{"git version 2.32.7\n", "2.32.7"},
		{"git version 2.43.0\n", "2.43.0"},
		{"git version 2.56.1.windows.2\r\n", "2.56.1.windows.2"},
		{"git version 2.39.5 (Apple Git-154)\n", "2.39.5"},
		{"git version 2.33.0.rc1\n", "2.33.0.rc1"},
		{"git version 2.33.0-rc1\n", "2.33.0-rc1"},
		{"git version 2.32.GIT\n", "2.32.GIT"},
		{"git version 2.40.0.123.gabcdef0.dirty\n", "2.40.0.123.gabcdef0.dirty"},
		{"git version 2.100.0\n", "2.100.0"},
		{"git version 3.0.0\n", "3.0.0"},
		// A wrapper may add its own line after the one of git.
		{"git version 2.43.0\nhub version 2.14.2\n", "2.43.0"},
	} {
		got, err := parseVersion(c.out)
		if err != nil || got != c.want {
			t.Errorf("%q: %q %v, want %q", c.out, got, err, c.want)
		}
	}
	for _, c := range []struct{ out, want string }{
		{"git version 2.17.1\n", "git 2.17.1"},
		{"git version 2.25.1\n", "git 2.25.1"},
		{"git version 2.24.3 (Apple Git-128)\n", "git 2.24.3"},
		{"git version 2.31.8\n", "git 2.31.8"},
		{"git version 2.31.1.windows.1\n", "git 2.31.1.windows.1"},
		{"git version 1.99.0\n", "git 1.99.0"},
		{"git version 0.0\n", "git 0.0"},
		// Test versions of 2.32.0 came before 2.32.0, so they are older.
		{"git version 2.32.0.rc1\n", "git 2.32.0.rc1"},
		{"git version 2.32.0-rc0\n", "git 2.32.0-rc0"},
		{"git version 2.32.0.rc3.5.gabcdef0\n", "git 2.32.0.rc3.5.gabcdef0"},
	} {
		got, err := parseVersion(c.out)
		if err == nil || got != "" || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "too old") {
			t.Errorf("%q: %q %v, want a refusal that names %q", c.out, got, err, c.want)
		}
	}
	for _, out := range []string{
		"", "\n", "junk", "2.43.0", "git version", "git version \n", "git version 2", "git version two.32",
		"git version 2.\n", "git version .43", "git version -2.43.0", "git version 2.-43", "git version 2.43x",
		"git version v2.43.0", "git version 2,43", "git version 99999999999999999999.43",
		"warning: something\ngit version 2.43.0\n", "Git version 2.43.0", " git version 2.43.0", "xgit version 2.43.0",
	} {
		got, err := parseVersion(out)
		if err == nil || got != "" || !strings.Contains(err.Error(), "cannot be read") {
			t.Errorf("%q: %q %v, want a refusal", out, got, err)
		}
	}
	// A long text is cut, and shows no control character.
	_, err := parseVersion("\x1b[31m" + strings.Repeat("x", 5000))
	if err == nil || len(err.Error()) > 300 || strings.ContainsRune(err.Error(), 0x1b) {
		t.Errorf("a long junk text: %v", err)
	}
}
