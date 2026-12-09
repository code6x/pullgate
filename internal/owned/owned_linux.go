// Package owned stores bootstrap's baseline for the parts of config it writes.
package owned

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/state"
)

const Filename = "bootstrap-owned.json"
const maxBytes = 4 << 20

// Hash represents file contents without retaining them in the baseline.
func Hash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// FileHash reads only a regular, protected file of the expected owner.
func FileHash(path string, uid uint32) (string, error) {
	data, err := read(path, uid, false)
	if err != nil {
		return "", err
	}
	return Hash(data), nil
}

// ListenerHash hashes listener.toml without its comments and without the
// [updates] and [host_check] tables: the owner may edit them by hand
// (DESIGN.md sections 15 and 32), so they are not drift. Doctor checks
// their values instead.
func ListenerHash(data []byte) (string, error) {
	var t map[string]any
	if _, err := toml.Decode(string(data), &t); err != nil {
		return "", errors.New("not valid TOML")
	}
	delete(t, "updates")
	delete(t, "host_check")
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(t); err != nil {
		return "", err
	}
	return Hash(b.Bytes()), nil
}

// ListenerFileHash is FileHash for listener.toml (see ListenerHash).
func ListenerFileHash(path string, uid uint32) (string, error) {
	data, err := read(path, uid, false)
	if err != nil {
		return "", err
	}
	return ListenerHash(data)
}

func read(path string, uid uint32, private bool) ([]byte, error) {
	dir := filepath.Dir(path)
	if err := safedir.CheckParents(dir, uid); err != nil {
		// A missing directory means no file yet (before the first run).
		if _, serr := os.Lstat(dir); errors.Is(serr, os.ErrNotExist) {
			return nil, serr
		}
		return nil, errors.New("unsafe parent directory")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // protected parent and the file is checked below
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uid || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o022 != 0 ||
		(private && fi.Mode().Perm() != 0o600) {
		return nil, errors.New("unsafe owner, mode or file type")
	}
	if fi.Size() > maxBytes {
		return nil, errors.New("file too large")
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if len(b) > maxBytes {
		return nil, errors.New("file too large")
	}
	return b, err
}

// Load reads the baseline. A missing file is normal on older installs.
func Load(dir string, uid uint32) (map[string]string, error) {
	path := filepath.Join(dir, Filename)
	entries := make(map[string]string)
	b, err := read(path, uid, true)
	if errors.Is(err, os.ErrNotExist) {
		return entries, nil
	}
	if err != nil || json.Unmarshal(b, &entries) != nil || entries == nil {
		return nil, fmt.Errorf("%s cannot be read safely. Fix: check its owner and mode (root, 0600), or move the damaged file aside and run pullgate bootstrap again", path)
	}
	return entries, nil
}

// Save replaces the baseline atomically. The caller holds the update lock
// from before Load until after Save.
func Save(dir string, entries map[string]string) error {
	path := filepath.Join(dir, Filename)
	b, err := json.Marshal(entries)
	if err != nil || len(b) > maxBytes {
		return fmt.Errorf("%s: could not encode the baseline. Fix: check the size of the bootstrap baseline", path)
	}
	if err := state.WriteFileAtomic(path, b, 0o600); err != nil {
		return fmt.Errorf("%w. Fix: check the state directory and free disk space, then run pullgate bootstrap again", err)
	}
	return nil
}
