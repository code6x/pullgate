package enroll

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/pairing"
	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/telegram"
)

// Systemctl runs systemctl with the args, as root. Tests replace it.
type Systemctl func(ctx context.Context, args ...string) error

// FirstUnit is the unit of the first channel; each other channel runs in
// pullgate-channel@NAME.service (DESIGN.md section 30).
const FirstUnit = "pullgate-listen.service"

// unitOf is the unit of the channel at place i of listener.toml.
func unitOf(l *config.Listener, i int) string {
	if i == 0 {
		return FirstUnit
	}
	return "pullgate-channel@" + l.Channels[i].Name + ".service"
}

// load reads listener.toml as root: the bytes, checked by the loader, and
// the same bytes again, so the final write compares with the file that
// was checked.
func load(path string, uid uint32) ([]byte, *config.Listener, error) {
	loaded, err := os.ReadFile(path) //nolint:gosec // listener.toml, given by root
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w. Fix: give the path of listener.toml with --config", path, err)
	}
	l, err := config.LoadListenerForUpdate(path, uid)
	if err != nil {
		return nil, nil, fmt.Errorf("%w (fix that first; pullgate doctor shows it too)", err)
	}
	if again, err := os.ReadFile(path); err != nil || !bytes.Equal(again, loaded) { //nolint:gosec // listener.toml, given by root
		return nil, nil, fmt.Errorf("%s changed while it was read. Fix: run this command again", path)
	}
	return loaded, l, nil
}

// notLegacy refuses a listener.toml with the old keys (owner_id,
// chat_id, token_file at the top): an [[approver]] cannot be added to it.
func notLegacy(l *config.Listener) error {
	if l.Legacy {
		return fmt.Errorf("%s uses the old keys (owner_id, chat_id, token_file at the top), so no [[approver]] can be added or removed. Nothing was written. Fix: replace them with the [[channel]] and [[approver]] that pullgate doctor prints, then run this again", l.Path)
	}
	return nil
}

// channelAt is the place of the channel name in listener.toml; "" is the
// first channel.
func channelAt(l *config.Listener, name string) (int, error) {
	if name == "" {
		if len(l.Channels) == 0 {
			return 0, fmt.Errorf("%s has no [[channel]]. Fix: run pullgate bootstrap first", l.Path)
		}
		return 0, nil
	}
	for i, c := range l.Channels {
		if c.Name == name {
			return i, nil
		}
	}
	return 0, fmt.Errorf("%s has no [[channel]] named %q. Fix: check --channel", l.Path, name)
}

// Pair is "pullgate approver pair NAME [--channel CHANNEL] [--update]":
// it adds an [[approver]] from a one-time code that the person sends to
// the bot in a private chat, as bootstrap pairs the owner (DESIGN.md
// section 30, "Pairing an approver"). Nobody types or pastes an ID.
type Pair struct {
	Path      string // /etc/pullgate/listener.toml
	ConfigDir string // /etc/pullgate: the credential files of the channels
	StateDir  string // /var/lib/pullgate: the lock and the baseline
	Name      string
	Channel   string // "" is the first channel
	Update    bool
	UID       uint32 // root: must own listener.toml
	Out       io.Writer
	Systemctl Systemctl
	// Active reports whether a unit runs (systemctl is-active).
	Active func(ctx context.Context, unit string) bool
	Now    func() time.Time
	TTL    time.Duration // how long the code works; 0 is 10 minutes
	Poll   int           // the long poll in seconds; 0 is 25
	// Record gets the channel and the ID of the person instead of
	// listener.toml: pullgate host-config pair (DESIGN.md section 38). Name
	// is then not used, and Command is the command to run again. It runs
	// under the lock of the updates.
	Record  func(channel, id string) error
	Command string
	Still   Still
}

// PairTTL is how long a pairing code works.
const PairTTL = 10 * time.Minute

func (p *Pair) say(format string, a ...any) { _, _ = fmt.Fprintf(p.Out, format+"\n", a...) }

