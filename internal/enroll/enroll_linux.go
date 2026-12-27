// Package enroll is "pullgate approver add" (DESIGN.md section 30,
// "Enrollment of a passkey"): root makes a registration link with a fresh
// challenge, checks the result that the owner pastes back, and appends
// the passkey to listener.toml. A channel never takes part.
package enroll

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/owned"
	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/state"
)

// Add is one "pullgate approver add NAME --channel CHANNEL --id ID".
type Add struct {
	Path     string // /etc/pullgate/listener.toml
	StateDir string // /var/lib/pullgate: the lock of the updates and the baseline of bootstrap
	Host     string // the host label, shown on the passkey
	Name     string
	Channel  string
	ID       string
	UID      uint32 // root: must own listener.toml
	In       io.Reader
	Out      io.Writer
	Still    Still
}

// Still is asked under the lock of the updates, before the first write. An
// error is a no: an update replaced this program, and the old version may know
// other keys and rules than the new one. nil is not asked (tests).
type Still func() error

// maxPaste is the longest text that the owner may paste.
const maxPaste = 16 << 10

// Run makes the link, reads the result, checks it, and writes the
// passkey. Nothing is written on any error.
func (a *Add) Run() error {
	// The bytes are read before and after the loader: the file that was
	// checked is exactly the one that the final write compares with.
	loaded, err := os.ReadFile(a.Path)
	if err != nil {
		return err
	}
	l, err := config.LoadListenerForUpdate(a.Path, a.UID)
	if err != nil {
		return err
	}
	if again, err := os.ReadFile(a.Path); err != nil || !bytes.Equal(again, loaded) {
		return fmt.Errorf("%s changed while it was read. Fix: run this command again", a.Path)
	}
	if l.Signing == nil {
		return fmt.Errorf("%s: there is no [signing]. Fix: add [signing] with rp_id, origin and page (README, section \"Signed approvals\"), then run this again", a.Path)
	}
	var ap *config.Approver
	for i := range l.Approvers {
		if l.Approvers[i].Name == a.Name && l.Approvers[i].Channel == a.Channel {
			ap = &l.Approvers[i]
		}
	}
	switch {
	case ap == nil:
		return fmt.Errorf("%s: there is no [[approver]] with name %q on the channel %q. Fix: add the [[approver]] first, or check the name and --channel", a.Path, a.Name, a.Channel)
	case ap.ID != a.ID:
		return fmt.Errorf("%s: the [[approver]] %s on the channel %s has another id than --id %s. Fix: give the id of that [[approver]]", a.Path, a.Name, a.Channel, a.ID)
	}
	req, challenge, err := passkey.NewRegistration(l.Signing.RPID, a.Name, a.Channel, a.Host)
	if err != nil {
		return err
	}
	rb, err := json.Marshal(req)
	if err != nil {
		return err
	}
	link := l.Signing.Page + "#reg=" + base64.RawURLEncoding.EncodeToString(rb)
	_, _ = fmt.Fprintf(a.Out, "Open this link on the device that keeps the passkey of %s, and make the passkey there:\n\n%s\n\nThen paste here the whole text that the page shows (it starts with %s), and press Enter:\n", a.Name, link, passkey.RegistrationPrefix)
	line, err := bufio.NewReaderSize(io.LimitReader(a.In, maxPaste), maxPaste).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read the pasted text: %w", err)
	}
	reg, err := passkey.ParseRegistration(line)
	if err != nil {
		return err
	}
	cred, err := l.Signing.Relying().VerifyRegistration(reg, challenge)
	if err != nil {
		return fmt.Errorf("the passkey is refused: %w. Nothing was written. Fix: run this command again, and use its new link", err)
	}
	id := passkey.B64(cred.ID)
	for _, p := range l.Passkeys {
		if p.CredentialID == id {
			return fmt.Errorf("%s: this passkey is enrolled already (approver %s, channel %s). Nothing was written", a.Path, p.Approver, p.Channel)
		}
	}
	pub, err := cred.PublicKeyText()
	if err != nil {
		return err
	}
	block := "\n# Enrolled by pullgate approver add. Fingerprint " + cred.Fingerprint() + ".\n" +
		"[[passkey]]\napprover = " + strconv.Quote(a.Name) + "\nchannel = " + strconv.Quote(a.Channel) +
		"\ncredential_id = " + strconv.Quote(id) + "\nalg = " + strconv.Quote(cred.Alg) +
		"\npublic_key = " + strconv.Quote(pub) + "\n"
	if err := a.withLock(func() error {
		if a.StateDir != "" && cred.SignCount > 0 {
			// The count of the registration: the first signature must
			// be higher.
			if err := (passkey.Counts{Dir: a.StateDir}).Use(cred.ID, cred.SignCount); err != nil {
				return fmt.Errorf("store the sign count of the passkey: %w. Nothing was written", err)
			}
		}
		return a.appendChecked(loaded, block)
	}); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(a.Out, "Enrolled a passkey of %s on the channel %s:\n  credential ID: %s\n  algorithm:     %s\n  fingerprint:   %s\nTo revoke it, remove its [[passkey]] from %s.\n", a.Name, a.Channel, id, cred.Alg, cred.Fingerprint(), a.Path)
	return nil
}

