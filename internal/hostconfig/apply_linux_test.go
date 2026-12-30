package hostconfig

import (
	"context"
	"errors"
	"html"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/owned"
	"github.com/code6x/pullgate/internal/state"
)

// change edits an instance and the shared file, and approves.
func (h *host) change() {
	h.t.Helper()
	h.edit("config-repo.toml", `branch = "main"`, `branch = "next"`)
	h.edit("config-repo.known_hosts", "", "git2.example.com "+strings.Join(strings.Fields(string(h.files["config-repo.known_hosts"]))[1:3], " ")+"\n")
	h.edit("listener.toml", "reboot = true", "reboot = false")
	h.approve()
}

func (h *host) instance(n string) state.Dir { return state.Dir{Path: filepath.Join(h.State, n)} }

// question gives an instance an open question, an approval that waits and
// a commit that is done.
func (h *host) question(n string) {
	h.t.Helper()
	d := h.instance(n)
	if err := d.Ensure(); err != nil {
		h.t.Fatal(err)
	}
	other := strings.Repeat("b", 40)
	err := d.Save(&state.State{Version: 1, Questions: []state.Question{{SHA: sha, Code: "c", Expires: h.Now}},
		Marks: map[string]*state.Mark{sha: {Mark: state.MarkAsked}, other: {Mark: state.MarkCheckFailed}}})
	if err == nil {
		err = os.WriteFile(d.AutoFile(), []byte("x"), 0o600)
	}
	if err != nil {
		h.t.Fatal(err)
	}
}

func TestApply(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.change()
	h.question("config-repo")
	report := filepath.Join(h.State, "report")
	if err := os.WriteFile(report, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.env["PULLGATE_REPORT_FILE"] = report
	var after map[string]string
	h.doctor = func(b map[string]string) []string {
		if b != nil {
			after = b
			if h.read("config-repo.toml") != string(h.files["config-repo.toml"]) {
				t.Error("doctor ran before the files were there")
			}
			if old, _ := owned.Load(h.State, h.UID); old["config-repo.known_hosts"] == b["config-repo.known_hosts"] {
				t.Error("the baseline was saved before doctor passed")
			}
		}
		return []string{"a problem that was there before"}
	}
	if n := h.cmd().Apply(context.Background()); n != ExitOK {
		t.Fatalf("exit %d\n%s", n, h.out.String())
	}
	for _, n := range []string{"config-repo.toml", "config-repo.known_hosts", "listener.toml"} {
		if h.read(n) != string(h.files[n]) {
			t.Errorf("%s was not written", n)
		}
		if fi, err := os.Stat(filepath.Join(h.Etc, n)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", n, fi.Mode(), err)
		}
	}
	// The recipe file of the folder is no file of the host.
	if h.read("example-app.recipe.toml") != "(none)" {
		t.Error("example-app.recipe.toml was written")
	}
	if want := []string{"is-active pullgate-listen.service", "restart pullgate-listen.service", "is-active pullgate-listen.service"}; !slices.Equal(h.calls, want) {
		t.Errorf("systemctl: %q", h.calls)
	}
	got, err := owned.Load(h.State, h.UID)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range h.baseline() {
		if got[k] != v || after[k] != v {
			t.Errorf("baseline %s: %q, doctor saw %q, want %q", k, got[k], after[k], v)
		}
	}
	st, err := h.instance("config-repo").Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(h.instance("config-repo").AutoFile()); len(st.Questions) != 0 || st.Marks[sha] != nil || len(st.Marks) != 1 || err == nil {
		t.Errorf("the open question is still there: %+v %v", st, err)
	}
	if b, _ := os.ReadFile(report); !strings.Contains(string(b), "Wrote config-repo.known_hosts, config-repo.toml, listener.toml") {
		t.Errorf("report: %s", b)
	}
	// The change is done only after health: until then nobody else changes the
	// config, and the old files can come back.
	up := state.Dir{Path: filepath.Join(h.State, state.UpdateLock)}
	if f, err := up.Lock(false); err == nil {
		_ = f.Close()
		t.Error("the lock of the updates is free before health")
	}
	for range 2 {
		if n := h.cmd().Health(context.Background()); n != ExitOK {
			t.Errorf("health: exit %d\n%s", n, h.out.String())
		}
		if n, err := state.ConfigJournal(h.State); n != "" || err != nil {
			t.Errorf("a journal is left: %q %v", n, err)
		}
	}
	h.write("config-repo.toml", []byte(strings.Replace(h.read("config-repo.toml"), "next", "other", 1)))
	if n := h.cmd().Health(context.Background()); n != ExitFailed {
		t.Error("health passed for another config")
	}
	h.doctor = nil
	// A change of one instance restarts nothing.
	h.calls = nil
	h.approve()
	if n := h.cmd().Apply(context.Background()); n != ExitOK || len(h.calls) != 0 {
		t.Errorf("exit %d, systemctl %q", n, h.calls)
	}
}

// After a failed health check, a unit that does not start, or a file that
// somebody changed, the old files and the old baseline are back.
func TestRollback(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		set   func(h *host)
		want  string
		calls int
	}{
		"doctor": {func(h *host) {
			h.doctor = func(b map[string]string) []string {
				if b == nil {
					return []string{"old"}
				}
				return []string{"old", "new"}
			}
		}, "1 new problem(s) with the new config: new", 4},
		"restart":    {func(h *host) { h.scFail = "restart pullgate-listen.service" }, "systemctl restart", 2},
		"not active": {func(h *host) { h.step = func(n string) { h.failAt(n, "restart", "is-active pullgate-listen.service") } }, "does not run after its restart", 4},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			h.change()
			old := h.snapshot()
			c.set(h)
			cmd := h.cmd()
			fail := cmd.Systemctl
			failed := false
			cmd.Systemctl = func(ctx context.Context, args ...string) (string, error) {
				if failed { // the old config works again
					h.scFail = ""
				}
				out, err := fail(ctx, args...)
				failed = failed || err != nil
				return out, err
			}
			if n := cmd.Apply(context.Background()); n != ExitFailed || !strings.Contains(h.out.String(), c.want) {
				t.Fatalf("exit %d\n%s", n, h.out.String())
			}
			h.same(old)
			if strings.Contains(h.out.String(), "NOT WHOLE") || !slices.Contains(h.calls, "restart pullgate-listen.service") {
				t.Fatalf("%q\n%s", h.calls, h.out.String())
			}
		})
	}
}

