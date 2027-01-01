package listener

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/telegram"
	"github.com/code6x/pullgate/internal/telegram/faketg"
	"github.com/code6x/pullgate/internal/testgit"
)

const (
	owner = 111
	// helper is an approver without update = true: it may tap a
	// question and send a command, but not /update.
	helper = 333
	chat   = 222
	inst   = "config-repo"
	token  = "123:test-token-made-by-the-test"
	code   = "abcdefghijklmnopqrstuv"
)

func TestMain(m *testing.M) {
	syscall.Umask(0o077)
	os.Exit(m.Run())
}

type lfix struct {
	t   *testing.T
	tg  *faketg.Server
	l   *Listener
	d   spool.Dirs
	now time.Time
}

func newL(t *testing.T) *lfix {
	base := testgit.PrivateDir(t)
	f := &lfix{t: t, tg: faketg.New(t, token), now: time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)}
	f.d = spool.Dirs{Base: filepath.Join(base, "spool"), Name: inst}
	uid := uint32(os.Geteuid())
	if err := f.d.Ensure(uid, spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Listener{ChatID: chat, Instances: []string{inst}, SpoolDir: f.d.Base, StateFile: filepath.Join(base, "listener.json"),
		Channels:  []config.Channel{{Name: "telegram", Plugin: config.ChannelTelegram}},
		Approvers: []config.Approver{{Name: "owner", Channel: "telegram", ID: strconv.Itoa(owner), Update: true}, {Name: "helper", Channel: "telegram", ID: strconv.Itoa(helper)}}}
	f.tg.Now = func() time.Time { return f.now }
	f.l = &Listener{Cfg: cfg, TG: telegram.New(f.tg.URL, token), Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return f.now }}
	return f
}

// ask puts a question in the outbox and lets the listener send it.
func (f *lfix) ask(id int64, c string) int64 {
	f.t.Helper()
	if _, err := f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: id, Code: c, Expires: f.now.Add(time.Hour), Text: "pullgate on <b>example-host</b>\nApply this commit?"}); err != nil {
		f.t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	ms := f.tg.Messages()
	m := ms[len(ms)-1]
	if m.Method != "sendMessage" || len(m.Buttons) != 2 || m.Buttons[0].CallbackData != "a:"+c || m.Buttons[1].CallbackData != "s:"+c {
		f.f("the question was not sent with two buttons: %+v", m)
	}
	return m.ID
}

func (f *lfix) f(format string, a ...any) { f.t.Helper(); f.t.Fatalf(format, a...) }

// tap sends one tap through getUpdates.
func (f *lfix) tap(from, chatID, msg int64, data string) {
	f.t.Helper()
	f.tg.Tap(from, chatID, msg, data)
	ups, err := f.l.TG.GetUpdates(context.Background(), f.l.st.Offset, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, u := range ups {
		f.l.Update(context.Background(), u)
	}
}

func (f *lfix) approvals() []spool.Entry {
	f.t.Helper()
	es, err := f.d.TakeApprovals(os.Geteuid(), 0)
	if err != nil {
		f.t.Fatal(err)
	}
	return es
}

func TestValidTapWritesOnlyTheCode(t *testing.T) {
	f := newL(t)
	msg := f.ask(1, code)
	f.tap(owner, chat, msg, "a:"+code)
	es := f.approvals()
	if len(es) != 1 || es[0].Err != nil || !sameApproval(es[0].Approval, spool.Approval{QuestionID: code, Action: "apply", Approver: strconv.Itoa(owner)}) {
		t.Fatalf("approvals %+v", es)
	}
	// A second tap does nothing.
	f.tap(owner, chat, msg, "a:"+code)
	if es := f.approvals(); len(es) != 0 {
		t.Fatal("a second tap must do nothing")
	}
	last := f.tg.Messages()[len(f.tg.Messages())-1]
	if last.Method != "editMessageText" || !strings.Contains(last.Text, "Apply tapped") || len(last.Buttons) != 0 {
		t.Fatalf("the question must say so and lose its buttons: %+v", last)
	}
}

// A restart in the moment of a tap: the decision is saved, so the question
// says so and the tap gets its answer.
func TestAStopDoesNotCutTheAnswerToATap(t *testing.T) {
	f := newL(t)
	msg := f.ask(1, code)
	f.tg.Tap(owner, chat, msg, "a:"+code)
	ups, err := f.l.TG.GetUpdates(context.Background(), f.l.st.Offset, 0)
	if err != nil || len(ups) != 1 {
		t.Fatal(ups, err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	log := &onLine{word: "tap taken", do: stop}
	f.l.Log = slog.New(slog.NewTextHandler(log, nil))
	f.l.Update(ctx, ups[0])
	if ctx.Err() == nil {
		t.Fatal("the test did not stop the listener")
	}
	if es := f.approvals(); len(es) != 1 {
		t.Fatalf("approvals %+v", es)
	}
	last := f.tg.Messages()[len(f.tg.Messages())-1]
	if last.Method != "editMessageText" || !strings.Contains(last.Text, "Apply tapped") || len(last.Buttons) != 0 {
		t.Errorf("the question does not say that it was tapped: %+v", last)
	}
	if as := f.tg.CallbackAnswers(); len(as) != 1 || as[0] != "Apply tapped." {
		t.Errorf("answers to the tap: %q", as)
	}
	if strings.Contains(log.String(), "level=WARN") {
		t.Errorf("a normal stop is no warning:\n%s", log)
	}
}

// A stop ends a batch after the update in work, so that a server that hangs
// holds the listener once, not once for each tap. The rest comes again.
func TestAStopEndsTheBatch(t *testing.T) {
	f := newL(t)
	msg := f.ask(1, code)
	for range 3 {
		f.tg.Tap(owner, chat, msg, "a:"+code)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	log := &onLine{word: "tap taken", do: stop}
	f.l.Log = slog.New(slog.NewTextHandler(log, nil))
	if err := f.l.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(f.l.st.Seen); n != 1 {
		t.Errorf("%d updates were handled after the stop, want only the one in work", n)
	}
	if as := f.tg.CallbackAnswers(); len(as) != 1 || as[0] != "Apply tapped." {
		t.Errorf("answers: %q", as)
	}
	ups, err := f.l.TG.GetUpdates(context.Background(), f.l.st.Offset, 0)
	if err != nil || len(ups) != 2 {
		t.Errorf("%d updates come again, want 2: %v", len(ups), err)
	}
	if strings.Contains(log.String(), "level=WARN") {
		t.Errorf("a normal stop is no warning:\n%s", log)
	}
}

// An update that waits for the lock when the stop comes does not begin: the
// 5 seconds count from the stop.
func TestAStopBeforeTheLock(t *testing.T) {
	f := newL(t)
	msg := f.ask(1, code)
	f.tg.Tap(owner, chat, msg, "a:"+code)
	ups, err := f.l.TG.GetUpdates(context.Background(), f.l.st.Offset, 0)
	if err != nil || len(ups) != 1 {
		t.Fatal(ups, err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	off := f.l.st.Offset
	done := make(chan struct{})
	f.l.mu.Lock()
	go func() { defer close(done); f.l.Update(ctx, ups[0]) }()
	stop()
	f.l.mu.Unlock()
	<-done
	if es := f.approvals(); len(es) != 0 || f.l.st.Offset != off {
		t.Fatalf("approvals %+v, offset %d, want none and %d", es, f.l.st.Offset, off)
	}
	f.l.Update(context.Background(), ups[0])
	if es := f.approvals(); len(es) != 1 {
		t.Fatalf("after the start: approvals %+v", es)
	}
}

// onLine is a log that calls do when a line has word.
type onLine struct {
	bytes.Buffer
	word string
	do   func()
}

func (o *onLine) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(o.word)) {
		o.do()
	}
	return o.Buffer.Write(p)
}

// A message that waits when the listener stops stays for the next start, and
// that is no warning. So does one whose send the stop cuts.
func TestAStopLeavesTheOutbox(t *testing.T) {
	f := newL(t)
	log := &bytes.Buffer{}
	f.l.Log = slog.New(slog.NewTextHandler(log, nil))
	if _, err := f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindNotice, Text: "a notice"}); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	stop()
	n := len(f.tg.Messages())
	f.l.Outbox(ctx)
	cut := &cutCtx{Context: ctx}
	f.l.Outbox(cut)
	if len(f.tg.Messages()) != n || strings.Contains(log.String(), "level=WARN") {
		t.Fatalf("messages %+v, log:\n%s", f.tg.Messages()[n:], log)
	}
	if !strings.Contains(log.String(), "the next start sends it") {
		t.Errorf("the cut send left no line:\n%s", log)
	}
	f.l.Outbox(context.Background())
	if ms := f.tg.Messages(); len(ms) != n+1 || ms[n].Text != "a notice" {
		t.Fatalf("the next start did not send it: %+v", ms[n:])
	}
}

// A stop before the bad files leaves them too: the owner gets their notice
// after the next start.
func TestAStopLeavesABadFile(t *testing.T) {
	f := newL(t)
	bad := filepath.Join(f.d.Outbox(), "0-b-broken")
	if err := os.WriteFile(bad, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	stop()
	f.l.Outbox(ctx)
	if _, err := os.Stat(bad); err != nil {
		t.Fatalf("the file is gone, and nobody was told: %v", err)
	}
	f.l.Outbox(context.Background())
	if ms := f.tg.Messages(); len(ms) != 1 || !strings.Contains(ms[0].Text, "removed") {
		t.Fatalf("the next start must tell the owner: %+v", ms)
	}
}

// A stop during the first calls after a start, or during a send to several
// chats, is no warning.
func TestAStopIsNoWarning(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	stop()
	for name, do := range map[string]func(*lfix){
		"the name": func(f *lfix) { f.l.askName(ctx) },
		"the menu": func(f *lfix) { f.l.setMenu(ctx) },
		"a send":   func(f *lfix) { _, _ = f.l.sendAll(ctx, []int64{1, 2}, "text", nil, nil) },
		"an edit":  func(f *lfix) { _ = f.l.editAll(ctx, []Copy{{Chat: 1, MsgID: 1}, {Chat: 2, MsgID: 2}}, "text", "") },
	} {
		f := newL(t)
		log := &bytes.Buffer{}
		f.l.Log = slog.New(slog.NewTextHandler(log, nil))
		do(f)
		if strings.Contains(log.String(), "level=WARN") {
			t.Errorf("%s: a normal stop is no warning:\n%s", name, log)
		}
	}
	// The end of the 5 seconds is one: the approver may not have seen it.
	late, cancel := context.WithCancelCause(context.Background())
	cancel(errStopped)
	for _, tt := range []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"a stop", ctx, context.Canceled, true},
		{"a stop, but Telegram refused", ctx, &telegram.APIError{Code: 403}, false},
		{"the end of the 5 seconds", late, errStopped, false},
		{"no stop", context.Background(), context.DeadlineExceeded, false},
	} {
		if got := cut(tt.ctx, tt.err); got != tt.want {
			t.Errorf("%s: cut = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// cutCtx is a context that ended, but says so only from its second look: the
// stop comes between the check and the call.
type cutCtx struct {
	context.Context
	looks atomic.Int32
}

func (c *cutCtx) Err() error {
	if c.looks.Add(1) == 1 {
		return nil
	}
	return c.Context.Err()
}

// The state is saved before the calls to Telegram, so a kill during them
// does not write the decision twice.
func TestATapIsSavedBeforeItsAnswer(t *testing.T) {
	f := newL(t)
	msg := f.ask(1, code)
	log := &onLine{word: "tap taken", do: func() {
		b, err := os.ReadFile(f.l.Cfg.StateFile)
		if err != nil || bytes.Contains(b, []byte(code)) {
			t.Errorf("the state still holds the code of the question (read: %v)", err)
		}
	}}
	f.l.Log = slog.New(slog.NewTextHandler(log, nil))
	f.tap(owner, chat, msg, "a:"+code)
	if !strings.Contains(log.String(), "tap taken") {
		t.Fatal("no tap was taken")
	}
}

func TestOutlive(t *testing.T) {
	const d = 50 * time.Millisecond
	parent, stop := context.WithCancel(context.Background())
	ctx, cancel := outlive(parent, d)
	defer cancel()
	time.Sleep(2 * d)
	if ctx.Err() != nil {
		t.Fatal("it ended with no stop")
	}
	start := time.Now()
	stop()
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("it never ends after the stop, so a server that hangs would hold the listener")
	}
	if e := time.Since(start); e < d {
		t.Fatalf("it ended after %s, want %s", e, d)
	}
}

func TestSkipTap(t *testing.T) {
	f := newL(t)
	msg := f.ask(1, code)
	f.tap(owner, chat, msg, "s:"+code)
	if es := f.approvals(); len(es) != 1 || es[0].Approval.Action != "skip" {
		t.Fatalf("approvals %+v", es)
	}
}

func TestTapsThatDoNotCount(t *testing.T) {
	cases := map[string]func(f *lfix, msg int64){
		"another user":    func(f *lfix, msg int64) { f.tap(owner+1, chat, msg, "a:"+code) },
		"another chat":    func(f *lfix, msg int64) { f.tap(owner, chat+1, msg, "a:"+code) },
		"another message": func(f *lfix, msg int64) { f.tap(owner, chat, msg+5, "a:"+code) },
		"unknown code":    func(f *lfix, msg int64) { f.tap(owner, chat, msg, "a:zzzzzzzzzzzzzzzzzzzzzz") },
		"bad data":        func(f *lfix, msg int64) { f.tap(owner, chat, msg, "x:"+code) },
		"expired": func(f *lfix, msg int64) {
			f.now = f.now.Add(2 * time.Hour)
			f.tap(owner, chat, msg, "a:"+code)
		},
		"closed question": func(f *lfix, msg int64) {
			if _, err := f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindEdit, Question: 1, Text: "closed"}); err != nil {
				f.t.Fatal(err)
			}
			f.l.Outbox(context.Background())
			f.tap(owner, chat, msg, "a:"+code)
		},
		"text edited by a token thief": func(f *lfix, msg int64) {
			f.tg.EditByThief(msg, "harmless text")
			f.tap(owner, chat, msg, "a:"+code)
		},
	}
	for n, c := range cases {
		t.Run(n, func(t *testing.T) {
			f := newL(t)
			msg := f.ask(1, code)
			c(f, msg)
			if es := f.approvals(); len(es) != 0 {
				t.Fatalf("the tap must be ignored, got %+v", es)
			}
			if a := f.tg.Answers; len(a) == 0 || a[len(a)-1] != Closed {
				t.Fatalf("the tap must get the answer %q, got %v", Closed, a)
			}
		})
	}
}

func TestExpiredAskIsNotSent(t *testing.T) {
	f := newL(t)
	if _, err := f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: 1, Code: code, Expires: f.now.Add(-time.Minute), Text: "old"}); err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	ms := f.tg.Messages()
	if len(ms) != 1 || len(ms[0].Buttons) != 0 || !strings.Contains(ms[0].Text, "expired before it could be sent") {
		t.Fatalf("an expired question must not be sent, only a notice: %+v", ms)
	}
}

