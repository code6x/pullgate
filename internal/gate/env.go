// Package gate is root's side: "pullgate run", "pullgate apply" and
// "pullgate status" (DESIGN.md sections 7, 9, 10 and 13).
package gate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/passkey"
	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
)

// Sandbox is the user that runs check and summary (rule 3).
type Sandbox struct {
	UID, GID int
	Switch   bool // set the credential (pullgate runs as root)
}

// Env holds what root needs for one instance.
type Env struct {
	Cfg         *config.Instance
	WindowsRoot string // protected data root on Windows
	Dir         state.Dir
	Spool       spool.Dirs
	UID         uint32 // the user that owns the gate files (root)
	Owners      spool.Owners
	Sandbox     Sandbox
	Git         *gitx.Git
	Log         *slog.Logger
	CmdOut      io.Writer // where the output of apply and health goes (the journal)
	Now         func() time.Time
	// viewSHA binds the question of this process, or, in an apply, the
	// approval of the owner, to the host's config and to the lines that the
	// question showed. Only for the config instance (DESIGN.md section 38).
	viewSHA string
	// RestoreConfig puts the old config back after a failed or killed
	// apply or health of the config instance. pullgate run and apply set it.
	RestoreConfig func(ctx context.Context) error
	// ReceiptWait is how long a run waits for the receipt of a new
	// question: 0 is DefaultReceiptWait, below 0 is no wait (tests).
	ReceiptWait time.Duration
	// Asleep says whether the host slept at a time. A question that
	// expired then is asked again (DESIGN.md, "macOS"). nil: never.
	Asleep func(time.Time) bool
	// Doctor runs the checks of pullgate doctor that need no secret, for
	// this instance, and returns the redacted text (doctor.RunPublic,
	// code6x/pullgate#50). nil: /doctor answers that it is not available.
	Doctor func(ctx context.Context) string
	// Approval is what root checks for each decision of a channel: the
	// level, the channels and the approvers of this instance, from
	// listener.toml (DESIGN.md section 30). nil: every decision of a
	// channel is refused.
	Approval *config.Approval
	// NoListener is the path of the listener.toml that was not there when
	// this start looked: the host has no bot (DESIGN.md section 13). The
	// messages go to the journal (logText). When the file is there under
	// the lock, the start is busy (listenerChanged). "": there is one.
	NoListener string
	// Channels are the spools of the channels of the host (DESIGN.md
	// section 30, "More than one channel"); the first is Spool. nil: one
	// channel, Spool.
	Channels []ChannelSpool
	// configured is the number of [[channel]] tables (UseChannels); 0
	// is one.
	configured int
	// listener is the listener.toml of UseChannels, checkPlugins looks at
	// the plugin of each of its channels, and badChannels is what it found
	// last: the error of each channel that gets no message and decides
	// nothing, by name (refuseChannels).
	listener     *config.Listener
	checkPlugins func() map[string]error
	badChannels  map[string]error
	// privateFirst are the IDs of all approvers of the first channel when
	// it has private_chats = true: each gets the notices of the host check
	// in their own chat. nil: one chat (UseChannels).
	privateFirst []string
	// unserved is true when listener.toml does not list this instance: no
	// listener reads its outbox (UseChannels).
	unserved bool
	// batch holds the decisions that root read from every inbox in this
	// apply, in the order it read them; loaded tells it read them.
	batch  []decision
	loaded bool
	// Counts are the sign counts of the passkeys, under the host-wide
	// lock ("" Dir: the parent of Dir, /var/lib/pullgate).
	Counts passkey.Counts
	// Plugins calls the sink that answers the promotion rule (section
	// 26), as the sink's user; *plugin.Caller is one. nil: the rule
	// waits.
	Plugins PluginCaller
	// HostCheck runs the host check after an apply or a rollback of this
	// instance and returns its lines for the message (DESIGN.md section
	// 32); "" adds nothing. nil: no host check.
	// room is the most characters the lines may take (message.Len). shown
	// marks the result as seen by the owner; nil when it must not count.
	HostCheck func(ctx context.Context, room int) (lines string, shown func(context.Context))
	// BootIDFile is where the kernel's boot ID is read; "" is
	// DefaultBootIDFile. Only tests set it.
	BootIDFile string

	// promoSeen is what the promotion rule found in this process, by SHA.
	promoSeen map[string]sink.PromotionOut

	// events writes the lifecycle events to the queue of each sink
	// (DESIGN.md section 28); nil without [[sink]].
	events emitter
}

