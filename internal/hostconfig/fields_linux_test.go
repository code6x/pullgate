package hostconfig

import (
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/hostfolder"
	"github.com/code6x/pullgate/internal/instances"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/recipe"
)

// free are the tables whose keys no struct has: one decision is for all of
// them.
var free = []string{"channel.settings", "plugin.users", "sink.settings"}

// tomlKeys adds the keys that TOML can set in a value of the type t, as
// Change.Field writes them.
func tomlKeys(t *testing.T, out map[string]bool, at string, ty reflect.Type) {
	t.Helper()
	switch ty.Kind() { //nolint:exhaustive // the others are values
	case reflect.Pointer, reflect.Slice:
		if ty.Elem().Kind() == reflect.Struct || ty.Elem().Kind() == reflect.Pointer {
			tomlKeys(t, out, at, ty.Elem())
			return
		}
	case reflect.Map, reflect.Interface:
		if !slices.Contains(free, at) {
			t.Fatalf("%s is a free table (%s): decide in free and in fields who may change its keys", at, ty)
		}
	case reflect.Struct:
		if ty == reflect.TypeFor[config.Duration]() {
			break
		}
		before := len(out)
		for i := range ty.NumField() {
			f := ty.Field(i)
			k, _, _ := strings.Cut(f.Tag.Get("toml"), ",")
			switch {
			case k == "-" || (!f.IsExported() && !f.Anonymous):
				continue
			case f.Anonymous && k == "":
				tomlKeys(t, out, at, f.Type)
				continue
			case k == "":
				t.Fatalf("%s.%s has no toml tag", ty, f.Name)
			}
			if at != "" {
				k = at + "." + k
			}
			tomlKeys(t, out, k, f.Type)
		}
		if len(out) > before {
			return
		}
		// No key of its own, like time.Time: it is a value.
	}
	out[at] = true
}

// pluginKey is a key whose value is likely the ID of a plugin.
var pluginKey = regexp.MustCompile(`(^|[._])(plugin|source|verifier|channel_type|contract)s?$`)

// uses knows every key that names a plugin: a new one fails here until
// somebody adds it.
func TestUses(t *testing.T) {
	t.Parallel()
	in := hostfolder.Instance{Name: "x", Config: &config.Instance{
		Sinks:     []config.Sink{{Plugin: "a.b/sink"}},
		Instances: &config.Instances{Allow: []config.Allow{{Source: "a.b/allow"}}},
	}, Recipe: &hostfolder.Recipe{Source: "a.b/recipe", Src: recipe.Source{Plugin: "a.b/recipe"}}}
	got := uses(&hostfolder.Folder{Listener: &config.Listener{Channels: []config.Channel{{Plugin: "a.b/channel"}}}, Instances: []hostfolder.Instance{in}})
	want := []use{{"a.b/channel", "listener.toml", "channel.plugin"}, {"a.b/sink", "x.toml", "sink.plugin"}, {"a.b/allow", "x.toml", "instances.allow.source"}, {"a.b/recipe", "x.recipe.toml", "source"}}
	if !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
	for file, ty := range map[string]reflect.Type{
		"listener.toml": reflect.TypeFor[config.Listener](),
		"x.toml":        reflect.TypeFor[config.Instance](),
		"x.recipe.toml": reflect.TypeFor[hostfolder.Recipe](),
	} {
		keys := map[string]bool{}
		tomlKeys(t, keys, "", ty)
		for k := range keys {
			if pluginKey.MatchString(k) && !slices.ContainsFunc(want, func(u use) bool { return u.file == file && u.key == k }) {
				t.Errorf("%s: %s may name a plugin, and uses does not know it. Fix: add it to uses in decide_linux.go", file, k)
			}
		}
	}
	// The instances.toml of a manager is in its repo, not in this folder: an
	// entry there may not name a plugin (DESIGN.md section 23).
	keys := map[string]bool{}
	tomlKeys(t, keys, "", reflect.TypeFor[instances.Entry]())
	for k := range keys {
		if pluginKey.MatchString(k) {
			t.Errorf("instances.toml: an entry can name a plugin with %s", k)
		}
	}
}

