//go:build linux

package add

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/bootstrap"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

const syscallNoFollow = syscall.O_NOFOLLOW

// The limits of pullgate add (DESIGN.md section 34).
const (
	// QuestionTTL is how long the add question can be answered: long
	// enough to add the deploy key on the git host first.
	QuestionTTL = time.Hour
	// LookGap is the least time between two looks that /add starts.
	LookGap = time.Minute
	// MaxQuestionsPerDay is the most add questions in 24 hours.
	MaxQuestionsPerDay = 6
	// MaxChecksPerDay is the most checks of a recipe before a question
	// (each a download and verify-gh) in 24 hours.
	MaxChecksPerDay = 24
	// MaxKnownHosts is the largest known_hosts file of a request.
	MaxKnownHosts = 64 << 10
	// RemoteWait is how long the Apply waits for the deploy key on the
	// git host: it should be there before the tap.
	RemoteWait = 2 * time.Minute
)

// DirName of the state and the spool: /var/lib/pullgate/_add and
// /var/spool/pullgate/_add.
const stateName = spool.AddName

// Channel is the spool of /add of one approval channel.
type Channel struct {
	Name   string
	Spool  spool.Dirs
	Owners spool.Owners
}

// Adder holds what root needs for one start of pullgate add. Fields with
// a nil or zero value get the production default.
type Adder struct {
	Cfg *config.Listener
	// Level is the level of the host (DESIGN.md section 30). At
	// "signed", an add is refused: an add with a passkey is not built.
	Level string
	// Reload reads Cfg and Level again under the lock of the updates, at
	// the start and right before an approved add writes anything. A nil
	// Cfg refuses every request and decision.
	Reload func() (*config.Listener, string)
	// BadChannels returns the error of each channel of listener.toml
	// whose plugin is refused (plugin.BadChannels). It is asked under the
	// lock, after Reload (tellBusy: with no lock). nil: none is.
	BadChannels func(*config.Listener) map[string]error
	StateBase   string // /var/lib/pullgate
	SpoolBase   string // /var/spool/pullgate: a left spool folder makes a name taken
	ConfigDir   string // /etc/pullgate: the requests are in ConfigDir/add
	Channels    []Channel
	UID         uint32
	Host        string
	Log         *slog.Logger
	Now         func() time.Time
	// Bootstrap is the host's bootstrap (with Setup); each add copies it.
	Bootstrap *bootstrap.Options
	// Preflight and RunBootstrap: nil are bootstrap.Preflight and
	// bootstrap.Run. Tests give fakes.
	Preflight    func(ctx context.Context, o *bootstrap.Options) (*bootstrap.Preview, error)
	RunBootstrap func(ctx context.Context, o *bootstrap.Options) error
	// SSHKeygen is the ssh-keygen program; "" or a name that is not a
	// full path is /usr/bin/ssh-keygen.
	SSHKeygen string
	// BusyWait is how long the Apply of a replace waits for the lock of
	// the instance; 0 is DefaultBusyWait.
	BusyWait time.Duration
	// UpdateWait is how long a start waits for the lock of the updates;
	// 0 is bootstrap.DefaultLockWait.
	UpdateWait time.Duration
	// ChannelLeftOut: a channel of listener.toml is not in Channels (its
	// user cannot be looked up), so its inbox is not read: no Apply.
	ChannelLeftOut bool

	noConfig bool
}

// Result is what one start did, for the log.
type Result string

// The results.
const (
	ResNothing Result = "nothing to do"
	ResAsked   Result = "asked"
	ResSkipped Result = "skipped"
	ResAdded   Result = "added"
	ResFailed  Result = "add failed"
	ResRefused Result = "refused"
	// ResReplaced and ResWaits are of a request with replace = true.
	ResReplaced Result = "replaced"
	ResWaits    Result = "waits"
	// ResOld: an update replaced this pullgate while it waited.
	ResOld Result = "left to the new pullgate"
)

// errOld ends a start of the old pullgate after an update: its units and
// its rules are not the ones of the host any more.
var errOld = errors.New("an update replaced the installed pullgate, and this one is the old version")

// notAllowedError is the no of stillAllowed: nothing was written.
type notAllowedError struct{ why string }

func (e *notAllowedError) Error() string { return e.why }

func (a *Adder) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// Dir is the state folder: StateBase/_add.
func (a *Adder) Dir() string { return filepath.Join(a.StateBase, stateName) }

// RequestDir is the folder of the requests: ConfigDir/add.
func (a *Adder) RequestDir() string { return filepath.Join(a.ConfigDir, DirName) }

func (a *Adder) head(replace bool) string {
	what := "add"
	if replace {
		what = "replace"
	}
	return "pullgate on <b>" + html.EscapeString(a.Host) + "</b>, " + what + " of an instance"
}

// outChans are the channels with an approver with update = true.
func (a *Adder) outChans() []Channel {
	if a.Cfg == nil {
		return nil
	}
	var out []Channel
	for _, c := range a.Channels {
		if slices.ContainsFunc(a.Cfg.Approvers, func(ap config.Approver) bool { return ap.Channel == c.Name && ap.Update }) {
			out = append(out, c)
		}
	}
	return out
}

func (a *Adder) send(m spool.Message, replace bool) bool {
	m.Text = a.head(replace) + "\n" + m.Text
	name := spool.NewMessageName()
	ok := false
	for _, c := range a.outChans() {
		if _, err := c.Spool.SendAs(c.Owners.ListenerGID, name, m); err != nil {
			a.Log.Error("write to the outbox", "kind", m.Kind, "channel", c.Name, "err", err)
			continue
		}
		ok = true
	}
	return ok
}

func (a *Adder) notice(text string) {
	a.send(spool.Message{Kind: spool.KindNotice, Text: text}, false)
}

func (a *Adder) reply(q *Question, text string) {
	a.send(spool.Message{Kind: spool.KindReply, Question: q.ID, Text: text}, q.Replace)
}

func (a *Adder) edit(q *Question, text string) {
	a.send(spool.Message{Kind: spool.KindEdit, Question: q.ID, Text: text}, q.Replace)
}

// nothing says that a question changed nothing on the host.
func (q *Question) nothing() string {
	if q.Replace {
		return "Nothing was changed: <b>" + html.EscapeString(q.Name) + "</b> runs on as before."
	}
	return "Nothing was added."
}

// ensure makes the state folder (root, 0700) and the spool of each
// channel.
func (a *Adder) ensure() error {
	if err := safedir.CheckParents(a.StateBase, a.UID); err != nil {
		return fmt.Errorf("the state directory is not safe: %w", err)
	}
	p := a.Dir()
	if err := os.Mkdir(p, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("make %s: %w. Fix: check that root can write %s", p, err, a.StateBase)
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory. Fix: remove it", p)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != a.UID {
		return fmt.Errorf("%s is not owned by root. Fix: as root, remove it (an open add question is lost), then start pullgate-add.service", p)
	}
	if err := os.Chmod(p, 0o700); err != nil {
		return err
	}
	for i, c := range a.Channels {
		if err := c.Spool.Ensure(a.UID, c.Owners); err != nil {
			if i == 0 {
				return err
			}
			a.Log.Error("the spool of a channel", "channel", c.Name, "err", err)
		}
	}
	return nil
}

type pending struct {
	spool.Entry
	ch string
}

