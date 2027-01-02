package listener

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/telegram"
	"github.com/code6x/pullgate/internal/telegram/faketg"
)

// The fuzz test of this package (CONTRIBUTING.md, "Fuzz tests").

// wrote is one thing that root reads from the listener after an update.
type wrote struct{ Folder, What, Approver string }

// fuzzFolders are the spool folders that the listener writes to.
var fuzzFolders = []string{inst, spool.SelfName, spool.AddName, spool.RebootName, spool.HostName}

// rootReads is all that the listener wrote, read as root reads it. fields are
// the fields of an /add. root must take each file: the listener writes no bad
// one.
func (f *lfix) rootReads() (got []wrote, fields string) {
	f.t.Helper()
	uid := os.Geteuid()
	for _, n := range fuzzFolders {
		d := spool.Dirs{Base: f.d.Base, Name: n}
		es, err := d.TakeApprovals(uid, 0)
		if err != nil {
			f.t.Fatal(err)
		}
		for _, e := range es {
			if e.Err != nil {
				f.f("root refuses a decision of the listener: %v", e.Err)
			}
			got = append(got, wrote{n, e.Approval.Action + " " + e.Approval.QuestionID, e.Approval.Approver})
		}
		add, err := d.TakeAddRequest(uid)
		if err != nil {
			f.f("root refuses an add request of the listener: %v", err)
		}
		if add != nil {
			got, fields = append(got, wrote{n, "fields", add.Approver}), add.Request
		}
		_, bad, err := d.TakeRequests(uid, func(command, approver string) string {
			got = append(got, wrote{n, command, approver})
			return ""
		})
		if err != nil || len(bad) > 0 {
			f.f("root refuses a request of the listener: %v %v", bad, err)
		}
	}
	return got, fields
}

