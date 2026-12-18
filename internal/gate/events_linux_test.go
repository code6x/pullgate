package gate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/state"
)

const sinkBlock = "\n[[sink]]\nname = \"hooks\"\nplugin = \"example.tools/sink-slow\"\n[sink.settings]\nurl = \"https://hooks.example.com/pullgate\"\n"

// queuedEvents reads the queue of the sink hooks, oldest first.
func queuedEvents(t *testing.T, f *fixture) []sink.Event {
	t.Helper()
	dir := filepath.Join(sink.Dir(f.env.Dir.Path), "hooks")
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".json") && e.Name() != "status.json" {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	var evs []sink.Event
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		var ev sink.Event
		if err := json.Unmarshal(b, &ev); err != nil {
			t.Fatal(err)
		}
		evs = append(evs, ev)
	}
	return evs
}

func eventNames(evs []sink.Event) string {
	var l []string
	for _, e := range evs {
		s := e.Data.Event
		if e.Data.Outcome != "" {
			s += "(" + e.Data.Outcome + ")"
		}
		l = append(l, s)
	}
	return strings.Join(l, " ")
}

func TestEventsOfApplyAndRollback(t *testing.T) {
	f := newFixture(t, `on_failure = "rollback"`, sinkBlock)
	a := f.applyNew("one")
	b := f.commit("bad", "two", map[string]string{"fail-health": "1"})
	f.run()
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r != RolledBack {
		t.Fatalf("apply: %s", r)
	}
	evs := queuedEvents(t, f)
	want := "question_sent approved apply_started applied question_sent approved apply_started failed(rolling_back) rollback_started rolled_back"
	if got := eventNames(evs); got != want {
		t.Fatalf("events:\n got %s\nwant %s", got, want)
	}
	for i, e := range evs {
		if e.Data.Sequence != uint64(i+1) || e.Data.Instance != name || e.Data.Host != "example-host" || e.SpecVersion != "1.0" {
			t.Fatalf("event %d: %+v", i, e)
		}
	}
	// One deployment links apply_started and applied; the rollback has
	// its own, for the old commit.
	if evs[2].Data.Deployment == "" || evs[2].Data.Deployment != evs[3].Data.Deployment || evs[3].Data.SHA != a || evs[3].Data.CDEvent != sink.CDServiceDeployed {
		t.Fatalf("first apply: %+v %+v", evs[2].Data, evs[3].Data)
	}
	if evs[6].Data.Deployment != evs[7].Data.Deployment || evs[8].Data.Deployment != evs[9].Data.Deployment || evs[6].Data.Deployment == evs[8].Data.Deployment {
		t.Fatal("the deployments do not link the events")
	}
	if evs[8].Data.SHA != a || evs[8].Data.OldSHA != b || evs[9].Data.CDEvent != sink.CDServiceRolledBack {
		t.Fatalf("rollback: %+v", evs[8].Data)
	}
	// The events folder is root's only.
	fi, err := os.Stat(sink.Dir(f.env.Dir.Path))
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("events folder: %v %v", fi.Mode(), err)
	}
}

func TestEventsHeldAndCutOff(t *testing.T) {
	f := newFixture(t, `on_failure = "pause"`, sinkBlock)
	f.applyNew("one")
	f.commit("bad", "two", map[string]string{"fail-health": "1"})
	f.run()
	f.tap(f.ask().Code, "apply")
	if r := f.apply(); r != Held {
		t.Fatalf("apply: %s", r)
	}
	evs := queuedEvents(t, f)
	if got := eventNames(evs[len(evs)-1:]); got != "failed(held)" {
		t.Fatal(eventNames(evs))
	}
	// A cut-off: an apply in progress in the state at start.
	st := f.state()
	st.InProgress = &state.InProgress{Phase: "apply", SHA: evs[len(evs)-1].Data.SHA, Started: f.now, Deployment: "dep-cut"}
	if err := f.env.Dir.Save(st); err != nil {
		t.Fatal(err)
	}
	f.run()
	evs = queuedEvents(t, f)
	last := evs[len(evs)-1]
	if last.Data.Event != sink.CutOff || last.Data.Deployment != "dep-cut" || last.Data.Outcome != sink.OutcomeStopped {
		t.Fatalf("%+v", last.Data)
	}
}

