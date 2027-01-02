package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// The fuzz test of this package (CONTRIBUTING.md, "Fuzz tests").

// roundTrip answers a request without a network.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// FuzzAnswer: whatever the server of the Bot API answers, a call makes one
// request, and only to this server. The token is in no error, an error is
// short enough for a log line, and only an answer with "ok": true counts as a
// success. "TOKEN" in the answer is the token: a server knows it, and can send
// it back.
func FuzzAnswer(f *testing.F) {
	const token = "1234567:made-up-by-the-test"
	update := `{"update_id":7,"message":{"message_id":1,"from":{"id":111},"chat":{"id":111,"type":"private"},"text":"/check"}}`
	tap := `{"update_id":8,"callback_query":{"id":"1","from":{"id":111},"message":{"message_id":1,"chat":{"id":111},"text":"x"},"data":"a:x"}}`
	for _, c := range []struct {
		status int
		body   string
	}{
		{200, `{"ok":true,"result":[` + update + `,` + tap + `]}`},
		{200, `{"ok":true,"result":{"id":1,"is_bot":true,"username":"example_bot"}}`},
		{200, `{"ok":true,"result":{"message_id":5,"chat":{"id":111},"text":"TOKEN"}}`},
		{200, `{"ok":true,"result":[{"command":"check","description":"x"}]}`},
		{200, `{"ok":true}`}, {200, `{"ok":true,"result":null}`}, {200, `{"ok":false}`}, {200, `{"result":[` + update + `]}`},
		{200, `{"ok":true,"result":"TOKEN"}`}, {200, `{"ok":true,"result":[{"update_id":"TOKEN"}]}`},
		{200, `{"ok":true,"result":[{"update_id":1e999}]}`},
		// The error is never as long as the answer.
		{200, `{"ok":true,"result":{"id":1` + strings.Repeat("0", 2000) + `}}`}, {307, "http://[" + strings.Repeat("a", 2000)}, {0, strings.Repeat("x", 2000)},
		{401, `{"ok":false,"error_code":401,"description":"Unauthorized: TOKEN"}`},
		{400, `{"ok":false,"error_code":400,"description":"` + strings.Repeat("x", 180) + `TOKEN"}`},
		{429, `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":5}}`},
		{502, `<html>/botTOKEN/getMe</html>`}, {200, ``}, {200, "\xff\x00"}, {200, `[]`}, {404, `null`},
		{302, `https://api.example.com/botTOKEN/x`}, {307, "http://[TOKEN"}, {301, ``}, {308, `//TOKEN`}, {303, `/x`}, {307, `https://other.example.com/x`},
		{0, `read tcp: TOKEN: connection reset`}, {0, `Post "https://api.example.com/botTOKEN/getMe": EOF`},
	} {
		f.Add(c.status, c.body)
	}
	f.Fuzz(func(t *testing.T, status int, body string) {
		body = strings.ReplaceAll(body, "TOKEN", token)
		requests, others := 0, 0 // of one call, and how many of them go to another server
		// The client as New makes it, only without a network.
		network := http.DefaultTransport
		defer func() { http.DefaultTransport = network }()
		http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
			requests++
			if r.URL.Scheme != "https" || r.URL.Host != "api.example.com" {
				others++
			}
			if status < 100 || status > 999 {
				return nil, errors.New(body) // the network failed
			}
			h := http.Header{}
			if status/100 == 3 && !strings.ContainsAny(body, "\r\n\x00") {
				h.Set("Location", body)
			}
			return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})
		c := New("https://api.example.com", token)
		ctx := context.Background()
		for name, call := range map[string]func() error{
			"getMe":           func() error { _, err := c.GetMe(ctx); return err },
			"getUpdates":      func() error { _, err := c.GetUpdates(ctx, 1, 0); return err },
			"sendMessage":     func() error { _, err := c.SendMessage(ctx, 1, "x", nil, 0); return err },
			"editMessageText": func() error { return c.EditMessageText(ctx, 1, 1, "x") },
			"getChat":         func() error { _, err := c.GetChat(ctx, 1); return err },
			"getMyCommands":   func() error { _, err := c.GetMyCommands(ctx, 1); return err },
		} {
			requests, others = 0, 0
			err := call()
			if requests != 1 || others != 0 {
				t.Errorf("%s made %d requests, %d of them to another server", name, requests, others)
			}
			if err == nil {
				var a struct{ OK bool }
				if jerr := json.Unmarshal([]byte(body), &a); jerr != nil || !a.OK || status == 0 {
					t.Errorf("%s took the answer %d %q", name, status, body)
				}
				continue
			}
			// An error is cut. Also no part of a token is in it.
			for i := len("1234567:"); i+6 <= len(token); i++ {
				if strings.Contains(err.Error(), token[i:i+6]) {
					t.Fatalf("%s: the error shows a part of the token (not printed here)", name)
				}
			}
			var ae *APIError
			errors.As(err, &ae)
			if !strings.HasPrefix(err.Error(), "telegram "+name+": ") {
				t.Errorf("%s: the error does not name the call", name)
			}
			if len(err.Error()) > 300 {
				t.Errorf("%s: an error of %d bytes", name, len(err.Error()))
			}
			if ae != nil && ae.Permanent() && (ae.Code/100 != 4 || ae.Code == 429) {
				t.Errorf("%s: %d counts as a refusal for good", name, ae.Code)
			}
		}
	})
}
