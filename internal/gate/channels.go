package gate

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/plugin"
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

// channels are the spools of every channel of the host whose plugin is
// not refused: none, when the only one is.
func (e *Env) channels() []ChannelSpool {
	all := e.allChannels()
	if len(e.badChannels) == 0 {
		return all
	}
	var out []ChannelSpool
	for _, c := range all {
		if e.badChannels[c.Name] == nil {
			out = append(out, c)
		}
	}
	return out
}

// allChannels are the spools of every channel of the host, also of a
// refused one: Channels, or the one spool e.Spool of the first channel.
func (e *Env) allChannels() []ChannelSpool {
	if len(e.Channels) > 0 {
		return e.Channels
	}
	name := ""
	switch {
	case e.Approval != nil:
		name = e.Approval.Inbox()
	case e.listener != nil && len(e.listener.Channels) > 0:
		name = e.listener.Channels[0].Name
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
// the owner still hears of it. A channel whose plugin is refused is left
// out, unless no other one would get the message: then it waits in the
// outbox, so that a result (of a boot, or an apply that was cut off) is
// not lost and the owner sees it when the plugin is good again.
func (e *Env) outChannels() []ChannelSpool {
	if e.Approval == nil || len(e.Channels) == 0 {
		// One channel (or no approvers loaded): the first.
		return e.allChannels()[:1]
	}
	var out, refused []ChannelSpool
	for _, c := range e.allChannels() {
		switch {
		case !e.Approval.Uses(c.Name):
		case e.badChannels[c.Name] != nil:
			refused = append(refused, c)
		default:
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return refused
	}
	return out
}

// send writes one message to the outbox of each channel of chs, with
// the IDs of the instance's approvers on that channel: a channel with
// private_chats sends it only to them (DESIGN.md section 30). first is
// true when the message is in the outbox of the first channel of the host.
// When no channel serves the instance the text goes to the journal.
func (e *Env) send(chs []ChannelSpool, m spool.Message, what string) (first bool) {
	if e.noChannel() {
		e.logText(m.Text)
		return false
	}
	for _, c := range chs {
		if e.Approval != nil {
			m.Approvers = e.Approval.IDs(c.Name)
		}
		if _, err := c.Spool.Send(c.Owners.ListenerGID, m); err != nil {
			e.Log.Error("write "+what+" to the outbox", "channel", c.Name, "err", err)
		} else if c.Name == e.allChannels()[0].Name {
			first = true
		}
	}
	return first
}

// noChannel is true when no channel serves this instance: the host has no bot
// (NoBot), or listener.toml does not list the instance (unserved).
func (e *Env) noChannel() bool { return e.NoBot != nil || e.unserved }

// logText writes the text of a message to the journal, when no channel serves
// the instance (noChannel): nobody would read or remove a file in the outbox,
// and some reasons are only in the message.
func (e *Env) logText(text string) {
	why := "no bot sends this message"
	if e.unserved {
		why = "no channel sends this message, as listener.toml does not list this instance"
	}
	e.Log.Info(why, "text", message.Plain(text))
}

// notListed says why nobody can approve an unserved instance, and the fix.
func (e *Env) notListed() string {
	return e.listener.Path + " does not list " + e.Cfg.Name + " in instances, so no channel serves it and nobody can approve. Fix: add it there, run pullgate listener accept, then systemctl restart pullgate-listen.service (and pullgate-channel@NAME.service of each other channel)"
}

// leaveChannels ends what an unserved instance still has in a channel, at
// each run and apply (DESIGN.md section 8). The caller holds the lock and saw
// that listener.toml is still the same (configChanged).
//
// It closes every question that was asked, so that no tap on it counts; its
// commit is asked again when the instance is in the list. Then it empties the
// outboxes, so that a channel never sends old messages when the instance is
// added to the list; their texts go to the journal. The state is saved first:
// a question whose message is gone must not stay open.
func (e *Env) leaveChannels() error {
	if !e.unserved {
		return nil
	}
	st, err := e.Dir.Load()
	if err != nil {
		return err
	}
	n, reapply := len(st.Questions), false
	st.Questions = slices.DeleteFunc(st.Questions, func(q state.Question) bool {
		if q.Auto {
			return false // it went to no channel
		}
		e.Log.Warn("a question is closed: "+e.notListed(), "question", q.ID, "sha", q.SHA)
		e.unmarkAsked(st, q.SHA)
		reapply = reapply || q.Reapply
		return true
	})
	if reapply {
		e.resendDrift()
	}
	if len(st.Questions) != n {
		if err := e.Dir.Save(st); err != nil {
			return err
		}
	}
	drift := false
	for _, c := range e.places() {
		msgs, bad, err := c.Spool.DropOutbox(e.UID)
		for _, m := range msgs {
			drift = drift || m.Kind == spool.KindDrift || strings.Contains(m.Text, driftFound)
			e.Log.Warn("removed a message from the outbox that no channel took, as listener.toml does not list this instance", "channel", c.Name, "text", message.Plain(m.Text))
		}
		if bad > 0 {
			e.Log.Warn("removed files from the outbox that are no message of root; they were not read", "channel", c.Name, "files", bad)
		}
		if err != nil {
			e.Log.Error("the outbox cannot be emptied: a channel would send its old messages when listener.toml lists this instance", "channel", c.Name, "err", err)
		}
	}
	if drift {
		e.resendDrift()
	}
	return nil
}

// places are the spools of every channel of listener.toml, also of one that
// UseChannels left out, as its user cannot be looked up. They have no Owners.
func (e *Env) places() []ChannelSpool {
	out := []ChannelSpool{{Name: e.allChannels()[0].Name, Spool: e.Spool}}
	for i, c := range e.listener.Channels {
		if i > 0 {
			out = append(out, ChannelSpool{Name: c.Name, Spool: spool.Dirs{Base: config.ChannelSpool(e.Spool.Base, i), Name: e.Cfg.Name}})
		}
	}
	return out
}

// refuseChannels looks at the plugin of every channel again, under the
// lock: the owner may have removed or changed one while this start waited
// for it. A channel that was refused before the wait stays refused in this
// start: what it wrote meanwhile must not count. What a refused channel
// wrote is removed, and the questions that it got are closed for it, so a
// decision that it writes now never counts later, when the plugin is good
// again. It returns how many requests it removed. A refused first channel
// is an error.
func (e *Env) refuseChannels() (requests int, err error) {
	if e.checkPlugins == nil {
		return 0, nil // no listener.toml: no bot, or a test
	}
	bad := e.checkPlugins()
	maps.Copy(bad, e.badChannels)
	e.badChannels = bad
	if len(bad) == 0 {
		return 0, nil
	}
	first := plugin.FirstRefused(e.listener, bad)
	_, requests = plugin.DropRefused(e.Log, e.Spool.Base, e.Cfg.Name, e.listener, e.badChannels)
	if st, err := e.Dir.Load(); err != nil {
		// The caller loads it too, and stops there.
		e.Log.Error("the questions of a refused channel cannot be closed", "err", err)
	} else if e.closeRefused(st, first != nil) {
		if err := e.Dir.Save(st); err != nil {
			return requests, err
		}
	}
	if first != nil && requests > 0 {
		// One may have been a tap on the button of a drift notice.
		e.resendDrift()
	}
	return requests, first
}

// closeRefused takes the refused channels out of every question of st. A
// question with no channel left is removed, and its commit is asked again
// when the plugin is good. With first, the first channel is refused, so
// nothing is applied, and the approval of the auto mode goes too: its file
// would start the apply again and again. It reports whether st changed.
func (e *Env) closeRefused(st *state.State, first bool) (changed bool) {
	keep := st.Questions[:0]
	for _, q := range st.Questions {
		var left []string // of an auto question: it went to no channel
		if !q.Auto {
			left = plugin.StillAsked(q.Channels, e.listener, e.badChannels)
		}
		switch {
		case q.Auto && !first:
		case len(left) == 0:
			e.Log.Warn("a question is closed: every channel that got it is refused. The commit is asked again when the plugin is good", "question", q.ID, "sha", q.SHA, "auto", q.Auto)
			e.unmarkAsked(st, q.SHA)
			if q.Open && q.Reapply {
				e.resendDrift()
			}
			changed = true
			continue
		case len(q.Channels) > len(left):
			q.Channels, changed = left, true
		}
		keep = append(keep, q)
	}
	st.Questions = keep
	if first {
		if err := os.Remove(e.Dir.AutoFile()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			e.Log.Error("the approval of the auto mode cannot be removed", "err", err)
		}
	}
	return changed
}

// drainUnused removes the spools of this instance that no channel uses.
func (e *Env) drainUnused() {
	DrainUnused(e.Spool.Base, e.Cfg.Name, e.configured, e.UID, e.Log)
}

// hasCheck is true when a channel wrote a request that root has not
// taken yet. A refused channel counts: its files must go, or they start
// the run again and again. So does a /pause that a run took and did not end.
func (e *Env) hasCheck() bool {
	return slices.ContainsFunc(e.allChannels(), func(c ChannelSpool) bool { return c.Spool.HasCheck() || c.Spool.HoldsPause() })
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