// FuzzUpdate: an update from Telegram makes a decision or a request only for
// an approver who may do it, in the configured chat, on a message that did
// not change, and only the one that the button or the command names. What the
// bot answers is good HTML in the same chat. The text of a message is not in
// the log and not in an answer.
func FuzzUpdate(f *testing.F) {
	const (
		marker     = "example-secret"
		signedCode = "zyxwvutsrqponmlkjihgfe"
	)
	people := []int64{owner, helper, 999, 0, -owner, chat}
	chats := []int64{chat, owner, -chat, 0}
	// The commands, with what root reads after each, from the owner.
	commands := map[string]wrote{
		"/check": {inst, "check", ""}, "/status": {inst, "status", ""}, "/pause": {inst, "pause", ""}, "/resume": {inst, "resume", ""},
		"/ask_again": {inst, "ask_again", ""}, "/ask-again": {inst, "ask_again", ""}, "/doctor": {inst, "doctor", ""},
		"/update": {spool.SelfName, "update", ""}, "/reboot": {spool.RebootName, "reboot", ""}, "/add": {spool.AddName, "add", ""}, "/host": {spool.HostName, "host", ""},
	}
	for c := range commands {
		f.Add(false, uint8(0), uint8(0), uint8(0), uint8(0), int32(5), c)
		f.Add(false, uint8(1), uint8(0), uint8(0), uint8(0), int32(5), c+"@"+faketg.BotName+" "+inst)
	}
	good, _ := signedTextFor(f, signedCode, "apply")
	goodSkip, _ := signedTextFor(f, signedCode, "skip")
	for _, s := range []string{"/help", "", "/check other", "/check@another_bot", "/resume", "/pause config-repo " + marker, marker, "/add\nname = \"x\"\n# " + marker, "/add x", good, good + "x", SignedPrefix + marker, "/update now", "/CHECK"} {
		f.Add(false, uint8(0), uint8(0), uint8(0), uint8(0), int32(61), s)
	}
	// Another instance, another bot, and the fields of an /add.
	for _, s := range []string{"/status other", "/pause other", "/resume other", "/ask_again other", "/doctor other", "/pause@another_bot", "/update@another_bot", "/check " + inst, "/check@" + faketg.BotName, "/pause a reason", "/check " + inst + " other", goodSkip, "/add@" + faketg.BotName + "\nname = \"x\"\n\nrecipe = \"y\"\n", "/add@another_bot\nname = \"x\"", "/add\n \n"} {
		f.Add(false, uint8(0), uint8(0), uint8(0), uint8(0), int32(0), s)
	}
	f.Add(false, uint8(0), uint8(0), uint8(0), uint8(0), int32(-61), "/resume")
	f.Add(false, uint8(0), uint8(0), uint8(0), uint8(1), int32(0), "/check") // edited
	f.Add(false, uint8(0), uint8(0), uint8(0), uint8(1), int32(0), good)
	f.Add(false, uint8(1), uint8(0), uint8(0), uint8(0), int32(0), good)
	for who := range people {
		for where := range chats[:2] {
			f.Add(false, uint8(who), uint8(where), uint8(0), uint8(who&where), int32(0), "/pause")
			f.Add(true, uint8(who), uint8(where), uint8(0), uint8(0), int32(0), "a:"+code)
		}
	}
	for which, data := range []string{"s:" + code, "a:" + signedCode, ReapplyData, UpdateData, RebootData, "a:" + code} {
		for changed := range 3 {
			f.Add(true, uint8(0), uint8(0), uint8(which), uint8(changed), int32(0), data)
		}
		f.Add(true, uint8(1), uint8(0), uint8(which), uint8(0), int32(0), data)
		f.Add(true, uint8(0), uint8(0), uint8(which+1), uint8(0), int32(0), data)
	}
	f.Fuzz(func(t *testing.T, tap bool, who, where, which, changed uint8, late int32, text string) {
		text = strings.ToValidUTF8(text, "") // Telegram sends JSON
		from, in := people[int(who)%len(people)], chats[int(where)%len(chats)]
		edited, otherText := changed&1 != 0, changed&2 != 0
		f := newL(t)
		for _, n := range fuzzFolders[1:] {
			if err := (spool.Dirs{Base: f.d.Base, Name: n}).Ensure(uint32(os.Geteuid()), spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
				t.Fatal(err)
			}
		}
		f.l.Cfg.Approvers[0].Reboot = true // only the owner may reboot, and only the owner may update
		f.l.Cfg.Add = config.Add{Telegram: true}
		f.l.Cfg.HostCheck = &config.HostCheck{}
		f.l.botName = faketg.BotName
		var log bytes.Buffer
		f.l.Log = slog.New(slog.NewTextHandler(&log, nil))
		// The messages in the chat, and the buttons of each.
		asked, signed := f.ask(1, code), f.askSigned(2, signedCode)
		shown := f.tg.Messages()[0].Text
		cards := []struct {
			id      int64
			text    string
			buttons map[string]wrote
			owner   bool // only for the owner
		}{
			{asked, shown, map[string]wrote{"a:" + code: {inst, "apply " + code, ""}, "s:" + code: {inst, "skip " + code, ""}}, false},
			{signed, shown, nil, true},
			{901, "a drift", map[string]wrote{ReapplyData: {inst, "reapply", ""}}, false},
			{902, "a release", map[string]wrote{UpdateData: {spool.SelfName, "update", ""}}, true},
			{903, "a reboot", map[string]wrote{RebootData: {spool.RebootName, "reboot", ""}}, true},
			{904, "another message", nil, true},
		}
		for i, folder := range []string{inst, spool.SelfName, spool.RebootName} {
			c := cards[i+2]
			f.l.st.Drift = append(f.l.st.Drift, DriftNotice{Instance: folder, MsgID: c.id, Text: c.text, TextHash: hash(c.text), Expires: f.now.Add(time.Hour), Approvers: []string{strconv.Itoa(owner), strconv.Itoa(helper)}})
		}
		before := len(f.tg.Messages())
		card := cards[int(which)%len(cards)]
		m := &telegram.Message{MessageID: 55, From: &telegram.User{ID: from}, Chat: telegram.Chat{ID: in}, Text: text, Date: f.now.Unix() - int64(late)}
		if from == 0 {
			m.From = nil
		}
		if edited {
			m.EditDate = f.now.Unix()
		}
		u := telegram.Update{UpdateID: 7, Message: m}
		if tap {
			m.MessageID, m.Text, m.From = card.id, card.text, nil
			if otherText {
				m.Text += " "
			}
			u = telegram.Update{UpdateID: 7, CallbackQuery: &telegram.CallbackQuery{ID: "1", From: telegram.User{ID: from}, Message: m, Data: text}}
		}
		f.l.Update(context.Background(), u)
		got, fields := f.rootReads()

		allowed := (from == owner || from == helper) && in == chat && !edited
		for _, w := range got {
			if !allowed || w.Approver != strconv.FormatInt(from, 10) {
				t.Errorf("%d in the chat %d, edited: %v, gave %+v", from, in, edited, w)
			}
			if w.Folder != inst && w.Folder != spool.HostName && from != owner {
				t.Errorf("an approver without update and reboot gave %+v", w)
			}
		}
		// want is the one thing that the button or the whole command asks for.
		var want []wrote
		need := func(w wrote, ok bool) {
			if ok && allowed {
				w.Approver = strconv.FormatInt(from, 10)
				want = []wrote{w}
			}
		}
		switch {
		case tap:
			b, ok := card.buttons[text]
			need(b, ok && !otherText && (from == owner || !card.owner))
			if !slices.Equal(got, want) {
				t.Errorf("a tap of %d with %q on the message %d gave %+v, want %+v", from, text, card.id, got, want)
			}
		case strings.HasPrefix(text, SignedPrefix):
			// The decision is the one in the text.
			var s struct {
				QuestionID string `json:"question_id"`
				Action     string `json:"action"`
			}
			b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(strings.TrimPrefix(text, SignedPrefix)), "="))
			if err == nil {
				err = json.Unmarshal(b, &s)
			}
			for _, w := range got {
				if err != nil || from != owner || s.QuestionID != signedCode || w.What != s.Action+" "+signedCode {
					t.Errorf("the signed text %q of %d, with %+v in it, gave %+v", text, from, s, w)
				}
			}
			if (text == good || text == goodSkip) && allowed && from == owner && len(got) != 1 {
				t.Errorf("a good signed text gave %+v", got)
			}
		default:
			// The name of this bot can follow the command. One of another bot
			// is never for this one.
			ours := func(word string) (string, bool) {
				command, bot, at := strings.Cut(word, "@")
				return command, !at || strings.EqualFold(bot, faketg.BotName)
			}
			fresh := late >= -60 && late <= 60
			word, mine := ours(firstWord(text))
			one, known := commands[word]
			known = known && mine && (word != "/resume" || fresh)
			named := one.Folder == inst // the name of an instance can follow
			line, body, more := strings.Cut(text, "\n")
			add, mineAdd := ours(line)
			switch {
			case add == "/add" && mineAdd && more:
				// All the lines after the first one, as they came.
				need(wrote{spool.AddName, "fields", ""}, strings.TrimSpace(body) != "" && len(body) <= 4096 && from == owner)
				if !slices.Equal(got, want) || (len(want) > 0 && fields != body) {
					t.Errorf("%q of %d gave %+v with the fields %q, want %+v with %q", text, from, got, fields, want, body)
				}
			case known && (text == firstWord(text) || named && text == firstWord(text)+" "+inst):
				need(one, from == owner || named || one.Folder == spool.HostName)
				if !slices.Equal(got, want) {
					t.Errorf("%q of %d, %d seconds old, gave %+v, want %+v", text, from, late, got, want)
				}
			default:
				// Other spaces and words: this command, for the instance that it
				// names, or nothing. Only a /pause can have a reason.
				args := strings.Fields(text)
				may := known && (len(args) == 1 || named && args[1] == inst && (len(args) == 2 || word == "/pause"))
				for _, w := range got {
					if !may || w.Folder != one.Folder || w.What != one.What || len(got) != 1 {
						t.Errorf("%q, %d seconds old, gave %+v", text, late, got)
					}
				}
			}
		}

		for _, s := range f.tg.Messages()[before:] {
			shown, _, err := faketg.ReadHTML(s.Text)
			if err != nil || message.Len(shown) > 4096 || s.Chat != chat {
				t.Errorf("the bot sent a wrong message to the chat %d: %v\n%q", s.Chat, err, s.Text)
			}
			if strings.Contains(s.Text, marker) {
				t.Errorf("the bot repeats the text of a message: %q", s.Text)
			}
		}
		if strings.Contains(log.String(), marker) {
			t.Errorf("the log has the text of a message: %s", log.String())
		}
	})
}
