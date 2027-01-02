package listener

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/spool"
)

const signLink = "https://approve.example.com/sign.html#r=e30&t=dA&rp=example.com"

// askSigned puts a question of the level signed in the outbox and lets
// the listener send it: one link button, no Apply or Skip.
func (f *lfix) askSigned(id int64, c string) int64 {
	f.t.Helper()
	if _, err := f.d.Send(os.Getegid(), spool.Message{Kind: spool.KindAsk, Question: id, Code: c, Expires: f.now.Add(time.Hour), Text: "pullgate on <b>example-host</b>\nApply this commit?", Approvers: []string{strconv.Itoa(owner)}, Sign: signLink}); err != nil {
		f.t.Fatal(err)
	}
	f.l.Outbox(context.Background())
	ms := f.tg.Messages()
	m := ms[len(ms)-1]
	if m.Method != "sendMessage" || len(m.Buttons) != 1 || m.Buttons[0].URL != signLink || m.Buttons[0].CallbackData != "" {
		f.f("the signed question was not sent with one link button: %+v", m)
	}
	return m.ID
}

func signedTextFor(t testing.TB, q, action string) (string, passkey.Evidence) {
	t.Helper()
	ev := passkey.Evidence{CredentialID: "Y3JlZA", ClientDataJSON: "e30", AuthenticatorData: "AAAA", Signature: "c2ln"}
	b, err := json.Marshal(map[string]string{"question_id": q, "action": action, "credential_id": ev.CredentialID, "client_data_json": ev.ClientDataJSON, "authenticator_data": ev.AuthenticatorData, "signature": ev.Signature})
	if err != nil {
		t.Fatal(err)
	}
	return SignedPrefix + base64.RawURLEncoding.EncodeToString(b), ev
}

// TestSignedTextWritesTheEvidence: the text of the signing page, sent by
// an approver in the chat, becomes a decision with the signature as its
// evidence; the channel cannot check it, root does.
func TestSignedTextWritesTheEvidence(t *testing.T) {
	f := newL(t)
	f.askSigned(1, code)
	text, ev := signedTextFor(t, code, "skip")
	f.say(owner, chat, text, false)
	es := f.approvals()
	if len(es) != 1 || es[0].Err != nil || es[0].Approval.QuestionID != code || es[0].Approval.Action != "skip" || es[0].Approval.Approver != strconv.Itoa(owner) {
		t.Fatalf("approvals %+v", es)
	}
	var got passkey.Evidence
	if err := json.Unmarshal(es[0].Approval.Evidence, &got); err != nil || got != ev {
		t.Fatalf("the evidence: %s", es[0].Approval.Evidence)
	}
	// The question stays open for a later text (root may have refused
	// the first one), at most MaxSigned texts in all.
	for i := 1; i < MaxSigned+2; i++ {
		f.say(owner, chat, text, false)
	}
	if es := f.approvals(); len(es) != MaxSigned-1 {
		t.Fatalf("want %d more decisions, got %d", MaxSigned-1, len(es))
	}
}

// TestSignedQuestionRefusesTaps: a tap of Apply or Skip (a forged
// callback) never counts for a question that needs a signature.
func TestSignedQuestionRefusesTaps(t *testing.T) {
	f := newL(t)
	msg := f.askSigned(1, code)
	f.tap(owner, chat, msg, "a:"+code)
	if es := f.approvals(); len(es) != 0 {
		t.Fatalf("a tap on a signed question: %+v", es)
	}
}

func TestSignedTextsThatDoNotCount(t *testing.T) {
	good, _ := signedTextFor(t, code, "apply")
	other, _ := signedTextFor(t, strings.Repeat("B", 22), "apply")
	bad, _ := signedTextFor(t, code, "reapply")
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(good, SignedPrefix))
	if err != nil {
		t.Fatal(err)
	}
	more := SignedPrefix + base64.RawURLEncoding.EncodeToString(append(b, "} x"...))
	cases := map[string]func(f *lfix){
		"a stranger":          func(f *lfix) { f.say(owner+1, chat, good, false) },
		"another chat":        func(f *lfix) { f.say(owner, chat+1, good, false) },
		"an edited message":   func(f *lfix) { f.say(owner, chat, good, true) },
		"an approver outside": func(f *lfix) { f.say(helper, chat, good, false) },
		"another question":    func(f *lfix) { f.say(owner, chat, other, false) },
		"an unknown action":   func(f *lfix) { f.say(owner, chat, bad, false) },
		"not base64":          func(f *lfix) { f.say(owner, chat, SignedPrefix+"***", false) },
		"cut short":           func(f *lfix) { f.say(owner, chat, good[:len(good)-10], false) },
		"more after the end":  func(f *lfix) { f.say(owner, chat, more, false) },
		"expired": func(f *lfix) {
			f.now = f.now.Add(2 * time.Hour)
			f.say(owner, chat, good, false)
		},
	}
	for n, c := range cases {
		t.Run(n, func(t *testing.T) {
			f := newL(t)
			f.askSigned(1, code)
			c(f)
			if es := f.approvals(); len(es) != 0 {
				t.Fatalf("%s: %+v", n, es)
			}
		})
	}
	// A chat question takes no signed text.
	f := newL(t)
	f.ask(1, code)
	f.say(owner, chat, good, false)
	if es := f.approvals(); len(es) != 0 {
		t.Fatalf("a signed text for a chat question: %+v", es)
	}
}
