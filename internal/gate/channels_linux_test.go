package gate

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// helperID is the approver of the second channel in these tests.
const helperID = "333"

// twoChannels gives the fixture a second channel, "mail", with its own
// spool under SPOOL/_channels/mail (DESIGN.md section 30, "More than one
// channel"). The tests do not run as root, so both channels have the
// test's user.
func twoChannels(f *fixture) {
	f.t.Helper()
	u, err := user.Current()
	if err != nil {
		f.t.Fatal(err)
	}
	l := &config.Listener{Path: "listener.toml", Instances: []string{f.env.Cfg.Name}, Channels: []config.Channel{
		{Name: "telegram", Plugin: config.ChannelTelegram},
		{Name: "mail", Plugin: "channel-mail"},
	}}
	l.Updates.ListenerUser = u.Username
	// The tests do not run as root: the user pullgate-mail is the
	// test's user here.
	own := spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}
	old := resolveOwners
	resolveOwners = func(string) (spool.Owners, error) { return own, nil }
	defer func() { resolveOwners = old }()
	if err := f.env.UseChannels(l); err != nil {
		f.t.Fatal(err)
	}
	f.env.Approval = config.NewApproval(config.LevelChat, []string{"telegram", "mail"}, map[string]map[string]string{
		"telegram": {fixtureApprover: "owner"},
		"mail":     {helperID: "helper"},
	})
}

// second is the spool of the channel "mail".
func (f *fixture) second() spool.Dirs {
	f.t.Helper()
	c := f.env.channel("mail")
	if c == nil {
		f.t.Fatal("no channel mail")
	}
	return c.Spool
}

// drain reads and removes the outbox of d.
func (f *fixture) drain(d spool.Dirs) []spool.Message {
	f.t.Helper()
	files, err := d.ReadOutbox()
	if err != nil {
		f.t.Fatal(err)
	}
	var out []spool.Message
	for _, of := range files {
		if of.Err != nil {
			f.t.Fatal(of.Err)
		}
		out = append(out, of.Message)
		if err := d.Done(of.Name); err != nil {
			f.t.Fatal(err)
		}
	}
	return out
}

func askMsgs(ms []spool.Message) []spool.Message {
	var out []spool.Message
	for _, m := range ms {
		if m.Kind == spool.KindAsk {
			out = append(out, m)
		}
	}
	return out
}

// TestChannelSpoolPaths: the first channel keeps SPOOL/NAME; the others
// have SPOOL/_channels/CHANNEL/NAME.
func TestChannelSpoolPaths(t *testing.T) {
	f := newFixture(t, ``, "")
	twoChannels(f)
	if got := f.env.channels()[0].Spool; got != f.env.Spool {
		t.Fatalf("the first channel moved: %+v", got)
	}
	want := filepath.Join(filepath.Join(f.base, "spool"), "_channels", "2")
	if got := f.second(); got.Base != want || got.Name != name {
		t.Fatalf("the second channel: %+v, want %s/%s", got, want, name)
	}
}

// TestAskGoesToEveryChannel: root writes the question to the outbox of
// each channel, with the IDs of that channel's approvers only.
func TestAskGoesToEveryChannel(t *testing.T) {
	f := newFixture(t, ``, "")
	twoChannels(f)
	f.commit("first", "one", nil)
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	a, b := askMsgs(f.outbox()), askMsgs(f.drain(f.second()))
	if len(a) != 1 || len(b) != 1 {
		t.Fatalf("want one question on each channel: %d and %d", len(a), len(b))
	}
	if a[0].Code != b[0].Code || a[0].Text != b[0].Text {
		t.Fatalf("both channels must get the same question: %+v %+v", a[0], b[0])
	}
	if len(a[0].Approvers) != 1 || a[0].Approvers[0] != fixtureApprover || len(b[0].Approvers) != 1 || b[0].Approvers[0] != helperID {
		t.Fatalf("each channel gets its own approvers: %v and %v", a[0].Approvers, b[0].Approvers)
	}
	if q := f.state().Questions[0]; len(q.Channels) != 2 {
		t.Fatalf("root records both channels: %v", q.Channels)
	}
}

