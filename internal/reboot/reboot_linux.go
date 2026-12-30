package reboot

import (
	"bytes"
	"context"
	"crypto/subtle"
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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/hostcheck"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// The limits of /reboot (DESIGN.md section 33).
const (
	// QuestionTTL is how long the question can be answered.
	QuestionTTL = 10 * time.Minute
	// AskGap is the least time between two questions: root acts on at
	// most one /reboot in 10 minutes.
	AskGap = 10 * time.Minute
	// RebootGap is the least time between two reboots that root starts.
	RebootGap = 10 * time.Minute
	// MaxRebootsPerDay is the most reboots that root starts in 24 hours.
	// A reboot by hand is never counted.
	MaxRebootsPerDay = 3
	// DefaultLockWait is how long root waits for a running apply.
	DefaultLockWait = 5 * time.Minute
	// DefaultDownWait is how long root waits for the host to go down
	// after the reboot command returned.
	DefaultDownWait = 5 * time.Minute
	// maxText is the most characters of the text of a message, below the
	// 4096 of Telegram, with room for the head.
	maxText = 3500
	// HostCheckWait is the longest time after a boot that "Up again"
	// waits for the result of the host check of that boot.
	HostCheckWait = 15 * time.Minute
	// NoticeGap is the least time between two notices "A reboot is
	// needed".
	NoticeGap = 24 * time.Hour
	// MarkerTTL is how long a marker waits for an outbox that takes
	// "Up again". After that it is dropped.
	MarkerTTL = 24 * time.Hour
	// CommandTimeout is the time limit of the reboot command.
	CommandTimeout = 2 * time.Minute
)

// The files of the kernel and of the packages, by default.
const (
	DefaultBootIDFile   = hostcheck.DefaultBootIDFile
	DefaultUptimeFile   = "/proc/uptime"
	DefaultRequiredFile = "/run/reboot-required"
	DefaultPkgsFile     = "/run/reboot-required.pkgs"
)

// DirName is the folder of /reboot in the state folder and in the spool.
const DirName = spool.RebootName

// cmdPath is the PATH of the reboot command.
const cmdPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// Channel is the spool of /reboot of one approval channel.
type Channel struct {
	Name   string
	Spool  spool.Dirs
	Owners spool.Owners
}

// Rebooter holds what root needs for one start of pullgate reboot. Fields
// with a nil or zero value get the production default.
type Rebooter struct {
	Cfg *config.Listener
	// Level is the level of the host: the highest of any instance and
	// the floor of listener.toml (DESIGN.md section 30). At "signed",
	// /reboot is refused: a reboot with a passkey is not built.
	Level string
	// Reload reads Cfg and Level again under the lock of the updates, at
	// the start and right before the reboot. A nil Cfg refuses every
	// request and decision.
	Reload func() (*config.Listener, string)
	// BadChannels returns the error of each channel of listener.toml
	// whose plugin is refused (plugin.BadChannels). It is asked under the
	// lock, after Reload (tellBusy: with no lock). nil: none is.
	BadChannels func(*config.Listener) map[string]error
	// Still is asked first under the lock of the updates. An error: another
	// pullgate was installed while this one waited, and nothing is taken.
	// nil: no check.
	Still     func() error
	StateBase string // /var/lib/pullgate
	// ConfigDir is /etc/pullgate: its instance configs count as
	// instances too, also those that listener.toml does not list.
	ConfigDir string
	// Channels are the spools of /reboot of every channel; the first is
	// the listener's.
	Channels []Channel
	UID      uint32 // root: owns the state and the spool
	Host     string // shown in each message
	Log      *slog.Logger
	Now      func() time.Time

	// Only tests set these.
	BootIDFile   string
	UptimeFile   string
	RequiredFile string
	PkgsFile     string
	// Command runs the reboot command; nil runs it as root.
	Command func(ctx context.Context, argv []string) error
	// LockWait, DownWait and SentWait: 0 is the default.
	LockWait time.Duration
	DownWait time.Duration
	SentWait time.Duration

	noConfig bool
}

// Result is what one start did, for the log.
type Result string

// The results.
const (
	ResNothing   Result = "nothing to do"
	ResAsked     Result = "asked"
	ResCancelled Result = "cancelled"
	ResRefused   Result = "refused"
	ResRebooting Result = "rebooting"
	ResFailed    Result = "reboot failed"
	ResUp        Result = "up again"
	ResNoticed   Result = "notice sent"
)

func (r *Rebooter) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func durOr(d, def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return d
}

// Dir is the state folder of /reboot: StateBase/_reboot.
func (r *Rebooter) Dir() string { return filepath.Join(r.StateBase, DirName) }

func (r *Rebooter) head() string {
	return "pullgate on <b>" + html.EscapeString(r.Host) + "</b>, reboot of the host"
}

// Argv is the reboot command: reboot.command of listener.toml, else
// systemctl reboot. It never comes from a repo or a recipe.
func Argv(c *config.Listener) []string {
	if c != nil && len(c.Reboot.Command) > 0 {
		return slices.Clone(c.Reboot.Command)
	}
	return []string{hostcheck.Systemctl(), "reboot"}
}

// outChans are the channels that get the messages of /reboot: those with
// an approver with reboot = true.
func (r *Rebooter) outChans() []Channel {
	if r.Cfg == nil {
		return nil
	}
	var out []Channel
	for _, c := range r.Channels {
		if slices.ContainsFunc(r.Cfg.Approvers, func(a config.Approver) bool { return a.Channel == c.Name && a.Reboot }) {
			out = append(out, c)
		}
	}
	return out
}

// send writes m with the head to every channel of outChans. It returns
// the name of the file, the same in each outbox, and whether one write
// worked.
func (r *Rebooter) send(m spool.Message) (string, bool) {
	m.Text = r.head() + "\n" + m.Text
	name := spool.NewMessageName()
	ok := false
	for _, c := range r.outChans() {
		if _, err := c.Spool.SendAs(c.Owners.ListenerGID, name, m); err != nil {
			r.Log.Error("write to the outbox", "kind", m.Kind, "channel", c.Name, "err", err)
			continue
		}
		ok = true
	}
	return name, ok
}

func (r *Rebooter) notice(text string) { r.send(spool.Message{Kind: spool.KindNotice, Text: text}) }

func (r *Rebooter) reply(q int64, text string) {
	r.send(spool.Message{Kind: spool.KindReply, Question: q, Text: text})
}

func (r *Rebooter) edit(q int64, text string) {
	r.send(spool.Message{Kind: spool.KindEdit, Question: q, Text: text})
}

// ensure makes the state folder (root, 0700) and the spool of each
// channel.
func (r *Rebooter) ensure() error {
	if err := safedir.CheckParents(r.StateBase, r.UID); err != nil {
		return fmt.Errorf("the state directory is not safe: %w", err)
	}
	p := r.Dir()
	if err := os.Mkdir(p, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("make %s: %w. Fix: check that root can write %s", p, err, r.StateBase)
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory. Fix: remove it", p)
	}
	if err := os.Chmod(p, 0o700); err != nil {
		return err
	}
	for i, c := range r.Channels {
		if err := c.Spool.Ensure(r.UID, c.Owners); err != nil {
			if i == 0 {
				return err
			}
			r.Log.Error("the spool of a channel", "channel", c.Name, "err", err)
		}
	}
	return nil
}

// pending is one decision, with the channel it came from.
type pending struct {
	spool.Entry
	ch string
}

// Run is one start of pullgate reboot: the "Up again" after a boot, the
// decisions, the requests, the expiry of the question, and the notice
// "A reboot is needed".
func (r *Rebooter) Run(ctx context.Context) (Result, error) {
	if err := r.ensure(); err != nil {
		return "", err
	}
	lock, err := state.Dir{Path: r.Dir()}.Lock(true)
	if err != nil {
		return "", fmt.Errorf("the lock of /reboot: %w. Fix: run pullgate doctor", err)
	}
	defer func() { _ = lock.Close() }()
	if err := r.rights(ctx); err != nil {
		return "", err
	}
	st, err := r.load()
	if err != nil {
		// Take the request, so the path unit does not start this again
		// and again, and tell the owner.
		if n, _ := r.takeRequests(); n.count > 0 {
			r.notice("Error: " + message.Code(err.Error()))
		}
		return "", err
	}
	res, err := r.afterBoot(st)
	if err != nil {
		return "", err
	}
	reqs, err := r.takeRequests()
	if err != nil {
		return "", err
	}
	var decisions []pending
	for _, c := range r.Channels {
		es, err := c.Spool.TakeApprovals(c.Owners.ListenerUID, 64)
		for _, e := range es {
			decisions = append(decisions, pending{Entry: e, ch: c.Name})
		}
		if err != nil {
			// Fail closed for that channel: its decisions wait.
			r.Log.Error("the inbox of a channel cannot be read", "channel", c.Name, "err", err)
		}
	}
	if r.expire(st) {
		if err := r.save(st); err != nil {
			return "", err
		}
	}
	if len(decisions) > 0 {
		dres, err := r.decide(ctx, st, decisions)
		if err != nil || dres == ResRebooting || dres == ResFailed {
			return dres, err
		}
		if dres != ResNothing {
			res = dres
		}
	}
	if reqs.count > 0 {
		return r.request(st, reqs.names)
	}
	if nres, err := r.needed(st); err != nil || nres != ResNothing {
		return nres, err
	}
	return res, nil
}

// rights reads who may ask and approve, and the reboot command, under the
// lock of the updates. The apply of a config instance (DESIGN.md section
// 38) holds that lock until it keeps the files that it wrote or puts the
// old ones back, so rights or a command that go away again never count. The
// lock is free again at the end: lockAll takes it after the locks of the
// instances.
func (r *Rebooter) rights(ctx context.Context) error {
	wait := durOr(r.LockWait, DefaultLockWait)
	lock, err := state.LockUpdates(ctx, r.StateBase, r.UID, wait, func(err error) {
		r.Log.Warn("waiting for the lock of the updates", "why", err)
	})
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		r.tellBusy()
		return fmt.Errorf("waited %s for the lock of the updates, so who may approve is not read. This start did nothing, and nothing was rebooted; the requests and taps are kept for the next start of pullgate-reboot.service: %w", durText(wait), err)
	}
	defer func() { _ = lock.Close() }()
	if err := (state.Dir{Path: r.Dir()}).ForgetLock(); err != nil {
		r.Log.Error("the record of a busy lock", "err", err)
	}
	if r.Still != nil {
		if err := r.Still(); err != nil {
			return err
		}
	}
	r.reload()
	return r.refuseChannels()
}