// Run is one start of pullgate add: the /add requests, the taps, the
// expiry of the question, and the look at the request files.
func (a *Adder) Run(ctx context.Context) (Result, error) {
	if err := a.ensure(); err != nil {
		return "", err
	}
	a.Bootstrap.Setup.NoteInstalled() // before any wait
	lock, err := state.Dir{Path: a.Dir()}.Lock(true)
	if err != nil {
		return "", fmt.Errorf("the lock of pullgate add: %w. Fix: run pullgate doctor", err)
	}
	defer func() { _ = lock.Close() }()
	dropped, err := a.rights(ctx)
	if errors.Is(err, errOld) {
		a.Log.Warn("nothing was taken: the next start of pullgate-add.service runs the new pullgate", "why", err)
		return ResOld, nil
	}
	if err != nil {
		return "", err
	}
	st, err := a.load()
	if err != nil {
		if n, _ := a.takeRequests(); n.count > 0 {
			a.notice("Error: " + message.Reason(err.Error()))
		}
		return "", err
	}
	if st.Replacing != nil {
		// It may stay set: the instance is busy. Then no replace starts.
		if err := a.cutOff(ctx, st); err != nil {
			return "", err
		}
	}
	reqs, err := a.takeRequests()
	if err != nil {
		return "", err
	}
	var decisions []pending
	// A channel that is left out (its user cannot be looked up) may
	// hold a Skip too, and so may the removed files of a refused one.
	inboxErr := a.ChannelLeftOut || dropped > 0
	for _, c := range a.Channels {
		es, err := c.Spool.TakeApprovals(c.Owners.ListenerUID, 64)
		for _, e := range es {
			decisions = append(decisions, pending{Entry: e, ch: c.Name})
		}
		if err != nil {
			// A Skip may be in it: no Apply in this start.
			inboxErr = true
			a.Log.Error("the inbox of a channel cannot be read", "channel", c.Name, "err", err)
		} else if c.Spool.HasInbox() {
			// More taps than one take reads: the rest may hold a Skip.
			inboxErr = true
		}
	}
	res := ResNothing
	if a.expire(st) {
		if err := a.save(st); err != nil {
			return "", err
		}
	}
	// The requests from the chat are taken before the decisions: one
	// that came while a question was open is refused, also when a tap in
	// this start closes that question.
	first, tby, err := a.takeTelegram(st)
	if err != nil {
		return "", err
	}
	if first != "" {
		// It counts for the gap of a minute, as /add.
		st.LookAt = a.now()
		if err := a.save(st); err != nil {
			return "", err
		}
	}
	if len(decisions) > 0 {
		dres, err := a.decide(ctx, st, decisions, inboxErr)
		if err != nil {
			return dres, err
		}
		if dres == ResWaits {
			// No new look now: it would ask again at once.
			return dres, nil
		}
		if dres != ResNothing {
			res = dres
		}
	}
	look := false
	if first != "" {
		// A request from the chat was taken: it is a look, as /add.
		look = true
		reqs.names = tby
	} else if reqs.count > 0 {
		now := a.now()
		if d := now.Sub(st.LookAt); d < LookGap && d > -LookGap {
			a.Log.Info("a second /add within a minute, dropped", "approvers", strings.Join(reqs.names, ", "))
		} else {
			look = true
			st.LookAt = now
			// /add asks again about skipped and failed requests.
			st.Skipped, st.Failed = nil, nil
			if err := a.save(st); err != nil {
				return "", err
			}
		}
	}
	lres, err := a.lookAt(ctx, st, look, reqs.names, first)
	if err != nil || lres != ResNothing {
		return lres, err
	}
	return res, nil
}

// rights reads again who may approve an add, and what the chat may ask
// for, under the lock of the updates. The apply of a config instance
// (DESIGN.md section 38) holds that lock until it keeps the files that it
// wrote or puts the old ones back, so rights that go away again never
// count. The lock is free again at the end: bootstrap takes it itself.
// Channels are from before the lock: a config apply changes no channel.
func (a *Adder) rights(ctx context.Context) (dropped int, err error) {
	lock, err := a.lockUpdates(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = lock.Close() }()
	if err := (state.Dir{Path: a.Dir()}).ForgetLock(); err != nil {
		a.Log.Error("the record of a busy lock", "err", err)
	}
	if err := a.checkNoUpdate(); err != nil {
		return 0, err
	}
	a.reload()
	return a.refuseChannels()
}

// checkNoUpdate is errOld when this program was the installed pullgate and is
// not any more: an update ran. Another error: it cannot tell which program it
// is.
func (a *Adder) checkNoUpdate() error {
	s := a.Bootstrap.Setup
	err := s.CheckNoUpdate()
	if err != nil && s.Self != nil {
		return errOld
	}
	return err
}

// reload reads Cfg and Level again. The caller holds the lock of the
// updates, or decides nothing with them (tellBusy, on a copy).
func (a *Adder) reload() {
	if a.Reload != nil {
		a.Cfg, a.Level = a.Reload()
		a.noConfig = a.Cfg == nil
	}
}

// lockUpdates takes the lock of the updates, or says that nothing is lost.
func (a *Adder) lockUpdates(ctx context.Context) (*os.File, error) {
	wait := a.UpdateWait
	if wait == 0 {
		wait = bootstrap.DefaultLockWait
	}
	lock, err := state.LockUpdates(ctx, a.StateBase, a.UID, wait, func(err error) {
		a.Log.Warn("waiting for the lock of the updates", "why", err)
	})
	if err != nil && ctx.Err() == nil {
		a.tellBusy()
		err = fmt.Errorf("waited %s for the lock of the updates, so who may approve is not read. Nothing was added; the requests and taps are kept for the next start of pullgate-add.service: %w", wait, err)
	}
	return lock, err
}

// tellBusy tells the owner that this start did nothing, when a tap or a
// request waits: at most once for each question (state.TellLock). It takes
// nothing. The message goes by the config of now, read without the lock: it
// decides nothing. A refused channel gets nothing.
func (a *Adder) tellBusy() {
	now := *a
	now.reload()
	if a.BadChannels != nil && now.Cfg != nil {
		bad := a.BadChannels(now.Cfg)
		now.Channels = slices.DeleteFunc(slices.Clone(a.Channels), func(c Channel) bool { return bad[c.Name] != nil })
	}
	if len(now.outChans()) == 0 {
		return
	}
	var q *Question
	key := ""
	if slices.ContainsFunc(now.Channels, func(c Channel) bool { return c.Spool.HasInbox() }) {
		if st, err := a.load(); err != nil {
			a.Log.Error("the open question is not known", "err", err)
		} else if q = st.Question; q != nil {
			key = state.QuestionKey(q.ID, q.Asked)
		}
	}
	request := slices.ContainsFunc(now.Channels, func(c Channel) bool { return c.Spool.HasCheck() })
	if err := (state.Dir{Path: a.Dir()}).TellLock(key, request, func(aboutQuestion bool) bool {
		if aboutQuestion {
			return now.send(spool.Message{Kind: spool.KindReply, Question: q.ID, Text: state.LockBusyText(q.nothing())}, q.Replace)
		}
		return now.send(spool.Message{Kind: spool.KindNotice, Text: state.LockBusyText("Nothing was done.")}, false)
	}); err != nil {
		a.Log.Error("the owner is not told that the lock is busy", "err", err)
	}
}

// refuseChannels looks at the plugin of every channel, under the lock
// (DESIGN.md section 30): a refused one is taken out of Channels and out
// of the open question, and what it wrote is removed, so that it never
// counts later. It returns how many decisions it removed. A refused first
// channel is an error.
func (a *Adder) refuseChannels() (decisions int, err error) {
	if a.BadChannels == nil || a.noConfig || a.Cfg == nil || len(a.Channels) == 0 {
		return 0, nil // with no listener.toml every decision is refused
	}
	bad := a.BadChannels(a.Cfg)
	if len(bad) == 0 {
		return 0, nil
	}
	decisions, _ = plugin.DropRefused(a.Log, a.Channels[0].Spool.Base, spool.AddName, a.Cfg, bad)
	a.Channels = slices.DeleteFunc(slices.Clone(a.Channels), func(c Channel) bool { return bad[c.Name] != nil })
	if st, err := a.load(); err != nil {
		a.Log.Error("the question of a refused channel cannot be closed", "err", err)
	} else if q := st.Question; q != nil {
		q.Channels = plugin.StillAsked(q.Channels, a.Cfg, bad)
		if len(q.Channels) == 0 {
			a.Log.Warn("the add question is closed: every channel that got it is refused. Send /add to ask again", "question", q.ID)
			a.close(st, q, "its channel is refused")
		}
		if err := a.save(st); err != nil {
			return decisions, err
		}
	}
	return decisions, plugin.FirstRefused(a.Cfg, bad)
}

