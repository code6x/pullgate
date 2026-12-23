package listener

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/telegram"
)

// TestStrangerMessagesDoNotStopTaps: 100 of the longest messages of
// someone who is no approver, each a reply to such a message, wait before
// the owner's Skip. Every update is handled, the offset moves, and the
// Skip counts. The texts go over the wire as \uXXXX, the longest form.
func TestStrangerMessagesDoNotStopTaps(t *testing.T) {
	f := newL(t)
	msg := f.ask(7, code)
	question := f.tg.Messages()[len(f.tg.Messages())-1].Text
	long := strings.Repeat(`\u0436`, 4096)
	var ups []string
	for i := 1; i <= 100; i++ {
		ups = append(ups, fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"from":{"id":777},"chat":{"id":777,"type":"private"},"text":"%s",`+
			`"reply_to_message":{"message_id":1,"from":{"id":777},"chat":{"id":777,"type":"private"},"text":"%s"}}}`, i, i, long, long))
	}
	tap, err := json.Marshal(telegram.Update{UpdateID: 101, CallbackQuery: &telegram.CallbackQuery{
		ID: "tap", From: telegram.User{ID: owner}, Data: "s:" + code,
		Message: &telegram.Message{MessageID: msg, Chat: telegram.Chat{ID: chat}, Text: question},
	}})
	if err != nil {
		t.Fatal(err)
	}
	ups = append(ups, string(tap))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/getUpdates") {
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
			return
		}
		var req struct{ Offset, Limit int }
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Limit < 1 || req.Limit > 100 {
			req.Limit = 100
		}
		from := min(max(req.Offset-1, 0), len(ups))
		_, _ = w.Write([]byte(`{"ok":true,"result":[` + strings.Join(ups[from:min(from+req.Limit, len(ups))], ",") + `]}`))
	}))
	defer srv.Close()
	f.l.TG = telegram.New(srv.URL, token)
	for range 20 {
		got, err := f.l.TG.GetUpdates(context.Background(), f.l.st.Offset, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) == 0 {
			break
		}
		for _, u := range got {
			f.l.Update(context.Background(), u)
		}
	}
	if f.l.st.Offset != 102 {
		t.Fatalf("the offset is %d, want 102", f.l.st.Offset)
	}
	as := f.approvals()
	if len(as) != 1 || as[0].Approval.Action != "skip" {
		t.Fatalf("the owner's Skip did not count: %+v", as)
	}
}
