package listener

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/telegram"
)

// TestHostCheckOutbox: the notices of the host check (spool _host) are
// sent only when listener.toml has [host_check], and get no receipt.
func TestHostCheckOutbox(t *testing.T) {
	f := newL(t)
	h := spool.Dirs{Base: f.d.Base, Name: spool.HostName}
	if err := h.Ensure(uint32(os.Geteuid()), spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Send(os.Getegid(), spool.Message{Kind: spool.KindNotice, Text: "host check: OK again"}); err != nil {
		t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	if ms := f.tg.Messages(); len(ms) != 0 {
		t.Fatalf("sent without [host_check]: %+v", ms)
	}
	f.l.Cfg.HostCheck = &config.HostCheck{Command: []string{"/usr/local/sbin/host-check"}}
	f.l.Outbox(context.Background())
	ms := f.tg.Messages()
	if len(ms) != 1 || ms[0].Text != "host check: OK again" {
		t.Fatalf("messages %+v", ms)
	}
	if left, _ := h.ReadOutbox(); len(left) != 0 {
		t.Fatal("the sent notice must be removed")
	}
	if es, _ := os.ReadDir(h.Receipts()); len(es) != 0 {
		t.Fatalf("a receipt for a notice of the host check: %v", es)
	}
}

// TestAliveFileNeverIsTheStateFile: a state file named "alive" keeps its
// state; the alive file goes next to it under another name.
func TestAliveFileNeverIsTheStateFile(t *testing.T) {
	for st, want := range map[string]string{
		"/var/lib/pullgate-listener/state.json": "/var/lib/pullgate-listener/alive",
		"/var/lib/pullgate-listener/alive":      "/var/lib/pullgate-listener/alive.alive",
		"/var/lib/pullgate-listener/./alive":    "/var/lib/pullgate-listener/alive.alive",
	} {
		if got := AliveFile(st); got != want {
			t.Errorf("AliveFile(%s) = %s, want %s", st, got, want)
		}
	}
}

// TestAliveFile: after a good poll of Telegram the listener writes its
// alive file (0600), at most once a minute; a failed poll writes none.
func TestAliveFile(t *testing.T) {
	f := newL(t)
	f.l.LongPoll = 1
	p := AliveFile(f.l.Cfg.StateFile)
	runUntil(t, f.l, "the alive file", func() bool { _, err := os.Lstat(p); return err == nil })
	if p != filepath.Join(filepath.Dir(f.l.Cfg.StateFile), "alive") {
		t.Fatalf("alive file %s", p)
	}
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Fatalf("alive file: %v %v", fi, err)
	}
	first := fi.ModTime()
	time.Sleep(20 * time.Millisecond)
	f.now = f.now.Add(30 * time.Second)
	f.l.alive()
	if fi, _ := os.Lstat(p); !fi.ModTime().Equal(first) {
		t.Fatal("written again within a minute")
	}
	f.now = f.now.Add(time.Minute)
	f.l.alive()
	if fi, _ := os.Lstat(p); fi.ModTime().Equal(first) {
		t.Fatal("not written again after a minute")
	}

	// Telegram answers all but the poll: no good poll, no alive file.
	g := newL(t)
	up, err := url.Parse(g.tg.URL)
	if err != nil {
		t.Fatal(err)
	}
	rest := httputil.NewSingleHostReverseProxy(up)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/getUpdates") {
			http.Error(w, `{"ok":false,"error_code":500,"description":"no"}`, http.StatusInternalServerError)
			return
		}
		rest.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	g.l.TG = telegram.New(srv.URL, token)
	log := &syncBuf{}
	g.l.Log = slog.New(slog.NewTextHandler(log, nil))
	runUntil(t, g.l, "a failed poll", func() bool { return strings.Contains(log.String(), "getUpdates failed") })
	if _, err := os.Lstat(AliveFile(g.l.Cfg.StateFile)); !os.IsNotExist(err) {
		t.Fatalf("an alive file after failed polls: %v", err)
	}
}

// runUntil runs the listener until done, and waits until it ended. The limit is
// long: it is only for a listener that never gets there (code6x/pullgate#327).
func runUntil(t *testing.T, l *Listener, what string, done func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- l.Run(ctx) }()
	ok := false
	for end := time.Now().Add(time.Minute); !ok && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		ok = done()
	}
	cancel()
	if err := <-ended; !ok {
		t.Fatalf("no sign of %s in a minute: %v", what, err)
	}
}

