package listener

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
)

// newAdd is newL with the spool of /add.
func newAdd(t *testing.T) (*lfix, spool.Dirs) {
	t.Helper()
	f := newL(t)
	ad := spool.Dirs{Base: f.d.Base, Name: spool.AddName}
	if err := ad.Ensure(uint32(os.Geteuid()), spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	return f, ad
}

// TestAddCommand: only exactly /add, from an approver with update = true,
// in the chat, not edited, writes the request; its content is fixed and
// holds nothing from the message (DESIGN.md section 34).
func TestAddCommand(t *testing.T) {
	f, ad := newAdd(t)
	self := spool.Dirs{Base: f.d.Base, Name: spool.SelfName}
	for _, tt := range []struct {
		name       string
		from, chat int64
		text       string
		edited     bool
	}{
		{"a stranger", 999, chat, "/add", false},
		{"an approver without update = true", helper, chat, "/add", false},
		{"another chat", owner, chat + 1, "/add", false},
		{"edited", owner, chat, "/add", true},
		{"with a name", owner, chat, "/add example-app", false},
		{"with fields", owner, chat, "/add example-app https://github.com/a/b/releases/download/v1.0.0/b.tar.gz", false},
		{"another bot", owner, chat, "/add@otherbot", false},
		{"a longer word", owner, chat, "/addx", false},
		{"a new line after", owner, chat, "/add\n", false},
		{"as an instance", owner, chat, "/check " + spool.AddName, false},
	} {
		f.say(tt.from, tt.chat, tt.text, tt.edited)
		if got := rebootFiles(t, ad); len(got) != 0 || f.d.HasCheck() || self.HasCheck() {
			t.Fatalf("%s: must write no request: %v", tt.name, got)
		}
	}
	n := len(f.tg.Messages())
	f.say(owner, chat, "/add", false)
	got := rebootFiles(t, ad)
	if len(got) != 1 || got[spool.CheckFile] != `{"command":"add","approvers":["111"]}`+"\n" {
		t.Fatalf("the request must be the fixed command and the approver: %v", got)
	}
	ms := f.tg.Messages()
	if len(ms) != n+1 || !strings.Contains(ms[n].Text, "Looking for add requests") {
		t.Fatalf("the reply must say it looks: %+v", ms[n:])
	}
	// Root takes it only as "add", in the spool of /add.
	c, bad, err := ad.TakeChecks(os.Geteuid(), func(cmd, _ string) string {
		if cmd != spool.CommandAdd {
			return "not add"
		}
		return ""
	})
	if c != 1 || len(bad) != 0 || err != nil {
		t.Fatalf("the request must be valid for root: %d %v %v", c, bad, err)
	}
	// A second /add within CheckGap writes nothing.
	f.say(owner, chat, "/add", false)
	if len(rebootFiles(t, ad)) != 0 {
		t.Fatal("a second /add within CheckGap must write nothing")
	}
}

// TestAddCommandReplies: the helper hears about the flag, /add with words
// hears that no fields come from a message, a stranger hears nothing.
func TestAddCommandReplies(t *testing.T) {
	f, _ := newAdd(t)
	f.say(999, chat, "/add", false)
	if len(f.tg.Messages()) != 0 {
		t.Fatal("a stranger gets no reply")
	}
	f.say(helper, chat, "/add", false)
	f.say(owner, chat, "/add example-app git@github.com:a/b.git", false)
	ms := f.tg.Messages()
	if len(ms) != 2 || !strings.Contains(ms[0].Text, "update = true") || ms[1].Text != addNoFields {
		t.Fatalf("replies: %+v", ms)
	}
	if strings.Contains(ms[1].Text, "git@github.com") {
		t.Fatal("the reply echoes the message")
	}
}

// TestAddCommandWithoutDirectory: before root made the spool of /add, the
// reply says how to fix it.
func TestAddCommandWithoutDirectory(t *testing.T) {
	f := newL(t)
	f.say(owner, chat, "/add", false)
	ms := f.tg.Messages()
	if len(ms) != 1 || !strings.Contains(ms[0].Text, "was not saved") || !strings.Contains(ms[0].Text, "pullgate-add.service") {
		t.Fatalf("want one reply that says how to fix it: %+v", ms)
	}
}

// TestAddNotOnWindows: the Windows agent has no /add.
func TestAddNotOnWindows(t *testing.T) {
	f, ad := newAdd(t)
	f.l.Windows = true
	if strings.Contains(f.l.helpText(), "<code>/add</code>") {
		t.Fatal("/help must not list /add on Windows")
	}
	f.say(owner, chat, "/add", false)
	if len(rebootFiles(t, ad)) != 0 {
		t.Fatal("no request on Windows")
	}
	f.l.Windows = false
	if !strings.Contains(f.l.helpText(), "/add") {
		t.Fatal("/help must list /add")
	}
}

// TestAddQuestionTaps: a tap on an add question writes the approval to
// the inbox of /add only, and only from an approver with update = true.
// An add question that expired before the send has no buttons.
func TestAddQuestionTaps(t *testing.T) {
	f, ad := newAdd(t)
	c := strings.Repeat("d", 22)
	if _, err := ad.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: 1, Code: c, Expires: f.now.Add(time.Hour), Text: "pullgate on <b>example-host</b>, add of an instance\n⚠ add <b>example-app</b>"}); err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	m := f.tg.Messages()[len(f.tg.Messages())-1]
	if len(m.Buttons) != 2 || m.Buttons[0].Text != "Apply" || m.Buttons[1].Text != "Skip" {
		t.Fatalf("the question has Apply and Skip: %+v", m)
	}
	f.tap(helper, chat, m.ID, "a:"+c)
	f.tap(999, chat, m.ID, "a:"+c)
	if es, _ := ad.TakeApprovals(os.Geteuid(), 0); len(es) != 0 {
		t.Fatalf("no approval from those: %+v", es)
	}
	f.tap(owner, chat, m.ID, "a:"+c)
	es, err := ad.TakeApprovals(os.Geteuid(), 0)
	if err != nil || len(es) != 1 || es[0].Approval.QuestionID != c || es[0].Approval.Approver != strconv.Itoa(owner) {
		t.Fatalf("the tap must write the approval to the inbox of /add: %+v %v", es, err)
	}
	if es := f.approvals(); len(es) != 0 {
		t.Fatal("never to an instance")
	}
	if _, err := ad.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: 2, Code: strings.Repeat("e", 22), Expires: f.now.Add(-time.Second), Text: "add?"}); err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	m = f.tg.Messages()[len(f.tg.Messages())-1]
	if len(m.Buttons) != 0 || !strings.Contains(m.Text, "Nothing was added") {
		t.Fatalf("an expired add question has no buttons: %+v", m)
	}
}

