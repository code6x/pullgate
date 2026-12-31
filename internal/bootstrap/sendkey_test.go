package bootstrap

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/telegram"
	"github.com/code6x/pullgate/internal/telegram/faketg"
)

const testPub = "ssh-ed25519 AAAAexample pullgate"

// keyMessages are the messages with the deploy key that the bot sent.
func (f *fx) keyMessages() []faketg.Sent {
	var ms []faketg.Sent
	for _, m := range f.tg.Messages() {
		if strings.Contains(m.Text, "deploy key") || strings.Contains(m.Text, "ssh-ed25519") {
			ms = append(ms, m)
		}
	}
	return ms
}

// newKeyFx is a bootstrap of app-a on url, with a fake ssh-keygen and a
// fake git host that takes every key.
func newKeyFx(t *testing.T, url string) *fx {
	t.Helper()
	f := newFx(t)
	f.o.SSHKeygen, _ = keygen(t)
	f.o.Probe = func(context.Context, string, string, string, string) error { return nil }
	f.o.Instances = []Instance{{Name: "app-a", URL: url, Branch: "main", Apply: "/usr/local/lib/example-apply"}}
	return f
}

func (f *fx) pairAndWait() error {
	f.t.Helper()
	code, done := f.start()
	f.tg.Say(owner, owner, code, false)
	return wait(f.t, done)
}

func (f *fx) wantKeyMessage(chat int64, parts ...string) {
	f.t.Helper()
	ms := f.keyMessages()
	if len(ms) != 1 || ms[0].Chat != chat {
		f.t.Fatalf("want one message with the key in the chat %d: %+v\n%s", chat, ms, f.out.String())
	}
	for _, p := range append(parts, "<b>app-a</b>", "<code>"+testPub+"</code>", "read-only: do not tick Allow write access") {
		if !strings.Contains(ms[0].Text, p) {
			f.t.Fatalf("the message has no %q:\n%s", p, ms[0].Text)
		}
	}
}

// A new key goes to the owner's chat, once, with the link of GitHub.
func TestNewDeployKeyIsSent(t *testing.T) {
	f := newKeyFx(t, sharedURL)
	if err := f.pairAndWait(); err != nil {
		t.Fatalf("%v\n%s", err, f.out.String())
	}
	f.wantKeyMessage(owner, "<code>example-org/config-repo</code>", "https://github.com/example-org/config-repo/settings/keys/new")

	// The second run keeps the key and the config: nothing is sent.
	f.out = &syncBuf{}
	f.o.Out, f.o.Stdin = f.out, strings.NewReader(token+"\n")
	if err := f.pairAndWait(); err != nil {
		t.Fatalf("%v\n%s", err, f.out.String())
	}
	if n := len(f.keyMessages()); n != 1 {
		t.Fatalf("a kept config sent the key: %d messages", n)
	}
	// A kept key with no config: printed, not sent.
	if err := os.Remove(filepath.Join(f.etc, "app-a.toml")); err != nil {
		t.Fatal(err)
	}
	f.out = &syncBuf{}
	f.o.Out, f.o.Stdin = f.out, strings.NewReader(token+"\n")
	if err := f.pairAndWait(); err != nil {
		t.Fatalf("%v\n%s", err, f.out.String())
	}
	if n := len(f.keyMessages()); n != 1 || !strings.Contains(f.out.String(), testPub) {
		t.Fatalf("a kept key: %d messages\n%s", n, f.out.String())
	}
}

