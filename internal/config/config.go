// Package config reads the instance config (/etc/pullgate/NAME.toml) and the
// listener config, and checks the files they name (DESIGN.md sections 4, 5
// and 13). Nothing here is ever read from the repo (rule 1).
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/config/internal/onoff"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/passkey"
)

// Modes and failure modes.
const (
	ModeAsk  = "ask"
	ModeAuto = "auto"
	ModeOff  = "off"

	OnFailureRollback = "rollback"
	OnFailurePause    = "pause"
)

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// userRE is a user name: what useradd accepts, and nothing a shell or an
// option could read.
var userRE = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// ValidName reports whether s is a valid instance name.
func ValidName(s string) bool { return nameRE.MatchString(s) }

// Duration is a time.Duration written as "12h" in TOML.
type Duration struct{ time.Duration }

// UnmarshalText reads a duration such as "5m" or "12h".
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// Repo is the [repo] section.
type Repo struct {
	URL        string `toml:"url"`
	Branch     string `toml:"branch"`
	DeployKey  string `toml:"deploy_key"`
	KnownHosts string `toml:"known_hosts"`
	// Dir is a folder of the repo that is the whole tree of the
	// instance; empty means the whole repo (DESIGN.md section 5).
	Dir string `toml:"dir"`
}

// MaxDriftTimeout is the longest drift_timeout: below the 30 minutes of
// TimeoutStartSec in pullgate-drift@.service (DESIGN.md section 25).
const MaxDriftTimeout = 25 * time.Minute

// Commands is the [commands] section.
type Commands struct {
	Check   []string `toml:"check"`
	Summary []string `toml:"summary"`
	Apply   []string `toml:"apply"`
	Health  []string `toml:"health"`
	// SummaryRequired: a failed summary sends no question, and the run
	// fails as a failed check (DESIGN.md section 7). Without it, the
	// question says that the summary failed.
	SummaryRequired bool     `toml:"summary_required"`
	CheckUser       string   `toml:"check_user"`
	CheckTimeout    Duration `toml:"check_timeout"`
	ApplyTimeout    Duration `toml:"apply_timeout"`
	// CheckSandbox is the sandbox of check and summary (DESIGN.md
	// section 11): "" or "default" is the sandbox of the run unit,
	// "systemd" is a transient systemd unit for each command. The three
	// keys below are only for "systemd". They are kept as written (nil:
	// not set), so a rewrite of the config does not add them.
	CheckSandbox string `toml:"check_sandbox"`
	CheckNetwork *bool  `toml:"check_network"`
	CheckMemory  string `toml:"check_memory"`
	CheckTasks   *int   `toml:"check_tasks"`
	// The values that the "systemd" sandbox uses, with the defaults; set
	// by Load.
	SandboxNetwork    bool   `toml:"-"`
	SandboxMemory     int64  `toml:"-"` // bytes
	SandboxMemoryText string `toml:"-"` // as written, like "1G"
	SandboxTasks      int    `toml:"-"`
	// Drift runs as root on a fresh tree of the applied commit, and says
	// whether the host still matches it (DESIGN.md section 25). Optional.
	Drift        []string `toml:"drift"`
	DriftTimeout Duration `toml:"drift_timeout"`
	// Reboot turns on "an apply that ends with a reboot" (DESIGN.md
	// section 10): with it, apply may exit 10, "staged; a reboot finishes
	// it". Root then runs this command, and health runs after the boot,
	// for at most BootTimeout. Optional; Linux only.
	Reboot      []string `toml:"reboot"`
	BootTimeout Duration `toml:"boot_timeout"`
}

// DefaultBootTimeout is the default boot_timeout.
const DefaultBootTimeout = 30 * time.Minute

// The kinds of check_sandbox.
const (
	SandboxDefault = "default"
	SandboxSystemd = "systemd"
)

// The defaults and limits of the "systemd" sandbox.
const (
	DefaultCheckMemory = "1G"
	DefaultCheckTasks  = 256
	MinCheckMemory     = 32 << 20
	MaxCheckMemory     = 64 << 30
	MinCheckTasks      = 8
	MaxCheckTasks      = 65536
)

// Systemd reports whether check and summary run in transient systemd
// units (check_sandbox = "systemd").
func (c *Commands) Systemd() bool { return c.CheckSandbox == SandboxSystemd }

// ParseMemory reads a size like "512M", "1G" or "1T" (powers of 1024).
// Only M, G and T: a size in K or bytes may not be a whole number of
// pages, and the unit checks the limit that the kernel set.
func ParseMemory(s string) (int64, bool) {
	if len(s) < 2 || len(s) > 20 {
		return 0, false
	}
	var mult int64
	switch s[len(s)-1] {
	case 'M':
		mult = 1 << 20
	case 'G':
		mult = 1 << 30
	case 'T':
		mult = 1 << 40
	default:
		return 0, false
	}
	var n int64
	for _, r := range s[:len(s)-1] {
		if r < '0' || r > '9' {
			return 0, false
		}
		n = n*10 + int64(r-'0')
		if n > MaxCheckMemory/mult {
			return 0, false
		}
	}
	return n * mult, true
}

func (c *Instance) validateSandbox() error {
	k := &c.Commands
	switch k.CheckSandbox {
	case "", SandboxDefault:
		if k.CheckNetwork != nil || k.CheckMemory != "" || k.CheckTasks != nil {
			return c.errf("[commands]", "check_network, check_memory and check_tasks work only with check_sandbox = \"systemd\". Fix: set check_sandbox = \"systemd\", or remove these keys")
		}
		return nil
	case SandboxSystemd:
	default:
		return c.errf("[commands] check_sandbox", "%q is not a sandbox. Fix: use \"default\" or \"systemd\"", k.CheckSandbox)
	}
	for key, argv := range map[string][]string{"check": k.Check, "summary": k.Summary} {
		for _, a := range argv {
			if strings.Contains(argv[0], "=") {
				return c.errf("[commands] "+key, "the program path holds a =, which env in the transient unit of check_sandbox = \"systemd\" would read as a variable. Fix: move the program to a path without =")
			}
			if strings.Contains(a, "$") {
				return c.errf("[commands] "+key, "an argument holds a $, which systemd would expand in the transient unit of check_sandbox = \"systemd\", so it would mean something else than in the default sandbox. Fix: remove the $ from the argument, or use check_sandbox = \"default\"")
			}
		}
	}
	k.SandboxNetwork = k.CheckNetwork != nil && *k.CheckNetwork
	k.SandboxMemoryText = k.CheckMemory
	if k.SandboxMemoryText == "" {
		k.SandboxMemoryText = DefaultCheckMemory
	}
	n, ok := ParseMemory(k.SandboxMemoryText)
	if !ok || n < MinCheckMemory || n > MaxCheckMemory {
		return c.errf("[commands] check_memory", "%q is not a size from 32M to 64G. Fix: use a size in M, G or T, like \"512M\" or \"1G\"", k.SandboxMemoryText)
	}
	k.SandboxMemory = n
	k.SandboxTasks = DefaultCheckTasks
	if k.CheckTasks != nil {
		k.SandboxTasks = *k.CheckTasks
	}
	if k.SandboxTasks < MinCheckTasks || k.SandboxTasks > MaxCheckTasks {
		return c.errf("[commands] check_tasks", "%d is not from %d to %d. Fix: use a number like 256", k.SandboxTasks, MinCheckTasks, MaxCheckTasks)
	}
	return nil
}

// Watch is the [watch] section.
type Watch struct {
	Paths []string `toml:"paths"`
}

// Limits is the [limits] section.
type Limits struct {
	QuestionsPerDay int      `toml:"questions_per_day"`
	ApprovalTTL     Duration `toml:"approval_ttl"`
	MaxFailedTries  int      `toml:"max_failed_tries"`
	MaxFiles        int      `toml:"max_files"`
	MaxTreeBytes    int64    `toml:"max_tree_bytes"`
	AllowOlder      bool     `toml:"allow_older"`
	RefuseSymlinks  bool     `toml:"refuse_symlinks"`
	// Settle is how long the tip must stay the same before it is checked
	// and asked (DESIGN.md section 7). 0 asks at once.
	Settle Duration `toml:"settle"`
	// ReaskAfter asks a skipped or expired tip once more when its mark is
	// this old (DESIGN.md section 7). 0 never asks again.
	ReaskAfter Duration `toml:"reask_after"`
	// DriftNoticesPerDay is the most drift notices in 24 hours
	// (DESIGN.md section 25).
	DriftNoticesPerDay int `toml:"drift_notices_per_day"`
}

// Drift is the [drift] section: what a drift notice offers.
type Drift struct {
	// Reapply is ReapplyOff (the default: the notice only reports) or
	// ReapplyAsk (the notice has the button "Apply the same commit
	// again", which makes root ask the normal question).
	Reapply string `toml:"reapply"`
}

// The values of [drift] reapply.
const (
	ReapplyOff = "off"
	ReapplyAsk = "ask"
)

