package sinkhttp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/sink/sinktest"
)

// The test binary is the plugin too: "plugin sink-http OP", as pullgate
// runs it.
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == "plugin" && os.Args[2] == "sink-http" {
		Version = "test"
		os.Exit(sink.Serve(context.Background(), &Impl{}, os.Args[3], os.Stdin, os.Stdout, os.Stderr)) //nolint:forbidigo // the test binary is the plugin
	}
	os.Exit(m.Run())
}

const testSecret = "0123456789abcdef0123456789abcdef"

// receiver is a fake receiver: it checks the signature and the content
// type, and records each event id once (it drops duplicates by id).
type receiver struct {
	mu    sync.Mutex
	mode  string
	ids   []string
	bad   []string
	srv   *httptest.Server
	block chan struct{}
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{mode: sinktest.OK, block: make(chan struct{})}
	r.srv = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(func() { close(r.block); r.srv.Close() })
	return r
}

func (r *receiver) serve(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	mode := r.mode
	r.mu.Unlock()
	switch mode {
	case sinktest.Fail:
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	case sinktest.Reject:
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	case sinktest.Hang:
		select {
		case <-r.block:
		case <-time.After(5 * time.Second):
		}
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if req.Header.Get(SignatureHeader) != Sign(testSecret, body) || req.Header.Get("Content-Type") != ContentType || req.Method != http.MethodPost {
		r.bad = append(r.bad, "signature or headers")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var ev sink.Event
	if err := json.Unmarshal(body, &ev); err != nil || ev.SpecVersion != "1.0" {
		r.bad = append(r.bad, "body")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	for _, id := range r.ids {
		if id == ev.ID {
			w.WriteHeader(http.StatusOK) // a duplicate: taken once
			return
		}
	}
	r.ids = append(r.ids, ev.ID)
	w.WriteHeader(http.StatusAccepted)
}

func (r *receiver) Mode(m string) { r.mu.Lock(); r.mode = m; r.mu.Unlock() }
func (r *receiver) Accepted() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.ids...)
}

func secretFile(t *testing.T, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hooks-secret")
	if err := os.WriteFile(p, []byte(s+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConformance(t *testing.T) {
	r := newReceiver(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sinktest.Run(t, sinktest.Harness{
		ID: sink.HTTP, Program: exe, Args: []string{"plugin", "sink-http"},
		Settings:   map[string]any{"url": r.srv.URL + "/pullgate"},
		SecretFile: secretFile(t, testSecret),
		Remote:     r,
		Data:       sink.Data{SHA: strings.Repeat("2", 40), OldSHA: strings.Repeat("1", 40)},
	})
	if len(r.bad) > 0 {
		t.Fatalf("the receiver refused: %v", r.bad)
	}
}

func TestSettingsAndSecret(t *testing.T) {
	ctx := context.Background()
	good := secretFile(t, testSecret)
	cases := []struct {
		name, settings, secret, want string
	}{
		{"no url", `{}`, good, "no url"},
		{"http", `{"url":"http://hooks.example.com/x"}`, good, "https"},
		{"user info", `{"url":"https://user:pw@hooks.example.com/x"}`, good, "user info"},
		{"unknown key", `{"url":"https://hooks.example.com/x","token":"x"}`, good, "set only url"},
		{"short secret", `{"url":"https://hooks.example.com/x"}`, secretFile(t, "short"), "shorter than"},
		{"no secret", `{"url":"https://hooks.example.com/x"}`, "", "no secret_file"},
		{"space in secret", `{"url":"https://hooks.example.com/x"}`, secretFile(t, "0123456789 abcdef0123456789"), "a space, a control"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := (&Impl{}).Check(ctx, sink.CheckIn{Settings: json.RawMessage(tc.settings), SecretFile: tc.secret})
			if out.OK || !strings.Contains(out.Reason, tc.want) {
				t.Fatalf("%+v, want %q", out, tc.want)
			}
			if strings.Contains(out.Reason, "pw") {
				t.Fatal("the reason shows the password")
			}
		})
	}
	// A secret others can read is refused.
	p := secretFile(t, testSecret)
	if err := os.Chmod(p, 0o640); err != nil {
		t.Fatal(err)
	}
	if out := (&Impl{}).Check(ctx, sink.CheckIn{Settings: json.RawMessage(`{"url":"https://hooks.example.com/x"}`), SecretFile: p}); out.OK || !strings.Contains(out.Reason, "0600") {
		t.Fatalf("%+v", out)
	}
	// A symlink is refused.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if out := (&Impl{}).Check(ctx, sink.CheckIn{Settings: json.RawMessage(`{"url":"https://hooks.example.com/x"}`), SecretFile: link}); out.OK {
		t.Fatal("a symlink secret was used")
	}
}

// A redirect is never followed, and the secret never shows in a reason.
func TestRedirectIsRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://elsewhere.example.com/", http.StatusFound)
	}))
	defer srv.Close()
	out := (&Impl{}).Publish(context.Background(), sink.PublishIn{Event: sink.Event{ID: "x"}, Settings: json.RawMessage(`{"url":"` + srv.URL + `"}`), SecretFile: secretFile(t, testSecret)})
	if out.Result != sink.Rejected || !strings.Contains(out.Reason, "redirect") || strings.Contains(out.Reason, testSecret) {
		t.Fatalf("%+v", out)
	}
}

// config leaves sink-http out when it picks the [promotion] sink, so
// sink-http must not answer promotion (code6x/pullgate#239).
func TestNoPromotion(t *testing.T) {
	d := (&Impl{}).Describe()
	if d.ID != config.HTTPSinkPlugin || slices.Contains(d.Operations, sink.OpPromotion) || slices.Contains(d.Can, sink.CanPromotion) {
		t.Fatalf("%+v", d)
	}
	if _, ok := sink.Impl(&Impl{}).(sink.Promoter); ok {
		t.Fatal("sink-http must not be a Promoter")
	}
}
