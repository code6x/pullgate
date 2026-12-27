package selfupdate

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// free reports whether another program gets the lock of the folder dir now.
func (r *rig) free(dir string) bool {
	r.t.Helper()
	l, err := state.Dir{Path: filepath.Join(filepath.Dir(r.u.StateDir), dir)}.Lock(false)
	if err != nil && !errors.Is(err, state.ErrBusy) {
		r.t.Errorf("the lock of %s: %v", dir, err)
	}
	return err == nil && l.Close() == nil
}

// TestUpdateLetsTheLockGo: pullgate update holds the lock of the updates for
// what it reads and writes, not while it waits for the network. A second
// pullgate update stays out all the time.
func TestUpdateLetsTheLockGo(t *testing.T) {
	r := newRig(t)
	gets := 0
	onGet := func() {
		gets++
		if !r.free(state.UpdateLock) {
			t.Error("the lock of the updates is held while it waits for the network")
		}
		if r.free(state.UpdateRun) {
			t.Error("a second pullgate update could run")
		}
	}
	r.onGet = onGet
	q := r.ask(release{version: "0.3.0"})
	steps := 0
	r.u.Crash = func(string) bool {
		steps++
		if r.free(state.UpdateLock) || r.free(state.UpdateRun) {
			t.Error("a lock is free during the install")
		}
		return false
	}
	r.onGet = onGet
	if res, ms := r.tap(q.Code, "apply"); res != ResInstalled {
		t.Fatalf("got %q: %+v", res, ms)
	}
	if gets != 2 || steps == 0 {
		t.Fatalf("%d gets, %d steps", gets, steps)
	}
	if !r.free(state.UpdateLock) || !r.free(state.UpdateRun) {
		t.Error("a lock is held after the end")
	}
}

// TestUpdateChangedDuringTheDownload: what the lock protects may change while
// root gets the files of an approved release. Root reads it again, and
// installs nothing when the tap does not count any more.
func TestUpdateChangedDuringTheDownload(t *testing.T) {
	for _, tc := range []struct {
		name   string
		signed bool // the host was signed before, and so was the tap
		change func(r *rig, now *config.Listener, level *string)
		want   string
	}{
		{"the approver is gone", false, func(_ *rig, now *config.Listener, _ *string) { now.Approvers = now.Approvers[1:] }, "with update = true"},
		{"the approver lost update = true", false, func(_ *rig, now *config.Listener, _ *string) { now.Approvers[0].Update = false }, "with update = true"},
		{"the level is signed", false, func(_ *rig, _ *config.Listener, level *string) { *level = config.LevelSigned }, "needs the level signed"},
		{"the channel is refused", false, func(r *rig, _ *config.Listener, _ *string) { r.refuse("telegram") }, "its plugin is not good"},
		{"listener.toml cannot be read", false, func(r *rig, _ *config.Listener, _ *string) {
			r.u.Reload = func() (*config.Listener, string) { return nil, config.LevelSigned }
		}, "no approvers are loaded"},
		{"another update replaced it", false, func(r *rig, _ *config.Listener, _ *string) {
			r.u.Still = func() error { return errors.New("an update replaced it") }
		}, "an update replaced it"},
		{"a config change was cut off", false, func(r *rig, _ *config.Listener, _ *string) {
			p := state.ConfigJournalFile(filepath.Dir(r.u.StateDir))
			if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, []byte(`{"instance": "host-config"}`), 0o600)); err != nil {
				r.t.Error(err)
			}
		}, "pullgate-apply@host-config.service"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			q := r.ask(release{version: "0.3.0"})
			now, level := *r.u.Cfg, config.LevelChat
			now.Approvers = append([]config.Approver(nil), now.Approvers...)
			r.u.Reload = func() (*config.Listener, string) { c := now; return &c, level }
			r.onGet = func() { tc.change(r, &now, &level) }
			res, ms := r.tap(q.Code, "apply")
			if res != ResFailed || r.binSays() != "pullgate "+installed || len(r.calls) != 0 {
				t.Fatalf("got %q, %v: %+v", res, r.calls, ms)
			}
			var said bool
			for _, m := range ms {
				said = said || m.Kind == spool.KindReply && strings.Contains(m.Text, tc.want) && strings.Contains(m.Text, "Nothing was installed")
			}
			if !said {
				t.Fatalf("the owner does not hear %q: %+v", tc.want, ms)
			}
			if st, err := r.u.load(); err != nil || st.InProgress != nil || st.Question != nil {
				t.Fatalf("the state: %+v, %v", st, err)
			}
		})
	}
}

// TestUpdateReadsAgainAfterTheLook: a config that changed while root looked
// for a release counts for the question: a host that is signed now gets no
// chat question, and a lock that root cannot take again asks nothing.
func TestUpdateReadsAgainAfterTheLook(t *testing.T) {
	r, _ := signedRig(t)
	cfg, level := r.u.Cfg, config.LevelChat
	r.u.Reload = func() (*config.Listener, string) { return cfg, level }
	r.onGet = func() { level = config.LevelSigned }
	if q := r.ask(release{version: "0.3.0"}); q.Sign == "" {
		t.Error("a chat question on a host that is signed now")
	}

	r = newRig(t)
	r.publish(release{version: "0.3.0"})
	r.onGet = func() { r.u.Still = func() error { return errors.New("an update replaced it") } }
	if err := r.spool.WriteCheck(testOwner); err != nil {
		t.Fatal(err)
	}
	if _, err := r.u.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "an update replaced it") {
		t.Fatalf("want the error: %v", err)
	}
	one(t, r.outbox(), spool.KindNotice, "Could not look for a new release", "an update replaced it")
	if st, err := r.u.load(); err != nil || st.Question != nil {
		t.Fatalf("a question: %+v, %v", st, err)
	}
}
