// Package message builds the text of the messages to the channel (DESIGN.md
// section 12): it cleans text from the commit, matches the watch list, and
// cuts the question to fit one message.
package message

import (
	"fmt"
	"html"
	"path"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// Limit is the most characters (UTF-16 units) of one message. Telegram
// allows 4096; the rest is room for the cut line.
const Limit = 3800

// MaxLine is the most characters of one cleaned line.
const MaxLine = 200

// clean makes text from the commit safe to show: control and invisible
// characters become "?", and the text is cut to MaxLine characters. It
// does not escape HTML; esc does.
func clean(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= MaxLine {
			b.WriteString("…")
			break
		}
		if r == utf8.RuneError || unicode.IsControl(r) || isInvisible(r) {
			r = '?'
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// isInvisible reports characters that change how text looks or reads
// without being seen: format characters (bidi controls, zero-width), and
// odd spaces.
func isInvisible(r rune) bool {
	if unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
		return true
	}
	if unicode.IsSpace(r) && r != ' ' {
		return true
	}
	switch r {
	case '\u2800', '\U0001D159': // the empty Braille cell, the empty note head
		return true
	}
	// With the format characters above, these are all that Unicode calls
	// "default ignorable": a program that does not know them shows nothing.
	return unicode.In(r, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
}

// Clean is clean for other packages: control and invisible characters
// become "?", cut to MaxLine characters. It does not escape HTML.
func Clean(s string) string { return clean(s) }

var tag = regexp.MustCompile(`<[^>]*>`)

// Plain is the text of a message with no HTML, for the journal. Every "<" of
// a value is escaped in a message, so only our own tags go away.
func Plain(text string) string { return html.UnescapeString(tag.ReplaceAllString(text, "")) }

// esc cleans and HTML-escapes text from the commit. It is not exported:
// text from the repo leaves this package only through Code and Output, so
// it is always inside <code> or <pre> (code6x/pullgate#29).
func esc(s string) string { return html.EscapeString(clean(s)) }

// Code is the one way to put one line of text from the repo, the commit,
// or a command that ran on it into a message: cleaned, HTML-escaped and
// inside <code>. Telegram makes no link, mention, hashtag or command of
// text inside <code> (code6x/pullgate#23).
func Code(s string) string { return "<code>" + esc(s) + "</code>" }

// plainArg is an argument that needs no quotes.
var plainArg = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// Argv is a command as one line of plain ASCII. Any argument with another
// character than those of plainArg is in quotes, with escapes as in TOML: so
// it shows where an argument ends, also an empty one, and a character that
// cannot be seen. Nothing is cut.
func Argv(argv []string) string {
	words := make([]string, len(argv))
	for i, a := range argv {
		if words[i] = a; !plainArg.MatchString(a) {
			words[i] = strconv.QuoteToASCII(a)
		}
	}
	return strings.Join(words, " ")
}

// Command is Argv in a message: escaped and inside <code>, and never cut, as
// Code would do. The caller looks that the message is not too long.
func Command(argv []string) string { return "<code>" + html.EscapeString(Argv(argv)) + "</code>" }

// SHA shows a commit as its short form, in <code> (code6x/pullgate#30).
// The full SHA is shown once per question, on the "Full:" line.
func SHA(sha string) string { return Code(Short(sha)) }

// OutputLine is the most characters of one line of command output in a
// message. A longer line keeps its start and its end, with "…" between:
// most tools print the reason last (code6x/pullgate#25).
const OutputLine = 300

// OutputMax is the most characters of command output in one message.
const OutputMax = 1500

// Output is the way to put the output of a command into a message: its
// last lines (at most n, and at most OutputMax characters), each cleaned
// and cut in the middle, in a <pre> block. It is "" for empty output.
func Output(out string, n int) string {
	s := Tail(out, n)
	if s == "" {
		return ""
	}
	return "<pre>" + html.EscapeString(s) + "</pre>"
}

// Tail is the plain text that Output shows: the last lines of out (at
// most n, and at most OutputMax characters), each cleaned and cut in the
// middle. It is "" for output with only white space. The drift report
// keeps it and its hash (DESIGN.md section 25).
func Tail(out string, n int) string {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	var keep []string
	used := 0
	for i := len(lines) - 1; i >= 0 && len(keep) < n; i-- {
		l := cutMiddle(lines[i], OutputLine)
		r := Len(l) + 1 // UTF-16 units, as Telegram counts
		if used+r > OutputMax && len(keep) > 0 {
			break
		}
		used += r
		keep = append([]string{l}, keep...)
	}
	s := strings.Join(keep, "\n")
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return s
}

// Reason is an error in a message: one line, cut in the middle so its
// start and its end (where most tools print the reason) stay, in <code>
// (code6x/pullgate#25).
func Reason(s string) string { return codeMiddle(s, OutputLine) }

// reasonUnits is the most room of a reason in a message, escaped: as much
// as a line of MaxLine characters that all need an escape ("&amp;").
const reasonUnits = 5 * MaxLine

// codeMiddle is Code for a longer line: at most max characters, cut in
// the middle, and fewer when their escapes need more than reasonUnits.
// Not with Code, which cuts at MaxLine and drops the end.
func codeMiddle(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	for {
		if h := html.EscapeString(cutMiddle(s, max)); Len(h) <= reasonUnits {
			return "<code>" + h + "</code>"
		}
		max -= max / 8
	}
}

// CutLine is s as one line of at most OutputLine characters, cut in the
// middle.
func CutLine(s string) string {
	return cutMiddle(strings.Join(strings.Fields(s), " "), OutputLine)
}

// BrokenReason is the reason of the broken state in a message. It holds
// two errors, each cut with CutLine already, so it gets more room than
// Reason.
func BrokenReason(s string) string {
	return codeMiddle(s, 2*OutputLine+200)
}

// cutMiddle cleans one line like clean, but a line longer than max keeps
// its first max/4 and its last characters, with "…" between.
func cutMiddle(s string, max int) string {
	r := []rune(s)
	for i, c := range r {
		if c == utf8.RuneError || unicode.IsControl(c) || isInvisible(c) {
			r[i] = '?'
		}
	}
	if len(r) > max {
		head := max / 4
		r = append(append(r[:head:head], '…'), r[len(r)-(max-head-1):]...)
	}
	return string(r)
}

// Len is the length of s in UTF-16 units, as Telegram counts.
func Len(s string) int { return len(utf16.Encode([]rune(s))) }

// Match reports whether p matches the watch pattern. "*" and the other
// path.Match patterns work inside one path part; "**" matches any number
// of parts. A pattern without "/" matches the last part (the file name)
// too, so "*.toml" matches "a/b.toml". On macOS and Windows the letter case
// does not count: "Gate/a" and "gate/a" are one file there.
func Match(pattern, p string) bool {
	return matchPath(pattern, p) || foldNames && newFolded(p).match(pattern, fold(pattern))
}

// foldNames says that the volumes of this system usually take two names
// that differ only in letter case for one file.
var foldNames = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

// foldLong are the letters that a volume may take for two or more others.
var foldLong = map[rune]string{'ß': "ss", 'ẞ': "ss", 'ﬀ': "ff", 'ﬁ': "fi", 'ﬂ': "fl", 'ﬃ': "ffi", 'ﬄ': "ffl", 'ﬅ': "st", 'ﬆ': "st"}

// fold gives two names the same text when a volume may take them for one
// file. It may do that for a few names that are two files: a warning too
// many is fine, a missing one is not.
func fold(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.Is(unicode.Cf, r) {
			continue // the older file system of macOS ignores zero-width characters
		}
		if l, ok := foldLong[r]; ok {
			b.WriteString(l)
			continue
		}
		b.WriteRune(unicode.ToLower(unicode.ToUpper(r)))
	}
	return b.String()
}

// folded is a path in the forms that match a pattern in any letter case.
type folded struct{ fold, lower, upper string }

func newFolded(p string) folded {
	return folded{fold(p), strings.ToLower(p), strings.ToUpper(p)}
}

// match compares with the pattern and its fold. A [class] has another
// meaning when it is folded ("[^A-Z]", "[A-_]"), so the pattern as it is
// written must also fail for the path in lower and in upper case.
func (f folded) match(pattern, foldedPattern string) bool {
	return matchPath(foldedPattern, f.fold) ||
		strings.Contains(pattern, "[") && (matchPath(pattern, f.lower) || matchPath(pattern, f.upper))
}

func matchPath(pattern, p string) bool {
	if !strings.Contains(pattern, "/") && pattern != "**" {
		if ok, _ := path.Match(pattern, path.Base(p)); ok {
			return true
		}
	}
	return matchParts(strings.Split(pattern, "/"), strings.Split(p, "/"))
}

// matchParts needs at most len(pat) times len(parts) comparisons, however many
// "**" the pattern has. When a part does not match, only the last "**" takes one
// part more; an earlier one never has to.
func matchParts(pat, parts []string) bool {
	i, j := 0, 0          // in pat and in parts
	after, taken := -1, 0 // what follows the last "**", and where that began
	for j < len(parts) {
		if i < len(pat) {
			if pat[i] == "**" {
				i++
				after, taken = i, j
				continue
			}
			if ok, err := path.Match(pat[i], parts[j]); err == nil && ok {
				i, j = i+1, j+1
				continue
			}
		}
		if after < 0 {
			return false
		}
		if after == len(pat) {
			return true
		}
		taken++
		i, j = after, taken
	}
	for i < len(pat) && pat[i] == "**" {
		i++
	}
	return i == len(pat)
}

// Watched returns the files that match any watch pattern. Those that match
// only in another letter case come last: a message shows the first ones,
// and many odd names must not push out the path that the pattern names.
func Watched(patterns, files []string) []string {
	var out, other []string
	var foldedPatterns []string
	if foldNames {
		for _, p := range patterns {
			foldedPatterns = append(foldedPatterns, fold(p))
		}
	}
	for _, f := range files {
		if slices.ContainsFunc(patterns, func(p string) bool { return matchPath(p, f) }) {
			out = append(out, f)
			continue
		}
		if !foldNames {
			continue
		}
		n := newFolded(f)
		for i, p := range patterns {
			if n.match(p, foldedPatterns[i]) {
				other = append(other, f)
				break
			}
		}
	}
	return append(out, other...)
}

// Fit joins head and body lines with newlines, then tail, if it is not
// "". The head and the tail always stay. Body lines are added while the
// text fits Limit; when some are left out, a line says how many. The lines must be escaped already; the cut is on
// whole lines, so it never splits a tag. preOpen is the index of a body
// line that opens a <pre> block that ends with a line "</pre>"; when the
// cut falls inside it, the block is closed (-1: none).
func Fit(head, body []string, tail string, preOpen int) string {
	text := strings.Join(head, "\n")
	used := Len(text)
	reserve := Len("\n</pre>\n… 99999 more lines left out")
	end := ""
	if tail != "" {
		end = "\n" + tail
		reserve += Len(end)
	}
	for i, l := range body {
		if used+1+Len(l)+reserve > Limit {
			left := len(body) - i
			if preOpen >= 0 && i > preOpen && !closedBefore(body, preOpen, i) {
				text += "\n</pre>"
			}
			return text + fmt.Sprintf("\n… %d more lines left out", left) + end
		}
		text += "\n" + l
		used += 1 + Len(l)
	}
	return text + end
}

func closedBefore(body []string, open, i int) bool {
	for j := open + 1; j < i; j++ {
		if body[j] == "</pre>" {
			return true
		}
	}
	return false
}

// ReportLines is the most lines of the apply report in a message.
const ReportLines = 10

// Report is the report file of apply in a message (DESIGN.md section
// 11): its first ReportLines lines, each cleaned and in <code>, at most
// OutputMax characters in all; a last line counts the lines left out.
// truncated says that the file was longer than root read. It is "" when
// the report has no lines.
func Report(text string, truncated bool) string {
	text = strings.TrimRight(text, "\n")
	if strings.TrimSpace(text) == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	out := []string{"Report of apply:"}
	used := 0
	shown := 0
	for _, l := range lines {
		if shown >= ReportLines {
			break
		}
		c := Code(strings.TrimRight(l, "\r"))
		if used+Len(c)+1 > OutputMax && shown > 0 {
			break
		}
		out = append(out, c)
		used += Len(c) + 1
		shown++
	}
	if left := len(lines) - shown; left > 0 || truncated {
		more := fmt.Sprintf("… %d more lines in the report", left)
		if truncated {
			more = "… more lines in the report (only its start was read)"
		}
		out = append(out, more)
	}
	return strings.Join(out, "\n")
}