func TestStateSurvivesRestart(t *testing.T) {
	f := newL(t)
	msg := f.ask(1, code)
	l2 := &Listener{Cfg: f.l.Cfg, TG: f.l.TG, Log: f.l.Log, Now: f.l.Now}
	if err := l2.Load(); err != nil {
		t.Fatal(err)
	}
	f.l = l2
	f.tap(owner, chat, msg, "a:"+code)
	if es := f.approvals(); len(es) != 1 {
		t.Fatal("a restarted listener must know the open question")
	}
}

func TestReplyAndNotice(t *testing.T) {
	f := newL(t)
	msg := f.ask(1, code)
	_, _ = f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindReply, Question: 1, Text: "applied"})
	_, _ = f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindNotice, Text: "notice"})
	f.l.Outbox(context.Background())
	ms := f.tg.Messages()
	if len(ms) != 3 || ms[1].ReplyTo != msg || ms[2].Text != "notice" {
		t.Fatalf("messages %+v", ms)
	}
	if left, _ := f.d.ReadOutbox(); len(left) != 0 {
		t.Fatal("sent messages must be removed from the outbox")
	}
}

// TestBadOutboxFileTellsTheOwner: an outbox file that the listener cannot
// read is removed, and the owner gets one notice that names the instance
// and the command to ask again (code6x/pullgate#22).
func TestBadOutboxFileTellsTheOwner(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read a file with mode 0")
	}
	f := newL(t)
	out := f.d.Outbox()
	if err := os.WriteFile(filepath.Join(out, "0-a-unreadable"), []byte(`{"kind":"notice","text":"secret text"}`), 0o000); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "0-b-broken"), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindNotice, Text: "good notice"})
	f.l.Outbox(context.Background())
	ms := f.tg.Messages()
	if len(ms) != 2 {
		t.Fatalf("want one notice for the bad files and the good message, got %+v", ms)
	}
	n := ms[0].Text
	if !strings.Contains(n, "<b>"+inst+"</b>") || !strings.Contains(n, "<code>pullgate status "+inst+" --ask-again</code>") || !strings.Contains(n, "removed") {
		t.Fatalf("the notice must name the instance and the command: %q", n)
	}
	if strings.Contains(n, "secret") || strings.Contains(n, "json") || strings.Contains(n, "0-a-unreadable") {
		t.Fatalf("the notice must not show the file: %q", n)
	}
	if ms[1].Text != "good notice" {
		t.Fatalf("the good message must still be sent: %+v", ms[1])
	}
	if left, _ := os.ReadDir(out); len(left) != 0 {
		t.Fatalf("the bad files must be removed: %v", left)
	}
	// A pass with no bad file sends no notice.
	f.l.Outbox(context.Background())
	if len(f.tg.Messages()) != 2 {
		t.Fatal("no new notice without a bad file")
	}
}

// TestBadOutboxEntryThatStaysSendsNoNotice: an outbox entry that cannot
// be removed (a directory with a file in it) gets no "removed" notice, so
// the chat is not filled with one notice per round.
func TestBadOutboxEntryThatStaysSendsNoNotice(t *testing.T) {
	f := newL(t)
	dir := filepath.Join(f.d.Outbox(), "0-dir")
	if err := os.MkdirAll(filepath.Join(dir, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		f.l.Outbox(context.Background())
	}
	if ms := f.tg.Messages(); len(ms) != 0 {
		t.Fatalf("no notice for an entry that was not removed: %+v", ms)
	}
}

// TestLinkPreviewsAreOff: every message and every edit is sent with link
// previews off (code6x/pullgate#23, #29).
func TestLinkPreviewsAreOff(t *testing.T) {
	f := newL(t)
	msg := f.ask(1, code)
	_, _ = f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindReply, Question: 1, Text: "see https://example.com"})
	_, _ = f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindNotice, Text: "https://example.com"})
	_, _ = f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: 2, Code: "x", Expires: f.now.Add(time.Hour), Text: "broken"})
	f.l.Outbox(context.Background())
	f.tap(owner, chat, msg, "a:"+code)
	ms := f.tg.Messages()
	if len(ms) < 5 {
		t.Fatalf("want a question, a reply, a notice, an expired note and an edit: %+v", ms)
	}
	for _, m := range ms {
		if (m.Method == "sendMessage" || m.Method == "editMessageText") && !m.NoPreview {
			t.Errorf("%s without link previews off: %q", m.Method, m.Text)
		}
	}
}

