//go:build unix

package spool

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/testgit"
)

func TestMain(m *testing.M) {
	syscall.Umask(0o077)
	os.Exit(m.Run())
}

func dirs(t *testing.T) Dirs {
	t.Helper()
	d := Dirs{Base: filepath.Join(testgit.PrivateDir(t), "spool"), Name: "x"}
	if err := d.Ensure(uint32(os.Geteuid()), Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestApprovalRoundTrip(t *testing.T) {
	d := dirs(t)
	a := Approval{QuestionID: "abcdefghijklmnopqrstuv", Action: "apply", Approver: "111"}
	if err := d.WriteApproval(a); err != nil {
		t.Fatal(err)
	}
	es, err := d.TakeApprovals(os.Geteuid(), 0)
	if err != nil || len(es) != 1 || es[0].Err != nil || !reflect.DeepEqual(es[0].Approval, a) {
		t.Fatalf("%+v %v", es, err)
	}
	if es, _ := d.TakeApprovals(os.Geteuid(), 0); len(es) != 0 {
		t.Fatal("an approval is used once")
	}
}

func TestBadApprovals(t *testing.T) {
	cases := map[string]func(t *testing.T, d Dirs){
		"unknown field": func(t *testing.T, d Dirs) {
			put(t, d, `{"question_id":"abcdefghijklmnopqrstuv","action":"apply","approver":"111","sha":"x"}`)
		},
		"a level": func(t *testing.T, d Dirs) {
			put(t, d, `{"question_id":"abcdefghijklmnopqrstuv","action":"apply","approver":"111","level":"signed"}`)
		},
		"a channel": func(t *testing.T, d Dirs) {
			put(t, d, `{"question_id":"abcdefghijklmnopqrstuv","action":"apply","approver":"111","channel":"x"}`)
		},
		"the old form": func(t *testing.T, d Dirs) { put(t, d, `{"code":"abcdefghijklmnopqrstuv","action":"apply"}`) },
		"bad action": func(t *testing.T, d Dirs) {
			put(t, d, `{"question_id":"abcdefghijklmnopqrstuv","action":"run","approver":"111"}`)
		},
		"bad code":    func(t *testing.T, d Dirs) { put(t, d, `{"question_id":"x","action":"apply","approver":"111"}`) },
		"no approver": func(t *testing.T, d Dirs) { put(t, d, `{"question_id":"abcdefghijklmnopqrstuv","action":"apply"}`) },
		"bad approver": func(t *testing.T, d Dirs) {
			put(t, d, `{"question_id":"abcdefghijklmnopqrstuv","action":"apply","approver":"1 1"}`)
		},
		"long approver": func(t *testing.T, d Dirs) {
			put(t, d, `{"question_id":"abcdefghijklmnopqrstuv","action":"apply","approver":"`+strings.Repeat("1", 129)+`"}`)
		},
		"too big": func(t *testing.T, d Dirs) {
			put(t, d, `{"question_id":"abcdefghijklmnopqrstuv","action":"apply","approver":"111","evidence":"`+strings.Repeat("x", 4100)+`"}`)
		},
		"two objects": func(t *testing.T, d Dirs) {
			put(t, d, `{"question_id":"abcdefghijklmnopqrstuv","action":"apply","approver":"111"}{}`)
		},
		"a brace more": func(t *testing.T, d Dirs) {
			put(t, d, `{"question_id":"abcdefghijklmnopqrstuv","action":"apply","approver":"111"}} x`)
		},
		"a list ends": func(t *testing.T, d Dirs) {
			put(t, d, `{"question_id":"abcdefghijklmnopqrstuv","action":"apply","approver":"111"}]`)
		},
		"symlink": func(t *testing.T, d Dirs) {
			if err := os.Symlink("/etc/hostname", filepath.Join(d.Inbox(), "1.json")); err != nil {
				t.Fatal(err)
			}
		},
		"directory": func(t *testing.T, d Dirs) {
			if err := os.MkdirAll(filepath.Join(d.Inbox(), "1.json", "x"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"fifo": func(t *testing.T, d Dirs) {
			if err := syscall.Mkfifo(filepath.Join(d.Inbox(), "1.json"), 0o600); err != nil {
				t.Skip(err)
			}
		},
	}
	for n, c := range cases {
		t.Run(n, func(t *testing.T) {
			d := dirs(t)
			c(t, d)
			es, err := d.TakeApprovals(os.Geteuid(), 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(es) != 1 || es[0].Err == nil {
				t.Fatalf("must be refused: %+v", es)
			}
			if left, _ := os.ReadDir(d.Inbox()); len(left) != 0 {
				t.Fatal("a bad file must be removed")
			}
		})
	}
	d := dirs(t)
	if err := d.WriteApproval(Approval{QuestionID: "abcdefghijklmnopqrstuv", Action: "apply", Approver: "111"}); err != nil {
		t.Fatal(err)
	}
	if es, _ := d.TakeApprovals(os.Geteuid()+1, 0); len(es) != 1 || es[0].Err == nil {
		t.Fatal("a file of another owner must be refused")
	}
}

// TestApprovalWithEvidence: a decision may carry evidence of at most
// 4 KiB in all; spool only reads it, root refuses it (DESIGN.md section 30).
func TestApprovalWithEvidence(t *testing.T) {
	d := dirs(t)
	put(t, d, `{"question_id":"abcdefghijklmnopqrstuv","action":"skip","approver":"111","evidence":{"sig":"x"}}`)
	es, err := d.TakeApprovals(os.Geteuid(), 0)
	if err != nil || len(es) != 1 || es[0].Err != nil || string(es[0].Approval.Evidence) != `{"sig":"x"}` {
		t.Fatalf("%+v %v", es, err)
	}
}

func put(t *testing.T, d Dirs, s string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(d.Inbox(), "1.json"), []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSendRefusesSymlinkedOutboxAndUnsafeSpool(t *testing.T) {
	d := dirs(t)
	// The listener plants a symlink at a name: root's write must not follow it.
	target := filepath.Join(filepath.Dir(d.Base), "target")
	if err := os.Symlink(target, filepath.Join(d.Outbox(), "00000000000000000001-x.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Send(os.Getegid(), Message{Kind: KindNotice, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(target); err == nil {
		t.Fatal("root followed a symlink in the outbox")
	}
	// Ensure refuses a spool under a directory that others can write.
	if err := os.Chmod(filepath.Dir(d.Base), 0o777); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(filepath.Dir(d.Base), 0o700) }()
	if err := d.Ensure(uint32(os.Geteuid()), Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err == nil {
		t.Fatal("a spool that others can write must be refused")
	}
}

func TestOldTempFilesAreRemoved(t *testing.T) {
	d := dirs(t)
	p := filepath.Join(d.Inbox(), ".tmp-old")
	put(t, d, "{}")
	if err := os.Rename(filepath.Join(d.Inbox(), "1.json"), p); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	if es, _ := d.TakeApprovals(os.Geteuid(), 0); len(es) != 0 {
		t.Fatal("a temp file is not an approval")
	}
	if _, err := os.Lstat(p); err == nil {
		t.Fatal("an old temp file must be removed")
	}
}

func TestCheckRequestRoundTrip(t *testing.T) {
	d := dirs(t)
	if d.HasCheck() {
		t.Fatal("an empty check directory has no request")
	}
	// Many requests before root reads them are one file.
	for range 3 {
		if err := d.WriteCheck("111"); err != nil {
			t.Fatal(err)
		}
	}
	if !d.HasCheck() {
		t.Fatal("the request must be seen")
	}
	var who []string
	n, bad, err := d.TakeChecks(os.Geteuid(), func(cmd, approver string) string {
		who = append(who, cmd+":"+approver)
		return ""
	})
	if err != nil || n != 1 || len(bad) != 0 || !slices.Equal(who, []string{"check:111"}) {
		t.Fatalf("n=%d bad=%v err=%v approvers=%v", n, bad, err, who)
	}
	if n, _, _ := d.TakeChecks(os.Geteuid(), allowAll); n != 0 {
		t.Fatal("a request is used once")
	}
}

func TestBadCheckRequests(t *testing.T) {
	putCheck := func(t *testing.T, d Dirs, name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(d.CheckDir(), name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cases := map[string]func(t *testing.T, d Dirs) int{
		"symlink": func(t *testing.T, d Dirs) int {
			if err := os.Symlink("/etc/hostname", filepath.Join(d.CheckDir(), CheckFile)); err != nil {
				t.Fatal(err)
			}
			return os.Geteuid()
		},
		"wrong owner": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, checkContent)
			return os.Geteuid() + 1 // the listener is another user
		},
		"too big": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, string(make([]byte, MaxCheck+1)))
			return os.Geteuid()
		},
		"other content": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, "check config-repo\n")
			return os.Geteuid()
		},
		"the old content without an approver": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, "check\n")
			return os.Geteuid()
		},
		"no approver": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, `{"command":"check"}`)
			return os.Geteuid()
		},
		"an empty approver": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, `{"command":"check","approvers":[""]}`)
			return os.Geteuid()
		},
		"an approver with a space": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, `{"command":"check","approvers":["1 1"]}`)
			return os.Geteuid()
		},
		"an approver too long": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, `{"command":"check","approvers":["`+strings.Repeat("1", MaxApproverID+1)+`"]}`)
			return os.Geteuid()
		},
		"an unknown field": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, `{"command":"check","approvers":["111"],"instance":"other"}`)
			return os.Geteuid()
		},
		"a key in another case": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, `{"Command":"check","approvers":["111"]}`)
			return os.Geteuid()
		},
		"the old key approver": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, `{"command":"check","approver":"111"}`)
			return os.Geteuid()
		},
		"no approvers in the list": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, `{"command":"check","approvers":[]}`)
			return os.Geteuid()
		},
		"an approver twice": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, `{"command":"check","approvers":["111","111"]}`)
			return os.Geteuid()
		},
		"too many approvers": func(t *testing.T, d Dirs) int {
			ids := []string{"111"}
			for i := range MaxCommandApprovers {
				ids = append(ids, fmt.Sprint(1000+i))
			}
			b, _ := json.Marshal(Command{Command: CommandCheck, Approvers: ids})
			putCheck(t, d, CheckFile, string(b))
			return os.Geteuid()
		},
		"only approvers that root refuses": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, `{"command":"check","approvers":["222","333"]}`)
			return os.Geteuid()
		},
		"a key twice": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, `{"command":"check","approvers":["222"],"approvers":["111"]}`)
			return os.Geteuid()
		},
		"other spacing": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, `{"command": "check", "approvers": ["111"]}`)
			return os.Geteuid()
		},
		"data after the object": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, checkContent+"{}")
			return os.Geteuid()
		},
		"a command not of the list": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, `{"command":"apply","approvers":["111"]}`)
			return os.Geteuid()
		},
		"the command of another file name": func(t *testing.T, d Dirs) int {
			putCheck(t, d, RequestPause, `{"command":"resume","approvers":["111"]}`)
			return os.Geteuid()
		},
		"update outside the spool of the updates": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, `{"command":"update","approvers":["111"]}`)
			return os.Geteuid()
		},
		"an approver that root refuses": func(t *testing.T, d Dirs) int {
			putCheck(t, d, CheckFile, `{"command":"check","approvers":["222"]}`)
			return os.Geteuid()
		},
		"other name": func(t *testing.T, d Dirs) int {
			putCheck(t, d, "1.json", checkContent)
			return os.Geteuid()
		},
		"directory": func(t *testing.T, d Dirs) int {
			if err := os.MkdirAll(filepath.Join(d.CheckDir(), CheckFile, "x"), 0o700); err != nil {
				t.Fatal(err)
			}
			return os.Geteuid()
		},
		"fifo": func(t *testing.T, d Dirs) int {
			if err := syscall.Mkfifo(filepath.Join(d.CheckDir(), CheckFile), 0o600); err != nil {
				t.Skip(err)
			}
			return os.Geteuid()
		},
	}
	for n, c := range cases {
		t.Run(n, func(t *testing.T) {
			d := dirs(t)
			uid := c(t, d)
			got, bad, err := d.TakeChecks(uid, func(_, approver string) string {
				if approver != "111" {
					return "not an approver"
				}
				return ""
			})
			if err != nil {
				t.Fatal(err)
			}
			if got != 0 || len(bad) == 0 {
				t.Fatalf("must be refused: n=%d bad=%v", got, bad)
			}
			if left, _ := os.ReadDir(d.CheckDir()); len(left) != 0 {
				t.Fatal("a bad request must be removed")
			}
		})
	}
}

