//go:build unix

package gate

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/passkey/passkeytest"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

var testRP = passkey.Relying{RPID: "example.com", Origin: "https://approve.example.com"}

const testPage = "https://approve.example.com/sign.html"

// signedFixture is a fixture whose instance needs the level "signed",
// with one passkey of the owner. It ran once, so a question is open.
func signedFixture(t *testing.T, level string) (*fixture, *passkeytest.Key, spool.Message, string) {
	t.Helper()
	f := newFixture(t, ``, "")
	tip := f.commit("first", "one", nil)
	k := passkeytest.NewKey(t, passkey.AlgES256)
	f.env.Approval = config.NewApproval(level, []string{"telegram"}, map[string]map[string]string{"telegram": {fixtureApprover: "owner"}}).
		WithPasskeys(testRP, testPage, map[string]map[string][]passkey.Credential{"telegram": {fixtureApprover: {k.Credential()}}})
	if r := f.run(); r != Sent {
		t.Fatalf("run: %s", r)
	}
	return f, k, f.ask(), tip
}

// signedDecision is the decision that the channel writes from the text
// of the signing page.
func signedDecision(t *testing.T, code, action string, ev passkey.Evidence) spool.Approval {
	t.Helper()
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	return spool.Approval{QuestionID: code, Action: action, Approver: fixtureApprover, Evidence: b}
}