// ListenerUser is the [listener] section of an instance.
type ListenerUser struct {
	User string `toml:"user"`
}

// Instance is one instance config.
type Instance struct {
	Name string `toml:"-"`
	Path string `toml:"-"`
	// SHA256 is the hash of the file that Load read, in hex; "" when the
	// config did not come from Load.
	SHA256    string       `toml:"-"`
	Mode      string       `toml:"mode"`
	OnFailure string       `toml:"on_failure"`
	Host      string       `toml:"host"`
	Repo      Repo         `toml:"repo"`
	Commands  Commands     `toml:"commands"`
	Watch     Watch        `toml:"watch"`
	Limits    Limits       `toml:"limits"`
	Listener  ListenerUser `toml:"listener"`
	// Drift is the [drift] section (DESIGN.md section 25).
	Drift Drift `toml:"drift"`
	// GitHub is the optional [github] block: the deployment reports
	// (DESIGN.md section 22). nil: no GitHub code runs.
	GitHub *GitHub `toml:"github"`
	// Promotion is the optional [promotion] block: ask only for a commit
	// that has had success in another environment
	// (DESIGN.md section 26). nil: no promotion rule. It needs a sink that
	// answers promotion.
	Promotion *Promotion `toml:"promotion"`
	// Instances is the optional [instances] block: this instance is a
	// manager, which adds instances from its folder of the host repo
	// (DESIGN.md section 23). nil: an ordinary instance.
	Instances *Instances `toml:"instances"`
	// Config is the optional [config] block: this instance changes the
	// config of the host itself, from a folder of the host repo (DESIGN.md
	// section 38). nil: an ordinary instance.
	Config *HostConfig `toml:"config"`
	// Sinks are the optional [[sink]] blocks: the plugins that get the
	// lifecycle events of this instance (DESIGN.md section 28).
	Sinks []Sink `toml:"sink"`
	// Approvers is the optional subset of the [[approver]] names of
	// listener.toml who may approve this instance (DESIGN.md section 30).
	// nil: every approver. An empty list is an error.
	Approvers *[]string `toml:"approvers"`
	// ApprovalLevel is "chat" (the default) or "signed".
	ApprovalLevel string `toml:"approval_level"`
}

// Sink is one [[sink]] block: one plugin of the catalog that gets the
// events of this instance, with its settings.
type Sink struct {
	// Name is the local name: the folder of its queue, and its name in
	// pullgate status. It has the rules of an instance name.
	Name string `toml:"name"`
	// Plugin is the full ID of a sink in /etc/pullgate/plugins.toml.
	Plugin string `toml:"plugin"`
	// SecretFile is optional: a file that only the sink's user can read.
	// Root never reads it; the plugin does.
	SecretFile string `toml:"secret_file,omitempty"`
	// Settings go to the plugin as they are, as JSON.
	Settings map[string]any `toml:"settings,omitempty"`
	// Summary adds the summary of an apply (its counts and the names of its
	// steps) to the events of this sink. Off by default: everyone who reads
	// what the sink posts reads it (DESIGN.md section 28).
	Summary bool `toml:"summary,omitempty"`
	// Legacy marks the sink that an old [github] block maps to.
	Legacy bool `toml:"-"`
}

// MaxSinks is the most sinks of one instance.
const MaxSinks = 8

// MaxSinkSettings is the largest settings of one sink, as JSON.
const MaxSinkSettings = 4096

// Instances is the [instances] block of a manager instance. Only root's
// config holds it: the host repo cannot change what may be added.
type Instances struct {
	// GH is the gh that checks the attestation of a recipe; "" (or
	// OldManagerGH) is the rule of the host: its gh when it passes, else
	// the pinned gh that install.sh keeps.
	GH string `toml:"gh,omitempty"`
	// Allow lists the projects whose recipes the manager may add.
	Allow []Allow `toml:"allow"`
	// TestServer allows recipe URLs on http://127.0.0.1:PORT: only for
	// tests with a fake release server.
	TestServer bool `toml:"test_server,omitempty"`
}

// HostConfig is the [config] block of the config instance: what a commit
// may do that weakens the gate. Only root changes it.
type HostConfig struct {
	// AllowAuto names the instances that a commit may set to
	// mode = "auto", or point at another repo while they are in it.
	AllowAuto []string `toml:"allow_auto"`
	// AllowEmptyWatch names those whose [watch] paths a commit may empty.
	AllowEmptyWatch []string `toml:"allow_empty_watch"`
	// AllowHostCheckOff lets a commit turn [host_check] or its heartbeat
	// off.
	AllowHostCheckOff bool `toml:"allow_host_check_off"`
}

// HostConfigCommand is the subcommand of pullgate that the config instance
// runs: pullgate host-config check|summary|apply|health.
const HostConfigCommand = "host-config"

// HostConfigOff is an error while the config instance is switched off (package
// onoff). Everything that takes [config], or runs a command of the config
// instance, asks it first.
func HostConfigOff() error {
	if onoff.ConfigInstance {
		return nil
	}
	return errors.New("the config instance ([config] in NAME.toml) is not in this version of pullgate, so no commit changes the config of this host. Fix: remove the [config] block (and the whole instance, when it was only for this), and change the config by hand as root, or on Linux with pullgate bootstrap")
}

// validateHostConfig: a config instance has no way to change the gate
// without a tap on a question that shows everything.
func (c *Instance) validateHostConfig() error {
	h := c.Config
	if h == nil {
		return nil
	}
	const what = "the config instance ([config], DESIGN.md section 38)"
	cmd := &c.Commands
	for k, argv := range map[string][]string{"check": cmd.Check, "summary": cmd.Summary, "apply": cmd.Apply, "health": cmd.Health} {
		if len(argv) != 3 || argv[1] != HostConfigCommand || argv[2] != k {
			return c.errf("[commands] "+k, "%s runs only pullgate's own commands. Fix: set %s = [\"/usr/local/bin/pullgate\", \"%s\", \"%s\"]", what, k, HostConfigCommand, k)
		}
		if argv[0] != cmd.Apply[0] {
			return c.errf("[commands] "+k, "the four commands of %s must be one program. Fix: use /usr/local/bin/pullgate in each", what)
		}
	}
	switch {
	case c.Mode != ModeAsk && c.Mode != ModeOff:
		return c.errf("mode", "%s always asks. Fix: set mode = \"ask\"", what)
	case c.OnFailure != OnFailurePause:
		return c.errf("on_failure", "%s puts the old files back itself. Fix: set on_failure = \"pause\"", what)
	case c.Repo.Dir == "":
		return c.errf("[repo] dir", "%s needs the folder with listener.toml. Fix: set dir = \"pullgate\"", what)
	case !cmd.SummaryRequired:
		return c.errf("[commands] summary_required", "%s shows its changes in the summary. Fix: set summary_required = true", what)
	case len(cmd.Drift) > 0 || len(cmd.Reboot) > 0:
		return c.errf("[commands]", "%s has no drift and no reboot command. Fix: remove them", what)
	case c.Instances != nil:
		return c.errf("[instances]", "%s cannot be a manager too. Fix: use two instances", what)
	case c.Promotion != nil:
		return c.errf("[promotion]", "%s does not wait for another host. Fix: remove it", what)
	case c.Limits.AllowOlder:
		return c.errf("[limits] allow_older", "%s goes only forward. Fix: remove it", what)
	}
	for k, l := range map[string][]string{"allow_auto": h.AllowAuto, "allow_empty_watch": h.AllowEmptyWatch} {
		for _, n := range l {
			if !ValidName(n) || n == c.Name {
				return c.errf("[config] "+k, "%q is not the name of another instance. Fix: name the instances that a commit may change so", n)
			}
		}
	}
	return nil
}

// Allow is one project whose recipes a manager may add.
type Allow struct {
	Repo           string `toml:"repo" json:"repo"`                       // OWNER/REPO: the project, and the GitHub repository of its build
	SignerWorkflow string `toml:"signer_workflow" json:"signer_workflow"` // the workflow that signs its releases
	MinVersion     string `toml:"min_version,omitempty" json:"min_version,omitempty"`
	// Source is the release source of its recipes (DESIGN.md section
	// 31): a plugin ID of the catalog; "" is source-github. Base is the
	// base URL of that source; "" is https://github.com.
	Source string `toml:"source,omitempty" json:"source,omitempty"`
	Base   string `toml:"base,omitempty" json:"base,omitempty"`
}

// The release source of a recipe when an allow entry names none.
const (
	DefaultSource     = "code6x.pullgate/source-github"
	DefaultSourceBase = "https://github.com"
)

// SourceID is the release source of the entry.
func (a Allow) SourceID() string {
	if a.Source == "" {
		return DefaultSource
	}
	return a.Source
}

// SourceBase is the base URL of the entry's release source.
func (a Allow) SourceBase() string {
	if a.Base == "" {
		return DefaultSourceBase
	}
	return a.Base
}

var (
	sourceIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}/[a-z0-9][a-z0-9-]{0,62}$`)
	basePartRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]{0,99}$`)
)

