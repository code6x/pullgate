// Package listener is "pullgate listen" (rule 4, DESIGN.md section 9). It
// is the only process with the bot token. It sends what root puts in the
// outboxes, and turns a valid tap of the owner into an approval file. It
// opens no port.
package listener

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/telegram"
)

// Closed is the answer to a tap that does not count.
const Closed = "This question is closed."

// Question is a question that the listener knows.
type Question struct {
	Instance string    `json:"instance"`
	ID       int64     `json:"id"`
	Code     string    `json:"code,omitempty"` // "" once tapped or closed
	MsgID    int64     `json:"msg_id"`
	Text     string    `json:"text"`      // the HTML that was sent
	TextHash string    `json:"text_hash"` // SHA-256 of the text Telegram gave back
	Expires  time.Time `json:"expires"`
	// Approvers are the IDs that root accepts for this question; none
	// in a question of an older pullgate.
	Approvers []string `json:"approvers,omitempty"`
	// Signed: the question needs a passkey signature; a tap of Apply or
	// Skip never counts for it.
	Signed bool `json:"signed,omitempty"`
	// SignedTexts counts the signed texts passed on for the question.
	SignedTexts int `json:"signed_texts,omitempty"`
	// Copies are the copies of the question, one in the private chat of
	// each approver, with private_chats = true; none for one chat (then
	// MsgID and TextHash are the message). MsgID and TextHash are those
	// of the first copy.
	Copies []Copy `json:"copies,omitempty"`
}

// DriftNotice is a notice with one button that the listener sent: a drift
// notice with the re-apply button (DESIGN.md section 25), or, by its
// Instance, "A reboot is needed" (spool.RebootName) or the notice of a new
// release (spool.SelfName). It holds no code: a tap only writes a fixed
// request file.
type DriftNotice struct {
	Instance string    `json:"instance"`
	MsgID    int64     `json:"msg_id"`
	Text     string    `json:"text"`
	TextHash string    `json:"text_hash"` // SHA-256 of the text Telegram gave back
	Expires  time.Time `json:"expires"`
	// Approvers are the IDs whose tap root takes (DESIGN.md section 30).
	// A tap of another approver of the channel leaves the button.
	Approvers []string `json:"approvers,omitempty"`
	// Copies: as for a Question.
	Copies []Copy `json:"copies,omitempty"`
}

// ReapplyData is the callback data of the re-apply button.
const ReapplyData = "reapply"

// State is the listener's state file.
type State struct {
	Offset    int64      `json:"offset"`
	Seen      []int64    `json:"seen,omitempty"` // the last update IDs handled, at most MaxSeen
	Questions []Question `json:"questions"`
	// Drift holds at most one notice with a button per instance (and per
	// spool folder of pullgate): a newer one replaces it.
	Drift []DriftNotice `json:"drift,omitempty"`
}

// MaxSeen is how many handled update IDs the listener keeps, so that a
// replayed update is ignored.
const MaxSeen = 200

// CheckGap is the least time between two check requests that the listener
// writes for one instance. Root keeps its own limit (DESIGN.md section 8);
// this one keeps a burst of /check from hitting the start limit of the
// run unit.
const CheckGap = 10 * time.Second

// Listener holds the parts.
type Listener struct {
	Cfg      *config.Listener
	TG       *telegram.Client
	Log      *slog.Logger
	Now      func() time.Time
	Poll     time.Duration // how often the outboxes are read
	LongPoll int           // getUpdates timeout in seconds
	NoUpdate bool          // this host updates pullgate outside the listener: no /update, no /reboot and no /add
	Windows  bool          // the Windows agent: /update works, /reboot and /add do not
	MacOS    bool          // the macOS agent: as Windows

	mu        sync.Mutex
	st        State
	lastCheck map[string]time.Time   // in memory: the last check request per instance
	wakes     map[string][]time.Time // in memory: the request writes of the last minute, per instance and per instance and sender
	lastHint  map[int64]time.Time    // in memory: the last "Not a command" reply, per chat
	lastHelp  map[int64]time.Time    // in memory: the last /help reply, per chat
	aliveAt   time.Time              // in memory: the last write of the alive file
	botName   string                 // in memory: the bot's own username from getMe, "" while it is not known
	nameAt    time.Time              // in memory: the last getMe
	// decidedBy: in memory, the name of the approver whose tap the
	// listener took, by message ID; a later tap on the message is told
	// it. Not in the state file: an older pullgate refuses unknown
	// fields there, so a downgrade still reads it.
	decidedBy map[string]string
	// delivered: in memory, the copies that were sent (or edited) of an
	// outbox file that is still there, by fileKey. A new try skips these
	// chats, so a chat that failed, a state that cannot be saved or a
	// file that cannot be removed never sends a message twice (until a
	// restart, DESIGN.md section 30).
	delivered map[string][]Copy
}

// fileKey is the key of an outbox file in delivered.
func fileKey(inst, file string) string { return inst + "/" + file }

// qkey is the key of a question in decidedBy.
func qkey(q *Question) string { return q.Instance + "/" + strconv.FormatInt(q.ID, 10) }

func hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func (l *Listener) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// Load reads the state file. A missing file is an empty state.
func (l *Listener) Load() error {
	b, err := os.ReadFile(l.Cfg.StateFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the listener state: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l.st); err != nil {
		return fmt.Errorf("the listener state %s is broken: %w. Fix: remove it; open questions then stop working, and the next run asks again", l.Cfg.StateFile, err)
	}
	return nil
}

func (l *Listener) save() error {
	// Drop questions a day after they expire. The memory changes only
	// after a good write: while no save works, Outbox must still know
	// that a question was sent.
	st := l.st
	var keep []Question
	for _, q := range l.st.Questions {
		if l.now().Before(q.Expires.Add(24 * time.Hour)) {
			keep = append(keep, q)
		}
	}
	st.Questions = keep
	var drift []DriftNotice
	for _, d := range l.st.Drift {
		if l.now().Before(d.Expires.Add(24 * time.Hour)) {
			drift = append(drift, d)
		}
	}
	st.Drift = drift
	b, err := json.Marshal(&st)
	if err != nil {
		return err
	}
	if err := state.WriteFileAtomic(l.Cfg.StateFile, b, 0o600); err != nil {
		return err
	}
	l.st = st
	return nil
}

func (l *Listener) find(inst string, id int64) *Question {
	for i := range l.st.Questions {
		if l.st.Questions[i].Instance == inst && l.st.Questions[i].ID == id {
			return &l.st.Questions[i]
		}
	}
	return nil
}

func (l *Listener) dirs(inst string) spool.Dirs {
	return spool.Dirs{Base: l.Cfg.SpoolDir, Name: inst}
}

