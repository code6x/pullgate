// Package state keeps root's state of one instance: the applied SHA, the
// questions, the marks of SHAs, an apply in progress (DESIGN.md sections 9
// and 10). It also holds the lock and the pause file.
package state

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Marks of a SHA.
const (
	MarkAsked       = "asked"
	MarkExpired     = "expired"
	MarkSkipped     = "skipped"
	MarkCheckFailed = "check-failed"
	MarkRefused     = "refused"
	MarkFailed      = "failed"
	// MarkNothing: the check exited 3, "nothing to apply on this host"
	// (DESIGN.md section 7). The applied SHA stays as it is.
	MarkNothing = "nothing"
	// MarkNoFolder: the commit has no folder [repo] dir, after an apply
	// (DESIGN.md section 7). It is refused, with one notice.
	MarkNoFolder = "no-folder"
	// MarkPromoFailed: [promotion] removed a question (open or replaced), because the
	// environment from had a failure after the success (DESIGN.md section
	// 26). Only a newer commit is asked; --ask-again removes the mark,
	// and the rule decides again.
	MarkPromoFailed = "promotion-failed"
)

// Question is one question that root asked.
type Question struct {
	ID      int64     `json:"id"`
	Code    string    `json:"code"`
	SHA     string    `json:"sha"`
	Base    string    `json:"base"`
	Asked   time.Time `json:"asked"`
	Expires time.Time `json:"expires"`
	Open    bool      `json:"open"`
	Auto    bool      `json:"auto,omitempty"`
	// Outbox is the name of the outbox file of the question; the receipt
	// of the listener has the same name (DESIGN.md section 8).
	Outbox string `json:"outbox,omitempty"`
	// Delivery is what the receipt said: DeliverySent, DeliveryFailed, or
	// "" when root has no receipt yet.
	Delivery string `json:"delivery,omitempty"`
	// Warned is set when a run logged that no receipt came in time.
	Warned bool `json:"warned,omitempty"`
	// Reapply marks a question that applies the applied commit again,
	// after a drift (DESIGN.md section 25). It is the only question for
	// the applied SHA.
	Reapply bool `json:"reapply,omitempty"`

	// The rest of the question record (DESIGN.md section 30). Code is
	// its question_id and Base its old_sha. A question is removed at its
	// first valid decision, so the decision is used once.

	// Host is the host label and Instance the instance name.
	Host     string `json:"host,omitempty"`
	Instance string `json:"instance,omitempty"`
	// RepoSHA256 is the SHA-256 of the url of the repo, so a private url
	// never goes into a link.
	RepoSHA256 string `json:"repo_sha256,omitempty"`
	// Actions is what may be decided. Empty in a state of an older
	// pullgate: then apply and skip (QuestionActions).
	Actions []string `json:"actions,omitempty"`
	// TextSHA256 is the SHA-256 of the text of the question.
	TextSHA256 string `json:"text_sha256,omitempty"`
	// Channels are the channels that root sent the question to. Empty
	// in a state of an older pullgate: then the one channel of the host.
	Channels []string `json:"channels,omitempty"`
	// ViewSHA256 is only for the config instance: the hash of the host's
	// config that the question compared the commit with (DESIGN.md
	// section 38).
	ViewSHA256 string `json:"view_sha256,omitempty"`
}

// QuestionActions are the actions of a commit question and of a re-apply
// question.
var QuestionActions = []string{"apply", "skip"}

// Allows reports whether action is one of the actions of q.
func (q Question) Allows(action string) bool {
	acts := q.Actions
	if len(acts) == 0 {
		acts = QuestionActions
	}
	for _, a := range acts {
		if a == action {
			return true
		}
	}
	return false
}

// The values of Question.Delivery.
const (
	DeliverySent   = "sent"
	DeliveryFailed = "failed"
)

// Mark is what pullgate knows about one SHA.
type Mark struct {
	Mark  string    `json:"mark"`
	Tries int       `json:"tries,omitempty"`
	At    time.Time `json:"at"`
}

// The phases of an apply in progress (DESIGN.md section 10).
const (
	PhaseApply    = "apply"
	PhaseRollback = "rollback"
	// PhaseBoot: apply staged the change and exited 10; a reboot
	// finishes it, and health runs after the boot.
	PhaseBoot = "boot"
	// PhaseBootRollback: the same, for the apply of a rollback.
	PhaseBootRollback = "boot-rollback"
)

