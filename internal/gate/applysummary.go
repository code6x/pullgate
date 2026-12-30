package gate

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/state"
)

// The most of each list of names in a message; pullgate status shows all.
const (
	summaryNames = 5
	summaryRoom  = 500 // UTF-16 units, escaped
)

// summaryHead starts the text of summaryText.
const summaryHead = "Summary of apply: "

// reportHead is room for the head line of a message (the host and the
// instance).
const reportHead = 200

// summaryText is the summary of an apply in its message (DESIGN.md
// section 11): the counts, then the first names of the failed and of the
// changed steps, each as code. "" for nil.
func summaryText(s *state.Summary) string {
	if s == nil {
		return ""
	}
	text := summaryHead + s.Counts()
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

// countsOnly takes the lines with names out of a report that starts with
// the text of summaryText.
func countsOnly(report string) string {
	first, rest, _ := strings.Cut(report, "\n")
	if !strings.HasPrefix(first, summaryHead) {
		return report
	}
	for strings.HasPrefix(rest, "Failed") || strings.HasPrefix(rest, "Changed") {
		_, rest, _ = strings.Cut(rest, "\n")
	}
	return strings.TrimRight(first+"\n"+rest, "\n")
}

// eventSummary is the summary for the event that ends an apply: applied,
// failed, or broken after a fix forward. The record must be the one of the
// deployment of the event, so a rollback has none, and the end of an apply
// after a reboot has the one of its staging. nil when no sink wants it.
func (e *Env) eventSummary(name, dep string) *state.Summary {
	if name != sink.Applied && name != sink.Failed && name != sink.Broken {
		return nil
	}
	if !slices.ContainsFunc(e.Cfg.Sinks, func(s config.Sink) bool { return s.Summary }) {
		return nil
	}
	x, err := e.Dir.LastApplySummary()
	if err != nil {
		e.Log.Warn("the event has no summary", "event", name, "err", err)
		return nil
	}
	if x == nil || dep == "" || x.Deployment != dep {
		return nil
	}
	return &x.Summary
}

// summarySteps prints the names of the steps of the last apply, for
// "pullgate status" on the host. /status has only the counts: its message
// keeps the last lines, and the names would push out the first ones.
func summarySteps(w io.Writer, s *state.Summary) {
	if s == nil {
		return
	}
	for _, n := range s.FailedSteps {
		_, _ = fmt.Fprintf(w, "%-12s %s\n", "failed step:", n)
	}
	for _, n := range s.ChangedSteps {
		_, _ = fmt.Fprintf(w, "%-12s %s\n", "changed step:", n)
	}
}