// Run sends the outboxes and takes taps until ctx ends.
func (l *Listener) Run(ctx context.Context) error {
	for {
		err := l.TG.DeleteWebhook(ctx)
		if err == nil {
			break
		}
		err = fmt.Errorf("%w. Fix: check the bot token and the network", err)
		var refused *telegram.APIError
		if (!l.Windows && !l.MacOS) || ctx.Err() != nil || (errors.As(err, &refused) && (refused.Code == 401 || refused.Code == 404)) {
			// Linux: systemd starts the listener again. 401 and 404: the
			// bot token is wrong, and waiting does not help.
			return err
		}
		if l.MacOS && errors.Is(err, telegram.ErrCertificate) {
			// A new version that cannot check a certificate on this macOS is
			// a bad one: install-macos.sh must bring the old one back.
			return err
		}
		// The Windows agent also runs the instances, and starts at boot,
		// maybe before the network: it must not stop for this. On macOS,
		// install-macos.sh takes a listener that ends as a bad version.
		l.Log.Warn("Telegram does not answer; trying again", "err", err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(5 * time.Second):
		}
	}
	l.setMenu(ctx)
	poll := l.Poll
	if poll == 0 {
		poll = 2 * time.Second
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(poll)
		defer t.Stop()
		for {
			l.Outbox(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	long := l.LongPoll
	if long == 0 {
		long = 50
	}
	for ctx.Err() == nil {
		l.askName(ctx)
		l.mu.Lock()
		off := l.st.Offset
		l.mu.Unlock()
		ups, err := l.TG.GetUpdates(ctx, off, long)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			l.Log.Warn("getUpdates failed", "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
			continue
		}
		l.alive()
		for _, u := range ups {
			l.Update(ctx, u)
		}
	}
	return nil
}

// AliveFile is the file whose time says when the listener last polled
// Telegram with success: AliveName next to its state file. Root reads
// only its time, for the heartbeat of the host check (DESIGN.md section
// 32). When the state file is itself named AliveName, the alive file is
// the state file's path with ".alive" added, so it never overwrites the
// state.
func AliveFile(stateFile string) string {
	p := filepath.Join(filepath.Dir(stateFile), AliveName)
	if p == filepath.Clean(stateFile) {
		return p + "." + AliveName
	}
	return p
}

// AliveName is the name of the alive file.
const AliveName = "alive"

// AliveEvery is how often the alive file is written at most.
const AliveEvery = time.Minute

// alive writes the alive file after a good poll, at most once per
// AliveEvery. A failure is only logged: it never stops the listener.
func (l *Listener) alive() {
	now := l.now()
	if d := now.Sub(l.aliveAt); !l.aliveAt.IsZero() && d < AliveEvery && d > -AliveEvery {
		return
	}
	if err := state.WriteFileAtomic(AliveFile(l.Cfg.StateFile), []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		l.Log.Warn("write the alive file; the heartbeat of the host check stops while it fails. Fix: check the listener state folder", "err", err)
		return
	}
	l.aliveAt = now
}

// Outbox sends every message in the outboxes, in order.
func (l *Listener) Outbox(ctx context.Context) {
	l.mu.Lock()
	defer l.mu.Unlock()
	names := append(slices.Clone(l.Cfg.Instances), spool.SelfName)
	if !l.lacks(doReboot) {
		names = append(names, spool.RebootName, spool.AddName)
	}
	if l.Cfg.HostCheck != nil {
		names = append(names, spool.HostName)
	}
instances:
	for _, inst := range names {
		d := l.dirs(inst)
		files, err := d.ReadOutbox()
		if err != nil {
			l.Log.Warn("read the outbox", "instance", inst, "err", err)
			continue
		}
		told := false
		for _, f := range files {
			if ctx.Err() != nil {
				return // the files stay, and the next start sends them
			}
			if f.Err != nil {
				if err := d.Done(f.Name); err != nil {
					// Not removed: say nothing to the owner, or every
					// round would send the same notice.
					l.Log.Warn("bad outbox file, could not remove it", "instance", inst, "file", f.Name, "err", f.Err, "remove_err", err)
					continue
				}
				l.Log.Warn("bad outbox file, removed", "instance", inst, "file", f.Name, "err", f.Err)
				l.receipt(d, inst, f.Name, false)
				if !told {
					// The text cannot be read, but the owner must know that
					// a message (maybe a question) is lost. One notice per
					// pass is enough, also for many bad files.
					told = true
					l.badOutboxNotice(ctx, inst)
				}
				continue
			}
			err := l.send(ctx, inst, f.Name, f.Message)
			var ae *telegram.APIError
			sent := err == nil
			switch {
			case err == nil:
			case errors.Is(err, errDropped):
			case errors.As(err, &ae) && ae.Permanent():
				l.Log.Warn("telegram refused a message, dropped", "instance", inst, "kind", f.Message.Kind, "err", err)
			case ctx.Err() != nil:
				l.Log.Info("pullgate stops, so a message was not sent; the next start sends it", "instance", inst, "kind", f.Message.Kind)
				return
			case f.Age > 24*time.Hour:
				// "failed" is for a message that no chat got. For a
				// question, delivered holds only its "expired" notice.
				sent = len(l.delivered[fileKey(inst, f.Name)]) > 0
				if f.Message.Kind == spool.KindAsk {
					sent = l.find(inst, f.Message.Question) != nil
				}
				l.Log.Warn("a message could not be sent for a day, dropped", "instance", inst, "kind", f.Message.Kind, "sent_to_some", sent, "err", err)
			default:
				l.Log.Warn("send failed, will try again", "instance", inst, "kind", f.Message.Kind, "err", err)
				continue instances // keep the order of this instance: try this one again first
			}
			// Save first: a question whose code is not saved could never
			// be answered. A repeated try is safe (find and delivered skip
			// what was sent). A message that changes no state does not
			// wait for the save.
			if err := l.save(); err != nil {
				l.Log.Error("save the listener state. Fix: check the free disk space and the folder of state_file", "err", err)
				if l.changesState(inst, f.Message) {
					continue instances // the file stays, and the order of this instance
				}
			}
			// The receipt before the removal: root logs "asked" only after
			// it. A receipt for a file that stays is written again, the
			// same, next round.
			l.receipt(d, inst, f.Name, sent)
			if err := d.Done(f.Name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				l.Log.Warn("remove an outbox file", "instance", inst, "err", err)
				continue
			}
			delete(l.delivered, fileKey(inst, f.Name))
		}
	}
}

// changesState reports whether the message m of the spool folder inst
// changes the listener's state, so that its outbox file must stay until
// the state is saved: a question, an edit (it closes a question) and a
// notice with a button. A notice that goes out as text (too old for its
// button, or no /update here) changes nothing: it must not hold back the
// messages after it.
func (l *Listener) changesState(inst string, m spool.Message) bool {
	switch m.Kind {
	case spool.KindReply:
		return false
	case spool.KindNotice, spool.KindDrift:
		_, button := l.noticeButton(inst, m)
		return button
	}
	return true
}

// receipt tells root that the outbox file name of inst was sent, or was
// removed without a send (DESIGN.md section 8). The updates of pullgate
// itself have no receipts.
func (l *Listener) receipt(d spool.Dirs, inst, name string, sent bool) {
	if inst == spool.SelfName || inst == spool.HostName || inst == spool.RebootName || inst == spool.AddName {
		return
	}
	if err := d.WriteReceipt(name, sent); err != nil {
		l.Log.Warn("write the receipt of an outbox file; root will log the question as not delivered. Fix: run \"pullgate doctor\" as root",
			"instance", inst, "file", name, "err", err)
	}
}

// badOutboxNotice tells the owner that an outbox file of inst could not be
// read and was removed. It shows no part of the file. A failed send is
// only logged: the file is gone either way.
func (l *Listener) badOutboxNotice(ctx context.Context, inst string) {
	name := html.EscapeString(inst)
	if inst == spool.HostName {
		text := "pullgate: a notice of the host check could not be read and was removed. To see the last result, run as root: <code>pullgate status --host</code>"
		if _, err := l.sendAll(ctx, l.recipients(inst, nil), text, nil, nil); err != nil {
			l.Log.Warn("send the notice about a bad outbox file", "instance", inst, "err", err)
		}
		return
	}
	if inst == spool.RebootName {
		text := "pullgate: a message about a reboot of the host could not be read and was removed. It may have been a question. To ask again, send <code>/reboot</code>."
		if _, err := l.sendAll(ctx, l.recipients(inst, nil), text, nil, nil); err != nil {
			l.Log.Warn("send the notice about a bad outbox file", "instance", inst, "err", err)
		}
		return
	}
	if inst == spool.AddName {
		text := "pullgate: a message about an add of an instance could not be read and was removed. It may have been a question or a result. To see what happened, run as root: <code>pullgate status --add</code>. To ask again, send <code>/add</code>."
		if _, err := l.sendAll(ctx, l.recipients(inst, nil), text, nil, nil); err != nil {
			l.Log.Warn("send the notice about a bad outbox file", "instance", inst, "err", err)
		}
		return
	}
	if inst == spool.SelfName {
		text := "pullgate: a message about an update of pullgate could not be read and was removed. It may have been a question. To ask again, send <code>/update</code>."
		if _, err := l.sendAll(ctx, l.recipients(inst, nil), text, nil, nil); err != nil {
			l.Log.Warn("send the notice about a bad outbox file", "instance", inst, "err", err)
		}
		return
	}
	text := "pullgate: an outbox message of instance <b>" + name + "</b> could not be read and was removed. It may have been a question. To ask again, run as root: <code>pullgate status " + name + " --ask-again</code>"
	if _, err := l.sendAll(ctx, l.recipients(inst, nil), text, nil, nil); err != nil {
		l.Log.Warn("send the notice about a bad outbox file", "instance", inst, "err", err)
	}
}

// errDropped is the result of send for a question that was not sent with
// its buttons: its receipt says failed.
var errDropped = errors.New("the question was dropped")

// send sends the message m of the outbox file of inst. An error that is
// worth another try keeps the file; the next try goes only to the chats
// that did not get the message (delivered).
func (l *Listener) send(ctx context.Context, inst, file string, m spool.Message) error {
	chats := l.recipients(inst, m.Approvers)
	key := fileKey(inst, file)
	// deliver sends a text without buttons to the chats that did not get
	// it yet. It counts as sent when one chat got it and no other chat is
	// worth another try (a chat that refused for good is logged).
	deliver := func(text string, replyTo func(chat int64) int64) error {
		missing := without(chats, l.delivered[key])
		if len(missing) == 0 && len(l.delivered[key]) > 0 {
			return nil
		}
		cs, err := l.sendAll(ctx, missing, text, nil, replyTo)
		l.got(key, cs...)
		if l.retryable(err) == nil && len(l.delivered[key]) > 0 {
			return nil
		}
		return err
	}
	note := func(text string) error { return deliver(text, nil) }
	switch m.Kind {
	case spool.KindAsk:
		if q := l.find(inst, m.Question); q != nil && (!l.Cfg.PrivateChats || len(q.Copies) > 0) && !l.now().Before(m.Expires) {
			// It was sent, and its file stayed: the state could not be
			// saved, or with private_chats a missing copy never could be
			// sent. No "expired" notice: it would not be true.
			return nil
		}
		if len(m.Code) != 22 || !l.now().Before(m.Expires) {
			// Expired or broken: never show buttons for it.
			l.Log.Warn("a question expired before it could be sent, dropped", "instance", inst, "question", m.Question)
			if inst == spool.SelfName {
				return note("pullgate: a question about an update of pullgate expired before it could be sent. Send <code>/update</code> to ask again.")
			}
			if inst == spool.AddName {
				return note("pullgate: a question about an add of an instance expired before it could be sent. Nothing was added. Send <code>/add</code> to ask again.")
			}
			if inst == spool.RebootName {
				return note("pullgate: a question about a reboot of the host expired before it could be sent. Nothing was rebooted. Send <code>/reboot</code> to ask again.")
			}
			err := note("pullgate: a question of instance <b>" + html.EscapeString(inst) + "</b> expired before it could be sent. The next commit, or <code>pullgate status " + html.EscapeString(inst) + " --ask-again</code>, asks again.")
			if err == nil {
				err = errDropped // the owner got a notice, not the question
			}
			return err
		}
		if m.Sign != "" && !strings.HasPrefix(m.Sign, "https://") {
			return &telegram.APIError{Method: "outbox", Code: 400, Desc: "the signing link is not https"}
		}
		if q := l.find(inst, m.Question); q != nil {
			if !l.Cfg.PrivateChats || q.Code == "" || subtle.ConstantTimeCompare([]byte(q.Code), []byte(m.Code)) != 1 {
				return nil // sent already (or another question with this ID: never a copy of it)
			}
			// private_chats: a chat that failed for a while gets its copy
			// now; the others keep theirs.
			var missing []int64
			for _, c := range chats {
				if l.chatCopy(q, c) == nil {
					missing = append(missing, c)
				}
			}
			if len(missing) == 0 {
				return nil
			}
			buttons := questionButtons(inst, m)
			cs, err := l.sendAll(ctx, missing, m.Text, buttons, nil)
			q.Copies = append(q.Copies, cs...)
			if err := l.retryable(err); err != nil {
				if serr := l.save(); serr != nil {
					l.Log.Error("save the listener state", "err", serr)
				}
				return err
			}
			return nil
		}
		buttons := questionButtons(inst, m)
		cs, err := l.sendAll(ctx, chats, m.Text, buttons, nil)
		if len(cs) == 0 {
			return err
		}
		q := Question{
			Instance: inst, ID: m.Question, Code: m.Code, MsgID: cs[0].MsgID,
			Text: m.Text, TextHash: cs[0].TextHash, Expires: m.Expires,
			Approvers: m.Approvers, Signed: m.Sign != "",
		}
		if l.Cfg.PrivateChats {
			q.Copies = cs
		}
		l.st.Questions = append(l.st.Questions, q)
		l.Log.Info("question sent", "instance", inst, "question", m.Question, "copies", len(cs))
		// A chat that failed for a while: the outbox file stays, and the
		// next round sends only the missing copies. The copies that were
		// sent are saved now, so a restart does not lose their codes.
		if err := l.retryable(err); err != nil {
			if serr := l.save(); serr != nil {
				l.Log.Error("save the listener state", "err", serr)
			}
			return err
		}
		return nil
	case spool.KindEdit:
		q := l.find(inst, m.Question)
		if q == nil {
			l.Log.Info("edit of a question that was never sent, dropped", "instance", inst, "question", m.Question)
			return nil
		}
		q.Code = "" // closed: a tap after this never counts
		// Root decided, or closed it: the name of a tap here may not be
		// the decision that counted.
		delete(l.decidedBy, qkey(q))
		q.Text = m.Text
		return l.editAll(ctx, l.copies(q.MsgID, q.TextHash, q.Copies), m.Text, key)
	case spool.KindReply:
		var cs []Copy
		if q := l.find(inst, m.Question); q != nil {
			cs = l.copies(q.MsgID, q.TextHash, q.Copies)
		}
		byFlag := inst == spool.AddName || inst == spool.SelfName || inst == spool.RebootName
		if len(cs) > 0 && !byFlag {
			// The reply goes where the question went. A result of an add,
			// an update or a reboot goes to the approvers who have the
			// flag now: one who lost it, or was removed, after the
			// question gets no result.
			chats = nil
			for _, c := range cs {
				chats = append(chats, c.Chat)
			}
		}
		return deliver(m.Text, func(chat int64) int64 {
			for _, c := range cs {
				if c.Chat == chat {
					return c.MsgID
				}
			}
			return 0
		})
	case spool.KindNotice, spool.KindDrift:
		button, ok := l.noticeButton(inst, m)
		if !ok {
			return note(m.Text)
		}
		had := l.delivered[key]
		missing := without(chats, had)
		if len(had) > 0 && (len(missing) == 0 || !l.hasDrift(inst, had[0].MsgID)) {
			// Every chat has it, or its button was tapped already on a
			// copy: one tap per notice, so no new button.
			return nil
		}
		cs, err := l.sendAll(ctx, missing, m.Text, []telegram.Button{button}, nil)
		if len(cs) == 0 {
			if len(had) > 0 && l.retryable(err) == nil {
				return nil
			}
			return err
		}
		l.got(key, cs...)
		cs = slices.Clone(l.delivered[key])
		d := DriftNotice{Instance: inst, MsgID: cs[0].MsgID, Text: m.Text, TextHash: cs[0].TextHash, Expires: m.Expires, Approvers: m.Approvers}
		if l.Cfg.PrivateChats {
			d.Copies = cs
		}
		keep := l.st.Drift[:0]
		for _, d := range l.st.Drift {
			if d.Instance != inst {
				keep = append(keep, d)
			}
		}
		l.st.Drift = append(keep, d)
		l.Log.Info("notice with a button sent", "instance", inst, "button", button.CallbackData, "copies", len(cs))
		// As for a question: the copies that were sent count now, and the
		// next round sends the missing ones.
		if err := l.retryable(err); err != nil {
			if serr := l.save(); serr != nil {
				l.Log.Error("save the listener state", "err", serr)
			}
			return err
		}
		return nil
	default:
		return &telegram.APIError{Method: "outbox", Code: 400, Desc: "unknown kind"}
	}
}

// stopGrace is how long the update in work may go on after a stop signal:
// less than the 10 seconds that the agent of macOS waits.
const stopGrace = 5 * time.Second

var errStopped = errors.New("pullgate stopped, and Telegram did not answer in " + stopGrace.String())

// outlive returns a context that ends d after parent ends, not at once.
func outlive(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(parent))
	stop := context.AfterFunc(parent, func() {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
			cancel(errStopped)
		case <-ctx.Done():
		}
	})
	return ctx, func() { stop(); cancel(nil) }
}

// cut reports whether a call failed only because pullgate stops, so that it
// is no problem to log. The end of stopGrace is one, and so is an answer of
// Telegram that refuses the call.
func cut(ctx context.Context, err error) bool {
	var ae *telegram.APIError
	return ctx.Err() != nil && !errors.Is(context.Cause(ctx), errStopped) && !errors.As(err, &ae)
}

// Update handles one update: only a valid tap or /check of the owner
// counts. An update with an ID below the offset was handled before and is
// ignored. A stop (a restart) in this moment does not cut it: the decision
// is written and counts, so the approver must see that it was taken. After
// a stop no update begins.
func (l *Listener) Update(ctx context.Context, u telegram.Update) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if ctx.Err() != nil {
		return // not handled: Telegram gives it again after the start
	}
	ctx, cancel := outlive(ctx, stopGrace)
	defer cancel()
	if slices.Contains(l.st.Seen, u.UpdateID) {
		l.Log.Info("update ignored", "reason", "an update that was handled before", "update", u.UpdateID)
		return
	}
	// Telegram may start the IDs again at a random number after a quiet
	// week, so a lower ID is not dropped; only an ID that was handled.
	l.st.Seen = append(l.st.Seen, u.UpdateID)
	if len(l.st.Seen) > MaxSeen {
		l.st.Seen = l.st.Seen[len(l.st.Seen)-MaxSeen:]
	}
	l.st.Offset = u.UpdateID + 1
	defer func() {
		if err := l.save(); err != nil {
			l.Log.Error("save the listener state", "err", err)
		}
	}()
	switch {
	case u.CallbackQuery != nil:
		l.tap(ctx, u.CallbackQuery)
	case u.Message != nil:
		l.command(ctx, u.Message)
	case u.EditedMessage != nil:
		l.Log.Info("message ignored", "reason", "an edited message")
	}
}

