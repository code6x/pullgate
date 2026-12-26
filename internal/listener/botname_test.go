package listener

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/telegram"
	"github.com/code6x/pullgate/internal/telegram/faketg"
)

// newNamed is newL with the spool of every command and an owner who may
// send all of them. The listener knows its own name.
func newNamed(t *testing.T) *lfix {
	t.Helper()
	f := newL(t)
	for _, n := range []string{spool.SelfName, spool.RebootName, spool.AddName, spool.HostName} {
		d := spool.Dirs{Base: f.d.Base, Name: n}
		if err := d.Ensure(uint32(os.Geteuid()), spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
			t.Fatal(err)
		}
	}
	f.l.Cfg.HostCheck = &config.HostCheck{}
	f.l.Cfg.Approvers[0].Reboot = true
	f.l.askName(context.Background())
	if f.l.botName != faketg.BotName {
		t.Fatalf("the own name is %q", f.l.botName)
	}
	return f
}

// requests are all request files in all spools, by "NAME/FILE".
func (f *lfix) requests() map[string]string {
	f.t.Helper()
	out := map[string]string{}
	for _, n := range []string{inst, spool.SelfName, spool.RebootName, spool.AddName, spool.HostName} {
		for file, b := range rebootFiles(f.t, spool.Dirs{Base: f.d.Base, Name: n}) {
			out[n+"/"+file] = b
		}
	}
	return out
}

// replies are the texts that the bot sent.
func (f *lfix) replies() string {
	var out []string
	for _, m := range f.tg.Messages() {
		out = append(out, m.Text)
	}
	return strings.Join(out, "\n---\n")
}

// commandNames are all names of the table, also the old ones.
func commandNames() []string {
	var out []string
	for _, c := range commands {
		out = append(append(out, c.Name), c.Aliases...)
	}
	return out
}

// TestOwnNameIsTakenOff: every command of the table with the bot's own
// name does the same as the command without it, with and without an
// instance (code6x/pullgate#261).
func TestOwnNameIsTakenOff(t *testing.T) {
	for _, n := range commandNames() {
		worked := false
		for _, rest := range []string{"", " " + inst} {
			want := newNamed(t)
			want.say(owner, chat, "/"+n+rest, false)
			files, text := want.requests(), want.replies()
			if len(files) == 1 || strings.Contains(text, "<b>pullgate</b> commands:") {
				worked = true
			}
			for _, at := range []string{"@" + faketg.BotName, "@Example_BOT"} {
				f := newNamed(t)
				f.say(owner, chat, "/"+n+at+rest, false)
				if got := f.requests(); !maps.Equal(got, files) {
					t.Errorf("/%s%s%s wrote %v, want %v", n, at, rest, got, files)
				}
				if got := f.replies(); got != text || got == "" {
					t.Errorf("/%s%s%s: the replies are %q, want %q", n, at, rest, got, text)
				}
			}
		}
		if !worked {
			t.Errorf("/%s did nothing, with and without an instance: this test proves nothing for it", n)
		}
	}
}

// TestOwnNameKeepsTheFields: /add@NAME with fields passes them on as they
// came; only the name in the first word goes.
func TestOwnNameKeepsTheFields(t *testing.T) {
	var got [2]map[string]string
	for i, first := range []string{"/add", "/add@" + faketg.BotName} {
		f := newNamed(t)
		addOptIn(f)
		f.say(owner, chat, first+"\n"+addBody+"# @"+faketg.BotName+"\n", false)
		got[i] = f.requests()
	}
	if len(got[0]) != 1 || !maps.Equal(got[0], got[1]) {
		t.Fatalf("with the name: %v, without it: %v", got[1], got[0])
	}
}

