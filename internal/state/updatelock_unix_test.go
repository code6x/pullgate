//go:build unix

package state

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestLockUpdatesStopped: a command that is stopped does not get the lock,
// also when it is free: it would take the taps and then do nothing.
func TestLockUpdatesStopped(t *testing.T) {
	dir, uid := t.TempDir(), uint32(os.Geteuid())
	ctx, cancel := context.WithCancel(context.Background())
	quiet := func(error) {}
	l, err := LockUpdates(ctx, dir, uid, time.Second, quiet)
	if err != nil {
		t.Fatal(err)
	}
	// Stopped while it waits, and the lock is free a moment later.
	if l2, err := LockUpdates(ctx, dir, uid, 10*time.Second, func(error) {
		cancel()
		_ = l.Close()
	}); !errors.Is(err, context.Canceled) || l2 != nil {
		t.Fatalf("stopped while it waited: %v, %v", l2, err)
	}
	if l, err := LockUpdates(ctx, dir, uid, time.Second, quiet); !errors.Is(err, context.Canceled) || l != nil {
		t.Fatalf("stopped before it began: %v, %v", l, err)
	}
	free, err := Dir{Path: filepath.Join(dir, UpdateLock)}.Lock(false)
	if err != nil {
		t.Fatalf("the lock is not free: %v", err)
	}
	_ = free.Close()
}
