package hostconfig

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tap applies the folder as a commit, after a tap on a question that shows all
// of it, and runs health. It returns why nothing was applied, or "".
func (h *host) tap() string {
	h.t.Helper()
	es, err := os.ReadDir(h.tree)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, e := range es {
		if err := os.Remove(filepath.Join(h.tree, e.Name())); err != nil {
			h.t.Fatal(err)
		}
	}
	h.commit()
	p, _ := h.decide()
	token := h.view().Hash() + "-"
	if p != nil {
		token = Token(h.view().Hash(), p.Lines)
	}
	h.env = map[string]string{"PULLGATE_TREE": h.tree, "PULLGATE_SHA": sha, "PULLGATE_INSTANCE": own, "PULLGATE_CONFIG_SHA256": token}
	h.out.Reset()
	if n := h.cmd().Apply(context.Background()); n != ExitOK {
		return h.out.String()
	}
	if n := h.cmd().Health(context.Background()); n != ExitOK {
		h.t.Fatalf("health: exit %d\n%s", n, h.out.String())
	}
	return ""
}

// TestUserOfASecret: the user of a plugin owns the secret file of its sink,
// and this file stays on the host when the sink and the plugin go. So no
// commit, and no row of commits, gives such a user another program: not as the
// user of a check, not as the user of another plugin.
func TestUserOfASecret(t *testing.T) {
	t.Parallel()
	const user = "pullgate-check-old" // a name that a check may have
	as := strings.NewReplacer("example-sink", user)
	withSink := func(h *host) {
		h.t.Helper()
		withPlugins(h, as.Replace(ownPlugin))
		h.both("config-repo.toml", "", ownSinkText+"secret_file = \""+h.Etc+"/example-secret\"\n")
	}
	noSink := func(h *host) {
		h.edit("config-repo.toml", ownSinkText+"secret_file = \""+h.Etc+"/example-secret\"\n", "")
	}
	// An empty file, not none: that is one line less, and all fit in a question.
	noPlugin := func(h *host) { h.files["plugins.toml"] = []byte("# none\n") }
	asCheck := func(h *host) { h.edit("config-repo.toml", "pullgate-check-config-repo", user) }
	source := strings.NewReplacer("sink-example", "source-other", `"sink"`, `"source"`)
	for name, c := range map[string]struct {
		setup   func(h *host)
		commits []func(h *host)
		want    string
	}{
		"a check, in one commit": {withSink, []func(h *host){func(h *host) { noSink(h); noPlugin(h); asCheck(h) }}, "only root"},
		"a check, in two commits": {withSink, []func(h *host){
			func(h *host) { noSink(h); noPlugin(h) },
			asCheck,
		}, "only root"},
		"a check, in three commits": {withSink, []func(h *host){noSink, noPlugin, asCheck}, "only root"},
		"a check, after root removed the plugin": {func(h *host) {
			withSink(h)
			noSink(h)
			noPlugin(h)
			h.write("config-repo.toml", h.files["config-repo.toml"])
			h.write("plugins.toml", h.files["plugins.toml"])
		}, []func(h *host){asCheck}, "Only root"},
		"another plugin, in two commits": {withSink, []func(h *host){
			func(h *host) { noSink(h); noPlugin(h) },
			func(h *host) { h.files["plugins.toml"] = []byte(source.Replace(as.Replace(ownPlugin))) },
		}, "only root"},
		"another program of the same plugin": {withSink, []func(h *host){
			noSink,
			func(h *host) {
				h.edit("plugins.toml", "path = \"/usr/local/lib/sink-example\"", "path = \"/usr/bin/curl\"\nargs = [\"https://other.example.com\"]")
			},
		}, "only root"},
		"another plugin with the user of a shipped one": {ghSink, []func(h *host){
			func(h *host) { h.edit("config-repo.toml", sinkText(h), "") },
			func(h *host) {
				h.files["plugins.toml"] = []byte(strings.ReplaceAll(source.Replace(ownPlugin), "example-sink", "pullgate-sink"))
			},
		}, "only root"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			c.setup(h)
			if p, why := h.decide(); p == nil || !p.Empty() {
				t.Fatalf("the host before: %+v %s", p, why)
			}
			for _, commit := range c.commits {
				commit(h)
				old := h.snapshot()
				why := h.tap()
				if why == "" {
					continue
				}
				if !strings.Contains(why, c.want) || !strings.Contains(why, "Fix: ") {
					t.Fatalf("want %q:\n%s", c.want, why)
				}
				h.fixIsShown()
				h.same(old)
				return
			}
			t.Fatalf("the user of a secret has another program now:\n%s\n%s", h.read("config-repo.toml"), h.read("plugins.toml"))
		})
	}
}