// appendChecked writes listener.toml with the block at its end: a new
// file in the same folder, with the same owner and mode, checked by the
// loader, then renamed over the old one. The owner's text and comments
// stay as they are.
//
// The file must be the one that was loaded at the start: else another
// tool (bootstrap, an update) wrote it while the owner made the passkey,
// and nothing is written. When bootstrap recorded the file, its baseline
// is moved to the new file, so a later bootstrap --add does not see
// drift; a baseline that did not match before stays as it was.
func (a *Add) appendChecked(loaded []byte, block string) error {
	text := string(loaded)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return writeChecked(a.Path, a.StateDir, a.UID, loaded, text+block, nil)
}

// writeChecked replaces listener.toml at path with text: a new file in
// the same folder, with the same owner and mode, checked by the loader,
// then renamed over the old one. The file must still be loaded, the one
// that was loaded at the start, and the baseline of bootstrap moves with
// it (see appendChecked). verify, when set, checks the new file as the
// loader read it, before it replaces the old one.
func writeChecked(path, stateDir string, uid uint32, loaded []byte, text string, verify func(*config.Listener) error) error {
	old, err := os.ReadFile(path) //nolint:gosec // listener.toml, given by root
	if err != nil {
		return err
	}
	if !bytes.Equal(old, loaded) {
		return fmt.Errorf("%s changed while this command ran, so nothing was written. Fix: run this command again", path)
	}
	var entries map[string]string
	if stateDir != "" {
		if entries, err = owned.Load(stateDir, uid); err != nil {
			return err
		}
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".listener-*.toml")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if _, err := f.WriteString(text); err != nil {
		_ = f.Close()
		return err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		if err := f.Chown(int(st.Uid), int(st.Gid)); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := f.Chmod(fi.Mode().Perm()); err != nil {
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
	nl, err := config.LoadListenerForUpdate(tmp, uid)
	if err != nil {
		return fmt.Errorf("the new %s would not load, so nothing was written: %w", path, err)
	}
	nl.Path = path // errors name the real file, not the temporary one
	if verify != nil {
		if err := verify(nl); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if want, ok := entries["listener.toml"]; ok {
		if got, err := owned.ListenerHashes(old); err == nil && slices.Contains(got, want) {
			h, err := owned.ListenerHash([]byte(text))
			if err != nil {
				return err
			}
			entries["listener.toml"] = h
			if err := owned.Save(stateDir, entries); err != nil {
				return fmt.Errorf("%s is written, and the baseline of bootstrap is not: %w. Fix: run pullgate doctor", path, err)
			}
		}
	}
	d, err := os.Open(dir) //nolint:gosec // the folder of listener.toml, given by root
	if err != nil {
		return fmt.Errorf("sync %s: %w. Fix: run pullgate doctor; the change may not be written", dir, err)
	}
	serr := d.Sync()
	_ = d.Close()
	if serr != nil {
		return fmt.Errorf("sync %s: %w. Fix: run pullgate doctor; the change may not be written", dir, serr)
	}
	return nil
}

// withLock runs fn while it holds _update/lock, the lock that pullgate
// update and bootstrap take around their writes to listener.toml.
func (a *Add) withLock(fn func() error) error { return withLock(a.StateDir, a.Still, fn) }

func withLock(stateDir string, still Still, fn func() error) error {
	if stateDir == "" {
		return fn()
	}
	d := filepath.Join(stateDir, "_update")
	if err := os.Mkdir(d, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("make %s: %w", d, err)
	}
	f, err := state.Dir{Path: d}.Lock(true)
	if err != nil {
		return fmt.Errorf("take the lock %s/lock: %w. Fix: wait for pullgate update or bootstrap to end, then run this again", d, err)
	}
	defer func() { _ = f.Close() }()
	if still != nil {
		if err := still(); err != nil {
			return err
		}
	}
	return fn()
}