// Another git host has no link, and the user of the URL (it may hold a
// password) is not in the message.
func TestNewDeployKeyOfAnotherHost(t *testing.T) {
	f := newKeyFx(t, "ssh://git@git.example.com:2222/example/config-repo.git")
	kh := filepath.Join(f.etc, "hosts")
	if err := os.WriteFile(kh, []byte(GitHubKnownHosts), 0o600); err != nil {
		t.Fatal(err)
	}
	f.o.Instances[0].KnownHosts = kh
	if err := f.pairAndWait(); err != nil {
		t.Fatalf("%v\n%s", err, f.out.String())
	}
	f.wantKeyMessage(owner, "<code>git.example.com:2222/example/config-repo.git</code>")
	if m := f.keyMessages()[0].Text; strings.Contains(m, "github.com") {
		t.Fatalf("the message:\n%s", m)
	}
}

// ssh takes no password from the url, so it never worked; and it must not
// be shown.
func TestRepoURLWithAPassword(t *testing.T) {
	f := newKeyFx(t, "ssh://git:hunter2@git.example.com:2222/example/config-repo.git")
	if err := f.o.check(); err == nil || !strings.Contains(err.Error(), "--repo: the repo url (not shown") || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("%v", err)
	}
}

// Telegram that hangs does not hold bootstrap.
func TestDeployKeyTelegramHangs(t *testing.T) {
	old := sendWait
	sendWait = 200 * time.Millisecond
	defer func() { sendWait = old }()
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stop }))
	defer srv.Close()
	defer close(stop)
	f := newKeyFx(t, sharedURL)
	f.o.chat = &ownerChat{tg: telegram.New(srv.URL, token), id: owner}
	start := time.Now()
	f.o.sendKey(context.Background(), f.o.Instances[0], testPub)
	if d := time.Since(start); d > 10*time.Second || strings.Count(f.out.String(), "was not sent to Telegram") != 1 {
		t.Fatalf("after %s:\n%s", d, f.out.String())
	}
}

// Telegram refuses the message: one line, no token in it, and bootstrap goes
// on.
func TestDeployKeyNotSentGoesOn(t *testing.T) {
	f := newKeyFx(t, sharedURL)
	f.tg.Refuse = 400
	if err := f.pairAndWait(); err != nil {
		t.Fatalf("a refused message stopped bootstrap: %v\n%s", err, f.out.String())
	}
	out := f.out.String()
	if strings.Count(out, "was not sent to Telegram") != 1 || !strings.Contains(out, testPub) || strings.Contains(out, "test-token") {
		t.Fatalf("output:\n%s", out)
	}
	if _, err := os.Lstat(filepath.Join(f.etc, "app-a.toml")); err != nil {
		t.Fatal("bootstrap did not go on")
	}
}

