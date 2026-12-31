package gate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
)

// writeList writes a listener.toml with these instances and returns its path.
func (f *fixture) writeList(names ...string) string {
	f.t.Helper()
	u, err := user.Current()
	if err != nil {
		f.t.Fatal(err)
	}
	p := filepath.Join(f.cfg, "listener.toml")
	text := fmt.Sprintf("owner_id = %s\nchat_id = 42\ninstances = [\"%s\"]\n[updates]\nlistener_user = %q\n", fixtureApprover, strings.Join(names, `", "`), u.Username)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return p
}

// listed is writeList and a new start with that file, as pullgate run does
// it. It returns the journal of the start.
func (f *fixture) listed(names ...string) *bytes.Buffer {
	f.t.Helper()
	p := f.writeList(names...)
	mode := f.env.Cfg.Mode
	f.load()
	f.env.Cfg.Mode = mode
	log := &bytes.Buffer{}
	f.env.Log = slog.New(slog.NewTextHandler(log, nil))
	l, err := config.LoadListenerForUpdate(p, uint32(os.Geteuid()))
	if err != nil {
		f.t.Fatal(err)
	}
	if f.env.Approval, err = config.ApprovalFor(f.env.Cfg, l); err != nil {
		f.t.Fatal(err)
	}
	if err := f.env.UseChannels(l); err != nil {
		f.t.Fatal(err)
	}
	return log
}

// waiting is how many files wait in the outbox. It reads and removes none.
func (f *fixture) waiting() int {
	f.t.Helper()
	files, err := f.env.Spool.ReadOutbox()
	if err != nil {
		f.t.Fatal(err)
	}
	return len(files)
}

func inLog(t *testing.T, log *bytes.Buffer, words ...string) {
	t.Helper()
	for _, w := range words {
		if !strings.Contains(strings.ReplaceAll(log.String(), `\"`, `"`), w) {
			t.Errorf("no %q in the journal:\n%s", w, log)
		}
	}
	if strings.Contains(log.String(), "<code>") {
		t.Errorf("HTML in the journal:\n%s", log)
	}
}

// No channel serves an instance that listener.toml does not list: what its
// messages say is in the journal, and no file stays in its outbox.
func TestUnservedLogsItsMessages(t *testing.T) {
	const why = "no channel sends this message, as listener.toml does not list this instance"
	t.Run("a refused tree", func(t *testing.T) {
		f := newFixture(t, ``, "[limits]\nmax_files = 1\n")
		f.env.Cfg.Mode = config.ModeAuto
		log := f.listed("other")
		f.commit("many", "one", map[string]string{"1": "1", "2": "2"})
		if r := f.run(); r != CheckFailed {
			t.Fatalf("run: %s", r)
		}
		inLog(t, log, why, "is refused", "max_files = 1")
		if n := f.waiting(); n != 0 {
			t.Errorf("%d files in the outbox", n)
		}
	})
	t.Run("an apply", func(t *testing.T) {
		f := newFixture(t, ``, "")
		f.env.Cfg.Mode = config.ModeAuto
		f.listed("other")
		sha := f.commit("one", "one", nil)
		if r := f.run(); r != AutoQueued {
			t.Fatalf("run: %s", r)
		}
		log := f.listed("other")
		if r := f.apply(); r != Applied || f.state().Applied != sha {
			t.Fatalf("the auto approval of root must still count: %s", r)
		}
		inLog(t, log, why, "Applied")
		if n := f.waiting(); n != 0 {
			t.Errorf("%d files in the outbox", n)
		}
	})
	t.Run("broken", func(t *testing.T) {
		f := newFixture(t, `on_failure = "rollback"`, "")
		breakIt(t, f)
		f.env.Cfg.Mode = config.ModeAuto
		f.listed("other")
		f.r.Git("rm", "--quiet", "fail-health")
		f.commit("fix", "three", nil)
		_, err := f.env.Run(context.Background())
		if err == nil || !strings.Contains(err.Error(), "does not list "+f.name) || !strings.Contains(err.Error(), "status "+f.name+" --resume") {
			t.Errorf("the error does not say how to go on: %v", err)
		}
		if w := f.env.waysOut(); strings.Contains(w, "push a fix forward") || !strings.Contains(w, "listener.toml") {
			t.Errorf("the way out names a tap that nobody can give: %s", w)
		}
	})
}