// tap handles a button tap.
func (l *Listener) tap(ctx context.Context, cq *telegram.CallbackQuery) {
	answer := Closed
	defer func() {
		if err := l.TG.AnswerCallbackQuery(ctx, cq.ID, answer); err != nil {
			l.Log.Warn("answer a tap", "err", err)
		}
	}()
	if cq.Data == ReapplyData {
		answer = l.reapplyTap(ctx, cq)
		return
	}
	if cq.Data == RebootData {
		answer = l.rebootTap(ctx, cq)
		return
	}
	if cq.Data == UpdateData {
		answer = l.updateTap(ctx, cq)
		return
	}
	q, action, why := l.check(cq)
	if q == nil {
		l.Log.Info("tap ignored", "reason", why, "from", cq.From.ID)
		if d := l.decided(cq); d != "" {
			answer = "Already decided by " + d + "."
		}
		return
	}
	who, _ := l.Cfg.ApproverFor(l.channel(), strconv.FormatInt(cq.From.ID, 10))
	if err := l.dirs(q.Instance).WriteApproval(spool.Approval{QuestionID: q.Code, Action: action, Approver: strconv.FormatInt(cq.From.ID, 10)}); err != nil {
		l.Log.Error("write the approval", "instance", q.Instance, "err", err)
		answer = "Error: the approval was not saved. Tap again."
		return
	}
	q.Code = "" // a second tap does nothing
	// Save now: after a kill during the calls below, the same tap must not
	// write a second decision (root would ignore it).
	if err := l.save(); err != nil {
		l.Log.Error("save the listener state", "err", err)
	}
	if l.decidedBy == nil {
		l.decidedBy = map[string]string{}
	}
	if len(l.decidedBy) >= MaxSeen {
		clear(l.decidedBy) // only a nicer answer: never more than a few
	}
	l.decidedBy[qkey(q)] = who.Name
	by := " by " + html.EscapeString(who.Name)
	note := "Apply tapped" + by + ". Waiting for the host."
	answer = "Apply tapped."
	switch {
	case q.Instance == spool.RebootName && action == "skip":
		note, answer = "Cancelled"+by+".", "Cancelled."
	case q.Instance == spool.RebootName:
		note, answer = "Reboot now tapped"+by+". Waiting for the host.", "Reboot now tapped."
	case action == "skip":
		note, answer = "Skipped"+by+".", "Skipped."
	}
	l.Log.Info("tap taken", "instance", q.Instance, "question", q.ID, "action", action, "approver", who.Name)
	text := q.Text + "\n\n<b>" + note + "</b>"
	// Every copy: the first tap wins, and no copy keeps its buttons.
	if err := l.editAll(ctx, l.copies(q.MsgID, q.TextHash, q.Copies), text, ""); err != nil {
		l.Log.Warn("edit the question", "err", err)
	}
}

