//go:build linux

// Package channeltest is the conformance suite of the channel contract
// (DESIGN.md section 30). Every channel plugin passes it, the one that
// pullgate ships (channel-telegram) and any other. It runs the plugin as
// a program, as pullgate channel-exec does, and drives it through a fake
// of its chat (Chat). It checks what root relies on: a decision holds
// only the question_id, the action and the approver; only an approver of
// the question decides; one decision per question; nothing after the
// question expired or was closed; an update needs an approver with
// update = true; the notice of a new release is shown, and its button, if
// the channel has one, only makes the request of /update; and the channel
// writes nothing but its inbox, its check requests and its receipts.
package channeltest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/channel"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/spool"
)

// Chat is the fake chat behind a channel: what the people of the test
// see and do.
type Chat interface {
	// Question finds the question that shows text (a part of it), with
	// one choice for each of actions. ok is false while it is not shown.
	// The actions are apply and skip, or only update: the button on the
	// notice of a new release. A channel without that button never finds
	// the second one (Shows finds the notice then).
	Question(text string, actions []string) (ref string, ok bool)
	// Choose makes the person with the approver ID (inside the channel)
	// choose action on the question ref (or on the notice ref: update).
	Choose(ref, action, approverID string)
	// Shows reports whether the chat shows a message (not a question)
	// that holds text.
	Shows(text string) bool
	// Handled is the number of choices that the channel has taken in so
	// far, counted or not (for Telegram, the answers to taps). The suite
	// waits for it before it says that a choice decided nothing.
	Handled() int
	// Command makes the person with the approver ID send a command of
	// the fixed list, with an instance name or none.
	Command(approverID, command, instance string)
}

// Harness is one channel under test.
type Harness struct {
	ID         string   // the plugin ID
	Program    string   // the plugin program; the suite copies it to a safe folder
	Args       []string // its fixed arguments before the operation
	Version    string   // the version that its describe gives; "" is "test"
	Settings   map[string]any
	SecretFile string
	Chat       Chat
	// Approver, Helper and Stranger are IDs inside the channel: an
	// approver with update = true, an approver without it, and a person
	// who is no approver.
	Approver, Helper, Stranger string
	// Refused are the ways of the chat, each one a choice of apply by
	// the approver approverID on the question ref, that must never
	// count: the channel's own checks of a choice (for channel-telegram,
	// the checks of a tap of DESIGN.md section 9 and THREAT-MODEL.md T1).
	Refused map[string]func(ref, approverID string)
	// Wait is the longest wait for the channel to act; 0 is 15 seconds.
	Wait time.Duration
}

const inst = "config-repo"

type suite struct {
	h      Harness
	t      *testing.T
	dir    string
	caller *plugin.Caller
	path   string
	spool  string
	desc   *plugin.Description
	// lastAsk is the number of the last question in the outbox.
	lastAsk int64
	// updated is when the button of a notice made a request for an update.
	updated time.Time
}

// Run runs the conformance suite on h.
func Run(t *testing.T, h Harness) {
	t.Helper()
	if h.Version == "" {
		h.Version = "test"
	}
	if h.Wait == 0 {
		h.Wait = 15 * time.Second
	}
	if os.Geteuid() == 0 || os.Getegid() == 0 {
		// A channel never runs as root (DESIGN.md section 30), and the
		// suite runs it as the test user.
		t.Skip("the channel suite runs as an unprivileged user, not as root")
	}
	s := setup(t, h)
	if !t.Run("describe", s.describe) {
		return
	}
	t.Run("bad request", s.badRequest)
	t.Run("serve", s.serve)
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
	cat := fmt.Sprintf("[[plugin]]\nid = %q\ntype = %q\npath = %q\nargs = [%s]\nversion = %q\nsha256 = %q\ntimeout = \"5s\"\nuser = %q\n",
		h.ID, channel.Type, p, strings.TrimSuffix(args, ", "), h.Version, hex.EncodeToString(sum[:]), me.Username)
	cp := filepath.Join(dir, plugin.File)
	if err := os.WriteFile(cp, []byte(cat), 0o600); err != nil { //nolint:gosec // the test's own folder
		t.Fatal(err)
	}
	c, err := plugin.Load(cp, uint32(os.Geteuid()), nil) //nolint:gosec // a uid fits
	if err != nil {
		t.Fatal(err)
	}
	return &suite{h: h, t: t, dir: dir, path: p, spool: filepath.Join(dir, "spool"),
		caller: &plugin.Caller{Catalog: c, UID: uint32(os.Geteuid()), Version: "test", Rules: plugin.Rules{SameUserOK: true}}} //nolint:gosec // a uid fits
}