// InProgress is an apply or a rollback that started and has not ended.
// The fields after Started are set only in the phases boot and
// boot-rollback, and are absent from the file otherwise: an older
// pullgate refuses unknown fields, so it must never see them in a normal
// state.
type InProgress struct {
	Phase   string    `json:"phase"` // a Phase constant
	SHA     string    `json:"sha"`
	OldSHA  string    `json:"old_sha"`
	Started time.Time `json:"started"` // the start of the step (apply or rollback) whose GitHub deployment is open
	// Deployment links the events of this apply or rollback (DESIGN.md
	// section 28). Empty in a state of an older pullgate.
	Deployment string `json:"deployment,omitempty"`
	// BootID is the kernel's boot ID when the change was staged. Health
	// after the boot runs only when the boot ID differs.
	BootID string `json:"boot_id,omitempty"`
	// Staged is when apply exited 10.
	Staged time.Time `json:"staged,omitzero"`
	// Question is the question of the tap; the report after the boot
	// replies to it.
	Question int64 `json:"question,omitempty"`
	// Failure is the reason of the failed apply that the rollback of
	// phase boot-rollback answers, as one line.
	Failure string `json:"failure,omitempty"`
	// WaitNote is when the last notice "the host has not rebooted yet"
	// went out (at most one in BootWaitNotice).
	WaitNote time.Time `json:"wait_note,omitzero"`
}

// Booting reports whether the phase waits for a reboot.
func (ip *InProgress) Booting() bool {
	return ip != nil && (ip.Phase == PhaseBoot || ip.Phase == PhaseBootRollback)
}

// Broken is the state after an apply failed and its rollback failed too
// (DESIGN.md section 10). Only a successful fix forward, or root, ends it.
type Broken struct {
	Since  time.Time `json:"since"`
	SHA    string    `json:"sha"`     // the last commit that failed; a fix forward descends from it
	OldSHA string    `json:"old_sha"` // the applied commit that the failed rollback tried to restore
	Reason string    `json:"reason"`  // the last error, as plain text
}

// State is the content of state.json.
type State struct {
	Version    int              `json:"version"`
	Applied    string           `json:"applied"`
	AppliedAt  time.Time        `json:"applied_at"`
	Held       string           `json:"held,omitempty"`
	LastTip    string           `json:"last_tip,omitempty"`   // the tip that the run acted on; with [repo] dir, the acted-on SHA (DESIGN.md section 7)
	BranchTip  string           `json:"branch_tip,omitempty"` // with [repo] dir: the fetched branch tip, when it differs from LastTip
	TipSince   time.Time        `json:"tip_since,omitzero"`   // when root first saw LastTip as the tip ([limits] settle)
	Questions  []Question       `json:"questions"`
	Marks      map[string]*Mark `json:"marks"`
	InProgress *InProgress      `json:"in_progress,omitempty"`
	Broken     *Broken          `json:"broken,omitempty"`
	AskTimes   []time.Time      `json:"ask_times,omitempty"`
	LimitNote  time.Time        `json:"limit_note,omitempty"`
	CheckAt    time.Time        `json:"check_at,omitzero"`   // the last check request that was taken (DESIGN.md section 8)
	CheckNote  time.Time        `json:"check_note,omitzero"` // the last "too many check requests" reply
	StatusAt   time.Time        `json:"status_at,omitzero"`  // the last /status that was answered
	PauseNote  time.Time        `json:"pause_note,omitzero"` // the last reply to /pause
	DoctorAt   time.Time        `json:"doctor_at,omitzero"`  // the last /doctor that was answered
	ReapplyAt  time.Time        `json:"reapply_at,omitzero"` // the last re-apply request that was taken (DESIGN.md section 25)
	Promotion  *Promotion       `json:"promotion,omitempty"` // what the promotion rule found last (DESIGN.md section 26)
	NextID     int64            `json:"next_id"`
}

// Decision is the last decision on a question of the instance that root
// took: who decided, what and when. It holds the approver's name from
// listener.toml, never an ID of a channel. It is its own file,
// decision.json, not a field of state.json: an older pullgate refuses
// unknown fields of state.json, so a downgrade still reads the state.
type Decision struct {
	Action   string    `json:"action"`             // apply or skip
	SHA      string    `json:"sha"`                // the commit of the question
	Approver string    `json:"approver,omitempty"` // the name of the [[approver]]; empty for mode = "auto"
	Channel  string    `json:"channel,omitempty"`  // the channel of the decision; empty for mode = "auto"
	At       time.Time `json:"at"`
}