// otherGroup is a group of the test user other than its main group, or
// its main group when it has no other.
func otherGroup(t *testing.T) int {
	t.Helper()
	gs, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range gs {
		if g != os.Getegid() {
			return g
		}
	}
	return os.Getegid()
}

func ownerMode(t *testing.T, p string) (uid, gid int, mode os.FileMode) {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	return int(st.Uid), int(st.Gid), fi.Mode()
}

// TestOwnersAndModes checks the spool of DESIGN.md section 4: no setgid
// bit anywhere (pullgate-run@.service has RestrictSUIDSGID=yes, issue
// #19), and every outbox file has the listener's group, so the listener
// can read it.
func TestOwnersAndModes(t *testing.T) {
	uid, lgid := os.Geteuid(), otherGroup(t)
	if lgid == os.Getegid() {
		t.Log("the test user has only one group, so this test cannot show that Send sets the group")
	}
	d := Dirs{Base: filepath.Join(testgit.PrivateDir(t), "spool"), Name: "x"}
	// A spool made by v0.1.0 has a setgid outbox: Ensure takes the bit off.
	if err := os.MkdirAll(d.Outbox(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(d.Outbox(), 0o770|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	if err := d.Ensure(uint32(uid), Owners{ListenerUID: uid, ListenerGID: lgid}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path string
		gid  int
		mode os.FileMode
	}{
		{d.Base, -1, os.ModeDir | 0o755},
		{filepath.Join(d.Base, d.Name), -1, os.ModeDir | 0o755},
		{d.Outbox(), lgid, os.ModeDir | 0o770},
		{d.Inbox(), lgid, os.ModeDir | 0o700},
		{d.CheckDir(), lgid, os.ModeDir | 0o700},
	} {
		u, g, m := ownerMode(t, c.path)
		if u != uid || (c.gid >= 0 && g != c.gid) || m != c.mode {
			t.Errorf("%s: owner %d group %d mode %v, want owner %d group %d mode %v", c.path, u, g, m, uid, c.gid, c.mode)
		}
	}
	if _, err := d.Send(lgid, Message{Kind: KindNotice, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	fs, err := d.ReadOutbox()
	if err != nil || len(fs) != 1 || fs[0].Err != nil || fs[0].Message.Text != "x" {
		t.Fatalf("the outbox must hold the message: %+v %v", fs, err)
	}
	u, g, m := ownerMode(t, filepath.Join(d.Outbox(), fs[0].Name))
	if u != uid || g != lgid || m != 0o640 {
		t.Errorf("outbox file: owner %d group %d mode %v, want owner %d group %d mode -rw-r-----", u, g, m, uid, lgid)
	}
}

func TestSendDeny(t *testing.T) {
	d := dirs(t)
	if _, err := d.Send(-1, Message{Kind: KindNotice, Text: "x"}); err == nil {
		t.Error("a message with no group must be refused")
	}
	if os.Geteuid() != 0 {
		// A group the user is not in: the chown fails, and no file stays.
		gs, _ := os.Getgroups()
		in := map[int]bool{os.Getegid(): true}
		for _, g := range gs {
			in[g] = true
		}
		other := 1
		for in[other] {
			other++
		}
		if _, err := d.Send(other, Message{Kind: KindNotice, Text: "x"}); err == nil {
			t.Error("a group the chown cannot give must be an error")
		}
	}
	if left, _ := os.ReadDir(d.Outbox()); len(left) != 0 {
		t.Fatalf("a refused message must leave no file: %v", left)
	}
}

// TestReapplyRequest: the request of a tap on the re-apply button is the
// fixed file "reapply" with the command "reapply" and the approver who
// tapped (DESIGN.md sections 25 and 30).
func TestReapplyRequest(t *testing.T) {
	d := Dirs{Base: filepath.Join(t.TempDir(), "spool"), Name: "config-repo"}
	if err := d.Ensure(uint32(os.Geteuid()), Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteRequest(RequestReapply, "111"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(d.CheckDir(), "reapply"))
	if err != nil || string(b) != `{"command":"reapply","approvers":["111"]}`+"\n" {
		t.Fatalf("file %q, %v", b, err)
	}
	r, bad, err := d.TakeRequests(os.Geteuid(), allowAll)
	if err != nil || len(bad) != 0 || r.Reapply != 1 || r.Check != 0 || !r.Any() {
		t.Fatalf("requests %+v, bad %v, err %v", r, bad, err)
	}
	// Any other content is not a request.
	if err := os.WriteFile(filepath.Join(d.CheckDir(), "reapply"), []byte("reapply\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r, bad, _ := d.TakeRequests(os.Geteuid(), allowAll); r.Reapply != 0 || len(bad) != 1 {
		t.Fatalf("a bad file: %+v %v", r, bad)
	}
}

// TestRequestsNeedAnApprover: every request names a valid approver, and
// root refuses every request when it has nothing to check it against.
func TestRequestsNeedAnApprover(t *testing.T) {
	d := dirs(t)
	for _, bad := range []string{"", "1 1", "1\n", strings.Repeat("1", MaxApproverID+1)} {
		if err := d.WriteCheck(bad); err == nil {
			t.Errorf("WriteCheck(%q) must fail", bad)
		}
		if err := d.WriteRequest(RequestStatus, bad); err == nil {
			t.Errorf("WriteRequest(status, %q) must fail", bad)
		}
	}
	if err := d.WriteRequest(CheckFile, "111"); err == nil {
		t.Error("WriteRequest of the check file must fail: it is WriteCheck")
	}
	if err := d.WriteRequest("apply", "111"); err == nil {
		t.Error("WriteRequest of an unknown kind must fail")
	}
	if d.HasCheck() {
		t.Fatal("a refused write left a request")
	}
	if err := d.WriteRequest(RequestStatus, "111"); err != nil {
		t.Fatal(err)
	}
	r, bad, err := d.TakeRequests(os.Geteuid(), nil)
	if err != nil || r.Any() || len(bad) != 1 {
		t.Fatalf("a nil allow must refuse: %+v %v %v", r, bad, err)
	}
	// In the spool of the updates, the check file holds "update".
	up := Dirs{Base: d.Base, Name: SelfName}
	if err := up.Ensure(uint32(os.Geteuid()), Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	if err := up.WriteCheck("111"); err != nil {
		t.Fatal(err)
	}
	var who []string
	n, bad, err := up.TakeChecks(os.Geteuid(), func(cmd, approver string) string {
		who = append(who, cmd+":"+approver)
		return ""
	})
	if err != nil || n != 1 || len(bad) != 0 || !slices.Equal(who, []string{"update:111"}) {
		t.Fatalf("update request: %d %v %v %v", n, bad, err, who)
	}
	if err := os.WriteFile(filepath.Join(up.CheckDir(), CheckFile), []byte(checkContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, bad, _ := up.TakeChecks(os.Geteuid(), allowAll); n != 0 || len(bad) != 1 {
		t.Fatalf("a check in the spool of the updates: %d %v", n, bad)
	}
}

// TestRequestKeepsEveryApprover: a request of a second approver, before
// root reads the file, adds to it and never replaces the first: a /pause
// that root takes cannot be overwritten by one that it refuses. Root takes
// the request when it accepts one of them.
func TestRequestKeepsEveryApprover(t *testing.T) {
	d := dirs(t)
	for _, a := range []string{"111", "333", "111"} {
		if err := d.WriteRequest(RequestPause, a); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(filepath.Join(d.CheckDir(), RequestPause))
	if err != nil || string(b) != `{"command":"pause","approvers":["111","333"]}`+"\n" {
		t.Fatalf("file %q, %v", b, err)
	}
	var asked []string
	r, bad, err := d.TakeRequests(os.Geteuid(), func(_, a string) string {
		asked = append(asked, a)
		if a != "111" {
			return "not an approver of this instance"
		}
		return ""
	})
	if err != nil || len(bad) != 1 || r.Pause != 1 {
		t.Fatalf("the request of 111 must count, and the refusal of 333 is logged: %+v %v %v", r, bad, err)
	}
	if !slices.Equal(asked, []string{"111", "333"}) {
		t.Fatalf("root checks every approver: %v", asked)
	}
	// The other order: the refused one first.
	for _, a := range []string{"333", "111"} {
		if err := d.WriteRequest(RequestPause, a); err != nil {
			t.Fatal(err)
		}
	}
	r, bad, _ = d.TakeRequests(os.Geteuid(), func(_, a string) string {
		if a != "111" {
			return "not an approver of this instance"
		}
		return ""
	})
	if len(bad) != 1 || r.Pause != 1 {
		t.Fatalf("the request of 111 must count after one of 333: %+v %v", r, bad)
	}
	// A file that is not a request of this command is replaced.
	if err := os.WriteFile(filepath.Join(d.CheckDir(), RequestPause), []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteRequest(RequestPause, "333"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(d.CheckDir(), RequestPause)); string(b) != `{"command":"pause","approvers":["333"]}`+"\n" {
		t.Fatalf("file %q", b)
	}
	// At most MaxCommandApprovers: the oldest goes.
	for i := range MaxCommandApprovers + 1 {
		if err := d.WriteRequest(RequestPause, fmt.Sprint(1000+i)); err != nil {
			t.Fatal(err)
		}
	}
	b, _ = os.ReadFile(filepath.Join(d.CheckDir(), RequestPause))
	c, err := ParseCommand(b)
	if err != nil || len(c.Approvers) != MaxCommandApprovers || c.Approvers[len(c.Approvers)-1] != fmt.Sprint(1000+MaxCommandApprovers) || slices.Contains(c.Approvers, "333") {
		t.Fatalf("the newest %d approvers: %v %v", MaxCommandApprovers, c.Approvers, err)
	}
}

// TestTakeRenamesFirst: root takes a request by renaming it to a name of
// its own, so a file that the channel writes under the old name later is
// a new request; a leftover taken name of a crash is no request and does
// not stop the take.
func TestTakeRenamesFirst(t *testing.T) {
	d := dirs(t)
	if err := os.MkdirAll(filepath.Join(d.CheckDir(), takenName, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteRequest(RequestPause, "111"); err != nil {
		t.Fatal(err)
	}
	r, bad, err := d.TakeRequests(os.Geteuid(), allowAll)
	if err != nil || len(bad) != 0 || r.Pause != 1 {
		t.Fatalf("%+v %v %v", r, bad, err)
	}
	if left, _ := os.ReadDir(d.CheckDir()); len(left) != 0 {
		t.Fatalf("the taken file must be gone: %v", left)
	}
}

// TestParseCommandQuotesNothing: the error of a bad request never quotes
// the file, so nothing in it reaches the journal.
func TestParseCommandQuotesNothing(t *testing.T) {
	for _, b := range []string{`{"command":"check","approvers":["111"],"secret-marker-1":1}`, `{"secret-marker-1"`, `{"command":"secret-marker-1","approvers":["111"]}`} {
		_, err := ParseCommand([]byte(b))
		if err == nil || strings.Contains(err.Error(), "secret-marker") {
			t.Fatalf("%s: %v", b, err)
		}
	}
}

// checkContent is a valid check request of the approver 111.
const checkContent = `{"command":"check","approvers":["111"]}` + "\n"

func allowAll(string, string) string { return "" }

// TestAddRequestOnlyInItsSpool: the command add counts only in the spool
// of /add, and the spool of /add takes no other command (DESIGN.md
// section 34).
func TestAddRequestOnlyInItsSpool(t *testing.T) {
	d := dirs(t)
	ad := Dirs{Base: d.Base, Name: AddName}
	if err := ad.Ensure(uint32(os.Geteuid()), Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	write := func(dd Dirs, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dd.CheckDir(), CheckFile), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(d, `{"command":"add","approvers":["111"]}`+"\n")
	if n, bad, err := d.TakeChecks(os.Geteuid(), allowAll); n != 0 || len(bad) != 1 || err != nil {
		t.Fatalf("add in an instance spool: %d %v %v", n, bad, err)
	}
	write(ad, checkContent)
	if n, bad, err := ad.TakeChecks(os.Geteuid(), allowAll); n != 0 || len(bad) != 1 || err != nil {
		t.Fatalf("check in the spool of /add: %d %v %v", n, bad, err)
	}
	if err := ad.WriteCheck("111"); err != nil {
		t.Fatal(err)
	}
	var got string
	if n, bad, err := ad.TakeChecks(os.Geteuid(), func(cmd, _ string) string { got = cmd; return "" }); n != 1 || len(bad) != 0 || err != nil || got != CommandAdd {
		t.Fatalf("add in the spool of /add: %d %v %v %q", n, bad, err, got)
	}
}

// TestAddRequestFile: the request of /add with fields (the opt-in of
// DESIGN.md section 34) goes only to the spool of /add, one at a time,
// at most MaxAddRequestBody bytes; TakeRequests leaves it, and
// TakeAddRequest reads it strictly, once.
func TestAddRequestFile(t *testing.T) {
	d := dirs(t)
	ad := Dirs{Base: d.Base, Name: AddName}
	if err := ad.Ensure(uint32(os.Geteuid()), Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteAddRequest("111", "name = \"a\"\n"); err == nil {
		t.Fatal("an add request in an instance spool")
	}
	if r, err := d.TakeAddRequest(os.Geteuid()); r != nil || err != nil {
		t.Fatal("root reads add requests only in the spool of /add")
	}
	for _, bad := range []struct{ who, body string }{{"", "a"}, {"1 2", "a"}, {"111", strings.Repeat("x", MaxAddRequestBody+1)}} {
		if err := ad.WriteAddRequest(bad.who, bad.body); err == nil {
			t.Fatalf("written: %q", bad.who)
		}
	}
	if err := ad.WriteAddRequest("111", "name = \"a\"\n"); err != nil {
		t.Fatal(err)
	}
	if err := ad.WriteAddRequest("111", "name = \"b\"\n"); !errors.Is(err, ErrAddWaiting) {
		t.Fatalf("a second one must wait: %v", err)
	}
	if err := ad.WriteCheck("111"); err != nil {
		t.Fatal(err)
	}
	if n, bad, err := ad.TakeChecks(os.Geteuid(), allowAll); n != 1 || len(bad) != 0 || err != nil {
		t.Fatalf("TakeRequests must leave the add request: %d %v %v", n, bad, err)
	}
	r, err := ad.TakeAddRequest(os.Geteuid())
	if err != nil || r == nil || r.Approver != "111" || r.Request != "name = \"a\"\n" {
		t.Fatalf("take: %+v %v", r, err)
	}
	if r, err := ad.TakeAddRequest(os.Geteuid()); r != nil || err != nil {
		t.Fatal("taken twice")
	}
	for _, content := range []string{
		"x",
		`{"approver":"111","request":"a","command":"add"}`,
		`{"approver":"111","request":"a"} {}`,
		`{"approver":"","request":"a"}`,
		`{"approver":"111","request":"` + strings.Repeat("x", MaxAddRequestBody+1) + `"}`,
	} {
		if err := os.WriteFile(filepath.Join(ad.CheckDir(), AddRequestFile), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if r, err := ad.TakeAddRequest(os.Geteuid()); r != nil || err == nil {
			t.Fatalf("%.40q: taken", content)
		}
		if _, err := os.Lstat(filepath.Join(ad.CheckDir(), AddRequestFile)); err == nil {
			t.Fatalf("%.40q: a bad file must be removed", content)
		}
	}
	// A link, or a file of another user, is not read.
	if err := os.Symlink("/etc/hostname", filepath.Join(ad.CheckDir(), AddRequestFile)); err != nil {
		t.Fatal(err)
	}
	if r, err := ad.TakeAddRequest(os.Geteuid()); r != nil || err == nil {
		t.Fatal("a link was read")
	}
	if err := ad.WriteAddRequest("111", "a"); err != nil {
		t.Fatal(err)
	}
	if r, err := ad.TakeAddRequest(os.Geteuid() + 1); r != nil || err == nil {
		t.Fatal("a file of another user was read")
	}
}

// TestRemoveAddRequest: root removes the request of /add with fields
// unread, only in the spool of /add.
func TestRemoveAddRequest(t *testing.T) {
	d := dirs(t)
	ad := Dirs{Base: d.Base, Name: AddName}
	if err := ad.Ensure(uint32(os.Geteuid()), Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}); err != nil {
		t.Fatal(err)
	}
	if there, err := ad.RemoveAddRequest(); there || err != nil {
		t.Fatalf("none: %v %v", there, err)
	}
	if err := ad.WriteAddRequest("111", "a"); err != nil {
		t.Fatal(err)
	}
	if there, err := d.RemoveAddRequest(); there || err != nil {
		t.Fatal("only in the spool of /add")
	}
	if there, err := ad.RemoveAddRequest(); !there || err != nil {
		t.Fatalf("remove: %v %v", there, err)
	}
	if _, err := os.Lstat(filepath.Join(ad.CheckDir(), AddRequestFile)); err == nil {
		t.Fatal("not removed")
	}
	// A folder by that name, with a file in it, goes too.
	if err := os.MkdirAll(filepath.Join(ad.CheckDir(), AddRequestFile, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if there, err := ad.RemoveAddRequest(); !there || err != nil {
		t.Fatalf("remove a folder: %v %v", there, err)
	}
	if _, err := os.Lstat(filepath.Join(ad.CheckDir(), AddRequestFile)); err == nil {
		t.Fatal("the folder was not removed")
	}
}

// DropOutbox empties the outbox. It gives back only the texts of root's
// messages: the listener user can write there too, and a link leads nowhere.
func TestDropOutbox(t *testing.T) {
	d := dirs(t)
	uid := uint32(os.Geteuid())
	want := []Dropped{{KindNotice, "one"}, {KindDrift, "two"}}
	for _, m := range want {
		if _, err := d.Send(os.Getegid(), Message{Kind: m.Kind, Text: m.Text, Code: "secret-code"}); err != nil {
			t.Fatal(err)
		}
	}
	// A good message, but one byte too large.
	big := `{"kind":"notice","text":""}`
	big = strings.Replace(big, `""`, `"`+strings.Repeat("x", MaxMessage+1-len(big))+`"`, 1)
	secret := filepath.Join(d.Base, "secret")
	if err := errors.Join(
		os.WriteFile(secret, []byte(`{"kind":"notice","text":"secret"}`), 0o600),
		os.Symlink(secret, filepath.Join(d.Outbox(), "3-link.json")),
		os.WriteFile(filepath.Join(d.Outbox(), "4-bad.json"), []byte("not a message"), 0o600),
		os.WriteFile(filepath.Join(d.Outbox(), "4-other.json"), []byte(`{"text":"x","applied":"y"}`), 0o600),
		os.WriteFile(filepath.Join(d.Outbox(), "5-big.json"), []byte(big), 0o600),
		os.WriteFile(filepath.Join(d.Outbox(), ".tmp-new"), nil, 0o600), // a write that has not ended
		os.MkdirAll(filepath.Join(d.Outbox(), "6-dir", "in"), 0o700),
		syscall.Mkfifo(filepath.Join(d.Outbox(), "7-fifo.json"), 0o600),
	); err != nil {
		t.Fatal(err)
	}
	msgs, bad, err := d.DropOutbox(uid)
	if err != nil || !slices.Equal(msgs, want) || bad != 6 {
		t.Fatalf("%.200q, %d bad: %v", msgs, bad, err)
	}
	if left, _ := os.ReadDir(d.Outbox()); len(left) != 1 || left[0].Name() != ".tmp-new" {
		t.Fatalf("left: %v", left)
	}
	if _, err := os.Stat(secret); err != nil {
		t.Fatalf("the target of the link: %v", err)
	}
	// A file of another user goes unread.
	if _, err := d.Send(os.Getegid(), Message{Kind: KindNotice, Text: "one"}); err != nil {
		t.Fatal(err)
	}
	root, err := d.openOutbox(uid)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if msgs, bad, err := d.emptyOutbox(root, int(uid)+1); err != nil || len(msgs) != 0 || bad != 1 {
		t.Fatalf("a file that root did not write: %q, %d bad: %v", msgs, bad, err)
	}
	// No outbox yet: nothing to do.
	if _, _, err := (Dirs{Base: d.Base, Name: "none"}).DropOutbox(uid); err != nil {
		t.Fatal(err)
	}
}

// DropOutbox removes nothing when the outbox is not the folder that root made.
func TestDropOutboxOnlyTheRealFolder(t *testing.T) {
	link := func(to string) func(Dirs) (string, error) {
		return func(d Dirs) (string, error) {
			return filepath.Join(d.inst(), to), errors.Join(
				os.RemoveAll(d.Outbox()),
				os.MkdirAll(filepath.Join(d.inst(), to), 0o700),
				os.Symlink(to, d.Outbox()))
		}
	}
	for name, set := range map[string]func(Dirs) (dir string, err error){
		"a link to another folder":      link("../other"),
		"a link inside the instance":    link("inbox"),
		"others can write the parent":   func(d Dirs) (string, error) { return d.Outbox(), os.Chmod(d.inst(), 0o775) },
		"others can write one above it": func(d Dirs) (string, error) { return d.Outbox(), os.Chmod(d.Base, 0o775) },
	} {
		t.Run(name, func(t *testing.T) {
			d := dirs(t)
			dir, err := set(d)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, "1.json")
			if err := os.WriteFile(file, []byte(`{"kind":"notice","text":"x"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if msgs, bad, err := d.DropOutbox(uint32(os.Geteuid())); err == nil || !strings.Contains(err.Error(), "Fix: ") || len(msgs)+bad != 0 {
				t.Errorf("%v, %d bad: %v", msgs, bad, err)
			}
			if _, err := os.Stat(file); err != nil {
				t.Errorf("a file was removed: %v", err)
			}
		})
	}
}