// emitter writes one event to the sink queues; *sink.Emitter is one.
type emitter interface {
	Emit(name string, d sink.Data)
}

// emit queues an event for the sinks. The caller holds the instance
// lock. It never fails the step.
func (e *Env) emit(name string, d sink.Data) {
	if e.events == nil {
		e.openEvents()
	}
	if e.events != nil {
		d.Summary = e.eventSummary(name, d.Deployment)
		e.events.Emit(name, d)
	}
}

// deployment is the deployment of an apply in progress; a state of an
// older pullgate has none, so it is made from the start time.
func deployment(ip *state.InProgress) string {
	if ip.Deployment != "" {
		return ip.Deployment
	}
	return ip.Phase + "-" + ip.Started.UTC().Format("20060102T150405.000000000Z")
}

// emitCutOff queues cut_off for the apply in progress ip.
func (e *Env) emitCutOff(ip *state.InProgress) {
	sha, old := ip.SHA, ip.OldSHA
	if ip.Phase == state.PhaseRollback || ip.Phase == state.PhaseBootRollback {
		sha, old = ip.OldSHA, ip.SHA
	}
	e.emit(sink.CutOff, sink.Data{SHA: sha, OldSHA: old, Deployment: deployment(ip), Outcome: sink.OutcomeStopped})
}

// configChanged reports whether NAME.toml is no longer the file that this
// process loaded: it changed while the process waited for the lock (a
// replace by pullgate add, DESIGN.md section 34). The caller holds the
// lock. It then ends before it takes any file of the spool, and the path
// unit or the timer starts it again with the config of now.
//
// It is also true while the apply of the config instance can still put the
// old files back (DESIGN.md section 38). That look comes first: such an apply
// needs the lock of this instance before it changes anything that the
// instance reads, so what is the same after the look stays the same until the
// lock is free.
func (e *Env) configChanged() bool {
	if e.changeOpen() {
		return true
	}
	if e.Cfg.SHA256 == "" || runtime.GOOS == "windows" {
		// Not from config.Load (tests). Or the Windows agent: it reads the
		// config once and keeps it until it restarts, and there is no
		// pullgate add.
		return false
	}
	b, err := os.ReadFile(e.Cfg.Path)
	if err == nil {
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) == e.Cfg.SHA256 {
			return e.listenerChanged()
		}
	}
	e.Log.Info("busy: the config changed after this start read it; the next start reads it again", "file", e.Cfg.Path)
	return true
}

// listenerChanged is configChanged for listener.toml, which says who may
// approve. Only on Linux: the agent of macOS reads it once.
func (e *Env) listenerChanged() bool {
	if e.NoListener != "" {
		// An error counts as changed: only "not there" is no bot.
		if _, err := os.Lstat(e.NoListener); errors.Is(err, fs.ErrNotExist) {
			return false
		}
		e.Log.Info("busy: listener.toml is there now, and this start did not read it; the next start reads it", "file", e.NoListener)
		return true
	}
	if runtime.GOOS != "linux" || e.listener == nil || e.listener.SHA256 == "" {
		return false
	}
	b, err := os.ReadFile(e.listener.Path)
	if err == nil {
		if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) == e.listener.SHA256 {
			return false
		}
	}
	e.Log.Info("busy: listener.toml changed after this start read it; the next start reads it again", "file", e.listener.Path)
	return true
}

func (e *Env) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// CheckMount is the folder in the transient unit of check_sandbox =
// "systemd" where the trees and the list of changed files are bound,
// read-only (unit_linux.go).
const CheckMount = "/run/pullgate-check"

// MaxCmdOutput is the most output kept from a command.
const MaxCmdOutput = message.SummaryMax

