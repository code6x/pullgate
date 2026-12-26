//go:build linux

package sink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/safedir"
)

// The limits of the delivery.
const (
	// MaxAge is how long an event is tried; then it is dropped.
	MaxAge = 24 * time.Hour
	// DeliverBudget is the most time one pullgate deliver run spends.
	DeliverBudget = 5 * time.Minute
	firstBackoff  = 30 * time.Second
	maxBackoff    = time.Hour
	maxRemote     = 200
)

// Status is the delivery record of one sink: status.json in its folder.
// Only pullgate deliver writes it; pullgate status and doctor read it.
type Status struct {
	// Remote maps a deployment (Data.Deployment) to what the sink
	// answered for it, oldest first.
	Remote []RemoteID `json:"remote,omitempty"`
	// Head is the try record of the oldest event, while it waits for a
	// retry.
	Head        *Try      `json:"head,omitempty"`
	LastOK      time.Time `json:"last_ok,omitzero"`
	LastError   string    `json:"last_error,omitempty"`
	LastErrorAt time.Time `json:"last_error_at,omitzero"`
	Delivered   uint64    `json:"delivered"`
	Dropped     uint64    `json:"dropped"`
	// Alert is the last alert of the plugin (cleaned), and AlertAt the
	// time it last came. pullgate run sends it as a notice when it came
	// again after the last notice (Alerts). An accepted answer with a
	// new remote id and no alert ends it.
	Alert   string    `json:"alert,omitempty"`
	AlertAt time.Time `json:"alert_at,omitzero"`
}

// RemoteID is one remote ID of a deployment.
type RemoteID struct {
	Deployment string `json:"deployment"`
	ID         string `json:"id"`
}

// Try is the retry record of one event.
type Try struct {
	File  string    `json:"file"`
	First time.Time `json:"first"`
	Tries int       `json:"tries"`
	Next  time.Time `json:"next"`
}

func (s *Status) remote(dep string) string {
	for _, r := range s.Remote {
		if r.Deployment == dep {
			return r.ID
		}
	}
	return ""
}

func (s *Status) setRemote(dep, id string) {
	if dep == "" || id == "" {
		return
	}
	for i := range s.Remote {
		if s.Remote[i].Deployment == dep {
			s.Remote[i].ID = id
			return
		}
	}
	s.Remote = append(s.Remote, RemoteID{Deployment: dep, ID: id})
	if len(s.Remote) > maxRemote {
		s.Remote = s.Remote[len(s.Remote)-maxRemote:]
	}
}

// ReadStatus reads the delivery record of the sink name; a missing file
// is an empty record.
func ReadStatus(dir, name string) (*Status, error) {
	st := &Status{}
	b, err := readSmall(filepath.Join(dir, name, statusFile), 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, st); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, name, statusFile), err)
	}
	return st, nil
}

// Publisher calls a sink plugin; *plugin.Caller is one.
type Publisher interface {
	Call(ctx context.Context, id, op string, in, out any) error
}

// Deliverer is pullgate deliver NAME: it hands the queued events to each
// sink, outside the instance lock, as each sink's own user (the catalog
// says which). It takes its own lock, so two runs never deliver at once.
type Deliverer struct {
	Cfg    *config.Instance
	Dir    string // Dir(stateDir)
	UID    uint32
	Plugin Publisher
	Log    *slog.Logger
	Now    func() time.Time
	Budget time.Duration // 0 is DeliverBudget
}

