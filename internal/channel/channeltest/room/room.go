//go:build linux

// Package room is channel-room, an approval channel for the tests
// (DESIGN.md section 30): its "chat" is a folder. It is not shipped. It
// shows that a channel that is not Telegram passes the conformance suite
// (package channeltest) and works from the host config alone, and it is a
// short example of what a channel must do.
//
// The folder has posts/N.json (what the channel shows: Post) and
// said/NAME.json (what a person does: Said). The channel moves each file
// of said to taken when it has handled it.
package room

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/code6x/pullgate/internal/channel"
	"github.com/code6x/pullgate/internal/listener"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// ID is the plugin ID of channel-room.
const ID = "example.chat/channel-room"

// Version is what describe reports.
const Version = "test"

// Post is one message in the room.
type Post struct {
	ID      int      `json:"id"`
	Text    string   `json:"text"`
	Actions []string `json:"actions,omitempty"` // the choices of an open question
}

// Said is what one person does in the room: a choice on a post, or a
// command. Key is the key of the room (the channel's secret): a file
// without it did not come from the room.
type Said struct {
	Key      string `json:"key"`
	From     string `json:"from"`
	Post     int    `json:"post,omitempty"`
	Choose   string `json:"choose,omitempty"`
	Command  string `json:"command,omitempty"`
	Instance string `json:"instance,omitempty"`
}

// question is an open question that the channel shows.
type question struct {
	Instance  string    `json:"instance"`
	Number    int64     `json:"number"` // root's number, for an edit
	Code      string    `json:"code"`   // the question_id
	Post      int       `json:"post"`
	Expires   time.Time `json:"expires"`
	Approvers []string  `json:"approvers"`
}

type room struct {
	in     channel.ServeIn
	folder string
	key    string
	log    *slog.Logger
	st     struct {
		Next int        `json:"next"`
		Open []question `json:"open"`
	}
	alive time.Time
}

// Serve runs one operation and returns the exit code. serve runs until
// ctx ends.
func Serve(ctx context.Context, op string, stdin io.Reader, stdout, stderr io.Writer) int {
	fail := func(err error) int {
		_, _ = fmt.Fprintln(stderr, err)
		return 78
	}
	if op == plugin.Describe {
		if _, err := channel.ReadRequest(stdin, op); err != nil {
			return fail(err)
		}
		err := json.NewEncoder(stdout).Encode(plugin.Description{
			ID: ID, Version: Version, Contract: channel.Type, ContractVersion: channel.ContractVersion,
			Operations: []string{plugin.Describe, channel.OpServe}, Can: channel.Can,
		})
		if err != nil {
			return fail(err)
		}
		return 0
	}
	in, err := channel.ReadServeIn(stdin)
	if err != nil {
		return fail(err)
	}
	if op != channel.OpServe || os.Geteuid() == 0 || os.Getegid() == 0 {
		return fail(errors.New("channel-room runs only serve, and never as root"))
	}
	r := &room{in: in, log: slog.New(slog.NewTextHandler(stderr, nil))}
	if err := r.load(); err != nil {
		return fail(err)
	}
	r.log.Info("listening", "channel", in.Channel)
	for ctx.Err() == nil {
		r.outbox()
		r.said()
		time.Sleep(50 * time.Millisecond)
	}
	return 0
}

// load checks the settings (root passes them on unread), reads the
// secret and the state of the last start.
func (r *room) load() error {
	var s struct {
		Folder string `json:"folder"`
	}
	dec := json.NewDecoder(bytes.NewReader(r.in.Settings))
	dec.DisallowUnknownFields()
	if len(r.in.Settings) == 0 || dec.Decode(&s) != nil || !filepath.IsAbs(s.Folder) {
		return errors.New("the settings of the channel are not folder = \"/PATH\". Fix: set it in [channel.settings] of listener.toml")
	}
	r.folder = s.Folder
	b, err := os.ReadFile(r.in.SecretFile)
	if err != nil || len(bytes.TrimSpace(b)) == 0 {
		return errors.New("the secret of the channel cannot be read, or is empty. Fix: put the key of the room in secret_file")
	}
	r.key = string(bytes.TrimSpace(b))
	for _, d := range []string{"posts", "said", "taken"} {
		if err := os.MkdirAll(filepath.Join(r.folder, d), 0o700); err != nil {
			return err
		}
	}
	b, err = os.ReadFile(r.in.StateFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, &r.st)
}