// cmdEnv is the environment of a command (DESIGN.md section 11).
type cmdEnv struct {
	SHA, OldSHA, Tree, OldTree, Changed, Failed string
	Report                                      string // PULLGATE_REPORT_FILE; only for apply
	Summary                                     string // PULLGATE_SUMMARY_FILE; only for apply
	Instances                                   string // PULLGATE_INSTANCES_FILE; only for a manager
	Config                                      string // PULLGATE_CONFIG_FILE; only for the config instance
	ConfigSHA                                   string // PULLGATE_CONFIG_SHA256; only for apply of the config instance
	Rollback                                    bool
	Drift                                       bool // PULLGATE_DRIFT=1; only for the drift command
	Reapply                                     bool // PULLGATE_REAPPLY=1; apply and health of the same commit again
	AfterBoot                                   bool // PULLGATE_AFTER_BOOT=1; health after the boot (DESIGN.md section 10)
}

func (e *Env) environ(c cmdEnv) []string {
	rb := ""
	if c.Rollback {
		rb = "1"
	}
	env := []string{
		"PULLGATE_INSTANCE=" + e.Cfg.Name,
		"PULLGATE_SHA=" + c.SHA,
		"PULLGATE_OLD_SHA=" + c.OldSHA,
		"PULLGATE_TREE=" + c.Tree,
		"PULLGATE_OLD_TREE=" + c.OldTree,
		"PULLGATE_CHANGED_FILES=" + c.Changed,
		"PULLGATE_FAILED_SHA=" + c.Failed,
		"PULLGATE_ROLLBACK=" + rb,
	}
	if c.Report != "" {
		env = append(env, "PULLGATE_REPORT_FILE="+c.Report)
	}
	if c.Summary != "" {
		env = append(env, "PULLGATE_SUMMARY_FILE="+c.Summary)
	}
	if c.Instances != "" {
		env = append(env, "PULLGATE_INSTANCES_FILE="+c.Instances)
	}
	if c.Config != "" {
		env = append(env, "PULLGATE_CONFIG_FILE="+c.Config)
	}
	if c.ConfigSHA != "" {
		env = append(env, "PULLGATE_CONFIG_SHA256="+c.ConfigSHA)
	}
	if c.Drift {
		env = append(env, "PULLGATE_DRIFT=1")
	}
	if c.Reapply {
		env = append(env, "PULLGATE_REAPPLY=1")
	}
	if c.AfterBoot {
		env = append(env, "PULLGATE_AFTER_BOOT=1")
	}
	return env
}

func (e *Env) runRoot(parent context.Context, what string, argv []string, c cmdEnv) error {
	return e.runRootFor(parent, what, argv, c, e.Cfg.Commands.ApplyTimeout.Duration)
}

// runRootFor runs a command as root for at most limit.
func (e *Env) runRootFor(parent context.Context, what string, argv []string, c cmdEnv, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(parent, limit)
	defer cancel()
	w := e.CmdOut
	if w == nil {
		w = io.Discard
	}
	e.Log.Info("start "+what, "sha", c.SHA, "rollback", c.Rollback)
	err := e.runApplyCommand(ctx, argv, c, w)
	if err != nil && parent.Err() != nil {
		return fmt.Errorf("%s stopped: %w", what, ErrStopped)
	}
	if ctx.Err() != nil && err != nil {
		err = fmt.Errorf("timed out after %s", limit)
	}
	if err != nil {
		e.Log.Warn(what+" failed", "sha", c.SHA, "err", err)
		return fmt.Errorf("%s: %w", what, err)
	}
	e.Log.Info(what+" done", "sha", c.SHA)
	return nil
}

// ErrStopped means pullgate itself was stopped (a signal) during a
// command. The result of an apply is then unknown: in_progress stays, and
// the next start pauses (DESIGN.md section 10).
var ErrStopped = errors.New("pullgate was stopped")

// trees is the per-process directory of trees.
type trees struct {
	dir string
}

// newTrees removes trees that an earlier process left, and makes a new
// directory for this process. The caller holds the lock.
func (e *Env) newTrees() (*trees, error) {
	if err := e.Dir.Ensure(); err != nil {
		return nil, err
	}
	old, _ := filepath.Glob(filepath.Join(e.Dir.Trees(), "*"))
	hidden, _ := filepath.Glob(filepath.Join(e.Dir.Trees(), ".*"))
	for _, p := range append(old, hidden...) {
		if err := gitx.RemoveTree(p); err != nil {
			return nil, fmt.Errorf("remove an old tree %s: %w", p, err)
		}
	}
	d, err := os.MkdirTemp(e.Dir.Trees(), "p-")
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(d, 0o711); err != nil {
		return nil, err
	}
	return &trees{dir: d}, nil
}

