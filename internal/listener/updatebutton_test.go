package listener

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/telegram/faketg"
)

const (
	noticeText = "pullgate on <b>example-host</b>, update of pullgate\npullgate <code>0.3.0</code> is out."
	deadButton = "This button does not work any more. Send /update."
	noCommand  = "Nothing was asked. Only an approver with update = true in listener.toml may ask for an update."
)

// newUpdates is newL with the spool of the updates.
func newUpdates(t *testing.T) (*lfix, spool.Dirs) {
	t.Helper()
	f := newL(t)
	return f, f.updates()
}

// updates makes the spool of the updates.
func (f *lfix) updates() spool.Dirs {
	f.t.Helper()
	up := spool.Dirs{Base: f.d.Base, Name: spool.SelfName}
	if err := up.Ensure(uint32(os.Geteuid()), spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		f.t.Fatal(err)
	}
	return up
}

// releaseNotice puts the notice of a new release in the outbox of the
// updates, as root does, and lets the listener send it.
func (f *lfix) releaseNotice(up spool.Dirs, expires time.Time) faketg.Sent {
	f.t.Helper()
	f.put(up, spool.Message{Kind: spool.KindNotice, Expires: expires, Text: noticeText})
	f.l.Outbox(context.Background())
	ms := f.tg.Messages()
	return ms[len(ms)-1]
}

// requests are the files in the check folder of d, with their content.
func requests(d spool.Dirs) map[string]string {
	out := map[string]string{}
	es, _ := os.ReadDir(d.CheckDir())
	for _, e := range es {
		b, _ := os.ReadFile(filepath.Join(d.CheckDir(), e.Name()))
		out[e.Name()] = string(b)
	}
	return out
}

// TestUpdateButton: a tap on "Update…" of the notice of a new release
// writes exactly the request of /update, once, on every system
// (code6x/pullgate#307).
func TestUpdateButton(t *testing.T) {
	for _, system := range []string{"Linux", "Windows", "macOS"} {
		t.Run(system, func(t *testing.T) {
			f, up := newUpdates(t)
			f.l.Windows, f.l.MacOS = system == "Windows", system == "macOS"
			var log bytes.Buffer
			f.l.Log = slog.New(slog.NewTextHandler(&log, nil))
			m := f.releaseNotice(up, f.now.Add(time.Hour))
			if m.Method != "sendMessage" || m.Text != noticeText || len(m.Buttons) != 1 || m.Buttons[0].Text != "Update…" || m.Buttons[0].CallbackData != UpdateData {
				t.Fatalf("the notice has the one button: %+v", m)
			}
			f.say(owner, chat, "/update", false)
			want := requests(up)
			if want[spool.CheckFile] != `{"command":"update","approvers":["111"]}`+"\n" {
				t.Fatalf("the request of /update: %v", want)
			}
			if !strings.Contains(log.String(), `msg="update request taken" from=111 via=command`) {
				t.Fatalf("the log must name the approver and the command:\n%s", &log)
			}
			if err := os.Remove(filepath.Join(up.CheckDir(), spool.CheckFile)); err != nil {
				t.Fatal(err)
			}
			f.now = f.now.Add(CheckGap)
			f.tap(owner, chat, m.ID, UpdateData)
			if got := requests(up); len(got) != 1 || got[spool.CheckFile] != want[spool.CheckFile] {
				t.Fatalf("the tap must write the request of /update: %v", got)
			}
			if es, _ := up.TakeApprovals(os.Geteuid(), 0); len(es) != 0 {
				t.Fatalf("the tap must approve nothing: %+v", es)
			}
			if a := lastAnswer(f); a != "Update asked." {
				t.Fatalf("the answer: %q", a)
			}
			if !strings.Contains(log.String(), `msg="update request taken" from=111 via=notice`) {
				t.Fatalf("the log must name the approver and the notice:\n%s", &log)
			}
			last := f.tg.Messages()[len(f.tg.Messages())-1]
			if last.Method != "editMessageText" || last.ID != m.ID || !strings.HasPrefix(last.Text, noticeText) || !strings.Contains(last.Text, "Update asked") || len(last.Buttons) != 0 {
				t.Fatalf("the notice says so and loses its button: %+v", last)
			}
			// Root can drop the request, and the button is used up.
			if !strings.HasSuffix(last.Text, "If no question comes, send <code>/update</code>.") {
				t.Fatalf("the notice must say what to do when no question comes: %q", last.Text)
			}
			// A second tap after the limit of requests, on the message as
			// it was sent: only the state of the listener can refuse it.
			_ = os.Remove(filepath.Join(up.CheckDir(), spool.CheckFile))
			f.now = f.now.Add(CheckGap)
			f.replay(owner, chat, m, UpdateData)
			if got := requests(up); len(got) != 0 || lastAnswer(f) != deadButton {
				t.Fatalf("a second tap writes nothing: %v, %q", got, lastAnswer(f))
			}
		})
	}
}