// reapplyTap handles a tap on "Apply the same commit again" of a drift
// notice (DESIGN.md section 25): with the checks of a question tap, it
// writes the fixed request file "reapply", and nothing from the message.
// Root then decides by its own drift record whether it asks.
func (l *Listener) reapplyTap(ctx context.Context, cq *telegram.CallbackQuery) string {
	var d *DriftNotice
	why := ""
	switch {
	case !l.approver(cq.From.ID):
		why = "not an approver of the channel"
	case cq.Message == nil || !l.chatOK(cq.Message.Chat.ID, cq.From.ID):
		why = "not the configured chat"
	default:
		d, why = l.tapped(cq, "")
		switch {
		case d == nil:
		case !slices.Contains(l.Cfg.Instances, d.Instance):
			why, d = "a drift notice of an instance that is not in the config", nil
		case len(d.Approvers) > 0 && !slices.Contains(d.Approvers, strconv.FormatInt(cq.From.ID, 10)):
			// Root would refuse it: the button stays for the others.
			why, d = "not an approver of this instance", nil
		case len(d.Approvers) == 0 && !l.commander(cq.From.ID):
			// A notice of an older pullgate names no approvers: its
			// button keeps the old rule, update = true.
			why, d = "a drift notice without its approvers needs an approver with update = true", nil
		}
	}
	if d == nil {
		l.Log.Info("tap ignored", "reason", why, "from", cq.From.ID)
		return Closed
	}
	inst := d.Instance
	if !l.dirs(inst).Pending(spool.RequestReapply) && !l.wake(inst, cq.From.ID) {
		// The button stays: the limit of the path unit (section 8).
		l.Log.Info("tap ignored", "reason", "too many requests for the instance in the last minute", "from", cq.From.ID)
		return "Too many requests for " + inst + " in the last minute. Tap again in a minute."
	}
	if err := l.dirs(inst).WriteRequest(spool.RequestReapply, strconv.FormatInt(cq.From.ID, 10)); err != nil {
		l.Log.Error("write the re-apply request", "instance", inst, "err", err)
		return "Error: the request was not saved. Tap again."
	}
	text := d.Text + "\n\n<b>Re-apply asked. The host checks its drift record, then asks the normal question.</b>"
	cs := l.copies(d.MsgID, d.TextHash, d.Copies)
	l.dropDrift(d)
	l.Log.Info("re-apply tap taken", "instance", inst)
	if err := l.editAll(ctx, cs, text, ""); err != nil {
		l.Log.Warn("edit the drift notice", "err", err)
	}
	return "Re-apply asked."
}

// decided is the name of the approver who decided the question of the
// tapped message in this chat, or "". Only an approver of the channel, in
// the configured chat, is told the name.
func (l *Listener) decided(cq *telegram.CallbackQuery) string {
	if !l.approver(cq.From.ID) || cq.Message == nil || !l.chatOK(cq.Message.Chat.ID, cq.From.ID) {
		return ""
	}
	for i := range l.st.Questions {
		q := &l.st.Questions[i]
		if q.Code == "" && copyAt(l.copies(q.MsgID, q.TextHash, q.Copies), cq.Message.Chat.ID, cq.Message.MessageID) != nil {
			return l.decidedBy[qkey(q)]
		}
	}
	return ""
}

// check returns the question that a tap is for, or nil and why not.
func (l *Listener) check(cq *telegram.CallbackQuery) (*Question, string, string) {
	if !l.approver(cq.From.ID) {
		return nil, "", "not an approver of this channel"
	}
	if cq.Message == nil || !l.chatOK(cq.Message.Chat.ID, cq.From.ID) {
		return nil, "", "not the configured chat (or, with private_chats, not the tapper's own private chat)"
	}
	action := ""
	switch {
	case strings.HasPrefix(cq.Data, "a:"):
		action = "apply"
	case strings.HasPrefix(cq.Data, "s:"):
		action = "skip"
	default:
		return nil, "", "unknown button"
	}
	code := cq.Data[2:]
	if len(code) != 22 {
		return nil, "", "bad code"
	}
	var q *Question
	for i := range l.st.Questions {
		c := l.st.Questions[i].Code
		if c != "" && subtle.ConstantTimeCompare([]byte(c), []byte(code)) == 1 {
			q = &l.st.Questions[i]
		}
	}
	var cp *Copy
	if q != nil {
		// The copy in this chat: with private_chats, the one that the
		// listener sent to the tapper's own chat.
		cp = copyAt(l.copies(q.MsgID, q.TextHash, q.Copies), cq.Message.Chat.ID, cq.Message.MessageID)
	}
	switch {
	case q == nil:
		return nil, "", "no open question with this code"
	case cp == nil:
		return nil, "", "another message"
	case cq.Message.EditDate != 0 || subtle.ConstantTimeCompare([]byte(hash(cq.Message.Text)), []byte(cp.TextHash)) != 1:
		return nil, "", "the message text was changed"
	case !l.now().Before(q.Expires):
		q.Code = ""
		return nil, "", "expired"
	case q.Signed:
		return nil, "", "the question needs a passkey signature"
	}
	// A tap of an approver that root will refuse does not use up the
	// question: it stays open for the approvers that root accepts.
	from := strconv.FormatInt(cq.From.ID, 10)
	switch {
	case q.Instance == spool.SelfName && !l.commander(cq.From.ID):
		return nil, "", "an update needs an approver with update = true"
	case q.Instance == spool.AddName && !l.commander(cq.From.ID):
		return nil, "", "an add needs an approver with update = true"
	case q.Instance == spool.RebootName && !l.rebooter(cq.From.ID):
		return nil, "", "a reboot needs an approver with reboot = true"
	case q.Instance != spool.SelfName && q.Instance != spool.RebootName && q.Instance != spool.AddName && len(q.Approvers) > 0 && !slices.Contains(q.Approvers, from):
		return nil, "", "not an approver of this instance"
	}
	return q, action, ""
}

