package listener

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/spool"
)

// put writes m to the outbox of d and returns the name of its file.
func (f *lfix) put(d spool.Dirs, m spool.Message) string {
	f.t.Helper()
	n, err := d.Send(os.Getegid(), m)
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

// chatsSince are the chats of the messages after the first n.
func (f *lfix) chatsSince(n int) []int64 {
	var out []int64
	for _, m := range f.sentSince(n) {
		out = append(out, m.Chat)
	}
	return out
}

const third = 555

// newPrivate3 has a third approver, so that one chat can fail for a
// while, one for good, and one get the message.
func newPrivate3(t *testing.T) (*lfix, []string) {
	f := newPrivate(t)
	a := f.l.Cfg.Approvers[1]
	a.Name, a.ID = "third", strconv.Itoa(third)
	f.l.Cfg.Approvers = append(f.l.Cfg.Approvers, a)
	return f, []string{strconv.Itoa(owner), strconv.Itoa(helper), strconv.Itoa(third)}
}

// TestAChatThatFailsForAWhileIsNotLost: a 5xx or a 429 at one chat keeps
// the outbox file, whatever the other chats answer and in any order. The
// next round sends only the missing copy (code6x/pullgate#195).
func TestAChatThatFailsForAWhileIsNotLost(t *testing.T) {
	kinds := map[string]spool.Message{
		"question": {Kind: spool.KindAsk, Question: 1, Code: code, Text: "Apply?"},
		"notice":   {Kind: spool.KindNotice, Text: "the apply failed"},
		"reply":    {Kind: spool.KindReply, Question: 9, Text: "the apply failed"},
		"drift":    {Kind: spool.KindDrift, Text: "drift"},
	}
	cases := map[string]struct {
		slow, gone int64
		code       int
	}{
		"failing first, 502": {owner, helper, 502},
		"failing first, 429": {owner, third, 429},
		"failing last, 502":  {third, owner, 502},
		"failing last, 429":  {helper, owner, 429},
	}
	for kind, m := range kinds {
		for name, tt := range cases {
			t.Run(kind+"/"+name, func(t *testing.T) {
				f, ids := newPrivate3(t)
				good := int64(owner + helper + third - int(tt.slow) - int(tt.gone))
				m := m
				m.Approvers, m.Expires = ids, f.now.Add(time.Hour)
				f.tg.RefuseChats = map[int64]int{tt.slow: tt.code, tt.gone: 403}
				file := f.put(f.d, m)
				for range 3 {
					f.l.Outbox(context.Background())
				}
				if got := f.chatsSince(0); len(got) != 1 || got[0] != good {
					t.Fatalf("one copy, to %d only: %v", good, got)
				}
				if !f.d.OutboxHas(file) {
					t.Fatal("the outbox file stays for the chat that failed for a while")
				}
				f.tg.RefuseChats = map[int64]int{tt.gone: 403}
				f.l.Outbox(context.Background())
				f.l.Outbox(context.Background())
				if got := f.chatsSince(1); len(got) != 1 || got[0] != tt.slow {
					t.Fatalf("only the missing copy, to %d: %v", tt.slow, got)
				}
				if f.d.OutboxHas(file) {
					t.Fatal("a chat that refuses for good must not hold the file")
				}
				if sent, found := f.d.PeekReceipt(os.Geteuid(), file); !sent || !found {
					t.Fatalf("receipt: sent %v, found %v", sent, found)
				}
				if len(f.l.delivered) != 0 {
					t.Fatalf("the memory of a removed file goes: %v", f.l.delivered)
				}
			})
		}
	}
}

// TestNobodyGotIt: no chat got the message, and one of the errors is
// worth another try.
func TestNobodyGotIt(t *testing.T) {
	for _, slow := range []int64{owner, helper} {
		gone := int64(owner + helper - int(slow))
		f := newPrivate(t)
		f.tg.RefuseChats = map[int64]int{slow: 502, gone: 403}
		f.put(f.d, spool.Message{Kind: spool.KindAsk, Question: 1, Code: code, Approvers: []string{strconv.Itoa(owner), strconv.Itoa(helper)}, Expires: f.now.Add(time.Hour), Text: "Apply?"})
		f.l.Outbox(context.Background())
		f.tg.RefuseChats = map[int64]int{gone: 403}
		f.l.Outbox(context.Background())
		s := f.sentSince(0)
		if len(s) != 1 || s[0].Chat != slow {
			t.Fatalf("chat %d never gets the question: %+v", slow, s)
		}
		f.tap(slow, slow, s[0].ID, "a:"+code)
		if es := f.approvals(); len(es) != 1 {
			t.Fatalf("the late copy counts: %+v", es)
		}
	}
}

// TestAnEditIsTriedAgain: an old copy must not keep its buttons because
// another chat refuses for good.
func TestAnEditIsTriedAgain(t *testing.T) {
	for _, slow := range []int64{owner, helper} {
		gone := int64(owner + helper - int(slow))
		f := newPrivate(t)
		ids := []string{strconv.Itoa(owner), strconv.Itoa(helper)}
		f.askPrivate(1, code, ids...)
		f.tg.RefuseEdits = map[int64]int{slow: 502, gone: 403}
		file := f.put(f.d, spool.Message{Kind: spool.KindEdit, Question: 1, Approvers: ids, Text: "closed"})
		f.l.Outbox(context.Background())
		if !f.d.OutboxHas(file) {
			t.Fatal("the edit is tried again")
		}
		n := len(f.tg.Messages())
		f.tg.RefuseEdits = map[int64]int{gone: 403}
		f.l.Outbox(context.Background())
		if s := f.sentSince(n); len(s) != 1 || s[0].Chat != slow || s[0].Method != "editMessageText" {
			t.Fatalf("the copy of %d is edited: %+v", slow, s)
		}
		if f.d.OutboxHas(file) {
			t.Fatal("a chat that refuses for good must not hold the edit")
		}
	}
}

// TestADriftNoticeTappedBeforeTheLastCopy: one tap per notice. A copy that
// comes late must not bring the button back.
func TestADriftNoticeTappedBeforeTheLastCopy(t *testing.T) {
	f := newPrivate(t)
	f.tg.RefuseChats = map[int64]int{helper: 502}
	file := f.put(f.d, spool.Message{Kind: spool.KindDrift, Approvers: []string{strconv.Itoa(owner), strconv.Itoa(helper)}, Expires: f.now.Add(time.Hour), Text: "drift"})
	f.l.Outbox(context.Background())
	s := f.sentSince(0)
	if len(s) != 1 || s[0].Chat != owner {
		t.Fatalf("the owner gets it at once: %+v", s)
	}
	f.tap(owner, owner, s[0].ID, ReapplyData)
	if a := lastAnswer(f); a != "Re-apply asked." {
		t.Fatalf("the tap counts: %q", a)
	}
	f.tg.RefuseChats = nil
	n := len(f.tg.Messages())
	f.l.Outbox(context.Background())
	if s := f.sentSince(n); len(s) != 0 || len(f.l.st.Drift) != 0 || f.d.OutboxHas(file) {
		t.Fatalf("no new button after the tap: %+v", s)
	}
}

// noSave makes the state file one that cannot be written, as on a full
// disk. It returns a function that ends that.
func (f *lfix) noSave() func() {
	f.t.Helper()
	if os.Geteuid() == 0 {
		f.t.Skip("root can write everywhere")
	}
	old := f.l.Cfg.StateFile
	dir := filepath.Join(f.t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o500); err != nil {
		f.t.Fatal(err)
	}
	f.l.Cfg.StateFile = filepath.Join(dir, "state.json")
	return func() { f.l.Cfg.StateFile = old }
}

// TestFullDiskSendsANoticeOnce: a message that changes no state is sent
// once, with its receipt, while the state cannot be saved
// (code6x/pullgate#194).
func TestFullDiskSendsANoticeOnce(t *testing.T) {
	for _, kind := range []string{spool.KindNotice, spool.KindReply} {
		f := newL(t)
		f.noSave()
		file := f.put(f.d, spool.Message{Kind: kind, Question: 7, Text: "the apply failed"})
		for range 5 {
			f.l.Outbox(context.Background())
		}
		if n := len(f.tg.Messages()); n != 1 {
			t.Fatalf("%s: sent %d times in 5 rounds", kind, n)
		}
		if sent, found := f.d.PeekReceipt(os.Geteuid(), file); !sent || !found || f.d.OutboxHas(file) {
			t.Fatalf("%s: receipt sent %v, found %v", kind, sent, found)
		}
	}
}

// TestFullDiskKeepsAQuestion: a question and a notice with a button keep
// their file until the state is saved, are sent once, and still work.
func TestFullDiskKeepsAQuestion(t *testing.T) {
	for _, m := range []spool.Message{
		{Kind: spool.KindAsk, Question: 1, Code: code, Text: "Apply?"},
		{Kind: spool.KindDrift, Text: "drift"},
	} {
		f := newL(t)
		end := f.noSave()
		m.Expires = f.now.Add(time.Hour)
		file := f.put(f.d, m)
		for range 5 {
			f.l.Outbox(context.Background())
		}
		if n := len(f.tg.Messages()); n != 1 {
			t.Fatalf("%s: sent %d times in 5 rounds", m.Kind, n)
		}
		if _, found := f.d.PeekReceipt(os.Geteuid(), file); found || !f.d.OutboxHas(file) {
			t.Fatalf("%s: the file stays, with no receipt", m.Kind)
		}
		end()
		f.l.Outbox(context.Background())
		if sent, _ := f.d.PeekReceipt(os.Geteuid(), file); !sent || f.d.OutboxHas(file) || len(f.tg.Messages()) != 1 {
			t.Fatalf("%s: after a good save the file goes, with no second message", m.Kind)
		}
		// The saved state has it: after a restart the button works.
		f.l = &Listener{Cfg: f.l.Cfg, TG: f.l.TG, Log: f.l.Log, Now: f.l.Now}
		if err := f.l.Load(); err != nil {
			t.Fatal(err)
		}
		if len(f.l.st.Questions)+len(f.l.st.Drift) != 1 {
			t.Fatalf("%s: not in the saved state", m.Kind)
		}
	}
}

// TestFullDiskDoesNotHoldOtherInstances: a question of the first instance
// waits for the save, and the notice of the second goes out.
func TestFullDiskDoesNotHoldOtherInstances(t *testing.T) {
	f, d2 := newL2(t)
	f.noSave()
	ask := f.put(f.d, spool.Message{Kind: spool.KindAsk, Question: 1, Code: code, Expires: f.now.Add(time.Hour), Text: "Apply?"})
	note := f.put(d2, spool.Message{Kind: spool.KindNotice, Text: "of the second"})
	for range 3 {
		f.l.Outbox(context.Background())
	}
	ms := f.tg.Messages()
	if len(ms) != 2 || ms[1].Text != "of the second" {
		t.Fatalf("got %+v", ms)
	}
	if !f.d.OutboxHas(ask) || d2.OutboxHas(note) {
		t.Fatal("the question stays, the notice goes")
	}
}

// TestFullDiskPastTheExpiry: a question that was sent is never reported as
// "expired before it could be sent", also when its file stayed.
func TestFullDiskPastTheExpiry(t *testing.T) {
	f := newL(t)
	end := f.noSave()
	file := f.put(f.d, spool.Message{Kind: spool.KindAsk, Question: 1, Code: code, Expires: f.now.Add(time.Hour), Text: "Apply?"})
	f.l.Outbox(context.Background())
	// Also more than a day after the expiry, when a save would drop it.
	for range 3 {
		f.now = f.now.Add(20 * time.Hour)
		f.l.Outbox(context.Background())
	}
	end()
	f.l.Outbox(context.Background())
	if ms := f.tg.Messages(); len(ms) != 1 || ms[0].Text != "Apply?" {
		t.Fatalf("only the question: %+v", ms)
	}
	if sent, found := f.d.PeekReceipt(os.Geteuid(), file); !sent || !found {
		t.Fatalf("receipt: sent %v, found %v", sent, found)
	}
}

// TestDroppedAfterADay: one chat fails for a day. The file goes, and the
// receipt says sent only when another chat got the message.
func TestDroppedAfterADay(t *testing.T) {
	for _, some := range []bool{true, false} {
		f := newPrivate(t)
		f.tg.RefuseChats = map[int64]int{helper: 502}
		if !some {
			f.tg.RefuseChats[owner] = 502
		}
		file := f.put(f.d, spool.Message{Kind: spool.KindNotice, Approvers: []string{strconv.Itoa(owner), strconv.Itoa(helper)}, Text: "x"})
		// The age is in the name of the file: NANOSECONDS-RANDOM.json.
		_, rest, _ := strings.Cut(file, "-")
		old := fmt.Sprintf("%020d-%s", time.Now().Add(-25*time.Hour).UnixNano(), rest)
		if err := os.Rename(filepath.Join(f.d.Outbox(), file), filepath.Join(f.d.Outbox(), old)); err != nil {
			t.Fatal(err)
		}
		file = old
		f.l.Outbox(context.Background())
		if sent, found := f.d.PeekReceipt(os.Geteuid(), file); sent != some || !found || f.d.OutboxHas(file) {
			t.Fatalf("got by some %v: receipt sent %v, found %v", some, sent, found)
		}
	}
}
