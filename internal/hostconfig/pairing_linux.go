package hostconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/state"
)

// PairingTTL is how long a pairing is good for its commit.
const PairingTTL = 24 * time.Hour

// Pairing says that root saw a one-time code from the account ID on a
// channel of this host, for one commit.
type Pairing struct {
	Commit  string    `json:"commit"`
	Channel string    `json:"channel"`
	ID      string    `json:"id"`
	At      time.Time `json:"at"`
}

// dir is the folder of the journal and the pairings. No instance has a
// name with a _ at its start.
func (h Host) dir() string { return filepath.Join(h.State, "_config") }

func (h Host) ensureDir() error {
	if err := os.Mkdir(h.dir(), 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("make %s: %w", h.dir(), err)
	}
	// Each time: who made it may have stopped before this. Else a power loss
	// could take the folder away with the journal in it.
	return h.syncDir(h.State)
}

func (h Host) pairingFile() string { return filepath.Join(h.dir(), "paired.json") }

// LoadPairings are the pairings that are still good.
func LoadPairings(h Host) ([]Pairing, error) {
	p := h.pairingFile()
	if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err := config.CheckConfigFile(p, h.UID); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p) //nolint:gosec // checked just above
	if err != nil {
		return nil, err
	}
	var all []Pairing
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, fmt.Errorf("%s: %w. Fix: remove the file and pair again", p, err)
	}
	return slices.DeleteFunc(all, func(x Pairing) bool { return x.At.After(h.Now) || h.Now.Sub(x.At) > PairingTTL }), nil
}

// SavePairing adds one, and drops those that are too old. The caller holds
// the lock of the updates.
func SavePairing(h Host, x Pairing) error {
	all, err := LoadPairings(h)
	if err != nil {
		return err
	}
	if err := h.ensureDir(); err != nil {
		return err
	}
	b, err := json.Marshal(append(all, x))
	if err != nil {
		return err
	}
	return state.WriteFileAtomic(h.pairingFile(), b, 0o600)
}