// Promotion is what the promotion rule found last, for SHA ([promotion],
// DESIGN.md section 26). It is only shown: each run checks again.
type Promotion struct {
	SHA    string    `json:"sha"`
	Status string    `json:"status"`
	Since  time.Time `json:"since,omitzero"`   // the first success of SHA in from
	At     time.Time `json:"at,omitzero"`      // the failure after Since, or when SHA was found promoted
	Reason string    `json:"reason,omitempty"` // why the sink gave no verdict, cleaned
}

// The statuses of a Promotion.
const (
	PromoWaitSuccess = "waiting-success" // no success of SHA in from yet
	PromoWaitAge     = "waiting-age"     // a success, younger than min_age
	PromoWaitFailure = "waiting-failure" // a failure or an error in from after the success
	PromoWaitSink    = "waiting-github"  // no verdict from the sink; the value of older versions
	PromoPromoted    = "promoted"
)

// MaxMarks is the most SHA marks kept; the oldest go first.
const MaxMarks = 500

// Open returns the open question, or nil.
func (s *State) Open() *Question {
	for i := range s.Questions {
		if s.Questions[i].Open {
			return &s.Questions[i]
		}
	}
	return nil
}

// FindCode returns the index of the question with code, or -1. The compare
// takes the same time for every question.
func (s *State) FindCode(code string) int {
	found := -1
	for i := range s.Questions {
		if subtle.ConstantTimeCompare([]byte(s.Questions[i].Code), []byte(code)) == 1 {
			found = i
		}
	}
	return found
}

// Remove removes the question at index i.
func (s *State) Remove(i int) Question {
	q := s.Questions[i]
	s.Questions = append(s.Questions[:i], s.Questions[i+1:]...)
	return q
}

// SetMark sets the mark of sha, and keeps the try count.
func (s *State) SetMark(sha, mark string, now time.Time) *Mark {
	if s.Marks == nil {
		s.Marks = map[string]*Mark{}
	}
	m := s.Marks[sha]
	if m == nil {
		m = &Mark{}
		s.Marks[sha] = m
	}
	m.Mark = mark
	m.At = now
	s.prune()
	return m
}

func (s *State) prune() {
	if len(s.Marks) <= MaxMarks {
		return
	}
	type kv struct {
		k string
		t time.Time
	}
	var all []kv
	for k, m := range s.Marks {
		all = append(all, kv{k, m.At})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].t.Before(all[j].t) })
	for _, e := range all[:len(all)-MaxMarks] {
		delete(s.Marks, e.k)
	}
}

// NewCode returns a random one-time code: 128 bits, 22 characters.
func NewCode() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Dir is the state directory of one instance.
type Dir struct {
	// Restore takes the lock of the updates also when a change of the
	// config was cut off: only for the one that ends it.
	Restore bool
	Path    string
}

func (d Dir) file(n string) string { return filepath.Join(d.Path, n) }

// StateFile is the path of state.json.
func (d Dir) StateFile() string { return d.file("state.json") }

// PauseFile is the path of the pause file.
func (d Dir) PauseFile() string { return d.file("paused") }

// DecisionFile is the record of the last decision (Decision).
func (d Dir) DecisionFile() string { return d.file("decision.json") }

// SaveDecision writes the record of the last decision atomically.
func (d Dir) SaveDecision(x Decision) error {
	b, err := json.Marshal(x)
	if err != nil {
		return err
	}
	return WriteFileAtomic(d.DecisionFile(), append(b, '\n'), 0o600)
}

// LastDecision reads the record of the last decision: nil when there is
// none yet.
func (d Dir) LastDecision() (*Decision, error) {
	b, err := readStateFile(d.DecisionFile())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the last decision: %w", err)
	}
	x := &Decision{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(x); err != nil {
		return nil, fmt.Errorf("the record %s is broken: %w. Fix: remove it; it only names the last decision", d.DecisionFile(), err)
	}
	return x, nil
}

// AutoFile is the path of the auto approval.
func (d Dir) AutoFile() string { return d.file("auto-approval") }

