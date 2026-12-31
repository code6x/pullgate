package channeltelegram

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/channel"
	"github.com/code6x/pullgate/internal/channel/channeltest"
	"github.com/code6x/pullgate/internal/listener"
	"github.com/code6x/pullgate/internal/telegram/faketg"
	"github.com/code6x/pullgate/internal/testgit"
)

// The test binary is the plugin: "plugin channel-telegram OP".
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == "plugin" && os.Args[2] == "channel-telegram" {
		Version = "test"
		log := slog.New(slog.NewTextHandler(os.Stderr, nil))                                  //nolint:forbidigo // the test binary is the plugin
		os.Exit(Serve(context.Background(), log, os.Args[3], os.Stdin, os.Stdout, os.Stderr)) //nolint:forbidigo // the test binary is the plugin
	}
	os.Exit(m.Run())
}

const (
	owner    = 111
	helper   = 333
	stranger = 444
	chat     = 222
	token    = "123:test-token-made-by-the-test"
)

// tgChat is the fake chat of the suite on a fake Telegram. A ref is
// "MSGID CODE" ("MSGID" for a notice with the button "Update…"); a choice
// replays the message as it was sent,
// so only the channel's own state can refuse a tap on a closed or
// decided question.
type tgChat struct{ tg *faketg.Server }

func (c tgChat) Question(text string, actions []string) (string, bool) {
	for _, m := range c.tg.Messages() {
		if m.Method != "sendMessage" || !strings.Contains(m.Text, text) || len(m.Buttons) != len(actions) {
			continue
		}
		if len(actions) == 2 && actions[0] == "apply" && actions[1] == "skip" &&
			strings.HasPrefix(m.Buttons[0].CallbackData, "a:") && m.Buttons[1].CallbackData == "s:"+m.Buttons[0].CallbackData[2:] {
			return strconv.FormatInt(m.ID, 10) + " " + m.Buttons[0].CallbackData[2:], true
		}
		if len(actions) == 1 && actions[0] == "update" && m.Buttons[0].CallbackData == listener.UpdateData {
			return strconv.FormatInt(m.ID, 10), true
		}
	}
	return "", false
}

// sent is the text of the message id as it was first sent.
func (c tgChat) sent(id int64) string {
	for _, m := range c.tg.Messages() {
		if m.Method == "sendMessage" && m.ID == id {
			return m.Text
		}
	}
	return ""
}

func (c tgChat) tap(ref, action, approverID string, chatID int64) {
	msg, code, _ := strings.Cut(ref, " ")
	id, _ := strconv.ParseInt(msg, 10, 64)
	from, _ := strconv.ParseInt(approverID, 10, 64)
	data := action[:1] + ":" + code
	if action == "update" {
		data = listener.UpdateData
	}
	c.tg.Replay(from, chatID, id, c.sent(id), data)
}

func (c tgChat) Choose(ref, action, approverID string) { c.tap(ref, action, approverID, chat) }

func (c tgChat) Handled() int { return len(c.tg.CallbackAnswers()) }

func (c tgChat) Shows(text string) bool {
	for _, m := range c.tg.Messages() {
		if m.Method == "sendMessage" && len(m.Buttons) == 0 && strings.Contains(m.Text, text) {
			return true
		}
	}
	return false
}

func (c tgChat) Command(approverID, command, instance string) {
	from, _ := strconv.ParseInt(approverID, 10, 64)
	text := "/" + command
	if instance != "" {
		text += " " + instance
	}
	c.tg.Say(from, chat, text, false)
}

