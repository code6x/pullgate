package reboot

import (
	"bytes"
	"context"
	"errors"
	"html"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/bootstrap"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/spool"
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

// onWarn is a log that calls the function at each warning.
type onWarn func()

func (onWarn) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelWarn }
func (w onWarn) Handle(context.Context, slog.Record) error  { w(); return nil }
func (w onWarn) WithAttrs([]slog.Attr) slog.Handler         { return w }
func (w onWarn) WithGroup(string) slog.Handler              { return w }

// TestRebootReplacedProgram: an update put a new pullgate in place and holds the
// lock of the updates. A request starts the new one, which waits. The update
// goes back to the old one. The new one, not installed any more, takes and
// writes nothing: the old one finds the request, the tap, and a state that it
// can read.
func TestRebootReplacedProgram(t *testing.T) {
	f := newFix(t)
	f.r.LockWait = 10 * time.Second
	q := f.ask(owner)
	before, err := os.ReadFile(f.r.stateFile())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "pullgate")
	program := func() *bootstrap.Setup { // starts the installed one
		fi, err := os.Stat(bin)
		if err != nil {
			t.Fatal(err)
		}
		return &bootstrap.Setup{Binary: bin, Self: fi, WasInstalled: true, Command: "systemctl start pullgate-reboot.service"}
	}
	for _, n := range []string{bin, bin + ".old"} {
		if err := os.WriteFile(n, []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.tap(q.Code, "apply", owner)
	f.request(owner)
	log, l := f.r.Log, f.hold()
	f.r.Still = program().CheckNoUpdate
	f.r.Log = slog.New(onWarn(func() { // it waits
		if err := os.Rename(bin+".old", bin); err != nil {
			t.Error(err)
		}
		_ = l.Close()
	}))
	res, err := f.r.Run(context.Background())
	if res != "" || err == nil || !strings.Contains(err.Error(), "an update replaced") || !strings.Contains(err.Error(), "Fix: ") {
		t.Errorf("want an error with the fix: %q, %v", res, err)
	}
	after, err := os.ReadFile(f.r.stateFile())
	if err != nil || !bytes.Equal(before, after) || len(f.commands()) != 0 || len(f.out()) != 0 || !f.sp.HasInbox() || !f.sp.HasCheck() {
		t.Fatalf("something was taken, written or rebooted: %v, %v\n%s", err, f.commands(), after)
	}
	f.r.Log, f.r.Still = log, program().CheckNoUpdate
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.runFn = func(context.Context, []string) error { cancel(); return nil }
	if res := f.run(ctx); res != ResRebooting || len(f.commands()) != 1 {
		t.Fatalf("the tap was lost: %s", res)
	}
}

// TestRebootReplacedAtTheStart: the update goes back to the old program after
// the process of the new one started, and before that looks at its own file. It
// takes and writes nothing (code6x/pullgate#290). Nor does a program that cannot
// tell which file it is.
func TestRebootReplacedAtTheStart(t *testing.T) {
	for name, known := range map[string]bool{"replaced": true, "it cannot tell": false} {
		t.Run(name, func(t *testing.T) {
			f := newFix(t)
			q := f.ask(owner)
			before, err := os.ReadFile(f.r.stateFile())
			if err != nil {
				t.Fatal(err)
			}
			bin := filepath.Join(t.TempDir(), "pullgate")
			for _, n := range []string{bin, bin + ".old"} {
				if err := os.WriteFile(n, []byte(n), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			s := &bootstrap.Setup{Binary: bin, Command: "systemctl start pullgate-reboot.service"}
			if known {
				if s.Self, err = os.Stat(bin); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Rename(bin+".old", bin); err != nil {
				t.Fatal(err)
			}
			if known {
				s.NoteStart(bin, "")
			} else {
				s.NoteStart("pullgate", "")
			}
			f.tap(q.Code, "apply", owner)
			f.request(owner)
			f.r.Still = s.CheckNoUpdate
			if res, err := f.r.Run(context.Background()); res != "" || err == nil || !strings.Contains(err.Error(), "Fix: ") {
				t.Errorf("want an error with the fix: %q, %v", res, err)
			}
			after, err := os.ReadFile(f.r.stateFile())
			if err != nil || !bytes.Equal(before, after) || len(f.commands()) != 0 || len(f.out()) != 0 || !f.sp.HasInbox() || !f.sp.HasCheck() {
				t.Fatalf("something was taken, written or rebooted: %v, %v\n%s", err, f.commands(), after)
			}
		})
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
// runs. A question of 0.19.2 does not say which one that was, so its tap runs
// nothing; its Cancel works.
func TestRebootCommandOfTheQuestion(t *testing.T) {
	other := func(c *config.Listener) *config.Listener {
		return other(c, func(c *config.Listener) { c.Reboot.Command = []string{"/usr/sbin/shutdown", "-r", "now"} })
	}
	same := func(c *config.Listener) *config.Listener { return c }
	for what, c := range map[string]struct {
		old    bool // a question of 0.19.2
		cfg    func(*config.Listener) *config.Listener
		action string
		want   []string
	}{
		"another command":                    {false, other, "apply", []string{"Not rebooted", "is not the one that the question showed", "Send <code>/reboot</code> again"}},
		"0.19.2, another command":            {true, other, "apply", []string{"Not rebooted", "an older pullgate", "Send <code>/reboot</code> again after 07:10 UTC"}},
		"0.19.2, the same command":           {true, same, "apply", []string{"Not rebooted", "an older pullgate", "Send <code>/reboot</code> again after 07:10 UTC"}},
		"0.19.2, another command and Cancel": {true, other, "skip", []string{"Cancelled by <b>owner</b>", "Nothing was rebooted"}},
	} {
		t.Run(what, func(t *testing.T) {
			f := newFix(t)
			q := f.ask(owner)
			if c.old {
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
			f.r.Cfg = c.cfg(f.r.Cfg)
			f.tap(q.Code, c.action, owner)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.runFn = func(context.Context, []string) error { cancel(); return nil }
			want := ResRefused
			if c.action == "skip" {
				want = ResCancelled
			}
			res, ran := f.run(ctx), f.commands()
			if st := f.state(); res != want || len(ran) != 0 || st.Marker != nil || !st.RebootAt.IsZero() || st.Question != nil {
				t.Fatalf("want %s: %s, %v, %+v", want, res, ran, st)
			}
			if ms := f.out(); len(ms) != 1 || !has(ms[0], c.want...) {
				t.Fatalf("the reply: %+v", ms)
			}
		})
	}
}

// TestRebootShowsTheWholeCommand: the question shows every argument, whole, and
// where one ends. When the command does not fit in one message, nothing is
// asked, and the owner hears why.
func TestRebootShowsTheWholeCommand(t *testing.T) {
	end := strings.Repeat("a", 400) + ";evil"
	for what, c := range map[string]struct {
		argv []string
		want string // "": it is refused
	}{
		"a plain one":   {[]string{"/usr/sbin/shutdown", "-r", "+1"}, "/usr/sbin/shutdown -r +1"},
		"a long one":    {[]string{"/usr/bin/env", "X=" + end, "reboot"}, "/usr/bin/env &#34;X=" + end + "&#34; reboot"},
		"a space":       {[]string{"/usr/bin/sh", "-c", "reboot now", "", "a b"}, "/usr/bin/sh -c &#34;reboot now&#34; &#34;&#34; &#34;a b&#34;"},
		"not seen":      {[]string{"/usr/bin/echo", "a\u202eb\nc", "<b>"}, `/usr/bin/echo &#34;a\u202eb\nc&#34; &#34;&lt;b&gt;&#34;`},
		"far too long":  {[]string{"/usr/bin/env", strings.Repeat("a", 5000)}, ""},
		"many of them":  {append([]string{"/usr/bin/env"}, slices.Repeat([]string{"x"}, 2000)...), ""},
		"long escaped":  {[]string{"/usr/bin/env", strings.Repeat("&", 1000)}, ""},
		"most of a fit": {[]string{"/usr/bin/env", strings.Repeat("a", 3000)}, "/usr/bin/env " + strings.Repeat("a", 3000)},
	} {
		t.Run(what, func(t *testing.T) {
			f := newFix(t)
			f.r.Cfg.Reboot.Command = c.argv
			f.request(owner)
			res, ms := f.run(context.Background()), f.out()
			if len(ms) != 1 || message.Len(ms[0].Text) > 4000 {
				t.Fatalf("%s, %+v", res, ms)
			}
			if c.want == "" {
				st := f.state()
				if res != ResRefused || ms[0].Kind != spool.KindNotice || st.Question != nil || !st.AskedAt.IsZero() ||
					!has(ms[0], "<code>/reboot</code> is not asked", "does not fit in one message", "Nothing was rebooted", "Fix: ", "reboot.command") {
					t.Fatalf("%s, %+v, %+v", res, ms[0], st)
				}
				return
			}
			if res != ResAsked || !has(ms[0], "then reboots with <code>"+c.want+"</code>. ") {
				t.Fatalf("%s: %s", res, ms[0].Text)
			}
			if !strings.Contains(f.r.Status(f.state()), "command: "+html.UnescapeString(c.want)+"\n") {
				t.Errorf("status:\n%s", f.r.Status(f.state()))
			}
			// A reply about the command fits too, and shows no half of it.
			f.runFn = func(context.Context, []string) error { return errors.New(strings.Repeat("no ", 400)) }
			f.tap(ms[0].Code, "apply", owner)
			if res := f.run(context.Background()); res != ResFailed {
				t.Fatal(res)
			}
			ms = f.out()
			if r := ms[len(ms)-1]; message.Len(r.Text) > 4000 || !has(r, "The reboot command failed") || strings.Contains(strings.SplitAfter(r.Text, "Fix: ")[1], "…") {
				t.Errorf("the reply: %s", r.Text)
			}
		})
	}
}
