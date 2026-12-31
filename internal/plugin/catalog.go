// Package plugin is the plugin mechanism that every plugin contract
// shares (DESIGN.md section 27): the catalog in root's host config, the
// checks of a plugin file before each call, the user of each operation,
// and the call itself (one operation, JSON on stdin, one JSON result on
// stdout).
//
// A commit can never choose or change a plugin (rule 1): the catalog is
// /etc/pullgate/plugins.toml, owned by root, and an instance config names
// a plugin only by its ID.
package plugin

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/code6x/pullgate/internal/config"
)

// File is the name of the catalog in the config folder.
const File = "plugins.toml"

// SelfSHA is the value of sha256 (and version) that pins a plugin to the
// running pullgate binary: the file must be the same bytes as the binary
// that runs. The plugins that pullgate ships are the pullgate binary
// itself with fixed arguments, so pullgate update changes them in the same
// step as the binary.
const SelfSHA = "pullgate"

// Limits of the catalog.
const (
	DefaultTimeout     = 30 * time.Second
	MaxTimeout         = 10 * time.Minute
	DefaultOutputLimit = 64 << 10
	MaxOutputLimit     = 1 << 20
	maxPlugins         = 64
	maxArgs            = 8
)

var (
	idRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}/[a-z0-9][a-z0-9-]{0,62}$`)
	opRE   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	envRE  = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	hexRE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	verRE  = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+_-]{0,63}$`)
	userRE = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
)

// ValidID reports whether s is a full plugin ID: "OWNER.PROJECT/NAME",
// such as "code6x.pullgate/sink-http".
func ValidID(s string) bool { return idRE.MatchString(s) }

// Op is one operation of a contract.
type Op struct {
	// ReadsCommit is true for an operation that reads the commit (its
	// tree or its files) before the owner's tap. Such an operation gets
	// data only, and may never run as root or as the listener user
	// (rule 3; DESIGN.md section 11).
	ReadsCommit bool
	// Optional operations may be missing from what describe lists.
	Optional bool
}

// Contract is one kind of plugin: its operations and its version.
type Contract struct {
	Version int
	Ops     map[string]Op
}

// Describe is the operation that every plugin has.
const Describe = "describe"

// contracts are the plugin types that this pullgate knows. Each contract
// package adds its own (sink: internal/sink).
var contracts = map[string]Contract{}

// Builtins are the catalog entries of the plugins that pullgate ships:
// the pullgate binary itself, with fixed arguments, pinned with sha256 =
// "pullgate". A [[plugin]] with the same ID in the catalog replaces one.
// The contract packages add them.
var Builtins []Entry

// Register adds a contract. It is called from init of a contract package.
func Register(typ string, c Contract) {
	if c.Ops == nil {
		c.Ops = map[string]Op{}
	}
	c.Ops[Describe] = Op{}
	contracts[typ] = c
}

// Entry is one [[plugin]] of the catalog.
type Entry struct {
	ID          string            `toml:"id"`
	Type        string            `toml:"type"`
	Path        string            `toml:"path"`
	Args        []string          `toml:"args"`
	Version     string            `toml:"version"`
	SHA256      string            `toml:"sha256"`
	Timeout     config.Duration   `toml:"timeout"`
	OutputLimit int64             `toml:"output_limit"`
	User        string            `toml:"user"`  // the user of every operation
	Users       map[string]string `toml:"users"` // the user of one operation, instead of user
	Env         []string          `toml:"env"`   // "NAME=value"

	// Builtin marks an entry that pullgate adds itself when the catalog
	// does not list its ID (Defaults).
	Builtin bool `toml:"-"`
}

// Catalog is /etc/pullgate/plugins.toml.
type Catalog struct {
	Path    string  `toml:"-"`
	Plugins []Entry `toml:"plugin"`
}

// Rules are what the host says about users that no plugin may run as.
type Rules struct {
	// ListenerUser is the listener user: no plugin operation runs as it,
	// because it holds the bot token (rule 4).
	ListenerUser string
	// Others are more users that no plugin runs as: the check users
	// (they run code of a commit before the tap, which could read the
	// plugin's secret) and other names of the listener user.
	Others []string
	// CheckUsers are the check users of the host (HostCheckUsers). A
	// channel never runs as one of them or in its group (DESIGN.md
	// section 30). Others may hold them too; this list keeps them apart
	// from the other names of the listener user.
	CheckUsers []string
	// Channel is the plugin ID of the channel of listener.toml. Only
	// that plugin may run as the listener user (DESIGN.md section 30);
	// any other catalog entry of the type channel is refused.
	Channel string
	// SameUserOK lets an operation run as the listener user. Only for
	// tests not run as root, where every user is the test user.
	SameUserOK bool
	// Lookup finds a user; nil is os/user.Lookup.
	Lookup func(name string) (uid, gid int, err error)
}

