// Package telegram is a small Bot API client. The listener uses it (rule
// 4), and the setup commands that root runs: bootstrap and the Windows
// setup, approver pair and doctor --telegram (DESIGN.md sections 17, 18
// and 30). The token is part of every URL, so
// no error from here ever holds a URL or the token.
package telegram

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client calls the Bot API.
type Client struct {
	base  string
	token string
	http  *http.Client
}

// New returns a client for apiURL (https://api.telegram.org).
func New(apiURL, token string) *Client {
	return &Client{base: strings.TrimRight(apiURL, "/"), token: token, http: &http.Client{
		Timeout:   90 * time.Second,
		Transport: noRedirect{http.DefaultTransport},
	}}
}

// noRedirect gives back a redirect as it is, with no address to go on to: the
// Bot API has none, and the token is a part of the URL.
type noRedirect struct{ rt http.RoundTripper }

func (t noRedirect) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := t.rt.RoundTrip(r)
	if err == nil && res.StatusCode/100 == 3 {
		res.Header.Del("Location")
	}
	return res, err
}

// String hides the token.
func (c *Client) String() string { return "telegram.Client{token: hidden}" }

// User is a Telegram user.
type User struct {
	ID       int64  `json:"id"`
	IsBot    bool   `json:"is_bot,omitempty"`
	Username string `json:"username,omitempty"`
}

// Chat is a Telegram chat.
type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type,omitempty"` // "private", "group", "supergroup" or "channel"
}

// Message is a Telegram message.
type Message struct {
	MessageID int64  `json:"message_id"`
	From      *User  `json:"from,omitempty"`
	Chat      Chat   `json:"chat"`
	Text      string `json:"text"`
	Date      int64  `json:"date,omitempty"` // when it was sent, in Unix seconds of Telegram's clock
	EditDate  int64  `json:"edit_date,omitempty"`
}

// CallbackQuery is a button tap.
type CallbackQuery struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message,omitempty"`
	Data    string   `json:"data"`
}

// Update is one update of getUpdates.
type Update struct {
	UpdateID      int64          `json:"update_id"`
	CallbackQuery *CallbackQuery `json:"callback_query,omitempty"`
	Message       *Message       `json:"message,omitempty"`
	EditedMessage *Message       `json:"edited_message,omitempty"`
}

// Button is an inline keyboard button.
type Button struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
	// URL makes a link button (the signing page, DESIGN.md section 30);
	// then CallbackData is empty.
	URL string `json:"url,omitempty"`
}

// APIError is an error answer of the Bot API.
type APIError struct {
	Method string
	Code   int
	Desc   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("telegram %s: error %d: %s", e.Method, e.Code, e.Desc)
}

// Permanent reports whether retrying cannot help (a 4xx other than 429).
func (e *APIError) Permanent() bool { return e.Code >= 400 && e.Code < 500 && e.Code != 429 }

type answer struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	ErrorCode   int             `json:"error_code"`
	Description string          `json:"description"`
}

// maxAnswer is the most of one answer that the client reads.
const maxAnswer = 4 << 20

// updatesLimit is the most updates that one getUpdates call asks for.
// Anyone can write to a bot, so the largest answer must fit maxAnswer:
// 4 MiB / 20 leaves 209715 bytes for each update. The largest text has
// 4096 UTF-16 units, at most 6 bytes each on the wire (\uXXXX), so 24576
// bytes; a reply brings the text of the other message too (49152 bytes),
// and a quote of 1024 units (6144 bytes). The rest is room for the links
// and other fields of a message. Without a limit Telegram gives up to 100
// updates.
const updatesLimit = 20

// ErrCertificate says that this host does not trust the certificate of the
// server.
var ErrCertificate = errors.New("the certificate of the server is not trusted")

// errTooLong is an answer longer than maxAnswer.
var errTooLong = errors.New("the answer is longer than 4 MiB, so it was not read")

