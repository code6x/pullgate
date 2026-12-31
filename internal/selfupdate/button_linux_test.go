package selfupdate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/listener"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/telegram/faketg"
)

// chat is the chat of the rig.
func (r *rig) chat() *chatRig {
	return newChat(r.t, r.u, filepath.Join(r.t.TempDir(), "listener.json"))
}

// notice publishes the release, and the daily look sends its notice.
func (r *rig) notice(c *chatRig, rel release) faketg.Sent {
	r.t.Helper()
	r.publish(rel)
	if res := r.run(); res != ResNoticed {
		r.t.Fatalf("the daily look: %q", res)
	}
	return c.shown()
}

// TestNoticeButtonAsks: a tap on the notice of a new release brings the
// same question as /update, and installs nothing (code6x/pullgate#307).
func TestNoticeButtonAsks(t *testing.T) {
	r := newRig(t)
	c := r.chat()
	m := r.notice(c, release{version: "0.3.0"})
	if a := c.press(m, testHelper); !strings.Contains(a, "update = true") {
		t.Fatalf("an approver without update = true is told why: %q", a)
	}
	if r.spool.HasCheck() {
		t.Fatal("the tap of an approver without update = true made a request")
	}
	if a := c.press(m, testOwner); a != "Update asked." {
		t.Fatalf("the answer: %q", a)
	}
	if res := r.run(); res != ResAsked {
		t.Fatalf("after the tap: %q, want %q", res, ResAsked)
	}
	byButton := one(t, r.outbox(), spool.KindAsk, "Update pullgate to <code>0.3.0</code>?")
	if r.binSays() != "pullgate "+installed {
		t.Fatal("the button installed something")
	}
	r.now = r.now.Add(listener.CheckGap)
	if a := c.again(m, testOwner); a == "Update asked." || r.spool.HasCheck() {
		t.Fatalf("a second tap after the limit of the listener: %q", a)
	}
	// Root keeps the limit of /update itself: a listener that was taken
	// over makes root look no more often with it.
	if err := r.spool.WriteCheck(testOwner); err != nil {
		t.Fatal(err)
	}
	if res := r.run(); res != ResNothing {
		t.Fatalf("a second request within a minute: %q", res)
	}
	one(t, r.outbox(), spool.KindNotice, "less than a minute ago", "again in a minute")
	r.tap(byButton.Code, "skip")
	_, ms := r.update()
	if q := one(t, ms, spool.KindAsk); q.Text != byButton.Text {
		t.Fatalf("the question of /update is another one:\n%s\n---\n%s", q.Text, byButton.Text)
	}
}

// TestOldNoticeButtonAsksAboutTheNewest: the button names no version, so
// root asks about the newest release, with its own checks.
func TestOldNoticeButtonAsksAboutTheNewest(t *testing.T) {
	r := newRig(t)
	c := r.chat()
	m := r.notice(c, release{version: "0.3.0"})
	r.publish(release{version: "0.4.0"})
	c.press(m, testOwner)
	r.run()
	one(t, r.outbox(), spool.KindAsk, "Update pullgate to <code>0.4.0</code>?")

	// The newest one fails a check now: no question.
	r = newRig(t)
	c = r.chat()
	m = r.notice(c, release{version: "0.3.0"})
	r.publish(release{version: "0.4.0", badSum: true})
	c.press(m, testOwner)
	if res := r.run(); res != ResNoticed {
		t.Fatalf("got %q", res)
	}
	one(t, r.outbox(), spool.KindNotice, "failed a check")
}

// TestNoticeButtonAtTheLevelSigned: the button approves nothing there
// either; the question needs a passkey.
func TestNoticeButtonAtTheLevelSigned(t *testing.T) {
	r, _ := signedRig(t)
	c := r.chat()
	c.press(r.notice(c, release{version: "0.3.0"}), testOwner)
	if res := r.run(); res != ResAsked {
		t.Fatalf("got %q", res)
	}
	if q := one(t, r.outbox(), spool.KindAsk); q.Sign == "" {
		t.Fatal("the question has no link to the signing page")
	}
}

