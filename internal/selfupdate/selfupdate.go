// Package selfupdate is "pullgate update" (DESIGN.md section 15). Root
// looks for a new release of pullgate with the copy of install.sh that is
// built into the binary, sends a notice or asks the owner, and installs
// only the release that the owner approved, with every check of
// install.sh. Then it installs the units of the new version and restarts
// them. When the new binary does not start, it puts the old one back.
//
// On Windows (DESIGN.md, "Windows"), the agent does the look, the checks
// and the question in its own process, with no script; a one-time task of
// Task Scheduler, which runs a copy of the old binary, swaps
// pullgate.exe, starts the task of the agent, and puts the old one back
// when the new one does not start (install_task.go). On macOS (DESIGN.md,
// "macOS") it is the same, with a launchd job in place of the task.
package selfupdate

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gate"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/source"
	"github.com/code6x/pullgate/internal/source/sourcegithub"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/verify/verifygh"
)

// RootPath is the PATH of every program root runs here, as in install.sh.
const RootPath = "/usr/sbin:/usr/bin:/sbin:/bin"

// QuestionTTL is how long an update question can be answered.
const QuestionTTL = 12 * time.Hour

// CheckInterval is the least time between two /update requests that root
// acts on.
const CheckInterval = time.Minute

// RepeatSecurity is how often the notice of a security release comes
// again, until it is installed, and that of a wrong proxy setting.
const RepeatSecurity = 23 * time.Hour

// recent says if a notice of the time last is younger than RepeatSecurity.
// A time after now is not: the clock was ahead then, and the notice would
// stay away until it is there again.
func recent(now, last time.Time) bool {
	d := now.Sub(last)
	return d >= 0 && d < RepeatSecurity
}

// Limits of the programs that root runs here.
const (
	// The source steps and install.sh share the 20 minutes that install.sh
	// had for its downloads before, so the unit's 30 minutes still fit.
	sourceTimeout = 8 * time.Minute  // getRelease: resolve and the three files
	scriptTimeout = 12 * time.Minute // install.sh: gh attestation verify (and gh, if not set)
	runTimeout    = time.Minute      // pullgate version, pullgate units
	maxOutput     = 256 << 10        // the output of install.sh that is kept
	maxUnitsJSON  = 1 << 20          // the output of pullgate units
	maxUnits      = 32
	maxUnitSize   = 64 << 10
)

// ListenerUnit is the unit of the listener. It is restarted last.
const ListenerUnit = "pullgate-listen.service"

var versionRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)

// ValidVersion reports whether v is a release version X.Y.Z.
func ValidVersion(v string) bool { return versionRE.MatchString(v) }

func parts(v string) [3]int {
	var p [3]int
	for i, s := range strings.SplitN(v, ".", 3) {
		p[i], _ = strconv.Atoi(s)
	}
	return p
}

