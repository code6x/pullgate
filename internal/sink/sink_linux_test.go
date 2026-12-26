package sink

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/testgit"
)

func testCfg(sinks ...string) *config.Instance {
	c := &config.Instance{Name: "config-repo", Host: "example-host"}
	c.Repo.URL = "ssh://git@git.example.com/owner/config-repo.git"
	for _, s := range sinks {
		c.Sinks = append(c.Sinks, config.Sink{Name: s, Plugin: "example.tools/sink-" + s, Settings: map[string]any{"url": "https://hooks.example.com/" + s}})
	}
	return c
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newEmitter(t *testing.T, cfg *config.Instance) *Emitter {
	t.Helper()
	return &Emitter{Cfg: cfg, Dir: Dir(testgit.PrivateDir(t)), UID: uint32(os.Geteuid()), Log: quiet()}
}

const sha1 = "1111111111111111111111111111111111111111"
const sha2 = "2222222222222222222222222222222222222222"

func TestEmitWritesOneEventPerSink(t *testing.T) {
	q := newEmitter(t, testCfg("one", "two"))
	q.Emit(ApplyStarted, Data{SHA: sha2, OldSHA: sha1, Deployment: "d1"})
	q.Emit(Applied, Data{SHA: sha2, OldSHA: sha1, Deployment: "d1"})
	var ids []string
	for _, s := range []string{"one", "two"} {
		dir := filepath.Join(q.Dir, s)
		l, err := events(dir)
		if err != nil || len(l) != 2 {
			t.Fatalf("%s: %v %v", s, l, err)
		}
		b, err := os.ReadFile(filepath.Join(dir, l[1]))
		if err != nil {
			t.Fatal(err)
		}
		var ev Event
		if err := json.Unmarshal(b, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.SpecVersion != "1.0" || ev.Type != "dev.pullgate.applied" || ev.Source != "pullgate://example-host/config-repo" ||
			ev.Data.Sequence != 2 || ev.Data.Deployment != "d1" || ev.Data.CDEvent != CDServiceUpgraded || ev.Data.Instance != "config-repo" || len(ev.ID) != 32 {
			t.Fatalf("event %+v", ev)
		}
		ids = append(ids, ev.ID)
	}
	if ids[0] != ids[1] {
		t.Fatal("one event has two ids")
	}
}

// The summary of an apply goes only into the queue of a sink that has
// summary = true (code6x/pullgate#153).
func TestEmitGivesTheSummaryOnlyToASinkThatWantsIt(t *testing.T) {
	cfg := testCfg("one", "two", "three")
	cfg.Sinks[1].Summary = true
	q := newEmitter(t, cfg)
	q.Emit(Applied, Data{SHA: sha2, OldSHA: sha1, Summary: &state.Summary{Version: 1, OK: 3, Changed: 1, ChangedSteps: []string{"NAME-of-a-step"}}})
	for s, want := range map[string]bool{"one": false, "two": true, "three": false} {
		dir := filepath.Join(q.Dir, s)
		l, err := events(dir)
		if err != nil || len(l) != 1 {
			t.Fatalf("%s: %v %v", s, l, err)
		}
		b, err := os.ReadFile(filepath.Join(dir, l[0]))
		if err != nil {
			t.Fatal(err)
		}
		var ev Event
		if err := json.Unmarshal(b, &ev); err != nil || ev.Data.SHA != sha2 {
			t.Fatalf("%s: %v %+v", s, err, ev)
		}
		if got := ev.Data.Summary != nil && ev.Data.Summary.Changed == 1; got != want {
			t.Fatalf("%s: summary %v, want %v", s, got, want)
		}
		if has := strings.Contains(string(b), "NAME-of-a-step") || strings.Contains(string(b), `"summary"`); has != want {
			t.Fatalf("%s: the file:\n%s", s, b)
		}
	}
}

// The owner turns the summary off while an event waits: the sink gets the
// event without it.
func TestDeliverDropsASummaryThatWasTurnedOff(t *testing.T) {
	for _, on := range []bool{true, false} {
		cfg := testCfg("one")
		cfg.Sinks[0].Summary = true
		q := newEmitter(t, cfg)
		q.Emit(Applied, Data{SHA: sha2, Deployment: "d1", Summary: &state.Summary{Version: 1, OK: 1}})
		p := &fakePub{answers: []PublishOut{{Result: Retry}, {Result: Accepted}}}
		c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)}
		for range 2 {
			if err := deliverer(q, p, c).Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			cfg.Sinks[0].Summary = on
			c.t = c.t.Add(time.Hour)
		}
		if len(p.seen) != 2 || p.seen[0].Event.Data.Summary == nil || (p.seen[1].Event.Data.Summary != nil) != on || p.seen[1].Event.Data.SHA != sha2 {
			t.Fatalf("still on %v: %+v", on, p.seen)
		}
	}
}

