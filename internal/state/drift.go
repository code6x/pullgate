package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"time"
)

// The results of a drift run (DESIGN.md section 25).
const (
	DriftNone   = "none"   // the drift command exited 0: the host matches
	DriftFound  = "drift"  // it exited 1: the host differs
	DriftFailed = "failed" // any other exit, a timeout or a signal
	// DriftStarted: a run started and has not ended. A run that was
	// stopped or killed keeps it, so it never reads as "none".
	DriftStarted = "started"
)

// Drift is the drift record, drift/last.json. Only pullgate drift writes
// it (DESIGN.md section 25).
type Drift struct {
	Version int `json:"version"`
	// RunAt is the start of the last drift run, by root's clock. At most
	// one run per DriftInterval.
	RunAt time.Time `json:"run_at,omitzero"`
	// Applied is the applied SHA that the last run checked.
	Applied string `json:"applied,omitempty"`
	// Result is DriftNone, DriftFound, DriftFailed, DriftStarted, or ""
	// (no run yet).
	Result string `json:"result,omitempty"`
	// Exit is the exit status of the last run; -1 for a timeout, a
	// signal or no start.
	Exit int `json:"exit"`
	// Hash is the SHA-256 of Text; Text is the cleaned end of the output.
	Hash string `json:"hash,omitempty"`
	Text string `json:"text,omitempty"`
	// FoundAt is when the drift with this Hash on this Applied SHA was
	// first found.
	FoundAt time.Time `json:"found_at,omitzero"`
	// SentHash and SentApplied are the drift of the last drift notice;
	// "" when none is out (or "drift is gone" was sent after it).
	SentHash    string    `json:"sent_hash,omitempty"`
	SentApplied string    `json:"sent_applied,omitempty"`
	SentAt      time.Time `json:"sent_at,omitzero"`
	// FailNote is the last notice of a failed drift command.
	FailNote time.Time `json:"fail_note,omitzero"`
	// Notices are the times of the notices of the last 24 hours, for
	// [limits] drift_notices_per_day.
	Notices []time.Time `json:"notices,omitempty"`
}

// maxDrift is the largest drift record that is read.
const maxDrift = 64 << 10

// DriftInterval is the least time between two drift runs, by root's clock.
const DriftInterval = 10 * time.Minute

// LoadDrift reads the drift record. A missing file is an empty record.
func (d Dir) LoadDrift() (*Drift, error) {
	b, err := readPrivateFile(d.DriftFile(), maxDrift)
	if errors.Is(err, fs.ErrNotExist) {
		return &Drift{Version: 1}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the drift record: %w", err)
	}
	r := &Drift{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(r); err != nil {
		return nil, fmt.Errorf("the drift record %s is broken: %w. Fix: remove the file; the next drift run makes it again", d.DriftFile(), err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("the drift record %s has more than one record in it. Fix: remove the file; the next drift run makes it again", d.DriftFile())
	}
	if r.Version != 1 {
		return nil, fmt.Errorf("the drift record %s has version %d, not 1. Fix: remove the file; the next drift run makes it again", d.DriftFile(), r.Version)
	}
	return r, nil
}

// SaveDrift writes the drift record atomically (root, 0600).
func (d Dir) SaveDrift(r *Drift) error {
	r.Version = 1
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(d.DriftFile(), append(b, '\n'), 0o600)
}

// ReadTime reads a time that WriteTime wrote to the file name of the
// state directory (root, 0600, not a link, at most 64 bytes).
func (d Dir) ReadTime(name string) (time.Time, error) {
	b, err := readPrivateFile(filepath.Join(d.Path, name), 64)
	if err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339Nano, strings.TrimSpace(string(b)))
}

// WriteTime writes t to the file name of the state directory, atomically
// (root, 0600).
func (d Dir) WriteTime(name string, t time.Time) error {
	return WriteFileAtomic(filepath.Join(d.Path, name), []byte(t.UTC().Format(time.RFC3339Nano)+"\n"), 0o600)
}