// RequestGap is the least time between two /status, or two of another command
// but /pause, for the same instance: root answers each at most once a minute.
const RequestGap = time.Minute

// MaxResumeAge is the most that the time of a /resume may differ from the clock
// of the host. A listener that was off gets an old one late, and somebody may
// have sent a /pause since, also on another channel (code6x/pullgate#325). It is
// a minute, because the clock of the host can be some seconds off.
const MaxResumeAge = time.Minute

// lateResume is the answer to a /resume that was not sent just now, or "". When
// its time is still to come, the clock of the host is behind, and nobody knows how
// old it is. One with no time counts as old.
func (l *Listener) lateResume(m *telegram.Message) string {
	now, sent := l.now(), time.Unix(m.Date, 0)
	if m.Date > 0 && now.Sub(sent) <= MaxResumeAge && sent.Sub(now) <= MaxResumeAge {
		return ""
	}
	const layout = "2006-01-02 15:04"
	when := ""
	if m.Date > 0 {
		when = " It was sent at " + sent.UTC().Format(layout) + " UTC; the clock of the host says " + now.UTC().Format(layout) + " UTC."
	}
	root := "<code>pullgate status NAME --resume</code> as root"
	switch {
	case l.Windows:
		root = "<code>pullgate.exe status NAME --resume</code> in <code>%ProgramData%\\pullgate</code> as an administrator"
	case l.MacOS:
		root = "<code>sudo /Library/pullgate/bin/pullgate status NAME --resume</code>"
	}
	return "This <code>/resume</code> does not count: only one that was sent just now does, because somebody may have sent a <code>/pause</code> after it." + when +
		" To resume, send it again. When you get this answer again at once, the clock of the host is wrong: correct it, or run there " + root + "."
}

func firstWord(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return ""
}

// request writes a status or pause request. Like /check, the file holds
// no data from the message but the command and the approver who sent it:
// root checks the approver, reads its own state and acts. With only one
// instance, /pause, /resume and /ask_again without a name mean that one.
// A name that is wrong is never replaced.
func (l *Listener) request(ctx context.Context, m *telegram.Message, c *botCommand) {
	kind := c.Do
	f := strings.Fields(m.Text)
	var names []string
	switch {
	case len(f) == 1 && (kind == spool.RequestStatus || kind == spool.RequestDoctor || len(l.Cfg.Instances) == 1):
		names = slices.Clone(l.Cfg.Instances)
	case len(f) >= 2 && slices.Contains(l.Cfg.Instances, f[1]) && (kind == spool.RequestPause || len(f) == 2):
		names = []string{f[1]}
	default:
		l.Log.Info("message ignored", "reason", "bad "+kind+" arguments", "from", fromID(m))
		use := "<code>/" + c.Name + "</code> or <code>/" + c.Name + " NAME</code>"
		if kind != spool.RequestStatus && kind != spool.RequestDoctor && len(l.Cfg.Instances) != 1 {
			use = "<code>/" + c.Name + " NAME</code>"
		}
		l.sendReply(ctx, m, "Use "+use+". NAME is one of: "+html.EscapeString(strings.Join(l.Cfg.Instances, ", "))+".")
		return
	}
	if kind == spool.RequestResume {
		if late := l.lateResume(m); late != "" {
			l.Log.Info("resume ignored", "reason", "not sent just now", "sent", m.Date, "from", fromID(m))
			l.sendReply(ctx, m, late)
			return
		}
	}
	if l.lastCheck == nil {
		l.lastCheck = map[string]time.Time{}
	}
	now, came := l.now(), time.Now() // came: root compares it with the time of a file
	var ok, soon, full, failed []string
	for _, n := range names {
		// Root answers each at most once a minute; so does the listener,
		// for each sender: an approver whom root refuses for an instance
		// must not hold back the approvers whom it takes. /pause, the
		// safety stop, never waits: a /resume may have come in between, also
		// on another channel, and this listener cannot know that.
		key := kind + ":" + n + ":" + strconv.FormatInt(m.From.ID, 10)
		if d := now.Sub(l.lastCheck[key]); kind != spool.RequestPause && d < RequestGap && d > -RequestGap {
			soon = append(soon, n)
			continue
		}
		// /pause is the safety stop: it has its own count. A request
		// added to a file that root has not read yet starts nothing new.
		if !l.dirs(n).Pending(kind) && !l.wakeFor(kind, n, m.From.ID) {
			full = append(full, n)
			continue
		}
		if kind == spool.RequestResume {
			// After a crash, Telegram gives a message again when it is not
			// saved as handled. A second /resume could lift a /pause that
			// came in between, so this one is saved first. The save can be
			// slow: the request says when the message came.
			if err := l.save(); err != nil {
				l.Log.Error("save the listener state before a resume request", "instance", n, "err", err)
				failed = append(failed, n)
				continue
			}
		}
		if err := l.dirs(n).WriteRequestAt(kind, strconv.FormatInt(m.From.ID, 10), came); err != nil {
			l.Log.Error("write the "+kind+" request", "instance", n, "err", err)
			failed = append(failed, n)
			continue
		}
		l.lastCheck[key] = now
		ok = append(ok, n)
	}
	l.Log.Info(kind+" request taken", "instances", ok)
	var text []string
	if len(ok) > 0 {
		verb := map[string]string{spool.RequestStatus: "Asking for the status of", spool.RequestPause: "Pausing",
			spool.RequestResume: "Asking to resume", spool.RequestAskAgain: "Asking to ask again on",
			spool.RequestDoctor: "Asking for the checks of pullgate doctor on"}[kind]
		line := verb + " <b>" + html.EscapeString(strings.Join(ok, ", ")) + "</b>…"
		if kind == spool.RequestPause && len(f) > 2 {
			line += " (the reason is not sent to the host: a request holds no text)"
		}
		text = append(text, line)
	}
	if len(soon) > 0 {
		text = append(text, "<b>"+html.EscapeString(strings.Join(soon, ", "))+"</b>: this was asked a few seconds ago. Wait for its answer.")
	}
	if len(full) > 0 {
		text = append(text, fullText(full))
	}
	if len(failed) > 0 {
		text = append(text, "Error: the request for <b>"+html.EscapeString(strings.Join(failed, ", "))+"</b> was not saved. Check "+l.logName()+", and that the host ran pullgate once for it.")
	}
	l.sendReply(ctx, m, strings.Join(text, "\n"))
}

// The most request writes in one minute for an instance, and for one
// sender on it, and the most new /pause files a minute for an instance.
// Each write can start pullgate-check@NAME.path, which stops after
// TriggerLimitBurst=10 starts in 60 seconds; so all of them together
// stay one below it (5 + 4), one sender cannot use all of the 5 or of the 4,
// and /pause, the safety stop, has its own 4. The one that is left is for a
// request that is added to a file in the moment when root takes that file:
// then it is a new file, and this listener did not count it.
const (
	MaxWakesPerMinute       = 5
	MaxSenderWakesPerMinute = 3
	MaxPauseWakesPerMinute  = 4
)

// fullText is the reply for the instances whose requests of the last
// minute are at the limit: nothing was sent to them.
func fullText(names []string) string {
	return "<b>" + html.EscapeString(strings.Join(names, ", ")) + "</b>: not sent. There were too many requests in the last minute. Send it again in a minute."
}

// wakeFor is wake, with the own count of /pause.
func (l *Listener) wakeFor(kind, inst string, from int64) bool {
	if kind == spool.RequestPause {
		return l.count("pause:"+inst, from, MaxPauseWakesPerMinute)
	}
	return l.wake(inst, from)
}

// wake reports whether a request for the instance from the sender may be
// written now, and counts it when it may.
func (l *Listener) wake(inst string, from int64) bool {
	return l.count(inst, from, MaxWakesPerMinute)
}

// count allows most new files a minute under the key, and
// MaxSenderWakesPerMinute of them from one sender.
func (l *Listener) count(key string, from int64, most int) bool {
	if l.wakes == nil {
		l.wakes = map[string][]time.Time{}
	}
	now := l.now()
	recent := func(key string) []time.Time {
		var keep []time.Time
		for _, t := range l.wakes[key] {
			if d := now.Sub(t); d < time.Minute && d > -time.Minute {
				keep = append(keep, t)
			}
		}
		l.wakes[key] = keep
		return keep
	}
	sender := key + ":" + strconv.FormatInt(from, 10)
	if len(recent(key)) >= most || len(recent(sender)) >= MaxSenderWakesPerMinute {
		return false
	}
	l.wakes[key] = append(l.wakes[key], now)
	l.wakes[sender] = append(l.wakes[sender], now)
	return true
}

// HintGap is the least time between two "Not a command" replies, so that a
// stuck client or a long paste cannot make the bot fill the chat.
const HintGap = time.Minute