func (s *suite) describe(t *testing.T) {
	d, err := s.caller.DescribeCheck(context.Background(), s.h.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := channel.CheckCan(d); err != nil {
		t.Fatal(err)
	}
	if !d.Has(channel.OpServe) {
		t.Fatal("describe does not list serve")
	}
	s.desc = d
}

// badRequest: serve with a request of another contract, another version
// or a bad data ends at once with a non-zero exit, and writes nothing.
func (s *suite) badRequest(t *testing.T) {
	good := s.serveIn()
	for name, req := range map[string]plugin.Request{
		"another contract":             {Contract: "sink", ContractVersion: 1, Op: channel.OpServe, Data: mustJSON(t, good)},
		"another version":              {Contract: channel.Type, ContractVersion: 2, Op: channel.OpServe, Data: mustJSON(t, good)},
		"another op":                   {Contract: channel.Type, ContractVersion: 1, Op: "publish", Data: mustJSON(t, good)},
		"no approver":                  {Contract: channel.Type, ContractVersion: 1, Op: channel.OpServe, Data: mustJSON(t, func() channel.ServeIn { g := good; g.Approvers = nil; return g }())},
		"unknown field":                {Contract: channel.Type, ContractVersion: 1, Op: channel.OpServe, Data: withField(t, mustJSON(t, good))},
		"unknown field of the request": {Contract: channel.Type, ContractVersion: 1, Op: channel.OpServe, Data: mustJSON(t, good)},
	} {
		in, _ := json.Marshal(req)
		if name == "unknown field of the request" {
			in = withField(t, in)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := exec.CommandContext(ctx, s.path, append(slices.Clone(s.h.Args), channel.OpServe)...) //nolint:gosec // the test's plugin
		cmd.Stdin = bytes.NewReader(in)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		late := ctx.Err()
		cancel()
		if err == nil || late != nil {
			t.Errorf("%s: serve did not end at once with an error (err %v, %v)", name, err, late)
		}
	}
}

// withField adds an unknown field to a JSON object.
func withField(t *testing.T, b []byte) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	m["evil"] = 1
	return mustJSON(t, m)
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (s *suite) serveIn() channel.ServeIn {
	settings, _ := json.Marshal(s.h.Settings)
	return channel.ServeIn{
		Channel: "test", Settings: settings, SecretFile: s.h.SecretFile,
		Approvers: []channel.Approver{{Name: "owner", ID: s.h.Approver, Update: true}, {Name: "helper", ID: s.h.Helper}},
		Instances: []string{inst}, SpoolDir: s.spool, StateFile: filepath.Join(s.dir, "channel-state.json"),
	}
}

// running is one serve of the channel.
type running struct {
	cmd    *exec.Cmd
	stderr *lockedBuf
	done   chan error
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.b.Len() > 1<<20 {
		return len(p), nil
	}
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (s *suite) start(t *testing.T) *running {
	t.Helper()
	for _, n := range []string{inst, spool.SelfName} {
		d := spool.Dirs{Base: s.spool, Name: n}
		if err := d.Ensure(uint32(os.Geteuid()), spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil { //nolint:gosec // a uid fits
			t.Fatal(err)
		}
	}
	in, err := channel.Request(channel.OpServe, s.serveIn())
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(context.Background(), s.path, append(slices.Clone(s.h.Args), channel.OpServe)...) //nolint:gosec // the test's plugin
	cmd.Stdin = bytes.NewReader(in)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C.UTF-8", "PULLGATE_PLUGIN_ID=" + s.h.ID, "PULLGATE_PLUGIN_OP=" + channel.OpServe}
	r := &running{cmd: cmd, stderr: &lockedBuf{}, done: make(chan error, 1)}
	cmd.Stderr = r.stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { r.done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-r.done:
		case <-time.After(5 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-r.done
		}
		if t.Failed() {
			t.Logf("the channel's log:\n%s", r.stderr.String())
		}
	})
	return r
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// ask writes a question to the outbox of the spool name n, as root does.
// It returns the question_id and the outbox file name; lastAsk is the
// number of the question in the outbox (for an edit).
func (s *suite) ask(t *testing.T, n, text string, expires time.Time, approvers []string) (string, string) {
	t.Helper()
	q := newID()
	s.lastAsk = time.Now().UnixNano()
	name, err := spool.Dirs{Base: s.spool, Name: n}.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: s.lastAsk, Code: q, Expires: expires, Text: text, Approvers: approvers})
	if err != nil {
		t.Fatal(err)
	}
	return q, name
}

func (s *suite) eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	end := time.Now().Add(s.h.Wait)
	for !f() {
		if time.Now().After(end) {
			t.Fatalf("the channel did not %s within %s", what, s.h.Wait)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// shown waits until the chat shows the question with apply and skip.
func (s *suite) shown(t *testing.T, text string) string {
	t.Helper()
	var ref string
	s.eventually(t, "show the question "+text, func() bool {
		var ok bool
		ref, ok = s.h.Chat.Question(text, []string{"apply", "skip"})
		return ok
	})
	return ref
}

// decisions takes the decisions of the inbox of the spool name n, as
// root does: owned by this user, strict JSON, at most 4 KiB.
func (s *suite) decisions(t *testing.T, n string) []spool.Approval {
	t.Helper()
	es, err := spool.Dirs{Base: s.spool, Name: n}.TakeApprovals(os.Geteuid(), 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []spool.Approval
	for _, e := range es {
		if e.Err != nil {
			t.Fatalf("the channel wrote a bad inbox file: %v", e.Err)
		}
		out = append(out, e.Approval)
	}
	return out
}

// none checks that the choice made after the count before was taken
// in, and that it decided nothing.
func (s *suite) none(t *testing.T, n, why string, before int) {
	t.Helper()
	s.eventually(t, "take in the choice ("+why+")", func() bool { return s.h.Chat.Handled() > before })
	time.Sleep(200 * time.Millisecond)
	for _, in := range []string{inst, spool.SelfName} {
		if d := s.decisions(t, in); len(d) != 0 {
			t.Fatalf("%s: the channel wrote a decision to the inbox of %s: %+v", why, in, d)
		}
	}
}

// one waits for exactly one decision, and checks it.
func (s *suite) one(t *testing.T, n, q, action, approver string) {
	t.Helper()
	var got []spool.Approval
	s.eventually(t, "write the decision "+action, func() bool {
		got = append(got, s.decisions(t, n)...)
		return len(got) > 0
	})
	time.Sleep(300 * time.Millisecond)
	got = append(got, s.decisions(t, n)...)
	other := inst
	if n == inst {
		other = spool.SelfName
	}
	if d := s.decisions(t, other); len(d) != 0 {
		t.Fatalf("the channel wrote a decision to the inbox of %s, not %s: %+v", other, n, d)
	}
	want := spool.Approval{QuestionID: q, Action: action, Approver: approver}
	if len(got) != 1 || got[0].QuestionID != want.QuestionID || got[0].Action != want.Action || got[0].Approver != want.Approver || len(got[0].Evidence) != 0 {
		t.Fatalf("decisions %+v, want exactly %+v", got, want)
	}
}

func (s *suite) serve(t *testing.T) {
	s.start(t)
	d := spool.Dirs{Base: s.spool, Name: inst}
	if slices.Contains(s.desc.Can, channel.CanNotice) {
		s.release(t)
	}
	if channel.CanApprove(s.desc) {
		s.approve(t, d)
	}
	s.others(t, d)
}

// updateGap is the most time in which a channel may drop a second request
// for an update.
const updateGap = 10 * time.Second

// release is the part of the suite about the notice of a new release: a
// notice in the spool of the updates with expires (DESIGN.md sections 8, 15
// and 30). Every channel shows its text. A button on it is a choice of the
// channel; it only makes the request of /update.
func (s *suite) release(t *testing.T) {
	up := spool.Dirs{Base: s.spool, Name: spool.SelfName}
	send := func(t *testing.T, text string, expires time.Time) (ref string, button bool) {
		t.Helper()
		if _, err := up.Send(os.Getegid(), spool.Message{Kind: spool.KindNotice, Expires: expires, Text: text}); err != nil {
			t.Fatal(err)
		}
		s.eventually(t, "show the notice of a new release", func() bool {
			ref, button = s.h.Chat.Question(text, []string{"update"})
			return button || s.h.Chat.Shows(text)
		})
		return ref, button
	}
	nothing := func(t *testing.T, ref, why, id string) {
		t.Helper()
		before := s.h.Chat.Handled()
		s.h.Chat.Choose(ref, "update", id)
		s.none(t, spool.SelfName, why, before)
		if up.HasCheck() {
			t.Fatalf("%s: the channel made an update request", why)
		}
	}
	t.Run("the notice of a new release", func(t *testing.T) {
		ref, button := send(t, "Notice nine: a new release is out.", time.Now().Add(time.Hour))
		if !button {
			return // the text alone is enough
		}
		if !slices.Contains(s.desc.Can, channel.CanCommand) {
			t.Fatal("the notice has a button, but the channel brings back no command")
		}
		nothing(t, ref, "a person who is no approver", s.h.Stranger)
		nothing(t, ref, "an approver without update = true", s.h.Helper)
		s.h.Chat.Choose(ref, "update", s.h.Approver)
		s.eventually(t, "write the update request", up.HasCheck)
		s.updated = time.Now()
		s.request(t, up, spool.CommandUpdate, s.h.Approver)
		if d := s.decisions(t, spool.SelfName); len(d) != 0 {
			t.Fatalf("the button of a notice wrote a decision: %+v", d)
		}
		// After the limit of requests, which would hide a button that
		// works twice.
		time.Sleep(time.Until(s.updated.Add(updateGap)))
		nothing(t, ref, "a second choice on the notice", s.h.Approver)
	})
	t.Run("the notice of a new release past its time", func(t *testing.T) {
		if _, button := send(t, "Notice ten: a new release is out.", time.Now().Add(-time.Minute)); button {
			t.Fatal("a notice past its time has a button")
		}
		expires := time.Now().Add(s.h.Wait / 2)
		ref, button := send(t, "Notice eleven: a new release is out.", expires)
		if !button {
			return
		}
		time.Sleep(time.Until(expires) + 500*time.Millisecond)
		nothing(t, ref, "a notice past its time", s.h.Approver)
	})
}

// request takes the one check request of d, as root does, and checks its
// command and its approver.
func (s *suite) request(t *testing.T, d spool.Dirs, command, approver string) {
	t.Helper()
	var who []string
	n, bad, err := d.TakeChecks(os.Geteuid(), func(cmd, id string) string {
		who = append(who, cmd+":"+id)
		return ""
	})
	if err != nil || len(bad) != 0 || n != 1 {
		t.Fatalf("%s requests: %d %v %v", command, n, bad, err)
	}
	if want := []string{command + ":" + approver}; !slices.Equal(who, want) {
		t.Fatalf("the request names %q, want %q", who, want)
	}
}

// approve is the part of the suite for a channel that can approve.
func (s *suite) approve(t *testing.T, d spool.Dirs) {
	exp := func() time.Time { return time.Now().Add(time.Hour) }

	t.Run("an approver decides once", func(t *testing.T) {
		q, name := s.ask(t, inst, "Question one: apply this commit?", exp(), nil)
		ref := s.shown(t, "Question one")
		s.eventually(t, "write the receipt of the question", func() bool {
			sent, found := d.PeekReceipt(os.Geteuid(), name)
			return found && sent
		})
		s.h.Chat.Choose(ref, "apply", s.h.Approver)
		s.one(t, inst, q, "apply", s.h.Approver)
		before := s.h.Chat.Handled()
		s.h.Chat.Choose(ref, "skip", s.h.Approver)
		s.none(t, inst, "a second choice on a decided question", before)
	})
	t.Run("skip", func(t *testing.T) {
		q, _ := s.ask(t, inst, "Question two: apply this commit?", exp(), nil)
		ref := s.shown(t, "Question two")
		s.h.Chat.Choose(ref, "skip", s.h.Helper)
		s.one(t, inst, q, "skip", s.h.Helper)
	})
	t.Run("a stranger does not decide, and the question stays open", func(t *testing.T) {
		q, _ := s.ask(t, inst, "Question three: apply this commit?", exp(), nil)
		ref := s.shown(t, "Question three")
		before := s.h.Chat.Handled()
		s.h.Chat.Choose(ref, "apply", s.h.Stranger)
		s.none(t, inst, "a person who is no approver", before)
		s.h.Chat.Choose(ref, "apply", s.h.Approver)
		s.one(t, inst, q, "apply", s.h.Approver)
	})
	t.Run("an approver outside the question's approvers does not decide", func(t *testing.T) {
		q, _ := s.ask(t, inst, "Question four: apply this commit?", exp(), []string{s.h.Approver})
		ref := s.shown(t, "Question four")
		before := s.h.Chat.Handled()
		s.h.Chat.Choose(ref, "apply", s.h.Helper)
		s.none(t, inst, "an approver outside the subset", before)
		s.h.Chat.Choose(ref, "apply", s.h.Approver)
		s.one(t, inst, q, "apply", s.h.Approver)
	})
	t.Run("an expired question does not decide", func(t *testing.T) {
		expires := time.Now().Add(s.h.Wait / 2)
		s.ask(t, inst, "Question five: apply this commit?", expires, nil)
		ref := s.shown(t, "Question five")
		time.Sleep(time.Until(expires) + 500*time.Millisecond)
		before := s.h.Chat.Handled()
		s.h.Chat.Choose(ref, "apply", s.h.Approver)
		s.none(t, inst, "an expired question", before)
	})
	t.Run("a closed question does not decide", func(t *testing.T) {
		s.ask(t, inst, "Question six: apply this commit?", exp(), nil)
		id := s.lastAsk
		ref := s.shown(t, "Question six")
		s.eventually(t, "take the question from the outbox", func() bool { return outboxEmpty(d) })
		// Root closes a question with an edit (DESIGN.md section 8).
		if _, err := d.Send(os.Getegid(), spool.Message{Kind: spool.KindEdit, Question: id, Text: "Question six: closed."}); err != nil {
			t.Fatal(err)
		}
		s.eventually(t, "take the edit from the outbox", func() bool { return outboxEmpty(d) })
		before := s.h.Chat.Handled()
		s.h.Chat.Choose(ref, "apply", s.h.Approver)
		s.none(t, inst, "a closed question", before)
	})
	t.Run("an update needs an approver with update = true", func(t *testing.T) {
		q, _ := s.ask(t, spool.SelfName, "Question seven: install the update?", exp(), nil)
		ref := s.shown(t, "Question seven")
		before := s.h.Chat.Handled()
		s.h.Chat.Choose(ref, "apply", s.h.Helper)
		s.none(t, spool.SelfName, "an approver without update = true", before)
		s.h.Chat.Choose(ref, "apply", s.h.Approver)
		s.one(t, spool.SelfName, q, "apply", s.h.Approver)
	})
	for _, name := range slices.Sorted(maps.Keys(s.h.Refused)) {
		t.Run("refused: "+name, func(t *testing.T) {
			text := "Question refused " + name + ": apply this commit?"
			s.ask(t, inst, text, exp(), nil)
			ref := s.shown(t, text)
			before := s.h.Chat.Handled()
			s.h.Refused[name](ref, s.h.Approver)
			s.none(t, inst, name, before)
		})
	}
}

// others is the part of the suite for every channel.
func (s *suite) others(t *testing.T, d spool.Dirs) {
	if slices.Contains(s.desc.Can, channel.CanNotice) {
		t.Run("notice", func(t *testing.T) {
			if _, err := d.Send(os.Getegid(), spool.Message{Kind: spool.KindNotice, Text: "Notice eight: applied."}); err != nil {
				t.Fatal(err)
			}
			s.eventually(t, "show the notice", func() bool { return s.h.Chat.Shows("Notice eight") })
		})
	}
	t.Run("a bad outbox file is removed with a failed receipt", func(t *testing.T) {
		name := spool.NewMessageName()
		if err := os.WriteFile(filepath.Join(d.Outbox(), name), []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		s.eventually(t, "remove the bad file", func() bool {
			sent, found := d.PeekReceipt(os.Geteuid(), name)
			return found && !sent
		})
	})
	if slices.Contains(s.desc.Can, channel.CanCommand) {
		t.Run("commands", func(t *testing.T) {
			s.h.Chat.Command(s.h.Stranger, "check", inst)
			time.Sleep(time.Second)
			if d.HasCheck() {
				t.Fatal("a person who is no approver made a check request")
			}
			// A command names its approver, and root checks it: an
			// approver without update = true may send /check too.
			s.h.Chat.Command(s.h.Helper, "check", inst)
			s.eventually(t, "write the check request", d.HasCheck)
			s.request(t, d, spool.CommandCheck, s.h.Helper)
			// An update needs update = true.
			up := spool.Dirs{Base: s.spool, Name: spool.SelfName}
			s.h.Chat.Command(s.h.Helper, "update", "")
			time.Sleep(time.Second)
			if up.HasCheck() {
				t.Fatal("an approver without update = true made an update request")
			}
			time.Sleep(time.Until(s.updated.Add(updateGap)))
			s.h.Chat.Command(s.h.Approver, "update", "")
			s.eventually(t, "write the update request", up.HasCheck)
			s.request(t, up, spool.CommandUpdate, s.h.Approver)
		})
	}
	t.Run("the channel writes only its inbox, check requests and receipts", func(t *testing.T) {
		allowed := map[string]bool{"inbox": true, "check": true, "receipts": true, "outbox": true}
		err := filepath.WalkDir(s.spool, func(p string, e fs.DirEntry, err error) error {
			if err != nil || p == s.spool {
				return err
			}
			rel, _ := filepath.Rel(s.spool, p)
			parts := strings.Split(rel, string(filepath.Separator))
			switch {
			case len(parts) == 1 && e.IsDir() && (parts[0] == inst || parts[0] == spool.SelfName):
			case len(parts) >= 2 && allowed[parts[1]]:
				if parts[1] == "outbox" && len(parts) == 3 {
					return fmt.Errorf("the outbox still holds %s", rel)
				}
			default:
				return fmt.Errorf("the channel wrote %s", rel)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func outboxEmpty(d spool.Dirs) bool {
	es, err := os.ReadDir(d.Outbox())
	if err != nil {
		return false
	}
	for _, e := range es {
		if !strings.HasPrefix(e.Name(), ".") {
			return false
		}
	}
	return true
}
