package listener

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/telegram/faketg"
)

// newPrivate is a listener with private_chats = true: no chat_id, and
// each approver in their own private chat (code6x/pullgate#164).
func newPrivate(t *testing.T) *lfix {
	f := newL(t)
	f.l.Cfg.ChatID = 0
	f.l.Cfg.PrivateChats = true
	return f
}

// sentSince are the messages that the bot sent or edited after the
// first n.
func (f *lfix) sentSince(n int) []faketg.Sent {
	return f.tg.Messages()[n:]
}

// askPrivate puts a question for the approver IDs ids in the outbox and
// lets the listener send it. It returns the copy in each chat.
func (f *lfix) askPrivate(id int64, c string, ids ...string) map[int64]int64 {
	f.t.Helper()
	n := len(f.tg.Messages())
	if _, err := f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: id, Code: c, Approvers: ids, Expires: f.now.Add(time.Hour), Text: "pullgate on <b>example-host</b>\nApply this commit?"}); err != nil {
		f.t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	out := map[int64]int64{}
	for _, m := range f.sentSince(n) {
		if m.Method != "sendMessage" || len(m.Buttons) != 2 || m.Buttons[0].CallbackData != "a:"+c {
			f.f("the question was not sent with two buttons: %+v", m)
		}
		if _, ok := out[m.Chat]; ok {
			f.f("two copies in one chat: %+v", m)
		}
		out[m.Chat] = m.ID
	}
	return out
}

func lastAnswer(f *lfix) string {
	a := f.tg.CallbackAnswers()
	return a[len(a)-1]
}

// TestPrivateOneMessageForEachApprover: a question goes to the private
// chat of each approver that root names, and to nobody else.
func TestPrivateOneMessageForEachApprover(t *testing.T) {
	f := newPrivate(t)
	ids := []string{strconv.Itoa(owner), strconv.Itoa(helper)}
	got := f.askPrivate(1, code, ids...)
	if len(got) != 2 || got[owner] == 0 || got[helper] == 0 {
		t.Fatalf("one copy for each approver that root names: %v", got)
	}
	// Without IDs (root could not load the approvers): only the
	// approvers with update = true.
	if got := f.askPrivate(4, "defghijklmnopqrstuvwxy"); len(got) != 1 || got[owner] == 0 {
		t.Fatalf("a question without approvers goes to the owner only: %v", got)
	}
	got = f.askPrivate(2, "bcdefghijklmnopqrstuvw", strconv.Itoa(helper))
	if len(got) != 1 || got[helper] == 0 {
		t.Fatalf("only the approvers that root names: %v", got)
	}
	// An ID that is no approver of the channel gets nothing.
	n := len(f.tg.Messages())
	if _, err := f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: 3, Code: "cdefghijklmnopqrstuvwx", Approvers: []string{"444"}, Expires: f.now.Add(time.Hour), Text: "x"}); err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	if s := f.sentSince(n); len(s) != 0 {
		t.Fatalf("a stranger must get nothing: %+v", s)
	}
}

// TestPrivateTapCountsOnlyInTheTappersOwnChat: a tap counts only from the
// tapper's own private chat, on the copy sent there. The first tap wins
// and edits every copy, with the name and without buttons.
func TestPrivateTapCountsOnlyInTheTappersOwnChat(t *testing.T) {
	f := newPrivate(t)
	got := f.askPrivate(1, code, strconv.Itoa(owner), strconv.Itoa(helper))
	// The helper taps the owner's copy: not the helper's chat.
	f.tap(helper, owner, got[owner], "a:"+code)
	// The helper taps in the own chat, but with the owner's message.
	f.tap(helper, helper, got[owner], "a:"+code)
	// A group with the same message ID.
	f.tap(helper, -100, got[helper], "a:"+code)
	// A stranger in the own private chat.
	f.tap(444, 444, got[helper], "a:"+code)
	if es := f.approvals(); len(es) != 0 {
		t.Fatalf("no tap counts outside the tapper's own copy: %+v", es)
	}
	n := len(f.tg.Messages())
	f.tap(helper, helper, got[helper], "s:"+code)
	if es := f.approvals(); len(es) != 1 || es[0].Approval.Action != "skip" || es[0].Approval.Approver != strconv.Itoa(helper) {
		t.Fatalf("the helper's tap in the own chat counts: %+v", es)
	}
	edits := map[int64]bool{}
	for _, m := range f.sentSince(n) {
		if m.Method != "editMessageText" || !strings.Contains(m.Text, "Skipped by helper.") || len(m.Buttons) != 0 {
			t.Fatalf("every copy is edited, with the name and no buttons: %+v", m)
		}
		edits[m.Chat] = true
	}
	if !edits[owner] || !edits[helper] || len(edits) != 2 {
		t.Fatalf("every copy is edited: %v", edits)
	}
	// The owner's late tap on the own copy does nothing.
	f.tap(owner, owner, got[owner], "a:"+code)
	if es := f.approvals(); len(es) != 0 {
		t.Fatalf("the first tap wins: %+v", es)
	}
	if a := lastAnswer(f); a != "Already decided by helper." {
		t.Fatalf("a late tap: %q", a)
	}
}

