package gate

import (
	"slices"

	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// ChannelSpool is the spool of one approval channel for this instance
// (DESIGN.md section 30, "More than one channel"): its own folders, owned
// by the channel's own user.
type ChannelSpool struct {
	Name   string
	Spool  spool.Dirs
	Owners spool.Owners
}

// channels are the spools of every channel of the host: Channels, or
// the one spool e.Spool of the first channel.
func (e *Env) channels() []ChannelSpool {
	if len(e.Channels) > 0 {
		return e.Channels
	}
	name := ""
	if e.Approval != nil {
		name = e.Approval.Inbox()
	}
	return []ChannelSpool{{Name: name, Spool: e.Spool, Owners: e.Owners}}
}

// channel is the spool of the channel name, or nil.
func (e *Env) channel(name string) *ChannelSpool {
	for _, c := range e.channels() {
		if c.Name == name {
			return &c
		}
	}
	return nil
}

// outChannels are the channels that get the notices, replies and edits
// of this instance: those with an approver of the instance (none when
// none of them is here). With no approvers loaded, the first channel, so
// the owner still hears of it.
func (e *Env) outChannels() []ChannelSpool {
	all := e.channels()
	if e.Approval == nil || len(e.Channels) == 0 {
		// One channel (or no approvers loaded): the first.
		return all[:1]
	}
	var out []ChannelSpool
	for _, c := range all {
		if e.Approval.Uses(c.Name) {
			out = append(out, c)
		}
	}
	return out
}

// send writes one message to the outbox of each channel of chs, with
// the IDs of the instance's approvers on that channel: a channel with
// private_chats sends it only to them (DESIGN.md section 30). first is
// true when the message is in the outbox of the first channel of the host.
func (e *Env) send(chs []ChannelSpool, m spool.Message, what string) (first bool) {
	for _, c := range chs {
		if e.Approval != nil {
			m.Approvers = e.Approval.IDs(c.Name)
		}
		if _, err := c.Spool.Send(c.Owners.ListenerGID, m); err != nil {
			e.Log.Error("write "+what+" to the outbox", "channel", c.Name, "err", err)
		} else if c.Name == e.channels()[0].Name {
			first = true
		}
	}
	return first
}

// drainUnused removes the spools of this instance that no channel uses.
func (e *Env) drainUnused() {
	DrainUnused(e.Spool.Base, e.Cfg.Name, e.configured, e.UID, e.Log)
}

// hasCheck is true when a channel wrote a request that root has not
// taken yet.
func (e *Env) hasCheck() bool {
	return slices.ContainsFunc(e.channels(), func(c ChannelSpool) bool { return c.Spool.HasCheck() })
}

// ensureSpools makes the folders of every channel. Only the first
// channel's spool is an error; another channel's is logged, and its
// outbox write fails later.
func (e *Env) ensureSpools() error {
	for i, c := range e.channels() {
		if err := c.Spool.Ensure(e.UID, c.Owners); err != nil {
			if i == 0 {
				return err
			}
			e.Log.Error("the spool of a channel", "channel", c.Name, "err", err)
		}
	}
	return nil
}

// peekReceipt looks for the receipt name in every channel: sent when one
// channel sent it.
func (e *Env) peekReceipt(name string) (sent, found bool) {
	for _, c := range e.channels() {
		if s, ok := c.Spool.PeekReceipt(c.Owners.ListenerUID, name); ok {
			found = true
			sent = sent || s
		}
	}
	return sent, found
}

// outboxHas is true when an outbox of a channel still holds name.
func (e *Env) outboxHas(name string) bool {
	return slices.ContainsFunc(e.channels(), func(c ChannelSpool) bool { return c.Spool.OutboxHas(name) })
}

// closeOthers tells every other channel that root sent the question to
// that it was decided by the approver who on the channel ch (DESIGN.md
// section 30): each channel closes its buttons.
func (e *Env) closeOthers(q state.Question, ch, who string) {
	if ch == "" {
		return
	}
	for _, c := range e.channels() {
		if c.Name == ch || !slices.Contains(q.Channels, c.Name) {
			continue
		}
		e.send([]ChannelSpool{c}, spool.Message{Kind: spool.KindEdit, Question: q.ID, Text: e.head() + "\nThis question for " + code(q.SHA) + " was decided" + by(who) + " on the channel " + ch + "."}, "a closed question")
	}
}
