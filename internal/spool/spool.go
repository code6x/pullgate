// Package spool holds the files between root and the listener (DESIGN.md
// section 8): the outbox (root to listener), the inbox (listener to root)
// and the check directory (check requests, listener to root). Root never follows a path that the listener can change: it works
// through os.Root, and creates files with O_EXCL|O_NOFOLLOW.
package spool

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Message kinds of the outbox.
const (
	KindAsk  = "ask"
	KindEdit = "edit"
	// KindNotice is a new message. With expires, in the spool of the
	// updates (SelfName), it is the notice of a new release: until then it
	// may have one button that asks for the update as /update does
	// (DESIGN.md section 15). It is no kind and no field of its own, so a
	// channel that does not know the button shows the text.
	KindNotice = "notice"
	KindReply  = "reply"
	// KindDrift is a drift notice with the button "Apply the same commit
	// again" ([drift] reapply = "ask", DESIGN.md section 25): text and
	// expires. The listener keeps no code for it; a tap only writes the
	// request file RequestReapply.
	KindDrift = "drift"
)

// Message is one outbox file.
type Message struct {
	Kind     string    `json:"kind"`
	Question int64     `json:"question,omitempty"`
	Code     string    `json:"code,omitempty"`
	Expires  time.Time `json:"expires,omitzero"`
	Text     string    `json:"text"`
	// Approvers are the IDs of the approvers of the channel that root
	// accepts for a question (DESIGN.md section 30). The listener only
	// uses them to leave a question open for them when someone else taps
	// it; root checks every decision itself.
	Approvers []string `json:"approvers,omitempty"`
	// Sign is the link to the signing page with the question record, for
	// a question at the level "signed" (DESIGN.md section 30). The
	// channel shows it instead of the Apply and Skip buttons; a tap of
	// those would be refused.
	Sign string `json:"sign,omitempty"`
}

// Approval is one decision in the inbox (DESIGN.md sections 8 and 30).
// It holds no level, no channel name, no SHA, no version and no path:
// root takes the channel from the inbox folder and its owner, and the SHA
// from its own question record.
type Approval struct {
	// QuestionID is the question_id of root's question record (today's
	// code).
	QuestionID string `json:"question_id"`
	Action     string `json:"action"` // "apply" or "skip"
	// Approver is the ID, inside the channel, of the person who chose
	// (for Telegram, the user ID).
	Approver string `json:"approver"`
	// Evidence is the optional proof of the level "signed": a passkey
	// signature (passkey.Evidence). Root checks it against its own record
	// of the question.
	Evidence json.RawMessage `json:"evidence,omitempty"`
}

// MaxApproval is the largest inbox file.
const MaxApproval = 4096

// MaxApproverID is the longest approver ID of a decision.
const MaxApproverID = 128

// MaxMessage is the largest outbox file.
const MaxMessage = 64 << 10

// Owners are the users of the spool.
type Owners struct {
	ListenerUID int // owns the inbox
	ListenerGID int // the group of the outbox
}

// Dirs is the spool of one instance: Base/NAME/{outbox,inbox}.
type Dirs struct {
	Base string // /var/spool/pullgate
	Name string
}

func (d Dirs) inst() string { return filepath.Join(d.Base, d.Name) }

// Outbox is the path of the outbox.
func (d Dirs) Outbox() string { return filepath.Join(d.inst(), "outbox") }

// Inbox is the path of the inbox.
func (d Dirs) Inbox() string { return filepath.Join(d.inst(), "inbox") }

// CheckDir is the path of the directory of check requests.
func (d Dirs) CheckDir() string { return filepath.Join(d.inst(), "check") }

// Receipts is the path of the directory of receipts: the listener writes
// one for each outbox file it handled (DESIGN.md section 8).
func (d Dirs) Receipts() string { return filepath.Join(d.inst(), "receipts") }

// Receipt contents. A receipt holds nothing from the message.
const (
	ReceiptSent   = "sent\n"   // the channel's service took the message
	ReceiptFailed = "failed\n" // the file was unreadable, or the channel's service refused it, and it was removed
)

// MaxReceipt is the largest receipt file root reads.
const MaxReceipt = 16

// MaxReceipts is the most receipts root reads in one call.
const MaxReceipts = 1000

// ErrNotKept is the error of a read-back that found another owner or mode
// than the one pullgate set.
var ErrNotKept = errors.New("the kernel did not keep the owner or the mode that pullgate set")

// SelfName is the spool name of the updates of pullgate itself (DESIGN.md
// section 15): Base/_update/{outbox,inbox,check}. An instance name matches
// [a-z0-9][a-z0-9-]{0,31}, so no instance can have this name.
const SelfName = "_update"

// HostName is the spool name of the host check (DESIGN.md section 32):
// Base/_host/outbox, for its notices and the answers to /host, and
// Base/_host/check/request, the request of /host. Like SelfName, no instance can have
// this name.
const HostName = "_host"

// RebootName is the spool name of /reboot (DESIGN.md section 33):
// Base/_reboot/check/request, its inbox and its outbox. Like SelfName, no
// instance can have it.
const RebootName = "_reboot"

// AddName is the spool name of /add (DESIGN.md section 34): the check
// request "add" (look at the add requests now), the inbox of the taps on
// an add question, and its outbox. Like SelfName, no instance can have
// it.
const AddName = "_add"

// CheckFile is the one name a check request has in the check directory.
const CheckFile = "request"

// MaxCheck is the largest request file root reads: MaxCommandApprovers
// IDs of MaxApproverID characters, each escaped by JSON at most six-fold.
const MaxCheck = 32 << 10

func randName() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return ".tmp-" + hex.EncodeToString(b)
}

