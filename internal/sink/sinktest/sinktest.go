//go:build linux

// Package sinktest is the conformance suite of the sink contract
// (DESIGN.md section 28). Every sink plugin passes it, the ones that
// pullgate ships and any other: bad JSON, a timeout, retry, rejected, a
// duplicate delivery and a restart in the middle.
package sinktest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/sink"
)

// The modes of a fake remote.
const (
	OK     = "ok"     // accept the event
	Fail   = "fail"   // a failure worth a retry (HTTP 503)
	Reject = "reject" // a final refusal (HTTP 422)
	Hang   = "hang"   // answer after the plugin's timeout
)

// Remote is the fake service behind a sink.
type Remote interface {
	// Mode sets what the remote does with the next requests.
	Mode(m string)
	// Accepted are the keys (Harness.Key, by default the event ids) of
	// what the remote recorded, in order: each event once, also when the
	// plugin sent it twice (the receiver drops a duplicate by its id, or
	// the plugin uses its remote_id).
	Accepted() []string
}

// Harness is one sink under test.
type Harness struct {
	ID         string   // the plugin ID
	Program    string   // the plugin program; the suite copies it to a safe folder
	Args       []string // its fixed arguments before the operation
	Settings   map[string]any
	SecretFile string
	Remote     Remote
	// Events are made with this data; a sink may need a SHA and so on.
	Data sink.Data
	// Key is what the remote records for an event (Remote.Accepted);
	// nil is the event id.
	Key func(ev sink.Event) string
}

func (s *suite) key(ev sink.Event) string {
	if s.h.Key != nil {
		return s.h.Key(ev)
	}
	return ev.ID
}

type suite struct {
	h      Harness
	caller *plugin.Caller
	path   string
	cfg    *config.Instance
	state  string
}

// Run runs the conformance suite on h.
func Run(t *testing.T, h Harness) {
	t.Helper()
	s := setup(t, h)
	t.Run("describe", s.describe)
	t.Run("bad JSON", s.badJSON)
	t.Run("accepted", s.accepted)
	t.Run("an approver", s.approver)
	t.Run("retry", s.retry)
	t.Run("rejected", s.rejected)
	t.Run("timeout", s.timeout)
	t.Run("duplicate delivery", s.duplicate)
	t.Run("restart in the middle", s.restart)
}

func setup(t *testing.T, h Harness) *suite {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(h.Program)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "plugin")
	if err := os.WriteFile(p, b, 0o700); err != nil { //nolint:gosec // the plugin is a program
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	args := ""
	for _, a := range h.Args {
		args += fmt.Sprintf("%q, ", a)
	}
	cat := fmt.Sprintf("[[plugin]]\nid = %q\ntype = \"sink\"\npath = %q\nargs = [%s]\nversion = \"test\"\nsha256 = %q\ntimeout = \"2s\"\nuser = %q\n",
		h.ID, p, strings.TrimSuffix(args, ", "), hex.EncodeToString(sum[:]), me.Username)
	cp := filepath.Join(dir, plugin.File)
	if err := os.WriteFile(cp, []byte(cat), 0o600); err != nil { //nolint:gosec // the test.s own folder
		t.Fatal(err)
	}
	c, err := plugin.Load(cp, uint32(os.Geteuid()), nil) //nolint:gosec // a uid fits
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Instance{Name: "config-repo", Host: "example-host"}
	cfg.Repo.URL = "ssh://git@git.example.com/owner/config-repo.git"
	cfg.Sinks = []config.Sink{{Name: "under-test", Plugin: h.ID, SecretFile: h.SecretFile, Settings: h.Settings}}
	st := filepath.Join(dir, "state")
	if err := os.Mkdir(st, 0o700); err != nil {
		t.Fatal(err)
	}
	return &suite{h: h, path: p, cfg: cfg, state: st, caller: &plugin.Caller{Catalog: c, UID: uint32(os.Geteuid()), Version: "test", Rules: plugin.Rules{SameUserOK: true}}} //nolint:gosec // a uid fits
}

func (s *suite) event(name string) sink.Event {
	d := s.h.Data
	d.Event, d.Instance, d.Host, d.Repo = name, "config-repo", "example-host", s.cfg.Repo.URL
	if d.Deployment == "" {
		d.Deployment = sink.NewID()
	}
	return sink.Event{SpecVersion: "1.0", ID: sink.NewID(), Source: "pullgate://example-host/config-repo", Type: sink.TypeOf(name), Time: time.Now().UTC(), DataContentType: "application/json", Data: d}
}