// TestFirstDecisionWins: the decision on the second channel applies,
// the first channel is told the question is closed, and a later decision
// on the first channel is refused.
func TestFirstDecisionWins(t *testing.T) {
	f := newFixture(t, ``, "")
	twoChannels(f)
	tip := f.commit("first", "one", nil)
	f.run()
	q := askMsgs(f.outbox())[0]
	f.drain(f.second())
	if err := f.second().WriteApproval(spool.Approval{QuestionID: q.Code, Action: "apply", Approver: helperID}); err != nil {
		t.Fatal(err)
	}
	if r := f.apply(); r != Applied {
		t.Fatalf("the decision of the second channel must apply: %s", r)
	}
	if st := f.state(); st.Applied != tip {
		t.Fatalf("applied %q, want %s", st.Applied, tip)
	}
	closed := false
	for _, m := range f.outbox() {
		if m.Kind == spool.KindEdit && m.Question == q.Question && strings.Contains(m.Text, "decided by helper on the channel mail.") {
			closed = true
		}
	}
	if !closed {
		t.Fatal("the first channel must be told that the question was decided on mail")
	}
	for _, m := range f.drain(f.second()) {
		if strings.Contains(m.Text, "decided on the channel") {
			t.Fatalf("the deciding channel gets no closed edit: %+v", m)
		}
	}
	// A later tap on the first channel finds no question.
	f.tap(q.Code, "skip")
	if r := f.apply(); r == Applied || r == Skipped {
		t.Fatalf("a later decision must be refused: %s", r)
	}
	if st := f.state(); st.Applied != tip || len(st.Questions) != 0 {
		t.Fatalf("a later decision must change nothing: %+v", st)
	}
}

// TestSkipWinsInOneBatch: Apply on one channel and Skip on the other in
// the same batch: Skip wins, whatever the order of the files.
func TestSkipWinsInOneBatch(t *testing.T) {
	for _, skipOn := range []string{"telegram", "mail"} {
		t.Run(skipOn, func(t *testing.T) {
			f := newFixture(t, ``, "")
			twoChannels(f)
			tip := f.commit("first", "one", nil)
			f.run()
			q := askMsgs(f.outbox())[0]
			f.drain(f.second())
			first, second := "apply", "skip"
			if skipOn == "telegram" {
				first, second = "skip", "apply"
			}
			f.tap(q.Code, first)
			if err := f.second().WriteApproval(spool.Approval{QuestionID: q.Code, Action: second, Approver: helperID}); err != nil {
				t.Fatal(err)
			}
			// The result is the one of the last file (the Apply that
			// found no question when Skip came first); the state says
			// who won.
			if r := f.apply(); r == Applied {
				t.Fatalf("Skip must win: %s", r)
			}
			st := f.state()
			if st.Applied != "" || st.Marks[tip] == nil || st.Marks[tip].Mark != state.MarkSkipped {
				t.Fatalf("the commit must be skipped: %+v", st)
			}
			if r := f.apply(); r == Applied {
				t.Fatal("the Apply of the batch must not apply later")
			}
			// The Skip's approver and channel are named, not the Apply's.
			who, ch := "helper", "mail"
			if skipOn == "telegram" {
				who, ch = "owner", "telegram"
			}
			if d := f.decision(); d == nil || d.Action != "skip" || d.Approver != who || d.Channel != ch {
				t.Fatalf("the decision must be the Skip of %s on %s: %+v", who, ch, d)
			}
			if !contains(f.outbox(), "Skipped "+code(tip)+" by "+who+".") && !contains(f.drain(f.second()), "Skipped "+code(tip)+" by "+who+".") {
				t.Fatal("the reply must name the approver of the Skip")
			}
		})
	}
}

