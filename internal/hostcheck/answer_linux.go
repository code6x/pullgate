package hostcheck

import (
	"errors"
	"fmt"
	"html"
	"io/fs"
	"strconv"
	"strings"
	"time"

	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// AnswerGap is the least time between two answers to /host, as for
// /status.
const AnswerGap = time.Minute

// answerFile holds the time of the last answer to /host.
const answerFile = "answered-at"

// Answer takes the request of /host from the spool of the host check and
// answers it in the outbox with the last result, as pullgate status --host
// (DESIGN.md section 32). It never runs the check, and changes nothing but
// the time of the last answer. The request holds only the fixed command
// and who sent it; root checks that it is an approver of the first channel.
func (r *Runner) Answer() (Result, error) {
	if r.Refused != nil {
		// The request must not stay, or its path unit starts this again
		// and again.
		_, n, err := r.Spool.Drop()
		r.Log.Error("the requests of /host are removed with no answer: the first channel is refused", "removed", n, "err", errors.Join(r.Refused, err))
		return NoRequest, r.Refused
	}
	got, bad, err := r.Spool.TakeRequests(r.Owners.ListenerUID, r.allow)
	for _, b := range bad {
		r.Log.Warn("a bad or refused file in the requests of /host, removed", "err", b)
	}
	if err != nil {
		return "", fmt.Errorf("the requests of /host: %w. Fix: run pullgate doctor", err)
	}
	// Only CheckFile with the command "host" passes allow.
	if got.Check == 0 {
		return NoRequest, nil
	}
	d, now := r.Dir(), r.now()
	last, err := d.ReadTime(answerFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		r.Log.Warn("the time of the last answer to /host cannot be read; it is written again", "err", err)
	}
	if g := now.Sub(last); g < AnswerGap && g > -AnswerGap {
		r.Log.Warn("request of /host dropped: the last one was less than a minute ago")
		return Limited, nil
	}
	if err := d.WriteTime(answerFile, now); err != nil {
		return "", fmt.Errorf("write the time of the answer to /host, so nothing is answered: %w. Fix: run pullgate doctor", err)
	}
	text := ""
	if r.Cfg == nil {
		// listener.toml has no [host_check] any more; an old record says
		// nothing.
		text = r.answerText(&state.HostCheck{})
	} else if rec, err := d.LoadHostCheck(); err != nil {
		r.Log.Error("read the record for /host", "err", err)
		text = r.answerHead() + "Error: the record of the host check cannot be read. Fix: run as root <code>pullgate status --host</code>"
	} else {
		text = r.answerText(rec)
	}
	if _, err := r.Spool.Send(r.Owners.ListenerGID, spool.Message{Kind: spool.KindNotice, Text: text}); err != nil {
		return "", fmt.Errorf("write the answer to /host to the outbox: %w. Fix: run pullgate doctor", err)
	}
	return Answered, nil
}

// allow takes only the command host, from an approver of the first
// channel.
func (r *Runner) allow(cmd, approver string) string {
	if cmd != spool.CommandHost {
		return "only /host is a request of the host check"
	}
	if r.Approver == nil {
		return "no approvers are loaded (listener.toml)"
	}
	name, ok := r.Approver(approver)
	if !ok {
		return "the approver is not an [[approver]] of the first channel"
	}
	r.Log.Info("command", "command", cmd, "approver", name)
	return ""
}

func (r *Runner) answerHead() string {
	return "pullgate on <b>" + html.EscapeString(r.Host) + "</b>\n"
}

// answerText is the answer: Status for one message (message.Limit), with at
// most NoticeLines lines of the check, only as code.
func (r *Runner) answerText(rec *state.HostCheck) string {
	head, lines, tail := status(r.Cfg, rec)
	head, tail = r.answerHead()+html.EscapeString(head), html.EscapeString(tail)
	var show []string
	used := message.Len(head) + message.Len(tail) + 100 // the tags and the line below
	for _, l := range firstN(lines, NoticeLines) {
		l = html.EscapeString(l)
		if used += message.Len(l) + 1; used > message.Limit {
			break
		}
		show = append(show, l)
	}
	if len(show) > 0 {
		head += "<pre>" + strings.Join(show, "\n") + "</pre>\n"
	}
	// The record keeps only the first lines of the problems.
	if more := max(rec.Problems, len(lines)) - len(show); len(lines) > 0 && more > 0 {
		head += "and " + strconv.Itoa(more) + " more. As root: <code>pullgate status --host</code>\n"
	}
	return strings.TrimSpace(head + tail)
}
