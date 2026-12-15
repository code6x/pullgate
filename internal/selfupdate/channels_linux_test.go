package selfupdate

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/code6x/pullgate"
	"github.com/code6x/pullgate/internal/config"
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
		if m.Kind == spool.KindEdit && strings.Contains(m.Text, "mail") {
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

// TestPathUnitsWatchEveryChannel: the path units watch the fixed spool
// of each channel after the first (systemd watches no glob in the middle
// of a path).
func TestPathUnitsWatchEveryChannel(t *testing.T) {
	units := pullgate.Units()
	if _, ok := units["pullgate-channel@.service"]; !ok {
		t.Fatal("the unit pullgate-channel@.service is missing")
	}
	for n := 2; n <= config.MaxChannels; n++ {
		base := "/var/spool/pullgate/_channels/" + strconv.Itoa(n)
		for unit, lines := range map[string][]string{
			"pullgate-apply@.path": {"DirectoryNotEmpty=" + base + "/%i/inbox"},
			"pullgate-check@.path": {"PathExists=" + base + "/%i/check/request", "PathExists=" + base + "/%i/check/pause", "PathExists=" + base + "/%i/check/reapply"},
			"pullgate-update.path": {"PathExists=" + base + "/_update/check/request", "DirectoryNotEmpty=" + base + "/_update/inbox"},
		} {
			for _, l := range lines {
				if !strings.Contains(units[unit], "\n"+l+"\n") {
					t.Errorf("%s: no %s", unit, l)
				}
			}
		}
	}
	for n, u := range units {
		if strings.Contains(u, "Glob=") {
			t.Errorf("%s: systemd cannot watch a glob in the middle of a path", n)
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
