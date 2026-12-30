package listener

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/telegram"
)

// What a command does in the listener.
const (
	doCheck  = "check"
	doHelp   = "help"
	doUpdate = "update"
	doReboot = "reboot"
	doAdd    = "add"
	doHost   = "host"
)

// botCommand is one command of the bot. The command handling, /help and
// the menu that Telegram shows when the owner types "/" all come from the
// table commands, so they cannot drift apart (code6x/pullgate#69).
type botCommand struct {
	// Name is the command without the "/". Telegram allows only
	// [a-z0-9_]{1,32} in the menu.
	Name string
	// Aliases are older names that still work, without the "/". They are
	// never shown.
	Aliases []string
	// Do is doCheck, doHelp, doUpdate, doReboot, doAdd, doHost or the kind of a request file
	// (spool.Request*).
	Do string
	// Bare is true for a command that takes no words after it.
	Bare bool
	// Help is the lines of /help, in HTML.
	Help []string
	// Menu is the plain-text description in the menu, 1 to 256
	// characters. A tap on a menu entry sends the command without an
	// instance (in a group with the bot's name, which withoutName takes
	// off), so a command that takes NAME says so; without NAME, /pause,
	// /resume and /ask_again work when there is only one instance, and
	// answer with the list of instances when there are more.
	Menu string
}

var commands = []botCommand{
	{Name: "check", Do: doCheck,
		Help: []string{"<code>/check</code>: look for a new commit now, on every instance", "<code>/check NAME</code>: the same, on one instance"},
		Menu: "Look for a new commit now: /check, or /check NAME for one instance"},
	{Name: "status", Do: spool.RequestStatus,
		Help: []string{"<code>/status</code> or <code>/status NAME</code>: the mode, the applied commit, the open question, paused or not"},
		Menu: "The mode, the applied commit, the open question: /status or /status NAME"},
	{Name: "pause", Do: spool.RequestPause,
		Help: []string{"<code>/pause NAME</code>: stop the instance; with only one instance, <code>/pause</code> is enough"},
		Menu: "Stop an instance: /pause NAME (with only one: /pause)"},
	{Name: "resume", Do: spool.RequestResume,
		Help: []string{"<code>/resume NAME</code>: go on after a <code>/pause</code>; any other pause needs root; with only one instance, <code>/resume</code> is enough"},
		Menu: "Go on after /pause: /resume NAME (with only one instance: /resume)"},
	{Name: "ask_again", Aliases: []string{"ask-again"}, Do: spool.RequestAskAgain,
		Help: []string{"<code>/ask_again NAME</code>: ask again about a question that expired or was lost; with only one instance, <code>/ask_again</code> is enough"},
		Menu: "Ask again about a question that expired or was lost: /ask_again NAME (with only one instance: /ask_again)"},
	{Name: "doctor", Do: spool.RequestDoctor,
		Help: []string{"<code>/doctor</code> or <code>/doctor NAME</code>: the checks of <code>pullgate doctor</code> that need no secret; the problems and how to fix them"},
		Menu: "Check the setup of the host: /doctor or /doctor NAME"},
	{Name: "host", Do: doHost, Bare: true,
		Help: []string{"<code>/host</code>: the last result of the host check, its time and what started it, and the heartbeat"},
		Menu: "The last result of the host check"},
	{Name: "update", Do: doUpdate, Bare: true,
		Help: []string{"<code>/update</code>: look for a new release of pullgate; a question asks before it is installed"},
		Menu: "Look for a new release of pullgate"},
	{Name: "reboot", Do: doReboot, Bare: true,
		Help: []string{"<code>/reboot</code>: reboot the host; a question asks first, and a message says when it is up again"},
		Menu: "Reboot the host, after a question"},
	{Name: "add", Do: doAdd,
		Help: []string{"<code>/add</code>: look now for add requests that root wrote on the host; each one asks a question before an instance is added"},
		Menu: "Look for add requests of root on the host, after a question"},
	{Name: "help", Do: doHelp, Bare: true,
		Help: []string{"<code>/help</code>: this list"},
		Menu: "The list of commands"},
}

// lookup returns the command that the first word of text names, or nil.
func lookup(text string) *botCommand {
	w, ok := strings.CutPrefix(firstWord(text), "/")
	if !ok {
		return nil
	}
	for i := range commands {
		if commands[i].Name == w || slices.Contains(commands[i].Aliases, w) {
			return &commands[i]
		}
	}
	return nil
}

// withoutName takes the bot's own name off the first word of a message: in
// a group, a tap on a menu entry sends "/check@NAME". Upper and lower case
// are the same, and the rest of the text stays as it came. It returns
// false for a command with any other name: that is for another bot. While
// the own name is not known, the text stays as it came, and no command of
// the table has an "@" in it, so it is refused.
func (l *Listener) withoutName(text string) (string, bool) {
	w := firstWord(text)
	cmd, name, _ := strings.Cut(w, "@")
	if !strings.HasPrefix(text, "/") || name == "" || l.botName == "" {
		return text, true
	}
	if !strings.EqualFold(name, l.botName) {
		return "", false
	}
	return cmd + strings.TrimPrefix(text, w), true
}