// ValidSourceBase reports whether b is the base URL of a release source:
// https with a host, an optional port and path, and no user, query,
// fragment or trailing /; or http://127.0.0.1:PORT[/PATH] (a test
// server). It is the check of source.CheckBase, without network.
func ValidSourceBase(b string) bool {
	u, err := url.Parse(b)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		strings.ContainsAny(b, "# \t\r\n\\@") || strings.HasSuffix(b, "/") || u.Opaque != "" {
		return false
	}
	if u.Path != "" {
		for _, s := range strings.Split(strings.TrimPrefix(u.Path, "/"), "/") {
			if !basePartRE.MatchString(s) {
				return false
			}
		}
	}
	return u.Scheme == "https" || (u.Scheme == "http" && u.Hostname() == "127.0.0.1" && u.Port() != "")
}

// testBase reports whether b is the base of a test server.
func testBase(b string) bool {
	u, err := url.Parse(b)
	return err == nil && u.Scheme == "http"
}

// DefaultSignerWorkflow is the workflow that signs a recipe release when
// an allow entry names none.
const DefaultSignerWorkflow = ".github/workflows/release.yml"

// OldManagerGH is the gh that bootstrap --manager wrote into
// [instances] gh before pullgate kept its pinned gh. It is read as no gh:
// the rule of the host (DESIGN.md section 19), which uses this gh when it
// passes, and the kept pinned gh when it is missing or too old.
const OldManagerGH = "/usr/bin/gh"

var (
	slugPartRE = regexp.MustCompile(`^[A-Za-z0-9_+-][A-Za-z0-9_.+-]*$`)
	workflowRE = regexp.MustCompile(`^\.github/workflows/[A-Za-z0-9_-][A-Za-z0-9_.-]*\.ya?ml$`)
	minVersRE  = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,8})\.(?:0|[1-9][0-9]{0,8})\.(?:0|[1-9][0-9]{0,8})$`)
)

// ValidSlug reports whether s is OWNER/REPO as a recipe URL has it.
func ValidSlug(s string) bool {
	o, r, ok := strings.Cut(s, "/")
	return ok && slugPartRE.MatchString(o) && slugPartRE.MatchString(r)
}

func (c *Instance) validateInstances() error {
	m := c.Instances
	if m == nil {
		return nil
	}
	if m.GH == OldManagerGH {
		m.GH = ""
	}
	if m.GH != "" && (!filepath.IsAbs(m.GH) || filepath.Clean(m.GH) != m.GH) {
		return c.errf("[instances] gh", "%q is not a clean absolute path. Fix: give the path of gh 2.93.0 or newer, or remove the key: then the manager uses the host's gh, else the pinned gh that install.sh keeps", m.GH)
	}
	if c.Repo.Dir == "" {
		return c.errf("[repo] dir", "a manager instance ([instances]) needs its own folder of the host repo. Fix: set dir = \"%s\", the folder with instances.toml", c.Name)
	}
	seen := map[string]bool{}
	for i := range m.Allow {
		a := &m.Allow[i]
		if a.SignerWorkflow == "" {
			a.SignerWorkflow = DefaultSignerWorkflow
		}
		switch {
		case !ValidSlug(a.Repo):
			return c.errf("[instances] allow", "repo %q is not OWNER/REPO. Fix: write it like \"example-org/example-recipe\"", a.Repo)
		case seen[a.Repo]:
			return c.errf("[instances] allow", "repo %q is listed twice. Fix: keep one entry for it", a.Repo)
		case !workflowRE.MatchString(a.SignerWorkflow):
			return c.errf("[instances] allow", "signer_workflow %q of %s is not a workflow file. Fix: give .github/workflows/NAME.yml", a.SignerWorkflow, a.Repo)
		case a.MinVersion != "" && !minVersRE.MatchString(a.MinVersion):
			return c.errf("[instances] allow", "min_version %q of %s is not a version X.Y.Z. Fix: write it like \"1.2.0\", or leave it out", a.MinVersion, a.Repo)
		case a.Source != "" && !sourceIDRE.MatchString(a.Source):
			return c.errf("[instances] allow", "source %q of %s is not a plugin ID. Fix: give OWNER.PROJECT/NAME of a release source in /etc/pullgate/plugins.toml, or leave it out for source-github", a.Source, a.Repo)
		case a.Base != "" && (!ValidSourceBase(a.Base) || (testBase(a.Base) && !m.TestServer)):
			return c.errf("[instances] allow", "base of %s is not https://HOST[/PATH] (no user, query or trailing /; http://127.0.0.1:PORT only with test_server = true); it is not shown, as it may hold a password. Fix: give the base URL of the release source, or leave it out for https://github.com", a.Repo)
		case a.SourceID() == DefaultSource && a.Base != "" && a.Base != DefaultSourceBase && !testBase(a.Base):
			return c.errf("[instances] allow", "%s uses source-github, which serves only https://github.com (and a test server), with another base. Fix: name the release source of that base in source, or leave base out", a.Repo)
		}
		seen[a.Repo] = true
	}
	return nil
}

// GitHub is the [github] block of an instance.
type GitHub struct {
	Repository  string `toml:"repository"`
	Environment string `toml:"environment"`
	TokenFile   string `toml:"token_file"`
	// APIURL is "" when the key is not set: API() gives the default. So
	// a recipe rewrite keeps the block as the owner wrote it.
	APIURL string `toml:"api_url,omitempty"`
}

// Promotion is the [promotion] block of an instance (DESIGN.md section
// 26).
type Promotion struct {
	// From is the environment where a commit must have had success first.
	// For sink-github it is a GitHub deployments environment of the repo of
	// the sink.
	From string `toml:"from"`
	// Sink is the name of the [[sink]] that answers the promotion rule
	// (its plugin has the promotion operation). "" is the one sink of
	// sink-github (a [[sink]], or the old [github] block), else the one
	// sink that is not sink-http.
	Sink string `toml:"sink,omitempty"`
	// MinAgeText is min_age as the owner wrote it ("" when not set), so a
	// recipe rewrite keeps the block as it is. MinAge is its value.
	MinAgeText string        `toml:"min_age,omitempty"`
	MinAge     time.Duration `toml:"-"`
}

// MaxPromotionAge is the longest [promotion] min_age. The limit keeps a
// typo from making a wait of years.
const MaxPromotionAge = 720 * time.Hour

func (c *Instance) validatePromotion() error {
	p := c.Promotion
	if p == nil {
		return nil
	}
	switch {
	case p.From == "":
		return c.errf("[promotion] from", "it is missing. Fix: set the environment of the host that applies a commit first (for sink-github its GitHub deployments environment), like \"test-host\"")
	case !ValidName(p.From):
		return c.errf("[promotion] from", "%q is not a valid name. Fix: use [a-z0-9][a-z0-9-]{0,31}, the environment of another host", p.From)
	}
	s, err := c.promotionSink()
	if err != nil {
		return err
	}
	// The settings of sink-github name this instance's environment;
	// another plugin's settings mean what that plugin says.
	if env, _ := s.Settings["environment"].(string); s.Plugin == LegacyGitHubPlugin && env != "" && p.From == env {
		return c.errf("[promotion] from", "%q is the environment of this instance (the settings of sink %s). Fix: set the environment of the host that applies a commit first", p.From, s.Name)
	}
	p.MinAge = 0
	if p.MinAgeText != "" {
		d, err := time.ParseDuration(p.MinAgeText)
		if err != nil || d < 0 || d > MaxPromotionAge {
			return c.errf("[promotion] min_age", "%q is not a time from 0s to 720h. Fix: use a time like \"0s\" or \"24h\", or remove the key (default 0s)", p.MinAgeText)
		}
		p.MinAge = d
	}
	return nil
}

// PromotionSink is the [[sink]] that answers the promotion rule, or nil
// without [promotion]. validate has checked that it exists.
func (c *Instance) PromotionSink() *Sink {
	if c.Promotion == nil {
		return nil
	}
	s, err := c.promotionSink()
	if err != nil {
		return nil
	}
	return s
}

func (c *Instance) promotionSink() (*Sink, error) {
	p := c.Promotion
	if p.Sink != "" {
		for i := range c.Sinks {
			if c.Sinks[i].Name == p.Sink {
				return &c.Sinks[i], nil
			}
		}
		return nil, c.errf("[promotion] sink", "%q is not the name of a [[sink]]. Fix: name the [[sink]] whose plugin answers promotion, like the sink of %s", p.Sink, LegacyGitHubPlugin)
	}
	// Without sink: the one sink of sink-github, also next to other sinks.
	// With none of it, the one sink that may answer: sink-http is known not
	// to, another plugin is only asked at the call (no answer is a wait).
	var github, others []*Sink
	for i := range c.Sinks {
		switch c.Sinks[i].Plugin {
		case LegacyGitHubPlugin:
			github = append(github, &c.Sinks[i])
		case HTTPSinkPlugin:
		default:
			others = append(others, &c.Sinks[i])
		}
	}
	switch {
	case len(github) > 1:
		return nil, c.errf("[promotion] sink", "it is not set, and there are two sinks of %s (%s and %s). Fix: set sink to the name of the one whose repository and token the rule reads", LegacyGitHubPlugin, github[0].Name, github[1].Name)
	case len(github) == 1:
		return github[0], nil
	case len(others) > 1:
		names := make([]string, len(others))
		for i, s := range others {
			names[i] = s.Name
		}
		return nil, c.errf("[promotion] sink", "it is not set, and more than one [[sink]] may answer promotion (%s). Fix: set sink to the name of the one whose plugin answers promotion", strings.Join(names, ", "))
	case len(others) == 1:
		return others[0], nil
	}
	return nil, c.errf("[promotion]", "it needs a [[sink]] whose plugin answers promotion, for example %s (or the old [github] block). Fix: add that [[sink]], or remove [promotion]", LegacyGitHubPlugin)
}

// DefaultGitHubAPI is the GitHub API that [github] api_url defaults to.
const DefaultGitHubAPI = "https://api.github.com"

// API is the URL of the GitHub API, without a slash at the end.
func (g *GitHub) API() string {
	if g.APIURL == "" {
		return DefaultGitHubAPI
	}
	return strings.TrimSuffix(g.APIURL, "/")
}

var ghRepoRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}$`)