// What waits in an outbox goes to the journal, also when the instance is
// paused, so a channel never sends old messages later. The question is
// closed: its commit is asked again when the instance is in the list.
func TestUnservedLeavesNothingForLater(t *testing.T) {
	f := newFixture(t, ``, "")
	f.listed(f.name)
	sha := f.commit("one", "one", nil)
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	f.env.notice("an old notice of " + code(sha))
	old := f.state().Open()
	if n := f.waiting(); old == nil || n != 2 {
		t.Fatalf("this test needs a question and a notice: %d files", n)
	}
	if err := f.env.Dir.Pause("by root"); err != nil {
		t.Fatal(err)
	}

	log := f.listed("other")
	if r := f.run(); r != Paused {
		t.Fatalf("run: %s", r)
	}
	inLog(t, log, "that no channel took", "an old notice of "+sha[:7], "value one", "a question is closed", "Fix: add it there")
	if strings.Contains(log.String(), old.Code) {
		t.Error("the code of the question is in the journal")
	}
	if n := f.waiting(); n != 0 || len(f.state().Questions) != 0 {
		t.Fatalf("%d files and %d questions are left", n, len(f.state().Questions))
	}

	if err := f.env.Dir.Resume(); err != nil {
		t.Fatal(err)
	}
	f.listed("other", f.name)
	if r := f.run(); r != Sent {
		t.Fatalf("run after the instance is in the list: %s", r)
	}
	if ms := f.outbox(); len(ms) != 1 || ms[0].Kind != spool.KindAsk || ms[0].Code == old.Code {
		t.Fatalf("want one new question and no old message, got %+v", ms)
	}
	// The tap on the old question comes too late.
	f.tap(old.Code, "apply")
	if r := f.apply(); r != Ignored || f.state().Applied != "" {
		t.Fatalf("the old question was answered: %s", r)
	}
}

// The question is closed in the state file before its message goes: when that
// fails, the next start still finds the message.
func TestUnservedKeepsTheOutboxWhenTheStateFails(t *testing.T) {
	asked := func(t *testing.T) *fixture {
		f := newFixture(t, ``, "")
		f.listed(f.name)
		f.commit("one", "one", nil)
		if r := f.run(); r != Sent {
			t.Fatalf("run: %s", r)
		}
		f.listed("other")
		return f
	}
	t.Run("it is broken", func(t *testing.T) {
		f := asked(t)
		if err := os.WriteFile(filepath.Join(f.env.Dir.Path, "state.json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, rerr := f.env.Run(context.Background())
		_, aerr := f.env.Apply(context.Background())
		if rerr == nil || aerr == nil || f.waiting() != 1 {
			t.Fatalf("run: %v, apply: %v, %d files", rerr, aerr, f.waiting())
		}
	})
	t.Run("it cannot be saved", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can write everywhere")
		}
		f := asked(t)
		if err := os.Chmod(f.env.Dir.Path, 0o500); err != nil {
			t.Fatal(err)
		}
		err := f.env.leaveChannels()
		if cerr := os.Chmod(f.env.Dir.Path, 0o711); cerr != nil {
			t.Fatal(cerr)
		}
		if err == nil || f.waiting() != 1 || f.state().Open() == nil {
			t.Fatalf("%v, %d files, open question %v", err, f.waiting(), f.state().Open())
		}
	})
}

// Every channel of the host is emptied, also one that this start left out.
func TestUnservedEmptiesEveryChannel(t *testing.T) {
	for name, gone := range map[string]bool{"both users are there": false, "the user of one is gone": true} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, ``, "")
			twoChannels(f)
			f.commit("one", "one", nil)
			f.run()
			second, l := f.second(), f.env.listener
			if files, err := second.ReadOutbox(); err != nil || len(files) != 1 {
				t.Fatalf("this test needs a question in the second channel: %d files, %v", len(files), err)
			}
			l.Instances = []string{"other"}
			old := resolveOwners
			defer func() { resolveOwners = old }()
			resolveOwners = func(string) (spool.Owners, error) {
				if gone {
					return spool.Owners{}, errors.New("no such user")
				}
				return f.env.Owners, nil
			}
			if err := f.env.UseChannels(l); err != nil {
				t.Fatal(err)
			}
			if left := f.env.channel("mail") == nil; left != gone {
				t.Fatalf("the second channel is left out: %v", left)
			}
			if err := f.env.leaveChannels(); err != nil {
				t.Fatal(err)
			}
			if a, b := f.waiting(), len(f.drain(second)); a != 0 || b != 0 {
				t.Fatalf("%d and %d files are left", a, b)
			}
		})
	}
}