func (s *suite) publish(t *testing.T, ev sink.Event, remote string) (sink.PublishOut, error) {
	t.Helper()
	settings, err := jsonOf(s.h.Settings)
	if err != nil {
		t.Fatal(err)
	}
	var out sink.PublishOut
	err = s.caller.Call(context.Background(), s.h.ID, sink.OpPublish, sink.PublishIn{Event: ev, RemoteID: remote, Settings: settings, SecretFile: s.h.SecretFile}, &out)
	return out, err
}

func (s *suite) describe(t *testing.T) {
	d, err := s.caller.DescribeCheck(context.Background(), s.h.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Can) == 0 {
		t.Fatal("describe says nothing in can")
	}
	for _, c := range d.Can {
		if !slices.Contains([]string{sink.CanDeployment, sink.CanCommitStatus, sink.CanEvent, sink.CanPromotion}, c) {
			t.Fatalf("describe: %q is not a word of the sink contract", c)
		}
	}
	if slices.Contains(d.Can, sink.CanPromotion) != d.Has(sink.OpPromotion) {
		t.Fatal("describe: can promotion and the operation promotion go together")
	}
	if d.Has(sink.OpPromotion) {
		// A request that is not whole is a wait, never a verdict, and
		// reaches nothing (DESIGN.md section 26).
		settings, _ := jsonOf(s.h.Settings)
		before := len(s.h.Remote.Accepted())
		for _, in := range []sink.PromotionIn{
			{Settings: settings, SecretFile: s.h.SecretFile, SHA: s.h.Data.SHA, Now: time.Now()},
			{Settings: settings, SecretFile: s.h.SecretFile, From: "test-host", SHA: "abc", Now: time.Now()},
			{Settings: settings, SecretFile: s.h.SecretFile, From: "test-host", SHA: s.h.Data.SHA},
		} {
			var out sink.PromotionOut
			if err := s.caller.Call(context.Background(), s.h.ID, sink.OpPromotion, in, &out); err != nil || out.Verdict != sink.PromoWait {
				t.Fatalf("promotion of a bad request: %v %+v", err, out)
			}
		}
		if len(s.h.Remote.Accepted()) != before {
			t.Fatal("promotion changed the remote")
		}
	}
	if d.Has(sink.OpCheck) {
		var out sink.CheckOut
		settings, _ := jsonOf(s.h.Settings)
		if err := s.caller.Call(context.Background(), s.h.ID, sink.OpCheck, sink.CheckIn{Settings: settings, SecretFile: s.h.SecretFile}, &out); err != nil || !out.OK {
			t.Fatalf("check: %v %+v", err, out)
		}
	}
}

// Bad JSON on stdin is a non-zero exit with a reason, and nothing goes to
// the remote.
func (s *suite) badJSON(t *testing.T) {
	before := len(s.h.Remote.Accepted())
	for _, in := range []string{"not json", `{"contract":"sink","contract_version":1,"op":"publish","plugin_id":"x","data":{"event":5}}`, `{"op":"publish"}`, "",
		// Good JSON, but no event: an empty event and data null.
		`{"contract":"sink","contract_version":1,"op":"publish","plugin_id":"x","data":{"event":{}}}`,
		`{"contract":"sink","contract_version":1,"op":"publish","plugin_id":"x","data":null}`} {
		cmd := exec.CommandContext(context.Background(), s.path, append(slices.Clone(s.h.Args), sink.OpPublish)...) //nolint:gosec // the plugin under test
		cmd.Stdin = strings.NewReader(in)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || strings.TrimSpace(stderr.String()) == "" {
			t.Fatalf("input %q: want a non-zero exit with a reason, got %v, stderr %q", in, err, stderr.String())
		}
	}
	if len(s.h.Remote.Accepted()) != before {
		t.Fatal("bad input reached the remote")
	}
}

func (s *suite) accepted(t *testing.T) {
	s.h.Remote.Mode(OK)
	ev := s.event(sink.Applied)
	out, err := s.publish(t, ev, "")
	if err != nil || out.Result != sink.Accepted {
		t.Fatalf("%v %+v", err, out)
	}
	if a := s.h.Remote.Accepted(); len(a) == 0 || a[len(a)-1] != s.key(ev) {
		t.Fatalf("the remote did not record %s: %v", s.key(ev), a)
	}
}

// approver: approved, skipped and apply_started carry the name of the
// approver (DESIGN.md section 28). A sink takes them as every event.
func (s *suite) approver(t *testing.T) {
	s.h.Remote.Mode(OK)
	for _, name := range []string{sink.Approved, sink.Skipped, sink.ApplyStarted} {
		ev := s.event(name)
		ev.Data.Approver = "second-admin"
		out, err := s.publish(t, ev, "")
		if err != nil || out.Result != sink.Accepted {
			t.Fatalf("%s with an approver: %v %+v", name, err, out)
		}
	}
}

