package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/testgit"
)

const newForm = `instances = ["a"]

[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
secret_file = "/etc/pullgate/bot-token"
[channel.settings]
chat_id = 42
api_url = "https://api.telegram.org"

[[approver]]
name = "owner"
channel = "telegram"
id = "111"
update = true

[[approver]]
name = "helper"
channel = "telegram"
id = "333"
`

func loadL(t *testing.T, body string) (*Listener, error) {
	t.Helper()
	p := filepath.Join(testgit.PrivateDir(t), "listener.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadListenerForUpdate(p, uid())
}

// TestListenerNewForm: [[channel]] and [[approver]] fill what the
// listener reads.
func TestListenerNewForm(t *testing.T) {
	c, err := loadL(t, newForm)
	if err != nil {
		t.Fatal(err)
	}
	if c.Legacy || c.ChatID != 42 || c.APIURL != "https://api.telegram.org" || c.TokenFile != "/etc/pullgate/bot-token" || c.ApprovalLevel != LevelChat {
		t.Fatalf("%+v", c)
	}
	if a, ok := c.UpdateApprover("telegram", "111"); !ok || a.Name != "owner" {
		t.Fatal("the owner may update")
	}
	if _, ok := c.UpdateApprover("telegram", "333"); ok {
		t.Fatal("an approver without update = true may not update")
	}
	if _, ok := c.ApproverFor("other", "111"); ok {
		t.Fatal("an approver ID matches only on its own channel")
	}
	if c.NewForm() != "" {
		t.Fatal("the new form needs no migration")
	}
}

// TestListenerLegacy: the old keys keep working as one channel and one
// approver with update = true, and NewForm is a valid replacement.
func TestListenerLegacy(t *testing.T) {
	old := "token_file = \"/etc/pullgate/bot-token\"\nowner_id = 111\nchat_id = -42\napi_url = \"https://api.telegram.org\"\ninstances = [\"a\"]\n"
	c, err := loadL(t, old)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Legacy || len(c.Channels) != 1 || c.Channels[0].Plugin != ChannelTelegram || c.ChatID != -42 || c.TokenFile != "/etc/pullgate/bot-token" {
		t.Fatalf("%+v", c)
	}
	if a, ok := c.UpdateApprover(LegacyChannel, "111"); !ok || a.Name != LegacyApprover {
		t.Fatal("owner_id must be an approver with update = true")
	}
	nf := c.NewForm()
	c2, err := loadL(t, "instances = [\"a\"]\n"+nf)
	if err != nil {
		t.Fatalf("the printed new form must load: %v\n%s", err, nf)
	}
	if c2.Legacy || c2.ChatID != c.ChatID || c2.APIURL != c.APIURL || c2.TokenFile != c.TokenFile {
		t.Fatalf("the new form must mean the same: %+v", c2)
	}
	if a, ok := c2.UpdateApprover(LegacyChannel, "111"); !ok || a.Name != LegacyApprover {
		t.Fatal("the new form keeps the owner with update = true")
	}
}

// TestListenerChannelRefused: every config that cannot approve, or is
// not clear, is an error.
func TestListenerChannelRefused(t *testing.T) {
	approver := "\n[[approver]]\nname = \"owner\"\nchannel = \"telegram\"\nid = \"111\"\n"
	channel := "\n[[channel]]\nname = \"telegram\"\nplugin = \"code6x.pullgate/channel-telegram\"\nsettings = { chat_id = 42 }\n"
	cases := map[string]string{
		"both forms":              "owner_id = 111\n" + newForm,
		"no channel":              "instances = [\"a\"]\n" + approver,
		"no approver":             "instances = [\"a\"]\n" + channel,
		"second, first secret":    strings.Replace(newForm, "[[approver]]", strings.TrimPrefix(strings.Replace(channel, "name = \"telegram\"", "name = \"tg2\"\nsecret_file = \"/etc/pullgate/bot-token\"", 1), "\n")+"\n[[approver]]", 1),
		"two seconds, one secret": "instances = [\"a\"]\n" + channel + strings.Replace(channel, "name = \"telegram\"", "name = \"tg2\"\nsecret_file = \"/etc/pullgate/x\"", 1) + strings.Replace(channel, "name = \"telegram\"", "name = \"tg3\"\nsecret_file = \"/etc/pullgate/x\"", 1) + approver,
		"first, other user":       "instances = [\"a\"]\n" + strings.Replace(channel, "name = \"telegram\"", "name = \"telegram\"\nuser = \"pullgate-telegram\"", 1) + approver,
		"second, long name":       "instances = [\"a\"]\n" + channel + strings.Replace(channel, "\"telegram\"", "\"a-very-long-channel-name-x\"", 1) + approver,
		"second, same user":       "instances = [\"a\"]\n" + channel + strings.Replace(channel, "name = \"telegram\"", "name = \"tg2\"\nuser = \"pullgate\"", 1) + approver,
		"bad channel user":        "instances = [\"a\"]\n" + channel + strings.Replace(channel, "name = \"telegram\"", "name = \"tg2\"\nuser = \"Bad User\"", 1) + approver,
		"too many channels":       "instances = [\"a\"]\n" + channel + manyChannels(MaxChannels) + approver,
		"not a full plugin ID":    "instances = [\"a\"]\n" + strings.Replace(channel, "code6x.pullgate/channel-telegram", "channel-mail", 1) + approver,
		"no plugin":               "instances = [\"a\"]\n" + strings.Replace(channel, "code6x.pullgate/channel-telegram", "", 1) + approver,
		"bad channel name":        "instances = [\"a\"]\n" + strings.Replace(channel, "\"telegram\"", "\"Tele gram\"", 1) + approver,
		"no chat_id":              "instances = [\"a\"]\n" + strings.Replace(channel, "chat_id = 42", "api_url = \"https://api.telegram.org\"", 1) + approver,
		"chat_id 0":               "instances = [\"a\"]\n" + strings.Replace(channel, "chat_id = 42", "chat_id = 0", 1) + approver,
		"chat_id string":          "instances = [\"a\"]\n" + strings.Replace(channel, "chat_id = 42", "chat_id = \"42\"", 1) + approver,
		"http api_url":            "instances = [\"a\"]\n" + strings.Replace(channel, "chat_id = 42", "chat_id = 42, api_url = \"http://api.example.com\"", 1) + approver,
		"unknown setting":         "instances = [\"a\"]\n" + strings.Replace(channel, "chat_id = 42", "chat_id = 42, owner_id = 1", 1) + approver,
		"relative secret":         "instances = [\"a\"]\n" + strings.Replace(channel, "settings", "secret_file = \"bot-token\"\nsettings", 1) + approver,
		"unknown channel":         "instances = [\"a\"]\n" + channel + strings.Replace(approver, "channel = \"telegram\"", "channel = \"mail\"", 1),
		"id as number":            "instances = [\"a\"]\n" + channel + strings.Replace(approver, "id = \"111\"", "id = 111", 1),
		"id not digits":           "instances = [\"a\"]\n" + channel + strings.Replace(approver, "id = \"111\"", "id = \"@owner\"", 1),
		"id 0":                    "instances = [\"a\"]\n" + channel + strings.Replace(approver, "id = \"111\"", "id = \"0\"", 1),
		"same id twice":           "instances = [\"a\"]\n" + channel + approver + strings.Replace(approver, "\"owner\"", "\"other\"", 1),
		"same person twice":       "instances = [\"a\"]\n" + channel + approver + strings.Replace(approver, "\"111\"", "\"222\"", 1),
		"bad approver name":       "instances = [\"a\"]\n" + channel + strings.Replace(approver, "\"owner\"", "\"Owner\"", 1),
		"level signed":            "approval_level = \"signed\"\ninstances = [\"a\"]\n" + channel + approver,
		"unknown level":           "approval_level = \"tap\"\ninstances = [\"a\"]\n" + channel + approver,
		"unknown approver key":    "instances = [\"a\"]\n" + channel + approver + "level = \"chat\"\n",
		"old form, no owner":      "chat_id = 1\ninstances = [\"a\"]\n",
		"old form, no chat":       "owner_id = 1\ninstances = [\"a\"]\n",
		"chat_id and private":     "instances = [\"a\"]\n" + strings.Replace(channel, "chat_id = 42", "chat_id = 42, private_chats = true", 1) + approver,
		"private false, no chat":  "instances = [\"a\"]\n" + strings.Replace(channel, "chat_id = 42", "private_chats = false", 1) + approver,
		"private not a bool":      "instances = [\"a\"]\n" + strings.Replace(channel, "chat_id = 42", "private_chats = \"yes\"", 1) + approver,
	}
	for n, body := range cases {
		t.Run(n, func(t *testing.T) {
			if _, err := loadL(t, body); err == nil || !strings.Contains(err.Error(), "listener.toml") {
				t.Fatalf("must be refused with the file name, got %v", err)
			}
		})
	}
}

// TestListenerOtherPlugin: a [[channel]] may name any plugin of the type
// channel. Its settings are not read here (the plugin checks them), and
// the rules that are only for Telegram do not hold for it.
func TestListenerOtherPlugin(t *testing.T) {
	room := "instances = [\"a\"]\n\n[[channel]]\nname = \"room\"\nplugin = \"example.chat/channel-room\"\nsecret_file = \"/etc/pullgate/room-key\"\n[channel.settings]\nserver = \"https://chat.example.com\"\nchat_id = \"any\"\n"
	who := func(ch, id string) string {
		return "\n[[approver]]\nname = \"owner\"\nchannel = \"" + ch + "\"\nid = \"" + id + "\"\nupdate = true\n"
	}
	c, err := loadL(t, room+who("room", "@owner:chat.example.com"))
	if err != nil {
		t.Fatal(err)
	}
	if c.ChatID != 0 || c.PrivateChats || c.TokenFile != "/etc/pullgate/room-key" || c.Channels[0].Settings["chat_id"] != "any" || c.Approvers[0].ID != "@owner:chat.example.com" {
		t.Fatalf("the first channel: %+v", c)
	}
	// Beside Telegram, with its own rules for each.
	tg := "\n[[channel]]\nname = \"telegram\"\nplugin = \"code6x.pullgate/channel-telegram\"\nsettings = { chat_id = 42 }\n"
	if c, err = loadL(t, room+who("room", "owner@example.com")+tg+strings.Replace(who("telegram", "111"), "\"owner\"", "\"helper\"", 1)); err != nil || len(c.Channels) != 2 || c.ChatID != 0 {
		t.Fatalf("beside Telegram: %+v, %v", c, err)
	}
	for n, body := range map[string]string{
		"no ID":                       room + who("room", ""),
		"a space in the ID":           room + who("room", "the owner"),
		"a newline in the ID":         room + who("room", `a\nb`),
		"HTML in the ID":              room + who("room", "<b>"),
		"a long ID":                   room + who("room", strings.Repeat("a", 129)),
		"a room ID on Telegram":       room + who("room", "owner") + tg + strings.Replace(who("telegram", "@owner"), "\"owner\"", "\"helper\"", 1),
		"large settings":              strings.Replace(room, "\"any\"", "\""+strings.Repeat("a", MaxChannelSettings)+"\"", 1) + who("room", "owner"),
		"an approver of no channel":   room + who("telegram", "111"),
		"the secret of the first one": room + who("room", "owner") + "\n[[channel]]\nname = \"two\"\nplugin = \"example.chat/channel-room\"\nsecret_file = \"/etc/pullgate/room-key\"\n",
	} {
		if _, err := loadL(t, body); err == nil || !strings.Contains(err.Error(), "listener.toml") {
			t.Errorf("%s: must be refused with the file name, got %v", n, err)
		}
	}
}

// TestListenerPrivateChats: private_chats = true instead of chat_id
// asks each approver in their own private chat (code6x/pullgate#164).
func TestListenerPrivateChats(t *testing.T) {
	body := "instances = [\"a\"]\n\n[[channel]]\nname = \"telegram\"\nplugin = \"code6x.pullgate/channel-telegram\"\nsettings = { private_chats = true }\n\n[[approver]]\nname = \"owner\"\nchannel = \"telegram\"\nid = \"111\"\n"
	c, err := loadL(t, body)
	if err != nil {
		t.Fatal(err)
	}
	if !c.PrivateChats || c.ChatID != 0 {
		t.Fatalf("private chats: %+v", c)
	}
}

// manyChannels is n more channels after the first, each with its own
// user.
func manyChannels(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "\n[[channel]]\nname = \"tg%d\"\nuser = \"pullgate-tg%d\"\nplugin = \"code6x.pullgate/channel-telegram\"\nsettings = { chat_id = %d }\n", i, i, 50+i)
	}
	return b.String()
}