// Root's queue and state can be read by root only: the folders are 0700
// and the files 0600, owned by root. The sink's user gets its event on
// stdin; it never reads a file of root.
func TestQueueIsRootOnly(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	if err := os.Chmod(filepath.Dir(q.Dir), 0o711); err != nil {
		t.Fatal(err)
	}
	q.Emit(Applied, Data{SHA: sha2})
	err := filepath.Walk(q.Dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		st := fi.Sys().(*syscall.Stat_t)
		if int(st.Uid) != os.Geteuid() {
			t.Errorf("%s: uid %d", p, st.Uid)
		}
		want := os.FileMode(0o600)
		if fi.IsDir() {
			want = 0o700
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s: mode %o, want %o", p, fi.Mode().Perm(), want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A full queue loses the new event, counts it, and never fails.
func TestFullQueueRecordsTheLoss(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	q.Emit(Applied, Data{SHA: sha2})
	dir := filepath.Join(q.Dir, "one")
	for i := 2; i <= MaxQueue; i++ {
		if err := os.WriteFile(filepath.Join(dir, eventName(uint64(i))), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	q.Emit(Applied, Data{SHA: sha2})
	q.Emit(Applied, Data{SHA: sha2})
	if n, _ := countEvents(dir); n != MaxQueue {
		t.Fatalf("%d events", n)
	}
	if lost := readCount(filepath.Join(dir, lostFile)); lost != 2 {
		t.Fatalf("lost %d", lost)
	}
	l := Lines(q.Cfg, filepath.Dir(q.Dir))
	if len(l) != 1 || !strings.Contains(l[0], "2 events lost (the queue was full)") {
		t.Fatal(l)
	}
}

// fakePub is a sink plugin in Go: it answers what its script says.
type fakePub struct {
	mu      sync.Mutex
	answers []PublishOut // one per call; the last is kept
	errs    []error
	seen    []PublishIn
	block   chan struct{}
	onCall  func() // runs during each call, for example to move a clock
}

func (f *fakePub) Call(ctx context.Context, id, op string, in, out any) error {
	f.mu.Lock()
	n := len(f.seen)
	f.seen = append(f.seen, in.(PublishIn))
	var ans PublishOut
	if n < len(f.answers) {
		ans = f.answers[n]
	} else if len(f.answers) > 0 {
		ans = f.answers[len(f.answers)-1]
	} else {
		ans = PublishOut{Result: Accepted}
	}
	var err error
	if n < len(f.errs) {
		err = f.errs[n]
	}
	f.mu.Unlock()
	if f.onCall != nil {
		f.onCall()
	}
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return &plugin.Error{ID: id, Op: op, Reason: "stopped"}
		}
	}
	if err != nil {
		return err
	}
	*(out.(*PublishOut)) = ans
	return nil
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func deliverer(q *Emitter, p Publisher, c *clock) *Deliverer {
	return &Deliverer{Cfg: q.Cfg, Dir: q.Dir, UID: q.UID, Plugin: p, Log: quiet(), Now: c.now}
}

func TestDeliverInOrderWithRemoteIDs(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	q.Emit(ApplyStarted, Data{SHA: sha2, Deployment: "d1"})
	q.Emit(Applied, Data{SHA: sha2, Deployment: "d1"})
	q.Emit(ApplyStarted, Data{SHA: sha1, Deployment: "d2"})
	p := &fakePub{answers: []PublishOut{{Result: Accepted, RemoteID: "gh-7"}, {Result: Accepted}, {Result: Accepted}}}
	c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)}
	if err := deliverer(q, p, c).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(p.seen) != 3 || p.seen[0].Event.Data.Event != ApplyStarted || p.seen[1].Event.Data.Event != Applied {
		t.Fatalf("seen %+v", p.seen)
	}
	if p.seen[0].RemoteID != "" || p.seen[1].RemoteID != "gh-7" || p.seen[2].RemoteID != "" {
		t.Fatalf("remote ids %q %q %q", p.seen[0].RemoteID, p.seen[1].RemoteID, p.seen[2].RemoteID)
	}
	if string(p.seen[0].Settings) != `{"url":"https://hooks.example.com/one"}` {
		t.Fatalf("settings %s", p.seen[0].Settings)
	}
	if n, _ := countEvents(filepath.Join(q.Dir, "one")); n != 0 {
		t.Fatalf("%d left", n)
	}
	l := Lines(q.Cfg, filepath.Dir(q.Dir))
	if !strings.Contains(l[0], "sink one: 0 waiting, 3 delivered, last OK 2026-12-04 08:00 UTC") {
		t.Fatal(l)
	}
}

func TestDeliverRetryKeepsOrderAndWaits(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	q.Emit(ApplyStarted, Data{SHA: sha2, Deployment: "d1"})
	q.Emit(Applied, Data{SHA: sha2, Deployment: "d1"})
	p := &fakePub{answers: []PublishOut{{Result: Retry, RemoteID: "gh-9", Reason: "HTTP 502\nsecond line"}, {Result: Accepted}}}
	c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)}
	d := deliverer(q, p, c)
	_ = d.Run(context.Background())
	if len(p.seen) != 1 {
		t.Fatalf("after a retry the next event was sent: %d calls", len(p.seen))
	}
	l := Lines(q.Cfg, filepath.Dir(q.Dir))
	if !strings.Contains(l[0], "2 waiting") || !strings.Contains(l[0], "last error 2026-12-04 08:00 UTC: apply_started: HTTP 502") || strings.Contains(l[0], "second line") {
		t.Fatal(l)
	}
	// Not due yet: nothing is called.
	c.t = c.t.Add(10 * time.Second)
	_ = d.Run(context.Background())
	if len(p.seen) != 1 {
		t.Fatal("a retry before its time")
	}
	c.t = c.t.Add(time.Minute)
	_ = d.Run(context.Background())
	if len(p.seen) != 3 || p.seen[1].Event.ID != p.seen[0].Event.ID || p.seen[1].RemoteID != "gh-9" {
		t.Fatalf("the retry is not the same event with its remote id: %+v", p.seen)
	}
}