// seqName is a name that sorts by time.
func seqName() string {
	return fmt.Sprintf("%020d-%s.json", time.Now().UnixNano(), randName()[5:])
}

// writeIn writes data as a new file in dir, through os.Root: a random
// temporary name with O_EXCL|O_NOFOLLOW, then a rename in the same dir to
// final (a new sequence name when final is ""). With gid >= 0 the file gets
// that group before it is renamed, so a reader never sees it with another.
// The owner and the mode are read back before the rename. It returns the
// final name.
func writeIn(dir string, data []byte, mode os.FileMode, gid int, final string) (string, error) {
	return writeInAs(dir, data, mode, -1, gid, final, time.Time{})
}

// writeInAs is writeIn with the owner uid (-1: this process's), and with the
// time at of the file (zero: now, as the system sets it).
func writeInAs(dir string, data []byte, mode os.FileMode, uid, gid int, final string, at time.Time) (string, error) {
	owner := uid
	if owner < 0 {
		owner = ownerUID()
	}
	root, err := openSpoolRoot(dir)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", dir, err)
	}
	defer func() { _ = root.Close() }()
	tmp := randName()
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|safeWriteFlags, 0o600)
	if err != nil {
		return "", fmt.Errorf("write in %s: %w", dir, err)
	}
	_, err = f.Write(data)
	if err == nil {
		err = FixMode(f, uid, gid, mode)
	}
	if err == nil {
		err = readBack(f, "a new file in "+dir, owner, gid, mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && !at.IsZero() {
		err = root.Chtimes(tmp, at, at)
	}
	if final == "" {
		final = seqName()
	}
	if err == nil {
		err = root.Rename(tmp, final)
	}
	if err != nil {
		_ = root.Remove(tmp)
		return "", fmt.Errorf("write in %s: %w", dir, err)
	}
	return final, nil
}

// Send writes a message to the outbox (root). The file is owned by root,
// with group gid (the group of the listener user, Owners.ListenerGID) and
// mode 0640, so the listener can read it (DESIGN.md section 4). It returns
// the name of the file: the receipt of the listener has the same name.
func (d Dirs) Send(gid int, m Message) (string, error) {
	return d.SendAs(gid, NewMessageName(), m)
}

// NewMessageName is a new outbox file name, for SendAs.
func NewMessageName() string { return seqName() }

// SendAs is Send with the file name of NewMessageName, so that root can
// save the name with a question before the listener can see the file.
func (d Dirs) SendAs(gid int, name string, m Message) (string, error) {
	if name == "" || strings.HasPrefix(name, ".") || strings.ContainsRune(name, '/') {
		return "", errors.New("write in the outbox: not a message name. This is a bug in pullgate")
	}
	if gid < 0 {
		return "", errors.New("write in the outbox: no group for the listener. This is a bug in pullgate")
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return writeIn(d.Outbox(), b, 0o640, gid, name)
}

// DoctorPrefix starts the name of the test file that pullgate doctor
// writes to the outbox. The name starts with ".", so the listener never
// sends it.
const DoctorPrefix = ".doctor-"

// WriteDoctorTest writes a small file to the outbox as Send does, under a
// name that the listener skips, and returns its path. The caller removes
// it with RemoveDoctorTest.
func (d Dirs) WriteDoctorTest(gid int) (string, error) {
	if gid < 0 {
		return "", errors.New("write in the outbox: no group for the listener. This is a bug in pullgate")
	}
	n, err := writeIn(d.Outbox(), []byte("{}"), 0o640, gid, DoctorPrefix+randName()[5:])
	if err != nil {
		return "", err
	}
	return filepath.Join(d.Outbox(), n), nil
}

// RemoveDoctorTest removes a file of WriteDoctorTest.
func (d Dirs) RemoveDoctorTest(path string) error {
	n := filepath.Base(path)
	if filepath.Dir(path) != d.Outbox() || !strings.HasPrefix(n, DoctorPrefix) {
		return errors.New("not a doctor test file. This is a bug in pullgate")
	}
	root, err := openSpoolRoot(d.Outbox())
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.Remove(n)
}

// WriteReceipt writes the receipt of the outbox file name (the listener):
// ReceiptSent when sent is true, else ReceiptFailed.
func (d Dirs) WriteReceipt(name string, sent bool) error {
	if name == "" || strings.HasPrefix(name, ".") || strings.ContainsRune(name, '/') {
		return errors.New("not an outbox file name. This is a bug in pullgate")
	}
	c := ReceiptFailed
	if sent {
		c = ReceiptSent
	}
	_, err := writeIn(d.Receipts(), []byte(c), 0o600, -1, name)
	return err
}

// TakeReceipts reads and removes the receipts (root): the map holds true
// for a sent message and false for a failed one, by outbox file name. Each
// file must be a regular file owned by the listener user, with one of the
// two contents; a bad file is removed and comes back as an error. A
// missing directory (made by an older version) is no receipt.
func (d Dirs) TakeReceipts(listenerUID int) (map[string]bool, []error, error) {
	root, err := openSpoolRoot(d.Receipts())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()
	// At most MaxReceipts names are read; the rest waits for the next run.
	dir, err := root.Open(".")
	if err != nil {
		return nil, nil, err
	}
	all, err := dir.Readdirnames(MaxReceipts)
	_ = dir.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, err
	}
	var names []string
	for _, n := range all {
		if !strings.HasPrefix(n, ".") {
			names = append(names, n)
			continue
		}
		// No dot file belongs here but a fresh .tmp- file of the listener:
		// removed, so they cannot fill the batch for good.
		if fi, err := root.Lstat(n); err == nil && (!strings.HasPrefix(n, ".tmp-") || time.Since(fi.ModTime()) > time.Minute) {
			_ = root.Remove(n)
		}
	}
	out := map[string]bool{}
	var bad []error
	for _, n := range names {
		b, err := readOne(root, n, MaxReceipt, listenerUID)
		if rerr := root.Remove(n); rerr != nil && err == nil {
			err = rerr
		}
		switch {
		case err != nil:
		case string(b) == ReceiptSent:
			out[n] = true
			continue
		case string(b) == ReceiptFailed:
			out[n] = false
			continue
		default:
			err = errors.New("not the content of a receipt")
		}
		bad = append(bad, fmt.Errorf("receipt %s: %w", n, err))
	}
	return out, bad, nil
}

// PeekReceipt reads the receipt of the outbox file name and leaves it in
// place (for pullgate status). found is false when there is none or it is
// bad.
func (d Dirs) PeekReceipt(listenerUID int, name string) (sent, found bool) {
	if name == "" || strings.HasPrefix(name, ".") || strings.ContainsRune(name, '/') {
		return false, false
	}
	root, err := openSpoolRoot(d.Receipts())
	if err != nil {
		return false, false
	}
	defer func() { _ = root.Close() }()
	b, err := readOne(root, name, MaxReceipt, listenerUID)
	switch {
	case err != nil:
		return false, false
	case string(b) == ReceiptSent:
		return true, true
	case string(b) == ReceiptFailed:
		return false, true
	}
	return false, false
}

// OutboxHas reports whether the outbox still holds the file name: the
// listener has not handled it yet.
func (d Dirs) OutboxHas(name string) bool {
	root, err := openSpoolRoot(d.Outbox())
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	_, err = root.Lstat(name)
	return err == nil
}

// WriteApproval writes an approval to the inbox (the listener).
func (d Dirs) WriteApproval(a Approval) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	if len(b) > MaxApproval {
		return fmt.Errorf("the decision is %d bytes, at most %d", len(b), MaxApproval)
	}
	_, err = writeIn(d.Inbox(), b, 0o600, -1, "")
	return err
}