// record is root's record of the one open question, as the link gives it.
func (f *fixture) record() []byte {
	f.t.Helper()
	b, err := commitRecord(f.state().Questions[0])
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

// TestSignedQuestionLinksTheRecord: at the level signed, the question in
// the outbox links to the signing page with root's own record, its text
// and the relying party ID.
func TestSignedQuestionLinksTheRecord(t *testing.T) {
	f, _, m, tip := signedFixture(t, config.LevelSigned)
	if !strings.HasPrefix(m.Sign, testPage+"#") {
		t.Fatalf("the question has no link to the signing page: %q", m.Sign)
	}
	v, err := url.ParseQuery(strings.SplitN(m.Sign, "#", 2)[1])
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := passkey.B64Decode(v.Get("r"))
	text, _ := passkey.B64Decode(v.Get("t"))
	if string(rec) != string(f.record()) || string(text) != m.Text || v.Get("rp") != "example.com" || !strings.Contains(string(rec), tip) {
		t.Fatalf("the link does not hold root's record and text: %s", m.Sign)
	}
	// At the level chat there is no link.
	g := newFixture(t, ``, "")
	g.commit("first", "one", nil)
	g.run()
	if m := g.ask(); m.Sign != "" {
		t.Fatalf("a chat question has a signing link: %q", m.Sign)
	}
}

// TestSignedDecisionApplies: a good signature of the approver's passkey
// over root's record and the action applies, and its count is stored.
func TestSignedDecisionApplies(t *testing.T) {
	for _, level := range []string{config.LevelSigned, config.LevelChat} {
		t.Run(level, func(t *testing.T) {
			f, k, m, tip := signedFixture(t, level)
			ev := k.Sign(t, passkeytest.Good(testRP, passkey.Challenge(f.record(), "apply"), 3))
			if err := f.env.Spool.WriteApproval(signedDecision(t, m.Code, "apply", ev)); err != nil {
				t.Fatal(err)
			}
			if r := f.apply(); r != Applied {
				t.Fatalf("a good signed decision must apply: %s", r)
			}
			if st := f.state(); st.Applied != tip {
				t.Fatalf("applied: %q", st.Applied)
			}
			if n, err := f.env.counts().Count(k.ID); err != nil || n != 3 {
				t.Fatalf("the sign count is not stored: %d %v", n, err)
			}
		})
	}
}

// TestSignedRefusals: each refusal of the level signed writes nothing,
// leaves the question open, and tells the owner.
func TestSignedRefusals(t *testing.T) {
	other := passkeytest.NewKey(t, passkey.AlgEd25519)
	cases := map[string]struct {
		level string
		make  func(f *fixture, k *passkeytest.Key, code string) spool.Approval
		setup func(f *fixture, k *passkeytest.Key)
	}{
		"a chat decision on a signed host": {make: func(f *fixture, k *passkeytest.Key, code string) spool.Approval {
			return spool.Approval{QuestionID: code, Action: "apply", Approver: fixtureApprover}
		}},
		"a signed skip sent as an apply": {make: func(f *fixture, k *passkeytest.Key, code string) spool.Approval {
			ev := k.Sign(t, passkeytest.Good(testRP, passkey.Challenge(f.record(), "skip"), 1))
			return signedDecision(t, code, "apply", ev)
		}},
		"a signature over another record": {make: func(f *fixture, k *passkeytest.Key, code string) spool.Approval {
			q := f.state().Questions[0]
			q.SHA = strings.Repeat("0", 40)
			rec, _ := commitRecord(q)
			return signedDecision(t, code, "apply", k.Sign(t, passkeytest.Good(testRP, passkey.Challenge(rec, "apply"), 1)))
		}},
		"a wrong origin": {make: func(f *fixture, k *passkeytest.Key, code string) spool.Approval {
			a := passkeytest.Good(testRP, passkey.Challenge(f.record(), "apply"), 1)
			a.Origin = "https://evil.example.org"
			return signedDecision(t, code, "apply", k.Sign(t, a))
		}},
		"no UV": {make: func(f *fixture, k *passkeytest.Key, code string) spool.Approval {
			a := passkeytest.Good(testRP, passkey.Challenge(f.record(), "apply"), 1)
			a.Flags = passkeytest.UP
			return signedDecision(t, code, "apply", k.Sign(t, a))
		}},
		"an unknown credential": {make: func(f *fixture, k *passkeytest.Key, code string) spool.Approval {
			return signedDecision(t, code, "apply", other.Sign(t, passkeytest.Good(testRP, passkey.Challenge(f.record(), "apply"), 1)))
		}},
		"a sign count that does not grow": {
			setup: func(f *fixture, k *passkeytest.Key) {
				if err := f.env.counts().Use(k.ID, 10); err != nil {
					t.Fatal(err)
				}
			},
			make: func(f *fixture, k *passkeytest.Key, code string) spool.Approval {
				return signedDecision(t, code, "apply", k.Sign(t, passkeytest.Good(testRP, passkey.Challenge(f.record(), "apply"), 10)))
			},
		},
		"a bad signature on a chat host never counts as chat": {level: config.LevelChat, make: func(f *fixture, k *passkeytest.Key, code string) spool.Approval {
			ev := k.Sign(t, passkeytest.Good(testRP, passkey.Challenge(f.record(), "apply"), 1))
			ev.Signature = other.Sign(t, passkeytest.Good(testRP, passkey.Challenge(f.record(), "apply"), 1)).Signature
			return signedDecision(t, code, "apply", ev)
		}},
		"evidence on a host with no [signing]": {level: config.LevelChat,
			setup: func(f *fixture, k *passkeytest.Key) {
				f.env.Approval = config.NewApproval(config.LevelChat, []string{"telegram"}, map[string]map[string]string{"telegram": {fixtureApprover: "owner"}})
			},
			make: func(f *fixture, k *passkeytest.Key, code string) spool.Approval {
				return signedDecision(t, code, "apply", k.Sign(t, passkeytest.Good(testRP, passkey.Challenge(f.record(), "apply"), 1)))
			}},
	}
	for n, c := range cases {
		t.Run(n, func(t *testing.T) {
			level := c.level
			if level == "" {
				level = config.LevelSigned
			}
			f, k, m, tip := signedFixture(t, level)
			if c.setup != nil {
				c.setup(f, k)
			}
			if err := f.env.Spool.WriteApproval(c.make(f, k, m.Code)); err != nil {
				t.Fatal(err)
			}
			if r := f.apply(); r != Nothing && r != Ignored {
				t.Fatalf("a refused decision must do nothing: %s", r)
			}
			st := f.state()
			if st.Applied != "" || len(st.Questions) != 1 || st.Marks[tip] == nil || st.Marks[tip].Mark != state.MarkAsked {
				t.Fatalf("a refused decision must write nothing: %+v", st)
			}
			if ms := f.outbox(); len(ms) != 1 || !contains(ms, "was refused") {
				t.Fatalf("a refused decision gets one reply: %+v", ms)
			}
		})
	}
}

// TestCommandsNeedNoSignature: commands never need "signed".
func TestCommandsNeedNoSignature(t *testing.T) {
	f, _, _, _ := signedFixture(t, config.LevelSigned)
	if why := f.env.allowCommandOn(f.env.Approval.Inbox(), spool.CommandCheck, fixtureApprover); why != "" {
		t.Fatalf("a command of an approver on a signed host: %s", why)
	}
}
