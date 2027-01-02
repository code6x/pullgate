package message

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/code6x/pullgate/internal/telegram/faketg"
)

// The fuzz tests of this package (CONTRIBUTING.md, "Fuzz tests"). Whoever
// writes a commit chooses its paths, its subjects and the output of summary.
// So each text here is hostile.

// telegramMax is the most characters of one Telegram message, in UTF-16
// units, counted on the text that the chat shows.
const telegramMax = 4096

// repoLetter stands for each letter and digit of a text from the repo. No
// text of pullgate has it, so it shows where a text from the repo went.
const repoLetter = 'ж'

// repoText is s as a text from the repo: a WARN: line stays one.
func repoText(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		rest, warn := strings.CutPrefix(l, WarnPrefix)
		l = strings.Map(func(r rune) rune {
			switch {
			case !unicode.IsLetter(r) && !unicode.IsDigit(r):
				return r
			case r > 0xffff:
				return '𝒳' // two UTF-16 units
			}
			return repoLetter
		}, rest)
		if warn {
			l = WarnPrefix + l
		}
		lines[i] = l
	}
	return strings.Join(lines, "\n")
}

// checkMessage checks the rules of every text in a message (DESIGN.md
// section 12): Telegram takes it as HTML, nothing in it is a control or a
// direction character, and a text from the repo is only in <code> or <pre>.
// It returns what the chat shows.
func checkMessage(t *testing.T, text string) string {
	t.Helper()
	shown, loose, err := faketg.ReadHTML(text)
	if err != nil {
		t.Fatalf("Telegram does not take the message: %v\n%q", err, text)
	}
	for _, r := range shown {
		if r != '\n' && (unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Bidi_Control, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)) {
			t.Fatalf("the message shows the character %U:\n%q", r, text)
		}
	}
	if strings.ContainsAny(loose, string(repoLetter)+"𝒳") {
		t.Fatalf("a text from the repo is outside of <code> and <pre>:\n%q", text)
	}
	return shown
}

// hostileTexts are start inputs: markup, a cut in a bad place, characters
// that change how a text reads, and bytes that are no text.
var hostileTexts = []string{
	"", "README.md", "policy/main.toml", "a <b>bold</b> & a <a href=\"https://example.com\">link</a>", "</code></pre><b>",
	"\nFull: x", "WARN: \u202elive\u202c", "a\u200bb\u2066c\u2069\u061c", "a\u034fb\u17b4c\u3164d\ufe0fe\U000e0fff", "\u2028\u2029\u0085\x00\x1b[2J\x7f", "\xff\xfe\xc3", "&lt;&#39;&amp",
	strings.Repeat("&", 199) + "<'\">", strings.Repeat("𝒳", 700), "/update now", strings.Repeat("WARN: <&>\n", 14) + "the rest\r\n", "WARN: \r\nWARN:x\n\n\n",
}