// DeployKeyURL is the page "Add deploy key" of a repo on github.com, or
// "" for another url.
func DeployKeyURL(raw string) string {
	r := GitHubRepoOf(raw)
	if !ValidSlug(r) {
		return ""
	}
	return "https://github.com/" + r + "/settings/keys/new"
}

// GitHubRepoOf returns "owner/repo" of a git url on github.com, or "" for
// a url that is not on GitHub. It knows git@github.com:owner/repo,
// ssh://git@github.com/owner/repo, ssh://git@ssh.github.com:443/owner/repo
// and https://github.com/owner/repo, each with or without ".git".
func GitHubRepoOf(raw string) string {
	var path string
	if rest, ok := strings.CutPrefix(raw, "git@"); ok && !strings.Contains(raw, "://") {
		host, p, ok := strings.Cut(rest, ":")
		if !ok || !strings.EqualFold(host, "github.com") {
			return ""
		}
		path = p
	} else {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		h := strings.ToLower(u.Hostname())
		switch {
		case (u.Scheme == "ssh" || u.Scheme == "https") && h == "github.com":
		case u.Scheme == "ssh" && h == "ssh.github.com":
		default:
			return ""
		}
		path = u.Path
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	return path
}

func (c *Instance) validateGitHub() error {
	g := c.GitHub
	if g == nil {
		return nil
	}
	switch {
	case g.Repository == "":
		return c.errf("[github] repository", "it is missing. Fix: set the config repo, like \"owner/config-repo\"")
	case !ghRepoRE.MatchString(g.Repository) || strings.HasSuffix(g.Repository, ".git") || strings.Trim(g.Repository[strings.Index(g.Repository, "/")+1:], ".") == "":
		return c.errf("[github] repository", "%q is not OWNER/REPO. Fix: write it like \"owner/config-repo\", without .git", g.Repository)
	case g.Environment == "":
		return c.errf("[github] environment", "it is missing. Fix: set one environment name for each host, like \"example-host\"")
	case !ValidName(g.Environment):
		return c.errf("[github] environment", "%q is not a valid name. Fix: use [a-z0-9][a-z0-9-]{0,31}, one name for each host", g.Environment)
	case g.TokenFile == "":
		return c.errf("[github] token_file", "it is missing. Fix: set the path of the token file, like \"/etc/pullgate/%s.github-token\"", c.Name)
	case !filepath.IsAbs(g.TokenFile) || filepath.Clean(g.TokenFile) != g.TokenFile:
		return c.errf("[github] token_file", NotASecretPath+". Fix: use a path like \"/etc/pullgate/%s.github-token\"", c.Name)
	}
	if err := CheckAPIURL(g.API(), DefaultGitHubAPI); err != nil {
		return c.errf("[github] api_url", "%v", err)
	}
	if r := GitHubRepoOf(c.Repo.URL); r != "" && !strings.EqualFold(r, g.Repository) {
		return c.errf("[github] repository", "%q is not the repo of [repo] url (%s). Fix: set repository to the repo that pullgate fetches", g.Repository, r)
	}
	return nil
}

// MaxTTL is the longest approval_ttl.
const MaxTTL = 7 * 24 * time.Hour

func (c *Instance) defaults() {
	if c.Mode == "" {
		c.Mode = ModeAsk
	}
	if c.OnFailure == "" {
		c.OnFailure = OnFailurePause // the safe choice (issue #1)
	}
	if c.Host == "" {
		c.Host, _ = os.Hostname()
		if len(c.Host) > 64 {
			c.Host = c.Host[:64] // the most that validate allows
		}
	}
	if c.Repo.Branch == "" {
		c.Repo.Branch = "main"
	}
	if c.Commands.CheckUser == "" {
		c.Commands.CheckUser = DefaultCheckUser
	}
	if c.Commands.CheckTimeout.Duration == 0 {
		c.Commands.CheckTimeout.Duration = 5 * time.Minute
	}
	if c.Commands.ApplyTimeout.Duration == 0 {
		c.Commands.ApplyTimeout.Duration = 30 * time.Minute
	}
	if c.Drift.Reapply == "" {
		c.Drift.Reapply = ReapplyOff
	}
	if c.Commands.BootTimeout.Duration == 0 {
		c.Commands.BootTimeout.Duration = DefaultBootTimeout
	}
	if c.Commands.DriftTimeout.Duration == 0 {
		c.Commands.DriftTimeout.Duration = 15 * time.Minute
	}
	if c.Limits.DriftNoticesPerDay == 0 {
		c.Limits.DriftNoticesPerDay = 3
	}
	if c.Limits.QuestionsPerDay == 0 {
		c.Limits.QuestionsPerDay = 10
	}
	if c.Limits.ApprovalTTL.Duration == 0 {
		c.Limits.ApprovalTTL.Duration = 12 * time.Hour
	}
	if c.Limits.MaxFailedTries == 0 {
		c.Limits.MaxFailedTries = 1
	}
	if c.Limits.MaxFiles == 0 {
		c.Limits.MaxFiles = 100000
	}
	if c.Limits.MaxTreeBytes == 0 {
		c.Limits.MaxTreeBytes = 1 << 30
	}
	if c.Listener.User == "" {
		c.Listener.User = DefaultListenerUser
	}
}

func (c *Instance) errf(key, format string, a ...any) error {
	return fmt.Errorf("%s: %s: %s", c.Path, key, fmt.Sprintf(format, a...))
}

func (c *Instance) validate() error {
	switch c.Mode {
	case ModeAsk, ModeAuto, ModeOff:
	default:
		return c.errf("mode", "%q is not a mode. Fix: use \"ask\", \"auto\" or \"off\"", c.Mode)
	}
	switch c.OnFailure {
	case OnFailureRollback, OnFailurePause:
	default:
		return c.errf("on_failure", "%q is not allowed. Fix: use \"rollback\" or \"pause\"", c.OnFailure)
	}
	if strings.ContainsAny(c.Host, "<>&\n\r") || len(c.Host) > 64 {
		return c.errf("host", "the name must be at most 64 characters, without <, >, & or line breaks")
	}
	local, err := gitx.LocalPath(c.Repo.URL)
	if err != nil {
		return c.errf("[repo] url", "%v", err)
	}
	if k := c.Repo.DeployKey; local == "" && k != "" && !filepath.IsAbs(k) {
		// Here and not in CheckGateFiles, so that nothing after Load can
		// show the value. A local repo uses no key: its config still loads,
		// and the few places that name its key check it themselves.
		return c.errf("[repo] deploy_key", NotASecretPath+". Fix: use a path like \"/etc/pullgate/%s.key\"", c.Name)
	}
	if !gitx.ValidBranch(c.Repo.Branch) {
		return c.errf("[repo] branch", "%q is not a plain branch name. Fix: use a name like \"main\"", c.Repo.Branch)
	}
	if c.Repo.Dir != "" {
		if err := gitx.ValidFolder(c.Repo.Dir); err != nil {
			return c.errf("[repo] dir", "%v. Fix: give a folder of the repo, relative to its top, like \"example-app\" or \"apps/example-app\"", err)
		}
	}
	if len(c.Commands.Apply) == 0 {
		return c.errf("[commands] apply", "it is missing. Fix: set apply = [\"/absolute/path\", ...]")
	}
	for key, argv := range map[string][]string{"check": c.Commands.Check, "summary": c.Commands.Summary, "apply": c.Commands.Apply, "health": c.Commands.Health, "drift": c.Commands.Drift, "reboot": c.Commands.Reboot} {
		if len(argv) > 0 && !filepath.IsAbs(argv[0]) {
			return c.errf("[commands] "+key, "the program %q is not an absolute path. Fix: give the full path, like \"/usr/local/bin/x\"", argv[0])
		}
		for _, a := range argv {
			if strings.ContainsRune(a, 0) {
				return c.errf("[commands] "+key, "an argument holds a NUL")
			}
		}
	}
	if c.Commands.SummaryRequired && len(c.Commands.Summary) == 0 {
		return c.errf("[commands] summary_required", "it is true, but there is no summary command. Fix: set summary = [\"/absolute/path\", ...], or remove summary_required")
	}
	if c.Commands.CheckUser == "root" {
		return c.errf("[commands] check_user", "check and summary must never run as root (rule 3). Fix: use an unprivileged user, like \"pullgate-check\"")
	}
	if c.Limits.ApprovalTTL.Duration <= 0 || c.Limits.ApprovalTTL.Duration > MaxTTL {
		return c.errf("[limits] approval_ttl", "must be more than 0 and at most 168h")
	}
	if c.Limits.QuestionsPerDay < 0 || c.Limits.DriftNoticesPerDay < 0 || c.Limits.MaxFailedTries < 0 || c.Limits.MaxFiles < 0 || c.Limits.MaxTreeBytes < 0 {
		return c.errf("[limits]", "a limit is below 0. Fix: use a positive number")
	}
	if c.Limits.Settle.Duration < 0 || c.Limits.Settle.Duration > MaxTTL {
		return c.errf("[limits] settle", "must be at least 0 and at most 168h. Fix: use a time like \"30m\", or \"0\" to ask at once")
	}
	if c.Limits.ReaskAfter.Duration < 0 {
		return c.errf("[limits] reask_after", "is below 0. Fix: use a time like \"24h\", or \"0\" to never ask again")
	}
	if c.Commands.CheckTimeout.Duration < 0 || c.Commands.ApplyTimeout.Duration < 0 || c.Commands.DriftTimeout.Duration < 0 || c.Commands.BootTimeout.Duration < 0 {
		return c.errf("[commands]", "a timeout is below 0")
	}
	if err := c.validateSandbox(); err != nil {
		return err
	}
	switch c.Drift.Reapply {
	case ReapplyOff:
	case ReapplyAsk:
		if len(c.Commands.Drift) == 0 {
			return c.errf("[drift] reapply", "\"ask\" needs a drift command. Fix: set [commands] drift, or set reapply = \"off\"")
		}
	default:
		return c.errf("[drift] reapply", "%q is not allowed. Fix: use \"off\" (the notice only reports) or \"ask\" (the notice has the button \"Apply the same commit again\")", c.Drift.Reapply)
	}
	if c.Commands.DriftTimeout.Duration > MaxDriftTimeout {
		return c.errf("[commands] drift_timeout", "is more than %s: pullgate-drift@.service stops a run after 30 minutes, and an apply waits for the lock of a drift run. Fix: use at most \"25m\"", MaxDriftTimeout)
	}
	for _, p := range c.Watch.Paths {
		if p == "" || strings.HasPrefix(p, "/") {
			return c.errf("[watch] paths", "%q is empty or absolute. Fix: use a path inside the repo, like \"policy/**\"", p)
		}
	}
	if err := c.validateGitHub(); err != nil {
		return err
	}
	if err := c.legacyGitHub(); err != nil {
		return err
	}
	if err := c.validateInstances(); err != nil {
		return err
	}
	if err := c.validateHostConfig(); err != nil {
		return err
	}
	if err := c.validateSinks(); err != nil {
		return err
	}
	if err := c.validatePromotion(); err != nil {
		return err
	}
	if err := c.validateApproval(); err != nil {
		return err
	}
	return validatePlatform(c)
}

func (c *Instance) validateApproval() error {
	if c.Approvers != nil {
		if len(*c.Approvers) == 0 {
			return c.errf("approvers", "the list is empty, so nobody can approve. Fix: name the approvers of listener.toml who may approve, or remove the key for all of them")
		}
		seen := map[string]bool{}
		for _, n := range *c.Approvers {
			if !ValidName(n) {
				return c.errf("approvers", "%q is not an approver name. Fix: use the name of an [[approver]] of listener.toml", n)
			}
			if seen[n] {
				return c.errf("approvers", "%q is listed twice. Fix: list each name once", n)
			}
			seen[n] = true
		}
	}
	switch c.ApprovalLevel {
	case "", LevelChat, LevelSigned:
	default:
		return c.errf("approval_level", "%q is not a level. Fix: use \"chat\" or \"signed\", or remove the key", c.ApprovalLevel)
	}
	return nil
}

// NeedsListener says why the instance needs a listener.toml, as the key
// that needs it, or "". Only a plain instance in auto or off mode needs
// none: it asks nothing, and it uses nothing that reads who approves or
// which users the channels have (DESIGN.md section 13).
func (c *Instance) NeedsListener() string {
	switch {
	case c.Mode != ModeAuto && c.Mode != ModeOff:
		return "mode = " + strconv.Quote(c.Mode)
	case c.Approvers != nil:
		return "approvers"
	case c.ApprovalLevel == LevelSigned:
		return "approval_level = \"signed\""
	case c.Config != nil:
		return "[config]"
	case c.Instances != nil:
		return "[instances]"
	case c.Promotion != nil:
		return "[promotion]"
	case slices.ContainsFunc(c.Sinks, func(s Sink) bool { return s.Legacy }):
		return "[github]"
	case len(c.Sinks) > 0:
		return "[[sink]]"
	case c.Drift.Reapply == ReapplyAsk:
		return "[drift] reapply = \"ask\""
	}
	return ""
}

// NotThere reports whether nothing is at path. A link to nowhere, a folder
// that cannot be read and any other error are not that.
func NotThere(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, fs.ErrNotExist)
}

