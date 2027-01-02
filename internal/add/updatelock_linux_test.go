package add

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/bootstrap"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/state"
)

// hostConfig is the listener.toml of a fix: a config apply writes it, and
// may put the old one back, while pullgate add runs.
type hostConfig struct {
	mu    sync.Mutex
	cfg   *config.Listener
	level string
}

func (h *hostConfig) set(c *config.Listener, level string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cfg, h.level = c, level
}

func (h *hostConfig) get() (*config.Listener, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cfg, h.level
}

// withUpdate is c with update = true for the helper.
func withUpdate(c *config.Listener) *config.Listener {
	n := *c
	n.Approvers = slices.Clone(c.Approvers)
	for i := range n.Approvers {
		n.Approvers[i].Update = true
	}
	return &n
}

// hold takes the lock of the updates, as the apply of a config instance
// holds it from its first write until doctor has looked at the host.
func (f *fix) hold() *os.File {
	f.t.Helper()
	d := filepath.Join(f.a.StateBase, state.UpdateLock)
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

// TestAddRightsOfAConfigThatGoesBack: a config apply wrote a
// listener.toml that gives the helper update = true, holds the lock of
// the updates while it looks at the host, and puts the old file back. A
// tap of the helper in that time adds nothing.
func TestAddRightsOfAConfigThatGoesBack(t *testing.T) {
	f := newFix(t)
	f.req(name+".toml", goodReq)
	q := f.ask()
	host := &hostConfig{}
	host.set(withUpdate(f.a.Cfg), config.LevelChat)
	old := f.a.Cfg
	f.a.Reload = host.get
	l := f.hold()
	f.tap(q.Code, "apply", helper)
	done := make(chan error, 1)
	go func() {
		_, err := f.a.Run(context.Background())
		done <- err
	}()
	select {
	case err := <-done:
		t.Errorf("pullgate add did not wait for the config apply (%v); bootstrap ran %d times", err, len(f.runs))
	case <-time.After(300 * time.Millisecond):
		host.set(old, config.LevelChat)
		_ = l.Close()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if len(f.runs) != 0 {
		t.Error("the tap of an approver without update = true added the instance")
	}
	if f.state().Question == nil {
		t.Error("the tap closed the question")
	}
}

// TestAddFromTheChatOfAConfigThatGoesBack: the opt-in [add] telegram of a
// config that goes back lets the chat ask for nothing.
func TestAddFromTheChatOfAConfigThatGoesBack(t *testing.T) {
	f := newFix(t)
	host, old := &hostConfig{}, *f.a.Cfg
	f.optIn()
	host.set(f.a.Cfg, config.LevelChat)
	f.a.Reload = host.get
	l := f.hold()
	f.fields(owner, goodReq)
	time.AfterFunc(300*time.Millisecond, func() {
		host.set(&old, config.LevelChat)
		_ = l.Close()
	})
	f.noTelegramAdd("a config that goes back", "[add] telegram")
}

// TestAddWaitsForTheUpdates: while the lock of the updates is not to be
// had, nothing is taken and nothing is lost: the tap counts at the next
// start, once.
func TestAddWaitsForTheUpdates(t *testing.T) {
	journal := func(f *fix) func() {
		p := state.ConfigJournalFile(f.a.StateBase)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		f.write(p, `{"instance": "host-config"}`)
		return func() { _ = os.Remove(p) }
	}
	for what, c := range map[string]struct {
		do   func(f *fix) func()
		want []string
	}{
		"the lock is held": {func(f *fix) func() {
			l := f.hold()
			return func() { _ = l.Close() }
		}, []string{"_update/lock", "systemctl status pullgate-update.service"}},
		"a config change was cut off": {journal, []string{"was cut off", "pullgate-apply@host-config.service"}},
		"a folder that others can write": {func(f *fix) func() {
			d := filepath.Join(f.a.StateBase, state.UpdateLock)
			if err := errors.Join(os.MkdirAll(d, 0o700), os.Chmod(d, 0o777)); err != nil {
				t.Fatal(err)
			}
			return func() { _ = os.Chmod(d, 0o700) }
		}, []string{"_update", "chmod 700"}},
		"the lock is a link": {func(f *fix) func() {
			_ = f.hold().Close()
			p := filepath.Join(f.a.StateBase, state.UpdateLock, "lock")
			if err := errors.Join(os.Remove(p), os.Symlink("/dev/null", p)); err != nil {
				t.Fatal(err)
			}
			return func() { _ = os.Remove(p) }
		}, []string{"open the lock", "not a link"}},
	} {
		t.Run(what, func(t *testing.T) {
			f := newFix(t)
			f.req(name+".toml", goodReq)
			q := f.ask()
			f.a.UpdateWait = 250 * time.Millisecond
			free := c.do(f)
			f.tap(q.Code, "apply", owner)
			f.slash(owner)
			_, err := f.a.Run(context.Background())
			if err == nil || !strings.Contains(err.Error(), "Nothing was added") || !strings.Contains(err.Error(), "Fix: ") {
				t.Fatalf("want an error with the fix: %v", err)
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("%q is not in: %v", w, err)
				}
			}
			if len(f.runs) != 0 || f.state().Question == nil || !f.sp.HasInbox() || !exists(filepath.Join(f.sp.CheckDir(), "request")) {
				t.Fatal("something was taken, or bootstrap ran")
			}
			free()
			if res := f.run(); res != ResAdded || len(f.runs) != 1 {
				t.Fatalf("the tap was lost: %s, %d runs", res, len(f.runs))
			}
		})
	}
}

// TestAddStoppedBeforeTheRights: a start that is stopped before it has the
// lock of the updates takes no tap: the tap counts at the next start.
func TestAddStoppedBeforeTheRights(t *testing.T) {
	f := newFix(t)
	f.req(name+".toml", goodReq)
	q := f.ask()
	f.tap(q.Code, "apply", owner)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.a.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("want stopped: %v", err)
	}
	if f.state().Question == nil || !f.sp.HasInbox() {
		t.Fatal("the tap was used up")
	}
}