// Repo is the path of the bare clone.
func (d Dir) Repo() string { return d.file("repo.git") }

// DriftDir is the folder of the drift record (DESIGN.md section 25).
func (d Dir) DriftDir() string { return d.file("drift") }

// DriftFile is the drift record.
func (d Dir) DriftFile() string { return filepath.Join(d.DriftDir(), "last.json") }

// Trees is the directory of the trees.
func (d Dir) Trees() string { return d.file("trees") }

// Paused reports whether the pause file exists.
func (d Dir) Paused() bool {
	_, err := os.Lstat(d.PauseFile())
	return err == nil
}

// PauseTime is the time of the pause file: a /resume that is not newer does
// nothing. It is zero when there is no pause, and when its time is still to come:
// then the clock was set back, and the times say nothing.
func (d Dir) PauseTime() (time.Time, error) {
	fi, err := os.Lstat(d.PauseFile())
	if errors.Is(err, fs.ErrNotExist) || (err == nil && fi.ModTime().After(time.Now())) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("look at the pause file: %w. Fix: check the disk", err)
	}
	return fi.ModTime(), nil
}

// TouchPause makes a pause that is there as new as now: each /resume from before
// is older. Its text stays. A pause that is not a file (root can make a link) also
// stays: no /resume lifts it.
func (d Dir) TouchPause() error {
	fi, err := os.Lstat(d.PauseFile())
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !fi.Mode().IsRegular()) {
		return nil
	}
	if err != nil {
		return err
	}
	return stampPause(d.PauseFile())
}

// stampPause gives the file the exact time: the one that the system sets can be
// some milliseconds old, so older than a /resume from before.
func stampPause(path string) error {
	now := time.Now()
	return os.Chtimes(path, now, now)
}

// Pause writes the pause file with a reason.
func (d Dir) Pause(reason string) error {
	return WriteFileAtomic(d.PauseFile(), []byte(reason+"\n"), 0o644)
}

// ChannelPause starts the reason of a pause that came from /pause
// (code6x/pullgate#32). No other reason starts with it.
const ChannelPause = "paused from the channel at "

// TelegramPause is the start that older versions wrote for /pause. Only
// /resume and the check of the reason still read it (code6x/pullgate#239).
const TelegramPause = "paused from Telegram at "

// channelPauseRE is the whole first line of a pause from /pause, of this
// version or an older one.
var channelPauseRE = regexp.MustCompile(`^(?:` + regexp.QuoteMeta(ChannelPause) + `|` + regexp.QuoteMeta(TelegramPause) + `)[0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2} UTC$`)

func channelPauseFile(f *os.File, fi os.FileInfo) bool {
	if !fi.Mode().IsRegular() || fi.Size() > 100 {
		return false
	}
	b, err := io.ReadAll(io.LimitReader(f, 101))
	if err != nil {
		return false
	}
	return channelPauseRE.MatchString(strings.TrimSuffix(string(b), "\n")) && strings.Count(string(b), "\n") == 1
}

// Resume removes the pause file.
func (d Dir) Resume() error {
	err := os.Remove(d.PauseFile())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// ErrBusy means another process holds the lock.
var ErrBusy = errors.New("another pullgate process holds the lock of this instance")

// Load reads the state. A missing file is an empty state.
func (d Dir) Load() (*State, error) {
	b, err := readStateFile(d.StateFile())
	if errors.Is(err, fs.ErrNotExist) {
		return &State{Version: 1, Marks: map[string]*Mark{}, NextID: 1}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the state: %w", err)
	}
	s := &State{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(s); err != nil {
		return nil, fmt.Errorf("the state %s is broken: %w. Fix: check the host, then remove the file (pullgate starts again as on the first run)", d.StateFile(), err)
	}
	if s.Version != 1 {
		return nil, fmt.Errorf("the state %s has version %d, not 1", d.StateFile(), s.Version)
	}
	if s.Marks == nil {
		s.Marks = map[string]*Mark{}
	}
	return s, nil
}

// Save writes the state atomically and syncs it.
func (d Dir) Save(s *State) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(d.StateFile(), append(b, '\n'), 0o600)
}

// WriteFileAtomic writes a file in a directory that only root can write:
// a temporary file, sync, rename, sync of the directory.
func WriteFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := createStateTemp(dir)
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := replaceStateFile(tmp, path); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