// addOptIn turns the opt-in [add] telegram on in the listener's config.
func addOptIn(f *lfix) {
	f.l.Cfg.Add = config.Add{Telegram: true, TelegramAllow: []config.AddAllow{{Repo: "example-org/example-recipe", SignerWorkflow: config.DefaultSignerWorkflow}}}
}

const addBody = "name = \"example-app\"\nrecipe = \"https://github.com/example-org/example-recipe/releases/download/v1.2.3/example-recipe_1.2.3_recipe.tar.gz\"\nsha256 = \"" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" + "\"\nrepo = \"git@github.com:example-org/example-app-config.git\"\n"

// TestAddFieldsOff: with the opt-in off, /add with fields is refused with
// the fixed line that says how to turn it on, and writes nothing.
func TestAddFieldsOff(t *testing.T) {
	f, ad := newAdd(t)
	f.say(owner, chat, "/add\n"+addBody, false)
	ms := f.tg.Messages()
	if len(ms) != 1 || ms[0].Text != addNoFields || !strings.Contains(addNoFields, "[add] telegram = true") {
		t.Fatalf("want the fixed line: %+v", ms)
	}
	if got := rebootFiles(t, ad); len(got) != 0 {
		t.Fatalf("must write nothing: %v", got)
	}
}

// TestAddFields: with the opt-in on, only /add and key = value lines
// from an approver with update = true, in the chat, not edited, at most
// the size of a request file, is passed to root, as it came.
func TestAddFields(t *testing.T) {
	f, ad := newAdd(t)
	addOptIn(f)
	for _, tt := range []struct {
		name       string
		from, chat int64
		text       string
		edited     bool
		reply      string
	}{
		{"a stranger", 999, chat, "/add\n" + addBody, false, ""},
		{"an approver without update = true", helper, chat, "/add\n" + addBody, false, "update = true"},
		{"another chat", owner, chat + 1, "/add\n" + addBody, false, ""},
		{"edited", owner, chat, "/add\n" + addBody, true, ""},
		{"fields on the same line", owner, chat, "/add " + addBody, false, "on the lines after"},
		{"no fields", owner, chat, "/add\n \n", false, "on the lines after"},
		{"too large", owner, chat, "/add\n" + addBody + "#" + strings.Repeat("x", spool.MaxAddRequestBody), false, "larger than 4096"},
		{"another bot", owner, chat, "/add@otherbot\n" + addBody, false, "Not a command"},
	} {
		n := len(f.tg.Messages())
		f.say(tt.from, tt.chat, tt.text, tt.edited)
		if got := rebootFiles(t, ad); len(got) != 0 {
			t.Fatalf("%s: must write nothing: %v", tt.name, got)
		}
		ms := f.tg.Messages()[n:]
		if tt.reply == "" && len(ms) != 0 || tt.reply != "" && (len(ms) != 1 || !strings.Contains(ms[0].Text, tt.reply)) {
			t.Fatalf("%s: replies: %+v", tt.name, ms)
		}
	}
	n := len(f.tg.Messages())
	f.say(owner, chat, "/add\n"+addBody, false)
	got := rebootFiles(t, ad)
	want, _ := json.Marshal(spool.AddRequest{Approver: strconv.Itoa(owner), Request: addBody})
	if len(got) != 1 || got[spool.AddRequestFile] != string(want)+"\n" {
		t.Fatalf("the request must hold the approver and the fields as they came: %v", got)
	}
	if ms := f.tg.Messages()[n:]; len(ms) != 1 || !strings.Contains(ms[0].Text, "Sent to root") {
		t.Fatalf("the reply: %+v", ms)
	}
	// A second one before root read the first: refused, the first stays.
	f.now = f.now.Add(2 * CheckGap)
	f.say(owner, chat, "/add\n"+strings.Replace(addBody, "example-app", "example-two", 1), false)
	if got2 := rebootFiles(t, ad); len(got2) != 1 || got2[spool.AddRequestFile] != got[spool.AddRequestFile] {
		t.Fatalf("the first request must stay: %v", got2)
	}
	if ms := f.tg.Messages(); !strings.Contains(ms[len(ms)-1].Text, "waits for root already") {
		t.Fatalf("the reply: %+v", ms[len(ms)-1])
	}
	// Root takes it; plain /add still only says "look now".
	r, err := ad.TakeAddRequest(os.Geteuid())
	if err != nil || r == nil || r.Request != addBody || r.Approver != strconv.Itoa(owner) {
		t.Fatalf("root must read it back: %+v %v", r, err)
	}
	f.now = f.now.Add(2 * CheckGap)
	f.say(owner, chat, "/add", false)
	if got := rebootFiles(t, ad); len(got) != 1 || got[spool.CheckFile] == "" {
		t.Fatalf("plain /add keeps its meaning: %v", got)
	}
}