// TestOwnNameOpensNothing: a command with the bot's own name passes the
// same checks as one without it.
func TestOwnNameOpensNothing(t *testing.T) {
	at := "@" + faketg.BotName
	for _, n := range commandNames() {
		for _, rest := range []string{"", " " + inst} {
			for _, c := range []struct {
				name       string
				from, chat int64
				edited     bool
			}{
				{"a stranger", 999, chat, false},
				{"another chat", owner, chat + 1, false},
				{"edited", owner, chat, true},
			} {
				f := newNamed(t)
				f.say(c.from, c.chat, "/"+n+at+rest, c.edited)
				if got := f.requests(); len(got) != 0 || len(f.tg.Messages()) != 0 {
					t.Errorf("%s: /%s%s%s wrote %v and was answered %q", c.name, n, at, rest, got, f.replies())
				}
			}
		}
	}
	for text, reply := range map[string]string{
		"/check" + at + "  " + inst:       "Use <code>/check</code>",
		"/check" + at + " " + inst + " x": "Use <code>/check</code>",
		"/check" + at + "\n" + inst:       "Use <code>/check</code>",
		"/check" + at + " nope":           "Use <code>/check</code>",
		"/check " + inst + at:             "Use <code>/check</code>",
		"/checkx" + at:                    "Use <code>/check</code>",
		"/check@":                         "Use <code>/check</code>",
		"/pause" + at:                     "Use <code>/pause NAME</code>",
		"/pause" + at + " nope":           "Use <code>/pause NAME</code>",
		"/reboot" + at + " now":           "Not a command",
		"/reboot" + at + "\n":             "Not a command",
		"/update" + at + " now":           "Not a command",
		"/nope" + at:                      "Not a command",
		"/" + at:                          "Not a command",
		"please /check" + at:              "Not a command",
		at + " /check":                    "Not a command",
		"/add" + at + " example-app":      "An add takes no fields",
	} {
		f := newNamed(t)
		f.say(owner, chat, text, false)
		if got := f.requests(); len(got) != 0 || len(f.tg.Messages()) != 1 || !strings.Contains(f.replies(), reply) {
			t.Errorf("%q wrote %v and was answered %q, want %q", text, got, f.replies(), reply)
		}
	}
	// The flags of an approver still count.
	for _, c := range []struct{ text, reply string }{
		{"/update" + at, "update = true"}, {"/add" + at, "update = true"}, {"/reboot" + at, "reboot = true"},
	} {
		f := newNamed(t)
		f.say(helper, chat, c.text, false)
		if got := f.requests(); len(got) != 0 || !strings.Contains(f.replies(), c.reply) {
			t.Errorf("%s of an approver without the flag wrote %v and was answered %q", c.text, got, f.replies())
		}
	}
}

// TestCommandForAnotherBot: it gets no answer and writes no request, also
// from the owner, and it does not use up the hint.
func TestCommandForAnotherBot(t *testing.T) {
	own := faketg.BotName
	f := newNamed(t)
	for _, n := range append(commandNames(), "nope", "checkx", "") {
		for _, rest := range []string{"", " " + inst, "\n" + addBody} {
			f.say(owner, chat, "/"+n+"@otherbot"+rest, false)
		}
	}
	// Names that are close to the own one are other names too.
	for _, other := range []string{own + "2", own[:len(own)-1], "x" + own, own + "@" + own, own + "@otherbot", "otherbot@" + own, "@" + own} {
		f.say(owner, chat, "/check@"+other, false)
		f.say(owner, chat, "/pause@"+other+" "+inst, false)
	}
	f.say(helper, chat, "/check@otherbot", false)
	f.say(999, chat, "/check@otherbot", false)
	if got := f.requests(); len(got) != 0 || len(f.tg.Messages()) != 0 {
		t.Errorf("wrote %v and was answered %q", got, f.replies())
	}
	f.say(owner, chat, "hello", false)
	if len(f.tg.Messages()) != 1 {
		t.Errorf("the hint must still come: %q", f.replies())
	}
}

// TestNameNotKnown: while the own name is not known, a command with a name
// writes no request, and only an approver gets the usage text or the hint.
func TestNameNotKnown(t *testing.T) {
	for _, name := range []string{faketg.BotName, "otherbot", ""} {
		for _, n := range commandNames() {
			for _, rest := range []string{"", " " + inst} {
				f := newNamed(t)
				f.l.botName = ""
				text := "/" + n + "@" + name + rest
				f.say(999, chat, text, false)
				if len(f.tg.Messages()) != 0 {
					t.Errorf("%q of a stranger was answered %q", text, f.replies())
				}
				f.say(owner, chat, text, false)
				reply := "Not a command"
				if n == "check" {
					reply = "Use <code>/check</code>"
				}
				if got := f.requests(); len(got) != 0 || len(f.tg.Messages()) != 1 || !strings.Contains(f.replies(), reply) {
					t.Errorf("%q wrote %v and was answered %q, want %q", text, got, f.replies(), reply)
				}
			}
		}
	}
}

// TestSignedTextKeepsItsText: a signed text is no command, and a command
// never becomes one.
func TestSignedTextKeepsItsText(t *testing.T) {
	f := newNamed(t)
	at := "@" + faketg.BotName
	for text, want := range map[string]string{
		SignedPrefix + "abc" + at:             SignedPrefix + "abc" + at,
		SignedPrefix + "abc@otherbot":         SignedPrefix + "abc@otherbot",
		"/" + at + SignedPrefix:               "",
		"/" + at + " " + SignedPrefix + "abc": "/ " + SignedPrefix + "abc",
	} {
		if got, _ := f.l.withoutName(text); got != want {
			t.Errorf("%q became %q, want %q", text, got, want)
		}
	}
}