// tellBusy tells the owner that this start did nothing, when a tap or a
// request waits: at most once for each question (state.TellLock). It takes
// nothing. The message goes by the config of now, read without the lock: it
// decides nothing. A refused channel gets nothing.
func (r *Rebooter) tellBusy() {
	now := *r
	now.reload()
	if r.BadChannels != nil && now.Cfg != nil {
		bad := r.BadChannels(now.Cfg)
		now.Channels = slices.DeleteFunc(slices.Clone(r.Channels), func(c Channel) bool { return bad[c.Name] != nil })
	}
	if len(now.outChans()) == 0 {
		return
	}
	var q *Question
	key := ""
	if slices.ContainsFunc(now.Channels, func(c Channel) bool { return c.Spool.HasInbox() }) {
		if st, err := r.load(); err != nil {
			r.Log.Error("the open question is not known", "err", err)
		} else if q = st.Question; q != nil {
			key = state.QuestionKey(q.ID, q.Asked)
		}
	}
	request := slices.ContainsFunc(now.Channels, func(c Channel) bool { return c.Spool.HasCheck() })
	if err := (state.Dir{Path: r.Dir()}).TellLock(key, request, func(aboutQuestion bool) bool {
		m := spool.Message{Kind: spool.KindNotice, Text: state.LockBusyText("Nothing was done, and the host was not rebooted.")}
		if aboutQuestion {
			m.Kind, m.Question = spool.KindReply, q.ID
		}
		_, ok := now.send(m)
		return ok
	}); err != nil {
		r.Log.Error("the owner is not told that the lock is busy", "err", err)
	}
}

// reload reads Cfg and Level again. The caller holds the lock of the
// updates, or decides nothing with them (tellBusy, on a copy).
func (r *Rebooter) reload() {
	if r.Reload != nil {
		r.Cfg, r.Level = r.Reload()
		r.noConfig = r.Cfg == nil
	}
}

// lastLook reads the config again when every lock is held, right before
// the reboot: it may have changed since the question, or since the start of
// this run. It returns the reboot command, or why nothing may be rebooted:
// the approver of p may not reboot any more, or the command is not the one
// that the question showed.
func (r *Rebooter) lastLook(q *Question, p pending) (argv []string, why string) {
	now := *r // Cfg of r stays: the reply about a refusal goes out with it
	now.reload()
	argv = Argv(now.Cfg)
	why = now.refused(q, p)
	switch {
	case why != "":
	case now.BadChannels != nil && now.BadChannels(now.Cfg)[p.ch] != nil:
		why = "the plugin of the channel " + p.ch + " is refused"
	case !slices.Equal(argv, q.Command):
		return nil, "the reboot command is not the one that the question showed: reboot.command of listener.toml changed. Fix: check it; the next question shows the new one"
	default:
		return argv, ""
	}
	return nil, "the config of the host changed while root took the locks: " + why + ". Fix: look at listener.toml, and run pullgate doctor as root"
}

