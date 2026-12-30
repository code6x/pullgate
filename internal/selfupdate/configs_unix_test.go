//go:build unix

package selfupdate

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/testgit"
)

const (
	hostListener = `instances = ["config-repo"]

[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
secret_file = "/etc/pullgate/bot-token"
[channel.settings]
chat_id = 42

[[approver]]
name = "owner"
channel = "telegram"
id = "42"
update = true
`
	hostInstance = "[repo]\nurl = \"/srv/repo.git\"\nbranch = \"main\"\n[commands]\napply = [\"/usr/local/sbin/x\"]\n"
)

// TestCheckConfigs: the answer names the file, the key and the right form
// of the first config that this pullgate refuses, on one line.
func TestCheckConfigs(t *testing.T) {
	for _, tc := range []struct {
		name, file, text string
		mode             os.FileMode
		want             []string
	}{
		{"every config is good", "web.toml", hostInstance, 0o644, []string{"ok"}},
		{"an unknown key", "web.toml", hostInstance + "[wach]\npaths = []\n", 0o644, []string{"refused: ", "/web.toml", "wach", "Fix"}},
		{"not TOML", "web.toml", "[repo\n", 0o644, []string{"refused: ", "/web.toml"}},
		{"another user can write it", "web.toml", hostInstance, 0o666, []string{"refused: ", "/web.toml"}},
		{"a bad listener.toml", "listener.toml", hostListener + "[updates]\nchek = true\n", 0o644, []string{"refused: ", "/listener.toml", "chek"}},
		{"a bad plugins.toml", "plugins.toml", "nonsense = 1\n", 0o644, []string{"refused: ", "/plugins.toml", "nonsense"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := testgit.PrivateDir(t)
			write(t, filepath.Join(dir, "listener.toml"), hostListener, 0o644)
			write(t, filepath.Join(dir, "config-repo.toml"), hostInstance, 0o644)
			write(t, filepath.Join(dir, tc.file), tc.text, tc.mode)
			files := "listener.toml,config-repo.toml"
			if tc.file != "listener.toml" {
				files += "," + tc.file
			}
			got := answer(t, ConfigReader{UID: uint32(os.Geteuid())}, dir, files)
			for _, w := range tc.want {
				if !strings.Contains(got, w) || (w == "ok" && got != "ok") {
					t.Fatalf("the answer %q does not hold %q", got, w)
				}
			}
		})
	}
	t.Run("a file that is gone, and a name that is no config", func(t *testing.T) {
		dir := testgit.PrivateDir(t)
		for _, f := range []string{"gone.toml", "bot-token", "../x.toml", "gone.toml,bot-token"} {
			if got := answer(t, ConfigReader{UID: uint32(os.Geteuid())}, dir, f); !strings.HasPrefix(got, "refused: ") || strings.Contains(got, "(and 1 more)") != strings.Contains(f, ",") {
				t.Errorf("%s: %q", f, got)
			}
		}
	})
}

// TestGoodConfigs: only the configs that the installed pullgate reads
// count, so a config that it refuses already stops no update.
func TestGoodConfigs(t *testing.T) {
	dir := testgit.PrivateDir(t)
	r := ConfigReader{Dir: dir, UID: uint32(os.Geteuid())}
	if _, _, err := r.good(); err == nil || !strings.Contains(err.Error(), "Fix") {
		t.Fatalf("a folder with no config: %v", err)
	}
	for i := range 3 {
		write(t, filepath.Join(dir, fmt.Sprintf("web%d.toml", i)), hostInstance, 0o644)
	}
	write(t, filepath.Join(dir, "listener.toml"), hostListener, 0o644)
	write(t, filepath.Join(dir, "web1.toml"), "x = 1\n", 0o644)
	files, refused, err := r.good() // config-repo.toml, which listener.toml lists, is not there
	if err != nil || !slices.Equal(files, []string{"listener.toml", "web0.toml", "web2.toml"}) || len(refused) != 2 {
		t.Fatalf("%q, %v, %v", files, refused, err)
	}
}

// TestPluginsToml: on Linux plugins.toml is the plugin catalog. Windows and
// macOS have none: there it is an instance with the name plugins, and an
// update asks the new pullgate about it as about any instance.
func TestPluginsToml(t *testing.T) {
	defer func(v bool) { hasCatalog = v }(hasCatalog)
	const catalog = "[[plugin]]\nid = \"example.sinks/room\"\ntype = \"sink\"\npath = \"/usr/local/lib/room\"\nversion = \"1.0.0\"\nsha256 = \"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\nuser = \"room\"\n"
	for _, c := range []struct {
		what    string
		catalog bool
		text    string
		asked   bool   // the new pullgate is asked about it
		bad     string // the new pullgate refuses it, and names this
	}{
		{"an instance on Windows and macOS", false, hostInstance, true, ""},
		{"a key that only an older version takes", false, hostInstance + "[wach]\npaths = []\n", false, "wach"},
		{"a catalog on Windows and macOS", false, catalog, false, "/plugins.toml"},
		{"a catalog on Linux", true, catalog, true, ""},
		{"an instance on Linux", true, hostInstance, false, "/plugins.toml"},
	} {
		t.Run(c.what, func(t *testing.T) {
			hasCatalog = c.catalog
			dir := testgit.PrivateDir(t)
			write(t, filepath.Join(dir, "listener.toml"), hostListener, 0o644)
			write(t, filepath.Join(dir, "plugins.toml"), c.text, 0o644)
			u := &Updater{Cfg: &config.Listener{Path: filepath.Join(dir, "listener.toml")}, UID: uint32(os.Geteuid()), Log: slog.New(slog.DiscardHandler)}
			args, err := u.configArgs()
			if err != nil {
				t.Fatal(err)
			}
			want := "listener.toml"
			if c.asked {
				want += ",plugins.toml"
			}
			if got := args[len(args)-1]; got != want {
				t.Errorf("the new pullgate is asked about %q, want %q", got, want)
			}
			got := answer(t, ConfigReader{UID: uint32(os.Geteuid())}, dir, "plugins.toml")
			if (c.bad == "") != (got == "ok") || !strings.Contains(got, c.bad) {
				t.Errorf("the answer %q does not hold %q", got, c.bad)
			}
		})
	}
}

func write(t *testing.T, p, s string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

// TestCheckConfigsApprovers: an instance that nobody of listener.toml can
// approve is refused; without a listener.toml that can be read, that file is
// the error, not each instance.
func TestCheckConfigsApprovers(t *testing.T) {
	dir := testgit.PrivateDir(t)
	r := ConfigReader{UID: uint32(os.Geteuid())}
	write(t, filepath.Join(dir, "listener.toml"), hostListener, 0o644)
	write(t, filepath.Join(dir, "web.toml"), "approvers = [\"nobody\"]\n"+hostInstance, 0o644)
	if got := answer(t, r, dir, "listener.toml,web.toml"); !strings.HasPrefix(got, "refused: ") || !strings.Contains(got, "nobody") {
		t.Errorf("an approver that is not there: %q", got)
	}
	write(t, filepath.Join(dir, "listener.toml"), "x = 1\n", 0o644)
	if got := answer(t, r, dir, "listener.toml,web.toml"); !strings.Contains(got, "/listener.toml") || strings.Contains(got, "more)") {
		t.Errorf("a bad listener.toml: %q", got)
	}
}
