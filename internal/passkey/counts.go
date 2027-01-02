package passkey

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
)

// CountsFile and CountsLock are the sign counts of the passkeys and
// their host-wide lock, in root's state folder (/var/lib/pullgate).
const (
	CountsFile = "approvers.json"
	CountsLock = "approvers.lock"
)

// Counts are the sign counts of the passkeys of one host. One credential
// may sign for several instances and for an update, so the counts are
// read, compared and written under one host-wide lock.
type Counts struct {
	Dir string // /var/lib/pullgate
}

type countsFile struct {
	Counts map[string]uint32 `json:"counts"`
}

// strictCounts reads the file strictly: one object, no other data, and
// every count a number (a null is not a zero).
func strictCounts(b []byte) (countsFile, error) {
	var raw struct {
		Counts map[string]*uint32 `json:"counts"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return countsFile{}, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return countsFile{}, errors.New("data after the object")
	}
	if len(raw.Counts) == 0 {
		return countsFile{}, errors.New("it holds no count")
	}
	f := countsFile{Counts: map[string]uint32{}}
	for k, v := range raw.Counts {
		if v == nil {
			return countsFile{}, errors.New("a count is null")
		}
		f.Counts[k] = *v
	}
	return f, nil
}

// ErrCount is the error of a sign count that did not grow: maybe a
// cloned key.
var ErrCount = errors.New("the sign count of the passkey did not grow (a cloned key?)")

// Use takes the lock, reads the stored count of the credential, and
// writes the new count, synced to the disk, before it returns. When the
// stored count or the new count is not zero, the new count must be
// higher; else it returns ErrCount and writes nothing. The count never
// moves back.
func (c Counts) Use(credID []byte, n uint32) error {
	unlock, err := lockCounts(filepath.Join(c.Dir, CountsLock))
	if err != nil {
		return fmt.Errorf("lock the sign counts %s: %w", filepath.Join(c.Dir, CountsLock), err)
	}
	defer unlock()
	path := filepath.Join(c.Dir, CountsFile)
	var f countsFile
	b, err := readCounts(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		f.Counts = map[string]uint32{}
	case err != nil:
		return fmt.Errorf("read the sign counts %s: %w. Fix: check the file as root", path, err)
	default:
		// pullgate never writes a file with no count, or a null.
		if f, err = strictCounts(b); err != nil {
			return fmt.Errorf("read the sign counts %s: %w. Fix: check the file as root; never remove or empty it, as it is what finds a cloned key", path, err)
		}
	}
	key := B64(credID)
	old := f.Counts[key]
	if (old != 0 || n != 0) && n <= old {
		return ErrCount
	}
	if n == old {
		return nil // both zero: a synced passkey; nothing to write
	}
	f.Counts[key] = n
	out, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return writeCounts(path, out)
}

// Count is the stored count of a credential, for doctor and tests.
func (c Counts) Count(credID []byte) (uint32, error) {
	b, err := readCounts(filepath.Join(c.Dir, CountsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	f, err := strictCounts(b)
	if err != nil {
		return 0, err
	}
	return f.Counts[B64(credID)], nil
}

// Check is root's whole check of a signed decision: the evidence, the
// signature over the challenge of the record and the action, with the
// credentials of the approver, and then the sign count, which is written
// and synced before it returns nil.
func Check(r Relying, creds []Credential, c Counts, record []byte, action string, evidence []byte) error {
	if r.RPID == "" {
		return errors.New("the host has no [signing] in listener.toml")
	}
	ev, err := ParseEvidence(evidence)
	if err != nil {
		return err
	}
	res, err := r.Verify(ev, Challenge(record, action), creds)
	if err != nil {
		return err
	}
	if err := c.Use(res.CredentialID, res.SignCount); err != nil {
		if errors.Is(err, ErrCount) {
			return fmt.Errorf("%w: credential %s, count %d", err, B64(res.CredentialID), res.SignCount)
		}
		return err
	}
	return nil
}