func (h *host) failAt(step, at, call string) {
	if step == at {
		h.scFail = call
	}
}

// A unit that never starts again: the old files are back all the same, and
// no journal stops the other instances.
func TestUnitStaysDown(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.change()
	old := h.snapshot()
	h.scFail = "restart pullgate-listen.service"
	if n := h.cmd().Apply(context.Background()); n != ExitFailed || !strings.Contains(h.out.String(), "the old files are back, but a unit did not start again") {
		t.Fatalf("exit %d\n%s", n, h.out.String())
	}
	h.same(old)
}

// The report of Telegram is short: it names the unit that is down
// now, not the one that made the change fail.
func TestReportNamesTheUnitThatIsDown(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.change()
	report := filepath.Join(h.State, "report")
	if err := os.WriteFile(report, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.env["PULLGATE_REPORT_FILE"] = report
	h.doctor = func(b map[string]string) []string {
		if b == nil {
			return nil
		}
		h.scFail = "restart pullgate-listen.service" // only in the restore
		return []string{strings.Repeat("a long problem ", 40)}
	}
	if n := h.cmd().Apply(context.Background()); n != ExitFailed {
		t.Fatalf("exit %d\n%s", n, h.out.String())
	}
	b, err := os.ReadFile(report)
	if err != nil || !strings.Contains(string(b), "systemctl restart pullgate-listen.service") {
		t.Fatalf("report: %s %v", b, err)
	}
	if err := restart(context.Background(), func(context.Context, ...string) (string, error) {
		return "", errors.New("exit 1")
	}, []string{"a", "b"}); err == nil || strings.Contains(err.Error(), "\n") {
		t.Fatalf("more than one line: %v", err)
	}
}

// A stop while the units are looked at: every answer is unclear then, so a
// restore would start units that root stopped. Nothing is changed.
func TestStopWhileLookingAtUnits(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.change()
	old := h.snapshot()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	c := h.cmd()
	sc := c.Systemctl
	c.Systemctl = func(ctx context.Context, args ...string) (string, error) {
		stop()
		if args[0] == "is-active" { // as doctor.Systemctl answers after a stop
			return "no answer", context.Canceled
		}
		return sc(ctx, args...)
	}
	if n := c.Apply(ctx); n != ExitFailed {
		t.Fatalf("exit %d\n%s", n, h.out.String())
	}
	h.same(old)
	for _, l := range h.calls {
		if strings.HasPrefix(l, "restart") {
			t.Errorf("a unit was started: %q", h.calls)
		}
	}
	if n, _ := state.ConfigJournal(h.State); n != "" {
		t.Error("a journal is there")
	}
}

// A restore that cannot end says so first, and keeps the journal.
func TestRestoreFails(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.change()
	report := filepath.Join(h.State, "report")
	if err := os.WriteFile(report, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.env["PULLGATE_REPORT_FILE"] = report
	h.doctor = func(b map[string]string) []string {
		if b == nil {
			return nil
		}
		// From now on nobody can read this file: the restore stops there.
		if err := os.Chmod(filepath.Join(h.Etc, "config-repo.toml"), 0o666); err != nil {
			t.Error(err)
		}
		return []string{strings.Repeat("a long problem ", 40)}
	}
	if n := h.cmd().Apply(context.Background()); n != ExitFailed {
		t.Fatalf("exit %d\n%s", n, h.out.String())
	}
	b, err := os.ReadFile(report)
	if err != nil || !strings.HasPrefix(string(b), "⚠ The old config is NOT whole") || strings.Contains(string(b), "is in place") {
		t.Fatalf("report: %s %v", b, err)
	}
	if n, _ := state.ConfigJournal(h.State); n != own {
		t.Fatal("the journal is gone")
	}
	if err := os.Chmod(filepath.Join(h.Etc, "config-repo.toml"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Restore(context.Background(), h.Host, h.cmd().Systemctl, h.cmd().say); err != nil {
		t.Fatal(err)
	}
	if h.read("config-repo.toml") == string(h.files["config-repo.toml"]) {
		t.Fatal("the new file is still there")
	}
}

// restart tries every unit, and only a unit that is known to be down is
// left alone.
func TestUnits(t *testing.T) {
	t.Parallel()
	var calls []string
	state := map[string]string{"a": "failed", "b": "inactive", "c": "activating", "d": "", "e": "active"}
	sc := func(_ context.Context, args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[1] == "e" {
			return "active", nil
		}
		return state[args[1]], errors.New("exit 3")
	}
	units := activeUnits(context.Background(), sc, []string{"a", "b", "c", "d", "e"}, func(string, ...any) {})
	if !slices.Equal(units, []string{"c", "d", "e"}) {
		t.Fatalf("%q", units)
	}
	calls = nil
	err := restart(context.Background(), sc, units)
	if err == nil || !strings.Contains(err.Error(), "restart c") || !strings.Contains(err.Error(), "restart d") {
		t.Fatalf("got %v", err)
	}
	if !slices.Equal(calls, []string{"restart c", "restart d", "restart e", "is-active e"}) {
		t.Fatalf("%q", calls)
	}
}

// A unit that did not run before is no reason to refuse a change.
func TestUnitWasDownBefore(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.change()
	h.scFail = "is-active pullgate-listen.service"
	if n := h.cmd().Apply(context.Background()); n != ExitOK || slices.Contains(h.calls, "restart pullgate-listen.service") {
		t.Fatalf("exit %d %q\n%s", n, h.calls, h.out.String())
	}
}

// An open question of a drift: the next drift run sends its button again.
func TestDropsTheDriftQuestion(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.change()
	d := h.instance("config-repo")
	err := errors.Join(d.Ensure(), d.Save(&state.State{Version: 1, Applied: sha, Questions: []state.Question{{SHA: sha, Code: "c", Reapply: true}}}), d.SaveDrift(&state.Drift{SentHash: "x", SentApplied: sha}))
	if err != nil {
		t.Fatal(err)
	}
	if n := h.cmd().Apply(context.Background()); n != ExitOK {
		t.Fatalf("exit %d\n%s", n, h.out.String())
	}
	if rec, err := d.LoadDrift(); err != nil || rec.SentHash != "" || rec.SentApplied != "" {
		t.Fatalf("%+v %v", rec, err)
	}
}

type stop struct{ at string }

// A reboot or a kill at any step: Restore puts the old files back, and
// until then nobody can take the lock of the updates.
func TestRestoreAfterACut(t *testing.T) {
	t.Parallel()
	steps := []string{"doctor before", "journal", "write config-repo.known_hosts", "write config-repo.toml", "write listener.toml", "restart", "doctor", "baseline", "done"}
	for i, at := range steps {
		t.Run(at, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			h.change()
			old := h.snapshot()
			var seen []string
			h.step = func(n string) {
				seen = append(seen, n)
				if n == at {
					panic(stop{n})
				}
			}
			func() {
				defer func() {
					if r := recover(); r != (stop{at}) {
						t.Fatalf("got %v", r)
					}
				}()
				h.cmd().Apply(context.Background())
			}()
			if !slices.Equal(seen, steps[:i+1]) {
				t.Fatalf("steps %q", seen)
			}
			up := state.Dir{Path: filepath.Join(h.State, state.UpdateLock)}
			n, err := state.ConfigJournal(h.State)
			if err != nil || (n != "") != (i >= 2) {
				t.Fatalf("journal %q %v", n, err)
			}
			f, err := up.Lock(false)
			if err == nil {
				_ = f.Close()
			}
			if (err != nil) != (i >= 2) {
				t.Fatalf("the lock of the updates: %v", err)
			}
			h.step = nil
			if i >= 2 {
				if at == "write config-repo.toml" {
					if n := h.cmd().Health(context.Background()); n != ExitFailed {
						t.Fatal("health passed for a half change")
					}
				}
				if n := h.cmd().Apply(context.Background()); n != ExitFailed || !strings.Contains(h.out.String(), "was cut off") {
					t.Fatalf("an apply on top: exit %d\n%s", n, h.out.String())
				}
			}
			h.calls = nil
			for range 2 { // the second one has nothing to do
				if err := Restore(context.Background(), h.Host, h.cmd().Systemctl, h.cmd().say); err != nil {
					t.Fatal(err)
				}
				h.same(old)
			}
			if want := 0; i >= 2 {
				want = 2
				if len(h.calls) != want {
					t.Fatalf("systemctl %q", h.calls)
				}
			}
			if f, err = up.Lock(false); err != nil {
				t.Fatal(err)
			}
			_ = f.Close()
		})
	}
}

// Between the apply and its health the lock of the updates is busy, not
// broken: who waits for it goes on after health.
func TestLockWhileTheChangeIsAlive(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.change()
	d := h.instance(own)
	if err := d.Ensure(); err != nil {
		t.Fatal(err)
	}
	alive, err := d.Lock(false) // as pullgate apply holds it
	if err != nil {
		t.Fatal(err)
	}
	if n := h.cmd().Apply(context.Background()); n != ExitOK {
		t.Fatalf("exit %d\n%s", n, h.out.String())
	}
	up := state.Dir{Path: filepath.Join(h.State, state.UpdateLock)}
	if _, err := up.Lock(false); !errors.Is(err, state.ErrBusy) {
		t.Fatalf("got %v, want busy", err)
	}
	got := make(chan error)
	go func() {
		f, err := up.Lock(true)
		if err == nil {
			_ = f.Close()
		}
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("the lock was given before health: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if n := h.cmd().Health(context.Background()); n != ExitOK {
		t.Fatalf("health: exit %d\n%s", n, h.out.String())
	}
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	// The apply is dead, and its change is not done.
	h.change2()
	if n := h.cmd().Apply(context.Background()); n != ExitOK {
		t.Fatalf("exit %d\n%s", n, h.out.String())
	}
	_ = alive.Close()
	for _, wait := range []bool{false, true} {
		if _, err := up.Lock(wait); err == nil || errors.Is(err, state.ErrBusy) || !strings.Contains(err.Error(), "was cut off") {
			t.Fatalf("got %v", err)
		}
	}
}

// change2 is one more change, and its approval.
func (h *host) change2() {
	h.t.Helper()
	h.edit("config-repo.toml", `branch = "next"`, `branch = "later"`)
	h.approve()
}

// A stop or a failed health after a good apply: the old files, the old
// baseline and the old units come back.
func TestRestoreBeforeHealth(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.change()
	old := h.snapshot()
	if n := h.cmd().Apply(context.Background()); n != ExitOK {
		t.Fatalf("exit %d\n%s", n, h.out.String())
	}
	if h.read("config-repo.toml") != string(h.files["config-repo.toml"]) {
		t.Fatal("the new file is not there")
	}
	h.calls = nil
	if err := Restore(context.Background(), h.Host, h.cmd().Systemctl, h.cmd().say); err != nil {
		t.Fatal(err)
	}
	h.same(old)
	if !slices.Contains(h.calls, "restart pullgate-listen.service") {
		t.Fatalf("systemctl %q", h.calls)
	}
	if n := h.cmd().Health(context.Background()); n != ExitFailed {
		t.Fatal("health passed for the old config")
	}
}

// Restore keeps what somebody else wrote, and keeps a journal that it
// cannot read.
func TestRestoreCareful(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.change()
	h.step = func(n string) {
		if n == "restart" {
			panic(stop{n})
		}
	}
	func() {
		defer func() { _ = recover() }()
		h.cmd().Apply(context.Background())
	}()
	h.step = nil
	h.write("config-repo.toml", []byte("# by hand\n"))
	if err := Restore(context.Background(), h.Host, h.cmd().Systemctl, h.cmd().say); err != nil {
		t.Fatal(err)
	}
	if h.read("config-repo.toml") != "# by hand\n" || !strings.Contains(h.out.String(), "config-repo.toml was changed by somebody else") {
		t.Fatalf("%s\n%s", h.read("config-repo.toml"), h.out.String())
	}
	// A journal that is no journal: nothing is guessed.
	if err := os.WriteFile(state.ConfigJournalFile(h.State), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Restore(context.Background(), h.Host, h.cmd().Systemctl, h.cmd().say); err == nil {
		t.Fatal("no error for a broken journal")
	}
	if _, err := (state.Dir{Path: filepath.Join(h.State, state.UpdateLock)}).Lock(false); err == nil {
		t.Fatal("the lock was given with a broken journal")
	}
}

// Nothing is written when the host or the commit is not what the question
// showed, or when somebody works on it.
func TestApplyRefuses(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for name, c := range map[string]struct {
		set  func(h *host)
		want string
	}{
		"no token":           {func(h *host) { delete(h.env, "PULLGATE_CONFIG_SHA256") }, "not what the question showed"},
		"the host changed":   {func(h *host) { h.write("example-app.toml", []byte(h.read("example-app.toml")+"# x\n")) }, "not what the question showed"},
		"the commit changed": {func(h *host) { h.edit("config-repo.toml", `"next"`, `"evil"`); h.commit() }, "not what the question showed"},
		"a pairing that ended": {func(h *host) {
			h.edit("listener.toml", "", second)
			if err := SavePairing(h.Host, Pairing{Commit: sha, Channel: "telegram", ID: "987654321", At: h.Now}); err != nil {
				h.t.Fatal(err)
			}
			h.approve()
			h.Now = h.Now.Add(PairingTTL + 1)
		}, "One tap must not let a new account in"},
		"an apply that runs": {func(h *host) {
			d := h.instance("config-repo")
			if err := errors.Join(d.Ensure(), d.Save(&state.State{Version: 1, InProgress: &state.InProgress{SHA: sha}})); err != nil {
				h.t.Fatal(err)
			}
		}, "an apply of it is not done"},
		"a change that was cut off": {func(h *host) {
			p := state.ConfigJournalFile(h.State)
			if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, []byte(`{"instance": "host-config"}`), 0o600)); err != nil {
				h.t.Fatal(err)
			}
		}, "was cut off"},
		"a busy instance": {func(h *host) { h.hold(h.instance("example-app")) }, "--ask-again"},
		"an update":       {func(h *host) { h.hold(state.Dir{Path: filepath.Join(h.State, state.UpdateLock)}) }, "an update, a bootstrap, an add or a reboot"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			h.change()
			c.set(h)
			report := filepath.Join(h.State, "report")
			if err := os.WriteFile(report, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			h.env["PULLGATE_REPORT_FILE"] = report
			old := h.snapshot()
			if n := h.cmd().Apply(context.Background()); n != ExitFailed || !strings.Contains(h.out.String(), c.want) {
				t.Fatalf("exit %d\n%s", n, h.out.String())
			}
			if name == "a change that was cut off" { // its journal is for the restore
				if err := os.Remove(state.ConfigJournalFile(h.State)); err != nil {
					t.Fatal(err)
				}
			}
			h.same(old)
			// The owner reads the report, not the log of root.
			b, err := os.ReadFile(report)
			if msg := html.UnescapeString(message.Report(string(b), false)); err != nil || !strings.Contains(msg, c.want) || !strings.Contains(msg, "<code>Fix: ") {
				t.Errorf("the report says %q (%v), want %q and its fix", msg, err, c.want)
			}
			if len(h.calls) > 0 {
				t.Fatalf("systemctl %q", h.calls)
			}
		})
	}
	h := newHost(t)
	h.change()
	old := h.snapshot()
	if n := h.cmd().Apply(ctx); n != ExitFailed {
		t.Fatalf("stopped: exit %d", n)
	}
	h.same(old)
}

func (h *host) hold(d state.Dir) {
	h.t.Helper()
	if err := d.Ensure(); err != nil {
		h.t.Fatal(err)
	}
	f, err := d.Lock(false)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = f.Close() })
}

// Somebody changes a file between the journal and the write.
func TestChangedByHand(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.change()
	h.step = func(n string) {
		if n == "write listener.toml" {
			h.write("listener.toml", []byte("# by hand\n"))
		}
	}
	before := h.read("config-repo.toml")
	if n := h.cmd().Apply(context.Background()); n != ExitFailed || !strings.Contains(h.out.String(), "changed by somebody else just now") {
		t.Fatalf("exit %d\n%s", n, h.out.String())
	}
	if h.read("listener.toml") != "# by hand\n" || h.read("config-repo.toml") != before {
		t.Fatal("the file of the person was replaced, or the old one is not back")
	}
}

// Root edits the host while the apply waits for the locks or for doctor: the
// question did not show that, so nothing is applied, and the edit stays.
func TestEditWhileTheApplyWaits(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ step, file string }{
		"a file of the commit":              {"doctor before", "config-repo.toml"},
		"another file":                      {"doctor before", "example-app.toml"},
		"the config instance":               {"doctor before", own + ".toml"},
		"a file of the commit, late":        {"journal", "config-repo.toml"},
		"a file with its first write, late": {"write config-repo.known_hosts", "config-repo.toml"},
		"another file, after the writes":    {"restart", "example-app.toml"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			h.change()
			h.question("config-repo")
			byHand := h.read(c.file) + "# by hand\n"
			want := h.snapshot()
			h.step = func(n string) {
				if n == c.step {
					h.write(c.file, []byte(byHand))
				}
			}
			if n := h.cmd().Apply(context.Background()); n != ExitFailed {
				t.Fatalf("exit %d\n%s", n, h.out.String())
			}
			if got := h.read(c.file); got != byHand {
				t.Fatalf("the edit of root is gone:\n%s", got)
			}
			want[c.file] = strings.Replace(want[c.file], strings.TrimSuffix(byHand, "# by hand\n"), byHand, 1)
			h.same(want)
			if c.step != "doctor before" {
				return
			}
			// Seen before the first step that changes something.
			st, err := h.instance("config-repo").Load()
			if err != nil || len(st.Questions) != 1 || len(h.calls) != 0 || strings.Contains(h.out.String(), "Putting the old config back") {
				t.Fatalf("%+v %v, systemctl %q\n%s", st, err, h.calls, h.out.String())
			}
		})
	}
}