// Run pairs the person and writes the [[approver]]. Nothing is written on
// any error. The unit of the channel is stopped while the code is read
// (one bot has one reader), and started again after, also on an error.
func (p *Pair) Run(ctx context.Context) (err error) {
	if p.Record == nil && !config.ValidName(p.Name) {
		return fmt.Errorf("%q is not an approver name. Fix: use [a-z0-9][a-z0-9-]{0,31}, such as second-admin", p.Name)
	}
	loaded, l, err := load(p.Path, p.UID)
	if err != nil {
		return err
	}
	if err := notLegacy(l); err != nil {
		return err
	}
	i, err := channelAt(l, p.Channel)
	if err != nil {
		return err
	}
	ch := l.Channels[i]
	if ch.Plugin != config.ChannelTelegram {
		return fmt.Errorf("the channel %s of %s is %s, not %s: only a Telegram channel can pair. Fix: give --channel of a Telegram channel", ch.Name, p.Path, ch.Plugin, config.ChannelTelegram)
	}
	for _, a := range l.Approvers {
		if p.Record == nil && a.Name == p.Name && a.Channel == ch.Name {
			return fmt.Errorf("%s has an [[approver]] %s on the channel %s already. Fix: remove it first with pullgate approver remove %s --channel %s", p.Path, p.Name, ch.Name, p.Name, ch.Name)
		}
	}
	token, err := readSecret(secretOf(l, i, p.ConfigDir), p.UID)
	if err != nil {
		return err
	}
	api := apiOf(l, i)
	tg := telegram.New(api, token)
	me, err := tg.GetMe(ctx)
	if err != nil {
		return fmt.Errorf("check the bot token of the channel %s with getMe: %w. Fix: check the token with BotFather", ch.Name, err)
	}
	p.say("The bot of the channel %s is @%s. Check that this is your bot.", ch.Name, me.Username)
	unit := unitOf(l, i)
	active := p.Active(ctx, unit)
	// Stop it also when it is not active: a unit that is starting again
	// would read Telegram at the same time.
	p.say("Stopping %s while the code is read: taps and commands on this channel are lost for at most %s. If this command is killed, start it again with systemctl start %s.", unit, p.ttl(), unit)
	if err := p.Systemctl(ctx, "stop", unit); err != nil {
		return fmt.Errorf("stop %s: %w. Nothing was written. Fix: check the unit, then run this again", unit, err)
	}
	if !active {
		p.say("%s did not run before, so it stays stopped. Start it with systemctl start %s when you want it.", unit, unit)
	}
	if active {
		defer func() {
			if serr := p.Systemctl(context.WithoutCancel(ctx), "start", unit); serr != nil {
				p.say("WARNING: start %s again: %v. Fix: systemctl start %s", unit, serr, unit)
				if err == nil {
					err = fmt.Errorf("the approver is paired, but %s did not start again: %w. Fix: systemctl start %s", unit, serr, unit)
				}
			}
		}()
	}
	now := p.Now
	if now == nil {
		now = time.Now
	}
	poll := p.Poll
	if poll == 0 {
		poll = 25
	}
	user, _, err := pairing.Pair(ctx, tg, pairing.Options{Bot: me.Username, TTL: p.ttl(), Poll: poll, Now: now, Say: p.say, Again: cmp.Or(p.Command, "pullgate approver pair "+p.Name)})
	if err != nil {
		return err
	}
	id := strconv.FormatInt(user, 10)
	if p.Record != nil {
		return withLock(p.StateDir, p.Still, func() error { return p.Record(ch.Name, id) })
	}
	if a, ok := l.ApproverFor(ch.Name, id); ok {
		return fmt.Errorf("this Telegram user is the approver %s of the channel %s already. Nothing was written. Fix: to rename them, run pullgate approver remove %s --channel %s first; else pair another person", a.Name, ch.Name, a.Name, ch.Name)
	}
	block := "\n# Paired by pullgate approver pair on " + now().UTC().Format("2006-01-02") + ".\n[[approver]]\nname = " + strconv.Quote(p.Name) +
		"\nchannel = " + strconv.Quote(ch.Name) + "\nid = " + strconv.Quote(id) + "\n"
	if p.Update {
		block += "update = true\n"
	}
	text := string(loaded)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	if err := withLock(p.StateDir, p.Still, func() error { return writeChecked(p.Path, p.StateDir, p.UID, loaded, text+block, nil) }); err != nil {
		return err
	}
	p.say("Paired %s on the channel %s. Wrote the [[approver]] to %s.", p.Name, ch.Name, p.Path)
	if private, _ := ch.Settings["private_chats"].(bool); !private {
		p.say("Note: %s taps in the chat of the channel %s (its chat_id). To ask each approver in their own private chat, set private_chats = true instead of chat_id (README, \"Who may approve\").", p.Name, ch.Name)
	}
	_, _ = tg.SendMessage(ctx, user, "✅ pullgate: you are paired as the approver <b>"+p.Name+"</b>.", nil, 0)
	return nil
}