// TestListenerTwoChannels: a second channel has its own user, spool and
// state; the fields of the first channel are the first's.
func TestListenerTwoChannels(t *testing.T) {
	body := newForm + `
[[channel]]
name = "tg2"
user = "pullgate-tg2"
plugin = "code6x.pullgate/channel-telegram"
secret_file = "/etc/pullgate/tg2-token"
settings = { chat_id = 77 }

[[approver]]
name = "second"
channel = "tg2"
id = "444"
update = true
`
	c, err := loadL(t, body)
	if err != nil {
		t.Fatal(err)
	}
	if c.ChatID != 42 || c.TokenFile != "/etc/pullgate/bot-token" {
		t.Fatalf("the first channel's fields must stay: %+v", c)
	}
	if c.ChannelUser(0) != c.Updates.ListenerUser || c.ChannelUser(1) != "pullgate-tg2" {
		t.Fatalf("users: %q %q", c.ChannelUser(0), c.ChannelUser(1))
	}
	if got := ChannelSpool("/var/spool/pullgate", 0); got != "/var/spool/pullgate" {
		t.Fatal(got)
	}
	if got := ChannelSpool("/var/spool/pullgate", 1); got != "/var/spool/pullgate/_channels/2" {
		t.Fatal(got)
	}
	if c.ChannelStateFile(0) != c.StateFile || c.ChannelStateFile(1) != filepath.Join(filepath.Dir(filepath.Dir(c.StateFile)), "pullgate-channel-tg2", "state.json") {
		t.Fatalf("state files: %q %q", c.ChannelStateFile(0), c.ChannelStateFile(1))
	}
	if _, ok := c.UpdateApprover("tg2", "444"); !ok {
		t.Fatal("the approver of the second channel may update")
	}
	if _, ok := c.ApproverFor("telegram", "444"); ok {
		t.Fatal("an ID of the second channel must not match on the first")
	}
	a, err := ApprovalFor(instWith(t, ""), c)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Channels) != 2 || !a.Uses("tg2") || a.Inbox() != "telegram" {
		t.Fatalf("%+v", a)
	}
	b, err := ApprovalFor(instWith(t, "approvers = [\"owner\"]\n"), c)
	if err != nil {
		t.Fatal(err)
	}
	if b.Uses("tg2") || len(b.Channels) != 1 {
		t.Fatalf("an instance without an approver on tg2 is not asked there: %+v", b)
	}
	if _, err := loadL(t, newForm+manyChannels(MaxChannels-1)); err != nil {
		t.Fatalf("%d channels must load: %v", MaxChannels, err)
	}
}

