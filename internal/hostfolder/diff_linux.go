package hostfolder

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/recipe"
)

// GateMark starts the line of a change of a key that guards the gate.
const GateMark = "⚠ GATE"

// NotSet is the value of a key that a file does not have: its default.
const NotSet = "not set"

// Change is one key that differs between two folders (DESIGN.md section 37).
type Change struct {
	File string
	Key  string // the dotted key; "" is the file itself
	// Old and New are the values as TOML text, or NotSet. They are whole:
	// nothing is cut off.
	Old, New string
	// Gate: the key decides who may approve, what is asked, what runs, or
	// what a question shows.
	Gate bool
}

// Line is the change as one line, with no control character.
func (c Change) Line() string {
	mark := "       "
	if c.Gate {
		mark = GateMark
	}
	at := c.File
	if c.Key != "" {
		at += ": " + c.Key
	}
	return fmt.Sprintf("%s %s: %s → %s", mark, at, c.Old, c.New)
}

// harmless are the keys of NAME.toml that do not guard the gate. Every
// other key does, also one that a later version adds: a key that is
// missing here is marked, never the other way round. A bump of the version
// of a recipe is looked at in gate.
var harmless = []string{"commands.check_timeout", "commands.apply_timeout", "commands.drift_timeout", "commands.boot_timeout"}

// Diff compares two folders that passed Parse, key by key. o are the
// options of Parse. A file that differs always gives at least one change.
func Diff(before, after *Folder, o Options) ([]Change, error) {
	o.RecipeDir = cmp.Or(o.RecipeDir, recipe.DefaultDir)
	var out []Change
	names := slices.Collect(maps.Keys(before.Files))
	names = append(names, slices.Collect(maps.Keys(after.Files))...)
	slices.Sort(names)
	for _, n := range slices.Compact(names) {
		a, inOld := before.Files[n]
		b, inNew := after.Files[n]
		if inOld && inNew && bytes.Equal(a, b) {
			continue
		}
		name, _, _ := kind(n) // "" for listener.toml, plugins.toml and README.md
		start := len(out)
		if inOld != inNew {
			c := Change{File: n, Old: "no file", New: "a new file", Gate: n != ReadmeFile}
			if inOld {
				c.Old, c.New = "a file", "removed"
			}
			out = append(out, c)
		}
		switch {
		case n == ReadmeFile:
		case strings.HasSuffix(n, KnownHostsSuffix):
			if old, cur := keysOf(a, inOld), keysOf(b, inNew); old != cur {
				out = append(out, Change{File: n, Key: "host keys", Old: old, New: cur, Gate: true})
			}
		default:
			old, err := flatten(a)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", n, err)
			}
			cur, err := flatten(b)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", n, err)
			}
			keys := append(slices.Collect(maps.Keys(old)), slices.Collect(maps.Keys(cur))...)
			slices.Sort(keys)
			oi, ni := before.instance(name), after.instance(name)
			for _, k := range slices.Compact(keys) {
				x, y := cmp.Or(old[k], NotSet), cmp.Or(cur[k], NotSet)
				if x != y {
					out = append(out, Change{File: n, Key: k, Old: x, New: y, Gate: gate(n, k, x, y, oi, ni, o)})
				}
			}
		}
		if len(out) == start {
			// The same keys: a comment, or the text of a known hosts file
			// besides its keys. It is said, so no change of a file is silent.
			c := Change{File: n, Old: "the same settings", New: "only comments or the layout changed"}
			if n == ReadmeFile {
				c.Old, c.New = "notes", "other notes"
			}
			if strings.HasSuffix(n, KnownHostsSuffix) {
				c = Change{File: n, Old: strconv.Quote(string(a)), New: strconv.Quote(string(b)), Gate: true}
			}
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *Folder) instance(name string) *Instance {
	for i := range f.Instances {
		if f.Instances[i].Name == name {
			return &f.Instances[i]
		}
	}
	return nil
}

// gate reports whether a change of the key k of the file n guards the gate.
func gate(n, k, x, y string, before, after *Instance, o Options) bool {
	if n == ListenerFile || before == nil || after == nil {
		return true
	}
	bump := sameRecipe(before.Recipe, after.Recipe)
	if strings.HasSuffix(n, RecipeSuffix) {
		// Another version of the same recipe of the same source, with its
		// hash. A new hash of the same version is a file that was replaced.
		return !bump || !slices.Contains([]string{"recipe", "version", "file", "sha256"}, k)
	}
	if slices.Contains(harmless, k) {
		return false
	}
	if bump && strings.HasPrefix(k, "commands.") {
		// The same command in the folder of the new version.
		const dir = "\x00" // never in x or y: they are quoted text
		return strings.ReplaceAll(x, before.Recipe.Dir(o.RecipeDir)+"/", dir) != strings.ReplaceAll(y, after.Recipe.Dir(o.RecipeDir)+"/", dir)
	}
	return true
}