func TestTokenNeverInErrors(t *testing.T) {
	c := telegram.New("http://127.0.0.1:1", token)
	_, err := c.SendMessage(context.Background(), 1, "x", nil, 0)
	if err == nil || strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "test-token") {
		t.Fatalf("the error must not hold the token: %v", err)
	}
	tg := faketg.New(t, "other-token")
	c = telegram.New(tg.URL, token)
	_, err = c.SendMessage(context.Background(), 1, "x", nil, 0)
	if err == nil || strings.Contains(err.Error(), token) {
		t.Fatalf("the error must not hold the token: %v", err)
	}
}

const inst2 = "playbooks"

// newL2 is newL with two instances.
func newL2(t *testing.T) (*lfix, spool.Dirs) {
	f := newL(t)
	d2 := spool.Dirs{Base: f.d.Base, Name: inst2}
	if err := d2.Ensure(uint32(os.Geteuid()), spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	f.l.Cfg.Instances = append(f.l.Cfg.Instances, inst2)
	return f, d2
}

// say sends one message through getUpdates.
func (f *lfix) say(from, chatID int64, text string, edited bool) {
	f.t.Helper()
	f.tg.Say(from, chatID, text, edited)
	ups, err := f.l.TG.GetUpdates(context.Background(), f.l.st.Offset, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, u := range ups {
		f.l.Update(context.Background(), u)
	}
}

func TestCheckCommandWritesRequests(t *testing.T) {
	f, d2 := newL2(t)
	f.say(owner, chat, "/check "+inst2, false)
	if f.d.HasCheck() || !d2.HasCheck() {
		t.Fatal("/check NAME must write a request for that instance only")
	}
	ms := f.tg.Messages()
	if len(ms) != 1 || !strings.Contains(ms[0].Text, "Checking <b>"+inst2+"</b>") || ms[0].ReplyTo == 0 {
		t.Fatalf("the reply must say checking: %+v", ms)
	}
	if n, bad, err := d2.TakeChecks(os.Geteuid(), allowAll); n != 1 || len(bad) != 0 || err != nil {
		t.Fatalf("the request must be valid for root: %d %v %v", n, bad, err)
	}
	f.now = f.now.Add(CheckGap)
	f.say(owner, chat, "/check", false)
	if !f.d.HasCheck() || !d2.HasCheck() {
		t.Fatal("/check must write a request for every instance")
	}
}

func TestCheckCommandsThatDoNotCount(t *testing.T) {
	cases := map[string]struct {
		from, chat int64
		text       string
		edited     bool
		help       bool // the owner gets the usage text
		hint       bool // the owner gets "Not a command"
	}{
		"another user":       {owner + 1, chat, "/check", false, false, false},
		"another chat":       {owner, chat + 1, "/check", false, false, false},
		"edited message":     {owner, chat, "/check", true, false, false},
		"unknown name":       {owner, chat, "/check other", false, true, false},
		"extra text":         {owner, chat, "/check " + inst + " now", false, true, false},
		"two spaces":         {owner, chat, "/check  " + inst, false, true, false},
		"to another bot":     {owner, chat, "/check@otherbot", false, true, false},
		"name with @":        {owner, chat, "/check@otherbot " + inst, false, true, false},
		"other text":         {owner, chat, "hello", false, false, true},
		"command in a line":  {owner, chat, "please /check", false, false, true},
		"other user, known":  {owner + 1, chat, "/check " + inst, false, false, false},
		"trailing new line":  {owner, chat, "/check\n", false, true, false},
		"upper case command": {owner, chat, "/CHECK", false, false, true},
	}
	for n, c := range cases {
		t.Run(n, func(t *testing.T) {
			f, d2 := newL2(t)
			f.say(c.from, c.chat, c.text, c.edited)
			if f.d.HasCheck() || d2.HasCheck() {
				t.Fatal("no request may be written")
			}
			ms := f.tg.Messages()
			switch {
			case c.help && (len(ms) != 1 || ms[0].Chat != chat || !strings.Contains(ms[0].Text, "Use <code>/check</code>")):
				t.Fatalf("the owner must get the usage text: %+v", ms)
			case c.hint && (len(ms) != 1 || ms[0].Text != "Not a command. Send <code>/help</code> for the list."):
				t.Fatalf("the owner must get the hint: %+v", ms)
			case !c.help && !c.hint && len(ms) != 0:
				t.Fatalf("no answer may be sent: %+v", ms)
			}
			for _, m := range ms {
				if strings.Contains(m.Text, "other") || strings.Contains(m.Text, "now") {
					t.Fatalf("the reply must not repeat the text of the message: %q", m.Text)
				}
			}
		})
	}
}

// TestHelp: /help from the owner in the chat gets the list, which names
// each instance (code6x/pullgate#26).
func TestHelp(t *testing.T) {
	f, _ := newL2(t)
	f.say(owner, chat, "/help", false)
	ms := f.tg.Messages()
	if len(ms) != 1 || ms[0].Chat != chat || ms[0].ReplyTo == 0 {
		t.Fatalf("want one reply: %+v", ms)
	}
	for _, want := range []string{"<code>/check</code>", "<code>/check NAME</code>", "<code>/help</code>", "<b>" + inst + "</b>", "<b>" + inst2 + "</b>", "Apply", "Skip", "--pause", "--resume", "--ask-again", "<code>/status</code>", "<code>/pause NAME</code>", "<code>/resume NAME</code>", "<code>/ask_again NAME</code>", "<code>/pause</code> is enough", "<code>/resume</code> is enough", "<code>/ask_again</code> is enough"} {
		if !strings.Contains(ms[0].Text, want) {
			t.Errorf("the help must hold %q:\n%s", want, ms[0].Text)
		}
	}
	if strings.Contains(ms[0].Text, token) || strings.Contains(ms[0].Text, f.l.Cfg.SpoolDir) {
		t.Error("the help must hold no secret and no path")
	}
	if f.d.HasCheck() {
		t.Error("/help writes no request")
	}
	// A second /help within a minute gets nothing.
	f.say(owner, chat, "/help", false)
	if len(f.tg.Messages()) != 1 {
		t.Fatal("a second /help within a minute must get no reply")
	}
}

// TestHelpAndHintNotForOthers: /help and other text from another user, in
// another chat, or edited, get no reply.
func TestHelpAndHintNotForOthers(t *testing.T) {
	for _, c := range []struct {
		from, chat int64
		edited     bool
	}{{owner + 1, chat, false}, {owner, chat + 1, false}, {owner + 1, chat + 1, false}, {owner, chat, true}} {
		f := newL(t)
		f.say(c.from, c.chat, "/help", c.edited)
		f.say(c.from, c.chat, "hello", c.edited)
		if ms := f.tg.Messages(); len(ms) != 0 {
			t.Fatalf("%+v: no reply may be sent: %+v", c, ms)
		}
	}
}

// TestHintOncePerMinute: other text from the owner gets the hint once; a
// second one in the same minute gets nothing; after a minute it comes
// again.
func TestHintOncePerMinute(t *testing.T) {
	f := newL(t)
	f.say(owner+1, chat, "hi", false) // a stranger does not use up the hint
	f.say(owner, chat, "hello", false)
	f.now = f.now.Add(30 * time.Second)
	f.say(owner, chat, "a long paste", false)
	if ms := f.tg.Messages(); len(ms) != 1 || !strings.Contains(ms[0].Text, "Not a command") {
		t.Fatalf("want one hint: %+v", ms)
	}
	f.now = f.now.Add(31 * time.Second)
	f.say(owner, chat, "hello again", false)
	if ms := f.tg.Messages(); len(ms) != 2 {
		t.Fatalf("a minute later the hint comes again: %+v", ms)
	}
	// /help is not limited by the hint.
	f.say(owner, chat, "/help", false)
	if ms := f.tg.Messages(); len(ms) != 3 || !strings.Contains(ms[2].Text, "commands") {
		t.Fatalf("/help must answer: %+v", ms)
	}
}

func TestReplayedUpdateIsIgnored(t *testing.T) {
	f := newL(t)
	f.say(owner, chat, "/check", false)
	if _, _, err := f.d.TakeChecks(os.Geteuid(), allowAll); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Minute) // past CheckGap
	u := telegram.Update{UpdateID: f.l.st.Offset - 1, Message: &telegram.Message{MessageID: 1, From: &telegram.User{ID: owner}, Chat: telegram.Chat{ID: chat}, Text: "/check"}}
	f.l.Update(context.Background(), u)
	if f.d.HasCheck() {
		t.Fatal("a replayed update_id must do nothing")
	}
	// A replayed tap too, even if the code were still open.
	msg := f.ask(1, code)
	f.tap(owner, chat, msg, "a:"+code)
	f.approvals()
	old := f.l.st.Offset - 1
	f.find(inst, 1).Code = code
	f.l.Update(context.Background(), telegram.Update{UpdateID: old, CallbackQuery: &telegram.CallbackQuery{ID: "cq", From: telegram.User{ID: owner}, Message: &telegram.Message{MessageID: msg, Chat: telegram.Chat{ID: chat}}, Data: "a:" + code}})
	if es := f.approvals(); len(es) != 0 {
		t.Fatal("a replayed tap must do nothing")
	}
	// A new, lower ID (Telegram starts again after a quiet week) counts.
	f.l.Update(context.Background(), telegram.Update{UpdateID: 1000000 + 7, Message: &telegram.Message{MessageID: 2, From: &telegram.User{ID: owner}, Chat: telegram.Chat{ID: chat}, Text: "/check"}})
	_, _, _ = f.d.TakeChecks(os.Geteuid(), allowAll)
	f.now = f.now.Add(time.Minute)
	f.l.Update(context.Background(), telegram.Update{UpdateID: 5, Message: &telegram.Message{MessageID: 3, From: &telegram.User{ID: owner}, Chat: telegram.Chat{ID: chat}, Text: "/check"}})
	if !f.d.HasCheck() || f.l.st.Offset != 6 {
		t.Fatalf("a new lower update_id must count, offset %d", f.l.st.Offset)
	}
}

func TestCheckGapInTheListener(t *testing.T) {
	f := newL(t)
	f.say(owner, chat, "/check", false)
	_, _, _ = f.d.TakeChecks(os.Geteuid(), allowAll)
	f.now = f.now.Add(CheckGap / 2)
	f.say(owner, chat, "/check "+inst, false)
	if f.d.HasCheck() {
		t.Fatal("a second /check within CheckGap must write nothing")
	}
	if ms := f.tg.Messages(); !strings.Contains(ms[len(ms)-1].Text, "a few seconds ago") {
		t.Fatalf("the owner must learn why: %+v", ms[len(ms)-1])
	}
	f.now = f.now.Add(CheckGap)
	f.say(owner, chat, "/check", false)
	if !f.d.HasCheck() {
		t.Fatal("after CheckGap /check works again")
	}
}

func (f *lfix) find(i string, id int64) *Question { return f.l.find(i, id) }

func TestCheckRequestWriteFailsSaysSo(t *testing.T) {
	f := newL(t)
	if err := os.RemoveAll(f.d.CheckDir()); err != nil {
		t.Fatal(err)
	}
	f.say(owner, chat, "/check", false)
	ms := f.tg.Messages()
	if len(ms) != 1 || !strings.Contains(ms[0].Text, "was not saved") {
		t.Fatalf("the owner must learn that the request was not saved: %+v", ms)
	}
}

func TestListenerAsksForMessages(t *testing.T) {
	// getUpdates must ask for messages, or /check never arrives.
	f := newL(t)
	f.say(owner, chat, "/check", false)
	if !f.d.HasCheck() {
		t.Fatal("the message must arrive")
	}
}

// TestUpdateCommand: /update of the owner writes the check request of the
// updates, and only that one (DESIGN.md section 15).
func TestUpdateCommand(t *testing.T) {
	f := newL(t)
	self := spool.Dirs{Base: f.d.Base, Name: spool.SelfName}
	if err := self.Ensure(uint32(os.Geteuid()), spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		from, chat int64
		text       string
		edited     bool
	}{
		{owner + 1, chat, "/update", false},
		{owner, chat + 1, "/update", false},
		{owner, chat, "/update", true},
		{owner, chat, "/update now", false},
		{owner, chat, "/update@otherbot", false},
		{owner, chat, "/check " + spool.SelfName, false},
	} {
		f.say(tt.from, tt.chat, tt.text, tt.edited)
		if self.HasCheck() || f.d.HasCheck() {
			t.Fatalf("%+v must write no request", tt)
		}
	}
	n := len(f.tg.Messages())
	f.say(owner, chat, "/update", false)
	if !self.HasCheck() || f.d.HasCheck() {
		t.Fatal("/update must write the request of the updates only")
	}
	ms := f.tg.Messages()
	if len(ms) != n+1 || !strings.Contains(ms[n].Text, "Looking for a new release") || ms[n].ReplyTo == 0 {
		t.Fatalf("the reply must say it looks: %+v", ms[n:])
	}
	if c, bad, err := self.TakeChecks(os.Geteuid(), allowAll); c != 1 || len(bad) != 0 || err != nil {
		t.Fatalf("the request must be valid for root: %d %v %v", c, bad, err)
	}
	// A second /update within CheckGap writes nothing.
	f.say(owner, chat, "/update", false)
	if self.HasCheck() {
		t.Fatal("a second /update within CheckGap must write nothing")
	}
}

// TestUpdateCommandWithoutDirectory: before root made the spool of the
// updates, /update says how to fix it.
func TestUpdateCommandWithoutDirectory(t *testing.T) {
	f := newL(t)
	f.say(owner, chat, "/update", false)
	ms := f.tg.Messages()
	if len(ms) != 1 || !strings.Contains(ms[0].Text, "was not saved") || !strings.Contains(ms[0].Text, "pullgate-update.service") {
		t.Fatalf("want one reply that says how to fix it: %+v", ms)
	}
}

// TestUpdateQuestionsAreTheirOwn: an instance named "pullgate" and the
// updates use different spools, and a tap on an update question writes
// only to the inbox of the updates.
func TestUpdateQuestionsAreTheirOwn(t *testing.T) {
	if config.ValidName(spool.SelfName) {
		t.Fatalf("%q must not be a valid instance name", spool.SelfName)
	}
	f := newL(t)
	owners := spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}
	pg := spool.Dirs{Base: f.d.Base, Name: "pullgate"}
	self := spool.Dirs{Base: f.d.Base, Name: spool.SelfName}
	for _, d := range []spool.Dirs{pg, self} {
		if err := d.Ensure(uint32(os.Geteuid()), owners); err != nil {
			t.Fatal(err)
		}
	}
	f.l.Cfg.Instances = []string{"pullgate"}
	f.say(owner, chat, "/check pullgate", false)
	if !pg.HasCheck() || self.HasCheck() {
		t.Fatal("/check pullgate must write to the instance pullgate only")
	}
	c := strings.Repeat("u", 22)
	if _, err := self.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: 1, Code: c, Expires: f.now.Add(time.Hour), Text: "update?"}); err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	ms := f.tg.Messages()
	m := ms[len(ms)-1]
	if len(m.Buttons) != 2 {
		t.Fatalf("the update question must be sent with buttons: %+v", m)
	}
	f.tap(owner, chat, m.ID, "a:"+c)
	es, err := self.TakeApprovals(os.Geteuid(), 0)
	if err != nil || len(es) != 1 || es[0].Approval.QuestionID != c || es[0].Approval.Approver != strconv.Itoa(owner) {
		t.Fatalf("the tap must write the approval to the updates inbox: %+v %v", es, err)
	}
	if es, _ := pg.TakeApprovals(os.Geteuid(), 0); len(es) != 0 {
		t.Fatal("the tap must not write to the instance pullgate")
	}
}