// An instance that asks fails closed: a tap that waits applies nothing, a
// command does nothing, and the error of the run says how to fix it.
func TestUnservedAskAppliesNothing(t *testing.T) {
	f := newFixture(t, ``, "")
	f.listed(f.name)
	f.commit("one", "one", nil)
	f.run()
	f.tap(f.ask().Code, "apply")
	checks := f.read("check-count")

	log := f.listed("other")
	if r := f.apply(); r != Ignored {
		t.Fatalf("apply: %s", r)
	}
	inLog(t, log, "a question is closed", "does not list "+f.name, "Fix: add it there")
	if err := f.env.Spool.WriteRequest(spool.RequestPause, fixtureApprover); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		f.later()
		_, err := f.env.Run(context.Background())
		if err == nil || !strings.Contains(err.Error(), "does not list "+f.name) || !strings.Contains(err.Error(), "Fix: add it there") || !strings.Contains(err.Error(), "set mode = \"off\" in "+f.env.Cfg.Path) {
			t.Fatalf("run: %v", err)
		}
	}
	if f.env.Dir.Paused() {
		t.Error("a command of a channel that does not serve the instance counted")
	}
	if f.read("log") != "" || f.state().Applied != "" {
		t.Errorf("applied: %s", f.read("log"))
	}
	if got := f.read("check-count"); got != checks {
		t.Error("the commit was checked, but nobody can be asked")
	}
	if n := f.waiting(); n != 0 {
		t.Errorf("%d files in the outbox", n)
	}
	// The other way out of the error.
	f.env.Cfg.Mode = config.ModeOff
	if r := f.run(); r != Off {
		t.Errorf("run with mode = \"off\": %s", r)
	}
}

// No text offers what does not work for an instance that no channel serves.
func TestUnservedTextsNameWhatWorks(t *testing.T) {
	t.Run("status", func(t *testing.T) {
		for _, list := range []string{name, "other"} {
			f := newFixture(t, `on_failure = "rollback"`, "")
			breakIt(t, f)
			f.listed(f.name)
			f.commit("fix", "three", nil)
			f.run()
			log := f.listed(list)
			var out strings.Builder
			if err := f.env.Status(&out, StatusFlags{Resume: true, AskAgain: true}); err != nil {
				t.Fatal(err)
			}
			said := out.String()
			if list == name {
				if !strings.Contains(said, "The next run asks again.") || !strings.Contains(said, "or --ask-again, asks again.") {
					t.Errorf("an instance in the list:\n%s", said)
				}
				continue
			}
			for _, w := range []string{"is closed. It is not asked again now: ", "The broken state is ended. Nothing is asked now: ", "Fix: add it there"} {
				if !strings.Contains(said, w) {
					t.Errorf("no %q in\n%s", w, said)
				}
			}
			if strings.Contains(said, "asks again") || strings.Contains(log.String(), "asks again") {
				t.Errorf("no run asks again:\n%s%s", said, log)
			}
		}
	})
	t.Run("after a boot", func(t *testing.T) {
		f := newFixture(t, ``, "")
		withReboot(f, "")
		f.stageNew("one")
		f.outbox()
		if err := f.env.Dir.Pause("test"); err != nil {
			t.Fatal(err)
		}
		f.boot(2)
		if r := f.afterBoot(); r != Paused || !contains(f.outbox(), "send <code>/resume "+f.name) {
			t.Fatalf("this test needs a notice with /resume: %s", r)
		}
		log := f.listed("other")
		if r := f.afterBoot(); r != Paused {
			t.Fatalf("after the boot: %s", r)
		}
		inLog(t, log, "did not run", "Fix: as root remove "+f.env.Dir.PauseFile())
		if strings.Contains(log.String(), "/resume") {
			t.Errorf("no channel takes /resume:\n%s", log)
		}
	})
}

// The text of a drift is in the journal on each drift run. A notice that
// no channel took does not count as sent: when the instance is in the list,
// the owner gets it.
func TestUnservedDrift(t *testing.T) {
	f := newFixture(t, ``, "")
	f.withDrift("")
	f.applyNew("one")
	f.setDrift("1", "PLAY a / TASK b\n")
	f.listed(f.name)
	f.later()
	f.drift()
	if n := f.waiting(); n != 1 {
		t.Fatalf("this test needs a drift notice that waits: %d files", n)
	}
	f.env.Cfg.Mode = config.ModeAuto
	for i := range 2 {
		log := f.listed("other")
		f.later()
		f.drift()
		inLog(t, log, "Drift: the host differs", "PLAY a / TASK b")
		if n := f.waiting(); n != 1-i {
			t.Fatalf("drift run %d: %d files", i, n)
		}
		f.run()
	}
	f.listed(f.name)
	f.later()
	f.drift()
	if ms := f.outbox(); len(ms) != 1 || !contains(ms, "PLAY a / TASK b") {
		t.Fatalf("want the drift notice, got %+v", ms)
	}
}