// logName names the log of the listener.
func (l *Listener) logName() string {
	if l.MacOS {
		return "/Library/pullgate/log/agent.log"
	}
	return "the journal of the listener"
}

// system names the system for an answer about a command that it lacks.
func (l *Listener) system() string {
	if l.MacOS {
		return "macOS"
	}
	return "Windows"
}

// helpText is the answer to /help. It holds no secret and nothing about
// the host beyond the instance names, which every question shows too.
func (l *Listener) helpText() string {
	var names []string
	for _, n := range l.Cfg.Instances {
		names = append(names, "<b>"+html.EscapeString(n)+"</b>")
	}
	lines := []string{"<b>pullgate</b> commands:"}
	for _, c := range commands {
		if !l.lacks(c.Do) {
			lines = append(lines, c.Help...)
		}
	}
	host := []string{
		"On the host, as root:",
		"<code>pullgate status NAME</code>: the mode, the applied commit, the open question, paused or not",
		"<code>pullgate status NAME --pause</code> and <code>--resume</code>: stop and start the instance",
		"<code>pullgate status NAME --ask-again</code>: ask again about the newest commit of the branch",
	}
	if l.Windows {
		host[0] = "On the PC, as an administrator, with <code>pullgate.exe</code> in <code>%ProgramData%\\pullgate</code>:"
		host = append(host, "", "Not on Windows: "+html.EscapeString(WindowsMissing)+".")
	}
	if l.MacOS {
		host[0] = "On the Mac, with <code>sudo /Library/pullgate/bin/pullgate</code> in place of <code>pullgate</code>:"
		host = append(host, "", "Not on macOS: "+html.EscapeString(MacOSMissing)+".")
	}
	text := strings.Join(append(append(lines,
		"",
		"Instances: "+strings.Join(names, ", "),
		"",
		"A question has two buttons. <b>Apply</b> applies that one commit. <b>Skip</b> skips it; a newer commit is asked again (and the same one once more after <code>reask_after</code>, if the host config sets it).",
		"",
	), host...), "\n")
	if l.Windows {
		text = strings.ReplaceAll(text, "needs root", "needs an administrator")
	}
	return text
}

// command handles a message. Only a command of the fixed list from an
// approver of the channel, in the chat, unedited, counts. A command
// without a name goes to every instance: root leaves out each instance
// whose approvers do not hold the sender (DESIGN.md section 30). The text of a message is never logged.
func (l *Listener) command(ctx context.Context, m *telegram.Message) {
	// First, before every check: all code below sees the text without the
	// bot's own name.
	bare, ours := l.withoutName(m.Text)
	if !ours {
		l.Log.Info("message ignored", "reason", "a command for another bot", "from", fromID(m))
		return
	}
	m.Text = bare
	if strings.HasPrefix(m.Text, SignedPrefix) {
		l.signed(ctx, m)
		return
	}
	names, why, help, c := l.checkNames(m)
	if why == doHelp {
		now := l.now()
		if d := now.Sub(l.lastHelp[m.Chat.ID]); d < HintGap && d > -HintGap {
			l.Log.Info("message ignored", "reason", "a second /help within a minute", "from", fromID(m))
			return
		}
		if l.lastHelp == nil {
			l.lastHelp = map[int64]time.Time{}
		}
		l.lastHelp[m.Chat.ID] = now
		l.Log.Info("help sent", "from", fromID(m))
		l.sendReply(ctx, m, l.helpText())
		return
	}
	if why == doUpdate {
		switch {
		case !l.commander(m.From.ID):
			// Root checks it again: an update needs update = true.
			l.Log.Info("message ignored", "reason", "/update needs an approver with update = true", "from", fromID(m))
			l.sendReply(ctx, m, "Only an approver with <code>update = true</code> may send <code>/update</code>.")
		case l.NoUpdate:
			l.sendReply(ctx, m, "<code>/update</code> is not supported here. Update pullgate on the host with the release installer.")
		default:
			l.update(ctx, m)
		}
		return
	}
	if why == doReboot {
		switch {
		case l.lacks(doReboot):
			l.sendReply(ctx, m, "<code>/reboot</code> is not supported on "+l.system()+".")
		case !l.rebooter(m.From.ID):
			// Root checks it again: a reboot needs reboot = true.
			l.Log.Info("message ignored", "reason", "/reboot needs an approver with reboot = true", "from", fromID(m))
			l.sendReply(ctx, m, "Only an approver with <code>reboot = true</code> in listener.toml may send <code>/reboot</code>.")
		default:
			l.reboot(ctx, m)
		}
		return
	}
	if why == doAdd {
		switch {
		case l.lacks(doAdd):
			l.sendReply(ctx, m, "<code>/add</code> is not supported on "+l.system()+".")
		case !l.commander(m.From.ID):
			// Root checks it again: an add needs update = true.
			l.Log.Info("message ignored", "reason", "/add needs an approver with update = true", "from", fromID(m))
			l.sendReply(ctx, m, "Only an approver with <code>update = true</code> in listener.toml may send <code>/add</code>.")
		case m.Text != "/add" && !l.Cfg.Add.Telegram:
			// With the opt-in off, the fields of an add never come
			// from a message: root writes the request on the host
			// (DESIGN.md section 34).
			l.Log.Info("message ignored", "reason", "/add with words, and [add] telegram is off", "from", fromID(m))
			l.sendReply(ctx, m, addNoFields)
		case m.Text != "/add":
			l.addFields(ctx, m)
		default:
			l.add(ctx, m)
		}
		return
	}
	if why == doHost {
		l.host(ctx, m)
		return
	}
	if c != nil && why == c.Do && why != doCheck {
		l.request(ctx, m, c)
		return
	}
	if names == nil {
		l.Log.Info("message ignored", "reason", why, "from", fromID(m))
		if why == "not a command" {
			// The owner, in the chat: one short hint, at most once per
			// HintGap. The text is never repeated.
			now := l.now()
			if d := now.Sub(l.lastHint[m.Chat.ID]); d < HintGap && d > -HintGap {
				return
			}
			if l.lastHint == nil {
				l.lastHint = map[int64]time.Time{}
			}
			l.lastHint[m.Chat.ID] = now
			l.sendReply(ctx, m, "Not a command. Send <code>/help</code> for the list.")
			return
		}
		if help {
			l.sendReply(ctx, m, "Use <code>/check</code> for all instances, or <code>/check NAME</code>. NAME is one of: "+html.EscapeString(strings.Join(l.Cfg.Instances, ", "))+".")
		}
		return
	}
	var ok, failed, soon, full []string
	if l.lastCheck == nil {
		l.lastCheck = map[string]time.Time{}
	}
	now := l.now()
	for _, n := range names {
		key := n + ":" + strconv.FormatInt(m.From.ID, 10) // per sender, as in request
		if d := now.Sub(l.lastCheck[key]); d < CheckGap && d > -CheckGap {
			soon = append(soon, n)
			continue
		}
		if !l.dirs(n).Pending(spool.CheckFile) && !l.wake(n, m.From.ID) {
			full = append(full, n)
			continue
		}
		if err := l.dirs(n).WriteCheck(strconv.FormatInt(m.From.ID, 10)); err != nil {
			l.Log.Error("write the check request", "instance", n, "err", err)
			failed = append(failed, n)
			continue
		}
		l.lastCheck[key] = now
		ok = append(ok, n)
	}
	l.Log.Info("check request taken", "instances", ok)
	var text []string
	if len(ok) > 0 {
		text = append(text, "Checking <b>"+html.EscapeString(strings.Join(ok, ", "))+"</b>…")
	}
	if len(soon) > 0 {
		text = append(text, "<b>"+html.EscapeString(strings.Join(soon, ", "))+"</b>: a check was asked a few seconds ago. Wait for its answer.")
	}
	if len(full) > 0 {
		text = append(text, fullText(full))
	}
	if len(failed) > 0 {
		text = append(text, "Error: the check request for <b>"+html.EscapeString(strings.Join(failed, ", "))+"</b> was not saved. Check "+l.logName()+", and that the host ran pullgate once for it.")
	}
	l.sendReply(ctx, m, strings.Join(text, "\n"))
}

