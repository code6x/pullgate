package bootstrap

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/owned"
)

// AcceptCommand is the command that records a hand edit of listener.toml.
const AcceptCommand = "pullgate listener accept"

// Accept is "pullgate listener accept": root records listener.toml as it
// is now as the baseline of bootstrap, after an edit by hand that root
// wants (DESIGN.md section 17, "An edit of listener.toml by hand"). It
// never changes listener.toml.
type Accept struct {
	EtcDir   string // the file is EtcDir/listener.toml, as for doctor
	StateDir string // the folder of the baseline
	UID      uint32
	Terminal bool // In and Out are a terminal
	In       io.Reader
	Out      io.Writer
	// Binary, Self and WasInstalled are those of Setup: nothing is recorded
	// after an update replaced this program.
	Binary       string
	Self         os.FileInfo
	WasInstalled bool
}

// Run shows every setting that the baseline covers, asks, and records.
// The baseline is only a hash, so there is no older text to compare with:
// that is why it shows all of them.
func (a *Accept) Run(ctx context.Context) error {
	if !a.Terminal {
		// A commit, a recipe or a channel has no terminal: only a person
		// at the host answers the question.
		return errors.New("it asks a question, so it needs a terminal. Nothing was recorded. Fix: run it by hand, as root, in a terminal")
	}
	o := &Options{Out: a.Out, Setup: &Setup{StateDir: a.StateDir, UID: a.UID, Command: AcceptCommand, Binary: a.Binary, Self: a.Self, WasInstalled: a.WasInstalled}}
	o.Setup.NoteInstalled()
	p := filepath.Join(a.EtcDir, "listener.toml")
	shown, h, lc, err := a.read(p)
	if err != nil {
		return err
	}
	// Bootstrap recorded the bot token that it wrote. The secret of
	// another plugin is not from bootstrap: nothing compares it.
	dropToken := lc.Channels[0].Plugin != config.ChannelTelegram
	recorded := func() (map[string]string, bool, error) {
		entries, err := owned.Load(a.StateDir, a.UID)
		if err != nil {
			return nil, false, err
		}
		want, ok := entries["listener.toml"]
		if !ok {
			return nil, false, errors.New("bootstrap recorded no listener.toml on this host, so there is nothing to accept, and nothing refuses the file. Nothing was recorded")
		}
		got, err := owned.ListenerHashes(shown)
		return entries, err == nil && slices.Contains(got, want), err
	}
	_, same, err := recorded()
	if err != nil {
		return err
	}
	if same {
		a.say("%s is the file that bootstrap recorded: there is nothing to accept.", p)
		return nil
	}
	text, err := owned.ListenerText(shown)
	if err != nil {
		return fmt.Errorf("%s: %w", p, err)
	}
	a.say("%s differs from what bootstrap recorded. These are all its settings now, without its comments and without [updates], [host_check], [reboot] and [add], which are never compared:\n\n%s", p, visible(text))
	a.say("Check every [[channel]], [[approver]] and [[passkey]] (in the old form: owner_id and chat_id): these people may approve commits that run as root. If you did not make this edit yourself, answer no, and find what wrote the file.")
	if dropToken {
		a.say("The first channel is not Telegram, so %s holds the secret of another plugin: with yes, pullgate does not compare that file any more.", filepath.Join(a.EtcDir, "bot-token"))
	}
	_, _ = fmt.Fprint(a.Out, "Record it as it is now? Type yes: ")
	answer, err := readLine(ctx, a.In)
	if err != nil || strings.TrimSpace(answer) != "yes" {
		return errors.New("the answer is not yes, so nothing was recorded")
	}
	if err := o.withUpdateLock(ctx, func() error {
		// Under the lock of every write of the file: only the bytes that
		// were shown are recorded.
		now, _, _, err := a.read(p)
		if err != nil {
			return err
		}
		if !bytes.Equal(now, shown) {
			return fmt.Errorf("%s changed after it was shown, so nothing was recorded. Fix: run this command again", p)
		}
		entries, _, err := recorded()
		if err != nil {
			return err
		}
		entries["listener.toml"] = h
		if dropToken {
			delete(entries, "bot-token")
		}
		if err := owned.Save(a.StateDir, entries); err != nil {
			// Its own fix names pullgate bootstrap, which would write
			// listener.toml new.
			if in := errors.Unwrap(err); in != nil {
				err = in
			}
			return fmt.Errorf("the baseline was not written: %w. Fix: check the free disk space and %s, then run %s again", err, a.StateDir, AcceptCommand)
		}
		return nil
	}); err != nil {
		return err
	}
	a.say("Recorded. pullgate doctor, bootstrap --add and /add take %s as it is now.\nIf you did not do it after the edit: restart the channel units (systemctl restart pullgate-listen.service, and pullgate-channel@NAME.service for each other channel), then run pullgate doctor --telegram.", p)
	return nil
}

func (a *Accept) say(format string, args ...any) {
	_, _ = fmt.Fprintf(a.Out, format+"\n", args...)
}

// read is listener.toml after the checks of the loader (its keys, its
// values, its owner and mode) and of the baseline (no link, safe folders),
// its hash, and what it says. The three reads must be of the same content.
func (a *Accept) read(p string) ([]byte, string, *config.Listener, error) {
	fail := func(err error) ([]byte, string, *config.Listener, error) {
		return nil, "", nil, fmt.Errorf("%s is not accepted: %w. Nothing was recorded. Fix: correct the file, and check it with pullgate doctor", p, err)
	}
	b, err := os.ReadFile(p) //nolint:gosec // root's own config folder; its owner and mode are checked below
	if err != nil {
		return fail(err)
	}
	lc, err := config.LoadListenerForUpdate(p, a.UID)
	if err != nil {
		return fail(err)
	}
	h, err := owned.ListenerHash(b)
	if err != nil {
		return fail(err)
	}
	fh, err := owned.FileHash(p, a.UID)
	if err != nil {
		return fail(err)
	}
	if fh != owned.Hash(b) {
		return fail(errors.New("it changed while it was read"))
	}
	return b, h, lc, nil
}

// visible is text with every character that a terminal does not show as
// itself written as \\uXXXX, so that no value hides another one.
func visible(text string) string {
	var b strings.Builder
	for _, r := range text {
		if r == '\n' || unicode.IsPrint(r) {
			b.WriteRune(r)
			continue
		}
		fmt.Fprintf(&b, "\\u%04X", r)
	}
	return b.String()
}

// readLine reads one line, or ends when ctx ends (Ctrl-C).
func readLine(ctx context.Context, r io.Reader) (string, error) {
	type line struct {
		s   string
		err error
	}
	c := make(chan line, 1)
	go func() {
		s, err := bufio.NewReader(io.LimitReader(r, 64)).ReadString('\n')
		c <- line{s, err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case l := <-c:
		return l.s, l.err
	}
}