// Only a drift notice that no channel took, or a closed question about a
// drift, makes the next drift run send its notice again.
func TestUnservedSendsOnlyALostDriftAgain(t *testing.T) {
	for _, c := range []struct {
		name  string
		lost  func(f *fixture)
		again bool
	}{
		{"nothing", func(*fixture) {}, false},
		{"another notice", func(f *fixture) { f.env.notice("a notice") }, false},
		{"a question about a commit", func(f *fixture) { f.commit("two", "two", nil); f.run() }, false},
		{"a drift notice", func(f *fixture) { f.env.notice(driftFound + "x") }, true},
		{"one with the button", func(f *fixture) {
			f.env.send(f.env.outChannels(), spool.Message{Kind: spool.KindDrift, Text: "x"}, "a notice")
		}, true},
		{"a question about a drift, sent", func(f *fixture) { f.requestReapply(); f.run(); f.outbox() }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, _ := reapplyFixture(t, ``, "")
			f.listed(f.name)
			c.lost(f)
			// Asking about a drift clears the record too.
			rec := f.driftRecord()
			rec.SentHash, rec.SentApplied = rec.Hash, rec.Applied
			if err := f.env.Dir.SaveDrift(rec); err != nil || rec.Hash == "" {
				t.Fatal(rec.Hash, err)
			}
			f.listed("other")
			if err := f.env.leaveChannels(); err != nil {
				t.Fatal(err)
			}
			if again := f.driftRecord().SentHash == ""; again != c.again {
				t.Errorf("the drift is sent again: %v, want %v", again, c.again)
			}
			if n := f.waiting(); n != 0 || len(f.state().Questions) != 0 {
				t.Errorf("%d files and %d questions are left", n, len(f.state().Questions))
			}
		})
	}
}

// The list can change while a start waits for the lock, or while it runs.
func TestUnservedAndTheListChanges(t *testing.T) {
	t.Run("added", func(t *testing.T) {
		f := newFixture(t, ``, "")
		f.env.Cfg.Mode = config.ModeAuto
		f.commit("one", "one", nil)
		f.listed("other")
		if err := f.env.ensureSpools(); err != nil {
			t.Fatal(err)
		}
		if _, err := f.env.Spool.Send(f.env.Owners.ListenerGID, spool.Message{Kind: spool.KindNotice, Text: "x"}); err != nil {
			t.Fatal(err)
		}
		f.writeList("other", f.name)
		for what, r := range map[string]Result{"run": f.run(), "apply": f.apply()} {
			if r != Busy {
				t.Errorf("%s: %s, want busy", what, r)
			}
		}
		if n := f.waiting(); n != 1 {
			t.Errorf("a start that read the old list took a message from the channel: %d files", n)
		}
	})
	t.Run("taken off", func(t *testing.T) {
		f := newFixture(t, ``, "")
		f.listed(f.name)
		f.commit("one", "one", nil)
		f.run()
		f.tap(f.ask().Code, "apply")
		f.writeList("other")
		for what, r := range map[string]Result{"run": f.run(), "apply": f.apply()} {
			if r != Busy {
				t.Errorf("%s: %s, want busy", what, r)
			}
		}
		if f.read("log") != "" {
			t.Error("applied with the old list")
		}
	})
	t.Run("taken off during the run", func(t *testing.T) {
		f := newFixture(t, ``, "")
		started := filepath.Join(f.ctrl, "started")
		f.script("check.sh", "touch "+started+"\nwhile [ ! -e "+f.ctrl+"/go ]; do sleep 0.05; done\necho 'bad config <b>'\nexit 1\n")
		f.listed(f.name)
		f.commit("bad", "one", nil)
		env, ended := f.env, make(chan string, 1)
		go func() {
			r, err := env.Run(context.Background())
			ended <- fmt.Sprint(r, err)
		}()
		for until := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(started); err == nil {
				break
			} else if time.Now().After(until) {
				t.Fatal("the check did not start")
			}
		}
		// The start read the old list, and has the lock: it ends as it began.
		f.writeList("other")
		f.touch("go")
		if r := <-ended; r != fmt.Sprint(CheckFailed, nil) || f.waiting() != 1 {
			t.Fatalf("run: %s, %d files", r, f.waiting())
		}
		f.env.Cfg.Mode = config.ModeAuto
		log := f.listed("other")
		f.run()
		inLog(t, log, "The check of", "bad config <b>")
		if n := f.waiting(); n != 0 {
			t.Errorf("%d files in the outbox", n)
		}
	})
}
