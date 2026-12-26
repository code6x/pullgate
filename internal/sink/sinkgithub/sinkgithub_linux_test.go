package sinkgithub

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/sink/sinkgithub/fakegh"
	"github.com/code6x/pullgate/internal/sink/sinktest"
)

// The test binary is the plugin too: "plugin sink-github OP", as
// pullgate runs it.
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == "plugin" && os.Args[2] == "sink-github" {
		Version = "test"
		os.Exit(sink.Serve(context.Background(), &Impl{}, os.Args[3], os.Stdin, os.Stdout, os.Stderr)) //nolint:forbidigo // the test binary is the plugin
	}
	os.Exit(m.Run())
}

func tokenFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "x.github-token")
	if err := os.WriteFile(p, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// remote is fakegh as a sinktest.Remote: it records the statuses that
// GitHub took ("STATE SHA DESCRIPTION").
type remote struct {
	srv  *fakegh.Server
	mu   sync.Mutex
	mode string
	stop chan struct{}
}

func newRemote(t *testing.T) *remote {
	r := &remote{srv: fakegh.New(t), stop: make(chan struct{}), mode: sinktest.OK}
	r.srv.Answer = func(fakegh.Call) (int, string) {
		r.mu.Lock()
		m := r.mode
		r.mu.Unlock()
		switch m {
		case sinktest.Fail:
			return 503, ""
		case sinktest.Reject:
			return 422, ""
		case sinktest.Hang:
			select {
			case <-r.stop:
			case <-time.After(4 * time.Second):
			}
			return 503, ""
		}
		return 0, ""
	}
	t.Cleanup(func() { close(r.stop) })
	return r
}

func (r *remote) Mode(m string) {
	r.mu.Lock()
	r.mode = m
	r.mu.Unlock()
}

func (r *remote) Accepted() []string {
	var l []string
	for _, s := range r.srv.Steps() {
		if !strings.HasPrefix(s, "create ") {
			l = append(l, s)
		}
	}
	return l
}

func TestConformance(t *testing.T) {
	r := newRemote(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sinktest.Run(t, sinktest.Harness{
		ID: ID, Program: exe, Args: []string{"plugin", "sink-github"},
		Settings:   map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": r.srv.URL},
		SecretFile: tokenFile(t),
		Remote:     r,
		Data:       sink.Data{SHA: strings.Repeat("2", 40), OldSHA: strings.Repeat("1", 40)},
		Key: func(ev sink.Event) string {
			st, desc, _ := StepOf(ev.Data)
			return st + " " + ev.Data.SHA + " " + desc
		},
	})
	for _, c := range r.srv.All() {
		if c.Auth != "Bearer "+testToken {
			t.Fatalf("auth: %+v", c)
		}
	}
}

// A token file that others can read, or with a wrong mode: a retry
// (the owner can fix it), and nothing is sent.
func TestTokenFileMode(t *testing.T) {
	tf := tokenFile(t)
	a := strings.Repeat("a", 40)
	for _, mode := range []os.FileMode{0o644, 0o700, 0o640} {
		srv := fakegh.New(t)
		if err := os.Chmod(tf, mode); err != nil {
			t.Fatal(err)
		}
		in := sink.PublishIn{Settings: settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "example-host", "api_url": srv.URL}), SecretFile: tf, Event: ev(sink.Applied, "", a)}
		o := (&Impl{}).Publish(context.Background(), in)
		k := (&Impl{}).Check(context.Background(), sink.CheckIn{Settings: in.Settings, SecretFile: tf})
		if strings.Contains(o.Reason+k.Reason, testToken) {
			t.Fatalf("%o: the token is in a reason", mode)
		}
		if o.Result != sink.Retry || len(srv.All()) != 0 {
			t.Fatalf("%o: %+v", mode, o)
		}
		// Root gets the text of CheckRootSecret for some of the modes.
		if k.OK || !strings.Contains(k.Reason, "mode 0600") && !strings.Contains(k.Reason, "chmod 600") {
			t.Fatalf("%o: check %+v", mode, k)
		}
	}
}

// Publish and Check of the plugin refuse bad settings, with a good token
// file. TestSettings has all the cases.
func TestPluginBadSettings(t *testing.T) {
	srv := fakegh.New(t)
	in := sink.PublishIn{Settings: settingsOf(t, map[string]any{"repository": "owner/config-repo", "environment": "Example Host", "api_url": srv.URL}), SecretFile: tokenFile(t), Event: ev(sink.Applied, "", strings.Repeat("a", 40))}
	if o := (&Impl{}).Publish(context.Background(), in); o.Result != sink.Rejected || !strings.Contains(o.Reason, "settings environment") {
		t.Fatalf("%+v", o)
	}
	if o := (&Impl{}).Check(context.Background(), sink.CheckIn{Settings: in.Settings, SecretFile: in.SecretFile}); o.OK || !strings.Contains(o.Reason, "settings environment") {
		t.Fatalf("check: %+v", o)
	}
	if len(srv.All()) != 0 {
		t.Fatal("bad settings sent something")
	}
}

// The check of a token file that root reads: owner, mode, not a link, and
// safe folders. Here the test user stands for root.
func TestCheckRootSecret(t *testing.T) {
	me := uint32(os.Geteuid())
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(dir, "x.github-token")
	if err := os.WriteFile(good, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckRootSecret(good, me); err != nil {
		t.Fatal(err)
	}
	open := filepath.Join(dir, "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	inOpen := filepath.Join(open, "x.github-token")
	if err := os.WriteFile(inOpen, []byte(testToken), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	wide := filepath.Join(dir, "wide")
	if err := os.WriteFile(wide, []byte(testToken), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wide, 0o644); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]string{"open folder": inOpen, "link": link, "mode 0644": wide, "relative": "x.github-token", "missing": filepath.Join(dir, "none")} {
		err := CheckRootSecret(p, me)
		if err == nil || !strings.Contains(err.Error(), "Fix:") || strings.Contains(err.Error(), testToken) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := CheckRootSecret(good, me+1); err == nil {
		t.Fatal("a file of another user must be refused")
	}
}