// Requeue puts a decision that root took, and did not decide on, back
// into the inbox for the next start (root): owned by the channel's user,
// as the channel wrote it, so root checks it again as one of the
// channel's. A file name of a new sequence, so it comes after older ones.
func (d Dirs) Requeue(a Approval, o Owners) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	if len(b) > MaxApproval {
		return fmt.Errorf("the decision is %d bytes, at most %d", len(b), MaxApproval)
	}
	_, err = writeInAs(d.Inbox(), b, 0o600, o.ListenerUID, -1, "", time.Time{})
	return err
}

// WriteCheck writes a check request (the listener) of the approver: the
// command "check", "update" in the spool of the updates, "reboot" in the
// spool of /reboot, "add" in that of /add, or "host" in that of the host
// check. It always has the same name, so many requests
// before root reads them are one file.
func (d Dirs) WriteCheck(approver string) error {
	return d.writeCommand(CheckFile, checkCommand(d.Name), approver, time.Now())
}

// checkCommand is the one command that the check request of the spool
// name may hold.
func checkCommand(name string) string {
	switch name {
	case SelfName:
		return CommandUpdate
	case RebootName:
		return CommandReboot
	case AddName:
		return CommandAdd
	case HostName:
		return CommandHost
	}
	return CommandCheck
}

// writeCommand writes the request file of one command with the approver
// in it. When the file is there still (root has not read it), the
// approvers in it stay and this one is added: a later request of another
// approver never replaces an earlier one. Only the channel writes here. now is
// when the command came.
func (d Dirs) writeCommand(file, cmd, approver string, now time.Time) error {
	if !validApprover(approver) {
		return errors.New("bad approver ID: it must be 1 to 128 printable ASCII characters")
	}
	c := Command{Command: cmd}
	var at time.Time
	if root, err := openSpoolRoot(d.CheckDir()); err == nil {
		c.Approvers, at, err = waitingRequest(root, file, cmd)
		_ = root.Close()
		if err != nil {
			return fmt.Errorf("read the request %s/%s that waits: %w. Fix: check the disk and the memory of this host", d.CheckDir(), file, err)
		}
	}
	switch {
	case file == RequestResume && slices.Equal(c.Approvers, []string{approver}):
		// The same person again: only the new one says when it was sent. A
		// pause can be newer than the first one.
		c.Approvers = nil
	case slices.Contains(c.Approvers, approver):
		// The file says it already, and root has not taken it yet. A new file
		// could only come after root took this one, and then the command would
		// run twice.
		return nil
	}
	switch {
	case file != RequestResume:
		at = time.Time{}
	case len(c.Approvers) == 0:
		at = now
	default:
		// The file keeps the time of the first /resume. Root may take that one
		// just now, and then its approvers come again in the new file: this
		// must not count after a /pause that came in between.
	}
	c.Approvers = append(c.Approvers, approver)
	for {
		b, err := json.Marshal(c)
		if err != nil {
			return err
		}
		if len(c.Approvers) <= MaxCommandApprovers && len(b)+1 <= MaxCheck {
			_, err = writeInAs(d.CheckDir(), append(b, '\n'), 0o600, -1, -1, file, at)
			if err == nil {
				// A power cut must not lose a /pause and keep an older /resume.
				d.syncChecks()
			}
			return err
		}
		if len(c.Approvers) == 1 {
			return fmt.Errorf("the request of this approver ID is larger than %d bytes, so root would refuse it. Fix: use a shorter ID, without the characters < > & \" \\", MaxCheck)
		}
		c.Approvers = c.Approvers[1:] // the oldest goes; the new one stays
	}
}