// TestAddRightsChangeAfterTheTap: root looks again who may approve right
// before the first write, for an add and for a replace.
func TestAddRightsChangeAfterTheTap(t *testing.T) {
	cases := map[string]struct {
		cfg  func(c config.Listener) *config.Listener // the config at the second look
		lvl  string
		bad  bool // the plugin of the channel is refused
		chat bool // the request came from the chat
		want string
	}{
		"the approver lost update = true": {cfg: func(c config.Listener) *config.Listener {
			c.Approvers = slices.Clone(c.Approvers)
			c.Approvers[0].Update = false
			return &c
		}, want: "update = true"},
		"the approver is gone": {cfg: func(c config.Listener) *config.Listener {
			c.Approvers = c.Approvers[1:]
			return &c
		}, want: "update = true"},
		"listener.toml cannot be read": {cfg: func(config.Listener) *config.Listener { return nil }, want: "no approvers are loaded"},
		"the level is signed":          {lvl: config.LevelSigned, want: "passkey"},
		"the channel is refused":       {bad: true, want: "the plugin of the channel telegram is refused"},
		"the opt-in went off": {chat: true, cfg: func(c config.Listener) *config.Listener {
			c.Add = config.Add{}
			return &c
		}, want: "[add] telegram is off"},
		"the project is not allowed any more": {chat: true, cfg: func(c config.Listener) *config.Listener {
			c.Add.TelegramAllow = nil
			return &c
		}, want: "telegram_allow"},
	}
	for what, c := range cases {
		for _, replace := range []bool{false, true} {
			if replace && c.chat {
				continue // the chat never asks for a replace
			}
			t.Run(fmt.Sprintf("%s, replace %v", what, replace), func(t *testing.T) {
				f := newFix(t)
				if replace {
					f = newReplaceFix(t)
				}
				if c.chat {
					f.optIn()
					f.fields(owner, goodReq)
				} else if !replace {
					f.req(name+".toml", goodReq)
				}
				q := f.ask()
				looks := 0
				host := f.a.Cfg
				f.a.Reload = func() (*config.Listener, string) {
					if looks++; looks == 1 || c.cfg == nil {
						return host, map[bool]string{true: config.LevelChat, false: cmp.Or(c.lvl, config.LevelChat)}[looks == 1]
					}
					return c.cfg(*host), config.LevelChat
				}
				f.a.BadChannels = func(*config.Listener) map[string]error {
					if c.bad && looks > 1 {
						return map[string]error{"telegram": errors.New("another SHA-256")}
					}
					return nil
				}
				f.tap(q.Code, "apply", owner)
				want, mark := ResFailed, "❌"
				if c.chat {
					want, mark = ResRefused, "Not added"
				}
				if res := f.run(); res != want || looks != 2 {
					t.Fatalf("want %s after two looks: %s, %d looks", want, res, looks)
				}
				if c.chat && (exists(filepath.Join(f.a.TelegramDir(), name+".toml")) || exists(filepath.Join(f.etc, name+".key")) || len(f.state().Failed) != 0) {
					t.Error("the request from the chat and its key must go")
				}
				if len(f.runs) != 0 {
					t.Fatal("bootstrap wrote something")
				}
				// The owner hears why, on the channels of the tap.
				if ms := f.out(); len(ms) != 1 || !has(ms[0], mark, c.want, "nothing was written", "Fix: ") {
					t.Fatalf("want the reason %q: %+v", c.want, ms)
				}
			})
		}
	}
}

