package reboot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/state"
)

// hostConfig is the listener.toml of a fix: a config apply writes it, and
// may put the old one back, while pullgate reboot runs.
type hostConfig struct {
	mu  sync.Mutex
	cfg *config.Listener
}

func (h *hostConfig) set(c *config.Listener) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cfg = c
}

func (h *hostConfig) get() (*config.Listener, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cfg, config.LevelChat
}

// other is a copy of c that do changes.
func other(c *config.Listener, do func(c *config.Listener)) *config.Listener {
	n := *c
	n.Approvers = slices.Clone(c.Approvers)
	do(&n)
	return &n
}

// hold takes the lock of the updates, as the apply of a config instance
// holds it from its first write until doctor has looked at the host.
func (f *fix) hold() *os.File {
	f.t.Helper()
	d := filepath.Join(f.r.StateBase, state.UpdateLock)
	if err := os.MkdirAll(d, 0o700); err != nil {
		f.t.Fatal(err)
	}
	l, err := state.Dir{Path: d}.Lock(false)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = l.Close() })
	return l
}

// holdLater holds the lock dir of the updates, the adds or the host check
// while root takes the locks for the reboot, after it has read who may
// approve: a run holds the lock of the instance until then.
func (f *fix) holdLater(dir string) <-chan *os.File {
	f.t.Helper()
	d := state.Dir{Path: filepath.Join(f.r.StateBase, dir)}
	run, err := state.Dir{Path: filepath.Join(f.r.StateBase, inst)}.Lock(false)
	if err == nil {
		err = os.MkdirAll(d.Path, 0o700)
	}
	if err != nil {
		f.t.Fatal(err)
	}
	got, cfg := make(chan *os.File, 1), f.r.Cfg
	var once sync.Once
	f.r.Reload = func() (*config.Listener, string) {
		once.Do(func() {
			go func() {
				defer func() { _ = run.Close() }()
				for until := time.Now().Add(5 * time.Second); time.Now().Before(until); time.Sleep(time.Millisecond) {
					if l, err := d.Lock(false); err == nil {
						got <- l
						return
					}
				}
				f.t.Errorf("the lock of %s was never free", dir)
				got <- nil
			}()
		})
		return cfg, config.LevelChat
	}
	return got
}

// TestRebootConfigThatGoesBack: a config apply wrote a listener.toml, holds
// the lock of the updates while it looks at the host, and puts the old file
// back. Neither the rights nor the reboot command of the new file count.
func TestRebootConfigThatGoesBack(t *testing.T) {
	for _, c := range []struct {
		what, tapped string
		temp         func(c *config.Listener)
		res          Result
		ran          int
	}{
		{"the helper has reboot = true", helper, func(c *config.Listener) { c.Approvers[1].Reboot = true }, ResNothing, 0},
		{"another reboot command", owner, func(c *config.Listener) { c.Reboot.Command = []string{"/usr/local/sbin/other"} }, ResRebooting, 1},
	} {
		t.Run(c.what, func(t *testing.T) {
			f := newFix(t)
			q := f.ask(owner)
			f.r.LockWait = 10 * time.Second
			host, old := &hostConfig{}, f.r.Cfg
			host.set(other(old, c.temp))
			f.r.Reload = host.get
			l := f.hold()
			f.tap(q.Code, "apply", c.tapped)
			time.AfterFunc(300*time.Millisecond, func() {
				host.set(old)
				_ = l.Close()
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.runFn = func(context.Context, []string) error { cancel(); return nil }
			if res := f.run(ctx); res != c.res {
				t.Errorf("got %q, want %q", res, c.res)
			}
			ran := f.commands()
			if len(ran) != c.ran {
				t.Fatalf("the reboot command ran %d times, want %d: %v", len(ran), c.ran, ran)
			}
			if c.ran > 0 && strings.Join(ran[0], " ") != strings.Join(Argv(old), " ") {
				t.Errorf("the command of a config that went back ran: %v", ran[0])
			}
			if c.ran == 0 && f.state().Question == nil {
				t.Error("the tap closed the question")
			}
		})
	}
}

// TestRebootLastLook: root looks again who may approve, and which command
// runs, when it holds every lock, right before the reboot. A change since the
// start of the run reboots nothing.
func TestRebootLastLook(t *testing.T) {
	for what, c := range map[string]struct {
		cfg     func(c *config.Listener) // the config at the last look
		gone    bool                     // listener.toml cannot be read then
		signed  bool
		bad     bool // the plugin of the channel is refused
		journal bool // a config change was cut off
		want    string
	}{
		"the approver lost reboot = true": {cfg: func(c *config.Listener) { c.Approvers[0].Reboot = false }, want: "with reboot = true"},
		"the approver is gone":            {cfg: func(c *config.Listener) { c.Approvers = c.Approvers[1:] }, want: "with reboot = true"},
		"listener.toml cannot be read":    {gone: true, want: "no approvers are loaded"},
		"the level is signed":             {signed: true, want: "passkey"},
		"the channel is refused":          {bad: true, want: "the plugin of the channel telegram is refused"},
		"a config change was cut off":     {journal: true, want: "pullgate-apply@host-config.service"},
		"another command":                 {cfg: func(c *config.Listener) { c.Reboot.Command = []string{"/usr/sbin/shutdown", "-r", "now"} }, want: "is not the one that the question showed"},
	} {
		t.Run(what, func(t *testing.T) {
			f := newFix(t)
			f.r.LockWait = 2 * time.Second
			q := f.ask(owner)
			looks, host := 0, f.r.Cfg
			f.r.Reload = func() (*config.Listener, string) {
				looks++
				switch {
				case looks == 1:
					if c.journal {
						// The config instance ran, so root holds its lock too.
						p := state.ConfigJournalFile(f.r.StateBase)
						if err := errors.Join(state.Dir{Path: filepath.Join(f.r.StateBase, "host-config")}.EnsureLock(), os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, []byte(`{"instance": "host-config"}`), 0o600)); err != nil {
							t.Error(err)
						}
					}
				case c.gone:
					return nil, config.LevelSigned
				case c.signed:
					return host, config.LevelSigned
				case c.cfg != nil:
					return other(host, c.cfg), config.LevelChat
				}
				return host, config.LevelChat
			}
			f.r.BadChannels = func(*config.Listener) map[string]error {
				if c.bad && looks > 1 {
					return map[string]error{"telegram": errors.New("another SHA-256")}
				}
				return nil
			}
			f.tap(q.Code, "apply", owner)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.runFn = func(context.Context, []string) error { cancel(); return nil }
			res := f.run(ctx)
			if st := f.state(); res != ResRefused || len(f.commands()) != 0 || st.Marker != nil || !st.RebootAt.IsZero() || st.Question != nil {
				t.Fatalf("want a refusal: %s, %v, %+v", res, f.commands(), st)
			}
			// The owner hears why, on the channel of the tap.
			if ms := f.out(); len(ms) != 1 || !has(ms[0], "Not rebooted", c.want, "Fix: ") {
				t.Fatalf("want the reason %q: %+v", c.want, ms)
			}
		})
	}
}

// TestRebootWaitsForTheUpdates: while the lock of the updates is not to be
// had, nothing is taken and nothing is lost: the tap counts at the next
// start.
func TestRebootWaitsForTheUpdates(t *testing.T) {
	f := newFix(t)
	q := f.ask(owner)
	l := f.hold()
	f.tap(q.Code, "apply", owner)
	f.request(owner)
	_, err := f.r.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "nothing was rebooted") || !strings.Contains(err.Error(), "Fix: ") {
		t.Fatalf("want an error with the fix: %v", err)
	}
	if len(f.commands()) != 0 || f.state().Question == nil || !f.sp.HasInbox() {
		t.Fatal("something was taken, or the host rebooted")
	}
	_ = l.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.runFn = func(context.Context, []string) error { cancel(); return nil }
	if res := f.run(ctx); res != ResRebooting || len(f.commands()) != 1 {
		t.Fatalf("the tap was lost: %s", res)
	}
}