// waitingRequest is a request file that root has not taken: the approvers in it,
// and its time. A file that may be good is an error: it must not be replaced.
func waitingRequest(root *os.Root, file, cmd string) ([]string, time.Time, error) {
	b, at, err := readRequestFile(root, file, MaxCheck, os.Geteuid())
	if later(err) {
		return nil, time.Time{}, err
	}
	if err != nil {
		return nil, time.Time{}, nil
	}
	c, err := ParseCommand(b)
	if err != nil || c.Command != cmd {
		return nil, time.Time{}, nil
	}
	return c.Approvers, at, nil
}

// later reports whether a file could not be read now, and may be good: the disk
// or the memory of the host has a problem.
func later(err error) bool {
	return errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) || errors.Is(err, syscall.ENOMEM)
}

// MaxCommandApprovers is the most approvers one request file holds: as
// many as a host may have (config.MaxApprovers).
const MaxCommandApprovers = 32

// takenName is the name of a request file that root took, while it reads
// it. It starts with ".", so it is never a request.
const takenName = ".taken"

// heldPause is the name of a request "pause" that root took, until the pause
// is in place (TakePause, PauseDone). So a stop of root in between loses
// nothing: the next run finds it here.
const heldPause = ".pause"

// HoldsPause reports whether a /pause that root took is still to be done: a
// run stopped before its end.
func (d Dirs) HoldsPause() bool {
	root, err := openSpoolRoot(d.CheckDir())
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	_, err = root.Lstat(heldPause)
	return err == nil
}

// TakePause takes the request "pause" (root), and reports whether there was a
// valid one. The file stays on the disk until PauseDone.
//
// The last command must win, and in doubt /pause. So root calls this after
// TakeOthers, for each channel, and a "resume" of the same run does nothing next
// to a "pause". A "resume" that is left from before the pause is refused by its
// time, by TakeOthers of a later run. With an error, a "pause" may be there still,
// and root must not go on.
func (d Dirs) TakePause(listenerUID int, allow Allow) (bool, []error, error) {
	root, err := openSpoolRoot(d.CheckDir())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil, nil
		}
		return false, nil, fmt.Errorf("open the check directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	var bad []error
	_, err = root.Lstat(heldPause)
	if err := d.readAgain(err); err != nil {
		return false, nil, err
	}
	if err == nil {
		// Of a run that did not end well. With it, a new "pause" says nothing
		// more. It must go too, or the path unit starts the run again and
		// again for it.
		ok, b := d.readRequest(root, heldPause, RequestPause, listenerUID, allow, time.Time{})
		if err := d.readAgain(b...); err != nil {
			return false, nil, err
		}
		if bad = b; ok {
			if err := root.RemoveAll(RequestPause); err != nil {
				bad = append(bad, fmt.Errorf("check file %s: cannot remove it: %w. Fix: remove it as root", RequestPause, err))
			}
			return true, bad, nil
		}
		if err := root.RemoveAll(heldPause); err != nil {
			return false, bad, fmt.Errorf("remove %s/%s: %w. Fix: remove it as root", d.CheckDir(), heldPause, err)
		}
	}
	if err := root.Rename(RequestPause, heldPause); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, bad, nil
		}
		return false, bad, fmt.Errorf("take the request %s/%s: %w. Fix: remove it as root", d.CheckDir(), RequestPause, err)
	}
	ok, b := d.readRequest(root, heldPause, RequestPause, listenerUID, allow, time.Time{})
	if err := d.readAgain(b...); err != nil {
		return false, bad, err
	}
	bad = append(bad, b...)
	if !ok {
		if err := root.RemoveAll(heldPause); err != nil {
			bad = append(bad, fmt.Errorf("check file %s: cannot remove it after the take: %w. Fix: remove %s/%s as root", RequestPause, err, d.CheckDir(), heldPause))
		}
	}
	return ok, bad, nil
}

// readAgain is the error of a /pause that could not be read now. It stays.
func (d Dirs) readAgain(errs ...error) error {
	if i := slices.IndexFunc(errs, later); i >= 0 {
		return fmt.Errorf("read a /pause in %s: %w. It stays for the next run. Fix: check the disk and the memory of this host", d.CheckDir(), errs[i])
	}
	return nil
}

