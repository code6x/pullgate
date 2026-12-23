package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// updatesServer answers getUpdates as Telegram does: the updates from
// offset on, at most limit (1 to 100, else 100). It counts the calls.
func updatesServer(t *testing.T, ups []string) (*Client, *int, *int) {
	t.Helper()
	calls, largest := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Offset, Limit int }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		calls++
		if req.Limit < 1 || req.Limit > 100 {
			req.Limit = 100
		}
		from := min(max(req.Offset-1, 0), len(ups)) // the IDs start at 1
		body := `{"ok":true,"result":[` + strings.Join(ups[from:min(from+req.Limit, len(ups))], ",") + `]}`
		largest = max(largest, len(body))
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, "1:token"), &calls, &largest
}

func textUpdate(id int, text, reply string) string {
	return fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"from":{"id":777},"chat":{"id":777,"type":"private"},"text":"%s",`+
		`"reply_to_message":{"message_id":1,"from":{"id":777},"chat":{"id":777,"type":"private"},"text":"%s"}}}`, id, id, text, reply)
}

// drain reads every update as the listener does, and moves the offset.
func drain(t *testing.T, c *Client, want int) {
	t.Helper()
	next := int64(1)
	for {
		ups, err := c.GetUpdates(context.Background(), next, 0)
		if err != nil {
			t.Fatalf("at update %d: %v", next, err)
		}
		if len(ups) == 0 {
			break
		}
		for _, u := range ups {
			if u.UpdateID != next {
				t.Fatalf("got update %d, want %d", u.UpdateID, next)
			}
			next++
		}
	}
	if int(next-1) != want {
		t.Fatalf("%d updates handled, want %d", next-1, want)
	}
}

// TestLargestUpdatesFit: a full queue of the longest messages, each a
// reply to one, is read to its end (the texts as \uXXXX, 6 bytes a unit).
func TestLargestUpdatesFit(t *testing.T) {
	long := strings.Repeat(`\u0436`, 4096)
	var ups []string
	for i := 1; i <= 130; i++ {
		ups = append(ups, textUpdate(i, long, long))
	}
	c, calls, largest := updatesServer(t, ups)
	drain(t, c, len(ups))
	if *largest > maxAnswer/2 {
		t.Errorf("the largest answer has %d bytes; it must stay far below %d", *largest, maxAnswer)
	}
	if want := 130/updatesLimit + 2; *calls != want {
		t.Errorf("%d calls, want %d", *calls, want)
	}
}

// TestTooLongAnswerFallsBackToOneUpdate: updates larger than any known
// message are read one by one.
func TestTooLongAnswerFallsBackToOneUpdate(t *testing.T) {
	huge := strings.Repeat("x", 300<<10)
	var ups []string
	for i := 1; i <= 30; i++ {
		ups = append(ups, textUpdate(i, "a", huge))
	}
	c, _, _ := updatesServer(t, ups)
	drain(t, c, len(ups))
}

// TestTooLongAnswerHasItsOwnError: not "the answer is not JSON".
func TestTooLongAnswerHasItsOwnError(t *testing.T) {
	c, calls, _ := updatesServer(t, []string{textUpdate(1, "a", strings.Repeat("x", maxAnswer))})
	_, err := c.GetUpdates(context.Background(), 0, 0)
	if err == nil || !strings.Contains(err.Error(), "longer than 4 MiB") || strings.Contains(err.Error(), "JSON") {
		t.Fatalf("err %v", err)
	}
	if *calls != 2 {
		t.Fatalf("%d calls, want 2 (the second for one update)", *calls)
	}
}
