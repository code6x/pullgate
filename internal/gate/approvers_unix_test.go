//go:build unix

package gate

import (
	"encoding/json"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// TestRootChecksEveryDecision: each decision that fails one of root's
// checks (DESIGN.md section 30, "Root checks every decision") is
// refused, writes nothing, and leaves the question open, so the right
// approver can still tap it.
func TestRootChecksEveryDecision(t *testing.T) {
	cases := map[string]struct {
		a     func(code string) spool.Approval
		setup func(f *fixture)
	}{
		"an approver of no [[approver]]": {a: func(c string) spool.Approval {
			return spool.Approval{QuestionID: c, Action: "apply", Approver: "999"}
		}},
		"an approver outside the subset": {
			a: func(c string) spool.Approval { return spool.Approval{QuestionID: c, Action: "apply", Approver: "333"} },
			setup: func(f *fixture) {
				// 333 is an approver of the channel, but the instance
				// allows only the owner.
				l := &config.Listener{Path: "listener.toml", Channels: []config.Channel{{Name: "telegram", Plugin: config.ChannelTelegram}},
					Approvers: []config.Approver{{Name: "owner", Channel: "telegram", ID: fixtureApprover, Update: true}, {Name: "helper", Channel: "telegram", ID: "333"}}}
				f.env.Cfg.Approvers = &[]string{"owner"}
				a, err := config.ApprovalFor(f.env.Cfg, l)
				if err != nil {
					f.t.Fatal(err)
				}
				f.env.Approval = a
			},
		},
		"an approver of another channel": {
			a: func(c string) spool.Approval { return spool.Approval{QuestionID: c, Action: "apply", Approver: "333"} },
			setup: func(f *fixture) {
				// The inbox is the channel telegram; 333 approves only on other.
				f.env.Approval = config.NewApproval(config.LevelChat, []string{"telegram", "other"}, map[string]map[string]string{"telegram": {fixtureApprover: "owner"}, "other": {"333": "helper"}})
			},
		},
		"a channel root did not ask": {
			a: func(c string) spool.Approval {
				return spool.Approval{QuestionID: c, Action: "apply", Approver: fixtureApprover}
			},
			setup: func(f *fixture) {
				st := f.state()
				st.Questions[0].Channels = []string{"mail"}
				if err := f.env.Dir.Save(st); err != nil {
					f.t.Fatal(err)
				}
			},
		},
		"a wrong action": {
			a: func(c string) spool.Approval {
				return spool.Approval{QuestionID: c, Action: "apply", Approver: fixtureApprover}
			},
			setup: func(f *fixture) {
				st := f.state()
				st.Questions[0].Actions = []string{"skip"}
				if err := f.env.Dir.Save(st); err != nil {
					f.t.Fatal(err)
				}
			},
		},
		"a level too low": {
			a: func(c string) spool.Approval {
				return spool.Approval{QuestionID: c, Action: "apply", Approver: fixtureApprover}
			},
			setup: func(f *fixture) {
				f.env.Approval = config.NewApproval(config.LevelSigned, []string{"telegram"}, map[string]map[string]string{"telegram": {fixtureApprover: "owner"}})
			},
		},
		"evidence that cannot be checked": {a: func(c string) spool.Approval {
			return spool.Approval{QuestionID: c, Action: "apply", Approver: fixtureApprover, Evidence: json.RawMessage(`{"signature":"x"}`)}
		}},
		"no approvers loaded": {
			a: func(c string) spool.Approval {
				return spool.Approval{QuestionID: c, Action: "apply", Approver: fixtureApprover}
			},
			setup: func(f *fixture) { f.env.Approval = nil },
		},
	}
	for n, c := range cases {
		t.Run(n, func(t *testing.T) {
			f := newFixture(t, ``, "")
			tip := f.commit("first", "one", nil)
			if r := f.run(); r != Sent {
				t.Fatalf("run: %s", r)
			}
			q := f.ask()
			if c.setup != nil {
				c.setup(f)
			}
			if err := f.env.Spool.WriteApproval(c.a(q.Code)); err != nil {
				t.Fatal(err)
			}
			if r := f.apply(); r != Nothing && r != Ignored {
				t.Fatalf("a refused decision must do nothing: %s", r)
			}
			st := f.state()
			if st.Applied != "" || len(st.Questions) != 1 || st.Marks[tip] == nil || st.Marks[tip].Mark != state.MarkAsked {
				t.Fatalf("a refused decision must write nothing: %+v", st)
			}
			if ms := f.outbox(); len(ms) != 1 || ms[0].Kind != spool.KindReply || !contains(ms, "was refused") || !contains(ms, "--ask-again") {
				t.Fatalf("a refused decision gets one reply that says how to ask again: %+v", ms)
			}
			// The question is still open for the right approver.
			f.load()
			st = f.state()
			st.Questions[0].Channels, st.Questions[0].Actions = nil, nil
			if err := f.env.Dir.Save(st); err != nil {
				t.Fatal(err)
			}
			f.tap(q.Code, "apply")
			if r := f.apply(); r != Applied {
				t.Fatalf("the right approver's tap must still apply: %s", r)
			}
		})
	}
}

// TestDecisionIsUsedOnce: after the first valid decision, a second one
// for the same question is refused (one use).
func TestDecisionIsUsedOnce(t *testing.T) {
	f := newFixture(t, ``, "")
	tip := f.commit("first", "one", nil)
	f.run()
	q := f.ask()
	f.tap(q.Code, "skip")
	f.tap(q.Code, "apply")
	f.apply()
	if st := f.state(); st.Applied != "" || len(st.Questions) != 0 || st.Marks[tip] == nil || st.Marks[tip].Mark != state.MarkSkipped {
		t.Fatalf("the later apply must be refused: %+v", st)
	}
}

// TestQuestionRecord: root keeps the question record of DESIGN.md
// section 30 in its own state.
func TestQuestionRecord(t *testing.T) {
	f := newFixture(t, ``, "")
	tip := f.commit("first", "one", nil)
	f.run()
	m := f.ask()
	q := f.state().Questions[0]
	if q.Code != m.Code || q.SHA != tip || q.Instance != name || q.Host != f.env.Cfg.Host || len(q.RepoSHA256) != 64 ||
		len(q.TextSHA256) != 64 || q.TextSHA256 != hexSHA256(m.Text) || len(q.Actions) != 2 || len(q.Channels) != 1 || q.Channels[0] != "telegram" ||
		len(m.Approvers) != 1 || m.Approvers[0] != fixtureApprover {
		t.Fatalf("%+v", q)
	}
}