// NoBot returns nil when the host has no bot and never had one, and the
// instance needs none (NeedsListener). dir is the config folder and state
// the state folder of the host. A host whose listener.toml went away has
// more left: the token, the state of the listener (StateDirectory= of
// pullgate-listen.service) or the record of bootstrap. Nothing may go on
// there without its owner.
func (c *Instance) NoBot(dir, state string) error {
	if why := c.NeedsListener(); why != "" {
		return errors.New("the instance " + c.Name + " needs it for " + why)
	}
	for _, p := range []string{
		filepath.Join(dir, "listener.toml"),
		filepath.Join(dir, "bot-token"),
		filepath.Clean(state) + "-listener",
		filepath.Join(state, "bootstrap-owned.json"),
	} {
		if !NotThere(p) {
			return errors.New(p + " is there, so this host has or had a bot")
		}
	}
	return nil
}

// Load reads the instance config NAME from dir. The file must be owned by
// uid and not writable by others, with safe parent directories.
func Load(dir, name string, uid uint32) (*Instance, error) {
	if !ValidName(name) {
		return nil, fmt.Errorf("%q is not an instance name. Fix: use [a-z0-9][a-z0-9-]{0,31}", name)
	}
	path := filepath.Join(dir, name+".toml")
	if err := checkFile(path, uid, false); err != nil {
		return nil, err
	}
	c := &Instance{Name: name, Path: path}
	b, err := os.ReadFile(path) //nolint:gosec // checked just above
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if err := c.decode(b); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	c.SHA256 = hex.EncodeToString(sum[:])
	c.defaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// Parse checks the text of the instance config NAME, as Load does, but
// not the file: bootstrap checks a config before it writes it. path is
// only for the errors. It also refuses a [watch] pattern that can match no
// path, which Load takes (Watch.Patterns).
func Parse(path, name string, b []byte) (*Instance, error) {
	if !ValidName(name) {
		return nil, fmt.Errorf("%q is not an instance name. Fix: use [a-z0-9][a-z0-9-]{0,31}", name)
	}
	c := &Instance{Name: name, Path: path}
	if err := c.decode(b); err != nil {
		return nil, err
	}
	c.defaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	if err := c.checkNewWatch(); err != nil {
		return nil, err
	}
	return c, nil
}

// decode reads the text of an instance config, for Load and Parse, and
// checks its keys before the defaults, which would hide what the file sets.
func (c *Instance) decode(b []byte) error {
	md, err := decodeBytes(c.Path, b, c)
	if err != nil {
		return err
	}
	if c.Config != nil {
		if err := HostConfigOff(); err != nil {
			return c.errf("[config]", "%v", err)
		}
	}
	return validateKeys(c, md)
}

// CheckGitFiles checks the deploy key and the known hosts file of an ssh
// repo. A local repo needs none, and what its config says there is not used.
func (c *Instance) CheckGitFiles(uid uint32) error {
	if local, _ := gitx.LocalPath(c.Repo.URL); local != "" {
		return nil
	}
	if c.Repo.DeployKey == "" || c.Repo.KnownHosts == "" {
		return c.errf("[repo]", "an ssh url needs deploy_key and known_hosts. Fix: set both")
	}
	for _, f := range []struct {
		key, path, end string
		private        bool
	}{
		{"deploy_key", c.Repo.DeployKey, "key", true},
		{"known_hosts", c.Repo.KnownHosts, "known_hosts", false},
	} {
		// The rule of the fetch, so it stops nothing that works. The error
		// never has the value: an owner may paste the secret itself there.
		if !gitx.SafePath(f.path) {
			return c.errf("[repo] "+f.key, "it is not an absolute path that git can use (the content of the file here is a mistake). Fix: use a path like \"/etc/pullgate/%s.%s\", with no space and no special character", c.Name, f.end)
		}
		if err := checkFile(f.path, uid, f.private); err != nil {
			return c.errf("[repo] "+f.key, "%v", err)
		}
	}
	return nil
}

// CheckGateFiles checks the deploy key, the known hosts file and the
// program of each command (DESIGN.md section 4).
func (c *Instance) CheckGateFiles(uid uint32) error {
	if err := c.CheckGitFiles(uid); err != nil {
		return err
	}
	for key, argv := range map[string][]string{"check": c.Commands.Check, "summary": c.Commands.Summary, "apply": c.Commands.Apply, "health": c.Commands.Health, "drift": c.Commands.Drift, "reboot": c.Commands.Reboot} {
		if len(argv) == 0 {
			continue
		}
		if err := checkProgram(argv[0], uid); err != nil {
			return c.errf("[commands] "+key, "%v", err)
		}
	}
	return nil
}

func decodeFile(path string, v any) error {
	b, err := os.ReadFile(path) //nolint:gosec // the path is checked by the caller
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	_, err = decodeBytes(path, b, v)
	return err
}

func decodeBytes(path string, b []byte, v any) (toml.MetaData, error) {
	md, err := toml.Decode(string(b), v)
	if err != nil {
		return md, fmt.Errorf("%s: %w. Fix: correct the TOML (a text needs quotes)", path, TOMLError(err))
	}
	if err := ExactKeys(md); err != nil {
		return md, fmt.Errorf("%s: %w", path, err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		return md, fmt.Errorf("%s: unknown key %q. Fix: remove it, or check its spelling in DESIGN.md section 5", path, und[0].String())
	}
	return md, nil
}

var keyRE = regexp.MustCompile(`^[a-z0-9_]+$`)

// ExactKeys refuses a key that is not written in lower case. The TOML
// decoder matches a key to a field without case, so "Mode" would set
// mode, and could hide from a check that looks for "mode" (a recipe
// template, DESIGN.md section 20). Every key of pullgate is lower case.
func ExactKeys(md toml.MetaData) error {
	for _, k := range md.Keys() {
		for _, part := range k {
			if !keyRE.MatchString(part) {
				return fmt.Errorf("the key %q is not written as pullgate writes its keys (a-z, 0-9 and _). Fix: write it in lower case", k.String())
			}
		}
	}
	return nil
}

// Listener is the listener config.
type Listener struct {
	Path string `toml:"-"`
	// SHA256 is the hash of the file that was read, in hex; "" when the
	// config did not come from a file.
	SHA256    string   `toml:"-"`
	TokenFile string   `toml:"token_file"`
	OwnerID   int64    `toml:"owner_id"`
	ChatID    int64    `toml:"chat_id"`
	Instances []string `toml:"instances"`
	SpoolDir  string   `toml:"spool_dir"`
	StateFile string   `toml:"state_file"`
	APIURL    string   `toml:"api_url"`
	Updates   Updates  `toml:"updates"`
	// Channels and Approvers are the [[channel]] and [[approver]] tables
	// (DESIGN.md section 30). The old keys owner_id, chat_id, api_url
	// and token_file map to one of each (Legacy); then TokenFile,
	// ChatID and APIURL hold the values of the Telegram channel.
	Channels  []Channel  `toml:"channel"`
	Approvers []Approver `toml:"approver"`
	// ApprovalLevel is the floor of every instance: "chat" (default) or
	// "signed".
	ApprovalLevel string `toml:"approval_level"`
	// Signing is the relying party of the passkeys (the level "signed",
	// DESIGN.md section 30): [signing].
	Signing *Signing `toml:"signing"`
	// PrivateChats: the first channel asks each approver in their own
	// private chat with the bot (the setting private_chats = true of
	// channel-telegram), instead of the one chat ChatID. It is not a key
	// of the file: the setting fills it, as ChatID.
	PrivateChats bool `toml:"-"`
	// Passkeys are the enrolled passkeys of the approvers: [[passkey]].
	// pullgate approver add appends them.
	Passkeys []Passkey `toml:"passkey"`
	// creds are the Passkeys, checked: channel -> approver ID -> keys.
	creds map[string]map[string][]passkey.Credential
	// Legacy is set when the file uses the old keys.
	Legacy bool `toml:"-"`
	// HostCheck is the optional [host_check] table: one check of the
	// whole host, after every apply, after a boot and on a timer
	// (DESIGN.md section 32). Only root reads it; the listener only
	// checks its form. nil: no host check.
	HostCheck *HostCheck `toml:"host_check"`
	// Reboot is the optional [reboot] table of /reboot (DESIGN.md
	// section 33): the reboot command and the "reboot needed" notice.
	// Only root reads it. Who may ask is reboot = true of an
	// [[approver]].
	Reboot Reboot `toml:"reboot"`
	// Add is the optional [add] table of pullgate add (DESIGN.md section
	// 34). Only root reads it. Who may send /add is update = true of an
	// [[approver]].
	Add Add `toml:"add"`
}

// Add is the [add] table of the listener config (DESIGN.md section 34).
type Add struct {
	// TestServer allows recipe URLs on http://127.0.0.1:PORT in add
	// requests: only for tests with a fake release server.
	TestServer bool `toml:"test_server"`
	// Telegram is the opt-in (off by default): /add with key = value
	// lines is a request too, from an approver with update = true, for a
	// recipe of a project in TelegramAllow only. Root checks it with the
	// parser and the rules of a request file.
	Telegram bool `toml:"telegram"`
	// TelegramAllow lists the projects whose recipes /add with fields
	// may ask for. It must not be empty when Telegram is on.
	TelegramAllow []AddAllow `toml:"telegram_allow"`
}

// AddAllow is one project of [add] telegram_allow: the GitHub repo of
// the recipe's release and the workflow that must have signed it.
type AddAllow struct {
	Repo           string `toml:"repo"`
	SignerWorkflow string `toml:"signer_workflow"`
}

// MaxAddAllow is the most entries of [add] telegram_allow.
const MaxAddAllow = 32

// ValidSignerWorkflow is true for .github/workflows/NAME.yml (or .yaml).
func ValidSignerWorkflow(s string) bool { return workflowRE.MatchString(s) }

// TelegramAllows reports whether [add] telegram is on and lists the
// project slug (OWNER/REPO) with the signer workflow.
func (a Add) TelegramAllows(slug, workflow string) bool {
	if !a.Telegram {
		return false
	}
	for _, e := range a.TelegramAllow {
		if e.Repo == slug && e.SignerWorkflow == workflow {
			return true
		}
	}
	return false
}

// validate checks [add], and fills the default signer workflow.
func (a *Add) validate(path string) error {
	if len(a.TelegramAllow) > MaxAddAllow {
		return fmt.Errorf("%s: add.telegram_allow: more than %d entries. Fix: list fewer projects", path, MaxAddAllow)
	}
	for i := range a.TelegramAllow {
		e := &a.TelegramAllow[i]
		if e.SignerWorkflow == "" {
			e.SignerWorkflow = DefaultSignerWorkflow
		}
		if !ValidSlug(e.Repo) {
			return fmt.Errorf("%s: add.telegram_allow entry %d: repo %q is not OWNER/REPO of GitHub. Fix: give the repo of the recipe's releases, such as \"example-org/example-recipe\"", path, i+1, e.Repo)
		}
		if !ValidSignerWorkflow(e.SignerWorkflow) {
			return fmt.Errorf("%s: add.telegram_allow entry %d: signer_workflow %q is not a workflow file. Fix: give .github/workflows/NAME.yml, or leave it out for %s", path, i+1, e.SignerWorkflow, DefaultSignerWorkflow)
		}
	}
	if a.Telegram && len(a.TelegramAllow) == 0 {
		return fmt.Errorf("%s: add.telegram = true, but add.telegram_allow is empty, so no /add with fields could pass. Fix: list the projects, such as telegram_allow = [{ repo = \"example-org/example-recipe\" }], or remove telegram", path)
	}
	if a.Telegram && runtime.GOOS == "windows" {
		return fmt.Errorf("%s: add.telegram: /add is not supported on Windows. Fix: remove the [add] table", path)
	}
	return nil
}

// Reboot is the [reboot] table of the listener config (DESIGN.md section
// 33). It lives only in the host config: a commit or a recipe cannot set
// the command, turn on the notice, or let anyone reboot.
type Reboot struct {
	// Command is the reboot command: an argv list, no shell, an absolute
	// program that is a gate file. Default: systemctl reboot.
	Command []string `toml:"command"`
	// Notice: one notice "A reboot is needed" when /run/reboot-required
	// is there, at most once a day, with a button that asks the reboot
	// question. Default false.
	Notice bool `toml:"notice"`
}

// validate checks the form of [reboot]. path is the listener config, for
// the errors.
func (r *Reboot) validate(path string) error {
	if r.Command == nil {
		return nil
	}
	if len(r.Command) == 0 || r.Command[0] == "" {
		return fmt.Errorf("%s: reboot.command: it is empty. Fix: give the reboot command as an argv list, such as [\"/usr/bin/systemctl\", \"reboot\"], or remove the key for that default", path)
	}
	if p := r.Command[0]; !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return fmt.Errorf("%s: reboot.command: %q is not a clean absolute path. Fix: give the full path of the program", path, p)
	}
	for _, a := range r.Command {
		if strings.ContainsRune(a, 0) {
			return fmt.Errorf("%s: reboot.command: an argument has a NUL byte. Fix: remove it", path)
		}
	}
	return nil
}

// HostCheck is the [host_check] table of the listener config (DESIGN.md
// section 32). It lives only in the host config: a commit cannot change
// or turn off the check that watches it (THREAT-MODEL.md T5).
type HostCheck struct {
	// Command is the check: an argv list, no shell, an absolute program
	// that is a gate file (DESIGN.md section 4).
	Command []string `toml:"command"`
	// Timeout of one run; default 2m, at most 25m.
	Timeout Duration `toml:"timeout"`
	// Interval of the timer runs: a duration of 5m to 7 days, or "off"
	// (only after applies and after a boot). Default "1h".
	Interval string `toml:"interval"`
	// NoticesPerDay is the most notices of the timer and boot runs in 24
	// hours; default 3.
	NoticesPerDay int `toml:"notices_per_day"`
	// HeartbeatURLFile is a file of root, mode 0600, with one https URL:
	// it is pinged after a good run while the listener is alive. The URL
	// is a secret.
	HeartbeatURLFile string `toml:"heartbeat_url_file"`
	// HeartbeatFailURLFile is like HeartbeatURLFile, pinged when the
	// heartbeat is not.
	HeartbeatFailURLFile string `toml:"heartbeat_fail_url_file"`

	// Every is Interval as a duration; 0 is "off".
	Every time.Duration `toml:"-"`
}

// The limits of [host_check] (DESIGN.md section 32).
const (
	HostCheckDefaultTimeout  = 2 * time.Minute
	HostCheckMaxTimeout      = 25 * time.Minute
	HostCheckDefaultInterval = "1h"
	HostCheckMinInterval     = 5 * time.Minute
	HostCheckMaxInterval     = 7 * 24 * time.Hour
	HostCheckDefaultNotices  = 3
)

// validate sets the defaults of [host_check] and checks its form. path
// is the listener config, for the errors.
func (h *HostCheck) validate(path string) error {
	fix := func(key, format string, a ...any) error {
		return fmt.Errorf("%s: host_check.%s: %s", path, key, fmt.Sprintf(format, a...))
	}
	if len(h.Command) == 0 || h.Command[0] == "" {
		return fix("command", "it is missing. Fix: give the check as an argv list, such as [\"/usr/local/sbin/host-check\"], or remove the [host_check] table")
	}
	if p := h.Command[0]; !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return fix("command", "%q is not a clean absolute path. Fix: give the full path of the program", p)
	}
	if h.Timeout.Duration == 0 {
		h.Timeout.Duration = HostCheckDefaultTimeout
	}
	if h.Timeout.Duration < time.Second || h.Timeout.Duration > HostCheckMaxTimeout {
		return fix("timeout", "%s is out of range. Fix: use 1s to 25m", h.Timeout.Duration)
	}
	if h.Interval == "" {
		h.Interval = HostCheckDefaultInterval
	}
	if h.Interval == "off" {
		h.Every = 0
	} else {
		d, err := time.ParseDuration(h.Interval)
		if err != nil || d < HostCheckMinInterval || d > HostCheckMaxInterval {
			return fix("interval", "%q is not \"off\" or a duration of 5m to 168h. Fix: use for example \"1h\", or \"off\" for no timer runs", h.Interval)
		}
		h.Every = d
	}
	if h.NoticesPerDay == 0 {
		h.NoticesPerDay = HostCheckDefaultNotices
	}
	if h.NoticesPerDay < 1 || h.NoticesPerDay > 100 {
		return fix("notices_per_day", "%d is out of range. Fix: use 1 to 100", h.NoticesPerDay)
	}
	for key, f := range map[string]string{"heartbeat_url_file": h.HeartbeatURLFile, "heartbeat_fail_url_file": h.HeartbeatFailURLFile} {
		if f != "" && (!filepath.IsAbs(f) || filepath.Clean(f) != f) {
			// No value in the error: an owner may paste the URL itself
			// here, and it is a secret (DESIGN.md section 32).
			return fix(key, "it is not a clean absolute path (a URL here is a mistake: the URL goes into the file). Fix: give the full path of a file of root, mode 0600, such as /etc/pullgate/heartbeat-url")
		}
	}
	if h.HeartbeatFailURLFile != "" && h.HeartbeatURLFile == "" {
		return fix("heartbeat_fail_url_file", "it is set, but heartbeat_url_file is not. Fix: set heartbeat_url_file too, or remove heartbeat_fail_url_file")
	}
	return nil
}