// Every key of the config has a decision: who may change it. A new key of a
// struct fails here until somebody writes one in fields, and in DESIGN.md
// section 38.
func TestEveryKeyHasADecision(t *testing.T) {
	t.Parallel()
	for file, ty := range map[string]reflect.Type{
		hostfolder.ListenerFile: reflect.TypeFor[config.Listener](),
		plugin.File:             reflect.TypeFor[plugin.Catalog](),
		instanceFile:            reflect.TypeFor[config.Instance](),
	} {
		keys := map[string]bool{}
		tomlKeys(t, keys, "", ty)
		if len(keys) < 10 {
			t.Fatalf("%s: only the keys %v", file, keys)
		}
		for k := range keys {
			if _, ok := fields[file][k]; !ok {
				t.Errorf("%s: nobody decided if a commit may change %s. Fix: add it to fields in fields_linux.go, a rule to Decide when a tap is not enough, and to uses in decide_linux.go when it names a plugin", file, k)
			}
		}
		for k, x := range fields[file] {
			if !keys[k] && k != "channel.settings.chat_id" {
				t.Errorf("%s: %s is no key of the config any more. Fix: remove it from fields", file, k)
			}
			if (x.who == onlyRoot) != (x.why != "") {
				t.Errorf("%s: %s: the reason is for the keys that only root changes: %+v", file, k, x)
			}
		}
	}
}

// A struct with no key of its own, like time.Time, is one key: it is not
// left out without a word.
func TestTomlKeys(t *testing.T) {
	t.Parallel()
	type inner struct {
		A string `toml:"a"`
	}
	type table struct {
		Until time.Time       `toml:"until"`
		Many  []time.Time     `toml:"many"`
		Wait  config.Duration `toml:"wait"`
		In    *inner          `toml:"in"`
		List  []inner         `toml:"list"`
		Not   string          `toml:"-"`
	}
	keys := map[string]bool{}
	tomlKeys(t, keys, "", reflect.TypeFor[table]())
	if got, want := slices.Sorted(maps.Keys(keys)), []string{"in.a", "list.a", "many", "until", "wait"}; !slices.Equal(got, want) {
		t.Fatalf("%q, want %q", got, want)
	}
}

// decided finds the decision of a key below a free table, of a whole table
// and of a key that nobody knows.
func TestDecided(t *testing.T) {
	t.Parallel()
	for key, want := range map[string]who{
		"channel.settings.chat_id": pairing, "channel.settings.api_url": onlyRoot, "channel.settings.Chat_id": onlyRoot,
		"channel.settings.chat_id.x": pairing, "channel": onlyRoot, "approver": pairing, "approver.update": tap, "add": onlyRoot,
		"reboot": onlyRoot, "host_check": rule, "new_key": onlyRoot, "approver.new_key": onlyRoot, "Reboot.command": onlyRoot, "": onlyRoot,
	} {
		if got := decided(hostfolder.ListenerFile, key); got.who != want || (want == onlyRoot && got.why == "") {
			t.Errorf("%q: %+v, want %d", key, got, want)
		}
	}
	for key, want := range map[string]who{"sink.settings.api_url": rule, "sink": rule, "config": onlyRoot, "limits": tap, "repo.url": tap, "repo.new_key": onlyRoot} {
		if got := decided(instanceFile, key); got.who != want {
			t.Errorf("%q: %+v, want %d", key, got, want)
		}
	}
}

// Each key that only root changes, through Decide: a commit that sets it is
// refused. The config of the commit must be good without that change, so a
// key that no good config has is not here; the folder check refuses it.
func TestOnlyRootKeys(t *testing.T) {
	t.Parallel()
	edits := map[string]string{ // the end of listener.toml
		"updates.check":        "\n[updates]\ncheck = false\n",
		"updates.gh":           "\n[updates]\ngh = \"/usr/bin/true\"\n",
		"reboot.command":       "\n[reboot]\ncommand = [\"/usr/bin/true\"]\n",
		"reboot.notice":        "\n[reboot]\nnotice = true\n",
		"reboot":               "\n[reboot]\n",
		"add.telegram":         addText,
		"add":                  "\n[add]\n",
		"signing.rp_id":        "\n[signing]\nrp_id = \"example.com\"\norigin = \"https://approve.example.com\"\npage = \"https://approve.example.com/index.html\"\n",
		"channel.settings.new": "", // below
	}
	for _, key := range slices.Sorted(maps.Keys(edits)) {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			if edits[key] == "" {
				h.edit("listener.toml", "chat_id = 123456789", "chat_id = 123456789\napi_url = \"https://telegram.example.com\"")
			} else {
				h.edit("listener.toml", "", edits[key])
			}
			p, why := h.decide()
			top, _, _ := strings.Cut(key, ".")
			if p != nil || !strings.Contains(why, fmt.Sprintf("listener.toml: [%s] differs from the host", top)) || !strings.Contains(why, "Fix: ") {
				t.Fatalf("%+v %s", p, why)
			}
		})
	}
}