func (d *Deliverer) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// Run delivers what is due. It returns an error only when the events
// folder cannot be used; a sink that fails is recorded in its status.
func (d *Deliverer) Run(ctx context.Context) error {
	if len(d.Cfg.Sinks) == 0 {
		return nil
	}
	if _, err := os.Lstat(d.Dir); errors.Is(err, os.ErrNotExist) {
		return nil // no event yet
	}
	// The folders above the queue must pass the check of rule 6: no
	// other user may swap a folder under root's queue.
	if err := safedir.CheckParents(filepath.Dir(d.Dir), d.UID); err != nil {
		return fmt.Errorf("the state directory is not safe (root's event queue is in it): %w", err)
	}
	if err := ensureDir(d.Dir, d.UID); err != nil {
		return err
	}
	lk, err := os.OpenFile(filepath.Join(d.Dir, lockFile), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = lk.Close() }()
	if err := syscall.Flock(int(lk.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		d.Log.Info("deliver: another delivery runs; this one ends")
		return nil
	}
	budget := d.Budget
	if budget <= 0 {
		budget = DeliverBudget
	}
	// Each sink gets its own share of the time, so a slow one does not
	// starve the others.
	share := budget / time.Duration(len(d.Cfg.Sinks))
	for _, s := range d.Cfg.Sinks {
		if ctx.Err() != nil {
			break
		}
		sctx, cancel := context.WithTimeout(ctx, share)
		err := d.sink(sctx, s)
		cancel()
		if err != nil {
			d.Log.Error("deliver: the sink's folder cannot be used", "sink", s.Name, "err", err)
		}
	}
	return nil
}

func (d *Deliverer) sink(ctx context.Context, s config.Sink) error {
	dir := filepath.Join(d.Dir, s.Name)
	if err := ensureDir(dir, d.UID); err != nil {
		return err
	}
	st, err := ReadStatus(d.Dir, s.Name)
	if err != nil {
		d.Log.Warn("deliver: the status of the sink is bad; it starts again", "sink", s.Name, "err", err)
		st = &Status{}
	}
	settings, err := SettingsJSON(s)
	if err != nil {
		return err
	}
	files, err := events(dir)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	save := func() error {
		b, err := json.Marshal(st)
		if err != nil {
			return err
		}
		return writeFile(dir, statusFile, b)
	}
	described := false
	for _, f := range files {
		if ctx.Err() != nil {
			return nil
		}
		now := d.now()
		if st.Head != nil && st.Head.File == f && now.Before(st.Head.Next) {
			return nil // wait: the order of the events is kept
		}
		b, err := readSmall(filepath.Join(dir, f), 1<<20)
		var ev Event
		if err == nil {
			err = json.Unmarshal(b, &ev)
		}
		if err != nil {
			d.Log.Error("deliver: a bad event file is dropped", "sink", s.Name, "file", f, "err", err)
			st.Dropped++
			if serr := save(); serr != nil {
				return serr
			}
			if rerr := os.Remove(filepath.Join(dir, f)); rerr != nil {
				return rerr
			}
			continue
		}
		if !s.Summary {
			// The owner turned it off while the event waited.
			ev.Data.Summary = nil
		}
		in := PublishIn{Event: ev, RemoteID: st.remote(ev.Data.Deployment), Settings: settings, SecretFile: s.SecretFile}
		var out PublishOut
		var cerr error
		if !described {
			// Once per run, before the first publish: the plugin is a
			// sink of this contract, with the id and version of the
			// catalog (DESIGN.md section 27). A failure is a retry.
			if cerr = d.describe(ctx, s.Plugin); cerr == nil {
				described = true
			}
		}
		if cerr == nil {
			cerr = d.Plugin.Call(ctx, s.Plugin, OpPublish, in, &out)
		}
		if cerr != nil && ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return save() // stopped: the event stays, and is sent again
		}
		// The times of the record, and the next try, count from the end
		// of the call: a slow call does not use up its wait.
		now = d.now()
		// The sink's time is up: a retry like any other, so its tries
		// and its age count.
		result, reason := out.Result, plugin.CleanReason(out.Reason)
		if cerr != nil {
			result, reason = Retry, cerr.Error()
			var pe *plugin.Error
			if errors.As(cerr, &pe) {
				reason = pe.Reason
			}
		}
		good := cerr == nil && (result == Accepted || result == Retry || result == Rejected)
		if !validRemoteID(out.RemoteID) {
			result, reason = Retry, fmt.Sprintf("the plugin answered a remote_id that is longer than %d characters or not printable", MaxRemoteID)
			good = false
		}
		// Only a good answer changes the record: a bad one keeps the
		// remote id and the alert as they were.
		if good {
			// A rejected answer may carry a remote id too: sink-github
			// answers the id of a create that GitHub took when it then
			// refuses the status. An empty id changes nothing.
			st.setRemote(ev.Data.Deployment, out.RemoteID)
			switch {
			case out.Alert != "":
				st.Alert, st.AlertAt = plugin.CleanReason(out.Alert), now
			case result == Accepted && out.RemoteID != "" && out.RemoteID != in.RemoteID:
				// The remote took it (it answered a new id): the cause of
				// the alert is gone. An accepted event that the sink did
				// not send anywhere (no id, or the same id) leaves it.
				st.Alert, st.AlertAt = "", time.Time{}
			}
		}
		switch result {
		case Accepted:
			st.Delivered++
			st.LastOK, st.Head = now, nil
			// The record first: a stop before the remove sends the event
			// again, with its remote id.
			if err := save(); err != nil {
				return err
			}
			if err := os.Remove(filepath.Join(dir, f)); err != nil {
				return err
			}
			d.Log.Info("deliver: accepted", "sink", s.Name, "event", ev.Data.Event, "sequence", ev.Data.Sequence)
		case Rejected:
			st.Dropped++
			st.Head = nil
			st.LastError, st.LastErrorAt = "rejected "+ev.Data.Event+": "+reason, now
			if err := save(); err != nil {
				return err
			}
			if err := os.Remove(filepath.Join(dir, f)); err != nil {
				return err
			}
			d.Log.Warn("deliver: rejected; the event is dropped", "sink", s.Name, "event", ev.Data.Event, "reason", reason)
		default:
			if result != Retry {
				reason = "the plugin answered " + plugin.CleanReason(result) + ", not accepted, retry or rejected"
			}
			if st.Head == nil || st.Head.File != f {
				st.Head = &Try{File: f, First: now}
			}
			st.Head.Tries++
			st.LastError, st.LastErrorAt = ev.Data.Event+": "+reason, now
			if now.Sub(st.Head.First) >= MaxAge || now.Sub(ev.Time) >= MaxAge {
				st.Dropped++
				st.Head = nil
				st.LastError = "dropped after 24 hours: " + st.LastError
				if err := save(); err != nil {
					return err
				}
				if err := os.Remove(filepath.Join(dir, f)); err != nil {
					return err
				}
				d.Log.Warn("deliver: tried for 24 hours; the event is dropped", "sink", s.Name, "event", ev.Data.Event, "reason", reason)
				continue
			}
			st.Head.Next = now.Add(backoff(st.Head.Tries))
			d.Log.Warn("deliver: will try again", "sink", s.Name, "event", ev.Data.Event, "next", st.Head.Next.UTC().Format(time.RFC3339), "reason", reason)
			return save()
		}
		if err := save(); err != nil {
			return err
		}
	}
	return save()
}