// Updates is the [updates] table of the listener config: the updates of
// pullgate itself (DESIGN.md section 15). Root reads it; the listener
// only checks it.
type Updates struct {
	// Check: a notice for each new release, once a day. Default true.
	Check *bool `toml:"check"`
	// ListenerUser is the user of the listener, who owns the inbox of the
	// updates. Default "pullgate".
	ListenerUser string `toml:"listener_user"`
	// GH is the gh that checks the build attestation, as install.sh --gh.
	// Default: install.sh uses the host's /usr/bin/gh when only root can
	// change it and it is 2.93.0 or newer, else it downloads the pinned gh
	// and checks its SHA-256 (DESIGN.md section 16, step 10).
	GH string `toml:"gh"`
	// TestServer is only for tests: a fake release server on
	// http://127.0.0.1:PORT that source-github asks instead of GitHub
	// (DESIGN.md section 31). Default: none.
	TestServer string `toml:"test_server"`
}

// Notices reports whether the daily notice of new releases is on.
func (u Updates) Notices() bool { return u.Check == nil || *u.Check }

// LoadListenerForUpdate reads the listener config for pullgate update,
// which runs as root. The file must be owned by root (uid) and not
// writable by others. It needs no token.
func LoadListenerForUpdate(path string, uid uint32) (*Listener, error) {
	return loadListener(path, uid, false)
}

