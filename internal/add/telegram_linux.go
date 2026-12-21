//go:build linux

package add

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/spool"
)

// TelegramDirName is the folder of the requests from the chat in root's
// state folder: /var/lib/pullgate/_add/telegram. Only root writes it.
const TelegramDirName = "telegram"

// TelegramLine starts the question of a request from the chat.
const TelegramLine = "⚠ asked from Telegram"

// telegramOff is the notice when a /add with fields reaches root, but
// root's config has the opt-in off.
const telegramOff = "❌ Not taken: an /add with fields, but <code>[add] telegram</code> is off in listener.toml. Nothing was added. Root writes a request in <code>/etc/pullgate/add/NAME.toml</code>, or turns the opt-in on (DESIGN.md section 34)."

// TelegramDir is the folder of the requests from the chat.
func (a *Adder) TelegramDir() string { return filepath.Join(a.Dir(), TelegramDirName) }

// FromTelegram reports whether path is a request from the chat: a file in
// TelegramDir.
func (a *Adder) FromTelegram(path string) bool {
	return filepath.Dir(path) == a.TelegramDir()
}

// telegramNotAllowed says why a request from the chat is not allowed
// now, or "": [add] telegram must be on, and telegram_allow must list the
// project of the recipe with the signer workflow of the request.
func (a *Adder) telegramNotAllowed(r *Request) string {
	if a.noConfig || a.Cfg == nil || !a.Cfg.Add.Telegram {
		return "the request came from the chat, and [add] telegram is off in listener.toml"
	}
	src, err := recipe.ParseURL(r.Recipe)
	if err != nil {
		return err.Error()
	}
	if !a.Cfg.Add.TelegramAllows(src.Slug(), r.SignerWorkflow) {
		return "the request came from the chat, and [add] telegram_allow in listener.toml does not list the project " + src.Slug() + " with the signer workflow " + r.SignerWorkflow + ". Fix: root adds it there, or writes the request as a file"
	}
	return ""
}

// takeTelegram takes the requests of /add with fields of every channel
// (the opt-in [add] telegram). Each one is checked as a request file is
// (the same parser, size and rules), and only from an approver of that
// channel with update = true, for a project in telegram_allow. A request
// that passes is written as root's file TelegramDir/NAME.toml, and its
// path is returned, with the name of its approver. A refused one is
// removed with a notice: nothing of it is kept.
func (a *Adder) takeTelegram(st *State) (string, []string, error) {
	first := ""
	var by []string
	for _, c := range a.Channels {
		ar, err := c.Spool.TakeAddRequest(c.Owners.ListenerUID)
		if err != nil {
			a.Log.Warn("a bad /add with fields, removed", "channel", c.Name, "err", err)
			a.notice("❌ Not taken: an /add with fields could not be read: " + message.Reason(err.Error()) + ". Nothing was added.")
			continue
		}
		if ar == nil {
			continue
		}
		p, who, why := a.takeOneTelegram(st, c.Name, ar, first != "")
		if why != "" {
			a.Log.Warn("an /add with fields refused", "channel", c.Name, "reason", why)
			if why == telegramOff {
				a.notice(why)
			} else {
				a.notice("❌ Not taken: an /add with fields: " + message.Reason(why) + "\nNothing was added.")
			}
			continue
		}
		a.Log.Info("an /add with fields taken", "channel", c.Name, "approver", who, "request", p)
		first, by = p, []string{who}
	}
	return first, by, nil
}

// takeOneTelegram checks one request from the chat and writes it. It
// returns the path and the approver, or why it is refused.
func (a *Adder) takeOneTelegram(st *State, ch string, ar *spool.AddRequest, another bool) (string, string, string) {
	if a.noConfig || a.Cfg == nil || !a.Cfg.Add.Telegram {
		return "", "", telegramOff
	}
	if why := a.allow(ch, spool.CommandAdd, ar.Approver); why != "" {
		return "", "", why
	}
	who, _ := a.Cfg.UpdateApprover(ch, ar.Approver)
	if another {
		return "", "", "another /add with fields came in the same moment; send this one again later"
	}
	if q := st.Question; q != nil {
		return "", "", "an add question is open already. Answer it, or wait until it expires at " + clock(q.Expires) + ", then send this one again"
	}
	if d := a.now().Sub(st.LookAt); d < LookGap && d > -LookGap {
		return "", "", "a look for add requests ran less than a minute ago; send this one again in a minute"
	}
	r, err := Parse("the /add message", []byte(ar.Request))
	if err != nil {
		return "", "", err.Error()
	}
	if why := a.telegramNotAllowed(r); why != "" {
		return "", "", why
	}
	if _, err := os.Lstat(filepath.Join(a.RequestDir(), r.Name+Suffix)); !errors.Is(err, fs.ErrNotExist) {
		return "", "", "a request file of root names " + r.Name + " already: " + filepath.Join(a.RequestDir(), r.Name+Suffix)
	}
	if why := a.taken(r); why != "" {
		return "", "", why
	}
	p, err := a.writeTelegram(r.Name, []byte(ar.Request))
	if err != nil {
		return "", "", "root could not save it: " + err.Error()
	}
	// A new request from the chat is asked, also after a skipped or
	// failed one of the same name.
	delete(st.Skipped, r.Name)
	delete(st.Failed, r.Name)
	delete(st.Done, r.Name)
	return p, who.Name, ""
}

// writeTelegram writes the request from the chat as root's file
// TelegramDir/NAME.toml (0600), through a temporary file and a rename.
func (a *Adder) writeTelegram(name string, b []byte) (string, error) {
	dir := a.TelegramDir()
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%s is not a directory. Fix: remove it as root", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".new-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	p := filepath.Join(dir, name+Suffix)
	if err := os.Rename(tmp.Name(), p); err != nil {
		return "", err
	}
	return p, nil
}

// removeTelegram removes the request from the chat at path, if it is
// still the one with the SHA-256 sum.
func (a *Adder) removeTelegram(path, sum string) {
	b, err := os.ReadFile(path) //nolint:gosec // root's own folder
	if err != nil {
		return
	}
	s := sha256.Sum256(b)
	if hex.EncodeToString(s[:]) != sum {
		return
	}
	if err := os.Remove(path); err != nil {
		a.Log.Error("remove the request from the chat", "file", path, "err", err)
	}
}
