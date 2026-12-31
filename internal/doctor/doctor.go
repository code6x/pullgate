// Package doctor is "pullgate doctor": it checks the setup of a host and
// prints one line per check (DESIGN.md section 18). It changes nothing,
// but for a small test file in each outbox, which it removes.
package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/code6x/pullgate/internal/channel"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gate"
	"github.com/code6x/pullgate/internal/ghkeep"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/hostcheck"
	"github.com/code6x/pullgate/internal/instances"
	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/sink/sinkgithub"
	"github.com/code6x/pullgate/internal/source"
	"github.com/code6x/pullgate/internal/source/sourcegithub"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/telegram"
	"github.com/code6x/pullgate/internal/verify"
	"github.com/code6x/pullgate/internal/verify/verifygh"
	"github.com/code6x/pullgate/internal/verify/verifysigstore"
)

// Options are the inputs of a doctor run.
type Options struct {
	Version   string
	ConfigDir string // /etc/pullgate
	StateDir  string // /var/lib/pullgate
	SpoolDir  string // /var/spool/pullgate
	UnitDir   string // /etc/systemd/system
	Listener  string // the listener config, ConfigDir/listener.toml
	Name      string // one instance; "" is every instance of the listener config
	// Names are several instances, instead of Name: bootstrap --add
	// checks only the instances it adds (and the listener), so a problem
	// of another instance does not stop the add.
	Names    []string
	Telegram bool   // also check the bot token and the chat (it calls Telegram)
	GitHub   bool   // also run the check of each sink of sink-github: GET only
	UID      uint32 // the owner of the gate files: root (the test user in tests)

	Units  map[string]string // the units this binary carries
	Enable []string          // the units the README enables; NAME is the instance

	// Systemctl runs systemctl with args and returns its output; tests
	// give a fake.
	Systemctl func(ctx context.Context, args ...string) (string, error)
	// ReadAs reads the file path as the user uid, with the groups gids
	// (the first is the primary group); tests give a fake.
	ReadAs func(ctx context.Context, uid int, gids []int, path string) error
	// LookupUser finds a user of a channel; nil is os/user.Lookup.
	LookupUser func(name string) error
	// LookupIDs finds the uid and the gid of a user, for the check that no
	// two channels share one. nil is the host's users, and only root looks.
	LookupIDs func(name string) (uid, gid int, err error)
	// Remote checks that git can read the branch of an instance; nil is
	// git ls-remote with the deploy key and the pinned host key.
	Remote func(ctx context.Context, cfg *config.Instance, uid uint32) error

	Out io.Writer

	// BeforeEnable leaves out the checks that the units are enabled and
	// that the listener runs: pullgate bootstrap runs doctor so before it
	// enables them, and enables nothing when doctor finds a problem.
	BeforeEnable bool

	// Baseline is what the files are compared with, instead of the saved
	// baseline: the config instance runs doctor before it saves the new
	// one (DESIGN.md section 38). nil is the saved one.
	Baseline map[string]string

	// Public leaves out every check that reads a secret: the bot token,
	// Telegram, and git with the deploy key. /doctor from Telegram uses it
	// (RunPublic, code6x/pullgate#50).
	Public bool

	// asRoot makes the tests check what only root checks: that check_user
	// is not the listener user. As another user, check_user must be that
	// user (gate.ResolveSandbox).
	asRoot bool

	// Now is the clock of the drift checks; nil is time.Now (tests).
	Now func() time.Time
}