// sameRecipe reports whether b is a higher version of the recipe a: the
// same source, base and project, and the same file name but for the
// version.
func sameRecipe(a, b *Recipe) bool {
	if a == nil || b == nil || !higher(b.Src.Version, a.Src.Version) {
		return false
	}
	file := func(r *Recipe) string { return strings.ReplaceAll(r.Src.File, r.Src.Version, "VERSION") }
	return a.Src.Plugin == b.Src.Plugin && a.Src.Base == b.Src.Base && a.Src.Test == b.Src.Test && a.Src.Slug() == b.Src.Slug() && file(a) == file(b)
}

// higher reports whether the version a is higher than b. A version that is
// not X.Y.Z is not: an old release may have a known hole.
func higher(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	if len(x) != 3 || len(y) != 3 {
		return false
	}
	c := 0
	for i := range x {
		m, err1 := strconv.ParseUint(x[i], 10, 64)
		n, err2 := strconv.ParseUint(y[i], 10, 64)
		if err1 != nil || err2 != nil {
			return false
		}
		c = cmp.Or(c, cmp.Compare(m, n))
	}
	return c > 0
}

// keysOf is the fingerprints of a known hosts file, with the hosts.
func keysOf(b []byte, there bool) string {
	if !there {
		return NotSet
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		fps, err := gitx.Fingerprints(l + "\n")
		if err != nil || strings.HasPrefix(f[0], "@") || !keyType(f[1]) {
			out = append(out, strconv.Quote(l)) // a marker, or no key: as it is
			continue
		}
		out = append(out, strconv.Quote(f[0])+" "+strings.Join(fps, " "))
	}
	return "[" + strings.Join(out, ", ") + "]"
}

// flatten is the TOML file b as dotted keys with their values as text. An
// element of an array of tables has the name of what it is, so that a new
// one before it does not change the keys of the others.
func flatten(b []byte) (map[string]string, error) {
	var t map[string]any
	if _, err := toml.Decode(string(b), &t); err != nil {
		return nil, err
	}
	out := map[string]string{}
	flat(out, "", t)
	return out, nil
}

func flat(out map[string]string, at string, v any) {
	switch v := v.(type) {
	case map[string]any:
		if len(v) == 0 && at != "" {
			out[at] = "{}"
		}
		for k, x := range v {
			if !bareKey(k) {
				k = strconv.Quote(k)
			}
			if at != "" {
				k = at + "." + k
			}
			flat(out, k, x)
		}
	case []map[string]any:
		var order []string
		seen := map[string]int{}
		for _, x := range v {
			id := identity(at, x)
			if seen[id]++; seen[id] > 1 {
				id += "#" + strconv.Itoa(seen[id])
			}
			order = append(order, id)
			flat(out, at+"["+id+"]", x)
		}
		if len(order) > 1 { // the first channel is special, for example
			out[at+" (order)"] = strings.Join(order, ", ")
		}
	default:
		out[at] = value(v)
	}
}

// keyType: a key type is shown with no quotes, so it has only plain
// characters.
func keyType(s string) bool {
	return strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789-@.") == ""
}

func bareKey(k string) bool {
	return k != "" && strings.Trim(k, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-") == ""
}

// identity names an element of the array of tables at.
func identity(at string, t map[string]any) string {
	var keys []string
	switch at {
	case "approver":
		keys = []string{"name", "channel"}
	case "passkey":
		keys = []string{"credential_id"}
	case "plugin":
		keys = []string{"id"}
	case "channel", "sink":
		keys = []string{"name"}
	case "instances.allow", "add.telegram_allow":
		keys = []string{"repo", "source", "base"}
	}
	var id []string
	for _, k := range keys {
		if s, ok := t[k].(string); ok {
			id = append(id, strconv.Quote(s))
		}
	}
	return cmp.Or(strings.Join(id, " on "), "entry")
}

// value is a TOML value as text, with no control character.
func value(v any) string {
	switch v := v.(type) {
	case string:
		return strconv.Quote(v)
	case []any:
		var s []string
		for _, x := range v {
			s = append(s, value(x))
		}
		return "[" + strings.Join(s, ", ") + "]"
	case map[string]any:
		var s []string
		for _, k := range slices.Sorted(maps.Keys(v)) {
			s = append(s, strconv.Quote(k)+" = "+value(v[k]))
		}
		return "{" + strings.Join(s, ", ") + "}"
	case []map[string]any:
		var s []string
		for _, x := range v {
			s = append(s, value(x))
		}
		return "[" + strings.Join(s, ", ") + "]"
	default:
		return fmt.Sprint(v)
	}
}