func TestDeliverFailuresAreRetries(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	q.Emit(Applied, Data{SHA: sha2})
	p := &fakePub{errs: []error{&plugin.Error{ID: "x", Op: OpPublish, Reason: "timed out after 30s (timeout in the catalog)"}, errors.New("plugin example.tools/sink-one: the SHA-256 of /x is y")}}
	c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)}
	d := deliverer(q, p, c)
	_ = d.Run(context.Background())
	st, _ := ReadStatus(q.Dir, "one")
	if st.Head == nil || st.Head.Tries != 1 || !strings.Contains(st.LastError, "timed out") {
		t.Fatalf("%+v", st)
	}
	c.t = c.t.Add(time.Hour)
	_ = d.Run(context.Background())
	st, _ = ReadStatus(q.Dir, "one")
	if st.Head == nil || st.Head.Tries != 2 || !strings.Contains(st.LastError, "SHA-256") {
		t.Fatalf("%+v", st)
	}
	c.t = c.t.Add(time.Hour)
	_ = d.Run(context.Background())
	if st, _ = ReadStatus(q.Dir, "one"); st.Delivered != 1 || st.Head != nil {
		t.Fatalf("%+v", st)
	}
}

func TestDeliverRejectedAndOldAreDropped(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)}
	q.Now = c.now
	q.Emit(Applied, Data{SHA: sha2})
	q.Emit(Applied, Data{SHA: sha1})
	p := &fakePub{answers: []PublishOut{{Result: Rejected, Reason: "HTTP 422"}, {Result: Retry}}}
	d := deliverer(q, p, c)
	_ = d.Run(context.Background())
	if len(p.seen) != 2 {
		t.Fatalf("%d calls", len(p.seen))
	}
	c.t = c.t.Add(MaxAge)
	_ = d.Run(context.Background())
	st, _ := ReadStatus(q.Dir, "one")
	if st.Dropped != 2 || st.Head != nil || !strings.Contains(st.LastError, "dropped after 24 hours") {
		t.Fatalf("%+v", st)
	}
	if n, _ := countEvents(filepath.Join(q.Dir, "one")); n != 0 {
		t.Fatalf("%d left", n)
	}
}