// refuseChannels looks at the plugin of every channel, under the lock
// (DESIGN.md section 30): a refused one is taken out of Channels and out
// of the open question, and what it wrote is removed, so that it never
// counts later. A refused first channel is an error.
func (r *Rebooter) refuseChannels() error {
	if r.BadChannels == nil || r.noConfig || r.Cfg == nil || len(r.Channels) == 0 {
		return nil // with no listener.toml every decision is refused
	}
	bad := r.BadChannels(r.Cfg)
	if len(bad) == 0 {
		return nil
	}
	plugin.DropRefused(r.Log, r.Channels[0].Spool.Base, spool.RebootName, r.Cfg, bad)
	r.Channels = slices.DeleteFunc(slices.Clone(r.Channels), func(c Channel) bool { return bad[c.Name] != nil })
	if st, err := r.load(); err != nil {
		r.Log.Error("the question of a refused channel cannot be closed", "err", err)
	} else if q := st.Question; q != nil {
		q.Channels = plugin.StillAsked(q.Channels, r.Cfg, bad)
		if len(q.Channels) == 0 {
			r.Log.Warn("the reboot question is closed: every channel that got it is refused", "question", q.ID)
			st.Question = nil
		}
		if err := r.save(st); err != nil {
			return err
		}
	}
	return plugin.FirstRefused(r.Cfg, bad)
}

// requests are the valid /reboot requests of one start.
type requests struct {
	count int
	names []string // the approvers who asked, by name
}

// takeRequests takes the requests of every channel. Only "reboot", in the
// spool of /reboot, from an approver of that channel with reboot = true
// counts; any other file is removed and logged.
func (r *Rebooter) takeRequests() (requests, error) {
	var out requests
	var err error
	for i, c := range r.Channels {
		ch := c.Name
		got, bad, terr := c.Spool.TakeRequests(c.Owners.ListenerUID, func(cmd, approver string) string {
			why := r.allow(ch, cmd, approver)
			if why == "" {
				a, _ := r.Cfg.RebootApprover(ch, approver)
				if !slices.Contains(out.names, a.Name) {
					out.names = append(out.names, a.Name)
				}
			}
			return why
		})
		out.count += got.Check
		for _, b := range bad {
			r.Log.Warn("a bad or refused file in the reboot requests, removed", "channel", ch, "err", b)
		}
		if other := got.Status + got.Pause + got.Resume + got.AskAgain + got.Doctor + got.Reapply; other > 0 {
			r.Log.Warn("a request of another command in the spool of /reboot, ignored", "channel", ch, "count", other)
		}
		if terr != nil {
			if i == 0 && err == nil {
				err = terr
			}
			r.Log.Error("the requests of a channel cannot be read", "channel", ch, "err", terr)
		}
	}
	return out, err
}

// allow checks a request: only the command reboot, from an approver of the
// channel ch with reboot = true (DESIGN.md section 33).
func (r *Rebooter) allow(ch, cmd, approver string) string {
	if cmd != spool.CommandReboot {
		return "only /reboot is a request of /reboot"
	}
	if r.noConfig || r.Cfg == nil {
		return "no approvers are loaded (listener.toml)"
	}
	if _, ok := r.Cfg.RebootApprover(ch, approver); !ok {
		return "the approver is not an [[approver]] of the channel " + ch + " with reboot = true"
	}
	return ""
}

// request acts on the /reboot requests of this start: at most one
// question in AskGap.
func (r *Rebooter) request(st *State, names []string) (Result, error) {
	now := r.now()
	by := strings.Join(names, ", ")
	r.Log.Info("reboot request", "approvers", by)
	if r.Level == config.LevelSigned {
		r.Log.Warn("refused: the host is at the level signed, and a reboot with a passkey is not built", "approvers", by)
		r.notice("<code>/reboot</code> is refused: this host is at the level <b>signed</b>, and a reboot with a passkey signature is not built yet. Nothing was rebooted. Fix: reboot by hand as root.")
		return ResRefused, nil
	}
	if q := st.Question; q != nil {
		r.reply(q.ID, "A reboot question is open already. Answer it, or wait until it expires at "+clock(q.Expires)+".")
		return ResNothing, nil
	}
	if st.Marker != nil {
		r.notice("A reboot is running already (asked by <b>" + html.EscapeString(st.Marker.By) + "</b>). Wait for the message \"Up again\".")
		return ResNothing, nil
	}
	if d := now.Sub(st.AskedAt); d < AskGap && d > -AskGap {
		r.Log.Info("a /reboot less than 10 minutes after the last question, dropped", "last", st.AskedAt)
		if d := now.Sub(st.AskNote); d >= time.Minute || d <= -time.Minute {
			st.AskNote = now
			r.notice("A reboot was asked at " + clock(st.AskedAt) + ". pullgate asks at most once in 10 minutes. Send <code>/reboot</code> again after " + clock(st.AskedAt.Add(AskGap)) + ".")
		}
		return ResNothing, r.save(st)
	}
	return r.ask(st, names)
}

// ask records the question in the state, then writes it to the outbox. It
// asks nothing when the question cannot show the whole reboot command.
func (r *Rebooter) ask(st *State, names []string) (Result, error) {
	c, err := state.NewCode()
	if err != nil {
		return "", err
	}
	now := r.now()
	q := &Question{ID: st.NextID, Code: c, Asked: now, Expires: now.Add(QuestionTTL), By: names, Command: Argv(r.Cfg)}
	for _, ch := range r.outChans() {
		q.Channels = append(q.Channels, ch.Name)
	}
	if len(q.Channels) == 0 {
		return ResNothing, errors.New("no channel has an approver with reboot = true. Fix: set reboot = true for an [[approver]] in listener.toml")
	}
	text := r.questionText(q)
	if n := message.Len(text); n > maxText {
		r.Log.Warn("refused: the question does not fit in one message with the whole reboot command", "approvers", strings.Join(names, ", "), "length", n)
		r.notice("<code>/reboot</code> is not asked: the reboot command does not fit in one message, and a question never shows a part of it. Nothing was rebooted. Fix: as root, put the command into a script that only root can change, and name the script in reboot.command of listener.toml. Then send <code>/reboot</code> again.")
		return ResRefused, nil
	}
	before := st.AskedAt
	st.NextID++
	st.Question = q
	st.AskedAt = now
	if err := r.save(st); err != nil {
		return "", err
	}
	m := spool.Message{Kind: spool.KindAsk, Question: q.ID, Code: q.Code, Expires: q.Expires, Text: text}
	if _, ok := r.send(m); !ok {
		// Not asked: the next /reboot may ask at once.
		st.Question, st.AskedAt = nil, before
		_ = r.save(st)
		return "", errors.New("write the reboot question to the outbox: no channel took it. Fix: run pullgate doctor")
	}
	r.Log.Info("asked", "question", q.ID, "approvers", strings.Join(names, ", "))
	return ResAsked, nil
}

