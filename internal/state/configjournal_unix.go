//go:build unix

package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// UpdateLock is the folder of the lock that everybody takes who writes the
// config or the units of the host.
const UpdateLock = "_update"

// UpdateRun is the folder of the lock that pullgate update holds as long as
// it runs, also while it waits for the network without UpdateLock. Whoever
// needs both takes UpdateRun first.
const UpdateRun = "_update/run"

// ConfigJournalFile is the journal of a change of the host's config
// (DESIGN.md section 38): it is there while the change is not done.
func ConfigJournalFile(stateDir string) string {
	return filepath.Join(stateDir, "_config", "journal.json")
}

// ConfigCutOff is the error of a change of the config instance name that was
// cut off: its journal is there, and nothing of it is alive.
func ConfigCutOff(name string) error {
	if name == "" {
		name = "NAME"
	}
	return fmt.Errorf("a change of the config of this host was cut off, and its old files are not back yet. Fix: run systemctl start pullgate-apply@%s.service, which puts them back, then run this again", name)
}

// ConfigJournal is the name of the config instance whose change is not
// done; "" when there is none.
func ConfigJournal(stateDir string) (string, error) {
	p := ConfigJournalFile(stateDir)
	b, err := os.ReadFile(p) //nolint:gosec // in root's state folder
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var j struct {
		Instance string `json:"instance"`
	}
	if err := json.Unmarshal(b, &j); err != nil || j.Instance == "" {
		return "", fmt.Errorf("%s cannot be read. Fix: compare %s with the last good commit by hand, then remove this file", p, "/etc/pullgate")
	}
	return j.Instance, nil
}
