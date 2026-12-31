package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/telegram"
)

// sendWait is the most time that the message with the deploy key takes.
var sendWait = 15 * time.Second

// ownerChat is the chat that hears about a new deploy key.
type ownerChat struct {
	tg *telegram.Client
	id int64
}

// sendKey sends the line of a deploy key that this run made to the
// owner's chat, to copy it on a phone (DESIGN.md section 17 step 4). It
// is a public key. The terminal has the same line, so an error is one
// line of output and bootstrap goes on.
func (o *Options) sendKey(ctx context.Context, in Instance, pub string) {
	ctx, cancel := context.WithTimeout(ctx, sendWait)
	defer cancel()
	err := func() error {
		c := o.chat
		if o.Add {
			var err error
			if c, err = o.pairedChat(); err != nil {
				return err
			}
		}
		if c == nil {
			return errors.New("no chat is paired")
		}
		_, err := c.tg.SendMessage(ctx, c.id, keyMessage(in, pub), nil, 0)
		return err
	}()
	if err != nil {
		o.say("Instance %s: the deploy key was not sent to Telegram (%s). Copy it from here; bootstrap goes on.", in.Name, message.Clean(err.Error()))
		return
	}
	o.say("Instance %s: the bot sent this key to your Telegram chat too.", in.Name)
}

func keyMessage(in Instance, pub string) string {
	text := "🔑 pullgate bootstrap: instance <b>" + in.Name + "</b> has a new deploy key. Add it to the repo " + message.Code(repoName(in.URL)) +
		", <b>read-only: do not tick Allow write access</b>:\n\n" + message.Code(pub) + "\n"
	if u := config.DeployKeyURL(in.URL); u != "" {
		text += "\nGitHub: " + u
	}
	return text + "\nCompare it with the key on the terminal of the host."
}

// repoName is the repo in a message: OWNER/REPO on GitHub, else the host
// and the path. It leaves out the user, which may carry a password.
func repoName(raw string) string {
	if r := config.GitHubRepoOf(raw); r != "" {
		return r
	}
	raw = strings.TrimPrefix(raw, "ssh://")
	return raw[strings.LastIndex(raw, "@")+1:]
}

// pairedChat is the chat of the first channel of a paired host (--add):
// its chat_id, or with private_chats the private chat of the first
// approver with update = true. Root reads the bot token for it, with the
// checks of the listener, as pullgate doctor --telegram does.
func (o *Options) pairedChat() (*ownerChat, error) {
	l, err := o.loadPaired()
	if err != nil {
		return nil, err
	}
	if ch := l.Channels[0]; ch.Plugin != config.ChannelTelegram {
		return nil, fmt.Errorf("the first channel %s is %s, and bootstrap sends the key only with %s", ch.Name, ch.Plugin, config.ChannelTelegram)
	}
	c := &ownerChat{id: l.ChatID}
	if l.PrivateChats {
		for _, a := range l.Approvers {
			if a.Channel == l.Channels[0].Name && a.Update {
				if c.id, err = strconv.ParseInt(a.ID, 10, 64); err != nil {
					return nil, fmt.Errorf("the id of the approver %s is not a Telegram ID", a.Name)
				}
				break
			}
		}
	}
	if c.id == 0 {
		return nil, errors.New("no approver of the first channel has update = true")
	}
	// The credential file of the unit is root's; a secret_file is the
	// listener user's.
	owner := uint32(os.Geteuid()) //nolint:gosec // a uid fits in uint32
	secret := *l
	secret.TokenFile = l.Channels[0].SecretFile
	if secret.TokenFile == "" {
		secret.TokenFile = filepath.Join(o.EtcDir, "bot-token")
	} else {
		u, err := user.Lookup(l.ChannelUser(0))
		if err != nil {
			return nil, err
		}
		id, err := config.ParseID(u.Uid)
		if err != nil {
			return nil, fmt.Errorf("the user %s: %w. %s", u.Username, err, config.FixID)
		}
		owner = uint32(id) //nolint:gosec // ParseID checked the range
	}
	token, err := secret.ReadToken(owner)
	if err != nil {
		return nil, err
	}
	if !tokenRE.MatchString(token) {
		return nil, fmt.Errorf("%s holds no bot token", secret.TokenFile)
	}
	c.tg = telegram.New(l.APIURL, token)
	return c, nil
}

var publicRE = regexp.MustCompile(`^(ssh|ecdsa|sk)-[A-Za-z0-9@.-]+ [A-Za-z0-9+/=]+( |$)`)

// publicKey is the line of the public key next to the private key file
// key. It takes only a regular file with a public key in it: the line is
// printed, so a link to a private key must not get through.
func publicKey(key string) (string, error) {
	p := key + ".pub"
	if fi, err := os.Lstat(p); err != nil {
		return "", err
	} else if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", p)
	}
	b, err := os.ReadFile(p) //nolint:gosec // checked just above, in root's own folder
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace(string(b))
	if len(line) > 8192 || strings.ContainsAny(line, "\r\n") || !publicRE.MatchString(line) {
		return "", fmt.Errorf("%s is not one line with a public key", p)
	}
	return line, nil
}
