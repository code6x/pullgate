package listener

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
)

// second is an approver with reboot = true and no update = true.
const second = 444

// newReboot is newL with the spool of /reboot, and a second admin who may
// reboot (reboot = true) but not update.
func newReboot(t *testing.T) (*lfix, spool.Dirs) {
	t.Helper()
	f := newL(t)
	rb := spool.Dirs{Base: f.d.Base, Name: spool.RebootName}
	if err := rb.Ensure(uint32(os.Geteuid()), spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	f.l.Cfg.Approvers[0].Reboot = true
	f.l.Cfg.Approvers = append(f.l.Cfg.Approvers, config.Approver{Name: "second-admin", Channel: "telegram", ID: strconv.Itoa(second), Reboot: true})
	return f, rb
}

func rebootFiles(t *testing.T, rb spool.Dirs) map[string]string {
	t.Helper()
	out := map[string]string{}
	es, _ := os.ReadDir(rb.CheckDir())
	for _, e := range es {
		b, _ := os.ReadFile(filepath.Join(rb.CheckDir(), e.Name()))
		out[e.Name()] = string(b)
	}
	return out
}

// TestRebootCommand: only exactly /reboot, from an approver with reboot =
// true, in the chat, not edited, writes the request; its content is fixed
// (DESIGN.md section 33).
func TestRebootCommand(t *testing.T) {
	f, rb := newReboot(t)
	self := spool.Dirs{Base: f.d.Base, Name: spool.SelfName}
	for _, tt := range []struct {
		name       string
		from, chat int64
		text       string
		edited     bool
	}{
		{"a stranger", 999, chat, "/reboot", false},
		{"an approver without reboot = true", helper, chat, "/reboot", false},
		{"another chat", second, chat + 1, "/reboot", false},
		{"edited", second, chat, "/reboot", true},
		{"with words", second, chat, "/reboot now", false},
		{"with words and a command", second, chat, "/reboot systemctl poweroff", false},
		{"another bot", second, chat, "/reboot@otherbot", false},
		{"a longer word", second, chat, "/rebootx", false},
		{"a space before", second, chat, " /reboot", false},
		{"a new line after", second, chat, "/reboot\n", false},
		{"as an instance", second, chat, "/check " + spool.RebootName, false},
	} {
		f.say(tt.from, tt.chat, tt.text, tt.edited)
		if got := rebootFiles(t, rb); len(got) != 0 || f.d.HasCheck() || self.HasCheck() {
			t.Fatalf("%s: must write no request: %v", tt.name, got)
		}
	}
	n := len(f.tg.Messages())
	f.say(second, chat, "/reboot", false)
	got := rebootFiles(t, rb)
	if len(got) != 1 || got[spool.CheckFile] != `{"command":"reboot","approvers":["444"]}`+"\n" {
		t.Fatalf("the request must be the fixed command and the approver: %v", got)
	}
	if f.d.HasCheck() || self.HasCheck() {
		t.Fatal("/reboot must write only the request of /reboot")
	}
	ms := f.tg.Messages()
	if len(ms) != n+1 || !strings.Contains(ms[n].Text, "Asking the host about a reboot") || ms[n].ReplyTo == 0 {
		t.Fatalf("the reply must say it asks: %+v", ms[n:])
	}
	// Root takes it only as "reboot", in the spool of /reboot.
	var asked []string
	c, bad, err := rb.TakeChecks(os.Geteuid(), func(cmd, a string) string {
		if cmd != spool.CommandReboot {
			return "not reboot"
		}
		asked = append(asked, a)
		return ""
	})
	if c != 1 || len(bad) != 0 || err != nil || len(asked) != 1 || asked[0] != "444" {
		t.Fatalf("the request must be valid for root: %d %v %v %v", c, bad, err, asked)
	}
	// A second /reboot within CheckGap writes nothing.
	f.say(second, chat, "/reboot", false)
	if len(rebootFiles(t, rb)) != 0 {
		t.Fatal("a second /reboot within CheckGap must write nothing")
	}
	f.now = f.now.Add(CheckGap)
	f.say(owner, chat, "/reboot", false)
	if got := rebootFiles(t, rb); got[spool.CheckFile] != `{"command":"reboot","approvers":["111"]}`+"\n" {
		t.Fatalf("the owner with reboot = true may send it too: %v", got)
	}
}

// TestRebootCommandTellsWhoMayNot: an approver without reboot = true gets
// a reply that names the flag; a stranger gets nothing.
func TestRebootCommandTellsWhoMayNot(t *testing.T) {
	f, _ := newReboot(t)
	f.say(999, chat, "/reboot", false)
	if len(f.tg.Messages()) != 0 {
		t.Fatal("a stranger gets no reply")
	}
	f.say(helper, chat, "/reboot", false)
	ms := f.tg.Messages()
	if len(ms) != 1 || !strings.Contains(ms[0].Text, "reboot = true") {
		t.Fatalf("the reply must name the flag: %+v", ms)
	}
}

// TestRebootCommandWithoutDirectory: before root made the spool of
// /reboot, the reply says how to fix it.
func TestRebootCommandWithoutDirectory(t *testing.T) {
	f := newL(t)
	f.l.Cfg.Approvers[0].Reboot = true
	f.say(owner, chat, "/reboot", false)
	ms := f.tg.Messages()
	if len(ms) != 1 || !strings.Contains(ms[0].Text, "was not saved") || !strings.Contains(ms[0].Text, "pullgate-reboot.service") {
		t.Fatalf("want one reply that says how to fix it: %+v", ms)
	}
}

// TestRebootNotOnWindows: the Windows agent has no /reboot, in /help, the
// menu, or as a command.
func TestRebootNotOnWindows(t *testing.T) {
	f, rb := newReboot(t)
	f.l.Windows = true
	if strings.Contains(f.l.helpText(), "<code>/reboot</code>") {
		t.Fatal("/help must not list /reboot on Windows")
	}
	f.say(owner, chat, "/reboot", false)
	if len(rebootFiles(t, rb)) != 0 {
		t.Fatal("no request on Windows")
	}
	f.l.Windows = false
	if !strings.Contains(f.l.helpText(), "/reboot") {
		t.Fatal("/help must list /reboot")
	}
}

// rebootAsk puts a reboot question in the outbox of /reboot and lets the
// listener send it.
func (f *lfix) rebootAsk(rb spool.Dirs, c string, expires time.Time) int64 {
	f.t.Helper()
	if _, err := rb.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: 1, Code: c, Expires: expires, Text: "pullgate on <b>example-host</b>, reboot of the host\nReboot this host?"}); err != nil {
		f.t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	ms := f.tg.Messages()
	return ms[len(ms)-1].ID
}