func TestStatusAndPauseCommands(t *testing.T) {
	f, d2 := newL2(t)
	f.say(owner, chat, "/status", false)
	f.say(owner, chat, "/pause "+inst2+" for the night", false)
	r1, _, _ := f.d.TakeRequests(os.Geteuid(), allowAll)
	r2, bad, err := d2.TakeRequests(os.Geteuid(), allowAll)
	if r1 != (spool.Requests{Status: 1}) || r2 != (spool.Requests{Status: 1, Pause: 1}) || len(bad) != 0 || err != nil {
		t.Fatalf("requests: %+v %+v %v %v", r1, r2, bad, err)
	}
	ms := f.tg.Messages()
	if len(ms) != 2 || !strings.Contains(ms[0].Text, "Asking for the status of") || !strings.Contains(ms[1].Text, "Pausing <b>"+inst2+"</b>") ||
		!strings.Contains(ms[1].Text, "the reason is not sent") {
		t.Fatalf("replies: %+v", ms)
	}
	// /pause needs a known name; /status takes no more words.
	for _, bad := range []string{"/pause", "/pause nope", "/status " + inst + " x"} {
		f.say(owner, chat, bad, false)
	}
	if f.d.HasCheck() || d2.HasCheck() {
		t.Fatal("a bad command writes no request")
	}
	// The same command within CheckGap is not written again.
	f.say(owner, chat, "/status "+inst, false)
	f.say(owner, chat, "/status "+inst, false)
	if r, _, _ := f.d.TakeRequests(os.Geteuid(), allowAll); r.Status != 0 {
		t.Fatal("a second /status within CheckGap must not write")
	}
}

func TestStatusAndPauseNotForOthers(t *testing.T) {
	f := newL(t)
	for _, m := range []struct {
		from, chat int64
		edited     bool
	}{{999, chat, false}, {owner, 999, false}, {owner, chat, true}} {
		for _, text := range []string{"/status", "/pause " + inst} {
			f.say(m.from, m.chat, text, m.edited)
		}
	}
	if f.d.HasCheck() || len(f.tg.Messages()) != 0 {
		t.Fatal("others get no reply and write no request")
	}
}