type requests struct {
	count int
	names []string
}

// takeRequests takes the /add requests of every channel: only "add", in
// the spool of /add, from an approver of that channel with update = true.
func (a *Adder) takeRequests() (requests, error) {
	var out requests
	var err error
	for i, c := range a.Channels {
		ch := c.Name
		got, bad, terr := c.Spool.TakeRequests(c.Owners.ListenerUID, func(cmd, approver string) string {
			why := a.allow(ch, cmd, approver)
			if why == "" {
				ap, _ := a.Cfg.UpdateApprover(ch, approver)
				if !slices.Contains(out.names, ap.Name) {
					out.names = append(out.names, ap.Name)
				}
			}
			return why
		})
		out.count += got.Check
		for _, b := range bad {
			a.Log.Warn("a bad or refused file in the add requests, removed", "channel", ch, "err", b)
		}
		if other := got.Status + got.Pause + got.Resume + got.AskAgain + got.Doctor + got.Reapply; other > 0 {
			a.Log.Warn("a request of another command in the spool of /add, ignored", "channel", ch, "count", other)
		}
		if terr != nil {
			if i == 0 && err == nil {
				err = terr
			}
			a.Log.Error("the requests of a channel cannot be read", "channel", ch, "err", terr)
		}
	}
	return out, err
}

// allow checks a request: only the command add, from an approver of the
// channel ch with update = true.
func (a *Adder) allow(ch, cmd, approver string) string {
	if cmd != spool.CommandAdd {
		return "only /add is a request of /add"
	}
	if a.noConfig || a.Cfg == nil {
		return "no approvers are loaded (listener.toml)"
	}
	if _, ok := a.Cfg.UpdateApprover(ch, approver); !ok {
		return "the approver is not an [[approver]] of the channel " + ch + " with update = true"
	}
	return ""
}

// requestFiles lists the request files NAME.toml in RequestDir, by name.
// A missing folder is no request.
func (a *Adder) requestFiles() ([]string, error) {
	var out []string
	for _, dir := range []string{a.TelegramDir(), a.RequestDir()} {
		ents, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var some []string
		for _, e := range ents {
			if n, ok := strings.CutSuffix(e.Name(), Suffix); ok && !strings.HasPrefix(n, ".") {
				some = append(some, filepath.Join(dir, e.Name()))
			}
		}
		sort.Strings(some)
		out = append(out, some...)
	}
	return out, nil
}

// lookAt looks at the request files when no question is open: the first
// one that is not done, skipped or failed (with the same content) gets
// its checks and the question. With look (/add), skipped and failed ones
// count again, and the owner hears why nothing was asked.
func (a *Adder) lookAt(ctx context.Context, st *State, look bool, by []string, first string) (Result, error) {
	if q := st.Question; q != nil {
		if look {
			a.reply(q, "An add question is open already. Answer it, or wait until it expires at "+clock(q.Expires)+".")
		}
		return ResNothing, nil
	}
	if a.noConfig || a.Cfg == nil {
		return ResNothing, nil
	}
	files, err := a.requestFiles()
	if err != nil {
		a.Log.Error("read the add requests", "dir", a.RequestDir(), "err", err)
		if look {
			a.notice("The add requests cannot be read: " + message.Reason(err.Error()))
		}
		return ResNothing, nil
	}
	if i := slices.Index(files, first); i > 0 {
		// The request that just came from the chat is asked first.
		files = append([]string{first}, slices.Delete(files, i, i+1)...)
	}
	asked, failed := false, false
	for _, p := range files {
		f, err := ReadFile(p, a.UID)
		if err != nil {
			a.Log.Warn("an add request is not used", "file", p, "err", err)
			if look {
				a.notice("❌ Not asked: " + message.Reason(err.Error()))
			}
			continue
		}
		n := f.Request.Name
		if m, ok := st.Skipped[n]; ok && m.SHA256 == f.SHA256 {
			continue
		}
		if m, ok := st.Failed[n]; ok && m.SHA256 == f.SHA256 {
			continue
		}
		if m, ok := st.Done[n]; ok && m.SHA256 == f.SHA256 {
			if look && f.Request.Replace {
				// Root may have gone back to the old config.
				a.notice("Not asked: the replace of <b>" + html.EscapeString(n) + "</b> with this request was done already. To ask it again, for example after you went back, change the request file (a comment is enough), then send <code>/add</code>.")
			}
			continue
		}
		if f.Request.Replace && a.waits(st, f, look) {
			// Asked by a later look, when the instance is free.
			if err := a.save(st); err != nil {
				return "", err
			}
			continue
		}
		if a.Level == config.LevelSigned {
			a.Log.Warn("an add is refused: the host is at the level signed", "name", n)
			if look {
				a.notice("Not asked: this host is at the level <b>signed</b>, and an add with a passkey signature is not built yet. Nothing was added.")
			}
			return ResRefused, nil
		}
		if recent := recentTimes(st.Checks, a.now()); len(recent) >= MaxChecksPerDay {
			a.Log.Warn("the most checks of add requests in 24 hours", "limit", MaxChecksPerDay)
			if look {
				a.notice("Not asked: pullgate checks at most " + strconv.Itoa(MaxChecksPerDay) + " add requests in 24 hours. Send <code>/add</code> again after " + recent[0].Add(24*time.Hour).UTC().Format("2006-01-02 15:04") + " UTC.")
			}
			return ResNothing, nil
		}
		if recent := recentAsks(st, a.now()); len(recent) >= MaxQuestionsPerDay {
			a.Log.Warn("the most add questions in 24 hours", "limit", MaxQuestionsPerDay)
			if look {
				a.notice("Not asked: pullgate asks at most " + strconv.Itoa(MaxQuestionsPerDay) + " add questions in 24 hours. Send <code>/add</code> again after " + recent[0].Add(24*time.Hour).UTC().Format("2006-01-02 15:04") + " UTC.")
			}
			return ResNothing, nil
		}
		res, err := a.prepare(ctx, st, f, by)
		if err != nil {
			return res, err
		}
		if res == ResAsked {
			asked = true
			break
		}
		failed = failed || res == ResFailed
	}
	if !asked && look && len(files) == 0 {
		a.notice("There is no add request in " + message.Code(a.RequestDir()) + ". Root writes one there (DESIGN.md section 34).")
	}
	switch {
	case asked:
		return ResAsked, nil
	case failed:
		return ResFailed, nil
	}
	return ResNothing, nil
}

// options is the bootstrap --add --recipe of the request. With old (a
// replace) it is the one with --replace-config, bound to the config old.
func (a *Adder) options(r *Request, old *config.Instance) *bootstrap.Options {
	o := *a.Bootstrap
	f := *a.Bootstrap.Fetcher
	o.Fetcher = &f
	o.Add, o.Recipe, o.ManagedBy = true, r.Recipe, ""
	o.Manager, o.Allow, o.AllowTestServer, o.ReplaceConfig = false, nil, false, false
	f.Workflow, f.WantSHA256, f.Bundle = r.SignerWorkflow, r.SHA256, ""
	o.RemoteWait, o.KeyMade, o.New = RemoteWait, false, true
	o.Instances = []bootstrap.Instance{bootstrap.RequestInstance(r.Name, r.Repo, r.Branch, r.RecipeInstance, r.RepoDir, r.DeployKey, r.KnownHosts)}
	if old != nil {
		// The old config keeps its key and host keys: bootstrap writes
		// neither.
		o.New, o.ReplaceConfig, o.ReplaceSHA256 = false, true, old.SHA256
		o.Instances[0].KnownHosts = old.Repo.KnownHosts
	}
	return &o
}