// PauseWaits reports whether a valid /pause is there that is not done yet, also
// one that root has not taken. It removes nothing.
func (d Dirs) PauseWaits(listenerUID int, allow Allow) (bool, error) {
	root, err := openSpoolRoot(d.CheckDir())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("open the check directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	for _, file := range []string{heldPause, RequestPause} {
		if _, err := root.Lstat(file); err != nil {
			if err := d.readAgain(err); err != nil {
				return false, err
			}
			continue
		}
		ok, bad := d.readRequest(root, file, RequestPause, listenerUID, allow, time.Time{})
		if err := d.readAgain(bad...); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// syncChecks brings the check directory to the disk.
func (d Dirs) syncChecks() {
	root, err := openSpoolRoot(d.CheckDir())
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	if f, err := root.Open("."); err == nil {
		_ = f.Sync() // some systems cannot do it for a folder
		_ = f.Close()
	}
}

// PauseDone removes the request that TakePause holds: its pause is in place.
func (d Dirs) PauseDone() error {
	root, err := openSpoolRoot(d.CheckDir())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open the check directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	if err := root.RemoveAll(heldPause); err != nil {
		return fmt.Errorf("remove %s/%s: %w. Fix: remove it as root", d.CheckDir(), heldPause, err)
	}
	return nil
}

// Pending reports whether the request file of the kind (CheckFile for a
// check) is there still: root has not taken it yet, so the path unit
// started for it already. It reads nothing.
func (d Dirs) Pending(kind string) bool {
	if _, ok := commandOf[kind]; !ok {
		return false
	}
	root, err := openSpoolRoot(d.CheckDir())
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	fi, err := root.Lstat(kind)
	return err == nil && fi.Mode().IsRegular()
}

// HasCheck reports whether the check directory holds a file whose name
// does not start with ".". It reads and removes nothing. It opens the
// instance directory first and "check" inside it, so it never follows a
// symlink in place of "check".
func (d Dirs) HasCheck() bool { return d.hasFiles("check") }

// HasInbox reports whether the inbox holds a file (not a temp file): a
// decision that root has not taken yet.
func (d Dirs) HasInbox() bool { return d.hasFiles("inbox") }

// hasFiles reports whether the folder sub of the instance holds a file
// whose name does not start with a dot.
func (d Dirs) hasFiles(sub string) bool {
	inst, err := openSpoolRoot(d.inst())
	if err != nil {
		return false
	}
	defer func() { _ = inst.Close() }()
	root, err := inst.OpenRoot(sub)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(".")
	if err != nil {
		return false
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		return false
	}
	for _, n := range names {
		if !strings.HasPrefix(n, ".") {
			return true
		}
	}
	return false
}

// Request kinds besides the check request (code6x/pullgate#32). Each has
// one file name, and its content is a Command: no data from the message
// but the command and the approver who sent it (DESIGN.md section 30).
const (
	RequestStatus   = "status"
	RequestPause    = "pause"
	RequestResume   = "resume"    // code6x/pullgate#33
	RequestAskAgain = "ask-again" // code6x/pullgate#33
	RequestDoctor   = "doctor"    // code6x/pullgate#50
	RequestReapply  = "reapply"   // code6x/pullgate#84: the tap on a drift notice
)

// The fixed list of commands (DESIGN.md section 30), and "reapply", the
// tap on a drift notice.
const (
	CommandCheck    = "check"
	CommandStatus   = "status"
	CommandPause    = "pause"
	CommandResume   = "resume"
	CommandAskAgain = "ask_again"
	CommandUpdate   = "update"
	CommandDoctor   = "doctor"
	CommandReapply  = "reapply"
	CommandReboot   = "reboot" // only in the spool of /reboot (RebootName)
	CommandAdd      = "add"    // only in the spool of /add (AddName)
	CommandHost     = "host"   // only in the spool of the host check (HostName)
)

// Command is the content of one request file: the command, which must
// match the file name, and the approvers who sent it since root last read
// the file (each one a person's ID inside the channel), oldest first.
// Root checks each approver itself.
type Command struct {
	Command   string   `json:"command"`
	Approvers []string `json:"approvers"`
}

// commandOf is the command that each request file name must hold.
var commandOf = map[string]string{
	CheckFile:       CommandCheck,
	RequestStatus:   CommandStatus,
	RequestPause:    CommandPause,
	RequestResume:   CommandResume,
	RequestAskAgain: CommandAskAgain,
	RequestDoctor:   CommandDoctor,
	RequestReapply:  CommandReapply,
}

// WriteRequest writes a request of one of the kinds above (the listener),
// with the approver who sent it.
func (d Dirs) WriteRequest(kind, approver string) error {
	return d.WriteRequestAt(kind, approver, time.Now())
}

// WriteRequestAt is WriteRequest for a command that came at the time now. Only
// a /resume keeps it: root compares it with the time of the pause.
func (d Dirs) WriteRequestAt(kind, approver string, now time.Time) error {
	cmd, ok := commandOf[kind]
	if !ok || kind == CheckFile {
		return fmt.Errorf("unknown request kind %q", kind)
	}
	return d.writeCommand(kind, cmd, approver, now)
}

// Requests counts the valid requests that TakeRequests took.
type Requests struct{ Check, Status, Pause, Resume, AskAgain, Doctor, Reapply int }

// Add sums the requests of two channels.
func (r Requests) Add(o Requests) Requests {
	return Requests{r.Check + o.Check, r.Status + o.Status, r.Pause + o.Pause, r.Resume + o.Resume, r.AskAgain + o.AskAgain, r.Doctor + o.Doctor, r.Reapply + o.Reapply}
}

// Any reports whether there was a valid request.
func (r Requests) Any() bool {
	return r.Check+r.Status+r.Pause+r.Resume+r.AskAgain+r.Doctor+r.Reapply > 0
}

// Allow says why root refuses the command of the approver, or "" when it
// accepts it. Root decides; the spool only reads. A request counts when
// allow accepts one of its approvers.
type Allow func(command, approver string) string

// TakeChecks is TakeRequests, for callers that know only check requests.
func (d Dirs) TakeChecks(listenerUID int, allow Allow) (int, []error, error) {
	r, bad, err := d.TakeRequests(listenerUID, allow)
	return r.Check, bad, err
}

// TakeRequests reads and removes every file in the check directory (root).
// It returns the valid requests, and an error for each bad or refused
// file. A valid request is a regular file owned by the listener user,
// with one of the names above and, as its content, a strict Command of
// that name ("update" for CheckFile in the spool of the updates) whose
// approver allow accepts. A nil allow refuses every request.
func (d Dirs) TakeRequests(listenerUID int, allow Allow) (Requests, []error, error) {
	return d.take(listenerUID, allow, "", time.Time{})
}

// TakeOthers is TakeRequests without "pause", which is for TakePause. It
// refuses a "resume" that is not newer than paused, the time of the pause that is
// there (zero: there is none).
func (d Dirs) TakeOthers(listenerUID int, allow Allow, paused time.Time) (Requests, []error, error) {
	return d.take(listenerUID, allow, RequestPause, paused)
}

// take takes every file but the one with the name not.
func (d Dirs) take(listenerUID int, allow Allow, not string, paused time.Time) (Requests, []error, error) {
	var r Requests
	root, err := openSpoolRoot(d.CheckDir())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return r, nil, nil
		}
		return r, nil, fmt.Errorf("open the check directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	names, err := list(root)
	if err != nil {
		return r, nil, fmt.Errorf("read the check directory: %w", err)
	}
	counts := map[string]*int{
		CheckFile: &r.Check, RequestStatus: &r.Status, RequestPause: &r.Pause, RequestResume: &r.Resume,
		RequestAskAgain: &r.AskAgain, RequestDoctor: &r.Doctor, RequestReapply: &r.Reapply,
	}
	var bad []error
	for _, name := range names {
		if d.Name == AddName && name == AddRequestFile {
			// TakeAddRequest takes it.
			continue
		}
		if name == not {
			continue
		}
		// Take the file first: rename it to root's one name, then read
		// and remove that. A request that the channel writes meanwhile
		// is a new file under the old name, for the next run; it is never
		// removed unread. A file that cannot be taken is a bad file; the
		// others are still taken.
		if rerr := root.RemoveAll(takenName); rerr != nil {
			return r, bad, fmt.Errorf("remove %s/%s: %w. Fix: remove it as root", d.CheckDir(), takenName, rerr)
		}
		if rerr := root.Rename(name, takenName); rerr != nil {
			bad = append(bad, fmt.Errorf("check file %s: cannot take it: %w. Fix: remove it as root", name, rerr))
			continue
		}
		ok, b := d.readRequest(root, takenName, name, listenerUID, allow, paused)
		bad = append(bad, b...)
		if rerr := root.RemoveAll(takenName); rerr != nil {
			bad = append(bad, fmt.Errorf("check file %s: cannot remove it after the take: %w. Fix: remove %s/%s as root", name, rerr, d.CheckDir(), takenName))
		}
		if ok {
			*counts[name]++ // readRequest knows only these names
		}
	}
	return r, bad, nil
}

// readRequest reads the request name from file, the name that root gave it, and
// reports whether it counts: it is valid, and allow accepts one of its approvers.
// A "resume" must be newer than paused.
func (d Dirs) readRequest(root *os.Root, file, name string, listenerUID int, allow Allow, paused time.Time) (bool, []error) {
	want, known := commandOf[name]
	if name == CheckFile {
		want = checkCommand(d.Name)
	}
	b, at, err := readRequestFile(root, file, MaxCheck, listenerUID)
	var c Command
	switch {
	case err != nil:
	case !known:
		err = errors.New("not the name of a request")
	default:
		c, err = ParseCommand(b)
	}
	switch {
	case err != nil:
	case c.Command != want:
		err = fmt.Errorf("the command %q is not the one of this file name (%q)", c.Command, want)
	case name == RequestResume && !paused.IsZero() && !at.After(paused):
		err = errors.New("a /resume from before the pause does nothing")
	case allow == nil:
		err = errors.New("refused: root has no approvers to check it against")
	}
	if err != nil {
		return false, []error{fmt.Errorf("check file %s: %w", name, err)}
	}
	// Every approver is checked, so each refused one is logged, also next to
	// one that root takes.
	var bad []error
	taken := false
	for i, a := range c.Approvers {
		if why := allow(c.Command, a); why != "" {
			bad = append(bad, fmt.Errorf("check file %s: refused for its approver %d of %d: %s", name, i+1, len(c.Approvers), why))
		} else {
			taken = true
		}
	}
	return taken, bad
}

// AddRequestFile is the name of a request of /add with fields (the
// Telegram opt-in of DESIGN.md section 34) in the check directory of
// AddName. Root reads it only when root's own config has the opt-in on.
const AddRequestFile = "add-request"

// MaxAddRequestBody is the most bytes of the fields of one /add: the
// size of a request file.
const MaxAddRequestBody = 4096

// AddRequest is the content of AddRequestFile: who sent it, and the
// key = value lines after /add, as they came. Root parses them as a
// request file.
type AddRequest struct {
	Approver string `json:"approver"`
	Request  string `json:"request"`
}

// ErrAddWaiting is the error of WriteAddRequest when root has not read
// the last one yet.
var ErrAddWaiting = errors.New("an add request from the chat waits for root already")

// WriteAddRequest writes the request of /add with fields (the listener).
// Only one waits at a time: a second one before root read the first is
// refused with ErrAddWaiting.
func (d Dirs) WriteAddRequest(approver, body string) error {
	if d.Name != AddName {
		return errors.New("an add request goes only to the spool of /add")
	}
	if !validApprover(approver) {
		return errors.New("bad approver ID: it must be 1 to 128 printable ASCII characters")
	}
	if len(body) > MaxAddRequestBody {
		return fmt.Errorf("the add request is larger than %d bytes", MaxAddRequestBody)
	}
	if _, err := os.Lstat(filepath.Join(d.CheckDir(), AddRequestFile)); err == nil {
		return ErrAddWaiting
	}
	b, err := json.Marshal(AddRequest{Approver: approver, Request: body})
	if err != nil {
		return err
	}
	_, err = writeIn(d.CheckDir(), append(b, '\n'), 0o600, -1, AddRequestFile)
	return err
}

// Drop removes, without reading them, every decision and every request
// that waits (root): the files of a channel whose plugin was refused. It
// returns how many of each it removed.
func (d Dirs) Drop() (inbox, checks int, err error) {
	inbox, ierr := dropFiles(d.Inbox())
	checks, cerr := dropFiles(d.CheckDir())
	return inbox, checks, errors.Join(ierr, cerr, d.PauseDone())
}

// Dropped is what DropOutbox shows of a message that it removed: never its
// code or its signing link.
type Dropped struct{ Kind, Text string }

// DropOutbox removes the files of the outbox (root) that a channel would read:
// of an instance that no channel serves. So a name that starts with "." stays,
// as no channel reads it. It gives back the messages that root (uid) wrote, in
// name order. The listener user can write in this folder too: other files are
// removed unread, and bad counts them.
// Nothing is removed when another user can write a folder above the outbox, or
// when the outbox is not a real folder in the folder of the instance.
func (d Dirs) DropOutbox(uid uint32) (msgs []Dropped, bad int, err error) {
	root, err := d.openOutbox(uid)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, 0, nil
		}
		return nil, 0, fmt.Errorf("open %s: %w", d.Outbox(), err)
	}
	defer func() { _ = root.Close() }()
	return d.emptyOutbox(root, int(uid))
}