func TestResumeAndAskAgainCommands(t *testing.T) {
	f := newL(t)
	f.say(owner, chat, "/resume "+inst, false)
	f.say(owner, chat, "/ask-again "+inst, false)
	f.say(owner, chat, "/resume nope", false)          // a wrong name
	f.say(owner, chat, "/ask-again "+inst+" x", false) // no more words
	f.say(999, chat, "/resume "+inst, false)           // not the owner
	r, bad, err := f.d.TakeRequests(os.Geteuid(), allowAll)
	if r != (spool.Requests{Resume: 1, AskAgain: 1}) || len(bad) != 0 || err != nil {
		t.Fatalf("requests: %+v %v %v", r, bad, err)
	}
	if ms := f.tg.Messages(); len(ms) != 4 {
		t.Fatalf("want 2 answers and 2 usage replies, got %+v", ms)
	}
}

// oneInstance are the commands that need no name when there is only one
// instance, with what root then finds and how the answer starts
// (code6x/pullgate#296).
var oneInstance = []struct {
	cmd  string
	want spool.Requests
	says string
}{
	{"/pause", spool.Requests{Pause: 1}, "Pausing"},
	{"/resume", spool.Requests{Resume: 1}, "Asking to resume"},
	{"/ask_again", spool.Requests{AskAgain: 1}, "Asking to ask again on"},
	{"/ask-again", spool.Requests{AskAgain: 1}, "Asking to ask again on"},
}

func TestOneInstanceNeedsNoName(t *testing.T) {
	for _, c := range oneInstance {
		for _, at := range []string{"", "@" + faketg.BotName} {
			f := newNamed(t)
			f.say(owner, chat, c.cmd+at, false)
			r, bad, err := f.d.TakeRequests(os.Geteuid(), func(_, by string) string {
				if by != strconv.Itoa(owner) {
					return "not the sender"
				}
				return ""
			})
			if r != c.want || len(bad) != 0 || err != nil {
				t.Fatalf("%s%s: requests %+v %v %v", c.cmd, at, r, bad, err)
			}
			if ms := f.tg.Messages(); len(ms) != 1 || ms[0].Text != c.says+" <b>"+inst+"</b>…" {
				t.Fatalf("%s%s: the answer must name the instance: %+v", c.cmd, at, ms)
			}
		}
	}
}

func TestTwoInstancesNeedAName(t *testing.T) {
	for _, c := range oneInstance {
		f, d2 := newL2(t)
		f.say(owner, chat, c.cmd, false)
		if len(f.checkFiles()) != 0 || d2.HasCheck() {
			t.Fatalf("%s: nothing is guessed", c.cmd)
		}
		ms := f.tg.Messages()
		if len(ms) != 1 || !strings.HasPrefix(ms[0].Text, "Use <code>/") || strings.Contains(ms[0].Text, " or ") ||
			!strings.Contains(ms[0].Text, "NAME is one of: "+inst+", "+inst2+".") {
			t.Fatalf("%s: the answer must list the names: %+v", c.cmd, ms)
		}
	}
}

func TestOneInstanceKeepsAWrongName(t *testing.T) {
	for _, c := range oneInstance {
		for _, rest := range []string{" nope", " because it is late"} {
			f := newL(t)
			f.say(owner, chat, c.cmd+rest, false)
			if len(f.checkFiles()) != 0 {
				t.Fatalf("%s%s: a wrong name is never replaced", c.cmd, rest)
			}
			if ms := f.tg.Messages(); len(ms) != 1 || !strings.Contains(ms[0].Text, "NAME is one of: "+inst+".") {
				t.Fatalf("%s%s: want the usage text: %+v", c.cmd, rest, ms)
			}
		}
	}
}

func TestOneInstanceWithoutNameNotForOthers(t *testing.T) {
	for _, c := range oneInstance {
		f := newL(t)
		f.say(999, chat, c.cmd, false)
		f.say(owner, 999, c.cmd, false)
		f.say(owner, chat, c.cmd, true)
		if len(f.checkFiles()) != 0 || len(f.tg.Messages()) != 0 {
			t.Fatalf("%s: others get no reply and write no request", c.cmd)
		}
	}
}

func TestOneInstanceWithoutNameKeepsTheGap(t *testing.T) {
	for _, c := range oneInstance {
		if c.want.Pause > 0 {
			continue // the safety stop has no gap: TestPauseNeverWaits
		}
		f := newL(t)
		f.say(owner, chat, c.cmd, false)
		if _, _, err := f.d.TakeRequests(os.Geteuid(), allowAll); err != nil {
			t.Fatal(err)
		}
		// With and without the name it is the same command for the gap.
		f.now = f.now.Add(RequestGap - time.Second)
		f.say(owner, chat, c.cmd, false)
		f.say(owner, chat, c.cmd+" "+inst, false)
		if len(f.checkFiles()) != 0 {
			t.Fatalf("%s: a second one within RequestGap must not write", c.cmd)
		}
		if ms := f.tg.Messages(); len(ms) != 3 || !strings.Contains(ms[1].Text, "a few seconds ago") {
			t.Fatalf("%s: replies %+v", c.cmd, ms)
		}
		f.now = f.now.Add(time.Second)
		f.say(owner, chat, c.cmd, false)
		if r, _, _ := f.d.TakeRequests(os.Geteuid(), allowAll); r != c.want {
			t.Fatalf("%s: after the gap it is written again: %+v", c.cmd, r)
		}
	}
}

// TestPauseNeverWaits: a second /pause of the same sender is written at once,
// up to the limit of new files a minute. A /resume may have come in between on
// another channel, whose listener is another program: this one cannot know it
// (code6x/pullgate#297). One sender never uses up the limit of the others.
func TestPauseNeverWaits(t *testing.T) {
	f := newL(t)
	for i := range MaxSenderWakesPerMinute + 1 {
		f.now = f.now.Add(time.Second)
		f.say(owner, chat, "/pause "+inst, false)
		want, says := spool.Requests{Pause: 1}, "Pausing"
		if i == MaxSenderWakesPerMinute {
			want, says = spool.Requests{}, "not sent"
		} else {
			// Again before root took it: it is there already, and counts once.
			f.say(owner, chat, "/pause "+inst, false)
		}
		ms := f.tg.Messages()
		r, bad, err := f.d.TakeRequests(os.Geteuid(), allowAll)
		if err != nil || len(bad) != 0 || r != want || !strings.Contains(ms[len(ms)-1].Text, says) {
			t.Fatalf("/pause %d: %+v %v %v, the reply %q", i+1, r, bad, err, ms[len(ms)-1].Text)
		}
	}
	f.say(helper, chat, "/pause "+inst, false)
	if r, _, _ := f.d.TakeRequests(os.Geteuid(), allowAll); r != (spool.Requests{Pause: 1}) {
		t.Fatalf("another sender must still pause: %+v", r)
	}
}

// TestResumeIsSavedBeforeItIsWritten: after a crash, Telegram gives a message
// again when it is not saved as handled. A second /resume could lift a /pause that
// came in between. So with no save there is no /resume; a /pause is written.
func TestResumeIsSavedBeforeItIsWritten(t *testing.T) {
	f := newL(t)
	if err := os.Mkdir(f.l.Cfg.StateFile, 0o700); err != nil { // no save works
		t.Fatal(err)
	}
	f.say(owner, chat, "/resume "+inst, false)
	ms := f.tg.Messages()
	if f.d.HasCheck() || !strings.Contains(ms[len(ms)-1].Text, "was not saved") {
		t.Fatalf("a /resume that can come twice: %+v", ms[len(ms)-1])
	}
	f.say(owner, chat, "/pause "+inst, false)
	if !f.d.Pending(spool.RequestPause) {
		t.Fatal("the safety stop must not need the save")
	}
}

// TestLateResume: a listener that was off gets an old /resume late, and a /pause
// on another channel may be newer (code6x/pullgate#325). An old one writes
// nothing, and so does one from the future: then the clock of the host is behind,
// and hides how old it is. A clock that is some seconds off does no harm, and a
// /pause always counts.
func TestLateResume(t *testing.T) {
	for _, c := range []struct {
		name string
		age  time.Duration
		ok   bool
	}{
		{"now", 0, true},
		{"the clock of the host is ahead", 20 * time.Second, true},
		{"the clock of the host is behind", -20 * time.Second, true},
		{"a minute", MaxResumeAge, true},
		{"a bit more", MaxResumeAge + time.Second, false},
		{"from yesterday", 20 * time.Hour, false},
		{"a minute ahead", -MaxResumeAge, true},
		{"a bit more ahead", -MaxResumeAge - time.Second, false},
		{"two hours old, and the clock of the host is three behind", -time.Hour, false},
	} {
		f := newL(t)
		sent := f.now.Add(-c.age)
		f.tg.Now = func() time.Time { return sent }
		f.say(owner, chat, "/resume", false)
		ms := f.tg.Messages()
		if f.d.Pending(spool.RequestResume) != c.ok || len(ms) != 1 || strings.Contains(ms[0].Text, "does not count") == c.ok {
			t.Fatalf("%s: written %v, the answers %+v", c.name, f.d.Pending(spool.RequestResume), ms)
		}
		if !c.ok {
			if !strings.Contains(ms[0].Text, "sent at "+sent.Format("2006-01-02 15:04")+" UTC; the clock of the host says 2026-11-11 12:00 UTC") {
				t.Fatalf("%s: the answer must show both times: %s", c.name, ms[0].Text)
			}
			// Sent again, it counts at once: the old one starts no gap.
			f.tg.Now = func() time.Time { return f.now }
			f.say(owner, chat, "/resume "+inst, false)
			if !f.d.Pending(spool.RequestResume) {
				t.Fatalf("%s: a new /resume must count", c.name)
			}
		}
		f.tg.Now = func() time.Time { return sent }
		f.say(owner, chat, "/pause", false)
		if !f.d.Pending(spool.RequestPause) {
			t.Fatalf("%s: the safety stop always counts", c.name)
		}
	}
}

