package config

import (
	"fmt"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

// WatchProblem is a [watch] pattern that can match no path as it is
// written, and the pattern that pullgate reads instead.
type WatchProblem struct{ Pattern, Read string }

// Patterns are the patterns that the question uses: Paths, with each
// pattern that can match no path replaced by one that covers at least
// what its owner meant. An older pullgate took such a pattern without a
// word, so a host may have one, and its config must still load: else that
// host would stop, also for the commit that repairs it. A warning too many
// is fine; a missing one is not.
func (w Watch) Patterns() []string {
	out := make([]string, 0, len(w.Paths))
	for _, p := range w.Paths {
		r, _ := readPattern(p)
		out = append(out, r)
	}
	return out
}

// Problems are the patterns that Patterns replaced.
func (w Watch) Problems() []WatchProblem {
	var out []WatchProblem
	for _, p := range w.Paths {
		if r, ok := readPattern(p); !ok {
			out = append(out, WatchProblem{p, r})
		}
	}
	return out
}

// ProblemText says the first of the problems and counts the others, for
// the head of the question. It is "" without one.
func (w Watch) ProblemText() string {
	ps := w.Problems()
	if len(ps) == 0 {
		return ""
	}
	s := ps[0].String()
	if n := len(ps) - 1; n > 0 {
		s += fmt.Sprintf(" (and %d more)", n)
	}
	return s
}

func (p WatchProblem) String() string {
	return fmt.Sprintf("%q can match no path, so it is read as %q", p.Pattern, p.Read)
}

// readPattern returns p, and true when p is well formed. Else it returns
// the pattern to read instead: git paths have no empty, "." or ".." part,
// and matchesNothing says which parts no name fits, like "[a".
func readPattern(p string) (string, bool) {
	var parts []string
	ok := true
	all := strings.Split(p, "/")
	for i, part := range all {
		last := i == len(all)-1
		switch {
		case part == "..":
			ok = false
			if n := len(parts); n > 0 {
				if parts[n-1] == "**" {
					return "**", false // it could lead anywhere: watch everything
				}
				parts = parts[:n-1]
			}
			if last {
				parts = append(parts, "**")
			}
		case part == "" || part == ".":
			ok = false
			if last { // "gate/": the folder, so all of it
				parts = append(parts, "**")
			}
		case matchesNothing(part):
			return strings.Join(append(parts, "**"), "/"), false
		default:
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "/"), ok
}

// matchesNothing says whether no file or folder name of git can match the
// part: path.Match refuses it, one of its [classes] is empty ("[z-a]"), or
// it can only match "." or "..", or a name with a NUL.
func matchesNothing(part string) bool {
	if _, err := path.Match(part, ""); err != nil {
		return true
	}
	rs := []rune(part)
	chars, onlyDots := 0, true
	for i := 0; i < len(rs); i++ {
		chars++
		switch rs[i] {
		case 0:
			return true
		case '\\':
			i++
			if rs[i] == 0 {
				return true
			}
			onlyDots = onlyDots && rs[i] == '.'
		case '[':
			start := i
			for i++; rs[i] != ']'; i++ { // path.Match took it, so it ends
				if rs[i] == '\\' {
					i++
				}
			}
			some, notDot := classMatches(rs[start : i+1])
			if !some {
				return true
			}
			onlyDots = onlyDots && !notDot
		default:
			onlyDots = onlyDots && rs[i] == '.'
		}
	}
	return onlyDots && (chars == 1 || chars == 2)
}

// classMatches says whether a character of a name matches the [class], and
// whether one other than "." does. The characters that match form ranges
// that start or end next to a character of the class, or next to "." or
// "/", so it is enough to try those.
func classMatches(class []rune) (some, notDot bool) {
	try := []rune{1, '.' - 1, '/' + 1, unicode.MaxRune}
	for _, r := range class {
		try = append(try, r-1, r, r+1)
	}
	for _, r := range try {
		if r <= 0 || r == '/' || !utf8.ValidRune(r) {
			continue
		}
		if ok, _ := path.Match(string(class), string(r)); ok {
			some, notDot = true, notDot || r != '.'
		}
	}
	return some, notDot
}

// checkNewWatch refuses the patterns of Problems in a config that is
// about to be written (Parse).
func (c *Instance) checkNewWatch() error {
	for _, p := range c.Watch.Problems() {
		return c.errf("[watch] paths", "%q can match no path of the repo, so it would watch nothing. Fix: use %q. \"*\" matches inside one path part, \"**\" matches any number of parts", p.Pattern, p.Read)
	}
	return nil
}