// openOutbox opens the outbox through the folder of the instance, which only
// root can write, so nobody can put a link in its place after the look.
func (d Dirs) openOutbox(uid uint32) (*os.Root, error) {
	if err := checkParents(d.inst(), uid); err != nil {
		return nil, err
	}
	inst, err := openSpoolRoot(d.inst())
	if err != nil {
		return nil, err
	}
	defer func() { _ = inst.Close() }()
	if fi, err := inst.Lstat("outbox"); err != nil {
		return nil, err
	} else if !fi.IsDir() {
		return nil, errors.New("it is not a folder, but a link or a file. Fix: look at it, then remove it as root")
	}
	return inst.OpenRoot("outbox")
}

func (d Dirs) emptyOutbox(root *os.Root, uid int) (msgs []Dropped, bad int, err error) {
	names, err := list(root)
	if err != nil {
		return nil, 0, fmt.Errorf("read %s: %w", d.Outbox(), err)
	}
	var errs []error
	for _, name := range names {
		var m Message
		b, rerr := readOne(root, name, MaxMessage, uid)
		if rerr == nil {
			dec := json.NewDecoder(bytes.NewReader(b))
			dec.DisallowUnknownFields()
			rerr = dec.Decode(&m)
		}
		if err := root.RemoveAll(name); err != nil {
			errs = append(errs, fmt.Errorf("remove %s/%s: %w. Fix: remove it as root", d.Outbox(), name, err))
			continue
		}
		if rerr != nil {
			bad++
			continue
		}
		msgs = append(msgs, Dropped{m.Kind, m.Text})
	}
	return msgs, bad, errors.Join(errs...)
}