// TestResumeWithNoTime: one that has no time does not count.
func TestResumeWithNoTime(t *testing.T) {
	for _, date := range []int64{0, -5} {
		f := newL(t)
		f.now = time.Unix(10, 0) // a host that has no clock starts in 1970
		f.l.Update(context.Background(), telegram.Update{UpdateID: 1, Message: &telegram.Message{MessageID: 1,
			From: &telegram.User{ID: owner}, Chat: telegram.Chat{ID: chat}, Text: "/resume", Date: date}})
		ms := f.tg.Messages()
		if f.d.HasCheck() || len(ms) != 1 || !strings.Contains(ms[0].Text, "does not count") || strings.Contains(ms[0].Text, "sent at") {
			t.Fatalf("date %d: %+v", date, ms)
		}
	}
}

// TestLateResumeSaysHowOnEachSystem: the answer has the command of the host.
func TestLateResumeSaysHowOnEachSystem(t *testing.T) {
	for _, c := range []struct {
		win, mac bool
		want     string
	}{
		{want: "run there <code>pullgate status NAME --resume</code> as root."},
		{win: true, want: `<code>pullgate.exe status NAME --resume</code> in <code>%ProgramData%\pullgate</code> as an administrator.`},
		{mac: true, want: "<code>sudo /Library/pullgate/bin/pullgate status NAME --resume</code>."},
	} {
		l := &Listener{Windows: c.win, MacOS: c.mac}
		if got := l.lateResume(&telegram.Message{Date: 1}); !strings.HasSuffix(got, c.want) {
			t.Errorf("want %q at the end of %q", c.want, got)
		}
	}
}

// TestPauseOnTwoChannels: /pause on one channel, /resume on another, and
// /pause on the first one again, all within a minute. Each channel has its own
// listener.
func TestPauseOnTwoChannels(t *testing.T) {
	a, b := newL(t), newL(t)
	for _, c := range []struct {
		f    *lfix
		text string
		want spool.Requests
	}{{a, "/pause", spool.Requests{Pause: 1}}, {b, "/resume", spool.Requests{Resume: 1}}, {a, "/pause", spool.Requests{Pause: 1}}} {
		c.f.say(owner, chat, c.text, false)
		if r, bad, err := c.f.d.TakeRequests(os.Geteuid(), allowAll); err != nil || len(bad) != 0 || r != c.want {
			t.Fatalf("%s: %+v %v %v", c.text, r, bad, err)
		}
	}
}

// TestPauseAfterResumeIsWritten: a /pause right after a /resume sent by
// mistake is not dropped, for every sender. The gap of a repeated /resume stays.
func TestPauseAfterResumeIsWritten(t *testing.T) {
	f := newL(t)
	take := func() spool.Requests {
		t.Helper()
		r, bad, err := f.d.TakeRequests(os.Geteuid(), allowAll)
		if len(bad) != 0 || err != nil {
			t.Fatal(bad, err)
		}
		return r
	}
	for _, from := range []int64{owner, helper} {
		f.say(from, chat, "/pause", false)
	}
	take()
	f.say(owner, chat, "/resume", false)
	take()
	f.say(owner, chat, "/resume", false)
	if r := take(); r != (spool.Requests{}) {
		t.Fatalf("a second /resume within RequestGap must not write: %+v", r)
	}
	for _, from := range []int64{owner, helper} {
		f.say(from, chat, "/pause", false)
		if r := take(); r != (spool.Requests{Pause: 1}) {
			t.Fatalf("/pause of %d after /resume: %+v", from, r)
		}
	}
}

// TestPauseLimitHoldsAcrossResume: a /resume does not end the limit of new
// /pause files, and each instance has its own.
func TestPauseLimitHoldsAcrossResume(t *testing.T) {
	f, d2 := newL2(t)
	take := func(d spool.Dirs) spool.Requests {
		t.Helper()
		r, bad, err := d.TakeRequests(os.Geteuid(), allowAll)
		if len(bad) != 0 || err != nil {
			t.Fatal(bad, err)
		}
		return r
	}
	f.say(owner, chat, "/pause "+inst2, false)
	take(d2)
	// Each with another approver: the limits of one sender stay out.
	for i := range MaxPauseWakesPerMinute + 1 {
		id := int64(1000 + i)
		f.l.Cfg.Approvers = append(f.l.Cfg.Approvers, config.Approver{Name: "a" + strconv.Itoa(i), Channel: "telegram", ID: strconv.FormatInt(id, 10)})
		f.say(id, chat, "/pause "+inst, false)
		want := spool.Requests{Pause: 1}
		if i == MaxPauseWakesPerMinute {
			want = spool.Requests{}
		}
		if r := take(f.d); r != want {
			t.Fatalf("pause %d: %+v", i+1, r)
		}
		if i < MaxPauseWakesPerMinute {
			f.say(id, chat, "/resume "+inst, false)
			if r := take(f.d); r != (spool.Requests{Resume: 1}) {
				t.Fatalf("resume %d: %+v", i+1, r)
			}
		}
	}
	if ms := f.tg.Messages(); !strings.Contains(ms[len(ms)-1].Text, "not sent") {
		t.Fatalf("the last reply: %q", ms[len(ms)-1].Text)
	}
	f.say(owner, chat, "/pause "+inst2, false)
	if ms := f.tg.Messages(); take(d2) != (spool.Requests{Pause: 1}) {
		t.Fatalf("the other instance has its own limit: %q", ms[len(ms)-1].Text)
	}
}

// driftNotice puts a drift notice with the re-apply button in the outbox
// and lets the listener send it.
func (f *lfix) driftNotice(expires time.Time) int64 {
	f.t.Helper()
	if _, err := f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindDrift, Expires: expires, Text: "pullgate on <b>example-host</b>\n⚠ Drift"}); err != nil {
		f.t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	ms := f.tg.Messages()
	return ms[len(ms)-1].ID
}

// checkFiles is the names and the contents of the check directory.
func (f *lfix) checkFiles() map[string]string {
	f.t.Helper()
	out := map[string]string{}
	es, _ := os.ReadDir(f.d.CheckDir())
	for _, e := range es {
		b, _ := os.ReadFile(filepath.Join(f.d.CheckDir(), e.Name()))
		out[e.Name()] = string(b)
	}
	return out
}

// TestReapplyTapWritesOnlyTheRequest: a tap on the re-apply button of a
// drift notice writes exactly check/reapply, once (DESIGN.md section 25).
func TestReapplyTapWritesOnlyTheRequest(t *testing.T) {
	f := newL(t)
	msg := f.driftNotice(f.now.Add(24 * time.Hour))
	sent := f.tg.Messages()[len(f.tg.Messages())-1]
	if len(sent.Buttons) != 1 || sent.Buttons[0].CallbackData != ReapplyData || sent.Buttons[0].Text != "Apply the same commit again" {
		t.Fatalf("the drift notice has one button: %+v", sent)
	}
	f.tap(owner, chat, msg, ReapplyData)
	if got := f.checkFiles(); len(got) != 1 || got[spool.RequestReapply] != `{"command":"reapply","approvers":["111"]}`+"\n" {
		t.Fatalf("check files: %v", got)
	}
	if es := f.approvals(); len(es) != 0 {
		t.Fatal("no approval")
	}
	last := f.tg.Messages()[len(f.tg.Messages())-1]
	if last.Method != "editMessageText" || !strings.Contains(last.Text, "Re-apply asked") || len(last.Buttons) != 0 {
		t.Fatalf("the notice says so and loses its button: %+v", last)
	}
	// A second tap does nothing.
	_ = os.Remove(filepath.Join(f.d.CheckDir(), spool.RequestReapply))
	f.tap(owner, chat, msg, ReapplyData)
	if got := f.checkFiles(); len(got) != 0 {
		t.Fatalf("a second tap writes nothing: %v", got)
	}
}

func TestReapplyTapsThatDoNotCount(t *testing.T) {
	cases := map[string]func(f *lfix, msg int64){
		"another user":    func(f *lfix, msg int64) { f.tap(owner+1, chat, msg, ReapplyData) },
		"another chat":    func(f *lfix, msg int64) { f.tap(owner, chat+1, msg, ReapplyData) },
		"unknown message": func(f *lfix, msg int64) { f.tap(owner, chat, msg+5, ReapplyData) },
		"after the time limit": func(f *lfix, msg int64) {
			f.now = f.now.Add(25 * time.Hour)
			f.tap(owner, chat, msg, ReapplyData)
		},
		"edited message": func(f *lfix, msg int64) {
			f.tg.EditByThief(msg, "harmless text")
			f.tap(owner, chat, msg, ReapplyData)
		},
		"a question message": func(f *lfix, _ int64) {
			q := f.ask(1, code)
			f.tap(owner, chat, q, ReapplyData)
		},
		"an older notice": func(f *lfix, msg int64) {
			f.driftNotice(f.now.Add(24 * time.Hour)) // replaces it
			f.tap(owner, chat, msg, ReapplyData)
		},
		"an instance that is not in the config any more": func(f *lfix, msg int64) {
			f.l.Cfg.Instances = []string{"another"}
			f.tap(owner, chat, msg, ReapplyData)
		},
	}
	for n, c := range cases {
		t.Run(n, func(t *testing.T) {
			f := newL(t)
			msg := f.driftNotice(f.now.Add(24 * time.Hour))
			c(f, msg)
			if got := f.checkFiles(); len(got) != 0 {
				t.Fatalf("the tap must write nothing, got %v", got)
			}
			if a := f.tg.Answers; len(a) == 0 || a[len(a)-1] != Closed {
				t.Fatalf("the tap must get the answer %q, got %v", Closed, a)
			}
		})
	}
}

