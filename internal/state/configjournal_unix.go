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

// ConfigJournalFile is the journal of a change of the host's config
// (DESIGN.md section 38): it is there while the change is not done.
func ConfigJournalFile(stateDir string) string {
	return filepath.Join(stateDir, "_config", "journal.json")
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