func (p *Pair) ttl() time.Duration {
	if p.TTL > 0 {
		return p.TTL
	}
	return PairTTL
}

// secretOf is the file of the bot token of the channel at place i: its
// secret_file, else the systemd credential file of its unit.
func secretOf(l *config.Listener, i int, configDir string) string {
	ch := l.Channels[i]
	if ch.SecretFile != "" {
		return ch.SecretFile
	}
	if i == 0 {
		return filepath.Join(configDir, "bot-token")
	}
	return filepath.Join(configDir, "channel-"+ch.Name+".secret")
}

// apiOf is the Bot API url of the channel at place i.
func apiOf(l *config.Listener, i int) string {
	if s, ok := l.Channels[i].Settings["api_url"].(string); ok && s != "" {
		return s
	}
	return "https://api.telegram.org"
}

var tokenRE = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{20,100}$`)

// readSecret reads a bot token as root: a regular file, opened without
// following a link, that no group or other user can read, in folders that
// only root can write. The token is never printed.
func readSecret(path string, uid uint32) (string, error) {
	if err := safedir.CheckParents(filepath.Dir(path), uid); err != nil {
		return "", fmt.Errorf("the folder of the bot token %s: %w. Fix: keep the token in a folder that only root can write, such as /etc/pullgate", path, err)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // the token file of the channel, given by root
	if err != nil {
		return "", fmt.Errorf("the bot token %s: %w. Fix: check secret_file of the channel, or the credential file of its unit (not a symlink)", path, err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("the bot token %s: %w. Fix: check the file, then run this again", path, err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o077 != 0 || fi.Size() > 4096 {
		return "", fmt.Errorf("the bot token %s must be a regular file of at most 4 KiB, with mode 0600. Fix: chmod 0600 %s", path, path)
	}
	b, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return "", fmt.Errorf("read the bot token %s: %w. Fix: check the file, then run this again", path, err)
	}
	tok := strings.TrimSpace(string(b))
	if !tokenRE.MatchString(tok) {
		return "", fmt.Errorf("the file %s holds no bot token. Fix: write the token from BotFather there", path)
	}
	return tok, nil
}

// Remove is "pullgate approver remove NAME [--channel CHANNEL]": it
// removes the [[approver]] tables of the person (on the channel, or on
// every channel) and their [[passkey]] tables from listener.toml, and
// restarts the running channel units, so the person's old buttons and
// commands do nothing (DESIGN.md section 30, "Removing an approver").
type Remove struct {
	Path      string
	ConfigDir string // the instance configs: CONFIGDIR/NAME.toml
	StateDir  string
	Name      string
	Channel   string // "" is every channel
	UID       uint32
	Out       io.Writer
	Systemctl Systemctl
	Still     Still
}

// The keys that a removed table may hold. A table with any other key is
// refused: an edit by hand is then the way.
var (
	approverKeys = []string{"name", "channel", "id", "update", "reboot"}
	passkeyKeys  = []string{"approver", "channel", "credential_id", "alg", "public_key"}
)

// Run removes the tables and restarts the channel units.
func (r *Remove) Run(ctx context.Context) error {
	loaded, l, err := load(r.Path, r.UID)
	if err != nil {
		return err
	}
	if err := notLegacy(l); err != nil {
		return err
	}
	if r.Channel != "" {
		if _, err := channelAt(l, r.Channel); err != nil {
			return err
		}
	}
	gone := func(name, channel string) bool {
		return name == r.Name && (r.Channel == "" || channel == r.Channel)
	}
	var keepA []config.Approver
	removed := 0
	for _, a := range l.Approvers {
		if gone(a.Name, a.Channel) {
			removed++
			continue
		}
		keepA = append(keepA, a)
	}
	if removed == 0 {
		return fmt.Errorf("%s has no [[approver]] named %q%s. Nothing was written. Fix: check the name and --channel against the [[approver]] tables of %s", r.Path, r.Name, onChannel(r.Channel), r.Path)
	}
	if !slices.ContainsFunc(keepA, func(a config.Approver) bool { return a.Name == r.Name }) {
		// The name goes away: no instance may name it.
		if err := r.checkInstances(); err != nil {
			return err
		}
	}
	var keepP []config.Passkey
	for _, pk := range l.Passkeys {
		if !gone(pk.Approver, pk.Channel) {
			keepP = append(keepP, pk)
		}
	}
	text, n, err := cut(string(loaded), func(header string, t map[string]any) (bool, error) {
		var keys []string
		switch header {
		case "[[approver]]":
			keys = approverKeys
		case "[[passkey]]":
			keys = passkeyKeys
		default:
			return false, nil
		}
		nameKey := "name"
		if header == "[[passkey]]" {
			nameKey = "approver"
		}
		name, _ := t[nameKey].(string)
		channel, _ := t["channel"].(string)
		if !gone(name, channel) {
			return false, nil
		}
		for k := range t {
			if !slices.Contains(keys, k) {
				return false, fmt.Errorf("the %s table of %s in %s holds the key %q, which this command does not remove. Nothing was written. Fix: remove the table by hand, then restart the channel units", header, r.Name, r.Path, k)
			}
		}
		return true, nil
	})
	if err != nil {
		return err
	}
	if n != removed+len(l.Passkeys)-len(keepP) {
		return fmt.Errorf("%s: the tables of %s are not all in the form [[approver]] and [[passkey]] (one table for each, with its own header), so this command cannot remove them. Nothing was written. Fix: remove them by hand, then restart the channel units", r.Path, r.Name)
	}
	// The result must be exactly the old file without the person.
	var lost []string
	verify := func(nl *config.Listener) error {
		if !slices.Equal(nl.Approvers, keepA) || !slices.Equal(nl.Passkeys, keepP) || !reflect.DeepEqual(nl.Add, l.Add) {
			return fmt.Errorf("%s: the file without the tables of %s is not the same file without that person, so nothing was written. Fix: remove the tables by hand, then restart the channel units", r.Path, r.Name)
		}
		lost = lostFlags(l, nl)
		return r.stillApprovable(l, nl)
	}
	if err := withLock(r.StateDir, r.Still, func() error { return writeChecked(r.Path, r.StateDir, r.UID, loaded, text, verify) }); err != nil {
		// The file may be replaced although a later step failed: then
		// the channels must still get the new list.
		if now, rerr := os.ReadFile(r.Path); rerr == nil && !bytes.Equal(now, loaded) {
			if failed := r.restart(ctx, l); len(failed) > 0 {
				return fmt.Errorf("%w. The file was changed, and %s did not restart. Fix: systemctl restart %s", err, strings.Join(failed, ", "), strings.Join(failed, " "))
			}
		}
		return err
	}
	_, _ = fmt.Fprintf(r.Out, "Removed %d [[approver]] and %d [[passkey]] tables of %s%s from %s.\n", removed, len(l.Passkeys)-len(keepP), r.Name, onChannel(r.Channel), r.Path)
	// Each running channel got its approvers when it started: a restart
	// gives it the new list. Root reads the file again at each start.
	for _, k := range lost {
		what := "/" + k
		if k == "update" {
			what = "/update or /add" // an add needs the same flag (DESIGN.md section 34)
		}
		_, _ = fmt.Fprintf(r.Out, "WARNING: no approver has %s = true any more, so nobody can approve %s. Fix: set %s = true on another [[approver]] in %s, then restart the channel units.\n", k, what, k, r.Path)
	}
	if failed := r.restart(ctx, l); len(failed) > 0 {
		return fmt.Errorf("the tables are removed, but %s did not restart, so it still takes the old approvers until it does. Fix: systemctl restart %s", strings.Join(failed, ", "), strings.Join(failed, " "))
	}
	_, _ = fmt.Fprintf(r.Out, "Restarted the running channel units. The old buttons and commands of %s now do nothing.\n", r.Name)
	return nil
}

// restart restarts every running channel unit and returns those that
// failed. It goes on after a cancel: the file is written already.
func (r *Remove) restart(ctx context.Context, l *config.Listener) []string {
	var failed []string
	for i := range l.Channels {
		u := unitOf(l, i)
		if err := r.Systemctl(context.WithoutCancel(ctx), "try-restart", u); err != nil {
			failed = append(failed, u)
		}
	}
	return failed
}

func onChannel(ch string) string {
	if ch == "" {
		return ""
	}
	return " on the channel " + ch
}

// checkInstances refuses while an instance config names the person in
// its approvers: that instance would stop (nobody may approve it). Every
// NAME.toml of the config folder counts, listed in listener.toml or not.
func (r *Remove) checkInstances() error {
	names, err := config.InstanceNames(r.ConfigDir)
	if err != nil {
		return fmt.Errorf("list the instance configs in %s: %w. Nothing was written. Fix: check the folder, then run this again", r.ConfigDir, err)
	}
	for _, n := range names {
		p := filepath.Join(r.ConfigDir, n+".toml")
		var c struct {
			Approvers []string `toml:"approvers"`
		}
		if _, err := toml.DecodeFile(p, &c); err != nil {
			return fmt.Errorf("read the approvers of the instance %s in %s: %w. Nothing was written. Fix: check the file, then run this again", n, p, config.TOMLError(err))
		}
		if slices.Contains(c.Approvers, r.Name) {
			return fmt.Errorf("the instance %s names %s in approvers (%s). Nothing was written. Fix: remove %q from approvers in %s first", n, r.Name, p, r.Name, p)
		}
	}
	return nil
}

// lostFlags names the flags (update, reboot) that some approver had in l
// and none has in nl. The removal goes on (a lost phone must be easy to
// remove), with a warning: nobody can approve /update, /add or
// /reboot then.
func lostFlags(l, nl *config.Listener) []string {
	var lost []string
	count := func(c *config.Listener, f func(config.Approver) bool) int {
		n := 0
		for _, a := range c.Approvers {
			if f(a) {
				n++
			}
		}
		return n
	}
	for _, x := range []struct {
		key string
		f   func(config.Approver) bool
	}{{"update", func(a config.Approver) bool { return a.Update }}, {"reboot", func(a config.Approver) bool { return a.Reboot }}} {
		if count(l, x.f) > 0 && count(nl, x.f) == 0 {
			lost = append(lost, x.key)
		}
	}
	return lost
}

// stillApprovable refuses the new listener.toml nl when an instance that
// can approve with the old one, l, cannot with nl: for example at the
// level signed, when the person held the only passkey.
func (r *Remove) stillApprovable(l, nl *config.Listener) error {
	names, err := config.InstanceNames(r.ConfigDir)
	if err != nil {
		return fmt.Errorf("list the instance configs in %s: %w. Fix: check the folder, then run this again", r.ConfigDir, err)
	}
	for _, n := range names {
		inst, err := config.Load(r.ConfigDir, n, r.UID)
		if err != nil {
			continue // it does not run today either; pullgate doctor names it
		}
		if _, err := config.ApprovalFor(inst, l); err != nil {
			continue
		}
		if _, err := config.ApprovalFor(inst, nl); err != nil {
			return fmt.Errorf("without %s, nobody could approve the instance %s (%s): %w. Fix: add another approver (or passkey) first, or change %s", r.Name, n, inst.Path, err, inst.Path)
		}
	}
	return nil
}

// cut removes from text each table for which drop says true: its header
// line, its lines up to the next header, and a comment line just before
// the header that pullgate wrote ("# Paired by …", "# Enrolled by …").
// Comment and blank lines at the end of a table stay: they may belong to
// the next one. It returns the new text and the count of removed tables.
func cut(text string, drop func(header string, t map[string]any) (bool, error)) (string, int, error) {
	lines := strings.SplitAfter(text, "\n")
	isHeader := func(s string) bool { return strings.HasPrefix(strings.TrimSpace(s), "[") }
	var out []string
	n := 0
	for i := 0; i < len(lines); {
		if !isHeader(lines[i]) {
			out = append(out, lines[i])
			i++
			continue
		}
		j := i + 1
		for j < len(lines) && !isHeader(lines[j]) {
			j++
		}
		// The table ends at its last key line.
		end := j
		for end > i+1 {
			t := strings.TrimSpace(lines[end-1])
			if t != "" && !strings.HasPrefix(t, "#") {
				break
			}
			end--
		}
		header := strings.TrimSpace(lines[i])
		var t map[string]any
		if header == "[[approver]]" || header == "[[passkey]]" {
			var doc map[string][]map[string]any
			if _, err := toml.Decode(strings.Join(lines[i:end], ""), &doc); err != nil {
				return "", 0, fmt.Errorf("read the table at line %d: %w", i+1, config.TOMLError(err))
			}
			key := strings.Trim(header, "[]")
			if len(doc[key]) != 1 || len(doc) != 1 {
				return "", 0, fmt.Errorf("the table at line %d is not one plain table", i+1)
			}
			t = doc[key][0]
		}
		ok, err := drop(header, t)
		if err != nil {
			return "", 0, err
		}
		if !ok {
			out = append(out, lines[i:j]...)
			i = j
			continue
		}
		n++
		if k := len(out) - 1; k >= 0 {
			if c := strings.TrimSpace(out[k]); strings.HasPrefix(c, "# Paired by pullgate approver pair") || strings.HasPrefix(c, "# Enrolled by pullgate approver add") {
				out = out[:k]
			}
		}
		out = append(out, lines[end:j]...)
		i = j
	}
	return strings.Join(out, ""), n, nil
}