// TestRebootStoppedBeforeTheRights: a start that is stopped before it has
// the lock of the updates takes no tap: the tap counts at the next start.
func TestRebootStoppedBeforeTheRights(t *testing.T) {
	f := newFix(t)
	q := f.ask(owner)
	f.tap(q.Code, "apply", owner)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.r.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("want stopped: %v", err)
	}
	if len(f.commands()) != 0 || f.state().Question == nil || !f.sp.HasInbox() {
		t.Fatal("the tap was used up, or the host rebooted")
	}
}

// TestRebootCommandOfTheQuestion: only the command that the question showed
// runs. A question of 0.19.2 holds no command: the one of now runs.
func TestRebootCommandOfTheQuestion(t *testing.T) {
	now := []string{"/usr/sbin/shutdown", "-r", "now"}
	for what, old := range map[string]bool{"a question with its command": false, "a question of 0.19.2": true} {
		t.Run(what, func(t *testing.T) {
			f := newFix(t)
			q := f.ask(owner)
			if !has(q, message.Code(strings.Join(Argv(f.r.Cfg), " "))) {
				t.Fatalf("the question shows the command: %s", q.Text)
			}
			if old {
				st := f.state()
				st.Question.Command = nil
				if err := f.r.save(st); err != nil {
					t.Fatal(err)
				}
				b, err := os.ReadFile(f.r.stateFile())
				if err != nil || strings.Contains(string(b), `"command"`) {
					t.Fatalf("0.19.2 refuses the key command: %v, %s", err, b)
				}
			}
			// A config change that is kept, between the question and the tap.
			f.r.Cfg = other(f.r.Cfg, func(c *config.Listener) { c.Reboot.Command = now })
			f.tap(q.Code, "apply", owner)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.runFn = func(context.Context, []string) error { cancel(); return nil }
			res, ran := f.run(ctx), f.commands()
			if old {
				if res != ResRebooting || len(ran) != 1 || !slices.Equal(ran[0], now) {
					t.Fatalf("got %s, %v", res, ran)
				}
				return
			}
			if st := f.state(); res != ResRefused || len(ran) != 0 || st.Marker != nil || !st.RebootAt.IsZero() || st.Question != nil {
				t.Fatalf("want a refusal: %s, %v, %+v", res, ran, st)
			}
			if ms := f.out(); len(ms) != 1 || !has(ms[0], "Not rebooted", "is not the one that the question showed", "Send /reboot again") {
				t.Fatalf("the reply: %+v", ms)
			}
		})
	}
}
