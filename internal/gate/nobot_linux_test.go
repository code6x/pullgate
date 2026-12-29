package gate

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
)

// noBot makes the host of f one with no listener.toml, as pullgate run does,
// and returns its journal.
func (f *fixture) noBot() *bytes.Buffer {
	f.t.Helper()
	f.outbox() // the messages before it
	log := &bytes.Buffer{}
	f.env.Log = slog.New(slog.NewTextHandler(log, nil))
	f.env.NoBot, f.env.Approval = func() error { return nil }, nil
	return log
}

// On a host with no bot nothing is written to the outbox, and what a message
// says is in the journal: some reasons are nowhere else.
func TestNoBotLogsItsMessages(t *testing.T) {
	want := func(t *testing.T, f *fixture, log *bytes.Buffer, words ...string) {
		t.Helper()
		if ms := f.outbox(); len(ms) != 0 {
			t.Errorf("messages in the outbox of a host with no bot: %+v", ms)
		}
		for _, w := range words {
			if !strings.Contains(log.String(), w) {
				t.Errorf("no %q in the journal:\n%s", w, log)
			}
		}
		if strings.Contains(log.String(), "<code>") {
			t.Errorf("HTML in the journal:\n%s", log)
		}
	}
	t.Run("a refused tree", func(t *testing.T) {
		f := newFixture(t, ``, "[limits]\nmax_files = 1\n")
		log := f.noBot()
		f.commit("many", "one", map[string]string{"1": "1", "2": "2"})
		if r := f.run(); r != CheckFailed {
			t.Fatalf("run: %s", r)
		}
		want(t, f, log, "is refused", "max_files = 1")
	})
	t.Run("drift", func(t *testing.T) {
		f := newFixture(t, ``, "")
		f.withDrift("")
		f.applyNew("one")
		log := f.noBot()
		f.setDrift("1", "PLAY a / TASK b\n")
		for range 2 {
			f.later()
			log.Reset()
			f.drift()
			want(t, f, log, "Drift: the host differs", "PLAY a / TASK b")
		}
		if l := f.env.DriftLine(); !strings.Contains(l, "no notice sent yet (no bot") {
			t.Errorf("status says a notice was sent: %s", l)
		}
		// What an earlier bot sent hides nothing, and is over once.
		rec := f.driftRecord()
		rec.SentHash, rec.SentApplied, rec.FailNote = rec.Hash, rec.Applied, f.now
		if err := f.env.Dir.SaveDrift(rec); err != nil {
			t.Fatal(err)
		}
		for exit, words := range map[string]string{"1": "PLAY a / TASK b", "2": "The drift command failed"} {
			f.setDrift(exit, "PLAY a / TASK b\n")
			f.later()
			log.Reset()
			f.drift()
			want(t, f, log, words)
		}
		f.setDrift("0", "")
		for i := range 2 {
			f.later()
			log.Reset()
			f.drift()
			want(t, f, log)
			if gone := strings.Contains(log.String(), "Drift is gone"); gone != (i == 0) {
				t.Errorf("run %d after the drift: gone %v\n%s", i, gone, log)
			}
		}
	})
	t.Run("broken", func(t *testing.T) {
		f := newFixture(t, `on_failure = "rollback"`, "")
		breakIt(t, f)
		f.noBot()
		f.env.Cfg.Mode = config.ModeAuto
		f.r.Git("rm", "--quiet", "fail-health")
		f.commit("fix", "three", nil)
		if _, err := f.env.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "status "+f.name+" --resume") {
			t.Errorf("the error does not say how to go on: %v", err)
		}
		if w := f.env.waysOut(); strings.Contains(w, "push a fix forward") || !strings.Contains(w, "--resume") {
			t.Errorf("the way out names a tap that nobody can give: %s", w)
		}
	})
}