// A stop in the middle (the unit is stopped, the host restarts) leaves
// the event in the queue; the next run sends it again, with the same id.
func TestDeliverRestartInTheMiddle(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	q.Emit(ApplyStarted, Data{SHA: sha2, Deployment: "d1"})
	q.Emit(Applied, Data{SHA: sha2, Deployment: "d1"})
	p := &fakePub{block: make(chan struct{})}
	c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = deliverer(q, p, c).Run(ctx); close(done) }()
	for {
		p.mu.Lock()
		n := len(p.seen)
		p.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if n, _ := countEvents(filepath.Join(q.Dir, "one")); n != 2 {
		t.Fatalf("%d left after the stop", n)
	}
	p2 := &fakePub{}
	if err := deliverer(q, p2, c).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(p2.seen) != 2 || p2.seen[0].Event.ID != p.seen[0].Event.ID {
		t.Fatalf("after the restart: %+v", p2.seen)
	}
}

// Two deliveries never run at once: the second ends at once.
func TestDeliverLock(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	q.Emit(Applied, Data{SHA: sha2})
	p := &fakePub{block: make(chan struct{})}
	c := &clock{t: time.Now()}
	done := make(chan struct{})
	go func() { _ = deliverer(q, p, c).Run(context.Background()); close(done) }()
	for {
		p.mu.Lock()
		n := len(p.seen)
		p.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	p2 := &fakePub{}
	start := time.Now()
	if err := deliverer(q, p2, c).Run(context.Background()); err != nil || len(p2.seen) != 0 || time.Since(start) > time.Second {
		t.Fatalf("a second delivery ran: %v %d", err, len(p2.seen))
	}
	close(p.block)
	<-done
}

func TestBackoff(t *testing.T) {
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute}
	for i, w := range want {
		if b := backoff(i + 1); b != w {
			t.Fatalf("try %d: %s", i+1, b)
		}
	}
	if backoff(40) != time.Hour {
		t.Fatal(backoff(40))
	}
}

// The example catalog of contrib/ is valid.
func TestExampleCatalog(t *testing.T) {
	b, err := os.ReadFile("../../contrib/examples/plugins.toml")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, plugin.File)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := plugin.Load(p, uint32(os.Geteuid()), plugin.Builtins)
	if err != nil {
		t.Fatal(err)
	}
	if c.Find("example.tools/sink-example") == nil || c.Find(HTTP) == nil || !c.Find(HTTP).Builtin {
		t.Fatalf("%+v", c.Plugins)
	}
}