// TestRebootQuestionTaps: the question has "Reboot now" and "Cancel"; a
// tap writes the approval to the inbox of /reboot only, and only from an
// approver with reboot = true.
func TestRebootQuestionTaps(t *testing.T) {
	f, rb := newReboot(t)
	c := strings.Repeat("r", 22)
	msg := f.rebootAsk(rb, c, f.now.Add(10*time.Minute))
	m := f.tg.Messages()[len(f.tg.Messages())-1]
	if len(m.Buttons) != 2 || m.Buttons[0].Text != "Reboot now" || m.Buttons[1].Text != "Cancel" || m.Buttons[0].CallbackData != "a:"+c || m.Buttons[1].CallbackData != "s:"+c {
		t.Fatalf("the question has Reboot now and Cancel: %+v", m)
	}
	// An approver without reboot = true, a stranger, another chat: no
	// approval, and the question stays open.
	f.tap(helper, chat, msg, "a:"+c)
	f.tap(999, chat, msg, "a:"+c)
	f.tap(second, chat+1, msg, "a:"+c)
	if es, _ := rb.TakeApprovals(os.Geteuid(), 0); len(es) != 0 {
		t.Fatalf("no approval from those: %+v", es)
	}
	f.tap(second, chat, msg, "a:"+c)
	es, err := rb.TakeApprovals(os.Geteuid(), 0)
	if err != nil || len(es) != 1 || es[0].Approval.QuestionID != c || es[0].Approval.Action != "apply" || es[0].Approval.Approver != strconv.Itoa(second) {
		t.Fatalf("the tap must write the approval to the inbox of /reboot: %+v %v", es, err)
	}
	if es := f.approvals(); len(es) != 0 {
		t.Fatal("never to an instance")
	}
	last := f.tg.Messages()[len(f.tg.Messages())-1]
	if !strings.Contains(last.Text, "Reboot now tapped") {
		t.Fatalf("the question says so: %+v", last)
	}
	// Cancel on a second question.
	c2 := strings.Repeat("s", 22)
	if _, err := rb.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: 2, Code: c2, Expires: f.now.Add(10 * time.Minute), Text: "Reboot this host?"}); err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	msg2 := f.tg.Messages()[len(f.tg.Messages())-1].ID
	f.tap(owner, chat, msg2, "s:"+c2)
	if es, _ := rb.TakeApprovals(os.Geteuid(), 0); len(es) != 1 || es[0].Approval.Action != "skip" {
		t.Fatalf("Cancel is a skip: %+v", es)
	}
	if last := f.tg.Messages()[len(f.tg.Messages())-1]; !strings.Contains(last.Text, "Cancelled") {
		t.Fatalf("the question says so: %+v", last)
	}
}

// TestRebootQuestionExpired: a reboot question that expired before the
// send has no buttons, and says so.
func TestRebootQuestionExpired(t *testing.T) {
	f, rb := newReboot(t)
	f.rebootAsk(rb, strings.Repeat("r", 22), f.now.Add(-time.Second))
	m := f.tg.Messages()[len(f.tg.Messages())-1]
	if len(m.Buttons) != 0 || !strings.Contains(m.Text, "Nothing was rebooted") || !strings.Contains(m.Text, "/reboot") {
		t.Fatalf("an expired question has no buttons: %+v", m)
	}
}