// Root edits a file when its new text is ready beside it: the edit stays,
// also in the restore.
func TestEditJustBeforeTheRename(t *testing.T) {
	t.Parallel()
	const byHand = "# by hand\n"
	t.Run("apply", func(t *testing.T) {
		t.Parallel()
		h := newHost(t)
		h.change()
		want := h.snapshot()
		want["config-repo.toml"] += byHand
		h.at = func(what string) {
			if what == "written config-repo.toml" {
				h.write("config-repo.toml", []byte(h.read("config-repo.toml")+byHand))
			}
		}
		if n := h.cmd().Apply(context.Background()); n != ExitFailed || !strings.Contains(h.out.String(), "config-repo.toml was changed by somebody else") {
			t.Fatalf("exit %d\n%s", n, h.out.String())
		}
		h.same(want)
	})
	t.Run("restore", func(t *testing.T) {
		t.Parallel()
		h := newHost(t)
		h.change()
		old := h.read("config-repo.known_hosts")
		if n := h.cmd().Apply(context.Background()); n != ExitOK {
			t.Fatalf("exit %d\n%s", n, h.out.String())
		}
		h.at = func(what string) {
			if what == "written config-repo.toml" {
				h.write("config-repo.toml", []byte(byHand))
			}
		}
		if err := Restore(context.Background(), h.Host, h.cmd().Systemctl, h.cmd().say); err != nil {
			t.Fatal(err)
		}
		if h.read("config-repo.toml") != byHand || h.read("config-repo.known_hosts") != old || !strings.Contains(h.out.String(), "config-repo.toml was changed by somebody else, so it stays") {
			t.Fatalf("%s\n%s", h.read("config-repo.toml"), h.out.String())
		}
		if es, err := filepath.Glob(filepath.Join(h.Etc, ".tmp-*")); len(es) > 0 || err != nil {
			t.Fatalf("a temporary file is left: %q %v", es, err)
		}
	})
}