// checkNames returns the instances that a message asks to check, or nil,
// why not, and whether the owner should get the usage text. For a command
// other than /check, why is its Do and the command is returned too.
func (l *Listener) checkNames(m *telegram.Message) ([]string, string, bool, *botCommand) {
	switch {
	case m.From == nil || !l.approver(m.From.ID):
		return nil, "not an approver of the channel", false, nil
	case !l.chatOK(m.Chat.ID, m.From.ID):
		return nil, "not the configured chat", false, nil
	case m.EditDate != 0:
		return nil, "an edited message", false, nil
	}
	c := lookup(m.Text)
	if c == nil && strings.HasPrefix(m.Text, "/check") {
		// "/checkx", and "/check@NAME" while the bot's own name is not
		// known: the owner gets the usage text.
		c = lookup("/check")
	}
	switch {
	case c == nil || (c.Bare && m.Text != "/"+c.Name):
		return nil, "not a command", false, nil
	case c.Do != doCheck:
		return nil, c.Do, false, c
	case m.Text == "/"+c.Name:
		return slices.Clone(l.Cfg.Instances), "", false, c
	}
	// Exactly "/check NAME": one space, no other words, no new line.
	name, ok := strings.CutPrefix(m.Text, "/"+c.Name+" ")
	if !ok || !slices.Contains(l.Cfg.Instances, name) {
		return nil, "not /check or /check NAME of a known instance", true, c
	}
	return []string{name}, "", false, c
}

// channel is the name of the channel that this listener serves.
func (l *Listener) channel() string {
	if len(l.Cfg.Channels) == 0 {
		return ""
	}
	return l.Cfg.Channels[0].Name
}

// approver is true for a Telegram user who is an [[approver]] of this
// channel. Root checks again that the approver is in the subset of the
// instance (DESIGN.md section 30); the listener only drops the taps of
// strangers early.
func (l *Listener) approver(id int64) bool {
	_, ok := l.Cfg.ApproverFor(l.channel(), strconv.FormatInt(id, 10))
	return ok && id > 0
}

// commander is true for an approver with update = true: only such an
// approver may send /update or tap a question about an update. Root
// checks it again.
func (l *Listener) commander(id int64) bool {
	_, ok := l.Cfg.UpdateApprover(l.channel(), strconv.FormatInt(id, 10))
	return ok && id > 0
}

// rebooter is true for an approver with reboot = true: only such an
// approver may send /reboot or tap a question about a reboot. Root checks
// it again.
func (l *Listener) rebooter(id int64) bool {
	_, ok := l.Cfg.RebootApprover(l.channel(), strconv.FormatInt(id, 10))
	return ok && id > 0
}

func fromID(m *telegram.Message) int64 {
	if m.From == nil {
		return 0
	}
	return m.From.ID
}

func (l *Listener) sendReply(ctx context.Context, m *telegram.Message, text string) {
	// The chat of the message: the configured chat, or the sender's own
	// private chat (chatOK checked it).
	if _, err := l.TG.SendMessage(ctx, m.Chat.ID, text, nil, m.MessageID); err != nil {
		l.Log.Warn("send a reply", "err", err)
	}
}

// updateSoon is the answer to a request for an update within CheckGap of
// the last one.
const updateSoon = "A look for a new release was asked a few seconds ago. Wait for its answer."

// errSoon is the error of requestUpdate for a request within CheckGap.
var errSoon = errors.New("a second request for an update within a few seconds")

// requestUpdate writes the check request of the updates (DESIGN.md section
// 15) for the approver from. Like that of /check, it holds nothing from the
// message. Root looks for the release, checks it, and asks; the listener
// only asks root to look. It is the one way of /update and of the button on
// the notice of a new release, so both have one limit. via is only for the
// log: "command" or "notice".
func (l *Listener) requestUpdate(from int64, via string) error {
	now := l.now()
	if d := now.Sub(l.lastCheck[spool.SelfName]); d < CheckGap && d > -CheckGap {
		l.Log.Info("update request ignored", "reason", errSoon, "from", from, "via", via)
		return errSoon
	}
	if err := l.dirs(spool.SelfName).WriteCheck(strconv.FormatInt(from, 10)); err != nil {
		l.Log.Error("write the update request", "err", err)
		return err
	}
	if l.lastCheck == nil {
		l.lastCheck = map[string]time.Time{}
	}
	l.lastCheck[spool.SelfName] = now
	l.Log.Info("update request taken", "from", from, "via", via)
	return nil
}

// update handles /update.
func (l *Listener) update(ctx context.Context, m *telegram.Message) {
	err := l.requestUpdate(m.From.ID, "command")
	if errors.Is(err, errSoon) {
		l.sendReply(ctx, m, updateSoon)
		return
	}
	if err != nil {
		if l.Windows {
			l.sendReply(ctx, m, "Error: the <code>/update</code> request was not saved. Fix: on the PC, as an administrator, run <code>pullgate doctor</code>, restart the task <code>pullgate</code>, then send <code>/update</code> again.")
			return
		}
		if l.MacOS {
			l.sendReply(ctx, m, "Error: the <code>/update</code> request was not saved. Fix: on the Mac, run <code>sudo /Library/pullgate/bin/pullgate doctor</code>, then send <code>/update</code> again.")
			return
		}
		l.sendReply(ctx, m, "Error: the <code>/update</code> request was not saved. pullgate-update.service makes its directory on its first run. Fix: on the host, as root, run <code>systemctl enable --now pullgate-update.timer pullgate-update.path</code> and <code>systemctl start pullgate-update.service</code>, then send <code>/update</code> again.")
		return
	}
	l.sendReply(ctx, m, "Looking for a new release of pullgate…")
}

// UpdateData is the callback data of the button on the notice of a new
// release (DESIGN.md section 15).
const UpdateData = "update"

// updateTap handles a tap on "Update…" of the notice of a new release. With
// the checks of a question tap, it writes the request of /update, with the
// approver who tapped: root then looks for the newest release again, checks
// it, and asks. The tap approves nothing. A tap that does not count names
// /update, which always works.
func (l *Listener) updateTap(ctx context.Context, cq *telegram.CallbackQuery) string {
	ignored := func(why, answer string) string {
		l.Log.Info("tap ignored", "reason", why, "from", cq.From.ID)
		return answer
	}
	switch {
	case !l.approver(cq.From.ID):
		return ignored("not an approver of the channel", Closed)
	case cq.Message == nil || !l.chatOK(cq.Message.Chat.ID, cq.From.ID):
		return ignored("not the configured chat", Closed)
	case l.lacks(doUpdate):
		return ignored("/update is not supported here", "/update is not supported here. Update pullgate on the host with the release installer.")
	case !l.commander(cq.From.ID):
		// Root checks it again. The button stays for the others.
		return ignored("an update needs an approver with update = true", "Nothing was asked. Only an approver with update = true in listener.toml may ask for an update.")
	}
	d, why := l.tapped(cq, spool.SelfName)
	if d == nil {
		return ignored(why, "This button does not work any more. Send /update.")
	}
	switch err := l.requestUpdate(cq.From.ID, "notice"); {
	case errors.Is(err, errSoon):
		return updateSoon // the button stays
	case err != nil:
		return "The request was not saved. Send /update: its answer says how to fix it."
	}
	// Root drops a request within a minute of the last one, and says so at
	// most once a minute. The button is used up then.
	text := d.Text + "\n\n<b>Update asked. The host looks for the newest release, checks it, then sends the question.</b> If no question comes, send <code>/update</code>."
	cs := l.copies(d.MsgID, d.TextHash, d.Copies)
	l.dropDrift(d)
	if err := l.editAll(ctx, cs, text, ""); err != nil {
		l.Log.Warn("edit the notice of a new release", "err", err)
	}
	return "Update asked."
}

// RebootData is the callback data of the button "Reboot now" on the
// notice "A reboot is needed" (DESIGN.md section 33).
const RebootData = "reboot"

// reboot writes the request of /reboot (DESIGN.md section 33). The file
// holds the fixed command "reboot" and the approver's ID, nothing from
// the message. Root asks the question; the listener never reboots.
func (l *Listener) reboot(ctx context.Context, m *telegram.Message) {
	if l.lastCheck == nil {
		l.lastCheck = map[string]time.Time{}
	}
	now := l.now()
	if d := now.Sub(l.lastCheck[spool.RebootName]); d < CheckGap && d > -CheckGap {
		l.Log.Info("message ignored", "reason", "a second /reboot within a few seconds", "from", fromID(m))
		l.sendReply(ctx, m, "A reboot was asked a few seconds ago. Wait for its question.")
		return
	}
	if err := l.dirs(spool.RebootName).WriteCheck(strconv.FormatInt(m.From.ID, 10)); err != nil {
		l.Log.Error("write the reboot request", "err", err)
		l.sendReply(ctx, m, rebootNotSaved)
		return
	}
	l.lastCheck[spool.RebootName] = now
	l.Log.Info("reboot request taken", "from", fromID(m))
	l.sendReply(ctx, m, "Asking the host about a reboot…")
}

