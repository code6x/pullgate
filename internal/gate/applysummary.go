package gate

import (
	"fmt"
	"io"
	"strings"

	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/state"
)

// The most of each list of names in a message; pullgate status shows all.
const (
	summaryNames = 5
	summaryRoom  = 500 // UTF-16 units, escaped
)

// summaryText is the summary of an apply in its message (DESIGN.md
// section 11): the counts, then the first names of the failed and of the
// changed steps, each as code. "" for nil.
func summaryText(s *state.Summary) string {
	if s == nil {
		return ""
	}
	text := "Summary of apply: " + s.Counts()
	for _, l := range []struct {
		what  string
		names []string
		count int
	}{{"Failed", s.FailedSteps, s.Failed}, {"Changed", s.ChangedSteps, s.Changed}} {
		var out []string
		used := 0
		for _, n := range l.names {
			c := message.Code(n)
			used += message.Len(c) + 2
			if len(out) == summaryNames || (used > summaryRoom && len(out) > 0) {
				break
			}
			out = append(out, c)
		}
		if len(out) == 0 {
			continue
		}
		text += "\n" + l.what
		if all := max(l.count, len(l.names)); all > len(out) {
			text += fmt.Sprintf(" (%d of %d)", len(out), all)
		}
		text += ": " + strings.Join(out, ", ")
	}
	return text
}

// summarySteps prints the names of the steps of the last apply, for
// "pullgate status" on the host. /status has only the counts: its message
// keeps the last lines, and the names would push out the first ones.
func (e *Env) summarySteps(w io.Writer) {
	s, err := e.Dir.LastApplySummary()
	if err != nil || s == nil {
		return // statusText shows the error
	}
	for _, n := range s.Summary.FailedSteps {
		_, _ = fmt.Fprintf(w, "%-12s %s\n", "failed step:", n)
	}
	for _, n := range s.Summary.ChangedSteps {
		_, _ = fmt.Fprintf(w, "%-12s %s\n", "changed step:", n)
	}
}