func dropFiles(dir string) (int, error) {
	root, err := openSpoolRoot(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("open %s: %w", dir, err)
	}
	defer func() { _ = root.Close() }()
	names, err := list(root)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", dir, err)
	}
	var errs []error
	n := 0
	for _, name := range names {
		if err := root.RemoveAll(name); err != nil {
			errs = append(errs, fmt.Errorf("remove %s/%s: %w. Fix: remove it as root", dir, name, err))
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
}

// RemoveAddRequest removes the request of /add with fields without
// reading it (root, when its opt-in is off). It reports whether one was
// there.
func (d Dirs) RemoveAddRequest() (bool, error) {
	if d.Name != AddName {
		return false, nil
	}
	root, err := openSpoolRoot(d.CheckDir())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("open the check directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	if _, err := root.Lstat(AddRequestFile); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	// A folder by that name goes too, so it never starts the unit again.
	if err := root.RemoveAll(AddRequestFile); err != nil {
		return true, fmt.Errorf("remove %s/%s: %w. Fix: remove it as root", d.CheckDir(), AddRequestFile, err)
	}
	return true, nil
}

// TakeAddRequest reads and removes the request of /add with fields
// (root): a regular file of the listener user, at most MaxCheck bytes,
// one strict AddRequest with a valid approver and at most
// MaxAddRequestBody bytes of fields. No file is (nil, nil). A bad file is
// removed and is an error.
func (d Dirs) TakeAddRequest(listenerUID int) (*AddRequest, error) {
	if d.Name != AddName {
		return nil, nil
	}
	root, err := openSpoolRoot(d.CheckDir())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open the check directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	if _, err := root.Lstat(AddRequestFile); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err := root.RemoveAll(takenName); err != nil {
		return nil, fmt.Errorf("remove %s/%s: %w. Fix: remove it as root", d.CheckDir(), takenName, err)
	}
	if err := root.Rename(AddRequestFile, takenName); err != nil {
		return nil, fmt.Errorf("the add request: cannot take it: %w. Fix: remove %s/%s as root", err, d.CheckDir(), AddRequestFile)
	}
	b, err := readOne(root, takenName, MaxCheck, listenerUID)
	if rerr := root.RemoveAll(takenName); rerr != nil && err == nil {
		err = fmt.Errorf("cannot remove it after the take: %w. Fix: remove %s/%s as root", rerr, d.CheckDir(), takenName)
	}
	if err != nil {
		return nil, fmt.Errorf("the add request: %w", err)
	}
	var r AddRequest
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return nil, errors.New("the add request: not one JSON object with the keys approver and request")
	}
	if rest := b[dec.InputOffset():]; len(rest) > 0 && string(rest) != "\n" {
		return nil, errors.New("the add request: data after the object")
	}
	if !validApprover(r.Approver) {
		return nil, errors.New("the add request: a bad approver ID")
	}
	if len(r.Request) > MaxAddRequestBody {
		return nil, fmt.Errorf("the add request: its fields are larger than %d bytes", MaxAddRequestBody)
	}
	return &r, nil
}

// ParseCommand parses the content of a request file strictly: one JSON
// object with the two fields, in the exact form that the listener writes,
// and a known command, then at most a newline.
func ParseCommand(b []byte) (Command, error) {
	var c Command
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		// A fixed text: the error of the decoder can quote the file.
		return Command{}, errors.New("not the content of a request: not one JSON object with the keys command and approvers")
	}
	if rest := b[dec.InputOffset():]; len(rest) > 0 && string(rest) != "\n" {
		return Command{}, errors.New("not the content of a request: data after the object")
	}
	known := c.Command == CommandUpdate || c.Command == CommandReboot || c.Command == CommandAdd || c.Command == CommandHost
	for _, v := range commandOf {
		known = known || c.Command == v
	}
	if !known {
		return Command{}, errors.New("not the content of a request: not a command of the fixed list")
	}
	if len(c.Approvers) == 0 || len(c.Approvers) > MaxCommandApprovers {
		return Command{}, fmt.Errorf("not the content of a request: 1 to %d approvers", MaxCommandApprovers)
	}
	for i, a := range c.Approvers {
		if !validApprover(a) || slices.Contains(c.Approvers[:i], a) {
			return Command{}, errors.New("not the content of a request: a bad approver, or one twice")
		}
	}
	// Only the form that WriteCheck and WriteRequest write: no other
	// case of a key, no key twice, no other spacing.
	if want, err := json.Marshal(c); err != nil || string(bytes.TrimSuffix(b, []byte("\n"))) != string(want) {
		return Command{}, errors.New("not the content of a request: not the exact form {\"command\":…,\"approvers\":[…]}")
	}
	return c, nil
}