// TestAddAfterAnUpdate: an update replaced the installed pullgate while
// pullgate add waited. The old version takes nothing, and the new one adds
// the instance with the same tap. When the update came after the tap was
// read, the old one writes nothing.
func TestAddAfterAnUpdate(t *testing.T) {
	bin := func(f *fix) (update func()) {
		p := filepath.Join(f.dir, "bin", "pullgate")
		f.write(p, "old")
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		f.a.Bootstrap.Setup = &bootstrap.Setup{Binary: p, Self: fi}
		return func() {
			f.write(p+".new", "new")
			if err := os.Rename(p+".new", p); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Run("while it waits", func(t *testing.T) {
		f := newFix(t)
		f.req(name+".toml", goodReq)
		q := f.ask()
		update := bin(f)
		l := f.hold()
		f.tap(q.Code, "apply", owner)
		time.AfterFunc(300*time.Millisecond, func() {
			update()
			_ = l.Close()
		})
		if res := f.run(); res != ResOld || len(f.runs) != 0 || f.state().Question == nil || !f.sp.HasInbox() {
			t.Fatalf("the old version took the tap: %s, %d runs", res, len(f.runs))
		}
		bin(f) // the next start runs the new file
		if res := f.run(); res != ResAdded {
			t.Fatalf("the tap was lost: %s", res)
		}
	})
	// Another file took its name before it looked at itself for the first
	// time (code6x/pullgate#290).
	t.Run("at the start", func(t *testing.T) {
		f := newFix(t)
		f.req(name+".toml", goodReq)
		q := f.ask()
		update := bin(f)
		update()
		f.a.Bootstrap.Setup.NoteStart(f.a.Bootstrap.Setup.Binary, "")
		f.tap(q.Code, "apply", owner)
		if res := f.run(); res != ResOld || len(f.runs) != 0 || f.state().Question == nil || !f.sp.HasInbox() {
			t.Fatalf("the old version took the tap: %s, %d runs", res, len(f.runs))
		}
		bin(f)
		if res := f.run(); res != ResAdded {
			t.Fatalf("the tap was lost: %s", res)
		}
	})
	t.Run("it cannot tell which program it is", func(t *testing.T) {
		f := newFix(t)
		f.req(name+".toml", goodReq)
		q := f.ask()
		bin(f)
		f.a.Bootstrap.Setup.Self = nil
		f.tap(q.Code, "apply", owner)
		res, err := f.a.Run(context.Background())
		if res != "" || err == nil || !strings.Contains(err.Error(), "Fix: ") || len(f.runs) != 0 || f.state().Question == nil || !f.sp.HasInbox() {
			t.Fatalf("it took the tap: %q, %v, %d runs", res, err, len(f.runs))
		}
	})
	t.Run("after the tap was read", func(t *testing.T) {
		f := newFix(t)
		f.req(name+".toml", goodReq)
		q := f.ask()
		update, looks := bin(f), 0
		host := f.a.Cfg
		f.a.Reload = func() (*config.Listener, string) {
			if looks++; looks == 1 {
				update()
			}
			return host, config.LevelChat
		}
		f.tap(q.Code, "apply", owner)
		if res := f.run(); res != ResFailed || len(f.runs) != 0 {
			t.Fatalf("the old version added the instance: %s, %d runs", res, len(f.runs))
		}
		if ms := f.out(); len(ms) != 1 || !has(ms[0], "the old version", "nothing was written", "Fix: ") {
			t.Fatalf("want the reason: %+v", ms)
		}
	})
}