// newer reports whether version a is newer than version b. Both must be
// X.Y.Z; else it is false.
func newer(a, b string) bool {
	if !ValidVersion(a) || !ValidVersion(b) {
		return false
	}
	pa, pb := parts(a), parts(b)
	for i := range 3 {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	return false
}

// Systemctl runs systemctl with its arguments. The error is nil only when
// systemctl exits 0.
type Systemctl func(ctx context.Context, args ...string) error

// Updater holds what root needs for one start of pullgate update.
type Updater struct {
	Cfg      *config.Listener // the listener config: instances and [updates]
	StateDir string           // /var/lib/pullgate/_update
	Spool    spool.Dirs       // /var/spool/pullgate/_update
	Owners   spool.Owners
	// Channels are the update spools of every channel of the host; the
	// first is Spool. nil: one channel, Spool.
	Channels []Channel
	UID      uint32 // root: owns the state and the spool
	Bin      string // the installed binary, DIR/pullgate
	Version  string // the version of this process
	Script   string // install.sh, built into the binary
	UnitDir  string // /etc/systemd/system
	Host     string // shown in each message
	Path     string // the PATH of install.sh; RootPath
	Arch     string // runtime.GOARCH
	Systemctl
	Log          *slog.Logger
	Out          io.Writer     // the journal: the output of install.sh
	ListenerWait time.Duration // how long the new listener must stay active
	Now          func() time.Time

	// Source is the release source of pullgate's own releases
	// (DESIGN.md section 31); nil is source-github in this process.
	// SourceID is its ID ("" is source-github).
	Source   source.Caller
	SourceID string
	// Base is the base URL of the source: "" is https://github.com;
	// [updates] test_server sets a test server on 127.0.0.1.
	Base string

	// Level is the level of an update: the highest level of any
	// instance on the host, and the floor of listener.toml (DESIGN.md
	// section 30, "Update and level"). "" is chat.
	Level string
	// Reload, when set, reads Cfg and Level again under the lock of the
	// updates (from the files on the disk then). A nil Cfg refuses every
	// decision.
	Reload func() (*config.Listener, string)
	// Still is asked first under the lock of the updates. An error: another
	// update replaced this program while it waited, so Version is not what is
	// installed, and Run takes no request and no tap. nil is not asked.
	Still func() error
	// BadChannels returns the error of each channel of listener.toml
	// whose plugin is refused (plugin.BadChannels). It is asked under the
	// lock, after Reload. nil: none is.
	BadChannels func(*config.Listener) map[string]error
	// ReadListener reads listener.toml of a folder where a system has more
	// rules for it (ConfigReader.Listener); nil on Linux.
	ReadListener func(dir string) (*config.Listener, error)
	// noConfig: Reload could not read listener.toml; every decision and
	// request is refused.
	noConfig bool
	// Counts are the sign counts of the passkeys (Dir: /var/lib/pullgate).
	Counts passkey.Counts

	// PlatformUpdater is what only one system needs (empty on Linux).
	PlatformUpdater

	// lock is the lock of the updates. Run holds it, but not in offLock.
	lock *os.File

	// Crash is for tests: when it returns true at a step, the update stops
	// there at once, as if the host lost power.
	Crash func(step string) bool
}

func (u *Updater) now() time.Time {
	if u.Now != nil {
		return u.Now()
	}
	return time.Now()
}

func (u *Updater) head() string {
	return "pullgate on <b>" + html.EscapeString(u.Host) + "</b>, update of pullgate"
}

// Channel is the update spool of one approval channel (DESIGN.md
// section 30, "More than one channel").
type Channel struct {
	Name   string
	Spool  spool.Dirs
	Owners spool.Owners
}

// chans are the spools of every channel: Channels, or Spool alone.
func (u *Updater) chans() []Channel {
	if len(u.Channels) > 0 {
		return u.Channels
	}
	name := ""
	if u.Cfg != nil && len(u.Cfg.Channels) > 0 {
		name = u.Cfg.Channels[0].Name
	}
	return []Channel{{Name: name, Spool: u.Spool, Owners: u.Owners}}
}

// outChans are the channels that get the messages of the updates: those
// with an approver with update = true (DESIGN.md section 30); none when
// none of them is here.
func (u *Updater) outChans() []Channel {
	all := u.chans()
	if len(u.Channels) == 0 || u.Cfg == nil {
		// One channel: the first.
		return all[:1]
	}
	var out []Channel
	for _, c := range all {
		if slices.ContainsFunc(u.Cfg.Approvers, func(a config.Approver) bool { return a.Channel == c.Name && a.Update }) {
			out = append(out, c)
		}
	}
	return out
}

func (u *Updater) send(m spool.Message) {
	m.Text = u.head() + "\n" + m.Text
	for _, c := range u.outChans() {
		if _, err := c.Spool.Send(c.Owners.ListenerGID, m); err != nil {
			u.Log.Error("write to the outbox", "kind", m.Kind, "channel", c.Name, "err", err)
		}
	}
}

// hasCheck is true when a channel wrote a request that root has not
// taken yet.
func (u *Updater) hasCheck() bool {
	for _, c := range u.chans() {
		if c.Spool.HasCheck() {
			return true
		}
	}
	return false
}

// takeChecks takes the /update requests of every channel, each checked
// against the approvers of its own channel.
func (u *Updater) takeChecks() (int, []error, error) {
	n := 0
	var bad []error
	var err error
	for _, c := range u.chans() {
		ch := c.Name
		got, b, terr := c.Spool.TakeChecks(c.Owners.ListenerUID, func(cmd, approver string) string { return u.allowOn(ch, cmd, approver) })
		n += got
		bad = append(bad, b...)
		if terr != nil {
			// One channel's broken spool does not stop the others.
			if len(u.chans()) == 1 && err == nil {
				err = terr
			}
			u.Log.Error("the requests of a channel cannot be read", "channel", c.Name, "err", terr)
		}
	}
	return n, bad, err
}

// pending is one decision of the batch, with the channel it came from.
type pending struct {
	spool.Entry
	ch      string
	checked bool
	why     string
}

func (u *Updater) notice(text string) { u.send(spool.Message{Kind: spool.KindNotice, Text: text}) }

func (u *Updater) reply(q int64, text string) {
	u.send(spool.Message{Kind: spool.KindReply, Question: q, Text: text})
}

func (u *Updater) edit(q int64, text string) {
	u.send(spool.Message{Kind: spool.KindEdit, Question: q, Text: text})
}

// releaseURL is the page of the release notes. The version passed
// ValidVersion.
func releaseURL(v string) string { return sourcegithub.ReleasePage(Repo, v) }

// source is the release source of pullgate's own releases, and its ref.
func (u *Updater) source() (source.Caller, string, source.Ref) {
	ref := source.Ref{Base: sourcegithub.Base, Project: Repo}
	if u.Base != "" {
		ref.Base = u.Base
	}
	if u.Source != nil && u.SourceID != "" {
		return u.Source, u.SourceID, ref
	}
	return source.Local{ID: source.GitHub, Impl: &sourcegithub.Impl{Proxy: true}}, source.GitHub, ref
}

// resolve finds the version of a release (source.Latest: the newest one).
func (u *Updater) resolve(ctx context.Context, version string) (source.ResolveOut, error) {
	c, id, ref := u.source()
	if id == source.GitHub {
		// Before the first request, and with the variables that gh gets too:
		// so the reason names the variable, not GitHub or the release.
		if err := verifygh.CheckProxy(); err != nil {
			return source.ResolveOut{}, err
		}
	}
	rel, err := source.Resolve(ctx, c, id, source.ResolveIn{Ref: ref, Version: version})
	if err != nil {
		return rel, fmt.Errorf("%w. Fix: check that this host reaches GitHub, then send /update", err)
	}
	return rel, nil
}

// The limits of the files of a release, as install.sh has them.
const (
	maxTarball = 64 << 20
	maxSmall   = 1 << 20
)

// getRelease finds the release version ("latest": the newest) through
// the release source, and gets its tarball for this machine, SHA256SUMS
// and the bundle into a new folder of root, under the names that
// install.sh --from-dir reads. It returns the version, and the folder; ""
// when the newest release is not newer than this pullgate (nothing was
// downloaded). The caller removes the folder. Nothing here is trusted:
// install.sh checks the SHA-256 and the installed pullgate checks the
// attestation.
func (u *Updater) getRelease(ctx context.Context, version string) (string, string, error) {
	// One limit for all the steps; with scriptTimeout it is the 20
	// minutes that install.sh had before.
	ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
	defer cancel()
	c, id, ref := u.source()
	rel, err := u.resolve(ctx, version)
	if err != nil {
		return "", "", err
	}
	if version == source.Latest && !newer(rel.Version, u.Version) {
		return rel.Version, "", nil
	}
	tarball := u.tarball(rel.Version)
	bundle := "pullgate_" + rel.Version + ".sigstore.json"
	from := rel.Evidence[tarball]
	if from == "" {
		from = bundle
	}
	for _, n := range []string{tarball, source.SumsFile, from} {
		if !rel.Has(n) {
			return rel.Version, "", fmt.Errorf("the release %s has no file %s. Fix: wait until the release has all its files, then send /update", rel.Version, n)
		}
	}
	dir := filepath.Join(u.tmpDir(), "release")
	folderErr := func(err error) error {
		return fmt.Errorf("%w. Fix: check that pullgate can write %s and that the disk is not full, then send /update", err, u.tmpDir())
	}
	if err := os.RemoveAll(dir); err != nil {
		return rel.Version, "", folderErr(err)
	}
	if err := mkdirPrivate(dir); err != nil {
		return rel.Version, "", folderErr(err)
	}
	for _, f := range []struct {
		name, as string
		max      int64
	}{{tarball, tarball, maxTarball}, {source.SumsFile, source.SumsFile, maxSmall}, {from, bundle, maxSmall}} {
		b, err := source.Fetch(ctx, c, id, u.UID, source.FetchIn{Ref: ref, Version: rel.Version, Name: f.name, Max: f.max})
		if err != nil {
			err = fmt.Errorf("%w. Fix: check that this host reaches GitHub, then send /update", err)
		} else if werr := writePrivate(filepath.Join(dir, f.as), b); werr != nil {
			err = folderErr(werr)
		}
		if err != nil {
			_ = os.RemoveAll(dir)
			return rel.Version, "", err
		}
	}
	return rel.Version, dir, nil
}

// drainUnused removes the update spool at each place of SPOOL/_channels
// after the configured channels (DESIGN.md section 30), as
// gate.DrainUnused does for an instance.
func (u *Updater) drainUnused() {
	n := 0
	if u.Cfg != nil && len(u.Channels) > 0 {
		n = len(u.Cfg.Channels)
	}
	gate.DrainUnused(u.Spool.Base, spool.SelfName, n, u.UID, u.Log)
}

// maxBatch is the most decisions that root takes from one channel's
// inbox at one start; the rest wait for the next start.
const maxBatch = 64

func (u *Updater) tmpDir() string { return filepath.Join(u.StateDir, "tmp") }

// Result is what one start did, for the log.
type Result string

// The results.
const (
	ResDev       Result = "dev build, no update"
	ResNothing   Result = "nothing to do"
	ResChecked   Result = "checked"
	ResAsked     Result = "asked"
	ResNoticed   Result = "notice sent"
	ResInstalled Result = "installed"
	ResFailed    Result = "update failed"
	ResSkipped   Result = "skipped"
	// Only on Windows and macOS: the update task has the checked files and goes on;
	// or it works now, or did not start yet.
	ResHandedOver Result = "handed over to the update task"
	ResBusy       Result = "an update runs"
)

// Run is one start of pullgate update: the approvals first, then a
// request for /update, else the daily look for a new release.
func (u *Updater) Run(ctx context.Context) (Result, error) {
	if err := u.ensure(); err != nil {
		return "", err
	}
	alone, err := u.lockRun()
	if err != nil {
		return "", err
	}
	defer func() { _ = alone.Close() }()
	u.lock, err = state.Dir{Path: u.StateDir}.Lock(waitForLock)
	if !waitForLock && errors.Is(err, state.ErrBusy) {
		return ResBusy, nil // the update task works; the requests stay
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = u.lock.Close() }()
	dropped, rerr := u.fresh()
	if rerr != nil {
		return "", rerr
	}
	st, err := u.load()
	if err != nil {
		// Remove the request, so the path unit does not start this again
		// and again, and tell the owner.
		n, bad, terr := u.takeChecks()
		for _, b := range bad {
			u.Log.Warn("a bad file in the update requests, removed", "err", b)
		}
		if terr != nil {
			u.Log.Error("read the update requests", "err", terr)
		}
		if n > 0 {
			u.notice("Error: " + message.Code(err.Error()))
		}
		return "", err
	}
	if st.InProgress != nil {
		if u.stillInstalling(ctx, st.InProgress) {
			return ResBusy, nil // the update task ends it; the requests stay
		}
		u.cutOff(ctx, st)
		if err := u.save(st); err != nil {
			return "", err
		}
	}
	u.drainUnused()
	// The requests first: an error there returns before any decision
	// file is taken (and so lost).
	requests, bad, err := u.takeChecks()
	if err != nil {
		return "", err
	}
	// Every channel's decisions as one batch, in the order of the
	// channels and of the file names.
	var approvals []pending
	for _, c := range u.chans() {
		es, err := c.Spool.TakeApprovals(c.Owners.ListenerUID, maxBatch)
		// The files taken before an error were removed: they stay in
		// the batch, so a Skip among them still wins.
		for _, e := range es {
			approvals = append(approvals, pending{Entry: e, ch: c.Name})
		}
		if err != nil && len(u.chans()) == 1 {
			return "", err // one channel: as before, an error
		}
		if err != nil {
			// Fail closed for that channel only: the rest waits.
			u.Log.Error("the inbox of a channel cannot be read", "channel", c.Name, "err", err)
		}
	}
	for _, b := range bad {
		u.Log.Warn("a bad file in the update requests, removed", "err", b)
	}
	if !ValidVersion(u.Version) {
		// A build from the source cannot know which release is newer.
		u.Log.Info("this pullgate has no release version, so it does not update itself", "version", u.Version)
		if requests > 0 || len(approvals) > 0 {
			u.notice("This pullgate is a build from the source (version " + message.Code(u.Version) + "), so it does not update itself. " + devFix)
		}
		return ResDev, nil
	}
	if u.expire(st) {
		if err := u.save(st); err != nil {
			return "", err
		}
	}
	u.skipFirst(st, approvals)
	for i := range approvals {
		a := &approvals[i]
		if a.Err != nil {
			u.Log.Warn("a bad approval file, removed", "file", a.Name, "err", a.Err)
			continue
		}
		res, err := u.approval(ctx, st, a)
		if err != nil || res == ResInstalled || res == ResHandedOver {
			// At most one install per start; the new binary handles the
			// next request. Other approvals were removed already: their
			// question is gone with this one.
			if requests > 0 && err == nil {
				u.notice("The update ran, so the /update sent with it was not handled. Send <code>/update</code> again.")
			}
			return res, err
		}
		if requests == 0 && res != ResNothing {
			return res, nil
		}
	}
	if requests > 0 {
		now := u.now()
		if d := now.Sub(st.CheckAt); d < CheckInterval && d > -CheckInterval {
			u.Log.Info("an /update request less than a minute after the last one, dropped")
			if d := now.Sub(st.CheckNote); d >= CheckInterval || d <= -CheckInterval {
				st.CheckNote = now
				u.notice("A look for a new release ran less than a minute ago, so this /update was dropped.")
			}
			return ResNothing, u.save(st)
		}
		st.CheckAt = now
		if err := u.save(st); err != nil {
			return "", err
		}
		return u.look(ctx, st, true)
	}
	if len(approvals) > 0 || len(bad) > 0 || dropped > 0 || u.hasCheck() {
		// Started for a tap or for a bad or refused request, or a request
		// came in the meantime (the path unit starts again for it): not
		// the daily look. So a refused /update makes root look for
		// nothing.
		return ResNothing, nil
	}
	return u.look(ctx, st, false)
}

// fresh looks at what others change under the lock of the updates. Run and
// offLock call it each time they have the lock: no update replaced this
// program, and who may approve, the level and the channels are as they are now.
// It returns how many files of refused channels it removed.
func (u *Updater) fresh() (dropped int, err error) {
	if u.Still != nil {
		if err := u.Still(); err != nil {
			return 0, err
		}
	}
	if u.Reload != nil {
		// Under the lock that bootstrap also takes: the approvers, the
		// passkeys and the level as they are now, so an instance that
		// bootstrap adds, or a key that the owner removes, while this
		// waits is counted. A listener.toml that cannot be read leaves
		// no approver: every decision is refused.
		lc, level := u.Reload()
		u.Level = level
		if lc != nil {
			u.Cfg = lc
		}
		// Read anew each time: on Windows one Updater lives as long as
		// the agent, and a repaired file must count again.
		u.noConfig = lc == nil
	}
	return u.refuseChannels()
}

// offLock runs fn, which waits for the network, without the lock of the
// updates. An apply that calls pullgate recipe use or recipe update waits for
// that lock, and it has a time limit. Then it takes the lock again and reads
// again what it protects: fresh, and the state, where fresh may close the
// question. The state, the folder tmp and the spool are safe meanwhile: only
// pullgate update writes them, and it runs alone (lockRun). On Windows and
// macOS the lock stays: only the update task waits for it there.
func (u *Updater) offLock(st *State, fn func()) error {
	if !waitForLock {
		fn()
		return nil
	}
	_ = u.lock.Close()
	fn()
	lock, err := state.Dir{Path: u.StateDir}.Lock(true)
	if err != nil {
		return err
	}
	u.lock = lock
	if _, err := u.fresh(); err != nil {
		return err
	}
	now, err := u.load()
	if err != nil {
		return err
	}
	*st = *now
	return nil
}

// refuseChannels looks at the plugin of every channel, under the lock
// (DESIGN.md section 30): a refused one is taken out of Channels and out
// of the open question, and what it wrote is removed, so that it never
// counts later. It returns how many files it removed. A refused first
// channel is an error.
func (u *Updater) refuseChannels() (dropped int, err error) {
	if u.BadChannels == nil || u.noConfig || u.Cfg == nil {
		return 0, nil // with no listener.toml every decision is refused
	}
	bad := u.BadChannels(u.Cfg)
	if len(bad) == 0 {
		return 0, nil
	}
	in, ck := plugin.DropRefused(u.Log, u.Spool.Base, spool.SelfName, u.Cfg, bad)
	u.Channels = slices.DeleteFunc(slices.Clone(u.Channels), func(c Channel) bool { return bad[c.Name] != nil })
	if st, err := u.load(); err != nil {
		u.Log.Error("the question of a refused channel cannot be closed", "err", err)
	} else if q := st.Question; q != nil {
		left := plugin.StillAsked(q.Channels, u.Cfg, bad)
		if len(left) == 0 {
			u.Log.Warn("the update question is closed: every channel that got it is refused", "question", q.ID)
			st.Question = nil
		} else {
			q.Channels = left
		}
		if err := u.save(st); err != nil {
			return in + ck, err
		}
	}
	return in + ck, plugin.FirstRefused(u.Cfg, bad)
}

// expire closes the open question when its time is up.
func (u *Updater) expire(st *State) bool {
	q := st.Question
	if q == nil || u.now().Before(q.Expires) {
		return false
	}
	u.edit(q.ID, "Expired: the update to "+message.Code(q.Version)+" was not answered in time. Send <code>/update</code> to ask again.")
	st.Question = nil
	return true
}

// cutOff reports an update that a crash or a reboot cut off. The binary
// is the old file or the new one, never a part of one (the rename). The
// owner checks which one runs.
func (u *Updater) cutOff(ctx context.Context, st *State) {
	ip := st.InProgress
	st.InProgress = nil
	says := "it does not run"
	if out, err := u.binVersion(ctx, u.Bin); err == nil {
		says = out
	}
	u.Log.Error("an update was cut off", "version", ip.Version, "from", ip.From, "binary", says)
	u.notice("⚠ The update of pullgate from " + message.Code(ip.From) + " to " + message.Code(ip.Version) +
		" was cut off (a crash or a reboot). " + message.Code(u.Bin+" version") + " says: " + message.Code(says) +
		". " + cutOffFix(ip.Version))
}

// allowOn checks an /update request that came on the channel ch: only an
// approver of that channel with update = true may ask for an update
// (DESIGN.md section 30).
func (u *Updater) allowOn(ch, cmd, approver string) string {
	if cmd != spool.CommandUpdate {
		return "only /update is a request of the updates"
	}
	if u.noConfig || u.Cfg == nil || len(u.Cfg.Channels) == 0 {
		return "no approvers are loaded (listener.toml)"
	}
	who, ok := u.Cfg.UpdateApprover(ch, approver)
	if !ok {
		return "the approver is not an [[approver]] of the channel " + ch + " with update = true"
	}
	u.Log.Info("update request", "approver", who.Name)
	return ""
}

// skipFirst: when one batch holds different valid actions for the open
// question, Skip wins and nothing is installed (DESIGN.md section 30). It
// checks each decision for the question once, and moves the first valid
// Skip to the front; a later Apply then finds the question closed.
func (u *Updater) skipFirst(st *State, ps []pending) {
	q := st.Question
	if q == nil {
		return
	}
	skip := -1
	for i := range ps {
		p := &ps[i]
		if p.Err != nil || subtle.ConstantTimeCompare([]byte(q.Code), []byte(p.Approval.QuestionID)) != 1 {
			continue
		}
		p.why, p.checked = u.refusedUpdate(q, p.Approval, p.ch), true
		if p.why == "" && p.Approval.Action == "skip" && skip < 0 {
			skip = i
		}
	}
	if skip > 0 {
		s := ps[skip]
		copy(ps[1:skip+1], ps[:skip])
		ps[0] = s
		u.Log.Info("a Skip came in the same batch as other decisions for the update question: Skip wins", "question", q.ID, "channel", s.ch)
	}
}

// approval handles one approval from an inbox.
func (u *Updater) approval(ctx context.Context, st *State, p *pending) (Result, error) {
	a := p.Approval
	q := st.Question
	if q != nil && subtle.ConstantTimeCompare([]byte(q.Code), []byte(a.QuestionID)) == 1 {
		why := p.why
		if !p.checked {
			why = u.refusedUpdate(q, a, p.ch)
		}
		if why != "" {
			u.Log.Warn("decision refused", "question", q.ID, "reason", why)
			return ResNothing, nil
		}
	}
	return u.decided(ctx, st, a, p.ch)
}

// refusedUpdate checks a decision for the update question: only an
// approver of listener.toml with update = true may approve an update,
// never one of an instance subset (DESIGN.md section 30), and at the
// level of the host. A refused decision writes nothing: the question
// stays open.
func (u *Updater) refusedUpdate(q *Question, a spool.Approval, ch string) string {
	if why := u.noRight(q, a, ch); why != "" || len(a.Evidence) == 0 {
		return why
	}
	// The level comes from the evidence alone.
	rec, err := record(q)
	if err == nil {
		err = passkey.Check(u.Cfg.Signing.Relying(), u.Cfg.Credentials(ch, a.Approver), u.Counts, rec, a.Action, a.Evidence)
	}
	if err != nil {
		return "the passkey signature is refused: " + err.Error()
	}
	return ""
}

// noRight is refusedUpdate without the check of a signature, which works
// once: why this decision does not count with the config of now.
func (u *Updater) noRight(q *Question, a spool.Approval, ch string) string {
	switch {
	case a.Action != "apply" && a.Action != "skip":
		return "the action is not one of the question's"
	case u.noConfig || u.Cfg == nil || len(u.Cfg.Channels) == 0:
		return "no approvers are loaded (listener.toml)"
	}
	_, ok := u.Cfg.UpdateApprover(ch, a.Approver)
	asked := slices.Contains(q.Channels, ch) || (len(q.Channels) == 0 && ch == u.Cfg.Channels[0].Name)
	switch {
	case !asked:
		return "the question was not sent on the channel " + ch
	case !ok:
		return "the approver is not an [[approver]] of the channel " + ch + " with update = true"
	case len(a.Evidence) == 0 && (q.Level == config.LevelSigned || u.Level == config.LevelSigned):
		return "the update needs the level signed, and the decision is chat (it has no passkey signature)"
	}
	return ""
}

// decided acts on a decision that passed refusedUpdate, or tells that its
// question is closed.
func (u *Updater) decided(ctx context.Context, st *State, a spool.Approval, ch string) (Result, error) {
	q := st.Question
	if q == nil || subtle.ConstantTimeCompare([]byte(q.Code), []byte(a.QuestionID)) != 1 {
		u.Log.Info("an approval for no open update question, ignored")
		u.notice("A tap came for an update question that is closed. Nothing was installed. Send <code>/update</code> to ask again.")
		return ResNothing, nil
	}
	now := u.now()
	if now.Before(q.Asked) || !now.Before(q.Expires) {
		st.Question = nil
		u.reply(q.ID, "Expired: nothing was installed. Send <code>/update</code> to ask again.")
		return ResNothing, u.save(st)
	}
	// The code works once.
	st.Question = nil
	if err := u.save(st); err != nil {
		return "", err
	}
	name := ""
	if u.Cfg != nil {
		// Only the decision that counts is logged as one.
		who, _ := u.Cfg.UpdateApprover(ch, a.Approver)
		name = who.Name
		u.Log.Info("decision", "question", q.ID, "action", a.Action, "approver", who.Name, "channel", ch, "signed", len(a.Evidence) > 0)
	}
	u.closeOthers(q, ch, name)
	if a.Action == "skip" {
		u.Log.Info("update skipped", "version", q.Version)
		u.reply(q.ID, "Skipped: nothing was installed. Send <code>/update</code> to ask again.")
		return ResSkipped, nil
	}
	// Forward only (rule 5): the version comes from root's own state.
	if !newer(q.Version, u.Version) {
		u.Log.Warn("refused: the release is not newer", "version", q.Version, "installed", u.Version)
		u.reply(q.ID, "Refused: "+message.Code(q.Version)+" is not newer than "+message.Code(u.Version)+". pullgate never installs an older version from the channel.")
		return ResFailed, nil
	}
	keys := u.Cfg.Credentials(ch, a.Approver)
	return u.install(ctx, st, q, func() string {
		why := u.noRight(q, a, ch)
		if why == "" && !reflect.DeepEqual(keys, u.Cfg.Credentials(ch, a.Approver)) {
			why = "the passkeys of the approver changed"
		}
		return why
	})
}

// found is what install.sh --check-only found.
type found struct {
	Version  string // the newest release; "" when it is not known
	Security bool
	Fetched  bool // the files were downloaded: a failure after this is a failed check
	Unproven bool // the attestation check failed: a bad release, or a network error of gh
	Checked  bool // every check passed
	SHA256   string
	Upto     bool     // the installed version is the newest
	Notes    []string // the release notes from CHANGELOG.md of the checked tarball, HTML; nil: none
	Reason   string
	Err      error
	// ByHand is the notice of a release that this machine cannot check
	// (macOS): only its version is known, so /update does not offer it.
	ByHand string
}

// notesLines are the lines of the notes in a message, or none.
func notesLines(f found) []string {
	if len(f.Notes) == 0 {
		return nil
	}
	return append([]string{"<b>What changed</b> (from CHANGELOG.md in the checked file):"}, f.Notes...)
}

// look finds the newest release. requested: the owner sent /update; else
// the timer started it.
func (u *Updater) look(ctx context.Context, st *State, requested bool) (Result, error) {
	if !requested && !u.Cfg.Updates.Notices() {
		u.Log.Info("the daily look for a new release is off ([updates] check = false)")
		return ResNothing, nil
	}
	var f found
	if err := u.offLock(st, func() { f = u.checkRelease(ctx) }); err != nil {
		if requested {
			u.notice("Could not look for a new release: " + message.Code(err.Error()) + "." + logHint)
		}
		return "", err
	}
	now := u.now()
	badProxy := errors.As(f.Err, &sourcegithub.BadProxy{})
	if !badProxy && !st.ProxyNote.IsZero() {
		st.ProxyNote = time.Time{}
		if err := u.save(st); err != nil {
			return "", err
		}
	}
	switch {
	case f.ByHand != "":
		// Once by itself, and for each /update.
		u.Log.Warn("a new release cannot be checked here", "version", f.Version, "reason", f.Reason)
		if _, done := st.Notified[f.Version]; done && !requested {
			return ResChecked, nil
		}
		if st.Notified == nil {
			st.Notified = map[string]time.Time{}
		}
		st.Notified[f.Version] = now
		u.notice(f.ByHand)
		return ResNoticed, u.save(st)
	case badProxy:
		// It stays until somebody fixes it, and until then no notice of a
		// security release comes: the timer says it too.
		u.Log.Warn("could not look for a new release", "reason", f.Reason)
		if !requested && recent(now, st.ProxyNote) {
			return ResChecked, nil
		}
		st.ProxyNote = now
		u.notice("Could not look for a new release: " + message.Code(f.Reason) + "." + logHint)
		return ResChecked, u.save(st)
	case f.Err != nil && !f.Fetched:
		// The network, GitHub, or this host: no release to name.
		u.Log.Warn("could not look for a new release", "err", f.Err, "reason", f.Reason)
		if requested {
			u.notice("Could not look for a new release: " + message.Code(f.Reason) + "." + logHint)
		}
		return ResChecked, nil
	case f.Err != nil:
		u.Log.Error("a release failed a check", "version", f.Version, "reason", f.Reason)
		if st.Warned == nil {
			st.Warned = map[string]time.Time{}
		}
		_, warned := st.Warned[f.Version]
		if requested || !warned {
			st.Warned[f.Version] = now
			name := "The newest release"
			if f.Version != "" {
				name = "pullgate " + message.Code(f.Version)
			}
			text := "⚠ " + name + " failed a check, so it is not offered: " + message.Code(f.Reason) + ". Do not install it by hand."
			if f.Unproven {
				// gh gets the trusted keys of Sigstore online. Its errors
				// have no stable form, so the notice names both causes.
				text = "⚠ The build attestation of " + name + " could not be checked, so it is not offered: " + message.Code(f.Reason) +
					". This can be a network error of this host (gh gets the keys of Sigstore online), or a release that is not genuine. Do not install it by hand. Send <code>/update</code> to try again."
			}
			u.notice(text + logHint)
		}
		return ResNoticed, u.save(st)
	case f.Upto:
		u.Log.Info("pullgate is up to date", "version", u.Version)
		if q := st.Question; q != nil {
			u.edit(q.ID, "Closed: "+message.Code(q.Version)+" is not newer than the installed "+message.Code(u.Version)+" any more.")
			st.Question = nil
		}
		if requested {
			u.notice("pullgate " + message.Code(u.Version) + " is installed. It is the newest release.")
		}
		return ResChecked, u.save(st)
	}
	// A newer release that passed every check.
	if q := st.Question; q != nil {
		// A question asked at another level than the host's now (an
		// instance moved to "signed", or back) cannot be decided as it
		// is: ask again.
		if q.Version == f.Version && q.SHA256 == f.SHA256 && (q.Level == config.LevelSigned) == (u.Level == config.LevelSigned) {
			if requested {
				// Send it again: the listener sends it only when it does
				// not know it yet (for example it lost the message).
				if q.Text == "" {
					q.Text = u.head() + "\n" + u.questionText(f) // a question of an older pullgate
				}
				if err := u.sendQuestion(q, false); err != nil {
					u.Log.Error("write to the outbox", "kind", spool.KindAsk, "err", err)
				} else if err := u.save(st); err != nil {
					return "", err
				}
				u.reply(q.ID, "The question for "+message.Code(q.Version)+" is still open.")
			}
			return ResChecked, nil
		}
		u.edit(q.ID, "Closed: a newer question replaced this one ("+message.Code(f.Version)+").")
		st.Question = nil
		if err := u.save(st); err != nil {
			return "", err
		}
		requested = true // the owner asked for an update before: ask again
	}
	if requested {
		return u.ask(st, f)
	}
	if st.Notified == nil {
		st.Notified = map[string]time.Time{}
	}
	last, done := st.Notified[f.Version]
	if done && (!f.Security || recent(now, last)) {
		return ResChecked, nil
	}
	st.Notified[f.Version] = now
	lines := []string{}
	if f.Security {
		lines = append(lines, "⚠ <b>Security release.</b> It fixes a security problem. Install it soon.")
	}
	lines = append(lines,
		"pullgate "+message.Code(f.Version)+" is out. Installed: "+message.Code(u.Version)+".")
	lines = append(lines, notesLines(f)...)
	lines = append(lines,
		"Release notes: "+releaseURL(f.Version),
		"Send <code>/update</code> to install it.")
	u.notice(strings.Join(lines, "\n"))
	u.Log.Info("notice of a new release sent", "version", f.Version, "security", f.Security)
	return ResNoticed, u.save(st)
}

// ask records the question in the state, then writes it to the outbox.
func (u *Updater) ask(st *State, f found) (Result, error) {
	c, err := state.NewCode()
	if err != nil {
		return "", err
	}
	now := u.now()
	q := &Question{ID: st.NextID, Code: c, Version: f.Version, SHA256: f.SHA256, Asked: now, Expires: now.Add(QuestionTTL),
		Host: u.Host, Installed: u.Version, Text: u.head() + "\n" + u.questionText(f)}
	if u.Level == config.LevelSigned {
		q.Level = config.LevelSigned
	}
	// The channels it goes to, before the first save; sendQuestion
	// narrows them to the ones that got it.
	for _, c := range u.outChans() {
		q.Channels = append(q.Channels, c.Name)
	}
	st.NextID++
	st.Question = q
	if err := u.save(st); err != nil {
		return "", err
	}
	if err := u.sendQuestion(q, true); err != nil {
		st.Question = nil
		_ = u.save(st)
		return "", fmt.Errorf("write the update question to the outbox: %w", err)
	}
	if err := u.save(st); err != nil {
		return "", err
	}
	u.Log.Info("asked", "version", f.Version, "sha256", f.SHA256, "question", q.ID)
	return ResAsked, nil
}

// record is the canonical update record of a question (DESIGN.md
// section 30), from root's own state.
func record(q *Question) ([]byte, error) {
	return passkey.Canonical(passkey.UpdateRecord{
		Kind: passkey.KindUpdate, QuestionID: q.Code, Host: q.Host, Version: q.Version,
		FileSHA256: q.SHA256, Installed: q.Installed, Actions: []string{"apply", "skip"},
		TextSHA256: textSHA256(q.Text), Asked: passkey.Time(q.Asked), Expires: passkey.Time(q.Expires),
	})
}

func textSHA256(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// sendQuestion writes the question to the outbox, with the link to the
// signing page at the level "signed".
func (u *Updater) sendQuestion(q *Question, first bool) error {
	m := spool.Message{Kind: spool.KindAsk, Question: q.ID, Code: q.Code, Expires: q.Expires, Text: q.Text}
	if q.Level == config.LevelSigned {
		if u.Cfg == nil || u.Cfg.Signing == nil {
			return errors.New("the update needs the level signed, and listener.toml has no [signing]")
		}
		rec, err := record(q)
		if err != nil {
			return err
		}
		m.Sign = passkey.SignLink(u.Cfg.Signing.Page, u.Cfg.Signing.RPID, rec, q.Text)
	}
	err := errors.New("no channel has an approver with update = true. Fix: set update = true for an [[approver]] in listener.toml")
	var written []string
	for _, c := range u.outChans() {
		if _, serr := c.Spool.Send(c.Owners.ListenerGID, m); serr != nil {
			u.Log.Error("write the update question to the outbox", "channel", c.Name, "err", serr)
			err = serr
			continue
		}
		written = append(written, c.Name)
	}
	if len(written) == 0 {
		return err
	}
	// Root takes decisions only from the channels that got it: on the
	// first send exactly those; on a send again, also those of before.
	if first {
		q.Channels = nil
	}
	for _, c := range written {
		if !slices.Contains(q.Channels, c) {
			q.Channels = append(q.Channels, c)
		}
	}
	return nil
}

// closeOthers tells every other channel that the update question was
// decided on the channel ch.
func (u *Updater) closeOthers(q *Question, ch, who string) {
	by := ""
	if who != "" {
		by = " by " + who
	}
	for _, c := range u.outChans() {
		if c.Name == ch || ch == "" {
			continue
		}
		if _, err := c.Spool.Send(c.Owners.ListenerGID, spool.Message{Kind: spool.KindEdit, Question: q.ID, Text: u.head() + "\nThis question about " + message.Code(q.Version) + " was decided" + by + " on the channel " + ch + "."}); err != nil {
			u.Log.Error("write to the outbox", "kind", spool.KindEdit, "channel", c.Name, "err", err)
		}
	}
}

// questionText is the question, without the head.
func (u *Updater) questionText(f found) string {
	var lines []string
	if f.Security {
		lines = append(lines, "⚠ <b>Security release.</b> It fixes a security problem.")
	}
	lines = append(lines,
		"Update pullgate to "+message.Code(f.Version)+"?",
		"Installed now: "+message.Code(u.Version))
	lines = append(lines, notesLines(f)...)
	lines = append(lines,
		"Release notes: "+releaseURL(f.Version),
		"File: "+message.Code(u.tarball(f.Version)),
		"SHA-256: "+message.Code(f.SHA256),
		"",
		applyLine)
	return strings.Join(lines, "\n")
}

// capBuf keeps at most max bytes, and copies everything to w.
type capBuf struct {
	b   []byte
	max int
	w   io.Writer
	cut bool
}

func (c *capBuf) Write(p []byte) (int, error) {
	if c.w != nil {
		_, _ = c.w.Write(p)
	}
	room := c.max - len(c.b)
	if len(p) > room {
		c.cut = true
	}
	if room > 0 {
		c.b = append(c.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}
