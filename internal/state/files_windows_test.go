package state

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/code6x/pullgate/internal/winsecure"
)

func TestWindowsState(t *testing.T) {
	base := filepath.Join(t.TempDir(), "protected")
	if err := winsecure.Mkdir(base); err != nil {
		t.Fatal(err)
	}
	d := Dir{Path: filepath.Join(base, "instance")}
	if err := d.Ensure(); err != nil {
		t.Fatal(err)
	}
	lock, err := d.Lock(false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if other, err := d.Lock(false); !errors.Is(err, ErrBusy) {
		if other != nil {
			_ = other.Close()
		}
		t.Fatalf("second lock returned %v, want ErrBusy", err)
	}
	s, err := d.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{2, 3} {
		s.NextID = id
		if err := d.Save(s); err != nil {
			t.Fatal(err)
		}
	}
	if loaded, err := d.Load(); err != nil || loaded.NextID != 3 {
		t.Fatalf("could not reload replaced state: %v", err)
	}
	if made, err := d.PauseIfNone("operator"); err != nil || !made {
		t.Fatalf("first pause failed: %v", err)
	}
	if made, err := d.PauseIfNone("different"); err != nil || made {
		t.Fatalf("second pause replaced the first: %v", err)
	}
	if resumed, err := d.ResumeChannel(0); err != nil || resumed {
		t.Fatalf("/resume lifted an operator pause: %v", err)
	}
	if d.PauseReason() != "operator" {
		t.Fatal("operator pause was lost")
	}
	if err := d.Resume(); err != nil {
		t.Fatal(err)
	}
	if made, err := d.PauseIfNone(ChannelPause + "2026-11-26 10:00 UTC"); err != nil || !made {
		t.Fatalf("/pause failed: %v", err)
	}
	if resumed, err := d.ResumeChannel(0); err != nil || !resumed {
		t.Fatalf("/resume did not lift its own pause: %v", err)
	}
	if d.Paused() {
		t.Fatal("pause file is still there after /resume")
	}
	if resumed, err := d.ResumeChannel(0); err != nil || resumed {
		t.Fatalf("/resume lifted with no pause: %v", err)
	}
	// A pause of an older version is lifted too (code6x/pullgate#239).
	const at = "2026-11-26 10:00 UTC"
	if made, err := d.PauseIfNone("paused from Telegram at " + at); err != nil || !made {
		t.Fatalf("old pause failed: %v", err)
	}
	if resumed, err := d.ResumeChannel(0); err != nil || !resumed || d.Paused() {
		t.Fatalf("/resume did not lift the pause of an older version: %v", err)
	}
	for _, reason := range []string{
		ChannelPause + at + " and more", TelegramPause + at + " and more",
		ChannelPause, ChannelPause + TelegramPause + at, "x " + ChannelPause + at,
		"paused by the owner", "the apply of x was cut off",
	} {
		if made, err := d.PauseIfNone(reason); err != nil || !made {
			t.Fatalf("pause %q: %v", reason, err)
		}
		if resumed, err := d.ResumeChannel(0); err != nil || resumed || d.ChannelPaused(0) || !d.Paused() {
			t.Fatalf("/resume must not lift %q: %v", reason, err)
		}
		if err := d.Resume(); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(d.StateFile(), filepath.Join(d.Path, "second-link")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Load(); err == nil {
		t.Fatal("loaded state with multiple hard links")
	}
}