// NameGap is the least time between two getMe calls, while the bot's own
// name is not known.
const NameGap = time.Minute

// nameTimeout bounds one getMe call: the taps wait for it. A test makes it
// shorter.
var nameTimeout = 10 * time.Second

// askName asks Telegram for the bot's own name, at start and then at most
// once per NameGap until it is known. A failure never stops the listener,
// and only the first one is logged. Only the loop of Run uses it.
func (l *Listener) askName(ctx context.Context) {
	if l.botName != "" {
		return
	}
	now, first := l.now(), l.nameAt.IsZero()
	if d := now.Sub(l.nameAt); !first && d < NameGap && d > -NameGap {
		return
	}
	l.nameAt = now
	call, cancel := context.WithTimeout(ctx, nameTimeout)
	defer cancel()
	me, err := l.TG.GetMe(call)
	if err == nil && me.Username == "" {
		err = errors.New("telegram getMe: the answer has no username")
	}
	if err != nil {
		if first && !cut(ctx, err) {
			l.Log.Warn("ask Telegram for the bot's own name; until it is known, a command with a name (/check@NAME, as the menu sends it in a group) is refused. pullgate tries again at most once a minute and logs only this first failure. Fix: until then, type the command without @NAME. With a second pullgate bot in the group, run pullgate status NAME on the host instead, because the other bot could take the command", "err", err)
		}
		return
	}
	l.botName = me.Username
	l.Log.Info("the bot's own name is known")
}

// lacks is true when this host does not have what a command does (do).
func (l *Listener) lacks(do string) bool {
	switch do {
	case doUpdate:
		return l.NoUpdate
	case doReboot, doAdd:
		return l.NoUpdate || l.Windows || l.MacOS
	case doHost:
		return l.Windows || l.MacOS
	}
	return false
}

// WindowsMissing is what pullgate does not have on Windows, for /help and
// pullgate doctor there.
const WindowsMissing = `mode = "auto", /reboot, /add, /host, recipes, plugins, sinks, drift reports, a manager instance, the level "signed", check and summary on a PC in a domain`

// MacOSMissing is what pullgate does not have on macOS, for /help and
// pullgate doctor there.
const MacOSMissing = `/reboot, /add, /host, recipes, plugins, sinks, drift reports, promotion, a manager instance, the level "signed", check_sandbox`

// MacOSCommands are the commands of the bot that work on macOS.
func MacOSCommands() []string { return (&Listener{MacOS: true}).commandNames() }

// WindowsCommands are the commands of the bot that work on Windows.
func WindowsCommands() []string { return (&Listener{Windows: true}).commandNames() }

func (l *Listener) commandNames() []string {
	var out []string
	for _, c := range l.menu() {
		out = append(out, "/"+c.Command)
	}
	return out
}

// menu is the command menu that the listener sets for the owner's chat.
func (l *Listener) menu() []telegram.BotCommand {
	out := make([]telegram.BotCommand, 0, len(commands))
	for _, c := range commands {
		if l.lacks(c.Do) {
			continue
		}
		out = append(out, telegram.BotCommand{Command: c.Name, Description: c.Menu})
	}
	return out
}

// MenuTimeout bounds the two menu calls at start.
const MenuTimeout = 30 * time.Second

// setMenu sets the command menu for the configured chat only (with
// private_chats, the chat of each approver), when it differs
// from the one Telegram has. A menu of any other scope (for example one
// set by hand in BotFather) is left alone. A failure is logged and never
// stops the listener; the next start tries again.
func (l *Listener) setMenu(ctx context.Context) {
	stop := ctx
	ctx, cancel := context.WithTimeout(ctx, MenuTimeout)
	defer cancel()
	want := l.menu()
	// The configured chat, or with private_chats the private chat of each
	// approver of the channel.
	for _, chat := range l.recipients(spool.HostName, nil) { // every approver of the channel
		have, err := l.TG.GetMyCommands(ctx, chat)
		if err != nil {
			if cut(stop, err) {
				return // the next start sets the menu
			}
			l.Log.Warn("read the command menu of the chat; the menu is not set. pullgate tries again at the next start. Fix: if it says \"chat not found\", send /help to the bot once from the chat", "chat", chat, "err", err)
			continue
		}
		if slices.Equal(have, want) {
			l.Log.Info("the command menu is up to date", "commands", len(want), "chat", chat)
			continue
		}
		if err := l.TG.SetMyCommands(ctx, chat, want); err != nil {
			if cut(stop, err) {
				return
			}
			l.Log.Warn("set the command menu of the chat; the menu is not set. pullgate tries again at the next start. Fix: if it says \"chat not found\", send /help to the bot once from the chat", "chat", chat, "err", err)
			continue
		}
		l.Log.Info("the command menu is set", "commands", len(want), "chat", chat)
	}
}