// questionText is the question, without the head.
func (r *Rebooter) questionText(q *Question) string {
	lines := []string{
		"Reboot this host? Asked by <b>" + html.EscapeString(strings.Join(q.By, ", ")) + "</b>.",
		"Reboot needed: " + r.neededText(),
		r.instancesText(),
		"Uptime: " + r.uptimeText(),
		"",
		// A tap counts until the question expires, then root waits for the locks.
		"Reboot now waits for a running apply or update, at most until " + clock(q.Expires.Add(durOr(r.LockWait, DefaultLockWait))) + ", then reboots with " + message.Command(q.Command) + ". A message says when the host is up again. The question expires at " + clock(q.Expires) + ".",
	}
	return strings.Join(lines, "\n")
}

// expire closes the open question when its time is up.
func (r *Rebooter) expire(st *State) bool {
	q := st.Question
	if q == nil || r.now().Before(q.Expires) {
		return false
	}
	r.edit(q.ID, "Expired: the reboot question was not answered in 10 minutes. Nothing was rebooted. Send <code>/reboot</code> to ask again.")
	r.Log.Info("the reboot question expired", "question", q.ID)
	st.Question = nil
	return true
}

// refused checks one decision for the open question q: only an approver
// with reboot = true of a channel that got the question, at the level
// chat. A refused decision writes nothing: the question stays open.
func (r *Rebooter) refused(q *Question, p pending) string {
	a := p.Approval
	switch {
	case a.Action != "apply" && a.Action != "skip":
		return "the action is not one of the question's"
	case r.noConfig || r.Cfg == nil:
		return "no approvers are loaded (listener.toml)"
	case !slices.Contains(q.Channels, p.ch):
		return "the question was not sent on the channel " + p.ch
	case len(a.Evidence) > 0 || r.Level == config.LevelSigned:
		return "a reboot with a passkey signature is not built"
	}
	if _, ok := r.Cfg.RebootApprover(p.ch, a.Approver); !ok {
		return "the approver is not an [[approver]] of the channel " + p.ch + " with reboot = true"
	}
	return ""
}