// SettingsJSON is the [sink.settings] of s as the plugin gets them: a
// JSON object, {} when there are none.
func SettingsJSON(s config.Sink) (json.RawMessage, error) {
	if s.Settings == nil {
		return json.RawMessage("{}"), nil
	}
	b, err := json.Marshal(s.Settings)
	if err != nil {
		return nil, fmt.Errorf("the [sink.settings] of the sink %s cannot be written as JSON: %w. Fix: use only strings, numbers, booleans, lists and tables there", s.Name, err)
	}
	return b, nil
}

// AlertEvery is the shortest time between two notices of one sink's
// alert.
const AlertEvery = 24 * time.Hour

// Alerts are the alerts of the sinks of cfg that are due as a notice:
// new since the last notice, and at most one a day for each sink. It
// writes the time of the notice (alertedFile) first, so a crash never
// sends one twice. pullgate run calls it under the instance lock.
func Alerts(cfg *config.Instance, stateDir string, now time.Time) []string {
	dir := Dir(stateDir)
	var l []string
	for _, s := range cfg.Sinks {
		st, err := ReadStatus(dir, s.Name)
		if err != nil || st.Alert == "" {
			continue
		}
		var last time.Time
		if b, err := readSmall(filepath.Join(dir, s.Name, alertedFile), 64); err == nil {
			last, _ = time.Parse(time.RFC3339Nano, strings.TrimSpace(string(b)))
		}
		if last.After(now) {
			last = time.Time{} // a clock that went back: no last notice
		}
		if !st.AlertAt.After(last) || now.Sub(last) < AlertEvery {
			continue
		}
		if err := writeFile(filepath.Join(dir, s.Name), alertedFile, []byte(now.UTC().Format(time.RFC3339Nano)+"\n")); err != nil {
			continue
		}
		l = append(l, "sink "+s.Name+": "+st.Alert)
	}
	return l
}