func (o *Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

const (
	listenUnit = "pullgate-listen.service"
	noAnswer   = "no answer" // of systemctl (Systemctl)
)

// plain are the units of Enable that work on a host with no bot. The others
// need listener.toml.
var plain = map[string]bool{"pullgate-apply@NAME.path": true, "pullgate-run@NAME.timer": true}

// The units that must be enabled. The others of Enable are optional.
var required = map[string]bool{
	listenUnit:                 true,
	"pullgate-apply@NAME.path": true,
	"pullgate-run@NAME.timer":  true,
}

type doc struct {
	noBot    bool // no listener.toml, and nothing needs one (noListener)
	owned    map[string]string
	o        *Options
	problems int
	keys     map[string][]string // deploy key path -> the instances that use it
	managers []string            // the manager instances ([instances]) checked
	configs  []string            // the config instances ([config]) checked
	lc       *config.Listener    // the listener config, when it is valid
	noGit    bool                // git is missing or too old: no other check runs it
}

func (d *doc) ok(what, text string) { _, _ = fmt.Fprintf(d.o.Out, "ok       %s: %s\n", what, text) }
func (d *doc) note(what, text string) {
	_, _ = fmt.Fprintf(d.o.Out, "note     %s: %s\n", what, text)
}
func (d *doc) problem(what, text string) {
	d.problems++
	_, _ = fmt.Fprintf(d.o.Out, "PROBLEM  %s: %s\n", what, oneLine(text))
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// Run runs every check and returns the number of problems.
func Run(ctx context.Context, o *Options) int {
	d := &doc{o: o}
	d.checkOwnedFiles()
	if o.Version == "dev" {
		d.note("version", "pullgate dev: a build without a version, so the units cannot be matched to a release")
	} else {
		d.ok("version", "pullgate "+o.Version)
	}
	d.updateLock()
	d.systemd(ctx)
	d.noGit = !d.git(ctx)
	// token_file may be empty: the example unit gives the token as a
	// systemd credential, which a root shell does not have. token checks it.
	lc, err := config.LoadListenerForUpdate(o.Listener, o.UID)
	switch {
	case err != nil && o.Public:
		// The error may quote a value of the config (api_url): from
		// Telegram, only where it is.
		d.problem("listener config", o.Listener+" is not valid or not safe. Fix: run pullgate doctor as root to see why")
	case errors.Is(err, fs.ErrNotExist) && config.NotThere(o.Listener):
		d.noListener(ctx)
	case err != nil:
		d.problem("listener config", err.Error())
	default:
		d.ok("listener config", o.Listener+" is valid, with the instances "+strings.Join(lc.Instances, ", "))
		d.lc = lc
		d.legacyListener(lc)
		if !slices.ContainsFunc(lc.Approvers, func(a config.Approver) bool { return a.Update }) {
			d.note("listener config", "no [[approver]] has update = true, so nobody can send /update or /add, or approve an update of pullgate or an add of an instance (/reboot needs reboot = true; the other commands work for every approver). Fix: to update or add from the chat, set update = true for the owner's [[approver]]")
		}
		d.passkeys(lc)
	}
	names, unchecked := []string{}, []string{}
	only := o.Names
	if o.Name != "" {
		only = []string{o.Name}
	}
	switch {
	case len(only) > 0:
		names = append(names, only...)
		for _, n := range only {
			if lc != nil && !slices.Contains(lc.Instances, n) {
				d.unlisted(n, true)
			}
		}
	case lc != nil:
		names = lc.Instances
		// A config that listener.toml does not list may run all the same.
		all, err := config.InstanceNames(o.ConfigDir)
		if err != nil {
			d.problem("listener config", "the instances of the host cannot be listed: "+err.Error()+". Fix: check "+o.ConfigDir)
		}
		for _, n := range all {
			if !slices.Contains(names, n) && d.unlisted(n, false) {
				unchecked = append(unchecked, n)
			}
		}
	case d.noBot:
		// No list says which ones run here: every config of the host. An
		// error was a problem above.
		names, _ = config.InstanceNames(o.ConfigDir)
	}
	d.units(ctx, names)
	var owners *spool.Owners
	if lc != nil {
		if ow, err := gate.ResolveOwners(lc.Updates.ListenerUser); err != nil {
			d.problem("listener user", err.Error())
		} else {
			owners = &ow
			d.listenerReads(ctx, lc, ow)
			d.otherBots(ctx, lc, d.token(ctx, lc, ow))
		}
	}
	if lc != nil && lc.Updates.TestServer != "" {
		d.note("updates", "[updates] test_server is set: pullgate update asks "+lc.Updates.TestServer+" for releases, and whoever can listen on that port can hide new releases. Use it only for tests. Fix: remove test_server from "+o.Listener)
	}
	if lc != nil && lc.Add.TestServer {
		d.note("add", "[add] test_server is on: /add may add recipes from http://127.0.0.1. Use it only for tests. Fix: remove test_server from the [add] table of "+o.Listener)
	}
	if lc != nil && lc.Add.Telegram {
		var ps []string
		for _, e := range lc.Add.TelegramAllow {
			ps = append(ps, e.Repo+" ("+e.SignerWorkflow+")")
		}
		d.note("add", "[add] telegram is on: an approver with update = true may send the fields of an add from the chat, for recipes of "+strings.Join(ps, ", ")+". Whoever controls that Telegram account can add an instance of these projects after a tap (THREAT-MODEL.md T40). To turn it off, remove telegram from the [add] table of "+o.Listener)
	}
	if lc != nil && !o.Public {
		d.updatesGH(ctx, lc)
	}
	if lc != nil {
		d.hostCheck(ctx, lc)
		d.reboot(lc)
	}
	d.plugins(ctx, lc, names)
	for _, n := range names {
		d.instance(ctx, n, owners)
	}
	for _, k := range slices.Sorted(maps.Keys(d.keys)) {
		if users := d.keys[k]; len(users) > 1 {
			d.note("deploy key", k+" is shared by the instances "+strings.Join(users, ", ")+". A new key for one of them breaks all of them at once: change the key in each config and on the git host together")
		}
	}
	end := "All checks passed"
	if d.problems > 0 {
		end = fmt.Sprintf("%d problem(s). Fix them as each line says, then run pullgate doctor again", d.problems)
	}
	if len(unchecked) > 0 {
		end += ". Not checked: " + strings.Join(unchecked, ", ") + ", in auto mode and not in " + o.Listener + ". To check them: pullgate doctor " + strings.Join(unchecked, ", pullgate doctor ")
	}
	_, _ = fmt.Fprintln(o.Out, end+".")
	return d.problems
}

// noListener looks at a host with no listener.toml. It has no bot (d.noBot)
// only when nothing of a bot is there, and no instance needs one
// (config.NeedsListener); else the missing file is a problem.
func (d *doc) noListener(ctx context.Context) {
	o := d.o
	bot := func(why string) {
		d.problem("listener config", "there is no "+o.Listener+", but "+why+". So nobody can approve. Fix: put the file back, or run pullgate bootstrap. A host with no bot: see the README")
	}
	if filepath.Clean(o.Listener) != filepath.Join(o.ConfigDir, "listener.toml") {
		d.problem("listener config", "there is no "+o.Listener+". Fix: give the path of listener.toml with --config")
		return
	}
	// Only a state that says "off" is off. For a unit that is not there, an
	// old systemctl has no answer to is-enabled, but show has one.
	en, _ := o.Systemctl(ctx, "is-enabled", listenUnit)
	if en == noAnswer {
		en, _ = o.Systemctl(ctx, "show", "--property=LoadState", listenUnit)
	}
	act, _ := o.Systemctl(ctx, "is-active", listenUnit)
	off := slices.Contains([]string{"disabled", "masked", "not-found", "LoadState=not-found"}, en)
	if !off || (act != "inactive" && act != "unknown") {
		bot(listenUnit + " is not off (systemctl says " + strconv.Quote(en) + " and " + strconv.Quote(act) + ")")
		return
	}
	names, err := config.InstanceNames(o.ConfigDir)
	if err != nil {
		d.problem("listener config", err.Error())
		return
	}
	if len(names) == 0 {
		d.problem("listener config", "there is no "+o.Listener+" and no instance in "+o.ConfigDir+": pullgate is not set up here. Fix: run pullgate bootstrap")
		return
	}
	for _, n := range names {
		c, err := config.Load(o.ConfigDir, n, o.UID)
		if err != nil {
			// instance says it. What a bot leaves counts all the same.
			c = &config.Instance{Name: n, Mode: config.ModeOff}
		}
		if err := c.NoBot(o.ConfigDir, o.StateDir); err != nil {
			bot(err.Error())
			return
		}
	}
	d.noBot = true
	d.note("listener config", "there is no "+o.Listener+", so this host has no bot: nothing is asked. An instance in auto mode works, and its messages go to the journal")
}

// unlisted says what holds for the instance name, which listener.toml does
// not list: no channel serves it (DESIGN.md section 13). One that asks can
// never apply; that is a problem only when doctor was asked about it (named),
// as its config may be a file that nothing runs. auto is true for one that may
// apply all the same.
func (d *doc) unlisted(name string, named bool) (auto bool) {
	o := d.o
	text := o.Listener + " does not list the instance " + name + ", so no channel serves it. Its messages go to the journal (journalctl -t pullgate shows them)"
	fix := "add it to instances, run pullgate listener accept, then restart the channel units"
	c, err := config.Load(o.ConfigDir, name, o.UID)
	switch {
	case err == nil && c.Mode == config.ModeAuto:
		d.note("listener config", text+". It is in auto mode, so it works without a channel. To get its messages: "+fix)
		return true
	case err == nil && c.Mode == config.ModeOff:
		d.note("listener config", text+". It is off")
	case named:
		d.problem("listener config", text+", and nobody can approve, so it applies nothing. Fix: "+fix+". Or run pullgate bootstrap with every instance of the host")
	case err != nil:
		d.note("listener config", text+". Its config is not valid: pullgate doctor "+name+" says why")
	default:
		d.note("listener config", text+", and nobody can approve, so it applies nothing. If it should run: "+fix)
	}
	return false
}

// units checks that the units of this version are installed, enabled
// where the README says so, and that the listener runs.
func (d *doc) units(ctx context.Context, names []string) {
	o := d.o
	fix := "copy it from contrib/systemd/ of version " + o.Version + " to " + o.UnitDir + ", then run systemctl daemon-reload"
	for _, n := range slices.Sorted(maps.Keys(o.Units)) {
		b, err := os.ReadFile(filepath.Join(o.UnitDir, n)) //nolint:gosec // a unit file, read only to compare
		switch {
		case errors.Is(err, fs.ErrNotExist) && d.noBot && n == listenUnit:
			d.ok("unit "+n, "not installed; this host has no bot")
		case errors.Is(err, fs.ErrNotExist):
			d.problem("unit "+n, "it is not installed in "+o.UnitDir+". Fix: "+fix)
		case err != nil:
			d.problem("unit "+n, err.Error()+". Fix: check "+o.UnitDir)
		case string(b) != o.Units[n]:
			d.note("unit "+n, "it differs from the unit of this version. If you did not change it on purpose: "+fix)
		default:
			d.ok("unit "+n, "installed, the same as in this version")
		}
	}
	if o.BeforeEnable {
		d.note("units", "not checked yet whether they are enabled and run: bootstrap enables them when every check passes")
		return
	}
	for _, e := range o.Enable {
		list := []string{e}
		if strings.Contains(e, "NAME") {
			list = nil
			for _, n := range names {
				list = append(list, strings.ReplaceAll(e, "NAME", n))
			}
		}
		for _, u := range list {
			out, _ := o.Systemctl(ctx, "is-enabled", u)
			switch {
			case d.noBot && !plain[e]:
				if strings.HasPrefix(out, "enabled") {
					d.note("unit "+u, "enabled, but it has no use on a host with no bot, and it may fail. To turn it off: systemctl disable --now "+u)
				}
			case out == "enabled":
				d.ok("unit "+u, "enabled")
			case required[e]:
				d.problem("unit "+u, "systemctl is-enabled says "+strconv.Quote(out)+". Fix: systemctl enable --now "+u)
			default:
				d.note("unit "+u, "not enabled (optional, see the README). To use it: systemctl enable --now "+u)
			}
		}
	}
	if d.noBot {
		return
	}
	out, _ := o.Systemctl(ctx, "is-active", listenUnit)
	if out == "active" {
		d.ok("unit pullgate-listen.service", "active")
	} else {
		d.problem("unit pullgate-listen.service", "systemctl is-active says "+strconv.Quote(out)+": no question reaches the owner. Fix: see journalctl -u pullgate-listen.service, then systemctl restart pullgate-listen.service")
	}
	d.otherChannels(ctx)
}

// otherChannels checks each channel after the first (DESIGN.md section
// 30, "More than one channel"): its user exists, and its unit
// pullgate-channel@NAME.service is enabled and runs.
func (d *doc) otherChannels(ctx context.Context) {
	if d.lc == nil || len(d.lc.Channels) < 2 {
		return
	}
	for i, ch := range d.lc.Channels[1:] {
		unit := "pullgate-channel@" + ch.Name + ".service"
		u := d.lc.ChannelUser(i + 1)
		if err := d.lookupUser(u); err != nil {
			d.problem("channel "+ch.Name, "its user "+u+" does not exist, so pullgate channel-exec does not start it. Fix: useradd --system --no-create-home "+u)
			continue
		}
		en, _ := d.o.Systemctl(ctx, "is-enabled", unit)
		act, _ := d.o.Systemctl(ctx, "is-active", unit)
		if en != "enabled" || act != "active" {
			d.problem("unit "+unit, "systemctl says "+strconv.Quote(en)+" and "+strconv.Quote(act)+": no question reaches the channel "+ch.Name+". Fix: systemctl enable --now "+unit+", and see journalctl -u "+unit)
			continue
		}
		d.ok("unit "+unit, "enabled and active: the channel "+ch.Name+" runs as "+u)
	}
}

func (d *doc) lookupUser(name string) error {
	if d.o.LookupUser != nil {
		return d.o.LookupUser(name)
	}
	_, err := user.Lookup(name)
	return err
}

// listenerReads checks that the listener user can read listener.toml
// (root, 0640 with its group, or 0644), and that both use the same spool.
func (d *doc) listenerReads(ctx context.Context, lc *config.Listener, ow spool.Owners) {
	if err := d.o.ReadAs(ctx, ow.ListenerUID, listenerGroups(ow), lc.Path); err != nil {
		d.problem("listener config", lc.Path+" cannot be read by the listener user, so the listener does not start: "+err.Error()+". Fix: chown root:"+strconv.Itoa(ow.ListenerGID)+" "+lc.Path+", chmod 0640 "+lc.Path+", and let others enter the directories above it (chmod 0755)")
	}
	if filepath.Clean(lc.SpoolDir) != filepath.Clean(d.o.SpoolDir) {
		d.problem("listener config", "spool_dir of "+lc.Path+" is "+lc.SpoolDir+", but root uses "+d.o.SpoolDir+", so no question reaches the listener. Fix: remove spool_dir from "+lc.Path+", or give doctor the same --spool-dir")
	}
}

// listenerGroups is the primary group of the listener user, then its
// other groups.
func listenerGroups(l spool.Owners) []int {
	gids := []int{l.ListenerGID}
	if lu, err := user.LookupId(strconv.Itoa(l.ListenerUID)); err == nil {
		if ids, err := lu.GroupIds(); err == nil {
			for _, s := range ids {
				// A number that the kernel would cut could be root's group.
				if g, err := config.ParseID(s); err == nil && g != l.ListenerGID {
					gids = append(gids, g)
				}
			}
		}
	}
	return gids
}

// tokenFile is the bot token file, and whether it is the systemd
// credential of the example unit (owned by root) rather than a token_file
// that the listener reads itself (owned by the listener user).
func (d *doc) tokenFile(lc *config.Listener) (string, bool) {
	if cd := os.Getenv("CREDENTIALS_DIRECTORY"); lc.TokenFile != "" && (cd == "" || !strings.HasPrefix(lc.TokenFile, cd+"/")) {
		return lc.TokenFile, false
	}
	return filepath.Join(d.o.ConfigDir, "bot-token"), true
}

// token checks the owner and the mode of the token file; with --telegram
// also the token and the chat, with Telegram. The token is never printed.
// It returns the ID of the bot when Telegram knew the token, else 0.
func (d *doc) token(ctx context.Context, lc *config.Listener, ow spool.Owners) int64 {
	if ch := lc.Channels[0]; ch.Plugin != config.ChannelTelegram {
		d.firstSecret(lc, ow)
		return 0
	}
	if d.o.Public {
		d.note("bot token", "not checked from the chat (it reads the token). Run pullgate doctor as root to check it")
		return 0
	}
	p, credential := d.tokenFile(lc)
	c := *lc
	c.TokenFile = p
	owner, fix := uint32(ow.ListenerUID), "token_file is read by the listener: it must be owned by the listener user, with mode 0600" //nolint:gosec // a uid fits in uint32
	if credential {
		owner, fix = d.o.UID, "the example unit gives "+p+" to the listener as a systemd credential: it must be owned by root, with mode 0600 (pullgate bootstrap writes it)"
	}
	tok, err := c.ReadToken(owner)
	if err != nil {
		d.problem("bot token", err.Error()+". Fix: "+fix)
		return 0
	}
	d.ok("bot token", p+": the owner and the mode are right")
	if !d.o.Telegram {
		d.note("telegram", "not checked; run pullgate doctor --telegram to check the token and the chat with Telegram")
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tg := telegram.New(lc.APIURL, tok)
	me, err := tg.GetMe(ctx)
	if err != nil {
		d.problem("telegram", "getMe failed: "+err.Error()+". Fix: check the token with BotFather and the network of the host")
		return 0
	}
	d.ok("telegram", "the token works (bot @"+me.Username+")")
	d.chats(ctx, tg, lc, lc.Channels[0].Name, lc.ChatID, lc.PrivateChats, "telegram")
	return me.ID
}

// firstSecret checks the secret of a first channel that is not
// channel-telegram: only the owner and the mode. Root never reads it, and
// only the plugin knows what it holds.
func (d *doc) firstSecret(lc *config.Listener, ow spool.Owners) {
	what := "secret of the channel " + lc.Channels[0].Name
	if d.o.Public {
		d.note(what, "not checked from the chat. Run pullgate doctor as root to check it")
		return
	}
	p, credential := d.tokenFile(lc)
	owner, fix := uint32(ow.ListenerUID), "secret_file is read by the channel: it must be owned by the listener user, with mode 0600" //nolint:gosec // a uid fits in uint32
	if credential {
		owner, fix = d.o.UID, "pullgate-listen.service gives "+p+" to the channel as the systemd credential bot-token, and does not start without the file: it must be owned by root, with mode 0600 (an empty file when the plugin needs no secret)"
	}
	d.secretFile(what, p, owner, fix)
}

// secretFile checks the owner and the mode of a channel's secret, without
// reading it.
func (d *doc) secretFile(what, p string, owner uint32, fix string) {
	if err := safedir.CheckFile(p, owner, true); err != nil {
		d.problem(what, err.Error()+". Fix: "+fix)
		return
	}
	d.ok(what, p+": the owner and the mode are right")
}

// chats checks the chat of a Telegram channel: its chat_id, or with
// private_chats the private chat of each of its approvers. A group gets a
// note: its members read every question, reply and approver name.
func (d *doc) chats(ctx context.Context, tg *telegram.Client, lc *config.Listener, channel string, chatID int64, private bool, what string) {
	if !private {
		ch, err := tg.GetChat(ctx, chatID)
		if err != nil {
			d.problem(what, "getChat failed for chat_id of the channel "+channel+" in "+lc.Path+": "+err.Error()+". Fix: send /start to the bot in your private chat, or run pullgate bootstrap to pair again")
			return
		}
		d.ok(what, "the bot can reach the chat of the channel "+channel+" ("+ch.Type+")")
		if ch.Type == "group" || ch.Type == "supergroup" {
			d.note(what, "the chat of the channel "+channel+" is a "+ch.Type+": every member reads each question, reply and approver name, and whoever can add members can add readers. Only approvers can tap. Fix, if that matters: set private_chats = true instead of chat_id, and pair each approver with pullgate approver pair NAME --channel "+channel)
		}
		return
	}
	// private_chats: the private chat of each approver of the channel.
	for _, a := range lc.Approvers {
		if a.Channel != channel {
			continue
		}
		id, err := strconv.ParseInt(a.ID, 10, 64)
		if err != nil {
			continue // the loader refuses it
		}
		ch, err := tg.GetChat(ctx, id)
		switch {
		case err != nil:
			d.problem(what, "getChat failed for the private chat of the approver "+a.Name+" (private_chats of the channel "+channel+" in "+lc.Path+"): "+err.Error()+". Fix: the approver sends /start to the bot once, in a private chat")
		case ch.Type != "private":
			d.problem(what, "the chat of the approver "+a.Name+" is a "+ch.Type+", not a private chat. Fix: check the id of the [[approver]] in "+lc.Path)
		default:
			d.ok(what, "the bot can reach the private chat of the approver "+a.Name+" (channel "+channel+")")
		}
	}
}

// otherBots checks the secret of each channel after the first: its owner
// and mode. For a Telegram channel it checks with --telegram also the bot
// and its chats. Two channels with one bot is a problem: one bot has one
// reader, so taps get lost. firstBot is the bot of the first channel, 0
// when it is not known. No secret is printed.
func (d *doc) otherBots(ctx context.Context, lc *config.Listener, firstBot int64) {
	if d.o.Public || len(lc.Channels) < 2 {
		return
	}
	bots := map[int64]string{}
	if firstBot != 0 {
		bots[firstBot] = lc.Channels[0].Name
	} else if d.o.Telegram && lc.Channels[0].Plugin == config.ChannelTelegram {
		d.note("telegram", "the bot of the channel "+lc.Channels[0].Name+" is not known (see above), so the other channels are not compared with it")
	}
	for i := 1; i < len(lc.Channels); i++ {
		ch := lc.Channels[i]
		isTelegram := ch.Plugin == config.ChannelTelegram
		what := "secret of the channel " + ch.Name
		if isTelegram {
			what = "telegram " + ch.Name
		}
		c := *lc
		c.TokenFile = ch.SecretFile
		owner := d.o.UID // the systemd credential of pullgate-channel@NAME.service
		fix := "the unit pullgate-channel@" + ch.Name + ".service reads it as a systemd credential: it must be owned by root, with mode 0600"
		if ch.SecretFile == "" {
			c.TokenFile = filepath.Join(d.o.ConfigDir, "channel-"+ch.Name+".secret")
		} else {
			if d.o.LookupUser != nil && d.o.LookupUser(lc.ChannelUser(i)) != nil {
				continue // otherChannels names the missing user
			}
			u, err := user.Lookup(lc.ChannelUser(i))
			if err != nil {
				d.problem(what, "the user "+lc.ChannelUser(i)+" of the channel does not exist, so its secret_file cannot be checked. Fix: useradd --system --no-create-home "+lc.ChannelUser(i))
				continue
			}
			uid, err := config.ParseID(u.Uid)
			if err != nil {
				d.problem(what, "the user "+u.Username+" has the uid "+u.Uid+", which is not a number that pullgate can use. Fix: give the channel a user with a normal uid")
				continue
			}
			owner = uint32(uid) //nolint:gosec // ParseID checked the range
			fix = "secret_file is read by the channel's user " + u.Username + ": it must be owned by that user, with mode 0600"
		}
		if !isTelegram {
			d.secretFile(what, c.TokenFile, owner, fix)
			continue
		}
		if !d.o.Telegram {
			// Only the owner and the mode: the token is read only for
			// --telegram.
			if err := safedir.CheckFile(c.TokenFile, owner, true); err != nil {
				d.problem(what, "the bot token: "+err.Error()+". Fix: "+fix)
				continue
			}
			d.ok(what, c.TokenFile+": the owner and the mode of the bot token are right")
			continue
		}
		tok, err := c.ReadToken(owner)
		if err != nil {
			d.problem(what, err.Error()+". Fix: "+fix)
			continue
		}
		api, _ := ch.Settings["api_url"].(string)
		if api == "" {
			api = "https://api.telegram.org"
		}
		tg := telegram.New(api, tok)
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		me, err := tg.GetMe(cctx)
		if err != nil {
			cancel()
			d.problem(what, "getMe failed: "+err.Error()+". Fix: check the token with BotFather and the network of the host")
			continue
		}
		if other, ok := bots[me.ID]; ok {
			cancel()
			d.problem(what, "the channels "+other+" and "+ch.Name+" use the same bot @"+me.Username+": one bot has one reader, so taps and commands get lost. Fix: make one more bot with BotFather for the channel "+ch.Name+", and put its token in "+c.TokenFile)
			continue
		}
		bots[me.ID] = ch.Name
		d.ok(what, "the token works (bot @"+me.Username+")")
		private, _ := ch.Settings["private_chats"].(bool)
		chat, _ := ch.Settings["chat_id"].(int64)
		d.chats(cctx, tg, lc, ch.Name, chat, private, what)
		cancel()
	}
}

// want is one path with the owner, group and mode that DESIGN.md section 4
// gives it. gid -1: any group.
type want struct {
	path     string
	uid, gid int
	mode     fs.FileMode
	file     bool // a regular file; else a directory
}

// Want is a directory with the owner and the mode that DESIGN.md section
// 4 gives it.
type Want struct {
	Path string
	UID  int
	Mode fs.FileMode
}

// BaseDirs are the directories that pullgate bootstrap makes and doctor
// checks: the config, the state and the spool, owned by uid (root).
func BaseDirs(configDir, stateDir, spoolDir string, uid int) []Want {
	return []Want{{configDir, uid, 0o755}, {stateDir, uid, 0o711}, {spoolDir, uid, 0o755}}
}

// ReadBack checks the type, the owner and the mode of w as doctor does.
func ReadBack(w Want) error {
	return readBack(want{path: w.Path, uid: w.UID, gid: -1, mode: w.Mode})
}

// instance checks one instance: its config and gate files, its users, the
// owners and modes of its directories as read back, that the listener can
// read its outbox, and that git can read its repo.
func (d *doc) instance(ctx context.Context, name string, ow *spool.Owners) {
	o := d.o
	what := "instance " + name
	if config.ValidName(name) {
		d.checkOwnedFile(name+".key", false, fixKey)
		d.checkOwnedFile(name+".known_hosts", false, fixHosts)
	}
	cfg, err := config.Load(o.ConfigDir, name, o.UID)
	if err != nil && o.Public {
		// The error may quote a value of the config (the repo url): from
		// Telegram, only where it is.
		d.problem(what, filepath.Join(o.ConfigDir, name+".toml")+" is not valid or not safe. Fix: run pullgate doctor "+name+" as root to see why")
		return
	}
	if err != nil {
		msg := err.Error()
		if !strings.Contains(msg, "Fix") {
			msg += ". Fix: make " + filepath.Join(o.ConfigDir, name+".toml") + " as the README says (section Config), owned by root, mode 0600"
		}
		d.problem(what, msg)
		return
	}
	if want, ok := d.owned[name+".toml"]; ok && cfg.Mode != want {
		d.note("bootstrap drift", cfg.Path+" mode"+ownedFix+fixMode)
	}
	env, err := gate.New(cfg, o.StateDir, o.SpoolDir, o.UID, slog.New(slog.DiscardHandler), io.Discard)
	if err != nil {
		d.problem(what, err.Error())
		return
	}
	if (o.UID == 0 || o.asRoot) && (env.Sandbox.UID == env.Owners.ListenerUID || env.Sandbox.GID == env.Owners.ListenerGID) {
		// gate.New refuses this as root already; said here in its own words.
		d.problem(what, "check_user "+cfg.Commands.CheckUser+" is the listener user or has its group: a check that is taken over could write approvals (THREAT-MODEL.md T2). Fix: set [commands] check_user to its own user, such as pullgate-check-"+name)
		return
	}
	if d.lc != nil {
		// Root refuses to run an instance that nobody can approve
		// (DESIGN.md section 30).
		a, err := config.ApprovalFor(cfg, d.lc)
		if err != nil {
			d.problem(what, err.Error())
			return
		}
		if slices.Contains(d.lc.Instances, name) {
			d.ok(what, "approvals: level "+a.Level+", on the channels "+strings.Join(a.Channels, ", "))
		}
	}
	d.ok(what, cfg.Path+" is valid; its files, its programs and check_user "+cfg.Commands.CheckUser+" pass the checks")
	d.checkSandbox(ctx, cfg, env)
	if cfg.Repo.Dir != "" {
		d.ok(what, "it acts only on the folder "+cfg.Repo.Dir+" of the repo ([repo] dir); pullgate status "+name+" shows the commit it acted on")
	}
	if cfg.Config != nil {
		d.ok(what, "the config instance: it changes the config of this host from "+cfg.Repo.Dir+" of its repo, after a tap of an approver with update = true")
		d.configs = append(d.configs, name)
		if len(d.configs) == 2 {
			d.problem(what, "the instances "+strings.Join(d.configs, " and ")+" are both config instances ([config]); a host has one, and until then neither asks. Fix: remove [config] from all but one")
		}
	}
	if m := cfg.Instances; m != nil {
		d.manager(ctx, what, cfg)
		d.managers = append(d.managers, name)
		if len(d.managers) == 2 {
			d.problem(what, "the instances "+strings.Join(d.managers, " and ")+" are both managers ([instances]); a host has one manager, else both may add the same name. Fix: remove [instances] from all but one")
		}
	}
	if k := cfg.Repo.DeployKey; filepath.IsAbs(k) { // else no path: maybe a pasted key
		if d.keys == nil {
			d.keys = map[string][]string{}
		}
		d.keys[k] = append(d.keys[k], name)
	}
	if ow != nil && (ow.ListenerUID != env.Owners.ListenerUID || ow.ListenerGID != env.Owners.ListenerGID) {
		d.problem(what, "[listener] user of "+cfg.Path+" is not the listener user of "+o.Listener+" (updates.listener_user). Fix: give both the same user")
	}
	u, l := int(o.UID), env.Owners
	sd := state.Dir{Path: filepath.Join(o.StateDir, name)}
	sp := env.Spool
	var list []want
	for _, b := range BaseDirs(o.ConfigDir, o.StateDir, o.SpoolDir, u) {
		list = append(list, want{b.Path, b.UID, -1, b.Mode, false})
	}
	list = append(list, []want{
		{sd.Path, u, -1, 0o711, false},
		{sd.Repo(), u, -1, 0o700, false},
		{sd.Trees(), u, -1, 0o711, false},
		{sd.DriftDir(), u, -1, 0o700, false},
		{sd.StateFile(), u, -1, 0o600, true},
		{filepath.Dir(sp.Outbox()), u, -1, 0o755, false},
		{sp.Outbox(), u, l.ListenerGID, 0o770, false},
		{sp.Inbox(), l.ListenerUID, l.ListenerGID, 0o700, false},
		{sp.CheckDir(), l.ListenerUID, l.ListenerGID, 0o700, false},
		{sp.Receipts(), l.ListenerUID, l.ListenerGID, 0o700, false},
	}...)
	missing, bad := []string{}, false
	for _, w := range list {
		err := readBack(w)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			missing = append(missing, w.path)
		case err != nil:
			bad = true
			d.problem(what, strings.ReplaceAll(err.Error(), "@NAME.", "@"+name+"."))
		}
	}
	if len(missing) > 0 {
		d.note(what, "not made yet: "+strings.Join(missing, ", ")+". The first run makes them: systemctl start pullgate-run@"+name+".service")
	}
	if !bad {
		d.ok(what, "the owners and the modes of the state and the spool, as read back, are right")
	}
	// The state file is a regular file of root, so it is safe to read.
	d.watch(ctx, what, cfg, env, !bad)
	d.outbox(ctx, name, sp, l)
	d.github(env)
	d.drift(ctx, what, cfg, env, sd)
	d.boot(ctx, what, cfg)
	if o.Public {
		d.note(what, "git and the deploy key not checked from the chat. Run pullgate doctor as root to check them")
		return
	}
	if d.noGit {
		d.note(what, "git and the deploy key not checked: see the problem of git above")
		return
	}
	remote := o.Remote
	if remote == nil {
		remote = lsRemote
	}
	if err := remote(ctx, cfg, o.UID); err != nil {
		fix := "Fix: check url and branch in [repo] of " + cfg.Path
		if local, _ := gitx.LocalPath(cfg.Repo.URL); local == "" {
			fix += ", that the deploy key " + cfg.Repo.DeployKey + " is added to the repo (read-only), and that " + cfg.Repo.KnownHosts + " holds the host key of the git server"
		}
		d.problem(what, "git cannot read the branch "+cfg.Repo.Branch+" of "+cfg.Repo.URL+": "+err.Error()+". "+fix)
	} else {
		d.ok(what, "git can read the branch "+cfg.Repo.Branch+" with the deploy key and the pinned host key")
	}
}

// readBack reads the owner and the mode of w.path, without following a
// symlink, and compares them with w.
func readBack(w want) error {
	fi, err := os.Lstat(w.path)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: no owner", w.path)
	}
	got := fi.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
	if w.file != fi.Mode().IsRegular() || (!w.file && !fi.IsDir()) {
		return fmt.Errorf("%s is a %s, not a %s. Fix: move it away; the next run makes it again", w.path, fi.Mode().Type(), map[bool]string{true: "regular file", false: "directory"}[w.file])
	}
	if int(st.Uid) != w.uid || (w.gid >= 0 && int(st.Gid) != w.gid) || got != w.mode {
		g := "any group"
		if w.gid >= 0 {
			g = "group " + strconv.Itoa(w.gid)
		}
		return fmt.Errorf("%s has owner %d, group %d, mode %s%s; DESIGN.md section 4 wants owner %d, %s, mode %s. "+
			"Fix: chown and chmod it so (pullgate bootstrap sets the base directories, systemctl start pullgate-run@NAME.service the others); if they stay wrong, the file system or the unit changes them (check RestrictSUIDSGID, CAP_CHOWN and the mount options)",
			w.path, st.Uid, st.Gid, got, symlinkNote(fi), w.uid, g, w.mode)
	}
	return nil
}

func symlinkNote(fi fs.FileInfo) string {
	if fi.Mode()&fs.ModeSymlink != 0 {
		return " (a symlink)"
	}
	return ""
}

// outbox writes a test file to the outbox as root does, and reads it as
// the listener user: the check that issue #19 was missing.
func (d *doc) outbox(ctx context.Context, name string, sp spool.Dirs, l spool.Owners) {
	what := "instance " + name
	if _, err := os.Lstat(sp.Outbox()); err != nil {
		return // not made yet: said above
	}
	p, err := sp.WriteDoctorTest(l.ListenerGID)
	if err != nil {
		d.problem(what, "root cannot write to the outbox: "+err.Error())
		return
	}
	defer func() { _ = sp.RemoveDoctorTest(p) }()
	if err := d.o.ReadAs(ctx, l.ListenerUID, listenerGroups(l), p); err != nil {
		d.problem(what, "the listener user cannot read a file in "+sp.Outbox()+" that root wrote, so no question would reach the owner: "+err.Error()+". Fix: run systemctl start pullgate-run@"+name+".service to fix the modes, and check that the outbox has the group of the listener user")
		return
	}
	d.ok(what, "the listener user can read the outbox")
}

// lsRemote runs git ls-remote for the branch of cfg, as a run fetches:
// with the deploy key and the pinned host key, in a new temporary home.
func lsRemote(ctx context.Context, cfg *config.Instance, uid uint32) error {
	local, err := gitx.LocalPath(cfg.Repo.URL)
	if err != nil {
		return err
	}
	if local != "" {
		if err := safedir.CheckTree(local, uid); err != nil {
			return fmt.Errorf("the local repo %s is not safe for root: %w", local, err)
		}
	}
	tmp, err := os.MkdirTemp("", "pullgate-doctor-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	g := &gitx.Git{Dir: filepath.Join(tmp, "probe.git"), Home: tmp, UID: uid, Key: cfg.Repo.DeployKey, KnownHosts: cfg.Repo.KnownHosts, Timeout: 30 * time.Second}
	if err := g.Init(ctx); err != nil {
		return err
	}
	out, err := g.Run(ctx, "ls-remote", "--heads", "--", cfg.Repo.URL, "refs/heads/"+cfg.Repo.Branch)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return errors.New("the branch does not exist")
	}
	return nil
}

// Systemctl runs the systemctl of the system and returns its first line.
func Systemctl(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, hostcheck.Systemctl(), args...) //nolint:gosec // systemctl of the system
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "SYSTEMD_PAGER=", "SYSTEMD_COLORS=0"}
	out, err := cmd.Output()
	s := strings.TrimSpace(string(out))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if s == "" && err != nil {
		s = noAnswer
	}
	return s, err
}