func (s *suite) retry(t *testing.T) {
	s.h.Remote.Mode(Fail)
	out, err := s.publish(t, s.event(sink.Applied), "")
	if err != nil || out.Result != sink.Retry || out.Reason == "" {
		t.Fatalf("%v %+v", err, out)
	}
}

func (s *suite) rejected(t *testing.T) {
	s.h.Remote.Mode(Reject)
	out, err := s.publish(t, s.event(sink.Applied), "")
	if err != nil || out.Result != sink.Rejected || out.Reason == "" {
		t.Fatalf("%v %+v", err, out)
	}
}

// A remote that hangs: the call ends at the catalog's timeout, as a
// failure that the delivery tries again.
func (s *suite) timeout(t *testing.T) {
	s.h.Remote.Mode(Hang)
	start := time.Now()
	out, err := s.publish(t, s.event(sink.Applied), "")
	var pe *plugin.Error
	if err == nil && out.Result != sink.Retry {
		t.Fatalf("a hanging remote: %+v", out)
	}
	if err != nil && (!errors.As(err, &pe) || !strings.Contains(pe.Reason, "timed out")) {
		t.Fatalf("a hanging remote must end in the timeout of the catalog or a retry answer, not: %v", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("the timeout did not stop the plugin")
	}
	s.h.Remote.Mode(OK)
}

// The same event twice (a crash after the remote took it, before the
// queue forgot it): both are accepted, with the same event id.
func (s *suite) duplicate(t *testing.T) {
	s.h.Remote.Mode(OK)
	ev := s.event(sink.Applied)
	count := func() int {
		n := 0
		for _, id := range s.h.Remote.Accepted() {
			if id == s.key(ev) {
				n++
			}
		}
		return n
	}
	before := count()
	o1, err1 := s.publish(t, ev, "")
	o2, err2 := s.publish(t, ev, o1.RemoteID)
	if err1 != nil || err2 != nil || o1.Result != sink.Accepted || o2.Result != sink.Accepted {
		t.Fatalf("%v %v %+v %+v", err1, err2, o1, o2)
	}
	if n := count() - before; n != 1 {
		t.Fatalf("the remote recorded the event %d times, want once", n)
	}
}

// The whole delivery: a failing remote, a stop, a new run (a restart): every
// event arrives, in order, once accepted.
func (s *suite) restart(t *testing.T) {
	q := &sink.Emitter{Cfg: s.cfg, Dir: sink.Dir(s.state), UID: uint32(os.Geteuid()), Log: quiet()} //nolint:gosec // a uid fits
	dep := sink.NewID()
	d := s.h.Data
	d.Deployment = dep
	for _, n := range []string{sink.ApplyStarted, sink.Applied} {
		q.Emit(n, d)
	}
	var ids []string
	for _, ev := range queued(t, q.Dir) {
		ids = append(ids, s.key(ev))
	}
	s.h.Remote.Mode(Fail)
	run := func(now time.Time) {
		dl := &sink.Deliverer{Cfg: s.cfg, Dir: q.Dir, UID: q.UID, Plugin: s.caller, Log: quiet(), Now: func() time.Time { return now }}
		if err := dl.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	run(time.Now())
	s.h.Remote.Mode(OK)
	run(time.Now().Add(2 * time.Hour)) // the restart, after the retry time
	acc := s.h.Remote.Accepted()
	if len(acc) < 2 || !slices.Equal(acc[len(acc)-2:], ids) {
		t.Fatalf("the remote has %v, want %v at the end", acc, ids)
	}
	if left := queued(t, q.Dir); len(left) != 0 {
		t.Fatalf("%d events left", len(left))
	}
}

func queued(t *testing.T, dir string) []sink.Event {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(dir, "under-test"))
	if err != nil {
		t.Fatal(err)
	}
	var evs []sink.Event
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") || e.Name() == "status.json" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, "under-test", e.Name())) //nolint:gosec // the test's folder
		if err != nil {
			t.Fatal(err)
		}
		var ev sink.Event
		if err := jsonUnmarshal(b, &ev); err != nil {
			t.Fatal(err)
		}
		evs = append(evs, ev)
	}
	return evs
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func jsonOf(m map[string]any) (json.RawMessage, error) {
	if m == nil {
		return json.RawMessage("{}"), nil
	}
	return json.Marshal(m)
}

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }
