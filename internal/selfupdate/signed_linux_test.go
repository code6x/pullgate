package selfupdate

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/passkey/passkeytest"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

var updRP = passkey.Relying{RPID: "example.com", Origin: "https://approve.example.com"}

func signedRig(t *testing.T) (*rig, *passkeytest.Key) {
	t.Helper()
	r := newRig(t)
	k := passkeytest.NewKey(t, passkey.AlgEd25519)
	c := k.Credential()
	pub, err := c.PublicKeyText()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.u.Cfg.UsePasskeys(&config.Signing{RPID: updRP.RPID, Origin: updRP.Origin, Page: updRP.Origin + "/sign.html"},
		[]config.Passkey{{Approver: "owner", Channel: "telegram", CredentialID: passkey.B64(c.ID), Alg: c.Alg, PublicKey: pub}}); err != nil {
		t.Fatal(err)
	}
	r.u.Level = config.LevelSigned
	r.u.Counts = passkey.Counts{Dir: t.TempDir()}
	return r, k
}

// recordOf reads the update record from the link of the question, and
// checks that it is root's own.
func (r *rig) recordOf(m spool.Message) []byte {
	r.t.Helper()
	v, err := url.ParseQuery(strings.SplitN(m.Sign, "#", 2)[1])
	if err != nil {
		r.t.Fatal(err)
	}
	rec, _ := passkey.B64Decode(v.Get("r"))
	st, err := r.u.load()
	if err != nil {
		r.t.Fatal(err)
	}
	own, err := record(st.Question)
	if err != nil || string(own) != string(rec) {
		r.t.Fatalf("the link does not hold root's record: %s", rec)
	}
	return rec
}

func (r *rig) signed(code, action string, ev passkey.Evidence) Result {
	r.t.Helper()
	b, _ := json.Marshal(ev)
	if err := r.spool.WriteApproval(spool.Approval{QuestionID: code, Action: action, Approver: testOwner, Evidence: b}); err != nil {
		r.t.Fatal(err)
	}
	return r.run()
}

// TestSignedUpdate: on a host at the level signed, the update question
// links its record; a chat tap and a wrong signature install nothing,
// and the owner's signature over the record installs.
func TestSignedUpdate(t *testing.T) {
	r, k := signedRig(t)
	q := r.ask(release{version: "0.3.0"})
	if !strings.HasPrefix(q.Sign, updRP.Origin+"/sign.html#r=") {
		t.Fatalf("no signing link: %q", q.Sign)
	}
	rec := r.recordOf(q)
	if !strings.Contains(string(rec), `"kind":"update"`) || !strings.Contains(string(rec), `"version":"0.3.0"`) || !strings.Contains(string(rec), `"installed":"`+installed+`"`) {
		t.Fatalf("record: %s", rec)
	}
	if res, _ := r.tap(q.Code, "apply"); res != ResNothing {
		t.Fatalf("a chat tap on a signed host: %q", res)
	}
	if res := r.signed(q.Code, "apply", k.Sign(t, passkeytest.Good(updRP, passkey.Challenge(rec, "skip"), 0))); res != ResNothing {
		t.Fatalf("a signed skip sent as apply: %q", res)
	}
	if r.binSays() != "pullgate "+installed {
		t.Fatal("a refused decision must install nothing")
	}
	if res := r.signed(q.Code, "apply", k.Sign(t, passkeytest.Good(updRP, passkey.Challenge(rec, "apply"), 0))); res != ResInstalled {
		t.Fatalf("a good signature must install: %q", res)
	}
}

// TestUpdateQuestionOfAnotherLevel: a question asked at the level chat,
// on a host that is signed now, is asked again with a signing link.
func TestUpdateQuestionOfAnotherLevel(t *testing.T) {
	r, k := signedRig(t)
	r.u.Level = config.LevelChat
	q := r.ask(release{version: "0.3.0"})
	if q.Sign != "" {
		t.Fatal("a chat question has a link")
	}
	r.u.Level = config.LevelSigned
	r.now = r.now.Add(2 * CheckInterval)
	res, ms := r.update()
	var q2 spool.Message
	for _, m := range ms {
		if m.Kind == spool.KindAsk {
			q2 = m
		}
	}
	if res != ResAsked || q2.Code == q.Code || q2.Sign == "" {
		t.Fatalf("the question must be asked again, signed: %+v", q2)
	}
	if res, _ := r.tap(q.Code, "apply"); res != ResNothing {
		t.Fatalf("the old question: %q", res)
	}
	rec := r.recordOf(q2)
	if res := r.signed(q2.Code, "apply", k.Sign(t, passkeytest.Good(updRP, passkey.Challenge(rec, "apply"), 0))); res != ResInstalled {
		t.Fatalf("a good signature must install: %q", res)
	}
}

// TestUpdateLevelUnderTheLock: the level is read again under the lock of
// the updates: an instance that became signed while the update waited
// makes a chat tap count for nothing.
func TestUpdateLevelUnderTheLock(t *testing.T) {
	r, _ := signedRig(t)
	r.u.Level = config.LevelChat
	q := r.ask(release{version: "0.3.0"})
	cfg := r.u.Cfg
	r.u.Reload = func() (*config.Listener, string) { return cfg, config.LevelSigned }
	if res, _ := r.tap(q.Code, "apply"); res != ResNothing {
		t.Fatalf("a chat tap after the host became signed: %q", res)
	}
	if r.binSays() != "pullgate "+installed {
		t.Fatal("nothing may be installed")
	}
}

// TestUpdateReloadRefusesWithoutConfig: a listener.toml that cannot be
// read again under the lock refuses every decision.
func TestUpdateReloadRefusesWithoutConfig(t *testing.T) {
	r := newRig(t)
	q := r.ask(release{version: "0.3.0"})
	r.u.Reload = func() (*config.Listener, string) { return nil, config.LevelSigned }
	if res, _ := r.tap(q.Code, "apply"); res != ResNothing {
		t.Fatalf("a tap with no config: %q", res)
	}
	if r.binSays() != "pullgate "+installed {
		t.Fatal("nothing may be installed")
	}
}

// TestUpdateOldProgram: an update ended while this one waited for the lock.
// The old program installs nothing, and it leaves the tap for the new one.
func TestUpdateOldProgram(t *testing.T) {
	r := newRig(t)
	q := r.ask(release{version: "0.3.0"})
	if err := r.spool.WriteApproval(spool.Approval{QuestionID: q.Code, Action: "apply", Approver: testOwner}); err != nil {
		t.Fatal(err)
	}
	r.u.Still = func() error {
		if l, err := (state.Dir{Path: r.u.StateDir}).Lock(false); !errors.Is(err, state.ErrBusy) {
			_ = l.Close()
			t.Errorf("asked without the lock: %v", err)
		}
		return errors.New("an update replaced it")
	}
	if res, err := r.u.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "an update replaced it") {
		t.Fatalf("got %q, %v", res, err)
	}
	if ms := r.outbox(); r.binSays() != "pullgate "+installed || len(ms) != 0 {
		t.Fatalf("the old program did something: %+v", ms)
	}
	r.u.Still = func() error { return nil }
	if res := r.run(); res != ResInstalled {
		t.Fatalf("the new program: %q", res)
	}
}