// ReadAsCommand is the hidden command that ReadAs starts: it reads one
// byte of the file in its argument.
const ReadAsCommand = "_doctor-read"

// ReadAs starts this binary as the user uid with the groups gids, and
// lets it read the file path (ReadAsCommand). It needs root.
func ReadAs(ctx context.Context, uid int, gids []int, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/proc/self/exe", ReadAsCommand, path) //nolint:gosec // this binary; the path is the test file of WriteDoctorTest
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	cmd.Dir = "/"
	groups := make([]uint32, 0, len(gids))
	for _, g := range gids {
		groups = append(groups, uint32(g)) //nolint:gosec // a gid fits in uint32
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: groups[0], Groups: groups}} //nolint:gosec // a uid fits in uint32
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		if s := strings.TrimSpace(errOut.String()); s != "" {
			return errors.New(oneLine(s))
		}
		return err
	}
	return nil
}

// ReadOne is the body of ReadAsCommand. It reads one byte of the file
// (the outbox test file, or listener.toml) and prints nothing of it.
// Doctor starts it as the listener user, so it reads only what the
// listener can read.
func ReadOne(path string) error {
	if !filepath.IsAbs(path) {
		return errors.New("not an absolute path")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // run as the listener user; prints nothing
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = f.Read(make([]byte, 1))
	return err
}

// LegacyGitHubUntil is the last day that the old [github] block works.
const LegacyGitHubUntil = "2027-06-30"

// github names the old [github] block and prints the [[sink]] that
// replaces it (DESIGN.md section 22). Until it is replaced, the block
// runs as the sink github of sink-github, as root.
func (d *doc) github(env *gate.Env) {
	g := env.Cfg.GitHub
	if g == nil {
		return
	}
	what := "github " + env.Cfg.Name
	if hiddenByDeliver(g.TokenFile) {
		d.problem(what, "[github] is the old form of the GitHub deployments, and its token file "+g.TokenFile+" is in a folder that pullgate-deliver@"+env.Cfg.Name+".service cannot see (ProtectHome=yes, PrivateTmp=yes). Fix: move it to /etc/pullgate/"+env.Cfg.Name+".github-token (root, mode 0600), set token_file to that path, then run pullgate doctor again")
		return
	}
	if err := sinkgithub.CheckRootSecret(g.TokenFile, d.o.UID); err != nil {
		// No chown or chmod advice for a file that fails its checks: on
		// a link it would change the target.
		why, _, _ := strings.Cut(err.Error(), ". Fix:")
		d.problem(what, "[github] is the old form of the GitHub deployments, and its token file fails its checks: "+why+". Fix: write the token to a new regular file in /etc/pullgate, owned by root, mode 0600, set token_file to it, then run pullgate doctor again")
		return
	}
	// A copy for pullgate-sink: the old file stays root's, so the old
	// block works until the edit.
	nf := migrationTokenFile(env.Cfg.Name, g.TokenFile)
	d.note(what, "[github] is the old form of the GitHub deployments. It still works until "+LegacyGitHubUntil+", as the sink github of plugin "+config.LegacyGitHubPlugin+", run as root. Fix: first run: useradd --system --no-create-home --shell /usr/sbin/nologin "+sink.DefaultUser+"; { test ! -e "+shellQuote(nf)+" && install -o "+sink.DefaultUser+" -g "+sink.DefaultUser+" -m 0600 -- "+shellQuote(g.TokenFile)+" "+shellQuote(nf)+"; } || echo "+shellQuote(nf+" is there already: check whose it is; it was not overwritten"))
	explicit := 0
	for _, s := range env.Cfg.Sinks {
		if !s.Legacy {
			explicit++
		}
	}
	if explicit >= config.MaxSinks {
		d.note(what, fmt.Sprintf("%s has %d [[sink]] blocks, the most there may be: remove one in the same edit, or the new one is one too many", env.Cfg.Path, explicit))
	}
	d.note(what, "then, in one edit of "+env.Cfg.Path+", remove the [github] block and add these lines:")
	for _, l := range LegacyGitHubSink(g, nf) {
		d.note(what, "  "+l)
	}
	d.note(what, "after that, this instance does not use the old token file "+g.TokenFile+": remove it when no other instance names it")
}

// legacyListener names the old keys of listener.toml and prints the
// [[channel]] and [[approver]] that replace them (DESIGN.md section 30).
func (d *doc) legacyListener(lc *config.Listener) {
	if !lc.Legacy {
		return
	}
	const what = "listener config"
	if d.o.Public {
		// The new form holds the chat and the user ID: only where it is.
		d.note(what, "owner_id, chat_id, api_url and token_file are the old form of [[channel]] and [[approver]]. They keep working until at least "+config.LegacyUntil+". Run pullgate doctor as root to see the new form")
		return
	}
	d.note(what, lc.Path+": owner_id, chat_id, api_url and token_file are the old form of [[channel]] and [[approver]]. They keep working until at least "+config.LegacyUntil+" and for six releases after 0.12.0. Fix: in one edit, remove these four keys and add these lines at the end of the file (the same channel, and the owner as an approver with update = true):")
	for _, l := range strings.Split(strings.TrimRight(lc.NewForm(), "\n"), "\n") {
		d.note(what, "  "+l)
	}
}

// migrationTokenFile is the token file that the migration of the old
// block writes: NewGitHubTokenFile, or, when the old token file is there
// already, another name, so the steps never copy a file onto itself or
// remove the live token.
func migrationTokenFile(name, old string) string {
	nf := NewGitHubTokenFile(name)
	if filepath.Clean(old) == nf {
		nf += "-new"
	}
	return nf
}

// NewGitHubTokenFile is the token file of the [[sink]] that replaces the
// [github] block of instance name.
func NewGitHubTokenFile(name string) string { return "/etc/pullgate/" + name + ".sink-github-token" }

// LegacyGitHubSink are the lines of the [[sink]] that replaces g, with
// the token in secretFile.
func LegacyGitHubSink(g *config.GitHub, secretFile string) []string {
	set := "settings = { repository = " + tomlQuote(g.Repository) + ", environment = " + tomlQuote(g.Environment)
	if g.APIURL != "" {
		set += ", api_url = " + tomlQuote(g.APIURL)
	}
	return []string{
		"[[sink]]",
		"name = " + tomlQuote(config.LegacyGitHubSink),
		"plugin = " + tomlQuote(config.LegacyGitHubPlugin),
		"secret_file = " + tomlQuote(secretFile),
		set + " }",
	}
}

// hiddenByDeliver reports a path that ProtectHome=yes or PrivateTmp=yes
// of pullgate-deliver@.service hides.
func hiddenByDeliver(p string) bool { return hiddenIn(deliverHidden, p) }

// deliverHidden are the folders that pullgate-deliver@.service hides
// (tests leave out /tmp, where their files are).
var deliverHidden = DeliverHidden

// DeliverHidden are the folders that pullgate-deliver@.service hides.
var DeliverHidden = []string{"/root", "/home", "/run/user", "/tmp", "/var/tmp"}

func hiddenIn(dirs []string, p string) bool {
	for _, d := range dirs {
		if p == d || strings.HasPrefix(p, d+"/") {
			return true
		}
	}
	return false
}

// tomlQuote is s as a TOML basic string.
func tomlQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, "\\u%04X", r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// shellQuote is s as one word of sh: in single quotes.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func mustJSON(m map[string]any) json.RawMessage {
	if m == nil {
		return json.RawMessage("{}")
	}
	b, err := json.Marshal(m)
	if err != nil {
		return json.RawMessage("null")
	}
	return b
}

// manager checks a manager instance (DESIGN.md section 23): ask mode,
// on_failure = "pause", its gh, and its allow list.
func (d *doc) manager(ctx context.Context, what string, cfg *config.Instance) {
	m := cfg.Instances
	if err := instances.Refuse(cfg); err != nil {
		d.problem(what, err.Error())
	} else {
		d.ok(what, "a manager: it adds instances from "+cfg.Repo.Dir+"/instances.toml of the host repo, in ask mode with on_failure = \"pause\"")
	}
	f := &recipe.Fetcher{GH: m.GH, UID: d.o.UID, GHRule: verifierRule}
	if err := f.CheckGH(ctx); err != nil {
		fix := ". Fix: install gh " + recipe.GHMinVersion + " or newer as a file of root, and set [instances] gh to its path"
		if m.GH == "" {
			fix = ""
		}
		d.problem(what, "the manager checks each recipe with gh: "+err.Error()+fix)
	} else {
		d.ok(what, "gh "+f.GHPath()+" can check the recipes, through the verifier "+verify.GH+" "+verifygh.Version)
	}
	var allowed []string
	for _, a := range m.Allow {
		allowed = append(allowed, a.Repo)
	}
	if len(allowed) == 0 {
		d.note(what, "[instances] allow is empty, so the manager adds nothing. Fix: add the projects whose recipes it may add to "+cfg.Path)
	} else {
		d.ok(what, "it may add recipes of "+strings.Join(allowed, ", "))
	}
	if m.TestServer {
		d.note(what, "[instances] test_server is on: recipes on http://127.0.0.1 may be added. Use it only for tests")
	}
}

// systemdVersion and checkUserGroups are of gate; tests give fakes.
var (
	systemdVersion  = gate.SystemdVersion
	checkUserGroups = gate.CheckUserGroups
)

// checkSandbox prints the line of the sandbox of check and summary
// (check_sandbox, DESIGN.md section 11).
func (d *doc) checkSandbox(ctx context.Context, cfg *config.Instance, env *gate.Env) {
	k := cfg.Commands
	if !k.Systemd() {
		d.note("check sandbox", "default (the check user can read the whole system and use the network). For a stronger sandbox, set check_sandbox = \"systemd\" in [commands]")
		return
	}
	v, err := systemdVersion(ctx)
	switch {
	case err != nil:
		d.problem("check sandbox", "systemd: its version cannot be read ("+err.Error()+"), so every check and summary may fail. Fix: install systemd "+strconv.Itoa(gate.MinSystemd)+" or newer, or set check_sandbox = \"default\"")
		return
	case v < gate.MinSystemd:
		d.problem("check sandbox", "systemd: this host has systemd "+strconv.Itoa(v)+", but check_sandbox = \"systemd\" needs systemd "+strconv.Itoa(gate.MinSystemd)+" or newer (PrivateIPC=), so every check and summary fails. Fix: update systemd, or set check_sandbox = \"default\"")
		return
	}
	for key, argv := range map[string][]string{"check": k.Check, "summary": k.Summary} {
		if len(argv) == 0 {
			continue
		}
		if h := env.HiddenProgram(argv[0]); h != "" {
			d.problem("check sandbox", "the program of [commands] "+key+" is in "+h+" (or links there), which the transient unit of check_sandbox = \"systemd\" cannot see, so it cannot start. Fix: move it out of pullgate's folders and /run, for example to /usr/local/lib")
			return
		}
	}
	if err := checkUserGroups(env.Sandbox.UID); err != nil {
		d.problem("check sandbox", err.Error())
		return
	}
	net := "no network"
	if k.SandboxNetwork {
		net = "with network (check_network = true)"
	}
	d.ok("check sandbox", fmt.Sprintf("systemd (%s, %s, %d tasks)", net, k.SandboxMemoryText, k.SandboxTasks))
}