// TestPrivateNoticesReachTheApproversOfTheInstance: notices, replies,
// edits, drift notices, host check, update, add and reboot messages go to the
// private chats of the approvers that may act on them.
func TestPrivateNoticesReachTheApproversOfTheInstance(t *testing.T) {
	f := newPrivate(t)
	f.l.Cfg.Approvers[1].Reboot = true // the helper may reboot, not update
	f.l.Cfg.HostCheck = &config.HostCheck{}
	own := spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}
	dirs := map[string]spool.Dirs{inst: f.d}
	for _, n := range []string{spool.HostName, spool.SelfName, spool.AddName, spool.RebootName} {
		d := spool.Dirs{Base: f.d.Base, Name: n}
		if err := d.Ensure(uint32(os.Geteuid()), own); err != nil {
			t.Fatal(err)
		}
		dirs[n] = d
	}
	chats := func(folder string, m spool.Message) map[int64]faketg.Sent {
		t.Helper()
		n := len(f.tg.Messages())
		if _, err := dirs[folder].Send(os.Getegid(), m); err != nil {
			t.Fatal(err)
		}
		f.l.Outbox(context.Background())
		out := map[int64]faketg.Sent{}
		for _, s := range f.sentSince(n) {
			out[s.Chat] = s
		}
		return out
	}
	only := func(what string, got map[int64]faketg.Sent, want ...int64) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: %v, want %v", what, got, want)
		}
		for _, w := range want {
			if _, ok := got[w]; !ok {
				t.Fatalf("%s: %v, want %v", what, got, want)
			}
		}
	}
	only("a notice of the instance", chats(inst, spool.Message{Kind: spool.KindNotice, Text: "n", Approvers: []string{strconv.Itoa(helper)}}), helper)
	only("a notice without approvers", chats(inst, spool.Message{Kind: spool.KindNotice, Text: "n"}), owner)
	only("a host check notice", chats(spool.HostName, spool.Message{Kind: spool.KindNotice, Text: "h"}), owner, helper)
	only("an update notice", chats(spool.SelfName, spool.Message{Kind: spool.KindNotice, Text: "u"}), owner)
	only("an add notice", chats(spool.AddName, spool.Message{Kind: spool.KindNotice, Text: "a"}), owner)
	// Also when a message names an approver without update = true.
	only("an add notice with IDs", chats(spool.AddName, spool.Message{Kind: spool.KindNotice, Text: "a", Approvers: []string{strconv.Itoa(owner), strconv.Itoa(helper)}}), owner)
	only("an add question that expired", chats(spool.AddName, spool.Message{Kind: spool.KindAsk, Question: 9, Code: strings.Repeat("e", 22), Expires: f.now.Add(-time.Second), Text: "add?"}), owner)
	only("a reboot notice", chats(spool.RebootName, spool.Message{Kind: spool.KindNotice, Text: "r"}), helper)
	d := chats(inst, spool.Message{Kind: spool.KindDrift, Text: "pullgate on <b>example-host</b>\n⚠ Drift", Expires: f.now.Add(time.Hour), Approvers: []string{strconv.Itoa(owner)}})
	only("a drift notice", d, owner)
	only("a drift notice without its button", chats(inst, spool.Message{Kind: spool.KindNotice, Text: "⚠ Drift", Approvers: []string{strconv.Itoa(helper)}}), helper)
	if len(d[owner].Buttons) != 1 || d[owner].Buttons[0].CallbackData != ReapplyData {
		t.Fatalf("the drift notice has its button: %+v", d[owner])
	}
	// A reply goes to each copy of its question, as a reply to it.
	got := f.askPrivate(1, code, strconv.Itoa(owner), strconv.Itoa(helper))
	r := chats(inst, spool.Message{Kind: spool.KindReply, Question: 1, Text: "✅ Applied", Approvers: []string{strconv.Itoa(owner)}})
	only("a reply", r, owner, helper)
	if r[owner].ReplyTo != got[owner] || r[helper].ReplyTo != got[helper] {
		t.Fatalf("a reply answers each copy: %+v", r)
	}
	// Root's edit changes every copy.
	e := chats(inst, spool.Message{Kind: spool.KindEdit, Question: 1, Text: "closed"})
	only("an edit", e, owner, helper)
	if e[owner].ID != got[owner] || e[helper].ID != got[helper] || e[owner].Method != "editMessageText" {
		t.Fatalf("the edit changes each copy: %+v", e)
	}
}

