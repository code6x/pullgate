package telegram

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The Bot API sends no redirect. Of a server that does, the client asks no
// other address, and no part of the token is in the error.
func TestNoRedirectIsFollowed(t *testing.T) {
	secret := strings.Repeat("Q", 35) // made up; a letter that is in no other text
	asked := 0
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1}}`))
	}))
	t.Cleanup(other.Close)
	code, to := 0, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", to)
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	c := New(srv.URL, "1234567:"+secret)
	for _, code = range []int{301, 302, 303, 307, 308} {
		for _, to = range []string{other.URL + "/x", "/x", "", "//1234567:" + secret, "http://[1234567:" + secret, "http://a b/" + secret} {
			_, err := c.GetMe(context.Background())
			if err == nil || !strings.Contains(err.Error(), "redirect") || !strings.Contains(err.Error(), "Fix: ") {
				t.Fatalf("%d: want an error about the redirect", code)
			}
			if strings.Contains(err.Error(), "Q") || strings.Contains(err.Error(), "1234567") {
				t.Fatalf("%d: a part of the token is in the error", code)
			}
		}
	}
	if asked != 0 {
		t.Fatalf("the other server was asked %d times", asked)
	}
	// Also where another text holds only the part after the ID.
	if s := c.hide("lookup " + secret + ": no such host"); strings.Contains(s, "Q") {
		t.Fatal("hide leaves the second part")
	}
}
