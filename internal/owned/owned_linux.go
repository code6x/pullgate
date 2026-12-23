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
	"strconv"
	"syscall"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/config"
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
// [updates], [host_check], [reboot] and [add] tables: the owner may edit
// them by hand (DESIGN.md sections 15, 32, 33 and 34), so they are not
// drift. Doctor
// checks their values instead.
func ListenerHash(data []byte) (string, error) {
	t, err := ListenerText(data)
	if err != nil {
		return "", err
	}
	return Hash([]byte(t)), nil
}

// ListenerText is the text that ListenerHash hashes: every setting of
// listener.toml that the baseline covers, as TOML.
func ListenerText(data []byte) (string, error) {
	var t map[string]any
	if _, err := toml.Decode(string(data), &t); err != nil {
		return "", errors.New("not valid TOML")
	}
	delete(t, "updates")
	delete(t, "host_check")
	delete(t, "reboot")
	delete(t, "add")
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(t); err != nil {
		return "", err
	}
	return b.String(), nil
}

// ListenerHashes are the hashes that match listener.toml: ListenerHash,
// and for the new form that bootstrap and pullgate doctor write for one
// Telegram channel and the owner, also the hash of the old keys
// owner_id, chat_id, api_url and token_file that it replaces (DESIGN.md
// section 30). So the owner's move to the new form is not drift of a
// baseline that bootstrap recorded before; another ID still is.
func ListenerHashes(data []byte) ([]string, error) {
	h, err := ListenerHash(data)
	if err != nil {
		return nil, err
	}
	var t map[string]any
	if _, err := toml.Decode(string(data), &t); err != nil {
		return nil, errors.New("not valid TOML")
	}
	delete(t, "updates")
	delete(t, "host_check")
	delete(t, "reboot")
	delete(t, "add")
	if !oldForm(t) {
		return []string{h}, nil
	}
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(t); err != nil {
		return nil, err
	}
	return []string{h, Hash(b.Bytes())}, nil
}

// oldForm turns one channel-telegram [[channel]] named telegram and one
// [[approver]] owner with update = true into the old keys. It returns
// false, and t may be changed, when t is not exactly that.
func oldForm(t map[string]any) bool {
	chs, ok1 := t["channel"].([]map[string]any)
	aps, ok2 := t["approver"].([]map[string]any)
	if !ok1 || !ok2 || len(chs) != 1 || len(aps) != 1 {
		return false
	}
	ch, ap := chs[0], aps[0]
	settings, _ := ch["settings"].(map[string]any)
	chat, okChat := settings["chat_id"].(int64)
	id, _ := ap["id"].(string)
	owner, err := strconv.ParseInt(id, 10, 64)
	if ch["name"] != config.LegacyChannel || ch["plugin"] != config.ChannelTelegram || !okChat || err != nil || owner <= 0 ||
		strconv.FormatInt(owner, 10) != id || ap["name"] != config.LegacyApprover || ap["channel"] != config.LegacyChannel || ap["update"] != true || !ownerKeys(ap) {
		return false
	}
	for k := range ch {
		if k != "name" && k != "plugin" && k != "settings" && k != "secret_file" {
			return false
		}
	}
	for k := range settings {
		if k != "chat_id" && k != "api_url" {
			return false
		}
	}
	delete(t, "channel")
	delete(t, "approver")
	t["owner_id"], t["chat_id"] = owner, chat
	if u, ok := settings["api_url"].(string); ok {
		t["api_url"] = u
	}
	if f, ok := ch["secret_file"].(string); ok {
		t["token_file"] = f
	}
	return true
}

// ownerKeys: the approver of the old keys has name, channel, id and
// update = true, and, as the new form writes it since /reboot (DESIGN.md
// section 33), reboot = true.
func ownerKeys(ap map[string]any) bool {
	if r, ok := ap["reboot"]; ok {
		return r == true && len(ap) == 5
	}
	return len(ap) == 4
}

// ListenerFileHashes is ListenerHashes of a file, read as FileHash reads.
func ListenerFileHashes(path string, uid uint32) ([]string, error) {
	data, err := read(path, uid, false)
	if err != nil {
		return nil, err
	}
	return ListenerHashes(data)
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