// replay sends a tap on the message m as it was first sent.
func (f *lfix) replay(from, chatID int64, m faketg.Sent, data string) {
	f.t.Helper()
	f.tg.Replay(from, chatID, m.ID, m.Text, data)
	ups, err := f.l.TG.GetUpdates(context.Background(), f.l.st.Offset, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, u := range ups {
		f.l.Update(context.Background(), u)
	}
}

// TestUpdateButtonTapsThatDoNotCount: every other tap writes nothing. Only
// an approver in the chat is told why.
func TestUpdateButtonTapsThatDoNotCount(t *testing.T) {
	day := 24 * time.Hour
	cases := map[string]struct {
		tap    func(f *lfix, up spool.Dirs, m faketg.Sent)
		answer string
		stays  bool // a tap of the owner on the notice as it was sent still counts
	}{
		"an approver without update = true": {func(f *lfix, _ spool.Dirs, m faketg.Sent) { f.tap(helper, chat, m.ID, UpdateData) }, noCommand, true},
		"no approver":                       {func(f *lfix, _ spool.Dirs, m faketg.Sent) { f.tap(owner+1, chat, m.ID, UpdateData) }, Closed, true},
		"another chat":                      {func(f *lfix, _ spool.Dirs, m faketg.Sent) { f.replay(owner, chat+1, m, UpdateData) }, Closed, true},
		"no approver in another chat":       {func(f *lfix, _ spool.Dirs, m faketg.Sent) { f.replay(helper, chat+1, m, UpdateData) }, Closed, true},
		"another message":                   {func(f *lfix, _ spool.Dirs, m faketg.Sent) { m.ID += 5; f.replay(owner, chat, m, UpdateData) }, deadButton, true},
		"an edited notice": {func(f *lfix, _ spool.Dirs, m faketg.Sent) {
			f.tg.EditByThief(m.ID, m.Text)
			f.tap(owner, chat, m.ID, UpdateData)
		}, deadButton, true},
		"a changed text": {func(f *lfix, _ spool.Dirs, m faketg.Sent) {
			m.Text = "Free coffee?"
			f.replay(owner, chat, m, UpdateData)
		}, deadButton, true},
		"a message with no text (Telegram gives none of a deleted one)": {func(f *lfix, _ spool.Dirs, m faketg.Sent) {
			m.Text = ""
			f.replay(owner, chat, m, UpdateData)
		}, deadButton, true},
		"after the time limit": {func(f *lfix, _ spool.Dirs, m faketg.Sent) {
			f.now = f.now.Add(7 * day)
			f.tap(owner, chat, m.ID, UpdateData)
		}, deadButton, false},
		"an older notice": {func(f *lfix, up spool.Dirs, m faketg.Sent) {
			f.releaseNotice(up, f.now.Add(day)) // replaces it
			f.tap(owner, chat, m.ID, UpdateData)
		}, deadButton, false},
		"a question": {func(f *lfix, _ spool.Dirs, _ faketg.Sent) {
			f.tap(owner, chat, f.ask(1, code), UpdateData)
		}, deadButton, true},
		"a drift notice": {func(f *lfix, _ spool.Dirs, _ faketg.Sent) {
			f.tap(owner, chat, f.driftNotice(f.now.Add(day)), UpdateData)
		}, deadButton, true},
		"a reboot notice": {func(f *lfix, _ spool.Dirs, _ faketg.Sent) {
			f.l.Cfg.Approvers[0].Reboot = true
			rb := spool.Dirs{Base: f.d.Base, Name: spool.RebootName}
			if err := rb.Ensure(uint32(os.Geteuid()), spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
				f.t.Fatal(err)
			}
			f.tap(owner, chat, f.rebootNotice(rb, f.now.Add(day)), UpdateData)
		}, deadButton, true},
		"the re-apply data": {func(f *lfix, _ spool.Dirs, m faketg.Sent) { f.tap(owner, chat, m.ID, ReapplyData) }, Closed, true},
		"the reboot data": {func(f *lfix, _ spool.Dirs, m faketg.Sent) {
			f.l.Cfg.Approvers[0].Reboot = true
			f.tap(owner, chat, m.ID, RebootData)
		}, Closed, true},
		"more in the data": {func(f *lfix, _ spool.Dirs, m faketg.Sent) { f.tap(owner, chat, m.ID, UpdateData+":9.9.9") }, Closed, true},
		"a host that updates in another way": {func(f *lfix, _ spool.Dirs, m faketg.Sent) {
			f.l.NoUpdate = true
			f.tap(owner, chat, m.ID, UpdateData)
			f.l.NoUpdate = false
		}, "/update is not supported here. Update pullgate on the host with the release installer.", true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f, up := newUpdates(t)
			m := f.releaseNotice(up, f.now.Add(7*day))
			c.tap(f, up, m)
			for _, d := range []spool.Dirs{up, f.d, {Base: f.d.Base, Name: spool.RebootName}} {
				if got := requests(d); len(got) != 0 {
					t.Fatalf("the tap must write nothing in %s, got %v", d.Name, got)
				}
				if es, _ := d.TakeApprovals(os.Geteuid(), 0); len(es) != 0 {
					t.Fatalf("the tap must approve nothing: %+v", es)
				}
			}
			if a := lastAnswer(f); a != c.answer || len([]rune(a)) > 200 {
				t.Fatalf("the answer is %q, want %q (at most 200 characters)", a, c.answer)
			}
			f.replay(owner, chat, m, UpdateData)
			if got := requests(up); (len(got) == 1) != c.stays {
				t.Fatalf("the button of the owner after it: %v, want one request: %v", got, c.stays)
			}
		})
	}
}