// LoadListener reads the listener config. The file must be owned by
// configUID (root) and not writable by others.
func LoadListener(path string, configUID uint32) (*Listener, error) {
	return loadListener(path, configUID, true)
}

func loadListener(path string, configUID uint32, needToken bool) (*Listener, error) {
	if err := checkFile(path, configUID, false); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path) //nolint:gosec // checked just above
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	c, err := parseListener(path, b, needToken)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	c.SHA256 = hex.EncodeToString(sum[:])
	return c, nil
}

// ParseListener checks the text of a listener config, as
// LoadListenerForUpdate does, but not the file. path is only for the
// errors, and its folder for the default paths on macOS and Windows.
func ParseListener(path string, b []byte) (*Listener, error) {
	return parseListener(path, b, false)
}

func parseListener(path string, b []byte, needToken bool) (*Listener, error) {
	c := &Listener{Path: path}
	md, err := decodeBytes(path, b, c)
	if err != nil {
		return nil, err
	}
	if err := validateListenerKeys(c, md); err != nil {
		return nil, err
	}
	// The old keys are told apart from the new tables before the
	// defaults fill api_url and token_file.
	if err := c.normalizeChannels(); err != nil {
		return nil, err
	}
	listenerDefaults(c)
	if c.Updates.ListenerUser == "" {
		c.Updates.ListenerUser = DefaultListenerUser
	}
	if err := CheckAPIURL(c.APIURL, "https://api.telegram.org"); err != nil {
		return nil, fmt.Errorf("%s: api_url: %w", path, err)
	}
	switch {
	case c.TokenFile == "" && needToken:
		return nil, fmt.Errorf("%s: secret_file of the channel %s: it is missing. Fix: set secret_file (or token_file in the old form), or give a systemd credential named bot-token", path, c.Channels[0].Name)
	case len(c.Instances) == 0:
		return nil, fmt.Errorf("%s: instances: the list is empty. Fix: list the instance names", path)
	}
	for _, n := range c.Instances {
		if !ValidName(n) {
			return nil, fmt.Errorf("%s: instances: %q is not an instance name", path, n)
		}
	}
	if len(c.Channels) > 0 && c.Channels[0].User != "" && c.Channels[0].User != c.Updates.ListenerUser {
		return nil, fmt.Errorf("%s: the first [[channel]] has user = %q, but it runs as updates.listener_user %q (pullgate-listen.service). Fix: remove its user", path, c.Channels[0].User, c.Updates.ListenerUser)
	}
	for i, ch := range c.Channels {
		// The secret that the first channel really uses (its
		// secret_file, the old token_file, or the default credential).
		if i > 0 && ch.SecretFile != "" && c.TokenFile != "" && filepath.Clean(ch.SecretFile) == filepath.Clean(c.TokenFile) {
			return nil, fmt.Errorf("%s: channel %d, secret_file: %s is the secret of the first channel. Fix: give each channel its own secret", path, i+1, ch.SecretFile)
		}
	}
	users := map[string]string{}
	for i, ch := range c.Channels {
		u := c.ChannelUser(i)
		if other, ok := users[u]; ok {
			return nil, fmt.Errorf("%s: the channels %s and %s both run as the user %s. Fix: give each [[channel]] a user of its own (user = \"pullgate-%s\")", path, other, ch.Name, u, ch.Name)
		}
		users[u] = ch.Name
	}
	if !userRE.MatchString(c.Updates.ListenerUser) {
		return nil, fmt.Errorf("%s: updates.listener_user: %q is not a user name. Fix: give the user of the listener, such as \"pullgate\"", path, c.Updates.ListenerUser)
	}
	if g := c.Updates.GH; g != "" && (!filepath.IsAbs(g) || filepath.Clean(g) != g || strings.HasPrefix(g, "-")) {
		return nil, fmt.Errorf("%s: updates.gh: %q is not a clean absolute path. Fix: give the path of the gh program, such as \"/usr/bin/gh\", or remove the key", path, g)
	}
	if c.HostCheck != nil {
		if runtime.GOOS == "windows" {
			return nil, fmt.Errorf("%s: [host_check]: the host check is not supported on Windows yet. Fix: remove the [host_check] table", path)
		}
		if err := c.HostCheck.validate(path); err != nil {
			return nil, err
		}
	}
	if c.Reboot.Command != nil || c.Reboot.Notice {
		if runtime.GOOS == "windows" {
			return nil, fmt.Errorf("%s: [reboot]: /reboot is not supported on Windows. Fix: remove the [reboot] table", path)
		}
		if err := c.Reboot.validate(path); err != nil {
			return nil, err
		}
	}
	if err := c.Add.validate(path); err != nil {
		return nil, err
	}
	if t := c.Updates.TestServer; t != "" && (!testServerRE.MatchString(t) || !validPort(strings.TrimPrefix(t, "http://127.0.0.1:"))) {
		return nil, fmt.Errorf("%s: updates.test_server is not http://127.0.0.1:PORT (port 1-65535). Fix: remove the key; it is only for tests with a fake release server", path)
	}
	return c, nil
}