func (c *Client) call(ctx context.Context, method string, req, resp any) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/bot"+c.token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("telegram %s: bad api_url", method)
	}
	hr.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(hr)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the url.Error holds the URL, and the URL holds the token
		}
		var ce *tls.CertificateVerificationError
		if errors.As(err, &ce) {
			// Quoted: the server chooses the names in its certificate.
			return fmt.Errorf("telegram %s: %w: %q", method, ErrCertificate, Clip(c.hide(err.Error())))
		}
		return fmt.Errorf("telegram %s: %s", method, Clip(c.hide(err.Error())))
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode/100 == 3 {
		return fmt.Errorf("telegram %s: the server answered with a redirect (%d), and pullgate follows none. Fix: api_url must be the address of the Bot API itself", method, res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if err != nil {
		return fmt.Errorf("telegram %s: read: %s", method, Clip(c.hide(err.Error())))
	}
	if len(b) > maxAnswer {
		return fmt.Errorf("telegram %s: %w", method, errTooLong)
	}
	var a answer
	if err := json.Unmarshal(b, &a); err != nil {
		return &APIError{Method: method, Code: res.StatusCode, Desc: "the answer is not JSON"}
	}
	if !a.OK {
		code := a.ErrorCode
		if code == 0 {
			code = res.StatusCode
		}
		return &APIError{Method: method, Code: code, Desc: Clip(c.hide(a.Description))}
	}
	if resp != nil {
		if err := json.Unmarshal(a.Result, resp); err != nil {
			return fmt.Errorf("telegram %s: bad result: %s", method, Clip(c.hide(err.Error())))
		}
	}
	return nil
}

func (c *Client) hide(s string) string {
	// An error may hold only the part after the ID of the bot.
	_, secret, _ := strings.Cut(c.token, ":")
	for _, t := range []string{c.token, secret} {
		if t != "" {
			s = strings.ReplaceAll(s, t, "<token>")
		}
	}
	return s
}

// Clip cuts a text from Telegram for a log line. Hide the token before: a
// cut token is not found any more.
func Clip(s string) string {
	if len(s) > 200 {
		return s[:200]
	}
	return s
}

// GetMe returns the bot itself. It checks the token.
func (c *Client) GetMe(ctx context.Context) (*User, error) {
	var u User
	if err := c.call(ctx, "getMe", map[string]any{}, &u); err != nil {
		return nil, err
	}
	return &u, nil
}

// DeleteWebhook removes a webhook, so getUpdates works.
func (c *Client) DeleteWebhook(ctx context.Context) error {
	return c.call(ctx, "deleteWebhook", map[string]any{"drop_pending_updates": false}, nil)
}

// GetUpdates long-polls for button taps and messages (for /check). It
// returns at most updatesLimit updates; the next call gets the rest. When
// an answer is still too long, it asks for one update alone, so no
// message can hold up the updates after it.
func (c *Client) GetUpdates(ctx context.Context, offset int64, timeout int) ([]Update, error) {
	get := func(limit int) (ups []Update, err error) {
		err = c.call(ctx, "getUpdates", map[string]any{
			"offset": offset, "timeout": timeout, "limit": limit, "allowed_updates": []string{"callback_query", "message"},
		}, &ups)
		return ups, err
	}
	ups, err := get(updatesLimit)
	if errors.Is(err, errTooLong) {
		return get(1)
	}
	return ups, err
}

// SendMessage sends an HTML message, with buttons and as a reply when set.
func (c *Client) SendMessage(ctx context.Context, chat int64, text string, buttons []Button, replyTo int64) (*Message, error) {
	req := map[string]any{
		"chat_id": chat, "text": text, "parse_mode": "HTML",
		"link_preview_options": map[string]bool{"is_disabled": true},
	}
	if len(buttons) > 0 {
		req["reply_markup"] = map[string]any{"inline_keyboard": [][]Button{buttons}}
	}
	if replyTo != 0 {
		req["reply_parameters"] = map[string]any{"message_id": replyTo, "allow_sending_without_reply": true}
	}
	var m Message
	if err := c.call(ctx, "sendMessage", req, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// EditMessageText replaces the text of a message and removes its buttons.
func (c *Client) EditMessageText(ctx context.Context, chat, msg int64, text string) error {
	return c.call(ctx, "editMessageText", map[string]any{
		"chat_id": chat, "message_id": msg, "text": text, "parse_mode": "HTML",
		"link_preview_options": map[string]bool{"is_disabled": true},
		"reply_markup":         map[string]any{"inline_keyboard": [][]Button{}},
	}, nil)
}

// AnswerCallbackQuery answers a tap.
func (c *Client) AnswerCallbackQuery(ctx context.Context, id, text string) error {
	return c.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": id, "text": text}, nil)
}

// GetChat returns the chat with the ID chat: it checks that the bot can
// reach it.
func (c *Client) GetChat(ctx context.Context, chat int64) (*Chat, error) {
	var ch Chat
	if err := c.call(ctx, "getChat", map[string]any{"chat_id": chat}, &ch); err != nil {
		return nil, err
	}
	return &ch, nil
}

// BotCommand is one entry of the command menu that Telegram shows when the
// owner types "/".
type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

func chatScope(chat int64) map[string]any {
	return map[string]any{"type": "chat", "chat_id": chat}
}

// GetMyCommands returns the command menu of the bot for one chat.
func (c *Client) GetMyCommands(ctx context.Context, chat int64) ([]BotCommand, error) {
	var cmds []BotCommand
	if err := c.call(ctx, "getMyCommands", map[string]any{"scope": chatScope(chat)}, &cmds); err != nil {
		return nil, err
	}
	return cmds, nil
}

// SetMyCommands sets the command menu of the bot for one chat only.
func (c *Client) SetMyCommands(ctx context.Context, chat int64, cmds []BotCommand) error {
	return c.call(ctx, "setMyCommands", map[string]any{"commands": cmds, "scope": chatScope(chat)}, nil)
}