// lookupUser finds a user. Only a test changes it.
var lookupUser = user.Lookup

// fixUser is how to fix an error of lookup: fix, or another ID when the user
// is there with a number that pullgate does not take.
func fixUser(err error, fix string) string {
	if errors.Is(err, config.ErrID) {
		return config.FixID
	}
	return "Fix: " + fix
}

func (r Rules) lookup(name string) (int, int, error) {
	if r.Lookup != nil {
		return r.Lookup(name)
	}
	u, err := lookupUser(name)
	if err != nil {
		return 0, 0, err
	}
	uid, err := config.ParseID(u.Uid)
	if err != nil {
		return 0, 0, fmt.Errorf("uid: %w", err)
	}
	gid, err := config.ParseID(u.Gid)
	if err != nil {
		return 0, 0, fmt.Errorf("gid: %w", err)
	}
	return uid, gid, nil
}

// Load reads and checks the catalog at path. A missing file is an empty
// catalog. The file must be owned by uid (root) and not writable by
// others, like the instance config. The builtin entries (defaults) are
// added for each ID that the file does not list.
func Load(path string, uid uint32, defaults []Entry) (*Catalog, error) {
	c := &Catalog{Path: path}
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return c.withDefaults(defaults)
	}
	if err := config.CheckConfigFile(path, uid); err != nil {
		return nil, fmt.Errorf("%s: %w. Fix: make it owned by root and not writable by group or others", path, err)
	}
	if err := config.DecodeFile(path, c); err != nil {
		return nil, err
	}
	return c.withDefaults(defaults)
}

// Parse reads and checks the text of a catalog, as Load does, but not the
// file. path is only for the errors.
func Parse(path string, b []byte, defaults []Entry) (*Catalog, error) {
	c := &Catalog{Path: path}
	if err := config.Decode(path, b, c); err != nil {
		return nil, err
	}
	return c.withDefaults(defaults)
}

func (c *Catalog) withDefaults(defaults []Entry) (*Catalog, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	for _, d := range defaults {
		if c.Find(d.ID) == nil {
			d.Builtin = true
			if err := c.validateEntry(len(c.Plugins), &d); err != nil {
				return nil, fmt.Errorf("the builtin plugin %s: %w", d.ID, err)
			}
			c.Plugins = append(c.Plugins, d)
		}
	}
	return c, nil
}

func (c *Catalog) errf(i int, key, format string, a ...any) error {
	where := c.Path
	if where == "" {
		where = File
	}
	return fmt.Errorf("%s: [[plugin]] %d, %s: %s", where, i+1, key, fmt.Sprintf(format, a...))
}

func (c *Catalog) validate() error {
	if len(c.Plugins) > maxPlugins {
		return fmt.Errorf("%s: %d plugins, at most %d. Fix: remove the plugins that no instance uses", c.Path, len(c.Plugins), maxPlugins)
	}
	seen := map[string]bool{}
	for i := range c.Plugins {
		p := &c.Plugins[i]
		if err := c.validateEntry(i, p); err != nil {
			return err
		}
		if seen[p.ID] {
			return c.errf(i, "id", "%q is listed twice. Fix: keep one [[plugin]] for each ID", p.ID)
		}
		seen[p.ID] = true
	}
	return nil
}