// TestAskName: getMe is tried again after NameGap, only the first failure
// is logged, and the name is asked no more once it is known.
func TestAskName(t *testing.T) {
	f := newL(t)
	var logs syncBuf
	f.l.Log = slog.New(slog.NewTextHandler(&logs, nil))
	f.tg.SetRefuseMe("Internal Server Error: refused by the fake")
	ask := func(want int) {
		t.Helper()
		f.l.askName(context.Background())
		if got := f.tg.Me(); got != want {
			t.Fatalf("%d getMe calls, want %d", got, want)
		}
	}
	ask(1)
	ask(1)
	f.now = f.now.Add(NameGap - time.Second)
	ask(1)
	f.now = f.now.Add(time.Second)
	ask(2)
	f.now = f.now.Add(-time.Hour) // the clock was set back
	ask(3)
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 || !strings.Contains(logs.String(), "refused by the fake") || !strings.Contains(logs.String(), "Fix: ") || strings.Contains(logs.String(), token) {
		t.Fatalf("want the first failure alone, with a fix and without the token:\n%s", logs.String())
	}
	f.say(owner, chat, "/check@"+faketg.BotName, false)
	if f.d.HasCheck() {
		t.Fatal("no request while the name is not known")
	}
	f.tg.SetRefuseMe("")
	f.now = f.now.Add(NameGap)
	ask(4)
	f.say(owner, chat, "/check@"+faketg.BotName, false)
	if !f.d.HasCheck() {
		t.Fatal("the command must work once the name is known")
	}
	f.now = f.now.Add(NameGap)
	ask(4)
}

// TestAskNameWithoutUsername: an answer of getMe without a username is a
// failure, so the name stays unknown and "/check@" writes no request.
func TestAskNameWithoutUsername(t *testing.T) {
	f := newL(t)
	var logs syncBuf
	f.l.Log = slog.New(slog.NewTextHandler(&logs, nil))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"is_bot":true}}`))
	}))
	defer srv.Close()
	good := f.l.TG
	f.l.TG = telegram.New(srv.URL, token)
	f.l.askName(context.Background())
	f.l.TG = good
	if !strings.Contains(logs.String(), "the answer has no username") {
		t.Fatalf("the failure is not logged:\n%s", logs.String())
	}
	f.say(owner, chat, "/check@", false)
	if f.d.HasCheck() || !strings.Contains(f.replies(), "Use <code>/check</code>") {
		t.Fatalf("want the usage text and no request: %q", f.replies())
	}
}

// TestRunAsksTheName: the listener asks for its name at start and takes a
// command from the menu of a group. A getMe that fails does not stop it:
// the command without the name works.
func TestRunAsksTheName(t *testing.T) {
	for _, tt := range []struct{ refuse, text string }{
		{"", "/check@" + faketg.BotName + " " + inst},
		{"Internal Server Error: refused by the fake", "/check " + inst},
	} {
		f := newL(t)
		f.l.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
		f.l.LongPoll = 1
		f.l.Poll = 50 * time.Millisecond
		f.tg.SetRefuseMe(tt.refuse)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- f.l.Run(ctx) }()
		f.tg.Say(owner, chat, tt.text, false)
		for end := time.Now().Add(10 * time.Second); len(f.tg.Messages()) == 0 && time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("%q: Run: %v", tt.text, err)
		}
		if !f.d.HasCheck() || !strings.Contains(f.replies(), "Checking <b>"+inst+"</b>") {
			t.Fatalf("%q: no request, or no answer: %q", tt.text, f.replies())
		}
		if f.tg.Me() != 1 {
			t.Fatalf("%q: %d getMe calls, want 1", tt.text, f.tg.Me())
		}
	}
}

// TestAskNameHangs: a getMe that never answers ends after nameTimeout, so
// the taps wait no longer than that.
func TestAskNameHangs(t *testing.T) {
	old := nameTimeout
	nameTimeout = 200 * time.Millisecond
	t.Cleanup(func() { nameTimeout = old })
	end := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // the server sees that the client is gone only after the body
		select {
		case <-r.Context().Done():
		case <-end:
		}
	}))
	defer srv.Close()
	defer close(end)
	f := newL(t)
	f.l.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	f.l.TG = telegram.New(srv.URL, token)
	done := make(chan struct{})
	go func() { f.l.askName(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("askName waits for a getMe that never answers")
	}
	if f.l.botName != "" {
		t.Fatalf("the name is %q", f.l.botName)
	}
}
