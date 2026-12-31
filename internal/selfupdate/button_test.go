package selfupdate

import (
	"context"
	"io"
	"log/slog"
	"runtime"
	"strconv"
	"testing"

	"github.com/code6x/pullgate/internal/listener"
	"github.com/code6x/pullgate/internal/telegram"
	"github.com/code6x/pullgate/internal/telegram/faketg"
)

// chatRig is the chat of an Updater, on every system: the real listener of
// this system, with the approvers of the Updater, and a fake Telegram.
type chatRig struct {
	t  *testing.T
	tg *faketg.Server
	l  *listener.Listener
}

const testChat = 222

func newChat(t *testing.T, u *Updater, stateFile string) *chatRig {
	t.Helper()
	const token = "123:test-token-made-by-the-test"
	c := &chatRig{t: t, tg: faketg.New(t, token)}
	cfg := *u.Cfg
	cfg.ChatID, cfg.SpoolDir, cfg.StateFile = testChat, u.Spool.Base, stateFile
	c.l = &listener.Listener{Cfg: &cfg, TG: telegram.New(c.tg.URL, token), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: u.now, Windows: runtime.GOOS == "windows", MacOS: runtime.GOOS == "darwin"}
	return c
}

// shown sends the outbox, and returns the last message in the chat.
func (c *chatRig) shown() faketg.Sent {
	c.t.Helper()
	c.l.Outbox(context.Background())
	ms := c.tg.Messages()
	if len(ms) == 0 {
		c.t.Fatal("the chat shows nothing")
	}
	return ms[len(ms)-1]
}

// press taps the one button of the message m as the approver id, and
// returns the answer.
func (c *chatRig) press(m faketg.Sent, id string) string {
	c.t.Helper()
	if len(m.Buttons) != 1 {
		c.t.Fatalf("the message has %d buttons, want 1: %s", len(m.Buttons), m.Text)
	}
	from, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		c.t.Fatal(err)
	}
	c.tg.Tap(from, testChat, m.ID, m.Buttons[0].CallbackData)
	return c.answer()
}

// again taps the button of m as it was first sent, also when the message
// has none any more: only the state of the listener can refuse it.
func (c *chatRig) again(m faketg.Sent, id string) string {
	c.t.Helper()
	from, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		c.t.Fatal(err)
	}
	c.tg.Replay(from, testChat, m.ID, m.Text, m.Buttons[0].CallbackData)
	return c.answer()
}

// answer lets the listener handle the taps, and returns its last answer.
func (c *chatRig) answer() string {
	c.t.Helper()
	ups, err := c.l.TG.GetUpdates(context.Background(), 0, 0)
	if err != nil {
		c.t.Fatal(err)
	}
	for _, u := range ups { // the listener skips the ones it handled
		c.l.Update(context.Background(), u)
	}
	as := c.tg.CallbackAnswers()
	return as[len(as)-1]
}
