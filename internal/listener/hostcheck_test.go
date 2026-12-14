package listener

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/telegram"
	"github.com/code6x/pullgate/internal/telegram/faketg"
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
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	_ = f.l.Run(ctx)
	p := AliveFile(f.l.Cfg.StateFile)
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

	// A token that Telegram refuses: no good poll, no alive file.
	g := newL(t)
	g.l.TG = telegram.New(faketg.New(t, "other-token").URL, token)
	g.l.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx2, cancel2 := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel2()
	_ = g.l.Run(ctx2)
	if _, err := os.Lstat(AliveFile(g.l.Cfg.StateFile)); !os.IsNotExist(err) {
		t.Fatalf("an alive file after failed polls: %v", err)
	}
}