// hostL is newL with [host_check], the spool folder _host, and a helper
// who is an approver with no flags.
func hostL(t *testing.T) (*lfix, spool.Dirs) {
	t.Helper()
	f := newL(t)
	h := spool.Dirs{Base: f.d.Base, Name: spool.HostName}
	if err := h.Ensure(uint32(os.Geteuid()), spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	f.l.Cfg.HostCheck = &config.HostCheck{}
	f.l.Cfg.Approvers = append(f.l.Cfg.Approvers, config.Approver{Name: "helper", Channel: "telegram", ID: strconv.Itoa(helper)})
	return f, h
}

// TestHostCommand: only exactly /host, from an approver, in the chat, not
// edited, writes the request; its content is fixed.
func TestHostCommand(t *testing.T) {
	f, h := hostL(t)
	for _, tt := range []struct {
		name       string
		from, chat int64
		text       string
		edited     bool
	}{
		{"a stranger", 999, chat, "/host", false},
		{"another chat", owner, chat + 1, "/host", false},
		{"edited", owner, chat, "/host", true},
		{"with words", owner, chat, "/host example-host", false},
		{"another bot", owner, chat, "/host@otherbot", false},
		{"a new line after", owner, chat, "/host\n", false},
		{"as an instance", owner, chat, "/check " + spool.HostName, false},
		{"as an instance of status", owner, chat, "/status " + spool.HostName, false},
	} {
		f.say(tt.from, tt.chat, tt.text, tt.edited)
		if got := rebootFiles(t, h); len(got) != 0 || f.d.HasCheck() {
			t.Fatalf("%s: must write no request: %v", tt.name, got)
		}
	}
	n := len(f.tg.Messages())
	f.say(helper, chat, "/host", false)
	if got := rebootFiles(t, h); len(got) != 1 || got[spool.CheckFile] != `{"command":"host","approvers":["`+strconv.Itoa(helper)+`"]}`+"\n" {
		t.Fatalf("the request must be the fixed command and the approver: %v", got)
	}
	if f.d.HasCheck() {
		t.Fatal("/host must write only the request of the host check")
	}
	if ms := f.tg.Messages(); len(ms) != n+1 || !strings.Contains(ms[n].Text, "Asking for the last result") {
		t.Fatalf("the reply: %+v", ms[n:])
	}
}

// TestHostCommandLimits: one request a minute for each sender, and the
// limits of the other requests for all: 6 writes a minute, 3 of one sender.
func TestHostCommandLimits(t *testing.T) {
	f, h := hostL(t)
	take := func() int {
		c, bad, err := h.TakeChecks(os.Geteuid(), func(string, string) string { return "" })
		if len(bad) != 0 || err != nil {
			t.Fatal(bad, err)
		}
		return c
	}
	f.say(owner, chat, "/host", false)
	if take() != 1 {
		t.Fatal("no request")
	}
	f.now = f.now.Add(RequestGap - time.Second)
	f.say(owner, chat, "/host", false)
	if take() != 0 {
		t.Fatal("a second /host within a minute must write nothing")
	}
	f.say(helper, chat, "/host", false)
	if take() != 1 {
		t.Fatal("the /host of one approver must not hold back another")
	}
	f.now = f.now.Add(time.Hour)
	for i := range MaxWakesPerMinute + 2 {
		id := int64(7000 + i)
		f.l.Cfg.Approvers = append(f.l.Cfg.Approvers, config.Approver{Name: "a" + strconv.Itoa(i), Channel: "telegram", ID: strconv.FormatInt(id, 10)})
		f.say(id, chat, "/host", false)
		if got, want := take() == 1, i < MaxWakesPerMinute; got != want {
			t.Fatalf("write %d in a minute: %v, want %v", i+1, got, want)
		}
	}
	ms := f.tg.Messages()
	if !strings.Contains(ms[len(ms)-1].Text, "Not sent") {
		t.Fatalf("the reply: %+v", ms[len(ms)-1])
	}
}

// TestHostCommandWithoutHostCheck: with no [host_check], the answer says
// so, and nothing is written; on Windows there is no /host.
func TestHostCommandWithoutHostCheck(t *testing.T) {
	f, h := hostL(t)
	f.l.Cfg.HostCheck = nil
	f.say(owner, chat, "/host", false)
	ms := f.tg.Messages()
	if len(ms) != 1 || !strings.Contains(ms[0].Text, "no <code>[host_check]</code> table") || len(rebootFiles(t, h)) != 0 {
		t.Fatalf("the reply: %+v", ms)
	}
	if !strings.Contains(f.l.helpText(), "<code>/host</code>") {
		t.Fatal("/help must list /host")
	}
	f.l.Windows, f.l.Cfg.HostCheck = true, &config.HostCheck{}
	f.say(owner, chat, "/host", false)
	if len(rebootFiles(t, h)) != 0 || strings.Contains(f.l.helpText(), "<code>/host</code>") {
		t.Fatal("no /host on Windows")
	}
}

// TestHostCommandNotSaved: the reply says how to fix it.
func TestHostCommandNotSaved(t *testing.T) {
	f, h := hostL(t)
	if err := os.RemoveAll(h.CheckDir()); err != nil {
		t.Fatal(err)
	}
	f.say(owner, chat, "/host", false)
	if ms := f.tg.Messages(); len(ms) != 1 || !strings.Contains(ms[0].Text, "was not saved. Fix:") {
		t.Fatalf("the reply: %+v", ms)
	}
}