// TestSecondChannelNotTheFirstsSecret: a second channel cannot name the
// secret that the first channel really uses (here the default
// credential), not only its secret_file.
func TestSecondChannelNotTheFirstsSecret(t *testing.T) {
	t.Setenv("CREDENTIALS_DIRECTORY", "/run/credentials/pullgate-listen.service")
	body := "instances = [\"a\"]\n\n[[channel]]\nname = \"telegram\"\nplugin = \"code6x.pullgate/channel-telegram\"\nsettings = { chat_id = 42 }\n" +
		"\n[[channel]]\nname = \"tg2\"\nplugin = \"code6x.pullgate/channel-telegram\"\nsecret_file = \"/run/credentials/pullgate-listen.service/bot-token\"\nsettings = { chat_id = 43 }\n" +
		"\n[[approver]]\nname = \"owner\"\nchannel = \"telegram\"\nid = \"111\"\n"
	if _, err := loadL(t, body); err == nil || !strings.Contains(err.Error(), "the secret of the first channel") {
		t.Fatalf("must be refused: %v", err)
	}
	if _, err := loadL(t, strings.Replace(body, "/run/credentials/pullgate-listen.service/bot-token", "/etc/pullgate/tg2-token", 1)); err != nil {
		t.Fatalf("its own secret must load: %v", err)
	}
}