// MaxRemoteID is the longest remote_id kept.
const MaxRemoteID = 256

// validRemoteID: empty, or at most MaxRemoteID printable characters.
func validRemoteID(s string) bool {
	if len(s) > MaxRemoteID || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// describe checks the plugin with describe, when the publisher can.
func (d *Deliverer) describe(ctx context.Context, id string) error {
	c, ok := d.Plugin.(*plugin.Caller)
	if !ok {
		return nil
	}
	if p := c.Catalog.Find(id); p != nil && p.Type != Type {
		return fmt.Errorf("plugin %s is a %s plugin, not a sink. Fix: name a sink in the [[sink]] block", id, p.Type)
	}
	_, err := c.DescribeCheck(ctx, id)
	return err
}

func backoff(tries int) time.Duration {
	b := firstBackoff
	for i := 1; i < tries && b < maxBackoff; i++ {
		b *= 2
	}
	return min(b, maxBackoff)
}

// Lines are the lines of pullgate status and /status for the sinks of
// cfg: fixed text and the cleaned reason of the plugin, never a secret.
func Lines(cfg *config.Instance, stateDir string) []string {
	dir := Dir(stateDir)
	var l []string
	for _, s := range cfg.Sinks {
		n, _ := countEvents(filepath.Join(dir, s.Name))
		lost := readCount(filepath.Join(dir, s.Name, lostFile))
		st, err := ReadStatus(dir, s.Name)
		if err != nil {
			l = append(l, fmt.Sprintf("sink %s: the delivery record cannot be read. Fix: run pullgate doctor %s as root", s.Name, cfg.Name))
			continue
		}
		line := fmt.Sprintf("sink %s: %d waiting, %d delivered", s.Name, n, st.Delivered)
		if !st.LastOK.IsZero() {
			line += ", last OK " + st.LastOK.UTC().Format("2006-01-02 15:04 MST")
		}
		// A retry that later passed is not shown after the OK. A dropped
		// event stays, with its time: an event that the plugin accepted
		// without a post must not hide why a post was rejected.
		dropped := strings.HasPrefix(st.LastError, "rejected ") || strings.HasPrefix(st.LastError, "dropped ")
		if st.LastError != "" && (dropped || !st.LastErrorAt.Before(st.LastOK)) {
			// The sink's user writes nothing here, but clean it anyway: it
			// goes to a terminal.
			e := plugin.CleanReason(st.LastError)
			if r := []rune(e); len(r) > 100 {
				e = string(r[:99]) + "…"
			}
			line += "; last error " + st.LastErrorAt.UTC().Format("2006-01-02 15:04 MST") + ": " + e
		}
		if st.Dropped > 0 {
			line += fmt.Sprintf("; %d dropped", st.Dropped)
		}
		if lost > 0 {
			line += fmt.Sprintf("; %d events lost (the queue was full)", lost)
		}
		l = append(l, line)
	}
	return l
}