// boot checks an apply that ends with a reboot (DESIGN.md section 10):
// with [commands] reboot, pullgate-boot@NAME.service must be enabled, or
// no health runs after the boot and the apply never ends.
func (d *doc) boot(ctx context.Context, what string, cfg *config.Instance) {
	o := d.o
	unit := "pullgate-boot@" + cfg.Name + ".service"
	set := len(cfg.Commands.Reboot) > 0
	enabled, known := false, false
	if o.Systemctl != nil && !o.BeforeEnable {
		out, _ := o.Systemctl(ctx, "is-enabled", unit)
		switch out {
		case "enabled":
			// enabled-runtime is gone after the reboot that needs it.
			enabled, known = true, true
		case "enabled-runtime", "disabled", "masked", "masked-runtime", "static", "indirect", "linked", "linked-runtime", "alias", "generated", "transient", "not-found":
			known = true
		}
	}
	switch {
	case set && known && !enabled:
		d.problem(what, "[commands] reboot is set, but "+unit+" is not enabled, so no health runs after the boot and an apply that ends with a reboot never ends. Fix: systemctl enable "+unit)
	case set && enabled:
		d.ok(what, "reboot: an apply may end with a reboot; "+unit+" is enabled")
	case set:
		d.note(what, "reboot: an apply may end with a reboot; whether "+unit+" is enabled is not known. Fix: check systemctl is-enabled "+unit)
	case enabled:
		d.note(what, unit+" is enabled, but [commands] reboot is not set, so it only ends an apply that was staged before reboot was removed. Fix: set reboot in "+cfg.Path+", or, once pullgate status "+cfg.Name+" shows no phase boot, systemctl disable "+unit)
	}
	if set && cfg.Mode == config.ModeAuto {
		d.note(what, "mode is auto and [commands] reboot is set: every commit is applied with no tap, so a push can reboot the host (THREAT-MODEL.md T33). Fix: use mode = \"ask\" if that is not what you want")
	}
}

// DriftPeriod is the period of pullgate-drift@.timer. A last drift run
// older than three periods gets a note.
const DriftPeriod = time.Hour

// drift checks the drift report of an instance (DESIGN.md section 25):
// the timer matches [commands] drift, and the last result and its age.
func (d *doc) drift(ctx context.Context, what string, cfg *config.Instance, env *gate.Env, sd state.Dir) {
	o := d.o
	timer := "pullgate-drift@" + cfg.Name + ".timer"
	set := len(cfg.Commands.Drift) > 0
	enabled, known := false, false
	if o.Systemctl != nil && !o.BeforeEnable {
		out, _ := o.Systemctl(ctx, "is-enabled", timer)
		// Only a state that systemctl names is known. No answer (a
		// timeout, no bus: Systemctl says "no answer") gives no note.
		switch out {
		case "enabled", "enabled-runtime":
			enabled, known = true, true
		case "disabled", "masked", "masked-runtime", "static", "indirect", "linked", "linked-runtime", "alias", "generated", "transient", "not-found":
			known = true
		}
	}
	switch {
	case set && known && !enabled:
		d.note(what, "[commands] drift is set, but "+timer+" is not enabled, so no drift run happens. Fix: systemctl enable --now "+timer)
	case !set && enabled:
		d.note(what, timer+" is enabled, but [commands] drift is not set, so each drift run does nothing. Fix: set drift in "+cfg.Path+", or systemctl disable --now "+timer)
	}
	if !set {
		d.ok(what, "drift: no drift command ([commands] drift is not set)")
		return
	}
	rec, err := sd.LoadDrift()
	if err != nil {
		d.problem(what, err.Error())
		return
	}
	line := env.DriftLine()
	switch {
	case rec.RunAt.IsZero():
		d.note(what, "drift: "+line)
	case enabled && o.now().Sub(rec.RunAt) > 3*DriftPeriod:
		d.note(what, "drift: the last drift run was "+o.now().Sub(rec.RunAt).Round(time.Minute).String()+" ago, more than three timer periods: "+line+". Fix: see journalctl -u pullgate-drift@"+cfg.Name+".service")
	default:
		d.note(what, "drift: "+line+", "+o.now().Sub(rec.RunAt).Round(time.Minute).String()+" ago")
	}
}

// plugins checks the plugin catalog (DESIGN.md section 27): the file,
// each plugin file and its SHA-256, the user of each operation, and,
// but for /doctor from Telegram, the answer of describe. A builtin
// plugin is checked only when an instance uses it. Then it checks the
// sinks of each instance (DESIGN.md section 28).
func (d *doc) plugins(ctx context.Context, lc *config.Listener, names []string) {
	used, usedNew := map[string]bool{}, map[string]bool{}
	var cfgs []*config.Instance
	for _, n := range names {
		if cfg, err := config.Load(d.o.ConfigDir, n, d.o.UID); err == nil {
			cfgs = append(cfgs, cfg)
			for _, s := range cfg.Sinks {
				used[s.Plugin] = true
				usedNew[s.Plugin] = usedNew[s.Plugin] || !s.Legacy
			}
		}
	}
	// The channel of listener.toml (DESIGN.md section 30): pullgate
	// channel-exec runs it, so it is checked like a used plugin.
	if lc != nil {
		for _, ch := range lc.Channels {
			used[ch.Plugin], usedNew[ch.Plugin] = true, true
		}
	}
	// The users that no plugin runs as come from every instance of the
	// host, as in pullgate deliver. Without them, no plugin runs here.
	all := slices.Clone(names)
	if lc != nil {
		all = append(all, lc.Instances...)
	}
	host, err := config.InstanceNames(d.o.ConfigDir)
	all = append(all, host...)
	var others, checks []string
	known := lc != nil && err == nil
	if lc != nil {
		// No plugin runs as the user of a channel after the first
		// either (plugin.HostUsers, DESIGN.md section 30).
		for i := 1; i < len(lc.Channels); i++ {
			others = append(others, lc.ChannelUser(i))
		}
	}
	for _, n := range all {
		cfg, err := config.Load(d.o.ConfigDir, n, d.o.UID)
		if err != nil {
			known = false
			continue
		}
		others = append(others, cfg.Listener.User, cfg.Commands.CheckUser)
		checks = append(checks, cfg.Commands.CheckUser)
	}
	// The verifiers of the binary: recipe fetch uses verify-gh in its own
	// process, whatever the catalog says.
	for _, p := range plugin.Builtins {
		switch p.Type {
		case verify.Type:
			d.builtinVerifier(ctx, p)
		case source.Type:
			// The release sources of the binary: recipe fetch uses
			// source-github in its own process, unless --source names
			// one of the catalog.
			d.ok("source "+p.ID, fmt.Sprintf("builtin, version %s, %s contract %d: recipe fetch downloads each recipe from GitHub with it", sourcegithub.Version, source.Type, source.ContractVersion))
		}
	}
	path := filepath.Join(d.o.ConfigDir, plugin.File)
	cat, err := plugin.Load(path, d.o.UID, plugin.Builtins)
	if err != nil {
		d.problem("plugins", err.Error())
		return
	}
	// channel-exec runs a builtin channel from the running binary.
	channel.UseRunningBinary(cat)
	// Each channel of listener.toml must be a channel plugin of the
	// catalog, or pullgate channel-exec refuses to start it.
	inUse := map[string]bool{}
	if lc != nil {
		if d.o.UID == 0 || d.o.LookupIDs != nil {
			// As channel-exec: root tells the channels apart by the
			// owner of their files.
			if err := plugin.DistinctChannels(lc, checks, d.o.LookupIDs); err != nil {
				d.problem("channels", err.Error())
			}
		}
		for i, ch := range lc.Channels {
			inUse[ch.Plugin] = true
			if i > 0 && d.lookupUser(lc.ChannelUser(i)) != nil {
				continue // otherChannels has a line for it
			}
			if err := d.channelPlugin(ctx, lc, i, cat, others, checks, known); err != nil {
				d.problem("channel "+ch.Name, err.Error()+" (so pullgate channel-exec does not start it)")
			}
		}
	}
	// Not as root (tests), every user is the test user.
	rules := plugin.Rules{SameUserOK: d.o.UID != 0}
	if lc != nil {
		rules.ListenerUser = lc.Updates.ListenerUser
		rules.Channel = lc.Channels[0].Plugin
	}
	rules.Others, rules.CheckUsers = others, checks
	c := &plugin.Caller{Catalog: cat, UID: d.o.UID, Rules: rules, Version: d.o.Version}
	bad := map[string]bool{}
	for _, p := range cat.Plugins {
		if p.Builtin && (p.Type == verify.Type || p.Type == source.Type) {
			continue // shown above, from the binary
		}
		// A builtin that only old [github] blocks use is checked with
		// each of them, as the user that pullgate deliver gives it.
		if p.Builtin && (!used[p.ID] || !usedNew[p.ID]) {
			continue
		}
		if p.Type == channel.Type && inUse[p.ID] {
			continue // shown above, for each channel that uses it
		}
		if d.noBot {
			d.note("plugin "+p.ID, "not run: a host with no bot runs no plugin")
			continue
		}
		if !known {
			d.problem("plugin "+p.ID, "not run: the listener config or the config of an instance cannot be read, so the users that no plugin may run as are not known. Fix: the problems above, then run pullgate doctor again")
			bad[p.ID] = true
			continue
		}
		if err := d.plugin(ctx, c, p, rules); err != nil {
			d.problem("plugin "+p.ID, err.Error())
			bad[p.ID] = true
		}
	}
	for _, cfg := range cfgs {
		for _, s := range cfg.Sinks {
			d.sink(ctx, c, cfg, s, rules, bad[s.Plugin], known)
		}
	}
}