// TestPrivateDriftTapInTheOwnChat: the re-apply button counts only in the
// tapper's own chat, and the tap edits every copy.
func TestPrivateDriftTapInTheOwnChat(t *testing.T) {
	f := newPrivate(t)
	n := len(f.tg.Messages())
	ids := []string{strconv.Itoa(owner), strconv.Itoa(helper)}
	if _, err := f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindDrift, Expires: f.now.Add(time.Hour), Approvers: ids, Text: "pullgate on <b>example-host</b>\n⚠ Drift"}); err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	copies := map[int64]int64{}
	for _, m := range f.sentSince(n) {
		copies[m.Chat] = m.ID
	}
	if len(copies) != 2 {
		t.Fatalf("a copy for each approver: %v", copies)
	}
	f.tap(helper, owner, copies[owner], ReapplyData)
	if _, ok := f.checkFiles()[spool.RequestReapply]; ok {
		t.Fatal("a tap in another approver's chat must not count")
	}
	n = len(f.tg.Messages())
	f.tap(helper, helper, copies[helper], ReapplyData)
	if _, ok := f.checkFiles()[spool.RequestReapply]; !ok {
		t.Fatal("the tap in the own chat counts")
	}
	edits := 0
	for _, m := range f.sentSince(n) {
		if m.Method == "editMessageText" && len(m.Buttons) == 0 {
			edits++
		}
	}
	if edits != 2 {
		t.Fatalf("every copy loses its button: %d", edits)
	}
}

// TestPrivateCommandsInTheOwnChat: a command counts only in the sender's
// own private chat, and the answer goes there. A group or a stranger
// gets no answer.
func TestPrivateCommandsInTheOwnChat(t *testing.T) {
	f := newPrivate(t)
	n := len(f.tg.Messages())
	f.say(helper, -100, "/check", false)
	f.say(444, 444, "/check", false)
	f.say(444, 444, "/help", false)
	if f.d.HasCheck() || len(f.sentSince(n)) != 0 {
		t.Fatalf("a group or a stranger gets nothing: %+v", f.sentSince(n))
	}
	f.say(helper, helper, "/check", false)
	if !f.d.HasCheck() {
		t.Fatal("the helper's /check in the own chat counts")
	}
	s := f.sentSince(n)
	if len(s) != 1 || s[0].Chat != helper {
		t.Fatalf("the answer goes to the sender's chat: %+v", s)
	}
}

// TestPrivateAChatThatFailsGetsItsCopyLater: when one approver's chat
// fails for a while, the others get the question at once, the outbox file
// stays, and the next round sends only the missing copy. The copies
// survive a restart.
func TestPrivateAChatThatFailsGetsItsCopyLater(t *testing.T) {
	f := newPrivate(t)
	f.tg.RefuseChats = map[int64]int{helper: 502}
	ids := []string{strconv.Itoa(owner), strconv.Itoa(helper)}
	n := len(f.tg.Messages())
	name, err := f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: 1, Code: code, Approvers: ids, Expires: f.now.Add(time.Hour), Text: "pullgate on <b>example-host</b>\nApply this commit?"})
	if err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	if s := f.sentSince(n); len(s) != 1 || s[0].Chat != owner {
		t.Fatalf("the owner gets the question at once: %+v", s)
	}
	if !f.d.OutboxHas(name) {
		t.Fatal("the outbox file stays for the chat that failed")
	}
	// A restart: the saved copy is still known.
	f.l = &Listener{Cfg: f.l.Cfg, TG: f.l.TG, Log: f.l.Log, Now: f.l.Now}
	if err := f.l.Load(); err != nil {
		t.Fatal(err)
	}
	f.tg.RefuseChats = nil
	n = len(f.tg.Messages())
	f.l.Outbox(context.Background())
	s := f.sentSince(n)
	if len(s) != 1 || s[0].Chat != helper || len(s[0].Buttons) != 2 {
		t.Fatalf("only the missing copy is sent: %+v", s)
	}
	f.tap(helper, helper, s[0].ID, "a:"+code)
	if es := f.approvals(); len(es) != 1 {
		t.Fatalf("the late copy counts: %+v", es)
	}
}