// host writes the request of /host (DESIGN.md section 32). Like the others,
// it holds nothing from the message. Root answers with the last result of
// the host check, which the listener cannot read. The limits are those of
// /status.
func (l *Listener) host(ctx context.Context, m *telegram.Message) {
	if l.lacks(doHost) {
		l.sendReply(ctx, m, "/host is not supported on "+l.system()+".")
		return
	}
	if l.Cfg.HostCheck == nil {
		// Root makes and reads the spool folder _host only then.
		l.sendReply(ctx, m, "This channel has no host check: listener.toml has no <code>[host_check]</code> table, or this is not the first <code>[[channel]]</code> of that file. After an edit of listener.toml, restart the listener. On the host, as root: <code>pullgate status --host</code>")
		return
	}
	if l.lastCheck == nil {
		l.lastCheck = map[string]time.Time{}
	}
	from := strconv.FormatInt(m.From.ID, 10)
	now, key := l.now(), spool.HostName+":"+from
	d := l.dirs(spool.HostName)
	switch g := now.Sub(l.lastCheck[key]); {
	case g < RequestGap && g > -RequestGap:
		l.Log.Info("message ignored", "reason", "a second /host within a minute", "from", fromID(m))
		l.sendReply(ctx, m, "The host check was asked less than a minute ago. Wait for its answer.")
		return
	case !d.Pending(spool.CheckFile) && !l.wake(spool.HostName, m.From.ID):
		l.sendReply(ctx, m, "Not sent. There were too many requests in the last minute. Send it again in a minute.")
		return
	}
	if err := d.WriteCheck(from); err != nil {
		l.Log.Error("write the request of /host", "err", err)
		l.sendReply(ctx, m, "Error: the /host request was not saved. Fix: on the host, as root, run <code>systemctl enable --now pullgate-host-status.path</code> and <code>systemctl restart pullgate-listen.service</code>, then send /host again.")
		return
	}
	l.lastCheck[key] = now
	l.Log.Info("host request taken", "from", fromID(m))
	l.sendReply(ctx, m, "Asking for the last result of the host check… (The host answers at most once a minute.)")
}

// addNoFields is the reply to /add with words after it, when the opt-in
// [add] telegram is off.
const addNoFields = "An add takes no fields from a message on this host: <code>[add] telegram</code> is off. Root writes the request on the host, in <code>/etc/pullgate/add/NAME.toml</code>; then send <code>/add</code> alone, and a question shows the checked recipe before anything is added. To allow <code>/add</code> with fields, root sets <code>[add] telegram = true</code> and <code>telegram_allow</code> in listener.toml (DESIGN.md section 34)."

// addFieldsForm is the reply to /add with words that are not key =
// value lines on the lines after /add.
const addFieldsForm = "Not sent: put the fields on the lines after <code>/add</code>, one <code>key = value</code> per line, as in a request file: <code>name</code>, <code>recipe</code>, <code>sha256</code>, <code>repo</code>, and the optional <code>recipe_instance</code>, <code>signer_workflow</code>, <code>branch</code> and <code>repo_dir</code>."

// addFields writes the request of /add with fields (the opt-in [add]
// telegram, DESIGN.md section 34): the lines after /add, as they came,
// and the approver's ID. The listener checks only the form and the size;
// root checks the opt-in, the approver, telegram_allow and every field
// with the parser of a request file.
func (l *Listener) addFields(ctx context.Context, m *telegram.Message) {
	body, ok := strings.CutPrefix(m.Text, "/add\n")
	switch {
	case !ok || strings.TrimSpace(body) == "":
		l.Log.Info("message ignored", "reason", "/add with words that are not fields", "from", fromID(m))
		l.sendReply(ctx, m, addFieldsForm)
		return
	case len(body) > spool.MaxAddRequestBody:
		l.Log.Info("message ignored", "reason", "/add with fields that are too large", "from", fromID(m))
		l.sendReply(ctx, m, "Not sent: the fields are larger than "+strconv.Itoa(spool.MaxAddRequestBody)+" bytes, the most of a request file.")
		return
	}
	if l.lastCheck == nil {
		l.lastCheck = map[string]time.Time{}
	}
	now := l.now()
	if d := now.Sub(l.lastCheck[spool.AddName]); d < CheckGap && d > -CheckGap {
		l.Log.Info("message ignored", "reason", "a second /add within a few seconds", "from", fromID(m))
		l.sendReply(ctx, m, "An <code>/add</code> was sent a few seconds ago. Wait for its answer.")
		return
	}
	err := l.dirs(spool.AddName).WriteAddRequest(strconv.FormatInt(m.From.ID, 10), body)
	switch {
	case errors.Is(err, spool.ErrAddWaiting):
		l.sendReply(ctx, m, "Not sent: an <code>/add</code> with fields waits for root already. Wait for its answer.")
		return
	case err != nil:
		l.Log.Error("write the add request", "err", err)
		l.sendReply(ctx, m, "Error: the <code>/add</code> request was not saved. pullgate-add.service makes its folder on its first run. Fix: on the host, as root, run <code>systemctl enable --now pullgate-add.timer pullgate-add.path</code> and <code>systemctl start pullgate-add.service</code>, then send <code>/add</code> again.")
		return
	}
	l.lastCheck[spool.AddName] = now
	l.Log.Info("add request with fields taken", "from", fromID(m), "bytes", len(body))
	l.sendReply(ctx, m, "Sent to root. Root checks the fields and the recipe; then a question shows what Apply adds.")
}

// add writes the request of /add (DESIGN.md section 34): the fixed
// command "add" and the approver's ID, nothing from the message. Root
// looks at its own request files and asks; the listener adds nothing.
func (l *Listener) add(ctx context.Context, m *telegram.Message) {
	if l.lastCheck == nil {
		l.lastCheck = map[string]time.Time{}
	}
	now := l.now()
	if d := now.Sub(l.lastCheck[spool.AddName]); d < CheckGap && d > -CheckGap {
		l.Log.Info("message ignored", "reason", "a second /add within a few seconds", "from", fromID(m))
		l.sendReply(ctx, m, "A look for add requests was asked a few seconds ago. Wait for its answer.")
		return
	}
	if err := l.dirs(spool.AddName).WriteCheck(strconv.FormatInt(m.From.ID, 10)); err != nil {
		l.Log.Error("write the add request", "err", err)
		l.sendReply(ctx, m, "Error: the <code>/add</code> request was not saved. pullgate-add.service makes its folder on its first run. Fix: on the host, as root, run <code>systemctl enable --now pullgate-add.timer pullgate-add.path</code> and <code>systemctl start pullgate-add.service</code>, then send <code>/add</code> again.")
		return
	}
	l.lastCheck[spool.AddName] = now
	l.Log.Info("add request taken", "from", fromID(m))
	l.sendReply(ctx, m, "Looking for add requests on the host…")
}

// rebootNotSaved is the reply when the request of /reboot cannot be
// written.
const rebootNotSaved = "Error: the <code>/reboot</code> request was not saved. pullgate-reboot.service makes its folder on its first run. Fix: on the host, as root, run <code>systemctl enable --now pullgate-reboot.timer pullgate-reboot.path</code> and <code>systemctl start pullgate-reboot.service</code>, then send <code>/reboot</code> again."

// rebootTap handles a tap on "Reboot now" of the notice "A reboot is
// needed". With the checks of a question tap, it writes the same request
// as /reboot, with the approver who tapped: root then asks the question.
// It never reboots by itself.
func (l *Listener) rebootTap(ctx context.Context, cq *telegram.CallbackQuery) string {
	var d *DriftNotice
	why := ""
	switch {
	case l.lacks(doReboot):
		why = "/reboot is not supported here"
	case !l.rebooter(cq.From.ID):
		why = "a reboot needs an approver with reboot = true"
	case cq.Message == nil || !l.chatOK(cq.Message.Chat.ID, cq.From.ID):
		why = "not the configured chat"
	default:
		d, why = l.tapped(cq, spool.RebootName)
	}
	if d == nil {
		l.Log.Info("tap ignored", "reason", why, "from", cq.From.ID)
		return Closed
	}
	now := l.now()
	if g := now.Sub(l.lastCheck[spool.RebootName]); g < CheckGap && g > -CheckGap {
		return "A reboot was asked a few seconds ago. Wait for its question."
	}
	if err := l.dirs(spool.RebootName).WriteCheck(strconv.FormatInt(cq.From.ID, 10)); err != nil {
		l.Log.Error("write the reboot request", "err", err)
		return "Error: the request was not saved. Send /reboot."
	}
	if l.lastCheck == nil {
		l.lastCheck = map[string]time.Time{}
	}
	l.lastCheck[spool.RebootName] = now
	text := d.Text + "\n\n<b>Reboot asked. The host sends the question.</b>"
	cs := l.copies(d.MsgID, d.TextHash, d.Copies)
	l.dropDrift(d)
	l.Log.Info("reboot request taken", "from", cq.From.ID, "via", "notice")
	if err := l.editAll(ctx, cs, text, ""); err != nil {
		l.Log.Warn("edit the reboot notice", "err", err)
	}
	return "Reboot asked."
}