func TestRemoteIDIsCapped(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	q.Emit(ApplyStarted, Data{SHA: sha2, Deployment: "d1"})
	p := &fakePub{answers: []PublishOut{{Result: Accepted, RemoteID: strings.Repeat("x", MaxRemoteID+1)}, {Result: Accepted}}}
	c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)}
	_ = deliverer(q, p, c).Run(context.Background())
	st, _ := ReadStatus(q.Dir, "one")
	if len(st.Remote) != 0 || st.Head == nil || !strings.Contains(st.LastError, "remote_id") {
		t.Fatalf("%+v", st)
	}
}

// A lost seq file goes on after the newest waiting event.
func TestSequenceAfterALostSeqFile(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	q.Emit(Applied, Data{SHA: sha2})
	q.Emit(Applied, Data{SHA: sha2})
	if err := os.Remove(filepath.Join(q.Dir, seqFile)); err != nil {
		t.Fatal(err)
	}
	q.Emit(Applied, Data{SHA: sha2})
	l, _ := events(filepath.Join(q.Dir, "one"))
	if len(l) != 3 || l[2] != eventName(3) {
		t.Fatal(l)
	}
}

func TestRepoOfHasNoHostPath(t *testing.T) {
	for in, want := range map[string]string{
		"/srv/git/config-repo.git":                       "",
		"file:///srv/git/config-repo.git":                "",
		"config-repo":                                    "",
		"git@git.example.com:owner/config-repo.git":      "git@git.example.com:owner/config-repo.git",
		"ssh://git@git.example.com/owner/config-repo":    "ssh://git@git.example.com/owner/config-repo",
		"https://user:pw@git.example.com/owner/repo.git": "https://git.example.com/owner/repo.git",
		"ssh://git:pw@git.example.com/owner/repo.git":    "ssh://git@git.example.com/owner/repo.git",
	} {
		if got := repoOf(in); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

// A plugin that fails describe: its events wait, and are dropped after
// 24 hours like any retry.
func TestDescribeFailureIsARetryWithExpiry(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)}
	q.Now = c.now
	q.Emit(Applied, Data{SHA: sha2})
	cat := &plugin.Catalog{}
	caller := &plugin.Caller{Catalog: cat}
	d := deliverer(q, caller, c)
	_ = d.Run(context.Background())
	st, _ := ReadStatus(q.Dir, "one")
	if st.Head == nil || !strings.Contains(st.LastError, "not in the catalog") {
		t.Fatalf("%+v", st)
	}
	c.t = c.t.Add(MaxAge + time.Hour)
	_ = d.Run(context.Background())
	if st, _ = ReadStatus(q.Dir, "one"); st.Dropped != 1 {
		t.Fatalf("%+v", st)
	}
}

// A plugin that uses up the time of its sink: a retry that counts, and
// the next sink still gets its own time.
func TestBudgetIsARetryAndShared(t *testing.T) {
	q := newEmitter(t, testCfg("one", "two"))
	q.Emit(Applied, Data{SHA: sha2})
	p := &blockFirst{}
	c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)}
	d := deliverer(q, p, c)
	d.Budget = 400 * time.Millisecond
	_ = d.Run(context.Background())
	st, _ := ReadStatus(q.Dir, "one")
	if st.Head == nil || st.Head.Tries != 1 {
		t.Fatalf("one: %+v", st)
	}
	if st2, _ := ReadStatus(q.Dir, "two"); st2.Delivered != 1 {
		t.Fatalf("two did not get its time: %+v", st2)
	}
}

// blockFirst blocks the sink "one" until its time is up, and accepts the
// others.
type blockFirst struct{}

func (blockFirst) Call(ctx context.Context, id, op string, in, out any) error {
	if id == "example.tools/sink-one" {
		<-ctx.Done()
		return &plugin.Error{ID: id, Op: op, Reason: "timed out"}
	}
	*(out.(*PublishOut)) = PublishOut{Result: Accepted}
	return nil
}