// channelPlugin checks the plugin of the channel with the index i of
// listener.toml as pullgate channel-exec does before it starts it: the
// catalog entry, the file and its pin, the channel's user, and what
// describe says it can do (DESIGN.md section 30). It prints one line for
// the channel, with any plugin.
func (d *doc) channelPlugin(ctx context.Context, lc *config.Listener, i int, all *plugin.Catalog, others, checks []string, known bool) error {
	ch := lc.Channels[i]
	if err := plugin.ChannelEntry(all, ch); err != nil {
		return err
	}
	if !known {
		return errors.New("plugin " + ch.Plugin + ": not run: the config of an instance cannot be read, so the users that no channel may run as are not known. Fix: the problems above, then run pullgate doctor again")
	}
	// Two channels may use one plugin, each as its own user: the entry is
	// a copy, with the user that channel-exec gives it.
	cat := *all
	cat.Plugins = slices.Clone(all.Plugins)
	p := cat.Find(ch.Plugin)
	if i > 0 {
		p.User, p.Users = lc.ChannelUser(i), nil
	}
	rules := plugin.Rules{ListenerUser: lc.ChannelUser(i), Others: append(slices.Clone(others), lc.Updates.ListenerUser), CheckUsers: checks, Channel: ch.Plugin, SameUserOK: d.o.UID != 0}
	if look := d.o.LookupUser; look != nil && d.o.UID != 0 && i > 0 {
		// Tests: the users of the channels after the first are the test
		// user.
		rules.Lookup = func(n string) (int, int, error) { return os.Geteuid(), os.Getegid(), look(n) }
	}
	c := &plugin.Caller{Catalog: &cat, UID: d.o.UID, Rules: rules, Version: d.o.Version}
	if _, err := c.Check(ch.Plugin); err != nil {
		return err
	}
	if _, err := p.UserFor(channel.OpServe, rules); err != nil {
		return err
	}
	where := "plugin " + p.ID + ", " + p.Path
	if p.Builtin {
		where += " (builtin)"
	}
	if d.o.Public {
		d.ok("channel "+ch.Name, "plugin "+p.ID+": the file passes its checks")
		return nil
	}
	describe := c.DescribeCheck
	if d.o.UID == 0 {
		// The channel's user never runs outside a namespace that hides
		// root's files and the state of the other channels (DESIGN.md
		// section 30), also for describe.
		hidden := []string{d.o.ConfigDir, d.o.StateDir, d.o.SpoolDir}
		for j := range lc.Channels {
			if j != i {
				hidden = append(hidden, filepath.Dir(lc.ChannelStateFile(j)))
			}
		}
		describe = func(ctx context.Context, id string) (*plugin.Description, error) {
			return channel.DescribeHidden(ctx, c, id, hidden)
		}
	}
	desc, err := describe(ctx, p.ID)
	if err != nil {
		return err
	}
	if err := channel.CheckCan(desc); err != nil {
		return err
	}
	if !channel.CanApprove(desc) {
		return fmt.Errorf("plugin %s: describe says it cannot show a question and bring back a decision, so nobody can approve through it. Fix: name a channel plugin that can approve in listener.toml", p.ID)
	}
	d.ok("channel "+ch.Name, fmt.Sprintf("%s, version %s, %s contract %d: pullgate channel-exec runs it as %s", where, desc.Version, desc.Contract, desc.ContractVersion, p.UserOf(channel.OpServe)))
	return nil
}

// builtinVerifier shows a verifier that pullgate ships (DESIGN.md
// section 29), and its version: recipe fetch uses verify-gh in its own
// process. Every shipped verifier is the pullgate binary, so its version
// is the version of pullgate (verifygh.Version is set from it).
func (d *doc) builtinVerifier(ctx context.Context, p plugin.Entry) {
	what := "verifier " + p.ID
	if p.ID == verifysigstore.ID {
		text := fmt.Sprintf("builtin, version %s, %s contract %d: recipe fetch --verifier %s checks with it", verifysigstore.Version, verify.Type, verify.ContractVersion, p.ID)
		if d.o.Public {
			d.ok(what, text)
			return
		}
		d.verifierSigstore(what, text)
		return
	}
	text := fmt.Sprintf("builtin, version %s, %s contract %d: recipe fetch checks each recipe with it", verifygh.Version, verify.Type, verify.ContractVersion)
	if d.o.Public || p.ID != verify.GH {
		d.ok(what, text)
		return
	}
	d.verifierGH(ctx, what, text)
}

// verifierSigstore checks the trusted root of verify-sigstore, as a
// check reads it. No root is fine: verify-sigstore is not the default,
// and only a recipe fetch that names it needs one. A root that is there
// but bad is a note, not a problem.
func (d *doc) verifierSigstore(what, text string) {
	if _, err := os.Lstat(verifierSigstoreRoot); errors.Is(err, fs.ErrNotExist) {
		d.ok(what, text+"; it has no trusted root yet ("+verifierSigstoreRoot+"), so it is not in use")
		return
	}
	roots, err := verifysigstore.LoadTrustedRoot(verifierSigstoreRoot)
	if err != nil {
		d.note(what, text+", but it has no trusted root it can use: "+err.Error())
		return
	}
	d.ok(what, fmt.Sprintf("%s, with the trusted root %s (%d)", text, verifierSigstoreRoot, len(roots)))
}

// verifierSigstoreRoot is the trusted root of verify-sigstore; tests
// give another.
var verifierSigstoreRoot = verifysigstore.DefaultTrustedRoot

// verifierGH says which gh a recipe fetch with no --gh uses, and why:
// the host's gh, or the pinned gh that install.sh keeps (DESIGN.md
// section 19). It checks that gh as a fetch does, within 30 seconds (25
// for gh, and at most 5 for its pipes to close). No gh is a note, not a
// problem: only a recipe fetch needs one. A kept copy that is there but
// fails a check (a link, another user can change it, or its file
// changed) is a problem.
func (d *doc) verifierGH(ctx context.Context, what, text string) {
	ctx, cancel := context.WithTimeout(ctx, verifierGHLimit)
	defer cancel()
	r := verifierRule
	r.UID = d.o.UID
	c, err := r.Pick(ctx)
	if err == nil {
		err = verifygh.CheckGH(ctx, c.Path)
	}
	switch {
	case errors.Is(err, ghkeep.ErrBadCopy):
		d.problem(what, text+", but a recipe fetch cannot use a gh: "+err.Error())
	case err != nil:
		d.note(what, text+", but a recipe fetch cannot use a gh: "+err.Error())
	default:
		d.ok(what, text+", with "+c.Why)
	}
}

// updatesGH says which gh /update gives install.sh (DESIGN.md section
// 15): [updates] gh; else the gh of the host; else the pinned gh that
// install.sh downloads on each check. It follows the rule of install.sh:
// a gh of the host that another user can change, or that is not a regular
// file, is a problem, because install.sh stops; one that is too old or
// prints no version gets the pinned gh.
func (d *doc) updatesGH(ctx context.Context, lc *config.Listener) {
	const what = "updates gh"
	ctx, cancel := context.WithTimeout(ctx, verifierGHLimit)
	defer cancel()
	if g := lc.Updates.GH; g != "" {
		// A gh in the folder of the kept gh is checked as a kept copy, by
		// the path as it is written, before any link is resolved.
		r := verifierRule
		r.UID = d.o.UID
		err := r.CheckIfKept(g)
		// install.sh resolves the folders of --gh (real_dir); so does this.
		if err == nil {
			err = verifygh.CheckGH(ctx, realFolder(g))
		}
		if err != nil {
			d.problem(what, "/update checks each release with [updates] gh "+g+", but it cannot use it: "+err.Error()+". Fix: install gh "+verifygh.MinGH+" or newer there as a file of root, or remove gh from [updates] in "+d.o.Listener)
			return
		}
		d.ok(what, "/update checks each release with [updates] gh "+g)
		return
	}
	host := updatesHostGH
	if _, err := os.Lstat(host); errors.Is(err, fs.ErrNotExist) {
		d.ok(what, "/update checks each release with "+d.pinnedGH()+" (there is no "+host+")")
		return
	}
	host = realFolder(host)
	err := safedir.CheckFile(host, 0, false)
	if err != nil && d.o.UID != 0 && safedir.CheckFile(host, d.o.UID, false) == nil {
		err = nil
	}
	if err == nil {
		err = safedir.CheckParents(filepath.Dir(host), d.o.UID)
	}
	if err != nil {
		d.problem(what, "/update stops, because install.sh refuses the host's gh: "+err.Error())
		return
	}
	if err := verifygh.CheckGH(ctx, host); err != nil {
		d.note(what, "/update checks each release with "+d.pinnedGH()+", because the host's gh cannot be used: "+err.Error()+". Fix: install gh "+verifygh.MinGH+" or newer from GitHub's package repository, or leave it as it is")
		return
	}
	d.ok(what, "/update checks each release with the host's gh "+host)
}

// pinnedGH says how install.sh gets the pinned gh for /update: the copy
// that it keeps, when that copy passes its checks; else a download, which
// it then keeps.
func (d *doc) pinnedGH() string {
	r := verifierRule
	r.UID = d.o.UID
	if kept, err := r.Kept(); err == nil && kept == r.KeptPath() {
		return "the pinned gh that install.sh keeps at " + kept + " (no download)"
	}
	return "the pinned gh of install.sh, downloaded on the next check and then kept"
}

// realFolder returns path with the links in its folder resolved, as
// real_dir of install.sh does; the file itself stays as it is. When the
// folder cannot be resolved, path comes back, and its check fails.
func realFolder(path string) string {
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return path
	}
	return filepath.Join(dir, filepath.Base(path))
}

// updatesHostGH is the gh of the host that install.sh uses when
// [updates] gh is not set (host_gh in install.sh); tests give a fake.
var updatesHostGH = verifygh.DefaultGH

// verifierRule is where the gh of the host and the kept pinned gh are,
// and verifierGHLimit the time limit of the check; tests give fakes and a
// short limit.
var (
	verifierRule    ghkeep.Rule
	verifierGHLimit = 25 * time.Second
)

