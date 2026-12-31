package telegram

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// An answer with the token in it, at every place around the cut at 200
// bytes: no part of the token may stay in the error.
func TestNoPartOfTheTokenInAnError(t *testing.T) {
	secret := strings.Repeat("Q", 35) // made up; a letter that is in no other text
	desc := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		b, _ := json.Marshal(map[string]any{"ok": false, "error_code": 401, "description": desc})
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	c := New(srv.URL, "1234567:"+secret)
	for at := 150; at <= 210; at++ {
		desc = strings.Repeat("a", at) + "1234567:" + secret + " is not known"
		_, err := c.GetMe(context.Background())
		if err == nil {
			t.Fatal("must fail")
		}
		if strings.Contains(err.Error(), "Q") || strings.Contains(err.Error(), "1234567") {
			t.Fatalf("the token at byte %d: a part of it is in the error", at)
		}
	}
}