// TestUpdateButtonAndCommandShareTheLimit: the button is no way around the
// limit of /update, nor the other way round. A tap within the limit does
// not use the button up.
func TestUpdateButtonAndCommandShareTheLimit(t *testing.T) {
	f, up := newUpdates(t)
	take := func() int {
		t.Helper()
		n, bad, err := up.TakeChecks(os.Geteuid(), allowAll)
		if err != nil || len(bad) != 0 {
			t.Fatal(bad, err)
		}
		return n
	}
	m := f.releaseNotice(up, f.now.Add(time.Hour))
	f.say(owner, chat, "/update", false)
	if take() != 1 {
		t.Fatal("/update makes a request")
	}
	f.now = f.now.Add(CheckGap - time.Second)
	f.tap(owner, chat, m.ID, UpdateData)
	if take() != 0 || lastAnswer(f) != updateSoon {
		t.Fatalf("a tap right after /update makes no request: %q", lastAnswer(f))
	}
	f.now = f.now.Add(time.Second)
	f.tap(owner, chat, m.ID, UpdateData)
	if take() != 1 || lastAnswer(f) != "Update asked." {
		t.Fatalf("the button still works after the limit: %q", lastAnswer(f))
	}
	f.now = f.now.Add(time.Second)
	f.say(owner, chat, "/update", false)
	if ms := f.tg.Messages(); take() != 0 || ms[len(ms)-1].Text != updateSoon {
		t.Fatal("/update right after the tap makes no request")
	}
	// Nor the button of the next notice.
	m = f.releaseNotice(up, f.now.Add(time.Hour))
	f.tap(owner, chat, m.ID, UpdateData)
	if take() != 0 || lastAnswer(f) != updateSoon {
		t.Fatalf("another notice has the same limit: %q", lastAnswer(f))
	}
}

// TestUpdateButtonNotSaved: a request that cannot be written says so, and
// the button stays.
func TestUpdateButtonNotSaved(t *testing.T) {
	f, up := newUpdates(t)
	m := f.releaseNotice(up, f.now.Add(time.Hour))
	if err := os.Remove(up.CheckDir()); err != nil {
		t.Fatal(err)
	}
	f.tap(owner, chat, m.ID, UpdateData)
	if a := lastAnswer(f); !strings.Contains(a, "was not saved") || !strings.Contains(a, "Send /update") {
		t.Fatalf("the answer must say how to go on: %q", a)
	}
	f.updates()
	f.tap(owner, chat, m.ID, UpdateData)
	if got := requests(up); len(got) != 1 {
		t.Fatalf("the next tap counts at once, because nothing was asked: %v", got)
	}
}