// TestSkipOfAnotherChannelsApproverIsRefused: a Skip on a channel by an
// approver of another channel does not win over a valid Apply.
func TestSkipOfAnotherChannelsApproverIsRefused(t *testing.T) {
	f := newFixture(t, ``, "")
	twoChannels(f)
	tip := f.commit("first", "one", nil)
	f.run()
	q := askMsgs(f.outbox())[0]
	f.drain(f.second())
	f.tap(q.Code, "apply")
	// The owner's ID on the channel mail: not an approver there.
	if err := f.second().WriteApproval(spool.Approval{QuestionID: q.Code, Action: "skip", Approver: fixtureApprover}); err != nil {
		t.Fatal(err)
	}
	if r := f.apply(); r != Applied {
		t.Fatalf("a refused Skip must not win: %s", r)
	}
	if st := f.state(); st.Applied != tip {
		t.Fatalf("applied %q", st.Applied)
	}
}

// TestChannelNotAskedIsRefused: a decision on a channel that root did
// not ask (the question's record names only telegram) is refused.
func TestChannelNotAskedIsRefused(t *testing.T) {
	f := newFixture(t, ``, "")
	twoChannels(f)
	f.commit("first", "one", nil)
	f.run()
	q := askMsgs(f.outbox())[0]
	st := f.state()
	st.Questions[0].Channels = []string{"telegram"}
	if err := f.env.Dir.Save(st); err != nil {
		t.Fatal(err)
	}
	if err := f.second().WriteApproval(spool.Approval{QuestionID: q.Code, Action: "apply", Approver: helperID}); err != nil {
		t.Fatal(err)
	}
	if r := f.apply(); r == Applied {
		t.Fatal("a decision on a channel root did not ask must be refused")
	}
	if st := f.state(); st.Applied != "" || len(st.Questions) != 1 {
		t.Fatalf("the question stays open: %+v", st)
	}
}

// TestUseChannelsOneChannel: one channel keeps the old spool, and a
// channel whose user does not exist is refused.
func TestUseChannelsOneChannel(t *testing.T) {
	f := newFixture(t, ``, "")
	l := &config.Listener{Path: "listener.toml", Channels: []config.Channel{{Name: "telegram", Plugin: config.ChannelTelegram}}}
	if err := f.env.UseChannels(l); err != nil || f.env.Channels != nil {
		t.Fatalf("one channel keeps the old spool: %v %+v", err, f.env.Channels)
	}
	// pullgate-zz-no-such does not exist: that channel is left out (no
	// question there, no decision from it), and the first goes on.
	l.Channels = append(l.Channels, config.Channel{Name: "zz-no-such", Plugin: "channel-mail"})
	if err := f.env.UseChannels(l); err != nil || len(f.env.Channels) != 1 || f.env.channel("zz-no-such") != nil {
		t.Fatalf("a channel whose user is missing must be left out: %v %+v", err, f.env.Channels)
	}
}

// TestBrokenChannelDoesNotStopTheOthers: a second channel whose outbox
// cannot be written does not stop the question on the first, and root
// records only the channel that got it; an inbox that cannot be read
// does not hold back the decisions of the first channel.
func TestBrokenChannelDoesNotStopTheOthers(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the modes that make the spool fail here")
	}
	f := newFixture(t, ``, "")
	twoChannels(f)
	tip := f.commit("first", "one", nil)
	if err := f.second().Ensure(f.env.UID, f.env.Owners); err != nil {
		t.Fatal(err)
	}
	// The outbox of the second channel is a file, not a folder.
	out := filepath.Join(f.second().Base, name, "outbox")
	if err := os.Remove(out); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if r := f.run(); r != Sent {
		t.Fatalf("the first channel must still be asked: %s", r)
	}
	q := askMsgs(f.outbox())[0]
	if chs := f.state().Questions[0].Channels; len(chs) != 1 || chs[0] != "telegram" {
		t.Fatalf("root records only the channel that got the question: %v", chs)
	}
	in := filepath.Join(f.second().Base, name, "inbox")
	if err := os.Chmod(in, 0o000); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(in, 0o700) }()
	f.tap(q.Code, "apply")
	if r := f.apply(); r != Applied {
		t.Fatalf("a broken inbox of another channel must not hold back the first: %s", r)
	}
	if st := f.state(); st.Applied != tip {
		t.Fatalf("applied %q", st.Applied)
	}
}