func (d *doc) plugin(ctx context.Context, c *plugin.Caller, p plugin.Entry, rules plugin.Rules) error {
	if _, err := c.Check(p.ID); err != nil {
		return err
	}
	if ct, ok := plugin.ContractOf(p.Type); ok {
		for _, op := range slices.Sorted(maps.Keys(ct.Ops)) {
			if _, err := p.UserFor(op, rules); err != nil {
				return err
			}
		}
	}
	where := p.Path
	if p.Builtin {
		where += " (builtin)"
	}
	if d.o.Public {
		d.ok("plugin "+p.ID, "the file passes its checks")
		return nil
	}
	desc, err := c.DescribeCheck(ctx, p.ID)
	if err != nil {
		return err
	}
	d.ok("plugin "+p.ID, fmt.Sprintf("%s, version %s, %s contract %d", where, desc.Version, desc.Contract, desc.ContractVersion))
	return nil
}

// sink checks one [[sink]]: its plugin is a sink of the catalog, its
// secret file is owned by the sink's user with mode 0600, the plugin's
// own check of its settings and secret (the operation check, when the
// plugin has it; for sink-github only with --github, as it calls
// GitHub), and the last delivery.
func (d *doc) sink(ctx context.Context, c *plugin.Caller, cfg *config.Instance, s config.Sink, rules plugin.Rules, badPlugin, known bool) {
	what := "instance " + cfg.Name + ": sink " + s.Name
	if !known {
		// Fail closed: no plugin runs while the users that no plugin
		// may run as are not known.
		d.problem(what, "not checked: the listener config or the config of an instance cannot be read, so the users that no plugin may run as are not known. Fix: the problems above, then run pullgate doctor again")
		return
	}
	if hiddenByDeliver(s.SecretFile) {
		d.problem(what, "the secret_file "+s.SecretFile+" is in a folder that pullgate-deliver@"+cfg.Name+".service cannot see (ProtectHome=yes hides /root, /home and /run/user; PrivateTmp=yes hides /tmp and /var/tmp). Fix: move it to /etc/pullgate and set the new path in "+cfg.Path)
		return
	}
	// The catalog of this sink: the old [github] block runs as root,
	// as pullgate deliver runs it.
	cat := &plugin.Catalog{Path: c.Catalog.Path, Plugins: slices.Clone(c.Catalog.Plugins)}
	sink.Legacy(cat, &config.Instance{Sinks: []config.Sink{s}}, d.o.UID)
	p := cat.Find(s.Plugin)
	switch {
	case p == nil:
		d.problem(what, "the plugin "+s.Plugin+" is not in "+cat.Path+". Fix: add a [[plugin]] for it, or fix plugin in the [[sink]] block of "+cfg.Path)
		return
	case p.Type != sink.Type:
		d.problem(what, "the plugin "+s.Plugin+" is a "+p.Type+" plugin, not a sink. Fix: name a sink in the [[sink]] block of "+cfg.Path)
		return
	case badPlugin && (!s.Legacy || !p.Builtin):
		return // its problem is above (the old block's entry is checked below, as root)
	}
	sc := &plugin.Caller{Catalog: cat, UID: c.UID, Rules: c.Rules, Version: c.Version, Self: c.Self}
	if s.Legacy && p.Builtin {
		// The entry as pullgate deliver runs it for the old block.
		if err := d.plugin(ctx, sc, *p, rules); err != nil {
			d.problem(what, err.Error())
			return
		}
	}
	if s.Plugin == sink.GitHub {
		// Without a call: the settings and the path of the token.
		if _, err := sinkgithub.ParseSettings(mustJSON(s.Settings)); err != nil {
			d.problem(what, err.Error()+" (in the [[sink]] block of "+cfg.Path+")")
			return
		}
		if s.SecretFile == "" {
			d.problem(what, "no secret_file: sink-github needs the token file. Fix: set secret_file in the [[sink]] block of "+cfg.Path)
			return
		}
	}
	cred, err := p.UserFor(sink.OpPublish, rules)
	if err != nil {
		d.problem(what, err.Error())
		return
	}
	if s.Legacy && cred.UID == 0 {
		if err := sinkgithub.CheckRootSecret(s.SecretFile, 0); err != nil {
			d.problem(what, err.Error())
			return
		}
	}
	if s.SecretFile != "" {
		fi, err := os.Lstat(s.SecretFile)
		var st *syscall.Stat_t
		if err == nil {
			st, _ = fi.Sys().(*syscall.Stat_t)
		}
		switch {
		case err != nil:
			d.problem(what, "the secret_file "+s.SecretFile+": "+err.Error()+". Fix: write the secret there, owned by "+cred.Name+", mode 0600")
			return
		case !fi.Mode().IsRegular():
			// No chown or chmod advice: on a link it would change the target.
			d.problem(what, "the secret_file "+s.SecretFile+" is a link or not a regular file. Fix: replace it with a regular file that holds only the secret")
			return
		case st == nil || int(st.Uid) != cred.UID || fi.Mode().Perm()&0o177 != 0:
			d.problem(what, fmt.Sprintf("the secret_file %s must be a regular file owned by %s (the user of the sink), mode 0600. Fix: chown %s %s; chmod 0600 %s", s.SecretFile, cred.Name, cred.Name, s.SecretFile, s.SecretFile))
			return
		}
	}
	if ps := cfg.PromotionSink(); !d.o.Public && ps != nil && ps.Name == s.Name && s.Plugin != sink.GitHub {
		// The promotion rule asks this sink (DESIGN.md section 26): a
		// plugin without the operation makes every tip wait.
		if desc, err := sc.DescribeCheck(ctx, s.Plugin); err == nil && !desc.Has(sink.OpPromotion) {
			d.problem(what, "[promotion] asks this sink, but the plugin "+s.Plugin+" has no operation promotion (describe), so every commit waits. Fix: set [promotion] sink to a sink of "+sink.GitHub+", or install a plugin that answers promotion")
			return
		}
	}
	if ps := cfg.PromotionSink(); ps != nil && ps.Name == s.Name {
		// promotion reads the secret_file that publish reads.
		if pcred, perr := p.UserFor(sink.OpPromotion, rules); perr != nil || pcred.UID != cred.UID {
			d.problem(what, "[promotion] asks this sink, but the catalog sets another user for promotion than for publish, so it cannot read the secret_file and every commit waits. Fix: set the same user for both in "+plugin.File)
			return
		}
		d.ok(what, "[promotion] asks this sink: the plugin "+s.Plugin+" decides when a commit is asked")
	}
	if !d.o.Public && s.Plugin != sink.GitHub {
		// The plugin checks its settings and its secret, as its own user;
		// check sends nothing (the contract). A sink that cannot deliver
		// shows here, not only at the first event. sink-github's check
		// calls GitHub: it runs below, only with --github.
		if desc, err := sc.DescribeCheck(ctx, s.Plugin); err != nil {
			d.problem(what, err.Error())
			return
		} else if ccred, cerr := p.UserFor(sink.OpCheck, rules); desc.Has(sink.OpCheck) && (cerr != nil || ccred.UID != cred.UID) {
			// check reads what publish reads: as another user its answer
			// says nothing about the delivery.
			d.note(what, "the plugin's check is not run: the catalog sets another user for check than for publish. Fix: set the same user for both")
		} else if desc.Has(sink.OpCheck) {
			settings, err := sink.SettingsJSON(s)
			if err != nil {
				d.problem(what, err.Error())
				return
			}
			var out sink.CheckOut
			if err := sc.Call(ctx, s.Plugin, sink.OpCheck, sink.CheckIn{Settings: settings, SecretFile: s.SecretFile}, &out); err != nil {
				d.problem(what, err.Error())
				return
			}
			if !out.OK {
				d.problem(what, "the plugin "+s.Plugin+" says: "+plugin.CleanReason(out.Reason)+". Fix: correct [sink.settings] or the secret_file of the sink "+s.Name+" in "+cfg.Path)
				return
			}
		}
	}
	for _, l := range sink.Lines(&config.Instance{Name: cfg.Name, Sinks: []config.Sink{s}}, filepath.Join(d.o.StateDir, cfg.Name)) {
		d.ok(what, fmt.Sprintf("plugin %s as user %s; %s", s.Plugin, cred.Name, l))
	}
	if s.Plugin != sink.GitHub || d.o.Public {
		return
	}
	if !d.o.GitHub {
		d.note(what, "the token is not checked with GitHub; run pullgate doctor --github to check it (GET only)")
		return
	}
	if desc, err := sc.DescribeCheck(ctx, s.Plugin); err != nil || !desc.Has(sink.OpCheck) {
		d.note(what, "the token is not checked with GitHub: the plugin has no check (describe). Fix: install a sink-github that has it")
		return
	}
	if ccred, cerr := p.UserFor(sink.OpCheck, rules); cerr != nil || ccred.UID != cred.UID {
		d.note(what, "the token is not checked with GitHub: the catalog sets another user for check than for publish, so the check would not read the token that the delivery reads. Fix: set the same user for both")
		return
	}
	settings, err := json.Marshal(s.Settings)
	if err != nil {
		d.problem(what, err.Error())
		return
	}
	var out sink.CheckOut
	if err := sc.Call(ctx, s.Plugin, sink.OpCheck, sink.CheckIn{Settings: settings, SecretFile: s.SecretFile}, &out); err != nil {
		d.problem(what, "the check of the sink: "+err.Error())
		return
	}
	if !out.OK {
		d.problem(what, plugin.CleanReason(out.Reason))
		return
	}
	d.ok(what, plugin.CleanReason(out.Reason))
}

// passkeys shows [signing] and every [[passkey]] (DESIGN.md section 30):
// the loader checked each one; this says which ones the host has, so the
// owner sees a key that should not be there.
func (d *doc) passkeys(lc *config.Listener) {
	const what = "passkeys"
	if lc.Signing == nil || d.o.Public {
		return
	}
	d.ok(what, "signing page "+lc.Signing.Page+", relying party "+lc.Signing.RPID)
	if lc.Signing.RefuseSyncedPasskeys {
		d.ok(what, "synced passkeys are refused (refuse_synced_passkeys)")
	}
	for _, p := range lc.Passkeys {
		fp := "?"
		if c, err := passkey.ParseCredential(p.CredentialID, p.Alg, p.PublicKey); err == nil {
			fp = c.Fingerprint()
		}
		d.ok(what, p.Approver+" on "+p.Channel+": "+p.Alg+" "+fp)
	}
	if len(lc.Passkeys) == 0 {
		d.note(what, "[signing] is set, and no passkey is enrolled. Fix: run as root: pullgate approver add NAME --channel CHANNEL --id ID")
	}
}