// TestNoticesWithoutTheUpdateButton: only a notice in the spool of the
// updates, with a time that is not over, on a host with /update, has the
// button.
func TestNoticesWithoutTheUpdateButton(t *testing.T) {
	later := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		in       string
		m        spool.Message
		noUpdate bool
	}{
		"a warning (no expires)": {in: spool.SelfName, m: spool.Message{Kind: spool.KindNotice}},
		"too old":                {in: spool.SelfName, m: spool.Message{Kind: spool.KindNotice, Expires: time.Unix(1, 0)}},
		"a reply":                {in: spool.SelfName, m: spool.Message{Kind: spool.KindReply, Question: 7, Expires: later}},
		"a notice of an instance": {in: inst, m: spool.Message{Kind: spool.KindNotice, Expires: later,
			Approvers: []string{strconv.Itoa(owner)}}},
		"no /update on this host": {in: spool.SelfName, m: spool.Message{Kind: spool.KindNotice, Expires: later}, noUpdate: true},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := newUpdates(t)
			f.l.NoUpdate = c.noUpdate
			d := spool.Dirs{Base: f.d.Base, Name: c.in}
			c.m.Text = noticeText
			file := f.put(d, c.m)
			f.l.Outbox(context.Background())
			ms := f.tg.Messages()
			if len(ms) != 1 || ms[0].Text != noticeText || len(ms[0].Buttons) != 0 {
				t.Fatalf("want the text and no button: %+v", ms)
			}
			if len(f.l.st.Drift) != 0 || d.OutboxHas(file) {
				t.Fatalf("nothing is kept: %+v", f.l.st.Drift)
			}
		})
	}
}

// TestNoticeWithoutAButtonDoesNotWait: a notice that goes out as text
// changes no state. So with a state file that cannot be saved, its file
// goes, and the next message of the updates is sent.
func TestNoticeWithoutAButtonDoesNotWait(t *testing.T) {
	for name, c := range map[string]struct {
		kind     string
		expires  time.Duration
		noUpdate bool
	}{
		"too old when it is sent": {kind: spool.KindNotice, expires: -time.Minute},
		"no /update on this host": {kind: spool.KindNotice, expires: time.Hour, noUpdate: true},
		"an old drift notice":     {kind: spool.KindDrift, expires: -time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			f, up := newUpdates(t)
			f.noSave()
			f.l.NoUpdate = c.noUpdate
			first := f.put(up, spool.Message{Kind: c.kind, Expires: f.now.Add(c.expires), Text: noticeText})
			next := f.put(up, spool.Message{Kind: spool.KindNotice, Text: "the next message"})
			for range 3 {
				f.l.Outbox(context.Background())
			}
			ms := f.tg.Messages()
			if len(ms) != 2 || ms[0].Text != noticeText || ms[1].Text != "the next message" {
				t.Fatalf("want both messages, once: %+v", ms)
			}
			if up.OutboxHas(first) || up.OutboxHas(next) {
				t.Fatal("both files must go")
			}
		})
	}
	// The same for a notice that was sent with its button, when its time
	// is over and the state was never saved.
	f, up := newUpdates(t)
	f.noSave()
	f.put(up, spool.Message{Kind: spool.KindNotice, Expires: f.now.Add(time.Hour), Text: noticeText})
	f.put(up, spool.Message{Kind: spool.KindNotice, Text: "the next message"})
	f.l.Outbox(context.Background())
	if n := len(f.tg.Messages()); n != 1 {
		t.Fatalf("the order stays: %d messages", n)
	}
	f.now = f.now.Add(time.Hour)
	f.l.Outbox(context.Background())
	if ms := f.tg.Messages(); len(ms) != 2 || ms[1].Text != "the next message" {
		t.Fatalf("after its time the next message goes out: %+v", ms)
	}
}

// oldState is a frozen copy of the state file of the listener of pullgate
// 0.21.2, which refuses a field that it does not know. Do not change it
// with the code: an update that goes back starts that listener on the
// state that this one saved.
type oldState struct {
	Offset    int64   `json:"offset"`
	Seen      []int64 `json:"seen,omitempty"`
	Questions []struct {
		Instance    string    `json:"instance"`
		ID          int64     `json:"id"`
		Code        string    `json:"code,omitempty"`
		MsgID       int64     `json:"msg_id"`
		Text        string    `json:"text"`
		TextHash    string    `json:"text_hash"`
		Expires     time.Time `json:"expires"`
		Approvers   []string  `json:"approvers,omitempty"`
		Signed      bool      `json:"signed,omitempty"`
		SignedTexts int       `json:"signed_texts,omitempty"`
		Copies      []oldCopy `json:"copies,omitempty"`
	} `json:"questions"`
	Drift []struct {
		Instance  string    `json:"instance"`
		MsgID     int64     `json:"msg_id"`
		Text      string    `json:"text"`
		TextHash  string    `json:"text_hash"`
		Expires   time.Time `json:"expires"`
		Approvers []string  `json:"approvers,omitempty"`
		Copies    []oldCopy `json:"copies,omitempty"`
	} `json:"drift,omitempty"`
}

type oldCopy struct {
	Chat     int64  `json:"chat"`
	MsgID    int64  `json:"msg_id"`
	TextHash string `json:"text_hash"`
}