// TestOldDriftNoticeHasNoButton: a drift notice past its time is sent
// without the button.
func TestOldDriftNoticeHasNoButton(t *testing.T) {
	f := newL(t)
	f.driftNotice(f.now.Add(-time.Minute))
	if m := f.tg.Messages()[len(f.tg.Messages())-1]; m.Method != "sendMessage" || len(m.Buttons) != 0 {
		t.Fatalf("no button: %+v", m)
	}
	if len(f.l.st.Drift) != 0 {
		t.Fatal("nothing kept")
	}
}

func sameApproval(a, b spool.Approval) bool {
	return a.QuestionID == b.QuestionID && a.Action == b.Action && a.Approver == b.Approver && string(a.Evidence) == string(b.Evidence)
}

// TestApproversOfTheChannel: any [[approver]] of the channel may tap a
// question or send a command, and both name the approver, so root can
// check the subset of the instance. Only /update needs update = true
// (DESIGN.md section 30).
func TestApproversOfTheChannel(t *testing.T) {
	f := newL(t)
	msg := f.ask(1, code)
	f.tap(helper, chat, msg, "s:"+code)
	es := f.approvals()
	if len(es) != 1 || !sameApproval(es[0].Approval, spool.Approval{QuestionID: code, Action: "skip", Approver: strconv.Itoa(helper)}) {
		t.Fatalf("the helper's tap must name the helper: %+v", es)
	}
	f.say(444, chat, "/check", false)
	if f.d.HasCheck() {
		t.Fatal("a person who is no approver must not send /check")
	}
	f.say(helper, chat, "/check", false)
	if got := f.checkFiles(); got[spool.CheckFile] != `{"command":"check","approvers":["333"]}`+"\n" {
		t.Fatalf("the helper's /check must name the helper: %v", got)
	}
	f.now = f.now.Add(RequestGap)
	f.say(helper, chat, "/pause "+inst, false)
	if got := f.checkFiles(); got[spool.RequestPause] != `{"command":"pause","approvers":["333"]}`+"\n" {
		t.Fatalf("the helper's /pause must name the helper: %v", got)
	}
	self := spool.Dirs{Base: f.d.Base, Name: spool.SelfName}
	if err := self.Ensure(uint32(os.Geteuid()), spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	f.say(helper, chat, "/update", false)
	if self.HasCheck() {
		t.Fatal("an approver without update = true must not send /update")
	}
	if last := f.tg.Messages()[len(f.tg.Messages())-1]; !strings.Contains(last.Text, "update = true") {
		t.Fatalf("the helper gets a reply: %q", last.Text)
	}
	f.say(owner, chat, "/update", false)
	b, err := os.ReadFile(filepath.Join(self.CheckDir(), spool.CheckFile))
	if err != nil || string(b) != `{"command":"update","approvers":["111"]}`+"\n" {
		t.Fatalf("the owner's /update: %q %v", b, err)
	}
}

// TestTapOutsideTheSubsetLeavesTheQuestionOpen: root lists the approvers
// it accepts for a question. A tap of another approver of the channel
// writes nothing and does not use up the question: the allowed approver
// can still tap it (DESIGN.md section 30).
func TestTapOutsideTheSubsetLeavesTheQuestionOpen(t *testing.T) {
	f := newL(t)
	if _, err := f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: 1, Code: code, Expires: f.now.Add(time.Hour), Text: "pullgate on <b>example-host</b>\nApply this commit?", Approvers: []string{strconv.Itoa(owner)}}); err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	ms := f.tg.Messages()
	msg := ms[len(ms)-1].ID
	f.tap(helper, chat, msg, "a:"+code)
	if es := f.approvals(); len(es) != 0 {
		t.Fatalf("a tap outside the subset must write nothing: %+v", es)
	}
	f.tap(owner, chat, msg, "a:"+code)
	if es := f.approvals(); len(es) != 1 || es[0].Approval.Approver != strconv.Itoa(owner) {
		t.Fatalf("the allowed approver's tap must still count: %+v", es)
	}
}

// TestUpdateQuestionNeedsAnUpdateApprover: on a question about an update
// of pullgate, only an approver with update = true counts; another tap
// leaves it open.
func TestUpdateQuestionNeedsAnUpdateApprover(t *testing.T) {
	f := newL(t)
	self := spool.Dirs{Base: f.d.Base, Name: spool.SelfName}
	if err := self.Ensure(uint32(os.Geteuid()), spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	if _, err := self.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: 1, Code: code, Expires: f.now.Add(time.Hour), Text: "Update pullgate?"}); err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	ms := f.tg.Messages()
	msg := ms[len(ms)-1].ID
	f.tap(helper, chat, msg, "a:"+code)
	if es, _ := self.TakeApprovals(os.Geteuid(), 0); len(es) != 0 {
		t.Fatal("an approver without update = true must not approve an update")
	}
	f.tap(owner, chat, msg, "a:"+code)
	if es, _ := self.TakeApprovals(os.Geteuid(), 0); len(es) != 1 {
		t.Fatal("the owner's tap must still count")
	}
}

// TestOthersDoNotHoldBackTheApprovers: the listener's limit of one
// request a minute is per sender, so an approver whom root refuses for an
// instance cannot keep its approvers from sending the same command.
func TestOthersDoNotHoldBackTheApprovers(t *testing.T) {
	f := newL(t)
	f.say(helper, chat, "/pause "+inst, false)
	f.say(helper, chat, "/check "+inst, false)
	if got := f.checkFiles(); !strings.Contains(got[spool.RequestPause], `"333"`) || !strings.Contains(got[spool.CheckFile], `"333"`) {
		t.Fatalf("the helper's requests: %v", got)
	}
	f.now = f.now.Add(time.Second)
	f.say(owner, chat, "/pause "+inst, false)
	f.say(owner, chat, "/check "+inst, false)
	if got := f.checkFiles(); !strings.Contains(got[spool.RequestPause], `"111"`) || !strings.Contains(got[spool.CheckFile], `"111"`) {
		t.Fatalf("the owner's requests must be written too: %v", got)
	}
	// The same sender is still limited.
	f.say(owner, chat, "/status "+inst, false)
	if err := os.Remove(filepath.Join(f.d.CheckDir(), spool.RequestStatus)); err != nil {
		t.Fatal(err)
	}
	f.say(owner, chat, "/status "+inst, false)
	if _, ok := f.checkFiles()[spool.RequestStatus]; ok {
		t.Fatal("a second /status of the same sender within a minute writes nothing")
	}
}

// TestReapplyTapOutsideTheSubsetLeavesTheButton: root lists the approvers
// whose tap it takes. A tap of another approver of the channel writes
// nothing and leaves the button for them (DESIGN.md section 30).
func TestReapplyTapOutsideTheSubsetLeavesTheButton(t *testing.T) {
	f := newL(t)
	if _, err := f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindDrift, Expires: f.now.Add(24 * time.Hour), Text: "drift on <b>example-host</b>", Approvers: []string{strconv.Itoa(owner)}}); err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	ms := f.tg.Messages()
	msg := ms[len(ms)-1].ID
	f.tap(helper, chat, msg, ReapplyData)
	if got := f.checkFiles(); len(got) != 0 {
		t.Fatalf("a tap outside the subset must write nothing: %v", got)
	}
	f.tap(owner, chat, msg, ReapplyData)
	if got := f.checkFiles(); got[spool.RequestReapply] != `{"command":"reapply","approvers":["111"]}`+"\n" {
		t.Fatalf("the owner's tap must still count: %v", got)
	}
}

// TestReapplyTapNamesItsApprover: the drift button is a command, so any
// approver of the instance may tap it, and the request names who tapped;
// a person who is no approver writes nothing.
func TestReapplyTapNamesItsApprover(t *testing.T) {
	f := newL(t)
	if _, err := f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindDrift, Expires: f.now.Add(24 * time.Hour), Text: "drift on <b>example-host</b>", Approvers: []string{strconv.Itoa(owner), strconv.Itoa(helper)}}); err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	ms := f.tg.Messages()
	msg := ms[len(ms)-1].ID
	f.tap(444, chat, msg, ReapplyData)
	if got := f.checkFiles(); len(got) != 0 {
		t.Fatalf("a stranger's tap must write nothing: %v", got)
	}
	f.tap(helper, chat, msg, ReapplyData)
	if got := f.checkFiles(); got[spool.RequestReapply] != `{"command":"reapply","approvers":["333"]}`+"\n" {
		t.Fatalf("the helper's tap counts and names the helper: %v", got)
	}
}