func instWith(t *testing.T, extra string) *Instance {
	t.Helper()
	c, err := Parse("/etc/pullgate/x.toml", "x", []byte(extra+good))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestApprovalFor: the subset of an instance, and every config that
// cannot approve (DESIGN.md section 30).
func TestApprovalFor(t *testing.T) {
	l, err := loadL(t, newForm)
	if err != nil {
		t.Fatal(err)
	}
	a, err := ApprovalFor(instWith(t, ""), l)
	if err != nil {
		t.Fatal(err)
	}
	if a.Level != LevelChat || a.Inbox() != "telegram" || len(a.Channels) != 1 {
		t.Fatalf("%+v", a)
	}
	for _, id := range []string{"111", "333"} {
		if _, ok := a.Approver("telegram", id); !ok {
			t.Fatalf("without a subset every approver may approve: %s", id)
		}
	}
	a, err = ApprovalFor(instWith(t, "approvers = [\"helper\"]\n"), l)
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := a.Approver("telegram", "333"); !ok || n != "helper" {
		t.Fatal("the subset holds helper")
	}
	if _, ok := a.Approver("telegram", "111"); ok {
		t.Fatal("an approver outside the subset must not approve, also with update = true")
	}
	if _, ok := a.Approver("other", "333"); ok {
		t.Fatal("an approver ID of another channel must not match")
	}
	if _, ok := a.Approver("telegram", ""); ok {
		t.Fatal("an empty ID must not match")
	}
	if _, err := ApprovalFor(instWith(t, "approvers = [\"nobody\"]\n"), l); err == nil {
		t.Fatal("a subset that names no [[approver]] must be refused")
	}
	if _, err := ApprovalFor(instWith(t, "approval_level = \"signed\"\n"), l); err == nil {
		t.Fatal("signed without a passkey must be refused, never fall back to chat")
	}
	floor := *l
	floor.ApprovalLevel = LevelSigned
	if _, err := ApprovalFor(instWith(t, "approval_level = \"chat\"\n"), &floor); err == nil {
		t.Fatal("the floor of listener.toml must hold for every instance")
	}
	// An approver on no channel of the host cannot approve: the pairs
	// of channel and approver are checked, not each list alone.
	odd := *l
	odd.Approvers = append([]Approver{}, l.Approvers...)
	odd.Approvers = append(odd.Approvers, Approver{Name: "away", Channel: "gone", ID: "9"})
	if _, err := ApprovalFor(instWith(t, "approvers = [\"away\"]\n"), &odd); err == nil {
		t.Fatal("a subset with no approver on a channel of the host must be refused")
	}
}

// TestInstanceApprovalKeys: the keys of an instance config.
func TestInstanceApprovalKeys(t *testing.T) {
	for n, extra := range map[string]string{
		"empty subset":  "approvers = []\n",
		"bad name":      "approvers = [\"Bad Name\"]\n",
		"twice":         "approvers = [\"owner\", \"owner\"]\n",
		"unknown level": "approval_level = \"tap\"\n",
	} {
		t.Run(n, func(t *testing.T) {
			if _, err := Parse("/etc/pullgate/x.toml", "x", []byte(extra+good)); err == nil {
				t.Fatal("must be refused")
			}
		})
	}
	c := instWith(t, "approvers = [\"owner\"]\napproval_level = \"chat\"\n")
	if c.Approvers == nil || len(*c.Approvers) != 1 || c.ApprovalLevel != LevelChat {
		t.Fatalf("%+v", c)
	}
}