func (r *room) save() error {
	b, err := json.Marshal(r.st)
	if err != nil {
		return err
	}
	return state.WriteFileAtomic(r.in.StateFile, b, 0o600)
}

func (r *room) dirs(inst string) spool.Dirs { return spool.Dirs{Base: r.in.SpoolDir, Name: inst} }

// post writes p to the room; ID 0 is a new post.
func (r *room) post(p Post) (int, error) {
	if p.ID == 0 {
		r.st.Next++
		p.ID = r.st.Next
	}
	b, err := json.Marshal(p)
	if err != nil {
		return 0, err
	}
	return p.ID, state.WriteFileAtomic(filepath.Join(r.folder, "posts", fmt.Sprintf("%06d.json", p.ID)), b, 0o600)
}

// outbox shows every message of root, in order. The state is saved before
// the receipt, and the receipt is written before the file goes.
func (r *room) outbox() {
	names := append(slices.Clone(r.in.Instances), spool.SelfName, spool.RebootName, spool.AddName)
	if r.in.HostCheck {
		names = append(names, spool.HostName)
	}
	for _, inst := range names {
		d := r.dirs(inst)
		files, err := d.ReadOutbox()
		if err != nil {
			r.log.Warn("read the outbox", "instance", inst, "err", err)
			continue
		}
		for _, f := range files {
			sent := f.Err == nil
			if sent {
				err := r.show(inst, f.Message)
				if err == nil {
					err = r.save()
				}
				if err != nil {
					r.log.Warn("show a message; it is tried again", "instance", inst, "err", err)
					break // the order of the instance stays
				}
			}
			if !strings.HasPrefix(inst, "_") { // only an instance has receipts
				if err := d.WriteReceipt(f.Name, sent); err != nil {
					r.log.Warn("write a receipt", "instance", inst, "err", err)
				}
			}
			if err := d.Done(f.Name); err != nil {
				r.log.Warn("remove an outbox file", "instance", inst, "err", err)
			}
		}
	}
}

func (r *room) show(inst string, m spool.Message) error {
	switch m.Kind {
	case spool.KindAsk:
		if r.find(func(q question) bool { return q.Code == m.Code }) >= 0 {
			return nil // shown before a restart
		}
		p := Post{Text: m.Text, Actions: []string{"apply", "skip"}}
		if m.Sign != "" {
			// The level "signed": only the signing page can decide.
			p.Text, p.Actions = p.Text+"\n"+m.Sign, nil
		}
		id, err := r.post(p)
		if err != nil {
			return err
		}
		r.st.Open = append(r.st.Open, question{Instance: inst, Number: m.Question, Code: m.Code, Post: id, Expires: m.Expires, Approvers: m.Approvers})
		return nil
	case spool.KindEdit:
		i := r.find(func(q question) bool { return q.Instance == inst && q.Number == m.Question })
		if i < 0 {
			return nil
		}
		_, err := r.post(Post{ID: r.st.Open[i].Post, Text: m.Text})
		r.st.Open = slices.Delete(r.st.Open, i, i+1)
		return err
	default: // a notice, a reply, a drift notice
		_, err := r.post(Post{Text: m.Text})
		return err
	}
}

func (r *room) find(f func(question) bool) int { return slices.IndexFunc(r.st.Open, f) }

