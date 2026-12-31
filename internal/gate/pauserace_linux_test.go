package gate

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
)

// atCommand calls do once, in the moment when root reads the first request of
// the command: root holds that file, and has not read what comes after it.
type atCommand struct {
	slog.Handler
	command string
	do      *func()
}

func (h atCommand) Enabled(context.Context, slog.Level) bool { return true }

func (h atCommand) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "command" || *h.do == nil {
		return nil
	}
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "command" && a.Value.String() == h.command {
			do := *h.do
			*h.do = nil
			do()
			return false
		}
		return true
	})
	return nil
}

func (f *fixture) at(command string, do func()) {
	f.env.Log = slog.New(atCommand{slog.DiscardHandler, command, &do})
}

// send writes a command on the first or the second channel.
func (f *fixture) sendOn(ch int, kind string) {
	f.t.Helper()
	d, who := f.env.Spool, fixtureApprover
	if ch == 2 {
		d, who = f.second(), helperID
	}
	if err := d.WriteRequest(kind, who); err != nil {
		f.t.Fatal(err)
	}
}

// settle runs until no request waits, as the units do.
func (f *fixture) settle() {
	f.t.Helper()
	for range 5 {
		f.now = f.now.Add(2 * time.Second)
		f.run()
		if !f.env.hasCheck() {
			return
		}
	}
	f.t.Fatal("the requests never end")
}

// TestTheLastPauseWins (code6x/pullgate#297): /resume and then /pause come
// while root reads the requests, on one channel or on two, at each moment
// where root can be. The instance must be paused at the end, each time.
func TestTheLastPauseWins(t *testing.T) {
	const pause, resume, status = spool.RequestPause, spool.RequestResume, spool.RequestStatus
	for _, first := range []int{1, 2} { // the channel of the request that root reads
		for _, r := range []int{1, 2} {
			for _, p := range []int{1, 2} {
				for _, during := range []string{pause, resume, status} {
					for _, was := range []bool{false, true} {
						name := fmt.Sprintf("root reads %s of channel %d, /resume on %d, /pause on %d, paused before %v", during, first, r, p, was)
						t.Run(name, func(t *testing.T) {
							f := newFixture(t, ``, "")
							f.applyNew("one")
							twoChannels(f)
							if err := f.env.ensureSpools(); err != nil {
								t.Fatal(err)
							}
							if was {
								f.sendOn(1, pause)
								f.settle()
							}
							f.sendOn(first, during)
							came := false
							f.at(during, func() {
								came = true
								f.sendOn(r, resume)
								f.sendOn(p, pause)
							})
							f.settle()
							if !came {
								t.Fatal("root did not read the first request: this test proves nothing")
							}
							if !f.env.Dir.Paused() {
								t.Fatal("the last command was /pause, and the instance goes on")
							}
							// And a later /resume still works.
							f.now = f.now.Add(2 * time.Minute)
							f.sendOn(r, resume)
							f.settle()
							if f.env.Dir.Paused() {
								t.Fatal("a /resume alone must lift it")
							}
						})
					}
				}
			}
		}
	}
}