func (c *Catalog) validateEntry(i int, p *Entry) error {
	if !ValidID(p.ID) {
		return c.errf(i, "id", "%q is not a full plugin ID. Fix: write OWNER.PROJECT/NAME, such as example.tools/sink-example", p.ID)
	}
	ct, ok := contracts[p.Type]
	if !ok {
		return c.errf(i, "type", "%q is not a plugin type of this pullgate. Fix: use one of %s", p.Type, strings.Join(Types(), ", "))
	}
	if !filepath.IsAbs(p.Path) || filepath.Clean(p.Path) != p.Path {
		return c.errf(i, "path", "%q is not a clean absolute path. Fix: give the full path of the plugin file", p.Path)
	}
	if len(p.Args) > maxArgs {
		return c.errf(i, "args", "%d arguments, at most %d", len(p.Args), maxArgs)
	}
	for _, a := range p.Args {
		if a == "" || len(a) > 256 || strings.ContainsAny(a, "\x00\n") {
			return c.errf(i, "args", "an argument is empty, too long, or holds a NUL or a newline")
		}
	}
	switch {
	case p.SHA256 == SelfSHA:
		if p.Version != SelfSHA {
			return c.errf(i, "version", "a plugin pinned with sha256 = %q has version = %q too: it is the running pullgate. Fix: set version = %q", SelfSHA, SelfSHA, SelfSHA)
		}
	case !hexRE.MatchString(p.SHA256):
		return c.errf(i, "sha256", "is not 64 lower-case hex digits. Fix: write the output of sha256sum %s", p.Path)
	case !verRE.MatchString(p.Version):
		return c.errf(i, "version", "%q is not a version. Fix: write the version the plugin's describe reports", p.Version)
	}
	if p.Timeout.Duration == 0 {
		p.Timeout.Duration = DefaultTimeout
	}
	if p.Timeout.Duration < time.Second || p.Timeout.Duration > MaxTimeout {
		return c.errf(i, "timeout", "%s is out of range. Fix: use 1s to %s", p.Timeout.Duration, MaxTimeout)
	}
	if p.OutputLimit == 0 {
		p.OutputLimit = DefaultOutputLimit
	}
	if p.OutputLimit < 1024 || p.OutputLimit > MaxOutputLimit {
		return c.errf(i, "output_limit", "%d is out of range. Fix: use 1024 to %d bytes", p.OutputLimit, MaxOutputLimit)
	}
	for op := range p.Users {
		if _, ok := ct.Ops[op]; !ok || !opRE.MatchString(op) {
			return c.errf(i, "users", "%q is not an operation of a %s plugin. Fix: use one of %s", op, p.Type, strings.Join(slices.Sorted(maps.Keys(ct.Ops)), ", "))
		}
	}
	for op := range ct.Ops {
		u := p.UserOf(op)
		if u == "" {
			return c.errf(i, "user", "no user for the operation %s. Fix: set user = \"NAME\" (its own system user), or users.%s", op, op)
		}
		if !userRE.MatchString(u) {
			return c.errf(i, "user", "%q is not a user name", u)
		}
	}
	for _, kv := range p.Env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			// No value is printed: the entry may hold a secret.
			return c.errf(i, "env", "an entry has no '='. Fix: write NAME=value")
		}
		if !envRE.MatchString(k) || strings.HasPrefix(k, "PULLGATE_") || strings.HasPrefix(k, "LD_") || k == "PATH" {
			return c.errf(i, "env", "%q cannot be set. Fix: write NAME=value, with a NAME of A-Z, 0-9 and _, and not PATH, LD_* or PULLGATE_*", k)
		}
		if len(v) > 1024 || strings.ContainsAny(v, "\x00\n") {
			return c.errf(i, "env", "the value of %s is too long, or holds a NUL or a newline", k)
		}
	}
	return nil
}

// UserOf is the user of the operation op.
func (p *Entry) UserOf(op string) string {
	if u := p.Users[op]; u != "" {
		return u
	}
	return p.User
}

// Find is the entry of id, or nil.
func (c *Catalog) Find(id string) *Entry {
	for i := range c.Plugins {
		if c.Plugins[i].ID == id {
			return &c.Plugins[i]
		}
	}
	return nil
}

// Cred is the user that runs one operation.
type Cred struct {
	Name     string
	UID, GID int
}

// UserFor resolves the user of op and checks it against the rules: never
// the listener user; never root (uid or gid 0) for an operation that
// reads the commit before the tap (rule 3).
func (p *Entry) UserFor(op string, r Rules) (Cred, error) {
	ct, ok := contracts[p.Type]
	if !ok {
		return Cred{}, fmt.Errorf("plugin %s: the type %q is not known", p.ID, p.Type)
	}
	spec, ok := ct.Ops[op]
	if !ok {
		return Cred{}, fmt.Errorf("plugin %s: %q is not an operation of a %s plugin", p.ID, op, p.Type)
	}
	name := p.UserOf(op)
	uid, gid, err := r.lookup(name)
	if err != nil {
		return Cred{}, fmt.Errorf("plugin %s, operation %s: the user %q: %w. %s", p.ID, op, name, err, fixUser(err, fmt.Sprintf("make the user (useradd --system %s), or change user in the catalog", name)))
	}
	if p.Type == ChannelType {
		if err := channelUser(p, op, name, uid, gid, r); err != nil {
			return Cred{}, err
		}
		return Cred{Name: name, UID: uid, GID: gid}, nil
	}
	if !r.SameUserOK {
		for i, other := range append([]string{r.ListenerUser}, r.Others...) {
			if other == "" {
				continue
			}
			ouid, ogid, err := r.lookup(other)
			if err != nil {
				// Fail closed: a user that cannot be looked up could be
				// the plugin's user.
				return Cred{}, fmt.Errorf("plugin %s, operation %s: the user %q cannot be looked up, so pullgate cannot check that the plugin's user %q is another user: %w. %s", p.ID, op, other, name, err, fixUser(err, "make the user, or fix its name in the config"))
			}
			if ouid == uid || ogid == gid {
				why := "the listener user, which holds the bot token (rule 4)"
				if i > 0 {
					why = "a check user or the listener user: a check runs code of a commit before the tap, and could read the plugin's secret"
				}
				return Cred{}, fmt.Errorf("plugin %s, operation %s: the user %q is (or shares its group with) %s, %s. Fix: give the plugin its own system user", p.ID, op, name, other, why)
			}
		}
	}
	if spec.ReadsCommit && (uid == 0 || gid == 0) {
		return Cred{}, fmt.Errorf("plugin %s, operation %s reads the commit before the tap, so it must never run as root (rule 3), but its user %q has uid or gid 0. Fix: give it its own unprivileged user", p.ID, op, name)
	}
	return Cred{Name: name, UID: uid, GID: gid}, nil
}

