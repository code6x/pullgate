package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// HostDirName is the folder of the host check in the state folder
// (DESIGN.md section 32): /var/lib/pullgate/_host. No instance can have
// this name.
const HostDirName = "_host"

// The results of a host check run.
const (
	HostStarted  = "started"
	HostOK       = "ok"
	HostProblems = "problems"
	HostFailed   = "failed"
)

// HostCheck is the record of the host check (DESIGN.md section 32):
// _host/host-check.json, root, 0600.
type HostCheck struct {
	Version int       `json:"version"`
	RunAt   time.Time `json:"run_at"`
	// BootID is the kernel's boot ID of the last run: a new one means a
	// boot since then, so the next timer run is the run after the boot.
	BootID string `json:"boot_id,omitempty"`
	// Trigger is "timer", "boot" or "apply NAME".
	Trigger string `json:"trigger,omitempty"`
	Result  string `json:"result,omitempty"`
	Exit    int    `json:"exit"`
	// Cuts is how many runs in a row were cut before this one: each had no
	// result.
	Cuts     int `json:"cuts,omitempty"`
	Problems int `json:"problems,omitempty"`
	// Text is the cleaned output of the last run.
	Text string `json:"text,omitempty"`
	// Key is "" for OK, "problems:SHA-256" of the text, or "failed".
	Key string `json:"key,omitempty"`
	// Since is when Key was first found.
	Since time.Time `json:"since,omitempty"`
	// SentKey is the key that the owner saw last: in a notice, or in the
	// message of an apply.
	// SentAt is when the notice was sent, or the time of the run that the
	// message of the apply showed.
	SentKey string      `json:"sent_key,omitempty"`
	SentAt  time.Time   `json:"sent_at,omitempty"`
	Notices []time.Time `json:"notices,omitempty"`
	// Ping is what the last run did with the heartbeat: "ok", "fail",
	// "none" or a short fixed reason. It never holds the URL.
	Ping   string    `json:"ping,omitempty"`
	PingAt time.Time `json:"ping_at,omitempty"`
}

// maxHostCheck is the largest host check record that is read.
const maxHostCheck = 64 << 10

// HostCheckFile is the record of the host check in d (the _host folder).
func (d Dir) HostCheckFile() string { return filepath.Join(d.Path, "host-check.json") }

// LoadHostCheck reads the host check record of d. A missing file is an
// empty record.
func (d Dir) LoadHostCheck() (*HostCheck, error) {
	b, err := readPrivateFile(d.HostCheckFile(), maxHostCheck)
	if errors.Is(err, fs.ErrNotExist) {
		return &HostCheck{Version: 1}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the host check record: %w", err)
	}
	r := &HostCheck{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(r); err != nil {
		return nil, fmt.Errorf("the host check record %s is broken: %w. Fix: remove the file; the next host check run makes it again", d.HostCheckFile(), err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("the host check record %s has more than one record in it. Fix: remove the file; the next host check run makes it again", d.HostCheckFile())
	}
	if r.Version != 1 {
		return nil, fmt.Errorf("the host check record %s has version %d, not 1. Fix: remove the file; the next host check run makes it again", d.HostCheckFile(), r.Version)
	}
	return r, nil
}

// SaveHostCheck writes the host check record atomically (root, 0600).
func (d Dir) SaveHostCheck(r *HostCheck) error {
	r.Version = 1
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(d.HostCheckFile(), append(b, '\n'), 0o600)
}

// HostApply is the result of the host check after one apply (DESIGN.md
// section 32): _host/apply-NAME.json, root, 0600. The apply writes an ID
// to _host/apply-NAME.id before it starts the unit; the run writes this
// file with that ID. So the apply never takes the result of another run,
// also when the shared record was replaced meanwhile.
type HostApply struct {
	Version int        `json:"version"`
	ID      string     `json:"id"`
	Check   *HostCheck `json:"check"`
}

func (d Dir) hostApplyID(name string) string {
	return filepath.Join(d.Path, "apply-"+name+".id")
}

func (d Dir) hostApplyFile(name string) string {
	return filepath.Join(d.Path, "apply-"+name+".json")
}

// AskHostApply writes a new ID for the next run after an apply of the
// instance name. The caller holds the lock of the instance.
func (d Dir) AskHostApply(name string) (string, error) {
	id, err := NewCode()
	if err != nil {
		return "", err
	}
	return id, WriteFileAtomic(d.hostApplyID(name), []byte(id+"\n"), 0o600)
}

// HostApplyID is the ID that the last apply of name waits for, or "" when
// none waits.
func (d Dir) HostApplyID(name string) (string, error) {
	b, err := readPrivateFile(d.hostApplyID(name), 256)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the ID of the apply: %w", err)
	}
	return string(bytes.TrimSpace(b)), nil
}

// SaveHostApply writes the result r of the run for the apply id of name.
func (d Dir) SaveHostApply(name, id string, r *HostCheck) error {
	b, err := json.MarshalIndent(HostApply{Version: 1, ID: id, Check: r}, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(d.hostApplyFile(name), append(b, '\n'), 0o600)
}

// LoadHostApply is the result of the run for the apply id of name. A
// missing file, or the result of another apply, is an error.
func (d Dir) LoadHostApply(name, id string) (*HostCheck, error) {
	b, err := readPrivateFile(d.hostApplyFile(name), maxHostCheck)
	if err != nil {
		return nil, fmt.Errorf("read the result after the apply: %w", err)
	}
	r := &HostApply{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(r); err != nil {
		return nil, fmt.Errorf("the result after the apply %s is broken: %w", d.hostApplyFile(name), err)
	}
	if r.Version != 1 || r.Check == nil || id == "" || r.ID != id {
		return nil, fmt.Errorf("%s holds the result of another apply", d.hostApplyFile(name))
	}
	return r.Check, nil
}

// DropHostApply removes both files of name: no apply of it waits. The ID
// goes first: a run that writes its result meanwhile then sees that the ID
// is gone, and removes the result itself.
func (d Dir) DropHostApply(name string) error {
	return errors.Join(removeFile(d.hostApplyID(name)), d.DropHostApplyResult(name))
}

// DropHostApplyResult removes the result of name, not its ID.
func (d Dir) DropHostApplyResult(name string) error {
	return removeFile(d.hostApplyFile(name))
}

func removeFile(p string) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