// prepare runs every check of a request before its question, makes the
// deploy key when one is needed, and asks. A check that fails marks the
// request as failed, with its reason, and tells the owner.
func (a *Adder) prepare(ctx context.Context, st *State, f *File, by []string) (Result, error) {
	r := f.Request
	fail := func(why string) (Result, error) {
		if st.Failed == nil {
			st.Failed = map[string]Mark{}
		}
		st.Failed[r.Name] = Mark{SHA256: f.SHA256, Why: why, At: a.now()}
		a.Log.Warn("add request not asked", "name", r.Name, "file", f.Path, "reason", why)
		what, nothing := "add", "added"
		if r.Replace {
			what, nothing = "replace", "changed"
		}
		a.notice("❌ Not asked: " + what + " of <b>" + html.EscapeString(r.Name) + "</b> (" + message.Code(f.Path) + "): " + reason(why) + "\nNothing was " + nothing + ". Fix the request or the host, then send <code>/add</code> to look again.")
		return ResFailed, a.save(st)
	}
	if why := a.refusedRequest(f); why != "" {
		return fail(why)
	}
	st.Checks = append(recentTimes(st.Checks, a.now()), a.now())
	if err := a.save(st); err != nil {
		return "", err
	}
	preflight := a.Preflight
	if preflight == nil {
		preflight = bootstrap.Preflight
	}
	var old *config.Instance
	var oldText []byte
	if r.Replace {
		var why string
		if old, oldText, why = a.oldInstance(r); why != "" {
			return fail(why)
		}
	}
	pv, err := preflight(ctx, a.options(r, old))
	if err != nil {
		return fail(err.Error())
	}
	if old != nil {
		text, err := a.replaceText(f, pv, old, oldText)
		if err != nil {
			return fail(err.Error())
		}
		return a.ask(st, f, pv, "", "", by, &replacing{hosts: old.Repo.KnownHosts, sum: old.SHA256, newSum: hex.EncodeToString(sha256Of(pv.Config)), text: text})
	}
	key, hash, err := a.questionKey(ctx, r)
	if err != nil {
		return fail(err.Error())
	}
	return a.ask(st, f, pv, key, hash, by, nil)
}

// refusedRequest says why root does not add the request f now, or "":
// the name is taken, the recipe is on a test server without the opt-in,
// or a request from the chat is not allowed by [add] telegram and
// telegram_allow (any more). It runs before the question and again at
// Apply.
func (a *Adder) refusedRequest(f *File) string {
	r := f.Request
	if a.FromTelegram(f.Path) {
		if why := a.telegramNotAllowed(r); why != "" {
			return why
		}
	}
	if r.Replace {
		if _, _, why := a.oldInstance(r); why != "" {
			return why
		}
	} else if why := a.taken(r); why != "" {
		return why
	}
	if r.KnownHosts != "" {
		if err := safedir.CheckParents(filepath.Dir(r.KnownHosts), a.UID); err != nil {
			return "known_hosts " + r.KnownHosts + ": its folder is not safe: " + err.Error()
		}
		if err := safedir.CheckFile(r.KnownHosts, a.UID, false); err != nil {
			return "known_hosts " + r.KnownHosts + ": " + err.Error()
		}
		if fi, err := os.Lstat(r.KnownHosts); err != nil || fi.Size() > MaxKnownHosts {
			return "known_hosts " + r.KnownHosts + ": it cannot be read, or it is larger than " + strconv.Itoa(MaxKnownHosts) + " bytes. Fix: keep only the host keys of the git host in it"
		}
	}
	if t, err := recipe.ParseURL(r.Recipe); err != nil || (t.Test && (a.Cfg == nil || !a.Cfg.Add.TestServer)) {
		return "the recipe is on a test server; only [add] test_server = true in listener.toml allows that, for tests"
	}
	return ""
}

// taken says why the name of the request is not free, or "".
func (a *Adder) taken(r *Request) string {
	n := r.Name
	there := func(p string) bool {
		_, err := os.Lstat(p)
		return !errors.Is(err, fs.ErrNotExist) // an error that is not "no such file" counts as there
	}
	if there(filepath.Join(a.ConfigDir, n+".toml")) {
		return "the name " + n + " is taken: " + filepath.Join(a.ConfigDir, n+".toml") + " exists. To move that instance to the recipe, root sets replace = true in a request file"
	}
	if there(recipe.RecordPath(a.ConfigDir, n)) {
		return "the name " + n + " is taken: its recipe record " + recipe.RecordPath(a.ConfigDir, n) + " exists"
	}
	if a.Cfg != nil && slices.Contains(a.Cfg.Instances, n) {
		return "the name " + n + " is taken: listener.toml lists it"
	}
	if a.Cfg != nil {
		// Bootstrap refuses this for every way to add an instance. Here
		// too, so that a request from the chat is refused before root
		// keeps it, and at Apply with the cleanup of a refusal.
		u := "pullgate-check-" + n
		if ch, ok := a.Cfg.ChannelOfUser(u); ok {
			return "the name " + n + " is not free: its check user " + u + " is the user of the channel " + ch + ". Fix: use another name"
		}
	}
	for _, base := range []string{a.StateBase, a.SpoolBase} {
		if base == "" {
			continue
		}
		if there(filepath.Join(base, n)) {
			return "the name " + n + " is taken: " + filepath.Join(base, n) + " is left from an instance. Fix: remove it as root, if that instance is gone"
		}
	}
	dir := r.RepoDir
	if dir == "" {
		dir = "."
	}
	names, err := config.InstanceNames(a.ConfigDir)
	if err != nil {
		return "the configs in " + a.ConfigDir + " cannot be listed, so the add cannot check the folders of the other instances: " + err.Error()
	}
	hosts := filepath.Join(a.ConfigDir, n+".known_hosts")
	for _, other := range names {
		var c struct {
			Repo struct {
				URL        string `toml:"url"`
				Dir        string `toml:"dir"`
				KnownHosts string `toml:"known_hosts"`
			} `toml:"repo"`
		}
		if _, err := toml.DecodeFile(filepath.Join(a.ConfigDir, other+".toml"), &c); err != nil {
			return "the config of " + other + " cannot be read, so the add cannot check its folder: " + config.TOMLError(err).Error()
		}
		if kh := c.Repo.KnownHosts; kh != "" && sameFile(kh, hosts) {
			// The add writes this file.
			return "the name " + n + " is not free: the instance " + other + " uses " + hosts + ". Fix: use another name"
		}
		od := c.Repo.Dir
		if od == "" {
			od = "."
		}
		if sameRepo(c.Repo.URL, r.Repo) && nested(od, dir) {
			return "the folder " + dir + " of " + r.Repo + " is the folder of the instance " + other + " (or holds it). Fix: give repo_dir a folder of its own"
		}
	}
	return ""
}