// A rejected answer with a remote id keeps it (a create that the remote
// took, and then a refused status), so the next event of the deployment
// does not create it twice. An empty id keeps the one before.
func TestRejectedAnswerMayKeepARemoteID(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	q.Emit(ApplyStarted, Data{SHA: sha2, Deployment: "d1"})
	q.Emit(Applied, Data{SHA: sha2, Deployment: "d1"})
	q.Emit(Applied, Data{SHA: sha2, Deployment: "d1"})
	q.Emit(Applied, Data{SHA: sha2, Deployment: "d1"})
	p := &fakePub{answers: []PublishOut{{Result: Rejected, RemoteID: "gh-1"}, {Result: Rejected}, {Result: Accepted}, {Result: Accepted}}}
	c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)}
	if err := deliverer(q, p, c).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(p.seen) != 4 || p.seen[1].RemoteID != "gh-1" || p.seen[2].RemoteID != "gh-1" {
		t.Fatalf("the remote id of a rejected answer was not kept: %+v", p.seen)
	}
}

// The wait before a retry counts from the end of the call: a call that
// takes longer than the first wait does not use it up.
func TestRetryWaitCountsFromTheEndOfTheCall(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	q.Emit(Applied, Data{SHA: sha2})
	c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)}
	p := &fakePub{answers: []PublishOut{{Result: Retry}}, onCall: func() { c.t = c.t.Add(45 * time.Second) }}
	_ = deliverer(q, p, c).Run(context.Background())
	st, _ := ReadStatus(q.Dir, "one")
	if st.Head == nil || !st.Head.Next.Equal(c.t.Add(backoff(1))) {
		t.Fatalf("next try %v, want %v", st.Head, c.t.Add(backoff(1)))
	}
}

func TestSourceIsEscaped(t *testing.T) {
	for host, want := range map[string]string{
		"example-host":       "pullgate://example-host/one",
		"example host/a:b@c": "pullgate://example-host-a-b-c/one",
	} {
		got := Source(host, "one")
		if got != want {
			t.Fatalf("Source(%q) = %q, want %q", host, got, want)
		}
		u, err := url.Parse(got)
		if err != nil || u.Scheme != "pullgate" || u.Path != "/one" {
			t.Fatalf("%q is not a pullgate URI with the path /one: %+v %v", got, u, err)
		}
	}
}

func TestEventCheck(t *testing.T) {
	good := Event{SpecVersion: "1.0", ID: "a1", Source: "pullgate://example-host/one", Type: TypeOf(Applied), Time: time.Now(), Data: Data{Event: Applied, Instance: "one"}}
	if err := good.Check(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Event){
		"empty":          func(e *Event) { *e = Event{} },
		"no id":          func(e *Event) { e.ID = "" },
		"other spec":     func(e *Event) { e.SpecVersion = "0.3" },
		"type and event": func(e *Event) { e.Type = TypeOf(Failed) },
		"no instance":    func(e *Event) { e.Data.Instance = "" },
		"no time":        func(e *Event) { e.Time = time.Time{} },
		"no data.event":  func(e *Event) { e.Data.Event = ""; e.Type = TypeOf("") },
	} {
		e := good
		change(&e)
		if e.Check() == nil {
			t.Errorf("%s: the event passed", name)
		}
	}
}

// A state folder that another user can write is refused: no delivery
// runs and no plugin is called.
func TestDeliverRefusesAnUnsafeStateDir(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	q.Emit(Applied, Data{SHA: sha2})
	inst := filepath.Dir(q.Dir)
	if err := os.Chmod(inst, 0o777); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(inst, 0o700) }()
	p := &fakePub{}
	c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)}
	err := deliverer(q, p, c).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not safe") || len(p.seen) != 0 {
		t.Fatalf("err %v, %d calls", err, len(p.seen))
	}
}

