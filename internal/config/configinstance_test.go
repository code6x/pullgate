package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const switchTag = "pullgate_config_instance" // configinstance_tag.go

// TestConfigInstanceIsOff: a normal build refuses [config] on every system,
// however the file writes it, before any other rule, and says what to do.
func TestConfigInstanceIsOff(t *testing.T) {
	b, err := os.ReadFile("testdata/host-config.toml")
	if err != nil {
		t.Fatal(err)
	}
	const repo = "[repo]\nurl = \"git@github.com:example-org/host-repo.git\"\n"
	for name, text := range map[string]string{
		"the example":    string(b),
		"an empty block": repo + "[config]\n",
		"inline":         "config = {}\n" + repo,
		"a dotted key":   "config.allow_auto = [\"example-app\"]\n" + repo,
		"and mode auto":  "mode = \"auto\"\n" + repo + "[config]\n",
	} {
		_, err := Parse("/etc/pullgate/host-config.toml", "host-config", []byte(text))
		if err == nil {
			t.Errorf("%s: it is taken", name)
			continue
		}
		for _, want := range []string{"/etc/pullgate/host-config.toml", "[config]", "not in this version of pullgate", "Fix: remove the [config] block", "by hand as root", "pullgate bootstrap"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: want %q in: %v", name, want, err)
			}
		}
	}
	if err := HostConfigOff(); err == nil {
		t.Error("the commands of the config instance are on")
	}
}

// TestOnlyTestsSwitchTheConfigInstanceOn: no program imports configtest, and
// the build tag is only in its own file and in the end-to-end test: not in a
// workflow, a build script or an installer.
func TestOnlyTestsSwitchTheConfigInstanceOn(t *testing.T) {
	root := filepath.Join("..", "..")
	var tag, imports []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return fs.SkipDir
		}
		if !d.Type().IsRegular() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if slices.Contains(b, 0) {
			return nil // a program that somebody built here, such as config.test: no source
		}
		if strings.Contains(string(b), switchTag) {
			tag = append(tag, rel)
		}
		if strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go") && strings.Contains(string(b), `internal/config/configtest"`) {
			imports = append(imports, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(tag)
	if want := []string{"internal/config/configinstance_tag.go", "internal/config/configinstance_test.go", "internal/config/internal/onoff/onoff.go", "test/e2e/hostconfig_test.go"}; !slices.Equal(tag, want) {
		t.Errorf("the build tag is in %q, want %q", tag, want)
	}
	if len(imports) != 0 {
		t.Errorf("configtest is only for tests, but these import it: %q", imports)
	}
}