func validApprover(s string) bool {
	return s != "" && len(s) <= MaxApproverID && printableASCII(s)
}

// list returns the names in dir, sorted, without names that start with ".".
// It removes temporary files older than a minute.
func list(root *os.Root) ([]string, error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range names {
		if strings.HasPrefix(n, ".tmp-") {
			if fi, err := root.Lstat(n); err == nil && time.Since(fi.ModTime()) > 10*time.Second {
				_ = root.Remove(n)
			}
			continue
		}
		if strings.HasPrefix(n, ".") {
			continue
		}
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

// readOne reads a regular file of at most max bytes through root, with
// O_NOFOLLOW. With uid >= 0 the file must be owned by uid.
func readOne(root *os.Root, name string, max int64, uid int) ([]byte, error) {
	b, _, err := readOneAt(root, name, max, uid)
	return b, err
}

// readRequestFile reads a request file; a test can make it fail.
var readRequestFile = readOneAt

// readOneAt is readOne, with the time of the file.
func readOneAt(root *os.Root, name string, max int64, uid int) ([]byte, time.Time, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|safeReadFlags, 0)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, time.Time{}, err
	}
	if !fi.Mode().IsRegular() {
		return nil, time.Time{}, errors.New("not a regular file")
	}
	if err := checkReadFile(f, fi, uid); err != nil {
		return nil, time.Time{}, err
	}
	if fi.Size() > max {
		return nil, time.Time{}, fmt.Errorf("larger than %d bytes", max)
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	return b, fi.ModTime(), err
}

// Entry is one approval read from the inbox, or the error of a bad file.
type Entry struct {
	Name     string
	Approval Approval
	Err      error
}

// TakeApprovals reads the approvals in the inbox in name order, at most max
// of them (0: all). Each file is removed before it is returned, so it is
// used once. A bad file is removed and comes back with Err set.
func (d Dirs) TakeApprovals(listenerUID int, max int) ([]Entry, error) {
	root, err := openSpoolRoot(d.Inbox())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open the inbox: %w", err)
	}
	defer func() { _ = root.Close() }()
	names, err := list(root)
	if err != nil {
		return nil, fmt.Errorf("read the inbox: %w", err)
	}
	var out []Entry
	for _, n := range names {
		if max > 0 && len(out) >= max {
			break
		}
		e := Entry{Name: n}
		b, err := readOne(root, n, MaxApproval, listenerUID)
		if rerr := root.RemoveAll(n); rerr != nil {
			// It cannot be used, and it stays: stop, so nobody loops on it.
			return out, fmt.Errorf("remove %s/%s: %w. Fix: remove it as root", d.Inbox(), n, rerr)
		}
		if err == nil {
			e.Approval, err = ParseApproval(b)
		}
		e.Err = err
		out = append(out, e)
	}
	return out, nil
}

// ParseApproval parses an approval strictly.
func ParseApproval(b []byte) (Approval, error) {
	var a Approval
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return Approval{}, fmt.Errorf("bad approval: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Approval{}, errors.New("bad approval: data after the object")
	}
	if a.Action != "apply" && a.Action != "skip" {
		return Approval{}, errors.New("bad approval: unknown action")
	}
	if len(a.QuestionID) != 22 {
		return Approval{}, errors.New("bad approval: bad question_id")
	}
	if !validApprover(a.Approver) {
		return Approval{}, errors.New("bad approval: bad approver")
	}
	return a, nil
}

// printableASCII is true when s has only the printable ASCII characters.
func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// OutboxFile is one message read by the listener.
type OutboxFile struct {
	Name    string
	Message Message
	Err     error
	Age     time.Duration
}

// ReadOutbox reads the outbox in name order (the listener). It does not
// remove the files; call Done when a message is handled.
func (d Dirs) ReadOutbox() ([]OutboxFile, error) {
	root, err := openSpoolRoot(d.Outbox())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = root.Close() }()
	names, err := list(root)
	if err != nil {
		return nil, err
	}
	var out []OutboxFile
	for _, n := range names {
		of := OutboxFile{Name: n}
		if ts, _, ok := strings.Cut(n, "-"); ok {
			if ns, err := strconv.ParseInt(ts, 10, 64); err == nil {
				of.Age = time.Since(time.Unix(0, ns))
			}
		}
		b, err := readOne(root, n, MaxMessage, -1)
		if err == nil {
			dec := json.NewDecoder(bytes.NewReader(b))
			dec.DisallowUnknownFields()
			err = dec.Decode(&of.Message)
		}
		of.Err = err
		out = append(out, of)
	}
	return out, nil
}

// Done removes a handled outbox file.
func (d Dirs) Done(name string) error {
	root, err := openSpoolRoot(d.Outbox())
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.Remove(name)
}
