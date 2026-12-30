//go:build linux

package sink

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/code6x/pullgate/internal/config"
)

// MaxQueue is the most events that wait for one sink. When the queue is
// full, a new event is lost: the count goes up, and the apply goes on.
const MaxQueue = 1000

// Dir is the events folder of an instance: root only (0700).
func Dir(stateDir string) string { return filepath.Join(stateDir, "events") }

// The files of the events folder.
const (
	seqFile     = "seq"         // the last sequence number
	kickFile    = "kick"        // written after each event; pullgate-deliver@NAME.path watches it
	lostFile    = "lost"        // in a sink's folder: the number of events lost to a full queue
	statusFile  = "status.json" // in a sink's folder: written by pullgate deliver
	lockFile    = "deliver.lock"
	alertedFile = "alerted" // in a sink's folder: the time of the last notice of its alert
)

// Emitter writes events to the queue of each sink. Root uses it while it
// holds the instance lock. It is fast and local: no plugin runs here, no
// network. A problem is logged and never fails the step.
type Emitter struct {
	Cfg *config.Instance
	Dir string // Dir(stateDir)
	UID uint32 // the owner of the folders: root (the test user in tests)
	Log *slog.Logger
	Now func() time.Time
}

func (q *Emitter) now() time.Time {
	if q.Now != nil {
		return q.Now()
	}
	return time.Now()
}

// On reports whether the instance has sinks.
func (q *Emitter) On() bool { return q != nil && len(q.Cfg.Sinks) > 0 }

// Emit writes the event name with data d to the queue of each sink.
func (q *Emitter) Emit(name string, d Data) {
	if !q.On() {
		return
	}
	if err := q.emit(name, d); err != nil {
		q.Log.Error("events: the event cannot be queued; the step goes on", "event", name, "err", err)
	}
}

func (q *Emitter) emit(name string, d Data) error {
	if err := ensureDir(q.Dir, q.UID); err != nil {
		return err
	}
	seq, err := q.nextSeq()
	if err != nil {
		return err
	}
	d.Event, d.Sequence = name, seq
	d.Instance = q.Cfg.Name
	d.Host = q.Cfg.Host
	d.Repo = repoOf(q.Cfg.Repo.URL)
	switch {
	case name == Applied && d.OldSHA == "":
		d.CDEvent = CDServiceDeployed
	case name == Applied:
		d.CDEvent = CDServiceUpgraded
	case name == RolledBack:
		d.CDEvent = CDServiceRolledBack
	}
	ev := Event{
		SpecVersion: "1.0", ID: NewID(), Source: Source(q.Cfg.Host, q.Cfg.Name),
		Type: TypeOf(name), Time: q.now().UTC(), DataContentType: "application/json", Data: d,
	}
	full, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	ev.Data.Summary = nil
	bare, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	var errs []error
	for _, s := range q.Cfg.Sinks {
		dir := filepath.Join(q.Dir, s.Name)
		if err := ensureDir(dir, q.UID); err != nil {
			errs = append(errs, err)
			continue
		}
		n, err := countEvents(dir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if n >= MaxQueue {
			lost := readCount(filepath.Join(dir, lostFile)) + 1
			q.Log.Warn("events: the queue of the sink is full; the event is lost", "sink", s.Name, "event", name, "lost", lost)
			if err := writeFile(dir, lostFile, []byte(strconv.FormatUint(lost, 10)+"\n")); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		b := bare
		if s.Summary {
			b = full
		}
		if err := writeFile(dir, eventName(seq), b); err != nil {
			errs = append(errs, err)
		}
	}
	if err := writeFile(q.Dir, kickFile, []byte(strconv.FormatUint(seq, 10)+"\n")); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// repoOf is the repo url for an event: never a path of the host (a local
// repo or file://), and never user info.
func repoOf(raw string) string {
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "file:") || !strings.Contains(raw, ":") {
		return ""
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil && strings.Contains(raw, "://"):
		return "" // not readable: it could hold a password
	case err != nil || u.User == nil:
		return raw // scp form (git@host:path), or no user info
	case u.Scheme == "ssh":
		u.User = url.User(u.User.Username()) // the user, never a password
	default:
		u.User = nil
	}
	return u.String()
}

func (q *Emitter) nextSeq() (uint64, error) {
	seq := readCount(filepath.Join(q.Dir, seqFile))
	// A missing or bad seq file: go on after the newest waiting event, so
	// the order holds and no file is written over.
	for _, s := range q.Cfg.Sinks {
		l, _ := events(filepath.Join(q.Dir, s.Name))
		if len(l) > 0 {
			if n, err := strconv.ParseUint(l[len(l)-1][:20], 10, 64); err == nil && n > seq {
				seq = n
			}
		}
	}
	seq++
	return seq, writeFile(q.Dir, seqFile, []byte(strconv.FormatUint(seq, 10)+"\n"))
}

func eventName(seq uint64) string { return fmt.Sprintf("%020d.json", seq) }

func isEventName(n string) bool {
	if len(n) != 25 || !strings.HasSuffix(n, ".json") {
		return false
	}
	_, err := strconv.ParseUint(n[:20], 10, 64)
	return err == nil
}

// events lists the queued events of a sink folder, oldest first.
func events(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var l []string
	for _, e := range ents {
		if e.Type().IsRegular() && isEventName(e.Name()) {
			l = append(l, e.Name())
		}
	}
	sort.Strings(l)
	return l, nil
}

func countEvents(dir string) (int, error) {
	l, err := events(dir)
	return len(l), err
}

// readCount reads a small number file; a missing or bad file is 0.
func readCount(p string) uint64 {
	b, err := readSmall(p, 64)
	if err != nil {
		return 0
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// ensureDir makes dir with mode 0700, owned by uid, and checks it: root
// sets the mode itself, as the apply unit has UMask=0022.
func ensureDir(dir string, uid uint32) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory. Fix: remove it; pullgate makes it again", dir)
	}
	if fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Uid != uid {
		return fmt.Errorf("%s is owned by uid %d, not by root. Fix: chown root %s", dir, st.Uid, dir)
	}
	return nil
}

// writeFile writes name in dir atomically: a temporary file, synced,
// mode 0600, renamed, and the folder synced.
func writeFile(dir, name string, b []byte) error {
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return err
	}
	d, err := os.Open(dir) //nolint:gosec // root's own events folder
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// readSmall reads a regular file of at most max bytes, without following
// a symlink.
func readSmall(p string, max int64) ([]byte, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // root's own events folder
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > max {
		return nil, fmt.Errorf("%s is not a regular file of at most %d bytes", p, max)
	}
	return io.ReadAll(io.LimitReader(f, max))
}