// FuzzQuestion: whatever the commit holds, the question is one good
// message that fits, and it keeps its head, its warnings and the full SHA.
func FuzzQuestion(f *testing.F) {
	for i, s := range hostileTexts {
		f.Add(s, hostileTexts[(i+3)%len(hostileTexts)], s+"\n"+hostileTexts[(i+5)%len(hostileTexts)], uint16(i*i*i), uint8(i*17))
	}
	f.Add("subject", "file", "line\n", uint16(2999), uint8(0))
	f.Add("s", strings.Repeat("&", 300), strings.Repeat(WarnPrefix+strings.Repeat("<", 300)+"\n", 30), uint16(300), uint8(0xff))
	for i := range 7 {
		f.Add("subject", "file", "line\n", uint16(3), uint8(1<<i)) // each warning alone
	}
	// Too many warnings, and warnings that fill the head: the others are
	// counted. Flag 2 adds links and submodules, flag 5 a broken pattern.
	// Flag 4 adds a long reason, so no room is left for the watched path.
	for _, flags := range []uint8{0, 1 << 1, 1 << 2, 1<<2 | 1<<5, 0x77} {
		f.Add("s", "file", strings.Repeat("WARN: a\n", 14), uint16(3), flags)
		f.Add(strings.Repeat("<", 300), strings.Repeat("&", 300), strings.Repeat(WarnPrefix+strings.Repeat("<", 90)+"\n", 12), uint16(60), flags)
	}
	f.Fuzz(func(t *testing.T, subject, file, summary string, n uint16, flags uint8) {
		subject, file, summary = repoText(subject), repoText(file), repoText(summary)
		if len(summary) > SummaryMax {
			return // root keeps no more
		}
		flag := func(i int) bool { return flags&(1<<i) != 0 }
		files := int(n % 3000)
		q := &Question{
			Host: "example-host", Instance: "config-repo", SHA: strings.Repeat("a", 40), Applied: strings.Repeat("b", 40),
			Watch: []string{"policy/**"}, TotalCommits: files, NotDescendant: flag(0), Summary: summary, SummaryCut: flag(1),
		}
		for i := range files % 51 { // root reads at most 50
			q.Subjects = append(q.Subjects, subject+strconv.Itoa(i%3))
		}
		for range files {
			q.Files = append(q.Files, file)
		}
		q.Files = append(q.Files, "policy/main.toml")
		if flag(2) {
			q.Symlinks = []Symlink{{file, subject}, {subject, file}}
			q.Submodules = []string{file, subject}
		}
		if flag(3) {
			q.SummaryFailed = summary + subject
		}
		if flag(4) {
			q.Broken = summary + subject
		}
		if flag(5) {
			q.WatchProblem = subject + file
		}
		if flag(6) {
			q.Held = strings.Repeat("c", 40)
		}
		if flag(7) {
			q.Reapply = "2026-11-11 12:00 UTC"
		}
		text := q.Text()
		checkMessage(t, text)
		if l := Len(text); l > Limit {
			t.Fatalf("the question has %d characters, more than %d", l, Limit)
		}
		lines := strings.Split(text, "\n")
		if lines[0] != "pullgate on <b>example-host</b>, instance <b>config-repo</b>" || lines[len(lines)-1] != "Full: <code>"+q.SHA+"</code>" {
			t.Fatalf("the first or the last line is wrong:\n%q", text)
		}
		if q.Reapply != "" {
			return // it has no list and no warnings
		}
		// No warning goes away without a word. These are never cut.
		for _, w := range []struct {
			on   bool
			line string
		}{
			{q.Broken != "", "⚠ The instance is broken: an apply failed"},
			{q.Broken != "", "Reason: <code>"},
			{q.Held != "", "⚠ The last apply (<code>cccccccccccc</code>) failed."},
			{q.NotDescendant, "⚠ This commit is not a descendant of the applied commit."},
			{q.WatchProblem != "", "⚠ [watch] in the host config is wrong: <code>"},
		} {
			if strings.Contains(text, "\n"+w.line) != w.on {
				t.Fatalf("the question has the line %q: %v, want %v:\n%q", w.line, !w.on, w.on, text)
			}
		}
		// The warnings about paths are shown or counted.
		counted, lost := 0, 0
		for line, n := range map[string]int{
			"⚠ Watched path changed: <code>policy/main.toml</code>": 1,
			"⚠ Symlink out of the tree: <code>":                     len(q.Symlinks),
			"⚠ Submodule skipped: <code>":                           len(q.Submodules),
		} {
			shown := strings.Count(text, "\n"+line)
			if shown > n {
				t.Fatalf("the question has the line %q %d times, want %d:\n%q", line, shown, n, text)
			}
			lost += n - shown
		}
		if m := moreWarnings.FindStringSubmatch(text); m != nil {
			counted, _ = strconv.Atoi(m[1])
		}
		if counted != lost {
			t.Fatalf("the question does not show %d warnings about paths, but counts %d:\n%q", lost, counted, text)
		}
		switch {
		case q.SummaryFailed != "":
			if !strings.Contains(text, "\n⚠ The summary command failed, so its warnings are missing: <code>") {
				t.Fatalf("the question does not say that the summary failed:\n%q", text)
			}
			return // no warning comes from a failed summary
		case q.SummaryCut && !strings.Contains(text, "; warnings may be missing."):
			t.Fatalf("the question does not say that the summary was cut:\n%q", text)
		}
		want, got := 0, strings.Count(text, "\n⚠ <code>")
		for _, l := range strings.Split(summary, "\n") {
			if w, ok := strings.CutPrefix(l, "WARN: "); ok && strings.TrimSpace(w) != "" {
				want++
			}
		}
		if got > 10 {
			t.Fatalf("%d warnings of the summary, more than 10:\n%q", got, text)
		}
		if m := moreFromSummary.FindStringSubmatch(text); m != nil {
			more, _ := strconv.Atoi(m[1])
			got += more
		}
		if got != want {
			t.Fatalf("the question shows and counts %d warnings of the summary, want %d:\n%q", got, want, text)
		}
	})
}