// slowSink writes a catalog whose plugin example.tools/sink-slow sleeps
// and fails, and touches a marker each time it runs.
func slowSink(t *testing.T, f *fixture) (*plugin.Caller, string) {
	t.Helper()
	marker := filepath.Join(f.ctrl, "sink-ran")
	body := "#!/bin/sh\ntouch " + marker + "\nsleep 3\necho 'down' >&2\nexit 1\n"
	p := filepath.Join(f.base, "bin", "sink-slow")
	if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(body))
	me, _ := user.Current()
	cat := fmt.Sprintf("[[plugin]]\nid = \"example.tools/sink-slow\"\ntype = \"sink\"\npath = %q\nversion = \"1\"\nsha256 = %q\ntimeout = \"1s\"\nuser = %q\n", p, hex.EncodeToString(sum[:]), me.Username)
	cp := filepath.Join(f.cfg, plugin.File)
	if err := os.WriteFile(cp, []byte(cat), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := plugin.Load(cp, uint32(os.Geteuid()), nil)
	if err != nil {
		t.Fatal(err)
	}
	return &plugin.Caller{Catalog: c, UID: uint32(os.Geteuid()), Rules: plugin.Rules{SameUserOK: true}}, marker
}

// A slow or failing sink never delays or fails an apply: the apply only
// writes the queue; the plugin runs only in pullgate deliver, which
// takes no instance lock.
func TestSlowFailingSinkNeverDelaysAnApply(t *testing.T) {
	f := newFixture(t, `on_failure = "rollback"`, sinkBlock)
	caller, marker := slowSink(t, f)
	start := time.Now()
	f.applyNew("one")
	sha := f.applyNew("two")
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("two applies took %s", d)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the sink plugin ran during the apply")
	}
	// The delivery runs while the instance lock is held by another
	// process: it does not wait for the lock, and the failure is only
	// recorded.
	lock, err := f.env.Dir.Lock(true)
	if err != nil {
		t.Fatal(err)
	}
	d := &sink.Deliverer{Cfg: f.env.Cfg, Dir: sink.Dir(f.env.Dir.Path), UID: f.env.UID, Plugin: caller, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return f.now }}
	if err := d.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = lock.Close()
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("the delivery did not run the plugin")
	}
	st := f.state()
	if st.Applied != sha || st.InProgress != nil {
		t.Fatalf("the state changed: %+v", st)
	}
	var b strings.Builder
	if err := f.env.Status(&b, StatusFlags{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "sink hooks: 8 waiting, 0 delivered; last error") || !strings.Contains(b.String(), "timed out after 1s") {
		t.Fatal(b.String())
	}
}