// oldListenerReads checks that the listener of 0.21.2 can read the saved
// state, and finds the one notice of a new release with n copies in it.
func (f *lfix) oldListenerReads(n int) {
	f.t.Helper()
	b, err := os.ReadFile(f.l.Cfg.StateFile)
	if err != nil {
		f.t.Fatal(err)
	}
	var st oldState
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil {
		f.t.Fatalf("pullgate 0.21.2 cannot read the state: %v\n%s", err, b)
	}
	if len(st.Drift) != 1 || st.Drift[0].Instance != spool.SelfName || st.Drift[0].Text != noticeText || st.Drift[0].MsgID == 0 || len(st.Drift[0].Copies) != n {
		f.t.Fatalf("the state must hold the notice with %d copies: %s", n, b)
	}
}

// TestUpdateButtonAfterARestart: the button works after a restart, also
// when the state could not be saved at first; and an older pullgate can
// read the state.
func TestUpdateButtonAfterARestart(t *testing.T) {
	f, up := newUpdates(t)
	end := f.noSave()
	file := f.put(up, spool.Message{Kind: spool.KindNotice, Expires: f.now.Add(time.Hour), Text: noticeText})
	for range 3 {
		f.l.Outbox(context.Background())
	}
	if n := len(f.tg.Messages()); n != 1 || !up.OutboxHas(file) {
		t.Fatalf("sent %d times, want once, and the file stays until the state is saved", n)
	}
	end()
	f.l.Outbox(context.Background())
	if up.OutboxHas(file) || len(f.tg.Messages()) != 1 {
		t.Fatal("after a good save the file goes, with no second message")
	}
	f.oldListenerReads(0)
	f.l = &Listener{Cfg: f.l.Cfg, TG: f.l.TG, Log: f.l.Log, Now: f.l.Now}
	if err := f.l.Load(); err != nil {
		t.Fatal(err)
	}
	f.tap(owner, chat, f.tg.Messages()[0].ID, UpdateData)
	if got := requests(up); len(got) != 1 {
		t.Fatalf("the button works after a restart: %v", got)
	}
}

// TestPrivateUpdateButton: with private_chats, only the approvers with
// update = true get the notice, each in their own chat. A tap counts only
// there, and takes the button off every copy.
func TestPrivateUpdateButton(t *testing.T) {
	f := newPrivate(t)
	up := f.updates()
	f.l.Cfg.Approvers = append(f.l.Cfg.Approvers, config.Approver{Name: "third", Channel: "telegram", ID: strconv.Itoa(third), Update: true})
	f.tg.RefuseChats = map[int64]int{third: 502}
	f.releaseNotice(up, f.now.Add(time.Hour))
	f.tg.RefuseChats = nil
	f.l.Outbox(context.Background())
	copies := map[int64]faketg.Sent{}
	for _, m := range f.sentSince(0) {
		if len(m.Buttons) != 1 {
			t.Fatalf("each copy has the button: %+v", m)
		}
		copies[m.Chat] = m
	}
	if len(copies) != 2 || copies[owner].ID == 0 || copies[third].ID == 0 {
		t.Fatalf("a copy for each approver with update = true, also for a chat that failed at first: %+v", copies)
	}
	f.oldListenerReads(2)
	f.replay(owner, third, copies[third], UpdateData)
	f.replay(owner, owner, copies[third], UpdateData)
	f.replay(helper, helper, copies[owner], UpdateData)
	if got := requests(up); len(got) != 0 {
		t.Fatalf("a tap that is not in the own chat on the own copy counts for nothing: %v", got)
	}
	n := len(f.tg.Messages())
	f.tap(third, third, copies[third].ID, UpdateData)
	if got := requests(up); got[spool.CheckFile] != `{"command":"update","approvers":["555"]}`+"\n" {
		t.Fatalf("the request names the approver who tapped: %v", got)
	}
	if e := f.sentSince(n); len(e) != 2 || e[0].Method != "editMessageText" || len(e[0].Buttons)+len(e[1].Buttons) != 0 {
		t.Fatalf("every copy loses its button: %+v", e)
	}
	// One tap per notice, on any copy: the copies as they were sent do not
	// count any more, also after the limit of requests.
	if err := os.Remove(filepath.Join(up.CheckDir(), spool.CheckFile)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{owner, third} {
		f.now = f.now.Add(CheckGap)
		f.replay(id, id, copies[id], UpdateData)
		if got := requests(up); len(got) != 0 || lastAnswer(f) != deadButton {
			t.Fatalf("a second tap in the chat %d: %v, %q", id, got, lastAnswer(f))
		}
	}
}