// TestOldDriftNoticeKeepsTheOldRule: a drift notice of an older pullgate
// names no approvers, so its button takes only an approver with update =
// true, as before.
func TestOldDriftNoticeKeepsTheOldRule(t *testing.T) {
	f := newL(t)
	msg := f.driftNotice(f.now.Add(24 * time.Hour))
	f.tap(helper, chat, msg, ReapplyData)
	if got := f.checkFiles(); len(got) != 0 {
		t.Fatalf("a helper's tap on an old notice must write nothing: %v", got)
	}
	f.tap(owner, chat, msg, ReapplyData)
	if got := f.checkFiles(); got[spool.RequestReapply] != `{"command":"reapply","approvers":["111"]}`+"\n" {
		t.Fatalf("the owner's tap counts: %v", got)
	}
}

// allowAll accepts every command, for tests that only count requests.
func allowAll(string, string) string { return "" }

// TestWakesStayBelowTheTriggerLimit: all approvers together write at most
// MaxWakesPerMinute requests a minute for an instance, and one sender at
// most MaxSenderWakesPerMinute, so the path unit never reaches its
// trigger limit and one approver cannot use up the minute of the others.
// /pause, the safety stop, is never held back by it.
func TestWakesStayBelowTheTriggerLimit(t *testing.T) {
	f := newL(t)
	send := func(from int64, text string) bool {
		t.Helper()
		_ = os.RemoveAll(f.d.CheckDir()) // root took the last one
		if err := os.Mkdir(f.d.CheckDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		f.now = f.now.Add(time.Second)
		f.say(from, chat, text, false)
		return len(f.checkFiles()) > 0
	}
	cmds := []string{"/check " + inst, "/status " + inst, "/doctor " + inst, "/resume " + inst, "/ask_again " + inst}
	count := func(from int64) int {
		n := 0
		for _, c := range cmds {
			if send(from, c) {
				n++
			}
		}
		return n
	}
	if n := count(helper); n != MaxSenderWakesPerMinute {
		t.Fatalf("the helper wrote %d requests in a minute, want %d", n, MaxSenderWakesPerMinute)
	}
	if n := count(owner); n != MaxWakesPerMinute-MaxSenderWakesPerMinute {
		t.Fatalf("the owner wrote %d requests in the same minute, want %d", n, MaxWakesPerMinute-MaxSenderWakesPerMinute)
	}
	if last := f.tg.Messages()[len(f.tg.Messages())-1]; !strings.Contains(last.Text, "not sent") {
		t.Fatalf("over the limit the reply says that nothing was sent: %q", last.Text)
	}
	if !send(owner, "/pause "+inst) {
		t.Fatal("/pause must be written in a full minute")
	}
	// A request added to a file that root has not read yet starts
	// nothing new, so it is written in a full minute too.
	if err := f.d.WriteRequest(spool.RequestAskAgain, strconv.Itoa(owner)); err != nil {
		t.Fatal(err)
	}
	f.l.lastCheck = nil // only the minute is full, not the gap
	f.say(helper, chat, "/ask_again "+inst, false)
	if got := f.checkFiles()[spool.RequestAskAgain]; got != `{"command":"ask_again","approvers":["111","333"]}`+"\n" {
		t.Fatalf("the helper's request must be added: %q", got)
	}
	// A drift tap counts too, and over the limit the button stays.
	if _, err := f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindDrift, Expires: f.now.Add(24 * time.Hour), Text: "drift on <b>example-host</b>", Approvers: []string{strconv.Itoa(owner)}}); err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	ms := f.tg.Messages()
	drift := ms[len(ms)-1].ID
	_ = os.RemoveAll(f.d.CheckDir()) // root took them
	if err := os.Mkdir(f.d.CheckDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	f.tap(owner, chat, drift, ReapplyData)
	if got := f.checkFiles(); len(got) != 0 || len(f.l.st.Drift) != 1 {
		t.Fatalf("over the limit a drift tap writes nothing and keeps the button: %v %d", got, len(f.l.st.Drift))
	}
	// A minute later the owner may write again.
	f.now = f.now.Add(time.Minute)
	if !send(owner, "/status "+inst) {
		t.Fatal("a minute later the owner's /status must be written")
	}
}

// TestPauseHasItsOwnCount: /pause has its own count of new files a
// minute per instance, so all writes together stay below the trigger limit
// of the path unit (TriggerLimitBurst=10). One is left for a request that is
// added to a file in the moment when root takes it: a new file, not counted.
func TestPauseHasItsOwnCount(t *testing.T) {
	if MaxWakesPerMinute+MaxPauseWakesPerMinute+1 > 10 {
		t.Fatal("the counts must stay below the trigger limit of the path unit")
	}
	f := newL(t)
	for i := range MaxPauseWakesPerMinute {
		if !f.l.wakeFor(spool.RequestPause, inst, int64(1000+i)) {
			t.Fatalf("pause %d must be allowed", i+1)
		}
	}
	if f.l.wakeFor(spool.RequestPause, inst, 2000) {
		t.Fatal("one more new /pause file in the minute must wait")
	}
	if !f.l.wakeFor(spool.RequestStatus, inst, 2000) {
		t.Fatal("the other commands have their own count")
	}
	f.now = f.now.Add(time.Minute)
	if !f.l.wakeFor(spool.RequestPause, inst, 2000) {
		t.Fatal("a minute later /pause is allowed again")
	}
}

// TestTheTapNamesTheApprover: the edit after a tap names the approver who
// tapped, and a later tap on the decided message tells an approver who
// decided it. A person who is not an approver learns no name
// (code6x/pullgate#164).
func TestTheTapNamesTheApprover(t *testing.T) {
	f := newL(t)
	msg := f.ask(1, code)
	f.tap(helper, chat, msg, "a:"+code)
	last := f.tg.Messages()[len(f.tg.Messages())-1]
	if last.Method != "editMessageText" || !strings.Contains(last.Text, "Apply tapped by helper. Waiting for the host.") || len(last.Buttons) != 0 {
		t.Fatalf("the edit must name the approver and lose its buttons: %+v", last)
	}
	if strings.Contains(last.Text, strconv.Itoa(helper)) {
		t.Fatalf("the edit must not show the ID: %q", last.Text)
	}
	f.tap(owner, chat, msg, "s:"+code)
	if es := f.approvals(); len(es) != 1 || es[0].Approval.Action != "apply" {
		t.Fatalf("only the first tap counts: %+v", es)
	}
	ans := f.tg.CallbackAnswers()
	if got := ans[len(ans)-1]; got != "Already decided by helper." {
		t.Fatalf("a late tap of an approver: %q", got)
	}
	f.tap(444, chat, msg, "s:"+code)
	ans = f.tg.CallbackAnswers()
	if got := ans[len(ans)-1]; got != Closed {
		t.Fatalf("a person who is no approver learns no name: %q", got)
	}
	// The name is kept in memory only (the state file stays readable by
	// an older pullgate): after a restart, the old answer.
	f.l = &Listener{Cfg: f.l.Cfg, TG: f.l.TG, Log: f.l.Log, Now: f.l.Now}
	if err := f.l.Load(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(f.l.Cfg.StateFile)
	if err != nil || strings.Contains(string(b), "decided") {
		t.Fatalf("the state file must not hold the name: %s %v", b, err)
	}
	f.tap(owner, chat, msg, "a:"+code)
	ans = f.tg.CallbackAnswers()
	if got := ans[len(ans)-1]; got != Closed {
		t.Fatalf("a late tap after a restart: %q", got)
	}
}

// TestASkipTapNamesTheApprover: the edit after a Skip names the approver.
func TestASkipTapNamesTheApprover(t *testing.T) {
	f := newL(t)
	msg := f.ask(1, code)
	f.tap(owner, chat, msg, "s:"+code)
	last := f.tg.Messages()[len(f.tg.Messages())-1]
	if last.Method != "editMessageText" || !strings.Contains(last.Text, "Skipped by owner.") {
		t.Fatalf("the edit must name the approver: %+v", last)
	}
}

// TestRootsEditForgetsTheName: after a tap here, root's edit (a decision
// on another channel won, or root closed the question) means the tap here
// may not be the one that counted: a late tap gets the old text.
func TestRootsEditForgetsTheName(t *testing.T) {
	f := newL(t)
	msg := f.ask(1, code)
	f.tap(helper, chat, msg, "a:"+code)
	if _, err := f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindEdit, Question: 1, Text: "pullgate on <b>example-host</b>\nThis question was decided by owner on the channel backup."}); err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	f.tap(owner, chat, msg, "a:"+code)
	ans := f.tg.CallbackAnswers()
	if got := ans[len(ans)-1]; got != Closed {
		t.Fatalf("a late tap after root's edit: %q", got)
	}
}

// TestAClosedQuestionNamesNobody: a question that root closed (an edit
// of the outbox, not a tap in this chat) answers a late tap with the old
// text: the channel does not know the name.
func TestAClosedQuestionNamesNobody(t *testing.T) {
	f := newL(t)
	msg := f.ask(1, code)
	if _, err := f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindEdit, Question: 1, Text: "pullgate on <b>example-host</b>\nThis question was decided by owner on the channel backup."}); err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	f.tap(helper, chat, msg, "a:"+code)
	if es := f.approvals(); len(es) != 0 {
		t.Fatalf("a closed question takes no tap: %+v", es)
	}
	ans := f.tg.CallbackAnswers()
	if got := ans[len(ans)-1]; got != Closed {
		t.Fatalf("a tap on a closed question: %q", got)
	}
}