var testServerRE = regexp.MustCompile(`^http://127\.0\.0\.1:[1-9][0-9]{0,4}$`)

// validPort is true for a port number 1-65535.
func validPort(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && n >= 1 && n <= 65535
}

// CheckAPIURL checks the URL of an API: https:// with a host, or
// http://127.0.0.1:PORT for tests. No user info, which could hide another
// host (http://127.0.0.1:80@host.example). def is the URL that the
// errors name as the fix.
func CheckAPIURL(s, def string) error {
	u, err := url.Parse(s)
	switch {
	case err != nil:
		// Not quoted: the text may hold user info with a password.
		return fmt.Errorf("the url cannot be read. Fix: use %s", def)
	case u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "":
		// Not quoted: user info may hold a password.
		return fmt.Errorf("the url has user info, a query or a fragment. Fix: use %s", def)
	case u.Scheme == "https" && u.Hostname() != "":
		return nil
	case u.Scheme == "http" && u.Hostname() == "127.0.0.1" && u.Port() != "":
		return nil
	}
	// Not quoted: a person may have put the token here.
	return fmt.Errorf("it is not an https:// url with a host. Fix: use %s", def)
}

// CheckProgram checks a program file like a gate file: not a symlink
// (but for safe links on the way), owned by uid, not writable by group or
// others, in safe folders (DESIGN.md section 4). Plugins use it before
// each call (DESIGN.md section 27).
func CheckProgram(p string, uid uint32) error { return checkProgram(p, uid) }

// DecodeFile reads a TOML file into v with the rules of every pullgate
// config: lower-case keys only, no unknown key.
func DecodeFile(path string, v any) error { return decodeFile(path, v) }

// Decode reads the text of a TOML file into v, with the rules of
// DecodeFile. path is only for the errors.
func Decode(path string, b []byte, v any) error {
	_, err := decodeBytes(path, b, v)
	return err
}

// CheckConfigFile checks a config file and the folders above it: owned
// by uid, not writable by group or others, not a symlink.
func CheckConfigFile(path string, uid uint32) error { return checkFile(path, uid, false) }

var sinkPluginRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}/[a-z0-9][a-z0-9-]{0,62}$`)

func (c *Instance) validateSinks() error {
	n := 0
	for _, s := range c.Sinks {
		if !s.Legacy { // the sink of an old [github] block does not count
			n++
		}
	}
	if n > MaxSinks {
		return c.errf("sink", "%d sinks, at most %d. Fix: remove [[sink]] blocks", n, MaxSinks)
	}
	seen := map[string]bool{}
	for i, s := range c.Sinks {
		key := fmt.Sprintf("sink %d", i+1)
		if !ValidName(s.Name) || s.Name == "seq" || s.Name == "kick" {
			return c.errf(key+", name", "%q is not a sink name. Fix: use [a-z0-9][a-z0-9-]{0,31}, but not seq or kick", s.Name)
		}
		if seen[s.Name] {
			return c.errf(key+", name", "%q is used twice. Fix: give each [[sink]] its own name", s.Name)
		}
		seen[s.Name] = true
		if !sinkPluginRE.MatchString(s.Plugin) {
			return c.errf(key+", plugin", "%q is not a full plugin ID. Fix: write the id of a sink in plugins.toml, such as code6x.pullgate/sink-http", s.Plugin)
		}
		if s.SecretFile != "" && (!filepath.IsAbs(s.SecretFile) || filepath.Clean(s.SecretFile) != s.SecretFile) {
			return c.errf(key+", secret_file", NotASecretPath+". Fix: use a path like \"/etc/pullgate/%s.%s-secret\"", c.Name, s.Name)
		}
		b, err := json.Marshal(s.Settings)
		if err != nil {
			return c.errf(key+", settings", "cannot be sent as JSON: %v", err)
		}
		if len(b) > MaxSinkSettings {
			return c.errf(key+", settings", "%d bytes as JSON, at most %d", len(b), MaxSinkSettings)
		}
		if repo, _ := s.Settings["repository"].(string); s.Plugin == LegacyGitHubPlugin && repo != "" {
			if r := GitHubRepoOf(c.Repo.URL); r != "" && !strings.EqualFold(r, repo) {
				return c.errf(key+", settings", "repository %q is not the repo of [repo] url (%s). Fix: set repository to the repo that pullgate fetches", repo, r)
			}
		}
	}
	return nil
}

// HTTPSinkPlugin is the shipped sink that only takes events: it does not
// answer promotion. It is sink.HTTP.
const HTTPSinkPlugin = "code6x.pullgate/sink-http"

// LegacyGitHubPlugin is the plugin that an old [github] block maps to.
const LegacyGitHubPlugin = "code6x.pullgate/sink-github"

// LegacyGitHubSink is the name of the sink that [github] maps to.
const LegacyGitHubSink = "github"

// legacyGitHub maps the old [github] block to a [[sink]] of sink-github
// (DESIGN.md section 22), once. The block keeps working; pullgate doctor
// prints the [[sink]] that replaces it.
func (c *Instance) legacyGitHub() error {
	g := c.GitHub
	if g == nil {
		return nil
	}
	for _, s := range c.Sinks {
		if s.Legacy {
			return nil
		}
		if s.Name == LegacyGitHubSink || s.Plugin == LegacyGitHubPlugin {
			return c.errf("[github]", "a [[sink]] of %s (%s) is set too. Fix: remove the [github] block when you add the [[sink]] that replaces it; pullgate doctor prints it", LegacyGitHubPlugin, s.Name)
		}
	}
	c.Sinks = append(c.Sinks, Sink{Name: LegacyGitHubSink, Plugin: LegacyGitHubPlugin, SecretFile: g.TokenFile, Settings: g.Settings(), Legacy: true})
	return nil
}

// Settings are the settings of the sink-github [[sink]] that replaces
// the block.
func (g *GitHub) Settings() map[string]any {
	m := map[string]any{"repository": g.Repository, "environment": g.Environment}
	if g.APIURL != "" {
		m["api_url"] = g.APIURL
	}
	return m
}

// ReservedName reports whether n names a file of the config folder that is
// not an instance: listener.toml, plugins.toml.
func ReservedName(n string) bool { return n == "listener" || n == "plugins" }

// InstanceNames lists the instance configs in dir: each NAME.toml with a
// valid name that is not reserved.
func InstanceNames(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var l []string
	for _, e := range ents {
		n, ok := strings.CutSuffix(e.Name(), ".toml")
		if ok && ValidName(n) && !ReservedName(n) {
			l = append(l, n)
		}
	}
	return l, nil
}