// TestPrivateUpdateQuestionOnlyToUpdateApprovers: a question about an
// update goes only to the approvers with update = true, and only they
// may tap it.
func TestPrivateUpdateQuestionOnlyToUpdateApprovers(t *testing.T) {
	f := newPrivate(t)
	self := spool.Dirs{Base: f.d.Base, Name: spool.SelfName}
	if err := self.Ensure(uint32(os.Geteuid()), spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	n := len(f.tg.Messages())
	if _, err := self.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: 1, Code: code, Expires: f.now.Add(time.Hour), Text: "pullgate on <b>example-host</b>\nUpdate?"}); err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	s := f.sentSince(n)
	if len(s) != 1 || s[0].Chat != owner {
		t.Fatalf("only the owner (update = true) gets it: %+v", s)
	}
	f.tap(helper, helper, s[0].ID, "a:"+code)
	if es, _ := self.TakeApprovals(os.Geteuid(), 0); len(es) != 0 {
		t.Fatalf("the helper cannot tap it: %+v", es)
	}
	f.tap(owner, owner, s[0].ID, "a:"+code)
	if es, _ := self.TakeApprovals(os.Geteuid(), 0); len(es) != 1 {
		t.Fatalf("the owner's tap counts: %+v", es)
	}
}

// TestPrivateAdd: with private_chats, /add counts only in the sender's
// own private chat, and its question goes only to the approvers with
// update = true; only their taps count, in their own chat.
func TestPrivateAdd(t *testing.T) {
	f := newPrivate(t)
	ad := spool.Dirs{Base: f.d.Base, Name: spool.AddName}
	if err := ad.Ensure(uint32(os.Geteuid()), spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	addOptIn(f)
	for _, text := range []string{"/add", "/add\n" + addBody} {
		f.say(owner, -100, text, false)    // a group
		f.say(owner, helper, text, false)  // the chat of another approver
		f.say(helper, helper, text, false) // no update = true
		f.say(999, 999, text, false)       // a stranger
		f.say(owner, owner, text, true)    // edited
		if got := rebootFiles(t, ad); len(got) != 0 {
			t.Fatalf("%q must write no request: %v", text, got)
		}
	}
	f.say(owner, owner, "/add", false)
	if got := rebootFiles(t, ad); len(got) != 1 {
		t.Fatalf("the owner's /add in the own chat counts: %v", got)
	}
	n := len(f.tg.Messages())
	if _, err := ad.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: 1, Code: code, Expires: f.now.Add(time.Hour), Text: "pullgate on <b>example-host</b>\nAdd?"}); err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	s := f.sentSince(n)
	if len(s) != 1 || s[0].Chat != owner || len(s[0].Buttons) != 2 {
		t.Fatalf("only the owner (update = true) gets the question: %+v", s)
	}
	f.tap(helper, helper, s[0].ID, "a:"+code)
	f.tap(helper, owner, s[0].ID, "a:"+code)
	f.tap(owner, -100, s[0].ID, "a:"+code)
	if es, _ := ad.TakeApprovals(os.Geteuid(), 0); len(es) != 0 {
		t.Fatalf("those taps must not count: %+v", es)
	}
	f.tap(owner, owner, s[0].ID, "a:"+code)
	if es, _ := ad.TakeApprovals(os.Geteuid(), 0); len(es) != 1 || es[0].Approval.Action != "apply" {
		t.Fatalf("the owner's tap counts: %+v", es)
	}
}