// --add reads the token of the paired host, and sends a new key to its
// chat.
func TestAddSendsTheNewDeployKey(t *testing.T) {
	channel := "\n[[channel]]\nname = \"telegram\"\nplugin = \"" + config.ChannelTelegram + "\"\n"
	approvers := "[[approver]]\nname = \"helper\"\nchannel = \"telegram\"\nid = \"333\"\n[[approver]]\nname = \"owner\"\nchannel = \"telegram\"\nid = \"4242\"\nupdate = true\n"
	for name, tc := range map[string]struct {
		settings string
		secret   bool // the channel has a secret_file, of the listener user
		edit     func(f *fx)
	}{
		"chat_id":       {settings: "chat_id = 4343"},
		"private_chats": {settings: "private_chats = true"},
		"private_chats, no approver with update": {settings: "private_chats = true", edit: func(f *fx) {
			p := filepath.Join(f.etc, "listener.toml")
			b, err := os.ReadFile(p)
			if err != nil {
				f.t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(strings.Replace(string(b), "update = true\n", "", 1)), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}},
		"a token file that others can read": {settings: "chat_id = 4343", edit: func(f *fx) {
			if err := os.Chmod(filepath.Join(f.etc, "bot-token"), 0o644); err != nil {
				f.t.Fatal(err)
			}
		}},
		"a token file that is a link": {settings: "chat_id = 4343", edit: func(f *fx) {
			p := filepath.Join(f.etc, "bot-token")
			if err := os.Rename(p, p+".real"); err != nil {
				f.t.Fatal(err)
			}
			if err := os.Symlink(p+".real", p); err != nil {
				f.t.Fatal(err)
			}
		}},
		"a secret_file": {settings: "chat_id = 4343", secret: true},
		"a secret_file of an unknown user": {settings: "chat_id = 4343", secret: true, edit: func(f *fx) {
			p := filepath.Join(f.etc, "listener.toml")
			b, err := os.ReadFile(p)
			if err != nil {
				f.t.Fatal(err)
			}
			s := regexp.MustCompile(`listener_user = "[^"]*"`).ReplaceAllString(string(b), `listener_user = "no-such-user"`)
			if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}},
		"no token in the file": {settings: "chat_id = 4343", edit: func(f *fx) {
			if err := os.WriteFile(filepath.Join(f.etc, "bot-token"), []byte("secret-value\n"), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newKeyFx(t, sharedURL)
			f.o.Add, f.o.TokenStdin, f.o.APIURL = true, false, DefaultAPI
			text := "instances = [\"other\"]\n" + channel + "settings = { " + tc.settings + ", api_url = \"" + f.tg.URL + "\" }\n" + approvers
			files := map[string]string{"bot-token": token + "\n"}
			if tc.secret {
				u, err := user.Current()
				if err != nil {
					t.Fatal(err)
				}
				text = strings.Replace(text, "settings =", "secret_file = \""+filepath.Join(f.etc, "secret")+"\"\nsettings =", 1) + "[updates]\nlistener_user = \"" + u.Username + "\"\n"
				files["secret"], files["bot-token"] = files["bot-token"], "another file\n"
			}
			files["listener.toml"] = text
			for n, b := range files {
				if err := os.WriteFile(filepath.Join(f.etc, n), []byte(b), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.edit != nil {
				tc.edit(f)
			}
			if err := Run(context.Background(), f.o); err != nil {
				t.Fatalf("%v\n%s", err, f.out.String())
			}
			if strings.Contains(f.out.String(), "test-token") || strings.Contains(f.out.String(), "secret-value") {
				t.Fatal("the token was printed")
			}
			switch {
			case tc.edit != nil:
				if len(f.keyMessages()) != 0 || strings.Count(f.out.String(), "was not sent to Telegram") != 1 {
					t.Fatalf("want one line and no message: %+v\n%s", f.keyMessages(), f.out.String())
				}
			case tc.settings == "chat_id = 4343":
				f.wantKeyMessage(4343)
			default:
				f.wantKeyMessage(4242)
			}
		})
	}
}

// The key goes to an approver of the first channel only, also when an
// approver of another channel comes first in the file.
func TestNewDeployKeyGoesToTheFirstChannel(t *testing.T) {
	f := newKeyFx(t, sharedURL)
	f.o.Add, f.o.TokenStdin, f.o.APIURL = true, false, DefaultAPI
	text := "instances = [\"other\"]\n"
	for _, c := range []string{"name = \"telegram\"\n", "name = \"second\"\nsecret_file = \"/etc/pullgate/second-token\"\n"} {
		text += "[[channel]]\n" + c + "plugin = \"" + config.ChannelTelegram + "\"\nsettings = { private_chats = true, api_url = \"" + f.tg.URL + "\" }\n"
	}
	text += "[[approver]]\nname = \"helper\"\nchannel = \"second\"\nid = \"333\"\nupdate = true\n" +
		"[[approver]]\nname = \"owner\"\nchannel = \"telegram\"\nid = \"4242\"\nupdate = true\n"
	for n, b := range map[string]string{"bot-token": token + "\n", "listener.toml": text} {
		if err := os.WriteFile(filepath.Join(f.etc, n), []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Run(context.Background(), f.o); err != nil {
		t.Fatalf("%v\n%s", err, f.out.String())
	}
	f.wantKeyMessage(4242, "Compare it with the key on the terminal")
}

// TestNewDeployKeyWithAnotherChannel: when the first channel is not
// Telegram, --add works, also with a secret that is no bot token. The key
// is only on the terminal, and nothing goes to Telegram.
func TestNewDeployKeyWithAnotherChannel(t *testing.T) {
	f := newKeyFx(t, sharedURL)
	f.o.Add, f.o.TokenStdin, f.o.APIURL = true, false, DefaultAPI
	text := "instances = [\"other\"]\n[[channel]]\nname = \"room\"\nplugin = \"example.chat/channel-room\"\nsettings = { server = \"https://chat.example.com\" }\n" +
		"[[approver]]\nname = \"owner\"\nchannel = \"room\"\nid = \"@owner:chat.example.com\"\nupdate = true\n"
	for n, b := range map[string]string{"bot-token": "room-key-of-the-test\n", "listener.toml": text} {
		if err := os.WriteFile(filepath.Join(f.etc, n), []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Run(context.Background(), f.o); err != nil {
		t.Fatalf("%v\n%s", err, f.out.String())
	}
	out := f.out.String()
	if len(f.tg.Messages()) != 0 || !strings.Contains(out, testPub) || !strings.Contains(out, "example.chat/channel-room, and bootstrap sends the key only with") {
		t.Fatalf("%d messages on Telegram:\n%s", len(f.tg.Messages()), out)
	}
	if strings.Contains(out, "room-key-of-the-test") || strings.Contains(out, "chat_id") {
		t.Fatalf("the secret, or a chat of Telegram:\n%s", out)
	}
	if b, err := os.ReadFile(filepath.Join(f.etc, "listener.toml")); err != nil || !strings.Contains(string(b), "app-a") || !strings.Contains(string(b), "example.chat/channel-room") {
		t.Fatalf("listener.toml: %v\n%s", err, b)
	}
}

// A shared key is not sent.
func TestSharedDeployKeyIsNotSent(t *testing.T) {
	f, h, _ := firstOfTwo(t)
	if n := len(f.keyMessages()); n != 1 {
		t.Fatalf("the new key of app-a: %d messages", n)
	}
	if out, err := addB(t, f, h, filepath.Join(f.etc, "app-a.key")); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if n := len(f.keyMessages()); n != 1 {
		t.Fatalf("a shared key was sent: %d messages", n)
	}
}

// The waiting line has the key again.
func TestWaitingLineRepeatsTheKey(t *testing.T) {
	f := newKeyFx(t, sharedURL)
	tries := 0
	f.o.RemoteWait = 20 * time.Second
	f.o.Probe = func(context.Context, string, string, string, string) error {
		if tries++; tries < 3 {
			return os.ErrPermission
		}
		return nil
	}
	if err := f.pairAndWait(); err != nil {
		t.Fatalf("%v\n%s", err, f.out.String())
	}
	_, after, ok := strings.Cut(f.out.String(), "waiting until git can read the repo")
	if !ok || strings.Count(after, testPub) != 1 {
		t.Fatalf("the waiting line has no key:\n%s", f.out.String())
	}
}

// A .pub that is a link, or no public key, is never printed: it could be
// the private key.
func TestPublicKeyIsNeverAPrivateOne(t *testing.T) {
	f := newFx(t)
	key := filepath.Join(f.etc, "app-a.key")
	if err := os.WriteFile(key, []byte("-----BEGIN private-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(key, key+".pub"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		err := f.o.deployKey(context.Background(), Instance{Name: "app-a"}, key)
		if err == nil || !strings.Contains(err.Error(), "Fix: ") || strings.Contains(err.Error()+f.out.String(), "private-value") {
			t.Fatalf("err = %v\n%s", err, f.out.String())
		}
		// The second time: a copy of the private key.
		_ = os.Remove(key + ".pub")
		if err := os.WriteFile(key+".pub", []byte("-----BEGIN private-value\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