var (
	moreWarnings    = regexp.MustCompile(`\n⚠ … and ([1-9][0-9]*) more warnings`)
	moreFromSummary = regexp.MustCompile(`\n⚠ ([1-9][0-9]*) more warnings from the summary`)
)

// FuzzRepoText: each way to put a text from the repo or of a command into a
// message gives a good part of a message, with the size that it promises.
func FuzzRepoText(f *testing.F) {
	for i, s := range hostileTexts {
		f.Add(s, uint8(i*5))
	}
	f.Add(strings.Repeat("a line of output <&>\r\n", 400), uint8(200))
	f.Fuzz(func(t *testing.T, s string, n uint8) {
		s = repoText(s)
		// The most characters that the chat shows of each.
		for name, c := range map[string]struct {
			text string
			max  int
		}{
			"Code":         {Code(s), 2*MaxLine + 1},
			"SHA":          {SHA(s), 12},
			"Reason":       {Reason(s), 2 * OutputLine},
			"BrokenReason": {BrokenReason(s), 1000},
			"Output":       {Output(s, int(n)), OutputMax},
			"Report":       {Report(s, n%2 == 0), OutputMax + 300},
		} {
			shown := checkMessage(t, c.text)
			if l := Len(shown); l > c.max || l > telegramMax {
				t.Errorf("%s shows %d characters, more than %d", name, l, c.max)
			}
			if name != "Output" && name != "Report" && strings.Contains(shown, "\n") {
				t.Errorf("%s has more than one line: %q", name, shown)
			}
		}
		if l := Len(Reason(s)); l > 1100 {
			t.Errorf("Reason has %d characters with its escapes", l)
		}
		// The journal shows what the chat shows.
		if shown := checkMessage(t, Code(s)); Plain(Code(s)) != shown {
			t.Errorf("Plain shows %q, the chat %q", Plain(Code(s)), shown)
		}
	})
}

// FuzzWarnParts: a warning that is split into parts is whole in the
// question, or WarnParts says that it cannot be.
func FuzzWarnParts(f *testing.F) {
	for i, s := range hostileTexts {
		f.Add(s, uint8(i))
	}
	f.Add(strings.Repeat("0123456789", 60), uint8(0))
	f.Add(strings.Repeat("<'\"&>", 90), uint8(1))
	labels := []string{"gate.toml:", "[commands] <apply> & more:", strings.Repeat("x", 150)}
	f.Fuzz(func(t *testing.T, text string, n uint8) {
		label := labels[int(n)%len(labels)]
		parts := WarnParts(label, text)
		if parts == nil {
			return
		}
		q := &Question{Host: "example-host", Instance: "config-repo", SHA: strings.Repeat("a", 40), Summary: WarnPrefix + strings.Join(parts, "\n"+WarnPrefix)}
		msg := q.Text()
		shown, _, err := faketg.ReadHTML(msg)
		if err != nil {
			t.Fatal(err)
		}
		if !q.WarningsWhole(msg) {
			t.Fatalf("the question does not show each of the %d parts of %q whole:\n%q", len(parts), text, msg)
		}
		got := ""
		for i := range parts {
			prefix := "\n⚠ " + label + " "
			if len(parts) > 1 {
				prefix += fmt.Sprintf("(%d/%d) ", i+1, len(parts))
			}
			_, rest, ok := strings.Cut(shown, prefix)
			if !ok {
				t.Fatalf("part %d of %d is not in the question:\n%q", i+1, len(parts), shown)
			}
			line, _, _ := strings.Cut(rest, "\n")
			got += line
		}
		if got != text {
			t.Fatalf("the parts show %q, want %q", got, text)
		}
	})
}
