package message

import (
	"fmt"
	"strings"
	"testing"
)

// WarnParts: put together, the parts are the whole text, and each part is
// shown as it is.
func TestWarnParts(t *testing.T) {
	if p := WarnParts("GATE", `a.toml: mode: "ask" → "off"`); len(p) != 1 || p[0] != `GATE a.toml: mode: "ask" → "off"` {
		t.Fatalf("%q", p)
	}
	for _, text := range []string{strings.Repeat("0123456789", 60), strings.Repeat("<&>", 60), strings.Repeat("a b ", 120) + "end"} {
		parts := WarnParts("GATE", text)
		if len(parts) < 2 {
			t.Fatalf("%d parts", len(parts))
		}
		var all strings.Builder
		q := baseQuestion()
		for i, p := range parts {
			label := fmt.Sprintf("GATE (%d/%d) ", i+1, len(parts))
			rest, ok := strings.CutPrefix(p, label)
			if !ok {
				t.Fatalf("%q does not start with %q", p, label)
			}
			all.WriteString(rest)
			q.Summary += "WARN: " + p + "\n"
		}
		if all.String() != text {
			t.Fatalf("the parts are not the text:\n%s\n%s", all.String(), text)
		}
		if !q.WarningsWhole(q.Text()) {
			t.Fatalf("not whole:\n%s", q.Text())
		}
	}
	if p := WarnParts("GATE", strings.Repeat("x", 5000)); p != nil {
		t.Fatalf("a text that does not fit gave %d parts", len(p))
	}
	for _, bad := range []string{"a\x1b[2J", "a\u202eb", "a\nb"} {
		if p := WarnParts("GATE", bad); p != nil {
			t.Fatalf("%q gave %q", bad, p)
		}
	}
}

func TestWarningsWhole(t *testing.T) {
	good := "WARN: GATE one\nWARN: GATE two\n"
	for name, c := range map[string]struct {
		set  func(q *Question)
		want bool
	}{
		"good":            {func(*Question) {}, true},
		"none":            {func(q *Question) { q.Summary = "text\n" }, false},
		"cut":             {func(q *Question) { q.SummaryCut = true }, false},
		"failed":          {func(q *Question) { q.SummaryFailed = "x" }, false},
		"too many":        {func(q *Question) { q.Summary = strings.Repeat("WARN: GATE x\n", MaxWarnings+1) }, false},
		"one is too long": {func(q *Question) { q.Summary += "WARN: " + strings.Repeat("y", 400) + "\n" }, false},
		"one is cleaned":  {func(q *Question) { q.Summary += "WARN: a\u202eb\n" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			q := baseQuestion()
			q.Summary = good
			c.set(q)
			if got := q.WarningsWhole(q.Text()); got != c.want {
				t.Fatalf("got %v\n%s", got, q.Text())
			}
		})
	}
	q := baseQuestion()
	q.Summary = good
	if q.WarningsWhole(strings.Replace(q.Text(), "GATE two", "GATE t…", 1)) {
		t.Fatal("a cut text is whole")
	}
}
