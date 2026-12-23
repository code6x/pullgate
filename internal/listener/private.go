package listener

import (
	"context"
	"errors"
	"slices"
	"strconv"

	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/telegram"
)

// Copy is one copy of a message that the listener sent: with
// private_chats = true, one in the private chat of each approver
// (DESIGN.md section 30, "Private chats").
type Copy struct {
	Chat     int64  `json:"chat"`
	MsgID    int64  `json:"msg_id"`
	TextHash string `json:"text_hash"` // SHA-256 of the text Telegram gave back
}

// chatOK reports whether a message or a tap in the chat counts for the
// sender from: the configured chat, or with private_chats = true, the
// sender's own private chat with the bot (in Telegram its ID is the
// user ID, and a group's ID is below 0).
func (l *Listener) chatOK(chat, from int64) bool {
	if l.Cfg.PrivateChats {
		return chat > 0 && chat == from
	}
	return chat == l.Cfg.ChatID
}

// recipients are the chats that get a message of the spool folder inst:
// the configured chat, or with private_chats = true, the private chat of
// each approver of the channel who may act on it. ids are the IDs of the
// approvers that root names in the message (the instance's subset). A
// message of an instance without them (root could not load the
// approvers, an older pullgate, an outbox file that cannot be read) goes
// only to the approvers with update = true, never to every approver. An
// update and an add of an instance go only to the approvers with
// update = true, a reboot only to those with reboot = true, and a notice
// of the host check goes to every approver.
func (l *Listener) recipients(inst string, ids []string) []int64 {
	if !l.Cfg.PrivateChats {
		return []int64{l.Cfg.ChatID}
	}
	var out []int64
	for _, a := range l.Cfg.Approvers {
		if a.Channel != l.channel() {
			continue
		}
		instance := inst != spool.SelfName && inst != spool.AddName && inst != spool.RebootName && inst != spool.HostName
		switch {
		case (inst == spool.SelfName || inst == spool.AddName) && !a.Update,
			inst == spool.RebootName && !a.Reboot,
			instance && len(ids) > 0 && !slices.Contains(ids, a.ID),
			instance && len(ids) == 0 && !a.Update:
			continue
		}
		id, err := strconv.ParseInt(a.ID, 10, 64)
		if err != nil || id <= 0 || slices.Contains(out, id) {
			continue
		}
		out = append(out, id)
	}
	return out
}

// copies are the copies of a message: Copies, or the one message MsgID in
// the configured chat. With private_chats, a record without copies (sent
// before the switch from chat_id) has none: it cannot be tapped or
// edited, and a reply to it goes to the recipients.
func (l *Listener) copies(msgID int64, hash string, cs []Copy) []Copy {
	if len(cs) > 0 {
		return cs
	}
	if l.Cfg.PrivateChats {
		return nil
	}
	return []Copy{{Chat: l.Cfg.ChatID, MsgID: msgID, TextHash: hash}}
}

// retryable is err when it is worth a try again (the outbox file stays),
// and nil for no error or a permanent refusal of one chat (logged by
// sendAll), so that the copies that were sent count.
func (l *Listener) retryable(err error) error {
	var ae *telegram.APIError
	if err == nil || errors.As(err, &ae) && ae.Permanent() {
		return nil
	}
	return err
}

// questionButtons are the buttons of a question: Apply and Skip (Reboot
// now and Cancel for a reboot), or one link to the signing page.
func questionButtons(inst string, m spool.Message) []telegram.Button {
	if m.Sign != "" {
		// The level "signed": only a link to the signing page. Its
		// result comes back as a message (signed).
		return []telegram.Button{{Text: "Sign with a passkey", URL: m.Sign}}
	}
	buttons := []telegram.Button{
		{Text: "Apply", CallbackData: "a:" + m.Code},
		{Text: "Skip", CallbackData: "s:" + m.Code},
	}
	if inst == spool.RebootName {
		// The same two actions, apply and skip, with the words of a
		// reboot (DESIGN.md section 33).
		buttons[0].Text, buttons[1].Text = "Reboot now", "Cancel"
	}
	return buttons
}

// copyAt is the copy in the chat with the message ID, or nil.
func copyAt(cs []Copy, chat, msgID int64) *Copy {
	for i := range cs {
		if cs[i].Chat == chat && cs[i].MsgID == msgID {
			return &cs[i]
		}
	}
	return nil
}

// sendAll sends the text to each chat. replyTo gives the message to reply
// to in a chat (0: none). It returns the copies that were sent, and the
// last error of a chat that failed (also when others got it). A chat
// that fails is logged: the others still get the message.
func (l *Listener) sendAll(ctx context.Context, chats []int64, text string, buttons []telegram.Button, replyTo func(chat int64) int64) ([]Copy, error) {
	var out []Copy
	var last error
	for _, c := range chats {
		var to int64
		if replyTo != nil {
			to = replyTo(c)
		}
		msg, err := l.TG.SendMessage(ctx, c, text, buttons, to)
		if err != nil {
			last = err
			if len(chats) > 1 {
				l.Log.Warn("send to one chat", "chat", c, "err", err)
			}
			continue
		}
		out = append(out, Copy{Chat: c, MsgID: msg.MessageID, TextHash: hash(msg.Text)})
	}
	if len(out) == 0 && last == nil {
		last = &telegram.APIError{Method: "sendMessage", Code: 400, Desc: "no chat to send to: no approver of the channel may get this message"}
	}
	return out, last
}

// editAll edits every copy to the text, without buttons.
func (l *Listener) editAll(ctx context.Context, cs []Copy, text string) error {
	var last error
	for _, c := range cs {
		if err := l.TG.EditMessageText(ctx, c.Chat, c.MsgID, text); err != nil {
			last = err
		}
	}
	return last
}

// driftAt is the drift notice (reboot: the notice "A reboot is needed")
// with a copy in the chat with the message ID, and that copy; nil when
// there is none.
func (l *Listener) driftAt(chat, msgID int64, reboot bool) (*DriftNotice, *Copy) {
	for i := range l.st.Drift {
		d := &l.st.Drift[i]
		if (d.Instance == spool.RebootName) != reboot {
			continue
		}
		if cp := copyAt(l.copies(d.MsgID, d.TextHash, d.Copies), chat, msgID); cp != nil {
			return d, cp
		}
	}
	return nil, nil
}

// dropDrift forgets the drift notice d: one tap per notice, on any copy.
func (l *Listener) dropDrift(d *DriftNotice) {
	inst, msg := d.Instance, d.MsgID
	keep := l.st.Drift[:0]
	for _, x := range l.st.Drift {
		if x.Instance != inst || x.MsgID != msg {
			keep = append(keep, x)
		}
	}
	l.st.Drift = keep
}

// chatCopy is the copy of the question q in the chat, or nil.
func (l *Listener) chatCopy(q *Question, chat int64) *Copy {
	for _, c := range l.copies(q.MsgID, q.TextHash, q.Copies) {
		if c.Chat == chat {
			return &c
		}
	}
	return nil
}