// TestUnusedPlaceIsDrained: the spool of a place that no channel uses
// (a channel removed) is removed, so its files are refused and its path
// units stop; the place of a channel in use stays.
func TestUnusedPlaceIsDrained(t *testing.T) {
	f := newFixture(t, ``, "")
	twoChannels(f)
	stale := spool.Dirs{Base: config.ChannelSpool(filepath.Join(f.base, "spool"), 2), Name: name}
	if err := stale.Ensure(f.env.UID, f.env.Owners); err != nil {
		t.Fatal(err)
	}
	if err := stale.WriteApproval(spool.Approval{QuestionID: "x", Action: "apply", Approver: helperID}); err != nil {
		t.Fatal(err)
	}
	if err := f.second().Ensure(f.env.UID, f.env.Owners); err != nil {
		t.Fatal(err)
	}
	f.apply()
	if _, err := os.Lstat(filepath.Join(stale.Base, name)); err == nil {
		t.Fatal("the spool of an unused place must be removed")
	}
	if _, err := os.Lstat(filepath.Join(f.second().Base, name, "inbox")); err != nil {
		t.Fatalf("the spool of a channel in use must stay: %v", err)
	}
}

// TestNoFallbackToTheFirstChannel: with more than one channel, an
// instance whose approvers are only on a channel that is left out gets
// its notices nowhere, not on the first channel.
func TestNoFallbackToTheFirstChannel(t *testing.T) {
	f := newFixture(t, ``, "")
	twoChannels(f)
	f.env.Channels = f.env.Channels[:1] // mail is left out
	f.env.Approval = config.NewApproval(config.LevelChat, []string{"mail"}, map[string]map[string]string{"mail": {helperID: "helper"}})
	f.env.notice("a notice")
	if ms := f.outbox(); len(ms) != 0 {
		t.Fatalf("the first channel must not get the notices of another channel's approvers: %+v", ms)
	}
}