// sameFile is true when two paths are one path, or one file (a link).
func sameFile(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

// sameRepo is true when two repo URLs name the same repo: user@host:path
// and ssh://user@host/path are the same, and a ".git" or "/" at the end
// does not count.
func sameRepo(a, b string) bool { return repoKey(a) == repoKey(b) }

func repoKey(u string) string {
	if p, err := gitx.LocalPath(u); err == nil && p != "" {
		return "local:" + strings.TrimSuffix(strings.TrimRight(p, "/"), ".git")
	}
	if rest, ok := strings.CutPrefix(u, "ssh://"); ok {
		// The default port does not count.
		if host, path, ok := strings.Cut(rest, "/"); ok {
			rest = strings.TrimSuffix(host, ":22") + "/" + path
		}
		u = rest
	} else if at, path, ok := strings.Cut(u, ":"); ok && !strings.Contains(at, "/") {
		// host:path and host:/path are one repo.
		u = at + "/" + strings.TrimLeft(path, "/")
	}
	u = strings.TrimSuffix(strings.TrimRight(u, "/"), ".git")
	return strings.ToLower(u)
}

// nested is true when one of two folders of a repo holds the other, or
// they are the same ("." is the top).
func nested(a, b string) bool {
	if a == "." || b == "." || a == b {
		return true
	}
	return strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// questionKey is the deploy key line of the question. For a repo on an
// ssh host with no deploy_key, root makes NAME.key now (root, 0600), so
// the question shows its public line, and returns the SHA-256 of the new
// key (Skip and expiry remove only that file). A key that is there is
// shown and kept, with no hash.
func (a *Adder) questionKey(ctx context.Context, r *Request) (string, string, error) {
	if local, _ := gitx.LocalPath(r.Repo); local != "" {
		return "", "", nil
	}
	if r.DeployKey != "" {
		return "", "", nil
	}
	key := filepath.Join(a.ConfigDir, r.Name+".key")
	prog := a.SSHKeygen
	if prog == "" || !filepath.IsAbs(prog) {
		prog = "/usr/bin/ssh-keygen"
	}
	made := false
	if _, err := os.Lstat(key); errors.Is(err, fs.ErrNotExist) {
		if _, perr := os.Lstat(key + ".pub"); !errors.Is(perr, fs.ErrNotExist) {
			return "", "", fmt.Errorf("%s.pub exists without %s. Fix: remove %s.pub as root, then send /add", key, key, key)
		}
		if err := a.makeKey(ctx, prog, r.Name, key); err != nil {
			return "", "", err
		}
		made = true
	} else if err != nil {
		return "", "", err
	} else if _, perr := os.Lstat(key + ".pub"); perr != nil {
		return "", "", fmt.Errorf("%s has no %s.pub, which the add needs. Fix: as root, run ssh-keygen -y -f %s > %s.pub, then send /add", key, key, key, key)
	} else if perr := safedir.CheckFile(key+".pub", a.UID, false); perr != nil {
		// Bootstrap prints this file in the log: never through a link,
		// which could lead to the private key.
		return "", "", fmt.Errorf("the public deploy key: %w", perr)
	}
	if err := safedir.CheckFile(key, a.UID, true); err != nil {
		if made {
			a.removeKey(r.Name, "")
		}
		return "", "", fmt.Errorf("the deploy key: %w", err)
	}
	hash := ""
	if made {
		var herr error
		if hash, herr = keyHash(key); herr != nil {
			a.removeKey(r.Name, "")
			return "", "", herr
		}
	}
	// The line comes from the checked private key, never from a .pub
	// file that may be another key.
	cmd := exec.CommandContext(ctx, prog, "-y", "-P", "", "-f", key) //nolint:gosec // a fixed program, a checked path
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	out, err := cmd.Output()
	line := strings.TrimSpace(string(out))
	if err != nil || len(line) > 2048 || !strings.HasPrefix(line, "ssh-") || !plainLine(line) {
		if made {
			a.removeKey(r.Name, hash)
		}
		return "", "", fmt.Errorf("the public key of %s cannot be read (ssh-keygen -y). Fix: check the key, or remove %s and %s.pub as root, then send /add", key, key, key)
	}
	return line, hash, nil
}

// plainLine is true for printable ASCII; spaces are allowed.
func plainLine(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < ' ' || s[i] >= 0x7f {
			return false
		}
	}
	return true
}

// makeKey makes the key pair in a new private folder next to key, then
// links both files into place; a link fails when the name is taken, so a
// key that came up in the meantime is never replaced or removed.
func (a *Adder) makeKey(ctx context.Context, prog, name, key string) error {
	tmp, err := os.MkdirTemp(filepath.Dir(key), ".add-key-")
	if err != nil {
		return fmt.Errorf("make a folder for the new deploy key: %w. Fix: check that root can write %s", err, filepath.Dir(key))
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	k := filepath.Join(tmp, "key")
	cmd := exec.CommandContext(ctx, prog, "-q", "-t", "ed25519", "-N", "", "-C", "pullgate-"+name, "-f", k) //nolint:gosec // a fixed program, a checked name
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ssh-keygen for %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	if err := os.Chmod(k, 0o600); err != nil {
		return err
	}
	if err := os.Link(k, key); err != nil {
		return fmt.Errorf("put the new deploy key in place: %w. Fix: send /add again", err)
	}
	if err := os.Link(k+".pub", key+".pub"); err != nil {
		_ = os.Remove(key)
		return fmt.Errorf("put the new public key in place: %w. Fix: remove %s.pub as root, then send /add", err, key)
	}
	return nil
}

func sha256Of(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}

// keyHash is the SHA-256 of the private key file that root made for a
// question: Skip and expiry remove only that same file.
func keyHash(path string) (string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // root's own config folder, checked
	if err != nil {
		return "", fmt.Errorf("read the deploy key %s: %w", path, err)
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

// removeKey removes NAME.key and NAME.key.pub that root made for a
// question. With a hash, only when the key is still that file and no
// instance NAME uses it (NAME.toml): a key that bootstrap took over in
// the meantime stays.
func (a *Adder) removeKey(name, hash string) {
	key := filepath.Join(a.ConfigDir, name+".key")
	if hash != "" {
		if _, err := os.Lstat(filepath.Join(a.ConfigDir, name+".toml")); !errors.Is(err, fs.ErrNotExist) {
			a.Log.Warn("the deploy key made for the question is kept: an instance may use it now", "file", key)
			return
		}
		if h, err := keyHash(key); err != nil || h != hash {
			a.Log.Warn("the deploy key made for the question is kept: it changed", "file", key)
			return
		}
		if other := a.keyUser(key); other != "" {
			a.Log.Warn("the deploy key made for the question is kept: another instance may use it", "file", key, "instance", other)
			return
		}
	}
	for _, p := range []string{key, key + ".pub"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			a.Log.Error("remove the deploy key made for the question", "file", p, "err", err)
		}
	}
}

// readBounded reads the file p, not through a link, and refuses one of
// more than max bytes.
func readBounded(p string, max int64) ([]byte, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscallNoFollow, 0) //nolint:gosec // root's file, checked
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s is larger than %d bytes", p, max)
	}
	return b, nil
}

// keyUser is the name of an instance whose config names key as its
// deploy_key, or "?" when a config cannot be read (the key is kept), or
// "" for none.
func (a *Adder) keyUser(key string) string {
	names, err := config.InstanceNames(a.ConfigDir)
	if err != nil {
		return "?"
	}
	for _, n := range names {
		var c struct {
			Repo struct {
				DeployKey string `toml:"deploy_key"`
			} `toml:"repo"`
		}
		b, err := os.ReadFile(filepath.Join(a.ConfigDir, n+".toml")) //nolint:gosec // root's config folder
		if err != nil {
			return "?"
		}
		if _, err := toml.Decode(string(b), &c); err != nil {
			return "?"
		}
		if c.Repo.DeployKey == "" {
			continue
		}
		if filepath.Clean(c.Repo.DeployKey) == key {
			return n
		}
		// The same file by another path (a link): kept too.
		fa, err1 := os.Stat(c.Repo.DeployKey)
		fb, err2 := os.Stat(key)
		if err2 != nil {
			return "?"
		}
		if err1 == nil && os.SameFile(fa, fb) {
			return n
		}
	}
	return ""
}

// ask records the question in the state, then writes it to the outbox.
func (a *Adder) ask(st *State, f *File, pv *bootstrap.Preview, key, hash string, by []string, rep *replacing) (Result, error) {
	made := hash != ""
	hostsSum := ""
	hosts := f.Request.KnownHosts
	if rep != nil {
		hosts = rep.hosts
	}
	if p := hosts; p != "" {
		b, err := readBounded(p, MaxKnownHosts)
		if err != nil {
			if made {
				a.removeKey(f.Request.Name, hash)
			}
			return "", fmt.Errorf("read known_hosts %s: %w", p, err)
		}
		hostsSum = hex.EncodeToString(sha256Of(b))
	}
	c, err := state.NewCode()
	if err != nil {
		if made {
			a.removeKey(f.Request.Name, hash)
		}
		return "", err
	}
	now := a.now()
	if a.FromTelegram(f.Path) {
		// The chat line names who sent the fields, from root's
		// record of the take, not who sent a later /add.
		by = []string{"an unknown approver"}
		if m, ok := st.FromChat[f.Request.Name]; ok && m.SHA256 == f.SHA256 {
			by = []string{m.Why}
		}
	}
	q := &Question{ID: st.NextID, Code: c, Asked: now, Expires: now.Add(QuestionTTL), Name: f.Request.Name, Path: f.Path, SHA256: f.SHA256, KeyMade: made, KeyHash: hash, HostsSum: hostsSum, By: by}
	if rep != nil {
		q.Replace, q.ConfigSum, q.NewSum = true, rep.sum, rep.newSum
	}
	for _, ch := range a.outChans() {
		q.Channels = append(q.Channels, ch.Name)
	}
	if len(q.Channels) == 0 {
		if made {
			a.removeKey(q.Name, hash)
		}
		return ResNothing, errors.New("no channel has an approver with update = true. Fix: set update = true for an [[approver]] in listener.toml")
	}
	text := ""
	if rep != nil {
		text = rep.text + clock(q.Expires) + "."
	} else {
		text = a.questionText(q, f.Request, pv, key)
	}
	before := st.Asks
	delete(st.Waiting, q.Name)
	st.NextID++
	st.Question = q
	st.Asks = append(recentAsks(st, now), now)
	if err := a.save(st); err != nil {
		if made {
			a.removeKey(q.Name, hash)
		}
		return "", err
	}
	m := spool.Message{Kind: spool.KindAsk, Question: q.ID, Code: q.Code, Expires: q.Expires, Text: text}
	if !a.send(m, q.Replace) {
		st.Question, st.Asks = nil, before
		if made {
			a.removeKey(q.Name, hash)
		}
		_ = a.save(st)
		return "", errors.New("write the add question to the outbox: no channel took it. Fix: run pullgate doctor")
	}
	a.Log.Info("asked", "question", q.ID, "name", q.Name, "recipe", pv.Source.Slug()+" v"+pv.Source.Version, "sha256", pv.SHA256, "request", f.Path)
	return ResAsked, nil
}

// full shows a value of the request in full, in <code>: Parse let only
// short printable ASCII through, so nothing is cut.
func full(s string) string { return "<code>" + html.EscapeString(s) + "</code>" }

// questionText is the question, without the head: what the tap adds.
func (a *Adder) questionText(q *Question, r *Request, pv *bootstrap.Preview, key string) string {
	src := pv.Source
	esc := html.EscapeString
	dir := r.RepoDir
	if dir == "" {
		dir = "the top of the repo"
	}
	var lines []string
	if a.FromTelegram(q.Path) {
		lines = append(lines, TelegramLine+": the fields came from a message of <b>"+esc(strings.Join(q.By, ", "))+"</b>, not from a file of root")
	}
	lines = append(lines,
		"⚠ add <b>"+esc(r.Name)+"</b>: "+esc(src.Slug())+" v"+esc(src.Version)+" (its setup and apply run as root)",
		"Recipe: "+full(r.Recipe),
		"File: "+full(src.File)+", SHA-256 "+message.Code(pv.SHA256),
		"Verifier: code6x.pullgate/verify-gh passed: repo "+full(src.Slug())+", signer workflow "+full(pv.Workflow)+", ref "+full("refs/heads/main"),
		"Recipe instance: "+message.Code(pv.Instance),
		"Repo: "+full(r.Repo)+", branch "+full(r.Branch)+", folder "+esc(dir),
	)
	if r.KnownHosts != "" {
		lines = append(lines, "Host keys: "+full(r.KnownHosts))
	}
	lines = append(lines, "Request: "+message.Code(q.Path))
	switch {
	case key != "":
		lines = append(lines, "", "Add this deploy key on the git host first, <b>read-only: do not tick Allow write access</b>:", full(key))
		if u := config.DeployKeyURL(r.Repo); u != "" {
			lines = append(lines, "GitHub: "+esc(u))
		}
	case r.DeployKey != "":
		lines = append(lines, "", "Shared key: "+full(r.DeployKey)+", no new key.")
	default:
		lines = append(lines, "", "A local repo: no deploy key.")
	}
	lines = append(lines, "", "Apply adds the instance: its users and units, its config from the recipe, the recipe's setup as root, and doctor. The question expires at "+clock(q.Expires)+".")
	return strings.Join(lines, "\n")
}

// expire closes the open question when its time is up: the key made for
// it is removed, and the request is not asked again by the timer until
// it changes or /add asks.
func (a *Adder) expire(st *State) bool {
	q := st.Question
	if q == nil || a.now().Before(q.Expires) {
		return false
	}
	a.edit(q, "Expired: the add question was not answered in time. "+q.nothing()+" Send <code>/add</code> to ask again.")
	a.Log.Info("the add question expired", "question", q.ID, "name", q.Name)
	a.close(st, q, "expired")
	return true
}

// close ends the open question q that was not applied: the key made for
// it goes, and the request is marked skipped.
func (a *Adder) close(st *State, q *Question, why string) {
	if q.KeyMade {
		a.removeKey(q.Name, q.KeyHash)
	}
	if st.Skipped == nil {
		st.Skipped = map[string]Mark{}
	}
	st.Skipped[q.Name] = Mark{SHA256: q.SHA256, Why: why, At: a.now()}
	st.Question = nil
	if a.FromTelegram(q.Path) {
		// A request from the chat is asked once: to ask again, it is
		// sent again.
		a.removeTelegram(q.Path, q.SHA256)
	}
}

// refused checks one decision for the open question: only an approver
// with update = true of a channel that got the question, at the level
// chat.
func (a *Adder) refused(q *Question, p pending) string {
	ap := p.Approval
	switch {
	case ap.Action != "apply" && ap.Action != "skip":
		return "the action is not one of the question's"
	case a.noConfig || a.Cfg == nil:
		return "no approvers are loaded (listener.toml)"
	case !slices.Contains(q.Channels, p.ch):
		return "the question was not sent on the channel " + p.ch
	case len(ap.Evidence) > 0 || a.Level == config.LevelSigned:
		return "an add with a passkey signature is not built"
	}
	if _, ok := a.Cfg.UpdateApprover(p.ch, ap.Approver); !ok {
		return "the approver is not an [[approver]] of the channel " + p.ch + " with update = true"
	}
	return ""
}

// stillAllowed is asked by bootstrap under the lock of the updates, right
// before its first write: the approver of p may still approve q, and the
// chat may still ask for its recipe. The config may have changed since the
// tap was read.
func (a *Adder) stillAllowed(q *Question, p pending, r *Request) error {
	if err := a.checkNoUpdate(); err != nil {
		return &notAllowedError{"nothing was written: " + err.Error() + ". Fix: ask again"}
	}
	now := *a // Cfg of a stays: the reply about a refusal goes out with it
	now.reload()
	why := now.refused(q, p)
	if why == "" && now.BadChannels != nil && now.BadChannels(now.Cfg)[p.ch] != nil {
		why = "the plugin of the channel " + p.ch + " is refused"
	}
	if why == "" && a.FromTelegram(q.Path) {
		why = now.telegramNotAllowed(r)
	}
	if why == "" {
		return nil
	}
	if !strings.Contains(why, "Fix: ") {
		why += ". Fix: look at " + filepath.Join(a.ConfigDir, "listener.toml") + ", then ask again"
	}
	return &notAllowedError{"nothing was written, the config changed after the tap: " + why}
}

// decide takes the decisions of one start. One Skip wins over Apply.
func (a *Adder) decide(ctx context.Context, st *State, ps []pending, inboxErr bool) (Result, error) {
	q := st.Question
	var apply, skip *pending
	closed := false
	for i := range ps {
		p := &ps[i]
		if p.Err != nil {
			// It may have been a Skip: no Apply in this start.
			inboxErr = true
			a.Log.Warn("a bad decision file, removed", "file", p.Name, "channel", p.ch, "err", p.Err)
			continue
		}
		if q == nil || subtle.ConstantTimeCompare([]byte(q.Code), []byte(p.Approval.QuestionID)) != 1 {
			closed = true
			continue
		}
		if why := a.refused(q, *p); why != "" {
			a.Log.Warn("decision refused", "question", q.ID, "channel", p.ch, "reason", why)
			continue
		}
		switch {
		case p.Approval.Action == "skip" && skip == nil:
			skip = p
		case p.Approval.Action == "apply" && apply == nil:
			apply = p
		}
	}
	if closed && skip == nil && apply == nil {
		a.Log.Info("a decision for no open add question, ignored")
		a.notice("A tap came for an add question that is closed. Nothing was added. Send <code>/add</code> to ask again.")
	}
	p := skip
	if p == nil {
		p = apply
	}
	if p == nil {
		return ResNothing, nil
	}
	who, _ := a.Cfg.UpdateApprover(p.ch, p.Approval.Approver)
	now := a.now()
	a.Log.Info("decision", "question", q.ID, "action", p.Approval.Action, "approver", who.Name, "channel", p.ch, "name", q.Name)
	if now.Before(q.Asked) || !now.Before(q.Expires) {
		a.close(st, q, "expired")
		a.reply(q, "Expired. "+q.nothing()+" Send <code>/add</code> to ask again.")
		return ResNothing, a.save(st)
	}
	if p.Approval.Action == "skip" {
		a.close(st, q, "skipped by "+who.Name)
		a.reply(q, "Skipped by <b>"+html.EscapeString(who.Name)+"</b>. "+q.nothing()+" The timer does not ask about this request again until it changes; <code>/add</code> asks again.")
		return ResSkipped, a.save(st)
	}
	if inboxErr {
		a.Log.Warn("Apply not used: an inbox could not be read, and it may hold a Skip", "question", q.ID)
		a.close(st, q, "not used: an inbox could not be read")
		a.reply(q, "The Apply was not used: an inbox of the host could not be read, and it may hold a Skip. "+q.nothing()+" Send <code>/add</code> to ask again; if this stays, run pullgate doctor on the host.")
		return ResNothing, a.save(st)
	}
	// The code works once.
	st.Question = nil
	if err := a.save(st); err != nil {
		return "", err
	}
	return a.apply(ctx, st, q, *p, who.Name)
}

// apply adds the instance of the question (DESIGN.md section 34): the
// request must be the one of the question, then the steps of bootstrap
// --add --recipe run, with the recipe folder checked again.
func (a *Adder) apply(ctx context.Context, st *State, q *Question, p pending, who string) (Result, error) {
	esc := html.EscapeString
	f, err := ReadFile(q.Path, a.UID)
	if err == nil && f.SHA256 != q.SHA256 {
		err = errors.New("the request changed after the question")
	}
	if err == nil && f.Request.Name != q.Name {
		err = errors.New("the request names another instance")
	}
	if err == nil {
		if why := a.refusedRequest(f); why != "" {
			err = errors.New(why)
		}
	}
	var old *config.Instance
	if err == nil && f.Request.Replace != q.Replace {
		err = errors.New("the request changed after the question")
	}
	if err == nil && q.Replace {
		var why string
		if old, _, why = a.oldInstance(f.Request); why != "" {
			err = errors.New(why)
		} else if old.SHA256 != q.ConfigSum {
			err = errors.New("the config " + old.Path + " changed after the question")
		}
	}
	var hosts []byte
	hostsFile := ""
	if err == nil {
		hostsFile = f.Request.KnownHosts
		if old != nil {
			hostsFile = old.Repo.KnownHosts
		}
	}
	if err == nil && hostsFile != "" {
		var kerr error
		if hosts, kerr = readBounded(hostsFile, MaxKnownHosts); kerr != nil || hex.EncodeToString(sha256Of(hosts)) != q.HostsSum {
			err = errors.New("the known_hosts file changed after the question")
		}
	}
	if err == nil && q.KeyMade {
		if h, kerr := keyHash(filepath.Join(a.ConfigDir, q.Name+".key")); kerr != nil || h != q.KeyHash {
			err = errors.New("the deploy key made for the question changed or is gone")
		}
	}
	if err != nil {
		if q.KeyMade {
			a.removeKey(q.Name, q.KeyHash)
		}
		a.Log.Warn("not added: the request is not the one of the question", "name", q.Name, "err", err)
		again := "The request is looked at again (send <code>/add</code>)."
		if a.FromTelegram(q.Path) {
			// A request from the chat is asked once.
			a.removeTelegram(q.Path, q.SHA256)
			again = "The request from the chat is removed; send it again to ask again."
		}
		no := "Not added: "
		if q.Replace {
			no = "Not replaced: "
		}
		a.reply(q, no+reason(err.Error())+". "+q.nothing()+" "+again)
		return ResRefused, a.save(st)
	}
	allowed := func() error { return a.stillAllowed(q, p, f.Request) }
	if q.Replace {
		return a.replace(ctx, st, q, f, old, who, allowed)
	}
	run := a.RunBootstrap
	if run == nil {
		run = bootstrap.Run
	}
	a.Log.Info("adding", "name", q.Name, "approver", who, "request", q.Path)
	o := a.options(f.Request, nil)
	o.KeyMade, o.Allowed = q.KeyMade, allowed
	if hosts != nil {
		// Bootstrap reads the host keys that the owner approved, from a
		// private copy, not the file that root may change meanwhile.
		tmp, terr := os.MkdirTemp(a.ConfigDir, ".add-hosts-")
		if terr == nil {
			defer func() { _ = os.RemoveAll(tmp) }()
			kh := filepath.Join(tmp, "known_hosts")
			if terr = os.WriteFile(kh, hosts, 0o600); terr == nil {
				o.Instances[0].KnownHosts = kh
			}
		}
		if terr != nil {
			a.Log.Error("copy the approved known_hosts", "err", terr)
			if q.KeyMade {
				a.removeKey(q.Name, q.KeyHash)
			}
			again := "Send <code>/add</code> to ask again."
			if a.FromTelegram(q.Path) {
				a.removeTelegram(q.Path, q.SHA256)
				again = "The request from the chat is removed; send it again to ask again."
			}
			a.reply(q, "Not added: the approved host keys could not be copied: "+message.Reason(terr.Error())+". "+again)
			return ResRefused, a.save(st)
		}
	}
	err = run(ctx, o)
	if no := (*notAllowedError)(nil); errors.As(err, &no) && a.FromTelegram(q.Path) {
		// A request from the chat is asked once, and the key made for it
		// goes with it: a later /add must not find it again.
		if q.KeyMade {
			a.removeKey(q.Name, q.KeyHash)
		}
		a.removeTelegram(q.Path, q.SHA256)
		a.Log.Warn("not added: the approval does not count any more", "name", q.Name, "err", err)
		a.reply(q, "Not added: "+message.Reason(err.Error())+". The request from the chat is removed; send it again to ask again.")
		return ResRefused, a.save(st)
	}
	if err != nil {
		if st.Failed == nil {
			st.Failed = map[string]Mark{}
		}
		st.Failed[q.Name] = Mark{SHA256: q.SHA256, Why: err.Error(), At: a.now()}
		a.Log.Error("add failed", "name", q.Name, "err", err)
		fix := "Fix it, then send <code>/add</code> to ask again."
		if _, cerr := os.Lstat(filepath.Join(a.ConfigDir, q.Name+".toml")); cerr == nil {
			// A late step failed: the instance is partly there, and a
			// new /add refuses its name.
			fix = "Some steps were done: " + message.Code(filepath.Join(a.ConfigDir, q.Name+".toml")) + " exists. Fix: as root, run <code>pullgate doctor</code> and fix what it says, or remove the instance by hand (its config, units, users and folders), then send <code>/add</code>."
		}
		a.reply(q, "❌ <b>"+esc(q.Name)+"</b> was not added (Apply by <b>"+esc(who)+"</b>): "+message.Reason(err.Error())+"\n"+fix)
		return ResFailed, a.save(st)
	}
	where := a.markDone(st, q, "added by "+who)
	a.Log.Info("added", "name", q.Name, "approver", who)
	a.reply(q, "✅ <b>"+esc(q.Name)+"</b> is added (Apply by <b>"+esc(who)+"</b>): its units are enabled and doctor passed. Its first question comes when its timer runs. "+where)
	return ResAdded, a.save(st)
}

// markDone renames the request of q to NAME.toml.done and marks it done.
// It returns the sentence about it for the reply.
func (a *Adder) markDone(st *State, q *Question, why string) string {
	done := q.Path + DoneSuffix
	where := "The request is now " + message.Code(done) + "."
	// Rename first, then check what was renamed: a file that root
	// changed while the add ran goes back as a new request.
	if err := os.Rename(q.Path, done); err != nil {
		where = "The request " + message.Code(q.Path) + " could not be renamed to .done; remove it as root."
		a.Log.Error("mark the request as done", "file", q.Path, "err", err)
	} else if b, rerr := os.ReadFile(done); rerr != nil || hex.EncodeToString(sha256Of(b)) != q.SHA256 { //nolint:gosec // root's own folder
		where = "The request " + message.Code(q.Path) + " changed while the add ran; it is kept as a new request."
		a.Log.Warn("the request changed while the add ran; it is not marked done", "file", q.Path)
		if _, lerr := os.Lstat(q.Path); errors.Is(lerr, fs.ErrNotExist) {
			if err := os.Rename(done, q.Path); err != nil {
				a.Log.Error("put the changed request back", "file", done, "err", err)
			}
		}
	}
	if st.Done == nil {
		st.Done = map[string]Mark{}
	}
	st.Done[q.Name] = Mark{SHA256: q.SHA256, Why: why, At: a.now()}
	return where
}

func clock(t time.Time) string { return t.UTC().Format("15:04") + " UTC" }

// Question is the open add question.
type Question struct {
	ID       int64     `json:"id"`
	Code     string    `json:"code"`
	Asked    time.Time `json:"asked"`
	Expires  time.Time `json:"expires"`
	Name     string    `json:"name"`
	Path     string    `json:"path"`
	SHA256   string    `json:"sha256"` // of the request file
	KeyMade  bool      `json:"key_made,omitempty"`
	KeyHash  string    `json:"key_hash,omitempty"`  // the SHA-256 of the key root made
	HostsSum string    `json:"hosts_sum,omitempty"` // the SHA-256 of the known_hosts file of the request
	Channels []string  `json:"channels"`
	By       []string  `json:"by,omitempty"`
	// Replace: Apply moves the instance that is there to the recipe.
	// ConfigSum is the SHA-256 of its NAME.toml at the question.
	// NewSum is the SHA-256 of the config that the recipe makes.
	Replace   bool   `json:"replace,omitempty"`
	ConfigSum string `json:"config_sum,omitempty"`
	NewSum    string `json:"new_sum,omitempty"`
}

// Mark is a request that was skipped, failed or done, by the SHA-256 of
// its content.
type Mark struct {
	SHA256 string    `json:"sha256"`
	Why    string    `json:"why"`
	At     time.Time `json:"at"`
}

// State is /var/lib/pullgate/_add/state.json.
type State struct {
	NextID   int64           `json:"next_id"`
	Question *Question       `json:"question,omitempty"`
	Asks     []time.Time     `json:"asks,omitempty"`
	Checks   []time.Time     `json:"checks,omitempty"` // the checks before a question, of the last 24 hours
	LookAt   time.Time       `json:"look_at"`
	Skipped  map[string]Mark `json:"skipped,omitempty"`
	Failed   map[string]Mark `json:"failed,omitempty"`
	Done     map[string]Mark `json:"done,omitempty"`
	// FromChat records the requests from the chat by name: the SHA-256
	// of the fields and, in Why, the approver who sent them.
	FromChat map[string]Mark `json:"from_chat,omitempty"`
	// Waiting are the replace requests that wait for a question or an
	// apply of their instance; the owner was told once.
	Waiting map[string]Mark `json:"waiting,omitempty"`
	// Replacing is set while a replace runs. A start that finds it knows
	// that the one before was killed, and puts the old config back.
	Replacing *Replacing `json:"replacing,omitempty"`
}

func recentAsks(st *State, now time.Time) []time.Time { return recentTimes(st.Asks, now) }

func recentTimes(ts []time.Time, now time.Time) []time.Time {
	var out []time.Time
	for _, t := range ts {
		if d := now.Sub(t); d < 24*time.Hour && d > -24*time.Hour {
			out = append(out, t)
		}
	}
	return out
}

func (a *Adder) stateFile() string { return filepath.Join(a.Dir(), "state.json") }

// Load reads the state, for pullgate status --add.
func (a *Adder) Load() (*State, error) { return a.load() }

func (a *Adder) load() (*State, error) {
	b, err := os.ReadFile(a.stateFile())
	if errors.Is(err, fs.ErrNotExist) {
		return &State{NextID: 1}, nil
	}
	if err != nil {
		return nil, err
	}
	s := &State{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	err = dec.Decode(s)
	if err == nil && dec.More() {
		err = errors.New("data after the object")
	}
	if err == nil {
		var extra json.RawMessage
		if derr := dec.Decode(&extra); !errors.Is(derr, io.EOF) {
			err = errors.New("data after the object")
		}
	}
	if err != nil {
		return nil, fmt.Errorf("the add state %s is broken: %w. Fix: remove it; an open add question then stops working", a.stateFile(), err)
	}
	if s.NextID < 1 {
		s.NextID = 1
	}
	return s, nil
}

func (a *Adder) save(s *State) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return state.WriteFileAtomic(a.stateFile(), append(b, '\n'), 0o600)
}

// Status is the text of pullgate status --add.
func (a *Adder) Status(st *State) string {
	var b strings.Builder
	var who []string
	if a.Cfg != nil {
		for _, ap := range a.Cfg.Approvers {
			if ap.Update {
				who = append(who, ap.Name+" ("+ap.Channel+")")
			}
		}
	}
	if len(who) == 0 {
		who = []string{"nobody (no [[approver]] has update = true)"}
	}
	fmt.Fprintf(&b, "add: /add allowed for: %s\n", strings.Join(who, ", "))
	fmt.Fprintf(&b, "requests: %s\n", a.RequestDir())
	if q := st.Question; q != nil {
		fmt.Fprintf(&b, "question: open for %s (%s), asked %s, expires %s\n", q.Name, q.Path, q.Asked.UTC().Format(time.RFC3339), q.Expires.UTC().Format(time.RFC3339))
	} else {
		b.WriteString("question: none\n")
	}
	for _, kind := range []struct {
		what  string
		marks map[string]Mark
	}{{"skipped", st.Skipped}, {"failed", st.Failed}, {"waiting", st.Waiting}, {"done", st.Done}} {
		for _, n := range slices.Sorted(mapsKeys(kind.marks)) {
			m := kind.marks[n]
			fmt.Fprintf(&b, "%s: %s at %s: %s\n", kind.what, n, m.At.UTC().Format(time.RFC3339), m.Why)
		}
	}
	return b.String()
}

func mapsKeys(m map[string]Mark) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}