func (t *trees) remove() { _ = gitx.RemoveTree(t.dir) }

func (e *Env) gid() int {
	if e.Sandbox.Switch {
		return e.Sandbox.GID
	}
	return -1
}

func (e *Env) limits() gitx.Limits {
	return gitx.Limits{MaxFiles: e.Cfg.Limits.MaxFiles, MaxBytes: e.Cfg.Limits.MaxTreeBytes}
}

// prepared is a SHA with its trees and the list of changed files.
type prepared struct {
	env   cmdEnv
	files []string
	tree  *gitx.Tree
	view  string // the hash of the host's config; only for the config instance
}

// prepare exports sha (and old, if set) into t under the name tag, and
// writes the changed files list.
func (e *Env) prepare(ctx context.Context, t *trees, tag, sha, old string) (*prepared, error) {
	p := &prepared{env: cmdEnv{SHA: sha, OldSHA: old}}
	var err error
	if e.Cfg.Repo.Dir != "" {
		// [repo] dir: the folder is the tree. The new commit must have
		// it; an old commit without it counts as no old tree.
		id, err := e.Git.FolderTree(ctx, sha)
		if err != nil {
			return nil, err
		}
		if id == "" {
			return nil, &gitx.HostileError{Msg: fmt.Sprintf("the commit has no folder %q ([repo] dir)", e.Cfg.Repo.Dir)}
		}
		if old != "" {
			if id, err = e.Git.FolderTree(ctx, old); err != nil {
				return nil, err
			}
			if id == "" {
				old = ""
			}
		}
	}
	p.env.Tree = filepath.Join(t.dir, tag+"-new")
	p.tree, err = e.Git.Export(ctx, sha, p.env.Tree, e.limits(), e.gid())
	if err != nil {
		return nil, err
	}
	if e.Cfg.Limits.RefuseSymlinks && len(p.tree.Symlinks) > 0 {
		return nil, &gitx.HostileError{Msg: fmt.Sprintf("the commit has a symlink out of the tree (%s), and refuse_symlinks is on", p.tree.Symlinks[0].Path)}
	}
	if old != "" {
		p.env.OldTree = filepath.Join(t.dir, tag+"-old")
		if _, err := e.Git.Export(ctx, old, p.env.OldTree, e.limits(), e.gid()); err != nil {
			var h *gitx.HostileError
			if errors.As(err, &h) {
				return nil, &gitx.HostileError{Msg: "in the applied commit " + old[:12] + ", not this one: " + h.Msg}
			}
			return nil, err
		}
	}
	p.files, err = e.Git.ChangedFiles(ctx, old, sha)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	for _, f := range p.files {
		b.WriteString(f)
		b.WriteByte(0)
	}
	p.env.Changed = filepath.Join(t.dir, tag+"-changed")
	if err := os.WriteFile(p.env.Changed, []byte(b.String()), 0o444); err != nil { //nolint:gosec // read-only list for the commands
		return nil, err
	}
	if e.Cfg.Instances != nil {
		if p.env.Instances, err = e.writeView(t, tag); err != nil {
			return nil, err
		}
	}
	if e.Cfg.Config != nil {
		if p.env.Config, p.view, err = e.writeConfigView(t, tag); err != nil {
			return nil, fmt.Errorf("the config of this host cannot be compared with the commit: %w", err)
		}
	}
	return p, nil
}

// capBuf keeps the first MaxCmdOutput bytes of the output of a command.
type capBuf struct {
	b     bytes.Buffer
	extra int // room for what is not output of the command (StartMark)
	cut   bool
}

func (c *capBuf) Write(p []byte) (int, error) {
	if room := MaxCmdOutput + c.extra - c.b.Len(); room > 0 {
		if len(p) > room {
			c.b.Write(p[:room])
			c.cut = true
		} else {
			c.b.Write(p)
		}
	} else {
		c.cut = true
	}
	return len(p), nil
}