// TestUnusedPlaceIsDrainedWhenPaused: a paused instance drains too, or
// the stale request would start its run again and again.
func TestUnusedPlaceIsDrainedWhenPaused(t *testing.T) {
	f := newFixture(t, ``, "")
	stale := spool.Dirs{Base: config.ChannelSpool(filepath.Join(f.base, "spool"), 1), Name: name}
	if err := stale.Ensure(f.env.UID, f.env.Owners); err != nil {
		t.Fatal(err)
	}
	if err := stale.WriteCheck(fixtureApprover); err != nil {
		t.Fatal(err)
	}
	if err := f.env.Dir.Ensure(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.env.Dir.PauseIfNone("paused by a test"); err != nil {
		t.Fatal(err)
	}
	if r := f.run(); r != Paused && r != Nothing {
		t.Fatalf("got %s", r)
	}
	if _, err := os.Lstat(filepath.Join(stale.Base, name)); err == nil {
		t.Fatal("one channel: every place of _channels must be drained, also when paused")
	}
}

// TestLeftoverDecisionWaits: after an apply, a decision of the batch for
// a question that is still open goes back into its channel's inbox for
// the next start (a Skip there is not lost); one for a closed question
// is refused.
func TestLeftoverDecisionWaits(t *testing.T) {
	f := newFixture(t, ``, "")
	twoChannels(f)
	f.commit("first", "one", nil)
	f.run()
	q := askMsgs(f.outbox())[0]
	f.drain(f.second())
	st := f.state()
	f.env.batch = []decision{
		{Approval: spool.Approval{QuestionID: q.Code, Action: "skip", Approver: helperID}, channel: "mail"},
		{Approval: spool.Approval{QuestionID: "closed-question", Action: "apply", Approver: fixtureApprover}, channel: "telegram"},
	}
	f.env.dropBatch(st)
	got, err := f.second().TakeApprovals(f.env.Owners.ListenerUID, 0)
	if err != nil || len(got) != 1 || got[0].Err != nil || got[0].Approval.Action != "skip" || got[0].Approval.QuestionID != q.Code {
		t.Fatalf("the Skip for the open question must wait in its inbox: %+v %v", got, err)
	}
	if got, _ := f.env.Spool.TakeApprovals(f.env.Owners.ListenerUID, 0); len(got) != 0 {
		t.Fatalf("a decision for a closed question must not come back: %+v", got)
	}
}

// TestLeftoverSkipWins: when the leftovers hold an Apply and a Skip for
// one open question, only the Skip waits.
func TestLeftoverSkipWins(t *testing.T) {
	f := newFixture(t, ``, "")
	twoChannels(f)
	f.commit("first", "one", nil)
	f.run()
	q := askMsgs(f.outbox())[0]
	f.drain(f.second())
	f.env.batch = []decision{
		{Approval: spool.Approval{QuestionID: q.Code, Action: "apply", Approver: fixtureApprover}, channel: "telegram"},
		{Approval: spool.Approval{QuestionID: q.Code, Action: "skip", Approver: helperID}, channel: "mail"},
	}
	f.env.dropBatch(f.state())
	if got, _ := f.env.Spool.TakeApprovals(f.env.Owners.ListenerUID, 0); len(got) != 0 {
		t.Fatalf("the Apply must not wait when a Skip of the batch wins: %+v", got)
	}
	if got, _ := f.second().TakeApprovals(f.env.Owners.ListenerUID, 0); len(got) != 1 || got[0].Approval.Action != "skip" {
		t.Fatalf("the Skip must wait: %+v", got)
	}
}

// TestLeftoverSkipThatCannotWaitClosesTheQuestion: a Skip that cannot
// go back into its inbox closes the question.
func TestLeftoverSkipThatCannotWaitClosesTheQuestion(t *testing.T) {
	f := newFixture(t, ``, "")
	twoChannels(f)
	f.commit("first", "one", nil)
	f.run()
	q := askMsgs(f.outbox())[0]
	f.drain(f.second())
	st := f.state()
	// A Skip of a stranger that cannot wait closes nothing.
	f.env.batch = []decision{{Approval: spool.Approval{QuestionID: q.Code, Action: "skip", Approver: "999"}, channel: "mail"}}
	ch := f.env.Channels[1]
	f.env.Channels = f.env.Channels[:1] // the spool of mail is gone here
	f.env.dropBatch(st)
	if st := f.state(); len(st.Questions) != 1 {
		t.Fatalf("an invalid Skip must not close the question: %+v", st.Questions)
	}
	f.env.Channels = append(f.env.Channels, ch)
	st = f.state()
	f.env.Channels = f.env.Channels[:1]
	f.env.batch = []decision{{Approval: spool.Approval{QuestionID: q.Code, Action: "skip", Approver: helperID}, channel: "mail"}}
	f.env.dropBatch(st)
	if st := f.state(); len(st.Questions) != 0 {
		t.Fatalf("the question must be closed: %+v", st.Questions)
	}
}

// TestOldQuestionOnlyOnTheFirstChannel: a question of an older pullgate
// (no channels recorded) is decided only on the first channel.
func TestOldQuestionOnlyOnTheFirstChannel(t *testing.T) {
	f := newFixture(t, ``, "")
	twoChannels(f)
	f.commit("first", "one", nil)
	f.run()
	q := askMsgs(f.outbox())[0]
	f.drain(f.second())
	st := f.state()
	st.Questions[0].Channels = nil
	if err := f.env.Dir.Save(st); err != nil {
		t.Fatal(err)
	}
	if err := f.second().WriteApproval(spool.Approval{QuestionID: q.Code, Action: "apply", Approver: helperID}); err != nil {
		t.Fatal(err)
	}
	if r := f.apply(); r == Applied {
		t.Fatal("a question with no channels must be refused on the second channel")
	}
	if st := f.state(); st.Applied != "" || len(st.Questions) != 1 {
		t.Fatalf("the question stays open: %+v", st)
	}
}