// The old [github] block runs its builtin sink-github as the owner of the
// gate files; an entry of plugins.toml, and a new [[sink]], keep their
// user.
func TestLegacyUser(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	cat := &plugin.Catalog{Plugins: []plugin.Entry{Builtin("sink-github"), Builtin("sink-http")}}
	cat.Plugins[0].Builtin, cat.Plugins[1].Builtin = true, true
	cfg := &config.Instance{Sinks: []config.Sink{{Name: "github", Plugin: GitHub, Legacy: true}, {Name: "hooks", Plugin: HTTP}}}
	Legacy(cat, cfg, uint32(os.Geteuid()))
	if cat.Find(GitHub).User != me.Username || cat.Find(HTTP).User != DefaultUser {
		t.Fatalf("%+v", cat.Plugins)
	}
	cat = &plugin.Catalog{Plugins: []plugin.Entry{Builtin("sink-github")}} // from plugins.toml
	Legacy(cat, cfg, 0)
	if cat.Find(GitHub).User != DefaultUser {
		t.Fatal("an entry of plugins.toml must keep its user")
	}
	cat = &plugin.Catalog{Plugins: []plugin.Entry{Builtin("sink-github")}}
	cat.Plugins[0].Builtin = true
	Legacy(cat, &config.Instance{Sinks: []config.Sink{{Name: "github", Plugin: GitHub}}}, 0)
	if cat.Find(GitHub).User != DefaultUser {
		t.Fatal("a new [[sink]] must keep the sink's user")
	}
	Legacy(cat, cfg, 0)
	if cat.Find(GitHub).User != "root" {
		t.Fatal("as root, the old block runs as root")
	}
}

// A plugin's alert is kept cleaned (one line, printable, cut), is due
// once a day, is cleared by an accepted post, and is not due when its
// time cannot be written.
func TestAlerts(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	q.Emit(ApplyStarted, Data{SHA: sha2, Deployment: "d1"})
	q.Emit(Applied, Data{SHA: sha2, Deployment: "d1"})
	hostile := "<b>tap</b> here\nsecond line " + strings.Repeat("x", 500)
	p := &fakePub{answers: []PublishOut{{Result: Retry, Reason: "refused", Alert: hostile}}}
	c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)}
	if err := deliverer(q, p, c).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	state := filepath.Dir(q.Dir)
	a := Alerts(q.Cfg, state, c.t)
	if len(a) != 1 || !strings.HasPrefix(a[0], "sink one: <b>tap</b> here") || strings.Contains(a[0], "second line") || len([]rune(a[0])) > plugin.MaxReason+20 {
		t.Fatalf("%q", a)
	}
	if a := Alerts(q.Cfg, state, c.t.Add(time.Hour)); len(a) != 0 {
		t.Fatalf("again within a day: %q", a)
	}
	// An alert whose time cannot be written is not due: never twice.
	c.t = c.t.Add(2 * time.Hour)
	if err := deliverer(q, p, c).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(q.Dir, "one")
	if os.Geteuid() != 0 { // root writes through 0500
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		if a := Alerts(q.Cfg, state, c.t.Add(25*time.Hour)); len(a) != 0 {
			t.Fatalf("not written, yet due: %q", a)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if a := Alerts(q.Cfg, state, c.t.Add(25*time.Hour)); len(a) != 1 {
		t.Fatalf("after a day: %q", a)
	}
	// An accepted post with no alert clears it.
	p.answers = []PublishOut{{Result: Accepted}}
	c.t = c.t.Add(26 * time.Hour)
	if err := deliverer(q, p, c).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a := Alerts(q.Cfg, state, c.t.Add(48*time.Hour)); len(a) != 0 {
		t.Fatalf("cleared: %q", a)
	}
}

// A bad answer (an unknown result, a remote_id that is too long) changes
// neither the remote id nor the alert.
func TestBadAnswerKeepsTheRecord(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	q.Emit(ApplyStarted, Data{SHA: sha2, Deployment: "d1"})
	c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)}
	p := &fakePub{answers: []PublishOut{{Result: Retry, RemoteID: "gh-1"}}}
	if err := deliverer(q, p, c).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []PublishOut{
		{Result: "maybe", RemoteID: "gh-2", Alert: "from an unknown result"},
		{Result: Retry, RemoteID: strings.Repeat("r", MaxRemoteID+1), Alert: "from a long remote id"},
	} {
		c.t = c.t.Add(2 * time.Hour)
		p.answers = []PublishOut{bad}
		if err := deliverer(q, p, c).Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		st, err := ReadStatus(q.Dir, "one")
		if err != nil || st.Alert != "" || st.remote("d1") != "gh-1" {
			t.Fatalf("%+v: %+v %v", bad, st, err)
		}
	}
}