// decide takes the decisions of one start. Every valid decision for the
// open question is looked at first: one Cancel wins over Reboot now.
func (r *Rebooter) decide(ctx context.Context, st *State, ps []pending) (Result, error) {
	q := st.Question
	var apply, skip *pending
	closed := false
	for i := range ps {
		p := &ps[i]
		if p.Err != nil {
			r.Log.Warn("a bad decision file, removed", "file", p.Name, "channel", p.ch, "err", p.Err)
			continue
		}
		if q == nil || subtle.ConstantTimeCompare([]byte(q.Code), []byte(p.Approval.QuestionID)) != 1 {
			closed = true
			continue
		}
		if why := r.refused(q, *p); why != "" {
			r.Log.Warn("decision refused", "question", q.ID, "channel", p.ch, "reason", why)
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
		r.Log.Info("a decision for no open reboot question, ignored")
		r.notice("A tap came for a reboot question that is closed. Nothing was rebooted. Send <code>/reboot</code> to ask again.")
	}
	p := skip
	if p == nil {
		p = apply
	}
	if p == nil {
		return ResNothing, nil
	}
	who, _ := r.Cfg.RebootApprover(p.ch, p.Approval.Approver)
	now := r.now()
	// The code works once.
	st.Question = nil
	if err := r.save(st); err != nil {
		return "", err
	}
	r.Log.Info("decision", "question", q.ID, "action", p.Approval.Action, "approver", who.Name, "channel", p.ch)
	if now.Before(q.Asked) || !now.Before(q.Expires) {
		r.reply(q.ID, "Expired: nothing was rebooted. Send <code>/reboot</code> to ask again.")
		return ResNothing, nil
	}
	if p.Approval.Action == "skip" {
		r.reply(q.ID, "Cancelled by <b>"+html.EscapeString(who.Name)+"</b>. Nothing was rebooted.")
		return ResCancelled, nil
	}
	return r.reboot(ctx, st, q, who.Name, *p)
}

// reboot takes the lock of every instance, looks at the config again,
// writes the marker, sends "Rebooting now", and runs the reboot command
// (DESIGN.md section 33).
func (r *Rebooter) reboot(ctx context.Context, st *State, q *Question, who string, p pending) (Result, error) {
	asked := html.EscapeString(strings.Join(q.By, ", "))
	tapped := html.EscapeString(who)
	now := r.now()
	if len(q.Command) == 0 {
		r.Log.Warn("refused: the question is of an older pullgate, and does not say which command it showed", "question", q.ID)
		r.reply(q.ID, "Not rebooted: an older pullgate asked this question, before an update. pullgate cannot check that the reboot command is still the one that the question showed. Send <code>/reboot</code> again after "+clock(st.AskedAt.Add(AskGap))+": the new question shows the command.")
		return ResRefused, nil
	}
	if d := now.Sub(st.RebootAt); d < RebootGap && d > -RebootGap {
		r.Log.Warn("refused: a reboot started less than 10 minutes ago", "last", st.RebootAt)
		r.reply(q.ID, "Not rebooted: a reboot started at "+clock(st.RebootAt)+", less than 10 minutes ago. Send <code>/reboot</code> again after "+clock(st.RebootAt.Add(RebootGap))+".")
		return ResRefused, nil
	}
	if recent := recentReboots(st, now); len(recent) >= MaxRebootsPerDay {
		next := recent[0].Add(24 * time.Hour)
		r.Log.Warn("refused: the most reboots in 24 hours", "limit", MaxRebootsPerDay, "next", next)
		r.reply(q.ID, "Not rebooted: pullgate starts at most "+strconv.Itoa(MaxRebootsPerDay)+" reboots in 24 hours. Send <code>/reboot</code> again after "+next.UTC().Format("2006-01-02 15:04")+" UTC, or reboot by hand as root.")
		return ResRefused, nil
	}
	boot := r.bootID()
	if boot == "" {
		r.reply(q.ID, "Not rebooted: the boot ID cannot be read, so pullgate could not tell that the host came back. Fix: check "+message.Code(orDefault(r.BootIDFile, DefaultBootIDFile))+", then send <code>/reboot</code> again.")
		return ResRefused, nil
	}
	locks, why := r.lockAll(ctx)
	defer func() {
		for _, l := range locks {
			_ = l.Close()
		}
	}()
	var argv []string
	if why == "" {
		argv, why = r.lastLook(q, p)
	}
	if why != "" {
		r.Log.Warn("refused: "+why, "question", q.ID)
		r.reply(q.ID, "Not rebooted: "+html.EscapeString(why)+". Send <code>/reboot</code> again later.")
		return ResRefused, nil
	}
	now = r.now()
	prevAt, prevReboots, prevLast := st.RebootAt, st.Reboots, st.Last
	st.Marker = &Marker{BootID: boot, At: now, By: strings.Join(q.By, ", "), Tapped: who, Channel: p.ch}
	st.RebootAt = now
	st.Reboots = append(recentReboots(st, now), now)
	st.Last = &Last{By: st.Marker.By, Tapped: who, At: now}
	if err := r.save(st); err != nil {
		return "", err
	}
	name, _ := r.send(spool.Message{Kind: spool.KindReply, Question: q.ID, Text: "Rebooting now. Asked by <b>" + asked + "</b>, Reboot now tapped by <b>" + tapped + "</b>. A message says when the host is up again."})
	r.waitSent(ctx, name)
	if ctx.Err() != nil {
		// Stopped before the command: fail closed, no reboot.
		r.Log.Warn("stopped before the reboot command; nothing was rebooted")
		// Nothing started: this does not count toward the limits.
		st.Marker, st.RebootAt, st.Reboots, st.Last = nil, prevAt, prevReboots, prevLast
		if err := r.save(st); err != nil {
			return "", err
		}
		r.reply(q.ID, "Not rebooted: pullgate-reboot.service was stopped before the reboot command. Send <code>/reboot</code> again.")
		return ResRefused, nil
	}
	r.Log.Info("rebooting", "approver", who, "asked_by", st.Marker.By, "command", message.Argv(argv), "boot_id", boot)
	err := r.run(ctx, argv)
	if err != nil && ctx.Err() == nil && killedBySignal(err) {
		// The shutdown may have stopped the command a moment before it
		// stops this process: wait for that a little.
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
	}
	if err != nil && ctx.Err() != nil {
		// systemd stopped this unit while the command ran: the host
		// goes down. The marker stays for "Up again".
		r.Log.Info("stopped while the reboot command ran; the host goes down", "err", err)
		return ResRebooting, nil
	} else if err != nil {
		r.Log.Error("the reboot command failed; nothing was rebooted", "err", err)
		st.Marker = nil
		st.Last = nil
		if serr := r.save(st); serr != nil {
			return "", serr
		}
		r.reply(q.ID, "⚠ The reboot command failed: "+message.Reason(err.Error())+". Nothing was rebooted. Fix: check reboot.command in listener.toml, and run it as root to see why. Its words, quoted (do not paste them into a shell): "+shownCommand(argv))
		return ResFailed, nil
	}
	// The host goes down: systemd stops this unit (ctx ends). Keep the
	// locks until then, so no apply starts on a host that shuts down.
	select {
	case <-ctx.Done():
		r.Log.Info("stopped while the host goes down")
		return ResRebooting, nil
	case <-time.After(durOr(r.DownWait, DefaultDownWait)):
	}
	r.Log.Error("the reboot command ran, but the host is still up", "wait", durOr(r.DownWait, DefaultDownWait))
	st.Marker = nil
	if err := r.save(st); err != nil {
		return "", err
	}
	r.notice("⚠ The reboot command " + shownCommand(argv) + " ran, but the host is still up after " + durText(durOr(r.DownWait, DefaultDownWait)) + ". Fix: see " + message.Code("journalctl -u pullgate-reboot.service") + ", and check reboot.command in listener.toml.")
	return ResFailed, nil
}

// shownCommand is the reboot command in a message about a failure, whole. A
// long one has no room beside the reason: the file has it.
func shownCommand(argv []string) string {
	if s := message.Command(argv); message.Len(s) <= 1000 {
		return s
	}
	return "(it is long: see listener.toml)"
}

// killedBySignal is true when the command was ended by a signal.
func killedBySignal(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ProcessState == nil {
		return false
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled()
}

// waitSent waits until the listener sent the outbox file name of every
// channel, at most SentWait (default 15 s): "Rebooting now" should arrive
// before the host goes down.
func (r *Rebooter) waitSent(ctx context.Context, name string) {
	until := time.Now().Add(durOr(r.SentWait, 15*time.Second))
	for {
		left := false
		for _, c := range r.outChans() {
			left = left || c.Spool.OutboxHas(name)
		}
		if !left || time.Now().After(until) {
			if left {
				r.Log.Warn("\"Rebooting now\" is not sent yet; the listener sends it after the boot")
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// run runs the reboot command as root, with a fixed PATH, at most
// CommandTimeout. The program must be a gate file. The stop of this unit
// (the shutdown) does not stop the command: only its timeout does.
func (r *Rebooter) run(parent context.Context, argv []string) error {
	if r.Command != nil {
		return r.Command(parent, argv)
	}
	if err := config.CheckProgram(argv[0], r.UID); err != nil {
		return fmt.Errorf("the program is not safe: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), CommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // argv comes from root's listener.toml or is systemctl reboot (rule 1)
	cmd.Env = []string{"PATH=" + cmdPath, "LANG=C.UTF-8"}
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	out := &capBuf{max: 4 << 10}
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	if len(out.b) > 0 {
		r.Log.Info("the output of the reboot command", "output", message.CutLine(string(out.b)))
	}
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("it did not end in %s", CommandTimeout)
	}
	return err
}

// capBuf keeps the first max bytes of the output, and drops the rest.
type capBuf struct {
	b   []byte
	max int
}

func (c *capBuf) Write(p []byte) (int, error) {
	if room := c.max - len(c.b); room > 0 {
		c.b = append(c.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// lockAll takes the lock of every instance, of the adds of instances
// (an add runs a recipe's setup as root), of the updates of pullgate and
// of the host check. It waits for a busy lock at most LockWait in
// all. why is "" when it holds them all and no apply is in progress; else
// the caller closes the locks and reboots nothing. It makes the lock file
// of an instance that never ran, so the first run of it waits too.
// The lock of the adds comes first. When it holds the lock of the
// updates, it tries the lock of the adds again when it had no file, and
// lists the instances again: an add that started, or an instance that an add or
// a bootstrap finished while root waited, is locked too. It never waits
// for an instance or an add while it holds another lock: it lets every lock
// go, and starts again. The apply of a config instance holds its own lock
// and waits for the other instances, and an add waits for the lock of the
// updates, so each could wait for the other.
func (r *Rebooter) lockAll(ctx context.Context) ([]*os.File, string) {
	until := time.Now().Add(durOr(r.LockWait, DefaultLockWait))
	for {
		locks, why, again := r.lockOnce(ctx, until)
		if !again {
			return locks, why
		}
		for _, l := range locks {
			_ = l.Close()
		}
		select {
		case <-ctx.Done():
			return nil, "stopped while waiting for an add or an instance"
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// lockOnce is one try of lockAll. again is true when an instance or an add
// is busy while it holds another lock, and there is time left.
func (r *Rebooter) lockOnce(ctx context.Context, until time.Time) (locks []*os.File, why string, again bool) {
	type part struct{ dir, what string }
	held := map[string]bool{} // the folders whose lock it holds
	lock := func(p part, instance bool) string {
		if held[p.dir] {
			return ""
		}
		sd := state.Dir{Path: filepath.Join(r.StateBase, p.dir)}
		take := sd.LockReadOnly
		if p.dir == state.UpdateLock {
			// It makes the file, and refuses while a config change that
			// was cut off is not put back. Lock asks if the config instance
			// is alive with its lock. When root holds that one here, it is not.
			take = func() (*os.File, error) {
				if n, err := state.ConfigJournal(r.StateBase); err == nil && held[n] {
					return nil, state.ConfigCutOff(n)
				}
				return sd.Lock(false)
			}
		}
		for {
			l, err := take()
			if err == nil {
				locks = append(locks, l)
				held[p.dir] = true
				break
			}
			if errors.Is(err, fs.ErrNotExist) && p.dir != state.UpdateLock {
				if !instance {
					break
				}
				// It never ran. Without a lock its first run could start,
				// and the reboot would cut it: make the file and take it.
				if err := sd.EnsureLock(); err != nil {
					return "the lock of " + p.what + " cannot be made (" + err.Error() + ")"
				}
				continue
			}
			if !errors.Is(err, state.ErrBusy) {
				return "the lock of " + p.what + " cannot be taken (" + err.Error() + ")"
			}
			if time.Now().After(until) {
				return p.what + " is still busy after " + durText(durOr(r.LockWait, DefaultLockWait)) + " (a run, an apply, an add, an update or a host check holds its lock)"
			}
			if len(locks) > 0 && p.dir != state.UpdateLock && p.dir != state.HostDirName {
				again = true
				return p.what + " is busy"
			}
			select {
			case <-ctx.Done():
				return "stopped while waiting for " + p.what
			case <-time.After(200 * time.Millisecond):
			}
		}
		if !held[p.dir] || !instance {
			return "" // not an instance
		}
		st, err := sd.Load()
		if err != nil {
			return "the state of " + p.what + " cannot be read (" + err.Error() + ")"
		}
		if st.InProgress != nil {
			return "an apply of " + p.what + " is in progress, or was cut off (phase " + st.InProgress.Phase + "). Fix: see pullgate status " + p.dir + "; if that instance is gone, move " + sd.Path + " out of " + r.StateBase
		}
		return ""
	}
	instances := func() string {
		for _, n := range r.instances() {
			if why := lock(part{n, "instance " + n}, true); why != "" {
				return why
			}
		}
		return ""
	}
	adds := func() string { return lock(part{spool.AddName, "an add of an instance"}, false) }
	for _, step := range []func() string{
		adds,
		instances,
		func() string { return lock(part{spool.SelfName, "an update of pullgate"}, false) },
		adds,
		instances,
		func() string { return lock(part{state.HostDirName, "the host check"}, false) },
	} {
		if why := step(); why != "" {
			return locks, why, again
		}
	}
	return locks, "", false
}

// instances are every instance of the host, sorted: those of
// listener.toml, every instance config of ConfigDir (root runs those too),
// and every folder of StateBase with an instance name (an instance that
// ran once). Each once.
func (r *Rebooter) instances() []string {
	var out []string
	add := func(n string) {
		if config.ValidName(n) && !config.ReservedName(n) && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	if r.Cfg != nil {
		for _, n := range r.Cfg.Instances {
			add(n)
		}
	}
	if r.ConfigDir != "" {
		names, err := config.InstanceNames(r.ConfigDir)
		if err != nil {
			r.Log.Warn("read the instance configs", "dir", r.ConfigDir, "err", err)
		}
		for _, n := range names {
			add(n)
		}
	}
	if ents, err := os.ReadDir(r.StateBase); err == nil {
		for _, e := range ents {
			if e.IsDir() {
				add(e.Name())
			}
		}
	}
	slices.Sort(out)
	return out
}

// afterBoot sends "Up again" once, when the marker holds an older boot
// ID, and tells when a reboot did not happen.
func (r *Rebooter) afterBoot(st *State) (Result, error) {
	m := st.Marker
	if m == nil {
		return ResNothing, nil
	}
	boot := r.bootID()
	if boot == "" {
		return ResNothing, nil
	}
	now := r.now()
	if boot == m.BootID {
		// This process holds the lock, so the start that ran the reboot
		// command has ended: the host did not go down.
		if now.Sub(m.At) < durOr(r.DownWait, DefaultDownWait) {
			return ResNothing, nil
		}
		r.Log.Error("a reboot did not happen: the host runs the same boot", "asked_by", m.By, "at", m.At)
		st.Marker = nil
		r.notice("⚠ The reboot asked by <b>" + html.EscapeString(m.By) + "</b> at " + clock(m.At) + " did not happen: the host still runs the same boot. Fix: see " + message.Code("journalctl -u pullgate-reboot.service") + ", then send <code>/reboot</code> again.")
		return ResFailed, r.save(st)
	}
	up, upOK := r.uptime()
	hc := ""
	if r.Cfg != nil && r.Cfg.HostCheck != nil {
		rec, err := state.Dir{Path: filepath.Join(r.StateBase, state.HostDirName)}.LoadHostCheck()
		ready := err == nil && rec.BootID == boot && rec.Result != "" && rec.Result != state.HostStarted
		if !ready && upOK && up < HostCheckWait {
			r.Log.Info("up again; waiting for the host check of this boot before the message", "uptime", up)
			return ResNothing, nil
		}
		if ready {
			hc = hostcheck.Lines(rec, hostcheck.MessageLines)
		} else {
			hc = "host check: no result of this boot yet. See " + message.Code("pullgate status --host")
		}
	}
	took := "an unknown time"
	if upOK {
		if d := now.Add(-up).Sub(m.At); d >= 0 {
			took = strconv.FormatInt(int64(d/time.Second), 10) + " s"
		}
	}
	lines := []string{
		"✅ <b>Up again</b> after " + took + " (from \"Rebooting now\" to the new boot).",
		"Asked by <b>" + html.EscapeString(m.By) + "</b>, Reboot now tapped by <b>" + html.EscapeString(m.Tapped) + "</b> at " + clock(m.At) + ".",
		"Reboot needed: " + r.neededText(),
		r.instancesText(),
	}
	if hc != "" {
		if message.Len(strings.Join(append(lines, hc), "\n")) > maxText {
			// Too long for one message: the first line, and where the
			// rest is.
			first, _, _ := strings.Cut(hc, "\n")
			hc = first + " (the lines: pullgate status --host)"
		}
		lines = append(lines, hc)
	}
	if _, ok := r.send(spool.Message{Kind: spool.KindNotice, Text: strings.Join(lines, "\n")}); !ok {
		if now.Sub(m.At) > MarkerTTL {
			// No channel took it for a day: drop it, so that an old
			// "Up again" does not come weeks later.
			r.Log.Warn("up again, but no outbox took the message for a day; dropped", "asked_by", m.By)
			st.Marker = nil
			return ResNothing, r.save(st)
		}
		// Kept: the next timer run tries again.
		r.Log.Error("up again, but the message could not be written to any outbox; the next run tries again", "asked_by", m.By)
		return ResNothing, nil
	}
	r.Log.Info("up again", "asked_by", m.By, "took", took)
	st.Marker = nil
	if st.Last != nil {
		st.Last.Up = now
	}
	return ResUp, r.save(st)
}

// needed sends the notice "A reboot is needed" when [reboot] notice is
// on, the file is there, and the last notice is a day old (DESIGN.md
// section 33). Its button asks the question; it reboots nothing.
func (r *Rebooter) needed(st *State) (Result, error) {
	if r.Cfg == nil || !r.Cfg.Reboot.Notice || st.Question != nil || st.Marker != nil {
		return ResNothing, nil
	}
	yes, _ := r.required()
	if !yes {
		return ResNothing, nil
	}
	now := r.now()
	if d := now.Sub(st.NoticeAt); d < NoticeGap && d > -NoticeGap {
		return ResNothing, nil
	}
	text := "A reboot is needed: " + r.neededText() + ".\nUptime: " + r.uptimeText() + "\n" + r.instancesText() + "\nTap <b>Reboot now</b> for the question (or send <code>/reboot</code>). This notice comes again in a day while the reboot is needed."
	if _, ok := r.send(spool.Message{Kind: spool.KindDrift, Expires: now.Add(NoticeGap), Text: text}); !ok {
		return ResNothing, nil
	}
	st.NoticeAt = now
	if err := r.save(st); err != nil {
		return "", err
	}
	r.Log.Info("notice: a reboot is needed")
	return ResNoticed, nil
}

// bootID is the kernel's boot ID, or "" when it cannot be read.
func (r *Rebooter) bootID() string {
	b, err := os.ReadFile(orDefault(r.BootIDFile, DefaultBootIDFile))
	if err != nil {
		r.Log.Warn("read the boot ID", "err", err)
		return ""
	}
	s := strings.TrimSpace(string(b))
	if len(s) > 64 {
		return ""
	}
	return s
}

// uptime is the time since the boot, from /proc/uptime.
func (r *Rebooter) uptime() (time.Duration, bool) {
	b, err := os.ReadFile(orDefault(r.UptimeFile, DefaultUptimeFile))
	if err != nil {
		return 0, false
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0, false
	}
	s, err := strconv.ParseFloat(f[0], 64)
	if err != nil || s < 0 || s > 1e9 {
		return 0, false
	}
	return time.Duration(s * float64(time.Second)), true
}

func (r *Rebooter) uptimeText() string {
	up, ok := r.uptime()
	if !ok {
		return "unknown"
	}
	return durText(up)
}

// maxPkgsFile is the most of /run/reboot-required.pkgs that is read.
const maxPkgsFile = 64 << 10

// required says whether the host needs a reboot (/run/reboot-required is
// a regular file), and the packages that asked for it.
func (r *Rebooter) required() (bool, []string) {
	fi, err := os.Lstat(orDefault(r.RequiredFile, DefaultRequiredFile))
	if err != nil || !fi.Mode().IsRegular() {
		return false, nil
	}
	f, err := os.OpenFile(orDefault(r.PkgsFile, DefaultPkgsFile), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return true, nil
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return true, nil
	}
	b, _ := io.ReadAll(io.LimitReader(f, maxPkgsFile))
	var pkgs []string
	for l := range strings.Lines(string(b)) {
		l = strings.TrimSpace(l)
		if l != "" && !slices.Contains(pkgs, l) {
			pkgs = append(pkgs, l)
		}
	}
	return true, pkgs
}

// neededText is "yes (pkg, …)" or "no", cleaned and escaped.
func (r *Rebooter) neededText() string {
	yes, pkgs := r.required()
	if !yes {
		return "no"
	}
	if len(pkgs) == 0 {
		return "yes"
	}
	const most = 5
	var shown []string
	for _, p := range pkgs[:min(most, len(pkgs))] {
		p = message.Clean(p)
		if len([]rune(p)) > 64 {
			p = string([]rune(p)[:64]) + "…"
		}
		shown = append(shown, p)
	}
	s := "yes (" + html.EscapeString(strings.Join(shown, ", "))
	if len(pkgs) > most {
		s += " and " + strconv.Itoa(len(pkgs)-most) + " more"
	}
	return s + ")"
}

// instancesText is one line with the state of the instances: "all idle",
// or each instance that is not idle.
func (r *Rebooter) instancesText() string {
	if r.Cfg == nil {
		return "Instances: unknown (listener.toml cannot be read)"
	}
	var busy []string
	for _, n := range r.instances() {
		if s := InstanceState(state.Dir{Path: filepath.Join(r.StateBase, n)}); s != "idle" {
			busy = append(busy, "<b>"+html.EscapeString(n)+"</b>: "+s)
		}
	}
	if len(busy) == 0 {
		return "Instances: all idle"
	}
	const most = 10
	more := ""
	if len(busy) > most {
		more = " and " + strconv.Itoa(len(busy)-most) + " more (pullgate status NAME)"
		busy = busy[:most]
	}
	return "Instances: " + strings.Join(busy, "; ") + more
}

// InstanceState is a short text of what an instance does now: idle,
// busy, paused, an apply in progress, or an open question.
func InstanceState(sd state.Dir) string {
	l, err := sd.LockReadOnly()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "idle"
	case errors.Is(err, state.ErrBusy):
		return "busy (a run or an apply)"
	case err != nil:
		return "its lock cannot be taken"
	}
	defer func() { _ = l.Close() }()
	st, err := sd.Load()
	switch {
	case err != nil:
		return "its state cannot be read"
	case st.InProgress != nil && st.InProgress.Booting():
		return "an apply waits for its health after the boot"
	case st.InProgress != nil:
		return "an apply is in progress, or was cut off"
	case st.Broken != nil:
		return "broken (see pullgate status)"
	case sd.Paused():
		return "paused"
	}
	for _, q := range st.Questions {
		if q.Open {
			return "a question is open"
		}
	}
	return "idle"
}

// clock is a time for a message: hours and minutes, UTC.
func clock(t time.Time) string { return t.UTC().Format("15:04") + " UTC" }

// durText is a short duration: days, hours or minutes.
func durText(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return strconv.Itoa(int(d/(24*time.Hour))) + " days"
	case d >= 2*time.Hour:
		return strconv.Itoa(int(d/time.Hour)) + " hours"
	case d >= 2*time.Minute:
		return strconv.Itoa(int(d/time.Minute)) + " minutes"
	}
	return strconv.Itoa(int(d/time.Second)) + " s"
}

// Question is the open reboot question.
type Question struct {
	ID       int64     `json:"id"`
	Code     string    `json:"code"`
	Asked    time.Time `json:"asked"`
	Expires  time.Time `json:"expires"`
	By       []string  `json:"by"`       // the approvers who asked, by name
	Channels []string  `json:"channels"` // the channels that got it
	// Command is the reboot command that the question shows. A question of
	// 0.19.2 has none, so its tap is refused. 0.19.2 refuses a state with it.
	Command []string `json:"command,omitempty"`
}

// Marker is a reboot that root started: the boot ID before it.
type Marker struct {
	BootID  string    `json:"boot_id"`
	At      time.Time `json:"at"`
	By      string    `json:"by"`
	Tapped  string    `json:"tapped"`
	Channel string    `json:"channel"`
}

// Last is the last reboot that root started, for pullgate status
// --reboot.
type Last struct {
	By     string    `json:"by"`
	Tapped string    `json:"tapped"`
	At     time.Time `json:"at"`
	Up     time.Time `json:"up,omitzero"`
}

// State is /var/lib/pullgate/_reboot/state.json.
type State struct {
	Version  int       `json:"version"`
	NextID   int64     `json:"next_id"`
	Question *Question `json:"question,omitempty"`
	AskedAt  time.Time `json:"asked_at,omitzero"`  // the last question
	AskNote  time.Time `json:"ask_note,omitzero"`  // the last "at most once in 10 minutes"
	RebootAt time.Time `json:"reboot_at,omitzero"` // the last reboot that root started
	Marker   *Marker   `json:"marker,omitempty"`
	NoticeAt time.Time `json:"notice_at,omitzero"` // the last "A reboot is needed"
	Last     *Last     `json:"last,omitempty"`
	// Reboots are the starts of the reboots of the last 24 hours.
	Reboots []time.Time `json:"reboots,omitempty"`
}

// recentReboots are the reboots of the last 24 hours, oldest first. A
// time in the future (the clock went back) counts too.
func recentReboots(st *State, now time.Time) []time.Time {
	var out []time.Time
	for _, t := range st.Reboots {
		if now.Sub(t) < 24*time.Hour {
			out = append(out, t)
		}
	}
	return out
}

func (r *Rebooter) stateFile() string { return filepath.Join(r.Dir(), "state.json") }

// Load reads the state, for pullgate status --reboot.
func (r *Rebooter) Load() (*State, error) { return r.load() }

func (r *Rebooter) load() (*State, error) {
	b, err := os.ReadFile(r.stateFile())
	if errors.Is(err, fs.ErrNotExist) {
		// IDs from the clock: after the file was removed, a new question
		// never has the ID of one that the listener still knows.
		return &State{Version: 1, NextID: r.now().Unix()}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the reboot state: %w", err)
	}
	s := &State{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	err = dec.Decode(s)
	if err == nil && s.Version != 1 {
		err = fmt.Errorf("version %d, not 1", s.Version)
	}
	if err != nil {
		return nil, fmt.Errorf("the reboot state %s is broken: %w. Fix: remove it; an open reboot question then stops working, and no \"Up again\" comes for a reboot that runs now", r.stateFile(), err)
	}
	return s, nil
}

// save writes the state, synced to the disk.
func (r *Rebooter) save(s *State) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return state.WriteFileAtomic(r.stateFile(), append(b, '\n'), 0o600)
}

// Status is the text of pullgate status --reboot.
func (r *Rebooter) Status(st *State) string {
	var b strings.Builder
	var who []string
	if r.Cfg != nil {
		for _, a := range r.Cfg.Approvers {
			if a.Reboot {
				who = append(who, a.Name+" ("+a.Channel+")")
			}
		}
	}
	fmt.Fprintf(&b, "reboot: /reboot allowed for: %s\n", orDefault(strings.Join(who, ", "), "nobody (no [[approver]] has reboot = true)"))
	fmt.Fprintf(&b, "command: %s\n", message.Argv(Argv(r.Cfg)))
	notice := "off"
	if r.Cfg != nil && r.Cfg.Reboot.Notice {
		notice = "on"
	}
	yes, pkgs := r.required()
	fmt.Fprintf(&b, "notice \"a reboot is needed\": %s; a reboot is needed now: %v %s\n", notice, yes, strings.Join(pkgs, " "))
	if q := st.Question; q != nil {
		fmt.Fprintf(&b, "question: open, asked by %s at %s, expires %s\n", strings.Join(q.By, ", "), q.Asked.UTC().Format(time.RFC3339), q.Expires.UTC().Format(time.RFC3339))
	} else {
		b.WriteString("question: none\n")
	}
	if m := st.Marker; m != nil {
		fmt.Fprintf(&b, "reboot: started at %s by %s (tapped by %s), boot ID before it %s; \"Up again\" not sent yet\n", m.At.UTC().Format(time.RFC3339), m.By, m.Tapped, m.BootID)
	}
	if l := st.Last; l != nil {
		up := "not seen yet"
		if !l.Up.IsZero() {
			up = l.Up.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(&b, "last reboot: %s, asked by %s, tapped by %s; up again: %s\n", l.At.UTC().Format(time.RFC3339), l.By, l.Tapped, up)
	}
	if !st.NoticeAt.IsZero() {
		fmt.Fprintf(&b, "last notice \"a reboot is needed\": %s\n", st.NoticeAt.UTC().Format(time.RFC3339))
	}
	return b.String()
}
