package selfupdate

import (
	"bytes"
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
)

// answer runs CheckConfigs as an update does.
func answer(t *testing.T, r ConfigReader, dir, files string) string {
	t.Helper()
	var out bytes.Buffer
	if err := CheckConfigs([]string{"--config-dir", dir, "--files", files}, r, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "\n") != 1 {
		t.Fatalf("the answer is not one line: %q", out.String())
	}
	return strings.TrimSpace(out.String())
}

// TestCheckConfigsUsage: wrong arguments are an error, never "ok".
func TestCheckConfigsUsage(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{
		nil, {"--config-dir", dir}, {"--files", "listener.toml"}, {"--config-dir", "etc", "--files", "listener.toml"},
		{"--config-dir", dir, "--files", ""}, {"--config-dir", dir, "--files", "listener.toml", "more"}, {"--all"},
	} {
		var out bytes.Buffer
		if err := CheckConfigs(args, ConfigReader{}, &out); err == nil || !strings.Contains(err.Error(), "Fix") || out.Len() > 0 {
			t.Errorf("%q: %v, %q", args, err, out.String())
		}
	}
}

// TestCheckConfigsListener: the rules of the system for listener.toml
// count, and a long reason with odd characters stays one short line.
func TestCheckConfigsListener(t *testing.T) {
	dir := t.TempDir()
	r := ConfigReader{Listener: func(d string) (*config.Listener, error) {
		if d != dir {
			t.Errorf("the folder %q", d)
		}
		return nil, errors.New("listener.toml: a\nb\x1b[2J" + strings.Repeat("я", 2000))
	}}
	got := answer(t, r, dir, "listener.toml")
	if !strings.HasPrefix(got, "refused: listener.toml: a b?[2Jя") || len(got) > maxRefused+50 || !strings.HasSuffix(got, "я …") {
		t.Fatalf("%q", got)
	}
}

// TestPluginsTomlOfThisSystem: only Linux has a plugin catalog, and a
// catalog that is not there is an empty one. On the other systems
// plugins.toml is an instance, and one that is gone is refused.
func TestPluginsTomlOfThisSystem(t *testing.T) {
	r := ConfigReader{Listener: func(string) (*config.Listener, error) { return nil, errors.New("not here") }}
	got := answer(t, r, t.TempDir(), "plugins.toml")
	if (got == "ok") != (runtime.GOOS == "linux") {
		t.Fatalf("on %s: %q", runtime.GOOS, got)
	}
}