// TestPrivateResultNotToAFormerApprover: an approver who lost
// update = true after the question gets no result of the add or the
// update, and the other one gets it as a reply to the own copy.
func TestPrivateResultNotToAFormerApprover(t *testing.T) {
	for _, folder := range []string{spool.AddName, spool.SelfName} {
		f := newPrivate(t)
		f.l.Cfg.Approvers[1].Update = true
		d := spool.Dirs{Base: f.d.Base, Name: folder}
		if err := d.Ensure(uint32(os.Geteuid()), spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
			t.Fatal(err)
		}
		n := len(f.tg.Messages())
		if _, err := d.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: 1, Code: code, Expires: f.now.Add(time.Hour), Text: "?"}); err != nil {
			t.Fatal(err)
		}
		f.l.Outbox(context.Background())
		ask := map[int64]int64{}
		for _, s := range f.sentSince(n) {
			ask[s.Chat] = s.ID
		}
		if len(ask) != 2 {
			t.Fatalf("%s: both approvers get the question: %v", folder, ask)
		}
		f.l.Cfg.Approvers[1].Update = false
		n = len(f.tg.Messages())
		if _, err := d.Send(os.Getegid(), spool.Message{Kind: spool.KindReply, Question: 1, Text: "done"}); err != nil {
			t.Fatal(err)
		}
		f.l.Outbox(context.Background())
		if s := f.sentSince(n); len(s) != 1 || s[0].Chat != owner || s[0].ReplyTo != ask[owner] {
			t.Fatalf("%s: the result goes to the owner only: %+v", folder, s)
		}
	}
}

// TestPrivateMenuForEachApprover: the command menu is set in the private
// chat of each approver of the channel.
func TestPrivateMenuForEachApprover(t *testing.T) {
	f := newPrivate(t)
	f.l.setMenu(context.Background())
	for _, c := range []int64{owner, helper} {
		if m, _ := f.tg.Menu(c); len(m) == 0 {
			t.Fatalf("no menu in the chat of %d", c)
		}
	}
}

// TestPrivateAMissingCopyThatNeverComes: when the question expires while
// one chat still fails, the question counts as sent (the others got it):
// no "expired" notice, and the outbox file goes.
func TestPrivateAMissingCopyThatNeverComes(t *testing.T) {
	f := newPrivate(t)
	f.tg.RefuseChats = map[int64]int{helper: 502}
	ids := []string{strconv.Itoa(owner), strconv.Itoa(helper)}
	name, err := f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: 1, Code: code, Approvers: ids, Expires: f.now.Add(time.Hour), Text: "pullgate on <b>example-host</b>\nApply this commit?"})
	if err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	f.now = f.now.Add(2 * time.Hour)
	n := len(f.tg.Messages())
	f.l.Outbox(context.Background())
	if s := f.sentSince(n); len(s) != 0 {
		t.Fatalf("no notice after the expiry: %+v", s)
	}
	if f.d.OutboxHas(name) {
		t.Fatal("the outbox file goes")
	}
}

// TestARemovedApproverCanDoNothing: after pullgate approver remove the
// channel restarts with the new config. The removed person's old buttons
// and commands then do nothing, also in their own private chat and on a
// copy sent before the removal (code6x/pullgate#164).
func TestARemovedApproverCanDoNothing(t *testing.T) {
	f := newPrivate(t)
	got := f.askPrivate(1, code, strconv.Itoa(owner), strconv.Itoa(helper))
	// The restart: the same state, a config without the helper.
	cfg := *f.l.Cfg
	cfg.Approvers = cfg.Approvers[:1]
	f.l = &Listener{Cfg: &cfg, TG: f.l.TG, Log: f.l.Log, Now: f.l.Now}
	if err := f.l.Load(); err != nil {
		t.Fatal(err)
	}
	n := len(f.tg.Messages())
	f.tap(helper, helper, got[helper], "a:"+code)
	f.tap(helper, helper, got[helper], "s:"+code)
	for _, text := range []string{"/status", "/pause " + inst, "/resume " + inst, "/help"} {
		f.say(helper, helper, text, false)
	}
	if es := f.approvals(); len(es) != 0 {
		t.Fatalf("a removed approver's tap must not count: %+v", es)
	}
	if f.d.HasCheck() {
		t.Fatal("a removed approver's command must write no request")
	}
	if s := f.sentSince(n); len(s) != 0 {
		t.Fatalf("a removed approver gets no reply: %+v", s)
	}
	// The owner still decides.
	f.tap(owner, owner, got[owner], "a:"+code)
	if es := f.approvals(); len(es) != 1 || es[0].Approval.Approver != strconv.Itoa(owner) {
		t.Fatalf("the owner's tap counts: %+v", es)
	}
}
