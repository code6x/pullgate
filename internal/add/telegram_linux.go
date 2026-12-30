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
	"strconv"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/spool"
)

// TelegramDirName is the folder of the requests from the chat in root's
// state folder: /var/lib/pullgate/_add/telegram. Only root writes it.
const TelegramDirName = "telegram"

// TelegramLine starts the question of a request from the chat.
const TelegramLine = "⚠ asked from the chat"

// telegramOff is the notice when a /add with fields reaches root, but
// root's config has the opt-in off.
const telegramOff = "❌ Not taken: an <code>/add</code> with fields, but <code>[add] telegram</code> is off in listener.toml. Nothing was added. Root writes a request in <code>/etc/pullgate/add/NAME.toml</code>, or turns the opt-in on (DESIGN.md section 34)."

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
	if r.Replace {
		// The chat may add a new instance, but never take away the
		// commands and settings that root gave one.
		return "a request from the chat may not set replace: only root moves an instance that is there to a recipe. Fix: root writes a request file with replace = true"
	}
	if r.DeployKey != "" || r.KnownHosts != "" {
		// Paths of root's files: the chat never names one, so it can
		// never make root read a file of its choice.
		return "a request from the chat may not name deploy_key or known_hosts: they are paths of root's files. Fix: root writes a request file with them"
	}
	if p, err := gitx.LocalPath(r.Repo); err != nil || (p != "" && !a.Cfg.Add.TestServer) {
		// A local repo is a path of root's files too. Only the test
		// switch allows one, for tests on 127.0.0.1.
		return "a request from the chat may not name a local repo: it is a path of root's files. Fix: root writes a request file with it"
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
// removed with a notice: nothing of it is kept. With the switch off,
// root removes the file without reading it.
func (a *Adder) takeTelegram(st *State) (string, []string, error) {
	first := ""
	var by []string
	for _, c := range a.Channels {
		if a.noConfig || a.Cfg == nil || !a.Cfg.Add.Telegram {
			there, err := c.Spool.RemoveAddRequest()
			if err != nil {
				a.Log.Error("remove an /add with fields", "channel", c.Name, "err", err)
			}
			if there {
				a.Log.Warn("an /add with fields refused, unread", "channel", c.Name, "reason", "[add] telegram is off")
				a.notice(telegramOff)
			}
			continue
		}
		ar, err := c.Spool.TakeAddRequest(c.Owners.ListenerUID)
		if err != nil {
			a.Log.Warn("a bad /add with fields, removed", "channel", c.Name, "err", err)
			a.notice("❌ Not taken: an <code>/add</code> with fields could not be read: " + message.Reason(err.Error()) + ". Nothing was added.")
			continue
		}
		if ar == nil {
			continue
		}
		p, who, why, class := a.takeOneTelegram(st, c.Name, ar, first != "")
		if why != "" {
			// The reason may quote the message: the log gets only its
			// class, the owner gets the cleaned reason.
			a.Log.Warn("an /add with fields refused", "channel", c.Name, "reason", class)
			a.notice("❌ Not taken: an <code>/add</code> with fields: " + message.Reason(why) + "\nNothing was added.")
			continue
		}
		a.Log.Info("an /add with fields taken", "channel", c.Name, "approver", who, "request", p)
		first, by = p, []string{who}
	}
	return first, by, nil
}

// takeOneTelegram checks one request from the chat and writes it. It
// returns the path and the approver, or why it is refused and a fixed
// class of the reason for the log.
func (a *Adder) takeOneTelegram(st *State, ch string, ar *spool.AddRequest, another bool) (path, who, why, class string) {
	if w := a.allow(ch, spool.CommandAdd, ar.Approver); w != "" {
		return "", "", w, "not an approver with update = true"
	}
	ap, _ := a.Cfg.UpdateApprover(ch, ar.Approver)
	now := a.now()
	switch {
	case another:
		return "", "", "another /add with fields came in the same moment; send this one again later", "two at once"
	case st.Question != nil:
		return "", "", "an add question is open already. Answer it, or wait until it expires at " + clock(st.Question.Expires) + ", then send this one again", "a question is open"
	case now.Sub(st.LookAt) < LookGap && now.Sub(st.LookAt) > -LookGap:
		return "", "", "a look for add requests ran less than a minute ago; send this one again in a minute", "within a minute"
	case a.Level == config.LevelSigned:
		return "", "", "this host is at the level signed, and an add with a passkey signature is not built yet", "level signed"
	}
	if recent := recentTimes(st.Checks, now); len(recent) >= MaxChecksPerDay {
		return "", "", "pullgate checks at most " + strconv.Itoa(MaxChecksPerDay) + " add requests in 24 hours. Send it again after " + recent[0].Add(24*time.Hour).UTC().Format("2006-01-02 15:04") + " UTC", "daily checks"
	}
	if recent := recentAsks(st, now); len(recent) >= MaxQuestionsPerDay {
		return "", "", "pullgate asks at most " + strconv.Itoa(MaxQuestionsPerDay) + " add questions in 24 hours. Send it again after " + recent[0].Add(24*time.Hour).UTC().Format("2006-01-02 15:04") + " UTC", "daily questions"
	}
	r, err := Parse("the /add message", []byte(ar.Request))
	if err != nil {
		return "", "", err.Error(), "the fields do not parse as a request"
	}
	if w := a.telegramNotAllowed(r); w != "" {
		return "", "", w, "not in telegram_allow"
	}
	if _, err := os.Lstat(filepath.Join(a.RequestDir(), r.Name+Suffix)); !errors.Is(err, fs.ErrNotExist) {
		return "", "", "a request file of root names " + r.Name + " already: " + filepath.Join(a.RequestDir(), r.Name+Suffix), "a request file has the name"
	}
	if w := a.taken(r); w != "" {
		return "", "", w, "the name is taken"
	}
	p, err := a.writeTelegram(r.Name, []byte(ar.Request))
	if err != nil {
		return "", "", "root could not save it: " + err.Error(), "save failed"
	}
	// A new request from the chat is asked, also after a skipped or
	// failed one of the same name. Root records who sent it.
	delete(st.Skipped, r.Name)
	delete(st.Failed, r.Name)
	delete(st.Done, r.Name)
	if st.FromChat == nil {
		st.FromChat = map[string]Mark{}
	}
	sum := sha256.Sum256([]byte(ar.Request))
	st.FromChat[r.Name] = Mark{SHA256: hex.EncodeToString(sum[:]), Why: ap.Name, At: now}
	return p, ap.Name, "", ""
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
	if err := tmp.Sync(); err != nil {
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
