package selfupdate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/code6x/pullgate"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/spool"
)

// testMail is the approver of the second channel, with update = true.
const testMail = "444"

// withSecondChannel gives the rig a second channel, "mail", with its
// own spool (DESIGN.md section 30, "More than one channel").
func (r *rig) withSecondChannel() spool.Dirs {
	r.t.Helper()
	c := r.u.Cfg
	c.Channels = append(c.Channels, config.Channel{Name: "mail", Plugin: "channel-mail", User: "pullgate-mail"})
	c.Approvers = append(c.Approvers, config.Approver{Name: "mailer", Channel: "mail", ID: testMail, Update: true})
	own := spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}
	second := spool.Dirs{Base: config.ChannelSpool(c.SpoolDir, 1), Name: spool.SelfName}
	r.u.Channels = []Channel{{Name: "telegram", Spool: r.spool, Owners: own}, {Name: "mail", Spool: second, Owners: own}}
	if err := r.u.ensure(); err != nil {
		r.t.Fatal(err)
	}
	return second
}

func takeAll(t *testing.T, d spool.Dirs) []spool.Message {
	t.Helper()
	files, err := d.ReadOutbox()
	if err != nil {
		t.Fatal(err)
	}
	var out []spool.Message
	for _, f := range files {
		if f.Err != nil {
			t.Fatal(f.Err)
		}
		out = append(out, f.Message)
		if err := d.Done(f.Name); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// TestUpdateAskGoesToEveryChannel: the update question reaches each
// channel's outbox.
func TestUpdateAskGoesToEveryChannel(t *testing.T) {
	r := newRig(t)
	second := r.withSecondChannel()
	q := r.ask(release{version: "0.3.0"})
	m := one(t, takeAll(t, second), spool.KindAsk)
	if m.Code != q.Code || m.Text != q.Text {
		t.Fatalf("both channels must get the same question: %+v", m)
	}
}

// TestUpdateSkipWinsAcrossChannels: Apply on one channel and Skip on the
// other in one batch: nothing is installed, whatever the order.
func TestUpdateSkipWinsAcrossChannels(t *testing.T) {
	for _, skipOn := range []string{"telegram", "mail"} {
		t.Run(skipOn, func(t *testing.T) {
			r := newRig(t)
			second := r.withSecondChannel()
			q := r.ask(release{version: "0.3.0"})
			takeAll(t, second)
			first, other := "apply", "skip"
			if skipOn == "telegram" {
				first, other = "skip", "apply"
			}
			if err := r.spool.WriteApproval(spool.Approval{QuestionID: q.Code, Action: first, Approver: testOwner}); err != nil {
				t.Fatal(err)
			}
			if err := second.WriteApproval(spool.Approval{QuestionID: q.Code, Action: other, Approver: testMail}); err != nil {
				t.Fatal(err)
			}
			if res := r.run(); res == ResInstalled {
				t.Fatalf("Skip must win: %s", res)
			}
			if r.binSays() != "pullgate "+installed || len(r.calls) != 0 {
				t.Fatal("Skip must install and restart nothing")
			}
		})
	}
}

// TestUpdateDecidedOnOneChannel: a decision on the second channel
// closes the question on the first; a later tap there is refused.
func TestUpdateDecidedOnOneChannel(t *testing.T) {
	r := newRig(t)
	second := r.withSecondChannel()
	q := r.ask(release{version: "0.3.0"})
	takeAll(t, second)
	if err := second.WriteApproval(spool.Approval{QuestionID: q.Code, Action: "skip", Approver: testMail}); err != nil {
		t.Fatal(err)
	}
	if res := r.run(); res != ResSkipped {
		t.Fatalf("got %q", res)
	}
	closed := false
	for _, m := range r.outbox() {
		if m.Kind == spool.KindEdit && strings.Contains(m.Text, "was decided by mailer on the channel mail.") {
			closed = true
		}
	}
	if !closed {
		t.Fatal("the first channel must be told the question was decided on mail")
	}
	res, _ := r.tap(q.Code, "apply")
	if res == ResInstalled || r.binSays() != "pullgate "+installed {
		t.Fatal("a later decision must be refused")
	}
}

// TestUpdateApproverOfAnotherChannel: the approver of the first channel
// cannot decide on the second.
func TestUpdateApproverOfAnotherChannel(t *testing.T) {
	r := newRig(t)
	second := r.withSecondChannel()
	q := r.ask(release{version: "0.3.0"})
	takeAll(t, second)
	if err := second.WriteApproval(spool.Approval{QuestionID: q.Code, Action: "apply", Approver: testOwner}); err != nil {
		t.Fatal(err)
	}
	if res := r.run(); res == ResInstalled || r.binSays() != "pullgate "+installed {
		t.Fatalf("an approver of another channel must be refused: %s", res)
	}
}

// TestUpdateRestartsEveryChannel: after an install, each channel after
// the first is restarted in its own unit, before the listener unit.
func TestUpdateRestartsEveryChannel(t *testing.T) {
	r := newRig(t)
	second := r.withSecondChannel()
	q := r.ask(release{version: "0.3.0"})
	takeAll(t, second)
	if res, ms := r.tap(q.Code, "apply"); res != ResInstalled {
		t.Fatalf("got %q (%+v)", res, ms)
	}
	i, j := slices.Index(r.calls, "try-restart pullgate-channel@mail.service"), slices.Index(r.calls, "restart pullgate-listen.service")
	if i < 0 || j < i {
		t.Fatalf("the second channel must be restarted: %v", r.calls)
	}
}

// TestUpdateOnlyFromChannelsThatGotIt: when the outbox of the second
// channel cannot be written, the question still goes to the first, and
// a decision on the second channel is refused.
func TestUpdateOnlyFromChannelsThatGotIt(t *testing.T) {
	r := newRig(t)
	second := r.withSecondChannel()
	out := filepath.Join(second.Base, spool.SelfName, "outbox")
	if err := os.RemoveAll(out); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	q := r.ask(release{version: "0.3.0"})
	if err := os.Remove(out); err != nil {
		t.Fatal(err)
	}
	if err := r.u.ensure(); err != nil {
		t.Fatal(err)
	}
	if err := second.WriteApproval(spool.Approval{QuestionID: q.Code, Action: "apply", Approver: testMail}); err != nil {
		t.Fatal(err)
	}
	if res := r.run(); res == ResInstalled || r.binSays() != "pullgate "+installed {
		t.Fatalf("a decision on a channel that did not get the question must be refused: %s", res)
	}
}

// TestUpdateOnlyToUpdateApprovers: a channel with no approver with
// update = true gets no update question.
func TestUpdateOnlyToUpdateApprovers(t *testing.T) {
	r := newRig(t)
	second := r.withSecondChannel()
	for i := range r.u.Cfg.Approvers {
		if r.u.Cfg.Approvers[i].Channel == "mail" {
			r.u.Cfg.Approvers[i].Update = false
		}
	}
	r.ask(release{version: "0.3.0"})
	if ms := takeAll(t, second); len(ms) != 0 {
		t.Fatalf("a channel without an update approver must get nothing: %+v", ms)
	}
}

// TestChannelUnitsWake: the path units watch only the first channel
// (each watched path is an inotify instance of systemd); the unit of
// another channel pulls in the timer that starts the units for its
// files.
func TestChannelUnitsWake(t *testing.T) {
	units := pullgate.Units()
	for _, n := range []string{"pullgate-channel@.service", "pullgate-channel-wake.service", "pullgate-channel-wake.timer"} {
		if _, ok := units[n]; !ok {
			t.Fatalf("the unit %s is missing", n)
		}
	}
	if !strings.Contains(units["pullgate-channel@.service"], "\nWants=pullgate-channel-wake.timer\n") {
		t.Fatal("pullgate-channel@.service must pull in pullgate-channel-wake.timer")
	}
	if !strings.Contains(units["pullgate-channel-wake.service"], "\nExecStart=/usr/local/bin/pullgate channel-wake\n") {
		t.Fatal("pullgate-channel-wake.service must run pullgate channel-wake")
	}
	for n, u := range units {
		if !strings.HasSuffix(n, ".path") {
			continue
		}
		if strings.Contains(u, "_channels") || strings.Contains(u, "Glob=") {
			t.Errorf("%s: a path unit must not watch the spools of the other channels", n)
		}
	}
}

// TestUpdateDrainsUnusedPlaces: the update spool at a place after the
// configured channels is removed; the place of a channel in use stays.
func TestUpdateDrainsUnusedPlaces(t *testing.T) {
	r := newRig(t)
	second := r.withSecondChannel()
	own := spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}
	stale := spool.Dirs{Base: config.ChannelSpool(r.u.Cfg.SpoolDir, 2), Name: spool.SelfName}
	if err := stale.Ensure(r.u.UID, own); err != nil {
		t.Fatal(err)
	}
	r.run()
	if _, err := os.Lstat(filepath.Join(stale.Base, spool.SelfName)); err == nil {
		t.Fatal("the update spool of an unused place must be removed")
	}
	if _, err := os.Lstat(filepath.Join(second.Base, spool.SelfName, "inbox")); err != nil {
		t.Fatalf("the place of a channel in use must stay: %v", err)
	}
}

// refuse makes the plugin of the channels bad, as plugin.BadChannels
// says it under the lock.
func (r *rig) refuse(names ...string) {
	r.u.BadChannels = func(*config.Listener) map[string]error {
		bad := map[string]error{}
		for _, n := range names {
			bad[n] = errors.New("its plugin is not good. Fix: repair the catalog")
		}
		return bad
	}
}

// TestUpdateRefusedChannel: a channel whose plugin is refused decides
// nothing about an update, also not later, when the plugin is good again
// (DESIGN.md section 30). A refused first channel is an error, and its
// files do not stay to start the unit again and again.
func TestUpdateRefusedChannel(t *testing.T) {
	r := newRig(t)
	second := r.withSecondChannel()
	first := slices.Clone(r.u.Channels)
	q := r.ask(release{version: "0.3.0"})
	takeAll(t, second)
	apply := func(d spool.Dirs, who string) {
		t.Helper()
		if err := d.WriteApproval(spool.Approval{QuestionID: q.Code, Action: "apply", Approver: who}); err != nil {
			t.Fatal(err)
		}
		if err := d.WriteCheck(who); err != nil {
			t.Fatal(err)
		}
	}
	apply(second, testMail)
	r.refuse("mail")
	if res := r.run(); res == ResInstalled || second.HasInbox() || second.HasCheck() {
		t.Fatalf("a refused later channel: %q, or its files stay", res)
	}
	// Good again, the old question stays closed for it.
	r.refuse()
	r.u.Channels = slices.Clone(first)
	if err := second.WriteApproval(spool.Approval{QuestionID: q.Code, Action: "apply", Approver: testMail}); err != nil {
		t.Fatal(err)
	}
	if res := r.run(); res == ResInstalled {
		t.Fatal("a refused channel answered its old question later")
	}

	apply(r.spool, testOwner)
	r.refuse("telegram")
	r.u.Channels = slices.Clone(first)
	var refused *plugin.RefusedError
	if _, err := r.u.Run(context.Background()); !errors.As(err, &refused) || !strings.Contains(err.Error(), "Fix: ") {
		t.Fatalf("a refused first channel: %v", err)
	}
	if r.spool.HasInbox() || r.spool.HasCheck() {
		t.Fatal("the files of a refused first channel stay")
	}
	if st, err := r.u.load(); err != nil || st.Question != nil {
		t.Fatalf("no channel is left, so the question must be closed: %+v %v", st, err)
	}
	r.refuse()
	r.u.Channels = slices.Clone(first)
	if err := r.spool.WriteApproval(spool.Approval{QuestionID: q.Code, Action: "apply", Approver: testOwner}); err != nil {
		t.Fatal(err)
	}
	if res := r.run(); res == ResInstalled || r.binSays() != "pullgate "+installed {
		t.Fatal("a refused first channel answered its old question later")
	}
}
