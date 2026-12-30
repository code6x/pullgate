// Package pairing finds the owner of a bot (DESIGN.md section 17): it
// prints a one-time code on the host and waits for it in a private chat.
package pairing

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/code6x/pullgate/internal/telegram"
)

// MaxWrong is the most wrong codes before the pairing stops.
const MaxWrong = 5

// newCode is 8 random digits.
func newCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(100000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%08d", n.Int64()), nil
}

// Options are the parts of one pairing.
type Options struct {
	Bot   string                        // the bot's user name, for the text
	TTL   time.Duration                 // how long the code works
	Poll  int                           // the long poll, in seconds
	Now   func() time.Time              // the clock
	Say   func(format string, a ...any) // prints to the owner on the host
	Stop  string                        // how to stop another user of the bot, in errors; "" is Linux
	Again string                        // the command to run again, in errors
}

// Pair prints a one-time code and waits for it in a private chat with the
// bot (DESIGN.md section 17). It returns the user and the chat of the
// message that carries it. A wrong code (MaxWrong of them), a code from a
// group, a channel or a bot, and a timeout are errors: the caller writes
// nothing. Nobody types or pastes an ID. The listener must not poll the
// same bot meanwhile.
func Pair(ctx context.Context, tg *telegram.Client, p Options) (int64, int64, error) {
	code, err := newCode()
	if err != nil {
		return 0, 0, err
	}
	if err := tg.DeleteWebhook(ctx); err != nil {
		return 0, 0, fmt.Errorf("delete the webhook: %w", err)
	}
	// Messages from before the code cannot carry it: skip them.
	stop := cmp.Or(p.Stop, "stop the unit of the channel (pullgate-listen.service)")
	offset := int64(0)
	for range 5000 { // a batch has at most 20 updates (telegram.GetUpdates)
		old, err := tg.GetUpdates(ctx, offset, 0)
		if err != nil {
			return 0, 0, fmt.Errorf("read the updates: %w. Fix: %s while %s runs", err, stop, p.Again)
		}
		if len(old) == 0 {
			break
		}
		for _, u := range old {
			offset = u.UpdateID + 1
		}
	}
	deadline := p.Now().Add(p.TTL)
	p.Say("Pairing: in Telegram, open a private chat with @%s and send this code:\n\n    %s %s\n\nIt works once, until %s. Nobody needs to type an ID.",
		p.Bot, code[:4], code[4:], deadline.Format("15:04"))
	wrong := 0
	for {
		left := deadline.Sub(p.Now())
		if left <= 0 {
			return 0, 0, fmt.Errorf("the code did not come in time. Nothing was written. Fix: run %s again", p.Again)
		}
		wait := min(p.Poll, int(left/time.Second))
		ups, err := tg.GetUpdates(ctx, offset, wait)
		if err != nil {
			return 0, 0, fmt.Errorf("read the updates: %w. Nothing was written", err)
		}
		for _, u := range ups {
			offset = u.UpdateID + 1
			m := u.Message
			if m == nil {
				continue
			}
			got := strings.Map(func(r rune) rune {
				if r == ' ' || r == '-' {
					return -1
				}
				return r
			}, strings.TrimSpace(m.Text))
			if got == "" || strings.Trim(got, "0123456789") != "" {
				continue // not a code, for example /start
			}
			if subtle.ConstantTimeCompare([]byte(got), []byte(code)) != 1 {
				wrong++
				if wrong >= MaxWrong {
					return 0, 0, fmt.Errorf("%d wrong codes came. Someone else may be trying. Nothing was written. Fix: run %s again", wrong, p.Again)
				}
				continue
			}
			if m.Chat.Type != "private" || m.From == nil || m.From.IsBot || m.From.ID <= 0 || m.From.ID != m.Chat.ID {
				return 0, 0, fmt.Errorf("the code came from a group or a channel, not from a private chat. The code is used up and nothing was written. Fix: run %s again, and send the new code in the private chat with the bot", p.Again)
			}
			// Confirm the updates, so the listener does not see the code.
			_, _ = tg.GetUpdates(ctx, offset, 0)
			return m.From.ID, m.Chat.ID, nil
		}
	}
}