// TestConformance runs the suite of the channel contract on
// channel-telegram, with the checks of a tap of section 9 (T1) as the
// refused choices: they pass through the plugin unchanged.
func TestConformance(t *testing.T) {
	tg := faketg.New(t, token)
	dir := testgit.PrivateDir(t)
	secret := filepath.Join(dir, "bot-token")
	if err := os.WriteFile(secret, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := tgChat{tg: tg}
	channeltest.Run(t, channeltest.Harness{
		ID: channel.Telegram, Program: self, Args: []string{"plugin", "channel-telegram"},
		Settings:   map[string]any{"chat_id": chat, "api_url": tg.URL},
		SecretFile: secret, Chat: c,
		Approver: strconv.Itoa(owner), Helper: strconv.Itoa(helper), Stranger: strconv.Itoa(stranger),
		Refused: map[string]func(ref, approverID string){
			"another chat": func(ref, id string) { c.tap(ref, "apply", id, chat+1) },
			"the text was changed": func(ref, id string) {
				msg, code, _ := strings.Cut(ref, " ")
				n, _ := strconv.ParseInt(msg, 10, 64)
				from, _ := strconv.ParseInt(id, 10, 64)
				tg.Replay(from, chat, n, "Apply the other commit?", "a:"+code)
			},
			"an edited message": func(ref, id string) {
				msg, code, _ := strings.Cut(ref, " ")
				n, _ := strconv.ParseInt(msg, 10, 64)
				from, _ := strconv.ParseInt(id, 10, 64)
				tg.EditByThief(n, c.sent(n))
				tg.Tap(from, chat, n, "a:"+code)
			},
			"another message": func(ref, id string) {
				msg, code, _ := strings.Cut(ref, " ")
				n, _ := strconv.ParseInt(msg, 10, 64)
				from, _ := strconv.ParseInt(id, 10, 64)
				tg.Replay(from, chat, n+1000, c.sent(n), "a:"+code)
			},
			"another code": func(ref, id string) {
				msg, _, _ := strings.Cut(ref, " ")
				c.Choose(msg+" zzzzzzzzzzzzzzzzzzzzzz", "apply", id)
			},
		},
	})
}

func TestConfigRefusesBadSettings(t *testing.T) {
	good := channel.ServeIn{Channel: "telegram", Settings: []byte(`{"chat_id":222}`), SecretFile: "/run/credentials/x/bot-token",
		Approvers: []channel.Approver{{Name: "owner", ID: "111", Update: true}}, Instances: []string{"config-repo"}, SpoolDir: "/var/spool/pullgate", StateFile: "/var/lib/pullgate-listener/state.json"}
	c, err := Config(good)
	if err != nil || c.ChatID != 222 || c.APIURL != "https://api.telegram.org" || len(c.Approvers) != 1 || c.Approvers[0].Channel != "telegram" || !c.Approvers[0].Update {
		t.Fatalf("Config = %+v, %v", c, err)
	}
	// The listener sends the host check's notices only when root says
	// the host has a [host_check] table (DESIGN.md section 32).
	if c.HostCheck != nil {
		t.Fatal("a host check with no host_check in the serve data")
	}
	// private_chats = true instead of chat_id (code6x/pullgate#164).
	pc := good
	pc.Settings = []byte(`{"private_chats":true}`)
	if c, err := Config(pc); err != nil || !c.PrivateChats || c.ChatID != 0 {
		t.Fatalf("private chats: %+v, %v", c, err)
	}
	hc := good
	hc.HostCheck = true
	if c, err := Config(hc); err != nil || c.HostCheck == nil {
		t.Fatalf("host_check: %+v, %v", c, err)
	}
	// /add with fields is passed to root only when root says the opt-in
	// is on (DESIGN.md section 34).
	if c.Add.Telegram {
		t.Fatal("the opt-in with no add_fields in the serve data")
	}
	af := good
	af.AddFields = true
	if c, err := Config(af); err != nil || !c.Add.Telegram || len(c.Add.TelegramAllow) != 0 {
		t.Fatalf("add_fields: %+v, %v", c, err)
	}
	for name, settings := range map[string]string{
		"none":                      ``,
		"no chat_id":                `{}`,
		"chat_id 0":                 `{"chat_id":0}`,
		"chat_id text":              `{"chat_id":"222"}`,
		"unknown key":               `{"chat_id":222,"token":"x"}`,
		"http api_url":              `{"chat_id":222,"api_url":"http://api.example.com"}`,
		"api_url query":             `{"chat_id":222,"api_url":"https://api.telegram.org/?x=1"}`,
		"chat_id and private chats": `{"chat_id":222,"private_chats":true}`,
		"private chats false":       `{"private_chats":false}`,
		"private chats text":        `{"private_chats":"true"}`,
	} {
		in := good
		in.Settings = []byte(settings)
		if _, err := Config(in); err == nil {
			t.Errorf("%s: the settings were taken", name)
		}
	}
	in := good
	in.SecretFile = ""
	if _, err := Config(in); err == nil {
		t.Error("a channel with no secret file was taken")
	}
}

func TestServeRefusesRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	in, _ := channel.Request(channel.OpServe, channel.ServeIn{Channel: "telegram", Settings: []byte(`{"chat_id":222}`), SecretFile: "/nonexistent",
		Approvers: []channel.Approver{{Name: "owner", ID: "111"}}, Instances: []string{"config-repo"}, SpoolDir: "/nonexistent", StateFile: "/nonexistent"})
	var out, errOut strings.Builder
	if code := Serve(context.Background(), slog.New(slog.DiscardHandler), channel.OpServe, strings.NewReader(string(in)), &out, &errOut); code != 78 || !strings.Contains(errOut.String(), "must not run as root") {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
}