// The time of the last notice keeps its fraction of a second, so the next
// one is never less than a day later.
func TestAlertsSubSecond(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	q.Emit(ApplyStarted, Data{SHA: sha2, Deployment: "d1"})
	c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 900_000_000, time.UTC)}
	p := &fakePub{answers: []PublishOut{{Result: Retry, Alert: "refused"}}}
	if err := deliverer(q, p, c).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	state := filepath.Dir(q.Dir)
	if a := Alerts(q.Cfg, state, c.t); len(a) != 1 {
		t.Fatal(a)
	}
	c.t = c.t.Add(AlertEvery - 800*time.Millisecond)
	if err := deliverer(q, p, c).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a := Alerts(q.Cfg, state, c.t); len(a) != 0 {
		t.Fatalf("less than a day: %q", a)
	}
}

// An accepted answer with a remote id and no alert ends the alert; an
// accepted answer with no id (the sink sent nothing) leaves it.
func TestAlertEndsWhenTheRemoteTakesAnEvent(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	q.Emit(Approved, Data{SHA: sha2})
	q.Emit(ApplyStarted, Data{SHA: sha2, Deployment: "d1"})
	q.Emit(Applied, Data{SHA: sha2, Deployment: "d1"})
	c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)}
	p := &fakePub{answers: []PublishOut{{Result: Retry, Alert: "refused"}}}
	if err := deliverer(q, p, c).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.answers = []PublishOut{{Result: Accepted}}
	c.t = c.t.Add(time.Hour)
	q.Emit(Paused, Data{})
	// Approved, then the retried events: all accepted, none with an id.
	if err := deliverer(q, p, c).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st, _ := ReadStatus(q.Dir, "one"); st.Alert == "" {
		t.Fatal("an accepted event with no id must leave the alert")
	}
	q.Emit(RollbackStarted, Data{SHA: sha1, Deployment: "d2"})
	p.answers = []PublishOut{{Result: Accepted, RemoteID: "gh-9@x/in_progress"}}
	if err := deliverer(q, p, c).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st, _ := ReadStatus(q.Dir, "one"); st.Alert != "" {
		t.Fatal("the remote took an event: the alert ends")
	}
}

// A time of the last notice in the future (a clock that went back) does
// not mute the alert.
func TestAlertsAfterTheClockWentBack(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	q.Emit(ApplyStarted, Data{SHA: sha2, Deployment: "d1"})
	c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)}
	p := &fakePub{answers: []PublishOut{{Result: Retry, Alert: "refused"}}}
	if err := deliverer(q, p, c).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	state := filepath.Dir(q.Dir)
	if a := Alerts(q.Cfg, state, c.t.Add(30*24*time.Hour)); len(a) != 1 {
		t.Fatal(a)
	}
	// The clock goes back a month: the alert is due again.
	if a := Alerts(q.Cfg, state, c.t); len(a) != 1 {
		t.Fatalf("muted by a time in the future: %q", a)
	}
}

// The reason of a rejected event stays in the status line after a later
// accepted event; a retry that later passed does not.
func TestStatusKeepsTheReasonOfADrop(t *testing.T) {
	q := newEmitter(t, testCfg("one"))
	q.Emit(ApplyStarted, Data{SHA: sha2, Deployment: "d1"})
	q.Emit(Resumed, Data{})
	p := &fakePub{answers: []PublishOut{{Result: Rejected, Reason: "HTTP 422"}, {Result: Accepted}}}
	c := &clock{t: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)}
	if err := deliverer(q, p, c).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if l := Lines(q.Cfg, filepath.Dir(q.Dir)); !strings.Contains(l[0], "last error") || !strings.Contains(l[0], "HTTP 422") {
		t.Fatal(l)
	}
}