// ChannelType is the plugin type of an approval channel (DESIGN.md
// section 30, package channel). Its users have their own rules.
const ChannelType = "channel"

// channelUser checks the user of a channel: never uid or gid 0; the
// listener user of listener.toml (updates.listener_user), because root
// takes decisions only from inbox files of that user; and never a user
// that is, or shares its group with, a check user. As one host runs one
// channel, "no other plugin runs as a channel's user" is the rule that
// no other plugin runs as the listener user.
func channelUser(p *Entry, op, name string, uid, gid int, r Rules) error {
	if uid == 0 || gid == 0 {
		return fmt.Errorf("plugin %s, operation %s: a channel never runs as root, but its user %q has uid or gid 0. Fix: give the channel its own unprivileged user", p.ID, op, name)
	}
	if r.SameUserOK {
		return nil
	}
	if r.Channel == "" || p.ID != r.Channel {
		return fmt.Errorf("plugin %s, operation %s: it is not the channel of listener.toml, so it may not run as the listener user. Fix: name it in the [[channel]] of listener.toml, or remove its [[plugin]]", p.ID, op)
	}
	if r.ListenerUser == "" {
		return fmt.Errorf("plugin %s, operation %s: the listener user of listener.toml is not known, so pullgate cannot check the channel's user %q. Fix: run pullgate doctor", p.ID, op, name)
	}
	luid, lgid, err := r.lookup(r.ListenerUser)
	if err != nil {
		return fmt.Errorf("plugin %s, operation %s: the listener user %q cannot be looked up: %w. %s", p.ID, op, r.ListenerUser, err, fixUser(err, "make the user, or fix updates.listener_user in listener.toml"))
	}
	if luid != uid || lgid != gid {
		return fmt.Errorf("plugin %s, operation %s: a channel runs as the listener user %q of listener.toml (root takes decisions only from inbox files of that user), but the catalog says %q. Fix: set user = %q in its [[plugin]], or updates.listener_user", p.ID, op, r.ListenerUser, name, r.ListenerUser)
	}
	if len(r.CheckUsers) == 0 {
		return fmt.Errorf("plugin %s, operation %s: the check users of the host are not known, so pullgate cannot check that the channel's user %q is not one of them. Fix: run pullgate doctor", p.ID, op, name)
	}
	for i, other := range append(slices.Clone(r.CheckUsers), r.Others...) {
		if other == "" {
			continue
		}
		ouid, ogid, err := r.lookup(other)
		if err != nil {
			return fmt.Errorf("plugin %s, operation %s: the user %q cannot be looked up, so pullgate cannot check that the channel's user %q is another user: %w. %s", p.ID, op, other, name, err, fixUser(err, "make the user, or fix its name in the config"))
		}
		if i >= len(r.CheckUsers) && ouid == uid && ogid == gid {
			continue // another name of the listener user, such as [listener] user of an instance
		}
		if ouid == uid || ogid == gid {
			return fmt.Errorf("plugin %s, operation %s: the channel's user %q is, or shares its uid or group with, %s, a check user: a check runs code of a commit before the tap, and could write decisions. Fix: give the check its own user", p.ID, op, name, other)
		}
	}
	return nil
}

// Types are the plugin types of this pullgate.
func Types() []string { return slices.Sorted(maps.Keys(contracts)) }

// ContractOf is the contract of a type.
func ContractOf(typ string) (Contract, bool) {
	c, ok := contracts[typ]
	return c, ok
}