// rebootNotice puts the notice "A reboot is needed" with its button in the
// outbox of /reboot and lets the listener send it.
func (f *lfix) rebootNotice(rb spool.Dirs, expires time.Time) int64 {
	f.t.Helper()
	if _, err := rb.Send(os.Getegid(), spool.Message{Kind: spool.KindDrift, Expires: expires, Text: "pullgate on <b>example-host</b>, reboot of the host\nA reboot is needed."}); err != nil {
		f.t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	ms := f.tg.Messages()
	return ms[len(ms)-1].ID
}

// TestRebootNoticeButton: the button of the notice writes the same fixed
// request as /reboot, once, and only from an approver with reboot = true.
func TestRebootNoticeButton(t *testing.T) {
	f, rb := newReboot(t)
	msg := f.rebootNotice(rb, f.now.Add(24*time.Hour))
	sent := f.tg.Messages()[len(f.tg.Messages())-1]
	if len(sent.Buttons) != 1 || sent.Buttons[0].Text != "Reboot now" || sent.Buttons[0].CallbackData != RebootData {
		t.Fatalf("the notice has one button Reboot now: %+v", sent)
	}
	f.tap(helper, chat, msg, RebootData)
	f.tap(999, chat, msg, RebootData)
	f.tap(second, chat+1, msg, RebootData)
	if got := rebootFiles(t, rb); len(got) != 0 {
		t.Fatalf("no request from those: %v", got)
	}
	f.tap(second, chat, msg, RebootData)
	if got := rebootFiles(t, rb); len(got) != 1 || got[spool.CheckFile] != `{"command":"reboot","approvers":["444"]}`+"\n" {
		t.Fatalf("the tap writes the fixed request: %v", got)
	}
	if es, _ := rb.TakeApprovals(os.Geteuid(), 0); len(es) != 0 {
		t.Fatal("the button never writes an approval: root asks first")
	}
	last := f.tg.Messages()[len(f.tg.Messages())-1]
	if last.Method != "editMessageText" || !strings.Contains(last.Text, "Reboot asked") {
		t.Fatalf("the notice says so: %+v", last)
	}
	// A second tap does nothing.
	_ = os.Remove(filepath.Join(rb.CheckDir(), spool.CheckFile))
	f.now = f.now.Add(time.Minute)
	f.tap(second, chat, msg, RebootData)
	if got := rebootFiles(t, rb); len(got) != 0 {
		t.Fatalf("a second tap writes nothing: %v", got)
	}
}

// TestRebootNoticeButtonsThatDoNotCount: an old notice, the re-apply data
// on a reboot notice, and the reboot data on a drift notice write
// nothing.
func TestRebootNoticeButtonsThatDoNotCount(t *testing.T) {
	f, rb := newReboot(t)
	msg := f.rebootNotice(rb, f.now.Add(time.Hour))
	f.tap(second, chat, msg, ReapplyData)
	f.now = f.now.Add(time.Hour)
	f.tap(second, chat, msg, RebootData)
	if got := rebootFiles(t, rb); len(got) != 0 || len(f.checkFiles()) != 0 {
		t.Fatalf("no request: %v", got)
	}
	// The reboot data on a drift notice of an instance writes nothing.
	f.now = f.now.Add(time.Minute)
	dmsg := f.driftNotice(f.now.Add(time.Hour))
	f.tap(second, chat, dmsg, RebootData)
	if got := rebootFiles(t, rb); len(got) != 0 || len(f.checkFiles()) != 0 {
		t.Fatalf("no request: %v", got)
	}
}

// TestCommandsNotOnMacOS: /help and the menu leave out what macOS lacks,
// and the answer says it, instead of a key that the config refuses.
func TestCommandsNotOnMacOS(t *testing.T) {
	f, rb := newReboot(t)
	f.l.MacOS = true
	for _, c := range []string{"reboot", "add", "host"} {
		if strings.Contains(f.l.helpText(), "<code>/"+c+"</code>") || slices.Contains(MacOSCommands(), "/"+c) {
			t.Errorf("/help or the menu lists /%s on macOS", c)
		}
		f.say(owner, chat, "/"+c, false)
		// /reboot and /add act, so they are no links.
		want := "<code>/" + c + "</code>"
		if c == "host" {
			want = "/host"
		}
		if m := f.tg.Messages(); len(m) == 0 || !strings.Contains(m[len(m)-1].Text, want+" is not supported on macOS") {
			t.Errorf("/%s: %+v", c, m)
		}
	}
	if len(rebootFiles(t, rb)) != 0 {
		t.Error("a request on macOS")
	}
	if !strings.Contains(f.l.helpText(), "<code>/update</code>") || !slices.Contains(MacOSCommands(), "/update") {
		t.Error("/help or the menu does not list /update on macOS")
	}
}