// TestNoticeForAnOlderListener: an update swaps the binary, so for a moment
// a listener of another version can get this file. The kind and the fields
// are those that every listener of the last versions knows: one without the
// button shows the text.
func TestNoticeForAnOlderListener(t *testing.T) {
	r := newRig(t)
	r.publish(release{version: "0.3.0"})
	r.run()
	files, err := filepath.Glob(filepath.Join(r.spool.Outbox(), "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if len(m) != 3 || m["kind"] != "notice" || m["text"] == nil || m["expires"] == nil {
		t.Fatalf("the notice must hold only kind, text and expires: %s", b)
	}
}

// TestNoticeWithoutTheButton: no button when root would refuse every
// request for an update; the text stays.
func TestNoticeWithoutTheButton(t *testing.T) {
	for name, change := range map[string]func(r *rig){
		"no approver with update = true": func(r *rig) { r.u.Cfg.Approvers[0].Update = false },
		"only an approver of another channel": func(r *rig) {
			r.u.Cfg.Approvers[0].Channel = "mail"
		},
		"a listener.toml that cannot be read": func(r *rig) {
			r.u.Reload = func() (*config.Listener, string) { return nil, config.LevelSigned }
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			change(r)
			r.publish(release{version: "0.3.0"})
			r.run()
			ms := r.outbox()
			if len(ms) != 1 || !strings.Contains(ms[0].Text, "<code>0.3.0</code> is out") || !ms[0].Expires.IsZero() {
				t.Fatalf("want the notice without a button: %+v", ms)
			}
		})
	}
}

// TestNoticeButtonOnEveryChannel: each channel with an approver with
// update = true gets the button; root checks the approver by the channel.
func TestNoticeButtonOnEveryChannel(t *testing.T) {
	r := newRig(t)
	second := r.withSecondChannel()
	r.publish(release{version: "0.3.0"})
	r.run()
	want := r.now.Add(ButtonTTL)
	for _, ms := range [][]spool.Message{r.outbox(), takeAll(t, second)} {
		if m := one(t, ms, spool.KindNotice); !m.Expires.Equal(want) {
			t.Fatalf("the button works until %v, want %v", m.Expires, want)
		}
	}
	// The approver of the first channel does not count on the second.
	if err := second.WriteCheck(testOwner); err != nil {
		t.Fatal(err)
	}
	if res := r.run(); res != ResNothing || second.HasCheck() {
		t.Fatalf("an approver of another channel: %q", res)
	}
	if err := second.WriteCheck(testMail); err != nil {
		t.Fatal(err)
	}
	if res := r.run(); res != ResAsked {
		t.Fatalf("the approver of the second channel: %q", res)
	}
}

// TestRequestFileWithAnythingElse: the request holds the command and the
// approvers, and nothing else. Any other file is removed, and root looks
// for nothing.
func TestRequestFileWithAnythingElse(t *testing.T) {
	good := `{"command":"update","approvers":["` + testOwner + `"]}`
	for name, content := range map[string]string{
		"a version":            `{"command":"update","approvers":["` + testOwner + `"],"version":"9.9.9"}` + "\n",
		"another command":      `{"command":"check","approvers":["` + testOwner + `"]}` + "\n",
		"no approver":          `{"command":"update","approvers":[]}` + "\n",
		"a second object":      good + "\n" + good + "\n",
		"text after it":        good + " 9.9.9\n",
		"the data of a button": "update",
		"nothing":              "",
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.publish(release{version: "0.3.0"})
			p := filepath.Join(r.spool.CheckDir(), spool.CheckFile)
			if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if res := r.run(); res != ResNothing || len(r.outbox()) != 0 {
				t.Fatalf("got %q", res)
			}
			if _, err := os.Stat(filepath.Join(r.web, "gh-calls")); err == nil || r.spool.HasCheck() {
				t.Fatal("root must remove the file, and look for nothing")
			}
		})
	}
}
