package listener

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/telegram"
)

// SignedPrefix starts the text that the signing page shows after a
// passkey signed a question (contrib/signing-page). The approver sends
// that text to the chat of the question: the chat is the relay from the
// page to the channel, so the host opens no port (DESIGN.md section 30).
const SignedPrefix = "pullgate-signed-v1:"

// MaxSigned is the most signed texts that the channel passes on for one
// question.
const MaxSigned = 5

// maxSigned is the longest signed text the channel reads.
const maxSigned = 4096

// signedText is the JSON in a signed text: the question, the action and
// the WebAuthn assertion.
type signedText struct {
	QuestionID string `json:"question_id"`
	Action     string `json:"action"`
	passkey.Evidence
}

func parseSigned(text string) (signedText, []byte, error) {
	var s signedText
	rest := strings.TrimSpace(strings.TrimPrefix(text, SignedPrefix))
	if len(rest) > maxSigned {
		return s, nil, errors.New("too long")
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(rest, "="))
	if err != nil {
		return s, nil, errors.New("not base64url")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, nil, errors.New("not a signed decision")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return s, nil, errors.New("not a signed decision")
	}
	if s.Action != "apply" && s.Action != "skip" {
		return s, nil, errors.New("unknown action")
	}
	ev, err := json.Marshal(s.Evidence)
	if err != nil {
		return s, nil, err
	}
	if _, err := passkey.ParseEvidence(ev); err != nil {
		return s, nil, err
	}
	return s, ev, nil
}

// signed handles a signed text of an approver: with the checks of a tap
// (the sender, the chat, no edit, an open question that needs a
// signature, an approver of the question), it writes the decision with
// the signature as its evidence. The channel cannot check the signature;
// root does, against its own record.
func (l *Listener) signed(ctx context.Context, m *telegram.Message) {
	why := ""
	switch {
	case m.From == nil || !l.approver(m.From.ID):
		why = "not an approver of the channel"
	case !l.chatOK(m.Chat.ID, m.From.ID):
		why = "not the configured chat"
	case m.EditDate != 0:
		why = "an edited message"
	}
	if why != "" {
		l.Log.Info("message ignored", "reason", why, "from", fromID(m))
		return
	}
	s, ev, err := parseSigned(m.Text)
	if err != nil {
		l.Log.Info("signed text ignored", "reason", err.Error(), "from", fromID(m))
		l.sendReply(ctx, m, "This is not a whole signed text. Copy all of the text that the signing page shows, and send it again.")
		return
	}
	var q *Question
	for i := range l.st.Questions {
		c := l.st.Questions[i].Code
		if c != "" && len(c) == len(s.QuestionID) && subtle.ConstantTimeCompare([]byte(c), []byte(s.QuestionID)) == 1 {
			q = &l.st.Questions[i]
		}
	}
	from := strconv.FormatInt(m.From.ID, 10)
	switch {
	case q == nil:
		why = "no open question with this code"
	case !q.Signed:
		why = "the question does not need a signature"
	case q.SignedTexts >= MaxSigned:
		why = "too many signed texts for this question"
	case !l.now().Before(q.Expires):
		q.Code = ""
		why = "expired"
	case q.Instance == spool.SelfName && !l.commander(m.From.ID):
		why = "an update needs an approver with update = true"
	case q.Instance == spool.AddName && !l.commander(m.From.ID):
		why = "an add needs an approver with update = true"
	case q.Instance == spool.RebootName && !l.rebooter(m.From.ID):
		why = "a reboot needs an approver with reboot = true"
	case q.Instance != spool.SelfName && q.Instance != spool.AddName && q.Instance != spool.RebootName && len(q.Approvers) > 0 && !slices.Contains(q.Approvers, from):
		why = "not an approver of this instance"
	}
	if why != "" {
		l.Log.Info("signed text ignored", "reason", why, "from", fromID(m))
		l.sendReply(ctx, m, Closed)
		return
	}
	if err := l.dirs(q.Instance).WriteApproval(spool.Approval{QuestionID: q.Code, Action: s.Action, Approver: from, Evidence: ev}); err != nil {
		l.Log.Error("write the approval", "instance", q.Instance, "err", err)
		l.sendReply(ctx, m, "Error: the signed decision was not saved. Send it again.")
		return
	}
	// The question stays open here: root may refuse this signature (a
	// key that is not enrolled, a stale one), and a later good one must
	// still count. Root uses a decision once, so a second good text does
	// nothing there. At most MaxSigned texts for one question.
	q.SignedTexts++
	if err := l.save(); err != nil { // now, as for a tap
		l.Log.Error("save the listener state", "err", err)
	}
	note := "Signed Apply sent. Waiting for the host."
	if s.Action == "skip" {
		note = "Signed Skip sent."
	}
	l.Log.Info("signed decision taken", "instance", q.Instance, "question", q.ID, "action", s.Action)
	to := int64(0)
	if cp := l.chatCopy(q, m.Chat.ID); cp != nil {
		to = cp.MsgID
	}
	if _, err := l.TG.SendMessage(ctx, m.Chat.ID, note, nil, to); err != nil {
		l.Log.Warn("reply to the signed text", "err", err)
	}
}