// A full queue records the loss, and the apply goes on.
func TestFullSinkQueueRecordsTheLoss(t *testing.T) {
	f := newFixture(t, "", sinkBlock)
	dir := filepath.Join(sink.Dir(f.env.Dir.Path), "hooks")
	for _, d := range []string{sink.Dir(f.env.Dir.Path), dir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= sink.MaxQueue; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%020d.json", 100000+i)), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sha := f.applyNew("one")
	if st := f.state(); st.Applied != sha {
		t.Fatal("not applied")
	}
	var b strings.Builder
	if err := f.env.Status(&b, StatusFlags{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "4 events lost (the queue was full)") {
		t.Fatal(b.String())
	}
}

// An apply that ends with a reboot: the deployment of each step stays the
// same across the boot, and the events of the end come from health after
// the boot.
func TestEventsAcrossAReboot(t *testing.T) {
	f := newFixture(t, `on_failure = "rollback"`, sinkBlock)
	withReboot(f, "")
	a := f.applyNew("one")
	b := f.stageNew("two")
	f.touch("fail-boot-health")
	f.touch("stage-rollback")
	f.boot(2)
	if r := f.afterBoot(); r != Staged {
		t.Fatalf("after the first boot: %s", r)
	}
	if err := os.Remove(filepath.Join(f.ctrl, "fail-boot-health")); err != nil {
		t.Fatal(err)
	}
	f.boot(3)
	if r := f.afterBoot(); r != RolledBack {
		t.Fatalf("after the second boot: %s", r)
	}
	evs := queuedEvents(t, f)
	evs = evs[4:] // the first apply
	want := "question_sent approved apply_started failed(rolling_back) rollback_started rolled_back"
	if got := eventNames(evs); got != want {
		t.Fatalf("events:\n got %s\nwant %s", got, want)
	}
	if evs[2].Data.Deployment == "" || evs[2].Data.Deployment != evs[3].Data.Deployment || evs[3].Data.SHA != b {
		t.Fatalf("the apply's deployment did not stay across the boot: %+v %+v", evs[2].Data, evs[3].Data)
	}
	if evs[4].Data.Deployment != evs[5].Data.Deployment || evs[4].Data.Deployment == evs[2].Data.Deployment || evs[5].Data.SHA != a || evs[5].Data.OldSHA != b {
		t.Fatalf("the rollback's deployment did not stay across the boot: %+v %+v", evs[4].Data, evs[5].Data)
	}
}

// A rollback that ends with a reboot and fails health after the boot
// queues broken for the old commit; a cut-off of phase boot-rollback
// names the old commit too.
func TestEventsBrokenAfterABoot(t *testing.T) {
	f := newFixture(t, `on_failure = "rollback"`, sinkBlock)
	withReboot(f, "")
	a := f.applyNew("one")
	b := f.stageNew("two")
	f.touch("fail-boot-health")
	f.touch("stage-rollback")
	f.boot(2)
	if r := f.afterBoot(); r != Staged {
		t.Fatal(r)
	}
	f.boot(3)
	if r := f.afterBoot(); r != RollbackError {
		t.Fatalf("after the second boot: %s", r)
	}
	evs := queuedEvents(t, f)
	last := evs[len(evs)-1]
	if last.Data.Event != sink.Broken || last.Data.SHA != a || last.Data.OldSHA != b || last.Data.Outcome != sink.OutcomeRollbackFails || last.Data.Deployment != evs[len(evs)-2].Data.Deployment {
		t.Fatalf("broken: %+v", last.Data)
	}
	ip := &state.InProgress{Phase: state.PhaseBootRollback, SHA: b, OldSHA: a, Deployment: "dep-boot"}
	f.env.emitCutOff(ip)
	evs = queuedEvents(t, f)
	if d := evs[len(evs)-1].Data; d.Event != sink.CutOff || d.SHA != a || d.OldSHA != b {
		t.Fatalf("cut_off of boot-rollback: %+v", d)
	}
}

// A re-apply of the applied commit (DESIGN.md section 25) queues the
// events of an apply, with sha = old_sha and its own deployment.
func TestEventsOfAReapply(t *testing.T) {
	for _, fail := range []bool{false, true} {
		f, sha := reapplyFixture(t, `on_failure = "rollback"`, sinkBlock)
		f.requestReapply()
		f.run()
		if fail {
			f.touch("fail-apply")
		}
		f.tap(f.ask().Code, "apply")
		want, last := Applied, "applied"
		if fail {
			want, last = Held, "failed(held)"
		}
		if r := f.apply(); r != want {
			t.Fatalf("apply: %s", r)
		}
		evs := queuedEvents(t, f)
		evs = evs[len(evs)-4:]
		if got := eventNames(evs); got != "question_sent approved apply_started "+last {
			t.Fatalf("events: %s", eventNames(queuedEvents(t, f)))
		}
		for _, e := range evs {
			if e.Data.SHA != sha || e.Data.OldSHA != sha {
				t.Fatalf("sha and old_sha must be the applied commit: %+v", e.Data)
			}
		}
		if evs[2].Data.Deployment == "" || evs[2].Data.Deployment != evs[3].Data.Deployment {
			t.Fatalf("the deployment does not link the events: %+v %+v", evs[2].Data, evs[3].Data)
		}
		if evs[1].Data.Approver != "owner" || evs[2].Data.Approver != "owner" || evs[3].Data.Approver != "" {
			t.Fatalf("approved and apply_started name the approver: %+v %+v %+v", evs[1].Data, evs[2].Data, evs[3].Data)
		}
	}
}

// A Skip on a re-apply question queues skipped, with sha = old_sha.
func TestEventsSkipOfAReapply(t *testing.T) {
	f, sha := reapplyFixture(t, ``, sinkBlock)
	f.requestReapply()
	f.run()
	f.tap(f.ask().Code, "skip")
	if r := f.apply(); r != Skipped {
		t.Fatalf("apply: %s", r)
	}
	evs := queuedEvents(t, f)
	last := evs[len(evs)-1]
	if last.Data.Event != sink.Skipped || last.Data.SHA != sha || last.Data.OldSHA != sha {
		t.Fatalf("%s: %+v", eventNames(evs), last.Data)
	}
}
