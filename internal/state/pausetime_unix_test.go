//go:build unix

package state

import (
	"os"
	"testing"
	"time"
)

// TestPauseTime: a /resume must be newer than the pause file
// (code6x/pullgate#297), so its time is exact, and a second /pause makes it new.
func TestPauseTime(t *testing.T) {
	uid := uint32(os.Geteuid())
	at := func(d Dir) time.Time {
		t.Helper()
		at, err := d.PauseTime()
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	for range 20 { // the system's own time of a file can be some milliseconds old
		d := Dir{Path: t.TempDir()}
		if !at(d).IsZero() {
			t.Fatal("there is no pause")
		}
		before := time.Now()
		if ok, err := d.PauseIfNone(ChannelPause + "2026-11-11 12:00 UTC"); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		if at := at(d); at.Before(before) || at.After(time.Now()) {
			t.Fatalf("the pause is from %s, and it was made after %s", at, before)
		}
		again := time.Now()
		if err := d.TouchPause(); err != nil || at(d).Before(again) || !d.ChannelPaused(uid) {
			t.Fatalf("a second /pause must be newer: %s, %v", at(d), err)
		}
		if err := d.SyncPause(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPauseTimeOfOtherPauses: root's own pause keeps its text, so no /resume lifts
// it. A time that is still to come says nothing: the clock was set back.
func TestPauseTimeOfOtherPauses(t *testing.T) {
	d := Dir{Path: t.TempDir()}
	if err := d.TouchPause(); err != nil || d.Paused() {
		t.Fatalf("there is no pause, and none may come: %v", err)
	}
	if err := d.Pause("the operator"); err != nil {
		t.Fatal(err)
	}
	if err := d.TouchPause(); err != nil || d.PauseReason() != "the operator" || d.ChannelPaused(uint32(os.Geteuid())) {
		t.Fatalf("root's own pause was changed: %q, %v", d.PauseReason(), err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(d.PauseFile(), later, later); err != nil {
		t.Fatal(err)
	}
	if at, err := d.PauseTime(); err != nil || !at.IsZero() {
		t.Fatalf("a time to come: %s %v", at, err)
	}
}

// TestPauseTimeCannotBeRead: an error is not "no pause": root would then act on an
// old /resume.
func TestPauseTimeCannotBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can look in each folder")
	}
	d := Dir{Path: t.TempDir()}
	if err := os.Chmod(d.Path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(d.Path, 0o700) })
	if _, err := d.PauseTime(); err == nil {
		t.Fatal("PauseTime must fail")
	}
	if err := d.TouchPause(); err == nil {
		t.Fatal("TouchPause must fail")
	}
}