// The folder of the journal is on the disk before the journal is: after a
// power loss the old files can come back.
func TestJournalFolderIsSynced(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.change()
	var seen []string
	h.at = func(what string) {
		if _, err := os.Stat(state.ConfigJournalFile(h.State)); err != nil { // before the journal
			seen = append(seen, what)
		}
	}
	if n := h.cmd().Apply(context.Background()); n != ExitOK {
		t.Fatalf("exit %d\n%s", n, h.out.String())
	}
	if !slices.Contains(seen, "synced "+h.State) {
		t.Fatalf("before the journal: %q", seen)
	}
}

// An update replaces pullgate while the apply waits for its lock: the old
// program does not write a config that only it can read.
func TestUpdateWhileTheApplyWaits(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.change()
	old := h.snapshot()
	up := state.Dir{Path: filepath.Join(h.State, state.UpdateLock)}
	if err := up.Ensure(); err != nil {
		t.Fatal(err)
	}
	f, err := up.Lock(false)
	if err != nil {
		t.Fatal(err)
	}
	c := h.cmd()
	c.LockWait = 10 * time.Second
	done := make(chan int)
	go func() { done <- c.Apply(context.Background()) }()
	time.Sleep(200 * time.Millisecond)
	if err := errors.Join(os.WriteFile(h.program+".new", []byte("new"), 0o700), os.Rename(h.program+".new", h.program), f.Close()); err != nil {
		t.Fatal(err)
	}
	if n := <-done; n != ExitFailed || !strings.Contains(h.out.String(), "is not the pullgate that runs now") {
		t.Fatalf("exit %d\n%s", n, h.out.String())
	}
	h.same(old)
	// The new program does it.
	h.out.Reset()
	if n := h.cmd().Apply(context.Background()); n != ExitOK {
		t.Fatalf("exit %d\n%s", n, h.out.String())
	}
}

// A commit that failed before keeps the count of its tries when its open
// question is dropped.
func TestDropKeepsTheTries(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.change()
	h.question("config-repo")
	d := h.instance("config-repo")
	st, err := d.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Marks[sha].Tries = 1
	if err := d.Save(st); err != nil {
		t.Fatal(err)
	}
	if n := h.cmd().Apply(context.Background()); n != ExitOK {
		t.Fatalf("exit %d\n%s", n, h.out.String())
	}
	if st, err = d.Load(); err != nil || len(st.Questions) != 0 || st.Marks[sha] == nil || st.Marks[sha].Mark != state.MarkFailed || st.Marks[sha].Tries != 1 {
		t.Fatalf("%+v %v", st, err)
	}
}