// TestAStopNeverLosesAPause: root is stopped (a crash, a power cut) at each
// step between the take of the requests and the end of the pause.
func TestAStopNeverLosesAPause(t *testing.T) {
	for _, c := range []struct {
		name string
		stop func(t *testing.T, f *fixture)
	}{
		{"after it took /pause", func(t *testing.T, f *fixture) {
			for _, c := range f.env.channels() {
				if _, _, err := c.Spool.TakePause(c.Owners.ListenerUID, func(string, string) string { return "" }); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{"after it took them all", func(t *testing.T, f *fixture) {
			if r, _, err := f.env.takeChecks(); err != nil || r.Pause != 1 || r.Resume != 1 {
				t.Fatalf("%+v %v", r, err)
			}
		}},
		{"after the pause, before the request is done", func(t *testing.T, f *fixture) {
			if _, _, err := f.env.takeChecks(); err != nil {
				t.Fatal(err)
			}
			if _, err := f.env.Dir.PauseIfNone("paused from the channel at 2026-11-11 12:00 UTC"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		for _, ch := range [][2]int{{1, 1}, {1, 2}, {2, 1}} {
			t.Run(fmt.Sprintf("%s, /resume on %d, /pause on %d", c.name, ch[0], ch[1]), func(t *testing.T) {
				f := newFixture(t, ``, "")
				f.applyNew("one")
				twoChannels(f)
				if err := f.env.ensureSpools(); err != nil {
					t.Fatal(err)
				}
				f.sendOn(ch[0], spool.RequestResume)
				f.sendOn(ch[1], spool.RequestPause)
				c.stop(t, f)
				if !f.env.hasCheck() {
					t.Fatal("the next run must see that something waits")
				}
				if r := f.run(); r != Paused || !f.env.Dir.Paused() {
					t.Fatalf("the next run: %s, paused %v", r, f.env.Dir.Paused())
				}
				if f.env.hasCheck() {
					t.Fatal("the requests are done")
				}
				// It is done once: root goes on, and no old /pause comes back.
				if err := f.env.Status(new(strings.Builder), StatusFlags{Resume: true}); err != nil {
					t.Fatal(err)
				}
				f.now = f.now.Add(2 * time.Minute)
				if r := f.run(); r == Paused {
					t.Fatal("the old /pause came back")
				}
			})
		}
	}
}

// TestAPauseThatFailsStopsTheRun: when the pause file cannot be written, the
// run fetches, asks and applies nothing, and the next run tries it again.
func TestAPauseThatFailsStopsTheRun(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write in each folder")
	}
	f := newFixture(t, ``, "")
	f.applyNew("one")
	b := f.commit("second", "two", nil)
	f.requestKind(spool.RequestPause)
	f.at(spool.CommandPause, func() {
		f.requestKind(spool.RequestPause) // once more, while root works
		if err := os.Chmod(f.env.Dir.Path, 0o500); err != nil {
			t.Fatal(err)
		}
	})
	_, err := f.env.Run(context.Background())
	if cerr := os.Chmod(f.env.Dir.Path, 0o711); cerr != nil {
		t.Fatal(cerr)
	}
	if err == nil || !strings.Contains(err.Error(), "/pause") || !strings.Contains(err.Error(), "Fix: ") {
		t.Fatalf("the run must fail, and say why: %v", err)
	}
	if f.state().LastTip == b || f.env.Dir.Paused() {
		t.Fatalf("it must do nothing: tip %s, paused %v", f.state().LastTip, f.env.Dir.Paused())
	}
	if ms := f.outbox(); slices.ContainsFunc(ms, func(m spool.Message) bool { return m.Kind == spool.KindAsk }) || !contains(ms, "could not be paused") {
		t.Fatalf("one notice, no question: %+v", ms)
	}
	if !f.env.Spool.HoldsPause() {
		t.Fatal("the /pause is lost")
	}
	if r := f.run(); r != Paused || !f.env.Dir.Paused() {
		t.Fatalf("the next run must pause: %s", r)
	}
	if f.env.hasCheck() {
		t.Fatal("the requests are done")
	}
}

// TestAHeldPauseTakesTheNewOne: a new /pause must not start the run again and
// again (its path unit looks at the file) while the pause cannot be written.
func TestAHeldPauseTakesTheNewOne(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write in each folder")
	}
	f := newFixture(t, ``, "")
	f.applyNew("one")
	f.requestKind(spool.RequestPause)
	if _, _, err := f.env.takeChecks(); err != nil { // and root was stopped
		t.Fatal(err)
	}
	f.requestKind(spool.RequestPause)
	f.at(spool.CommandPause, func() {
		if err := os.Chmod(f.env.Dir.Path, 0o500); err != nil {
			t.Fatal(err)
		}
	})
	_, err := f.env.Run(context.Background())
	if cerr := os.Chmod(f.env.Dir.Path, 0o711); cerr != nil {
		t.Fatal(cerr)
	}
	if err == nil {
		t.Fatal("the run must fail: this test proves nothing")
	}
	if f.env.Spool.Pending(spool.RequestPause) || !f.env.Spool.HoldsPause() {
		t.Fatal("the new /pause must be taken, and one must be held")
	}
}

// TestPauseWhileRootReadsResume: in auto mode, a commit waits behind a pause.
// A /resume lifts it, but the /pause comes before root acts. Nothing may be
// applied, not even once.
func TestPauseWhileRootReadsResume(t *testing.T) {
	for _, on := range []int{1, 2} {
		t.Run(fmt.Sprintf("/pause on channel %d", on), func(t *testing.T) {
			f := newFixture(t, ``, "")
			f.applyNew("one")
			twoChannels(f)
			if err := f.env.ensureSpools(); err != nil {
				t.Fatal(err)
			}
			f.sendOn(1, spool.RequestPause)
			f.settle()
			f.env.Cfg.Mode = config.ModeAuto
			b := f.commit("second", "two", nil)
			f.now = f.now.Add(2 * time.Minute)
			f.sendOn(1, spool.RequestResume)
			f.at(spool.CommandResume, func() { f.sendOn(on, spool.RequestPause) })
			if r := f.run(); r != Paused || !f.env.Dir.Paused() {
				t.Fatalf("the /pause came last: %s", r)
			}
			if f.state().LastTip == b {
				t.Fatal("the run fetched, behind a /pause")
			}
			if f.env.hasCheck() {
				t.Fatal("the requests are done")
			}
		})
	}
}

// TestNoApplyBehindAPause: a /pause is there that no run did yet. A tap that
// comes then applies nothing. What is no /pause of an approver stops no apply.
func TestNoApplyBehindAPause(t *testing.T) {
	for _, c := range []struct {
		name string
		do   func(t *testing.T, f *fixture)
		want Result
	}{
		{"root took it and was stopped", func(t *testing.T, f *fixture) {
			f.sendOn(2, spool.RequestPause)
			if r, _, err := f.env.takeChecks(); err != nil || r.Pause != 1 {
				t.Fatalf("%+v %v", r, err)
			}
		}, Paused},
		{"it came just now", func(_ *testing.T, f *fixture) { f.sendOn(2, spool.RequestPause) }, Paused},
		{"a folder with its name", func(t *testing.T, f *fixture) {
			if err := os.Mkdir(filepath.Join(f.second().CheckDir(), ".pause"), 0o700); err != nil {
				t.Fatal(err)
			}
		}, Applied},
		{"an approver of another instance", func(t *testing.T, f *fixture) {
			if err := f.second().WriteRequest(spool.RequestPause, "999"); err != nil {
				t.Fatal(err)
			}
		}, Applied},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, ``, "")
			f.applyNew("one")
			twoChannels(f)
			if err := f.env.ensureSpools(); err != nil {
				t.Fatal(err)
			}
			f.commit("second", "two", nil)
			f.run()
			code := f.ask().Code
			c.do(t, f)
			f.tap(code, "apply")
			if r := f.apply(); r != c.want {
				t.Fatalf("%s, want %s", r, c.want)
			}
			if ms := f.outbox(); contains(ms, "was ignored") != (c.want == Paused) {
				t.Fatalf("the answer to the tap: %+v", ms)
			}
			if r := f.run(); (r == Paused) != (c.want == Paused) || f.env.Dir.Paused() != (c.want == Paused) {
				t.Fatalf("the next run: %s", r)
			}
		})
	}
}

// TestALeftResumeIsTooOld: the second channel is left out for one run (its user
// cannot be looked up). An older /resume stays there, and must not win later.
func TestALeftResumeIsTooOld(t *testing.T) {
	for _, was := range []bool{false, true} {
		t.Run(fmt.Sprintf("paused before %v", was), func(t *testing.T) {
			f := newFixture(t, ``, "")
			f.applyNew("one")
			twoChannels(f)
			if err := f.env.ensureSpools(); err != nil {
				t.Fatal(err)
			}
			if was {
				f.sendOn(1, spool.RequestPause)
				f.settle()
			}
			f.sendOn(2, spool.RequestResume)
			f.sendOn(1, spool.RequestPause)
			all := f.env.Channels
			f.env.Channels = all[:1]
			f.settle()
			f.env.Channels = all
			if !f.env.Dir.Paused() || !f.env.hasCheck() {
				t.Fatal("the /resume must be left: this test proves nothing")
			}
			f.settle()
			if !f.env.Dir.Paused() {
				t.Fatal("the older /resume won")
			}
			f.now = f.now.Add(2 * time.Minute)
			f.sendOn(2, spool.RequestResume)
			f.settle()
			if f.env.Dir.Paused() {
				t.Fatal("a new /resume must lift it")
			}
		})
	}
}