// said handles what the people of the room did, in order.
func (r *room) said() {
	dir := filepath.Join(r.folder, "said")
	es, err := os.ReadDir(dir)
	if err != nil {
		r.log.Warn("read the room", "err", err)
		return
	}
	// A good contact with the room: the heartbeat of the host check needs
	// this file (DESIGN.md section 32), at most once a minute.
	if now := time.Now(); now.Sub(r.alive) >= time.Minute {
		if err := state.WriteFileAtomic(listener.AliveFile(r.in.StateFile), []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
			r.log.Warn("write the alive file", "err", err)
		} else {
			r.alive = now
		}
	}
	for _, e := range es {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // the room of the test
		var s Said
		if err == nil {
			err = json.Unmarshal(b, &s)
		}
		switch {
		case err != nil:
			r.log.Warn("not a line of the room", "err", err)
		case subtle.ConstantTimeCompare([]byte(s.Key), []byte(r.key)) != 1:
			r.log.Warn("a line without the key of the room")
		default:
			if err := r.act(s); err != nil {
				r.log.Info("refused", "from", s.From, "why", err)
			}
		}
		if err := os.Rename(filepath.Join(dir, e.Name()), filepath.Join(r.folder, "taken", e.Name())); err != nil {
			r.log.Warn("take a line of the room", "err", err)
		}
	}
}

func (r *room) approver(id string) *channel.Approver {
	i := slices.IndexFunc(r.in.Approvers, func(a channel.Approver) bool { return a.ID == id })
	if i < 0 {
		return nil
	}
	return &r.in.Approvers[i]
}

// act makes the channel's own checks of a choice or a command, and writes
// it for root, which checks everything again.
func (r *room) act(s Said) error {
	a := r.approver(s.From)
	if a == nil {
		return errors.New("no approver of the channel")
	}
	if s.Command != "" {
		return r.command(s, a)
	}
	i := r.find(func(q question) bool { return q.Post == s.Post })
	if i < 0 {
		return errors.New("no open question")
	}
	q := r.st.Open[i]
	switch {
	case !time.Now().Before(q.Expires):
		return errors.New("the question expired")
	case s.Choose != "apply" && s.Choose != "skip":
		return errors.New("no such choice")
	case len(q.Approvers) > 0 && !slices.Contains(q.Approvers, a.ID):
		return errors.New("not an approver of the question")
	case (q.Instance == spool.SelfName || q.Instance == spool.AddName) && !a.Update, q.Instance == spool.RebootName && !a.Reboot:
		return errors.New("not an approver of the host")
	}
	// One decision for one question: closed and saved before root gets it.
	r.st.Open = slices.Delete(r.st.Open, i, i+1)
	if err := r.save(); err != nil {
		return err
	}
	if err := r.chosen(q.Post, s.Choose); err != nil {
		return err
	}
	return r.dirs(q.Instance).WriteApproval(spool.Approval{QuestionID: q.Code, Action: s.Choose, Approver: a.ID})
}

// chosen takes the choices off the post id, and shows the one made.
func (r *room) chosen(id int, choice string) error {
	b, err := os.ReadFile(filepath.Join(r.folder, "posts", fmt.Sprintf("%06d.json", id)))
	if err != nil {
		return err
	}
	var p Post
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	_, err = r.post(Post{ID: id, Text: p.Text + "\nchosen: " + choice})
	return err
}

func (r *room) command(s Said, a *channel.Approver) error {
	switch s.Command {
	case spool.CommandUpdate:
		if !a.Update || r.in.NoUpdate {
			return errors.New("no update for this approver or host")
		}
		return r.dirs(spool.SelfName).WriteCheck(a.ID)
	case spool.CommandCheck:
		if s.Instance != "" && !slices.Contains(r.in.Instances, s.Instance) {
			return errors.New("no such instance")
		}
		for _, n := range r.in.Instances {
			if s.Instance == "" || s.Instance == n {
				if err := r.dirs(n).WriteCheck(a.ID); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return errors.New("not a command of the room")
}
