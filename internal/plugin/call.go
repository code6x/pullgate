package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"unicode"

	"github.com/code6x/pullgate/internal/config"
)

// Request is what every call gets on stdin. A contract adds its own
// fields in Data.
type Request struct {
	Contract        string          `json:"contract"`
	ContractVersion int             `json:"contract_version"`
	Op              string          `json:"op"`
	PluginID        string          `json:"plugin_id"`
	Data            json.RawMessage `json:"data,omitempty"`
}

// Description is the answer of describe.
type Description struct {
	ID              string   `json:"id"`
	Version         string   `json:"version"`
	Contract        string   `json:"contract"`
	ContractVersion int      `json:"contract_version"`
	Operations      []string `json:"operations"`
	// Can is what the plugin can do, in the words of its contract (a
	// sink: "deployment", "commit_status" or "event").
	Can []string `json:"can,omitempty"`
}

// Caller makes plugin calls. Root uses it; the checks run before each
// call (DESIGN.md section 27).
type Caller struct {
	Catalog *Catalog
	UID     uint32 // the owner of the gate files: root (the test user in tests)
	Rules   Rules
	// Version is the version of this pullgate: the version of a plugin
	// pinned with sha256 = "pullgate".
	Version string
	// Self is the path of the running pullgate binary; "" is
	// /proc/self/exe. Its SHA-256 pins the plugins with sha256 =
	// "pullgate".
	Self string

	selfOnce sync.Once
	selfSum  string
	selfErr  error
}

// Error is a failed call. Reason is short, one line, and safe to show:
// the plugin's own words, cleaned, never more than 200 characters.
type Error struct {
	ID, Op string
	Reason string
}

func (e *Error) Error() string {
	return fmt.Sprintf("plugin %s, operation %s: %s", e.ID, e.Op, e.Reason)
}

// MaxReason is the longest reason kept from a plugin.
const MaxReason = 200

// CleanReason makes a plugin's text safe for a log line, pullgate
// status and Telegram: the first line, printable characters only, at
// most MaxReason characters.
func CleanReason(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	s = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) || r == '`' {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > MaxReason {
		s = string(r[:MaxReason-1]) + "…"
	}
	if s == "" {
		s = "no reason given"
	}
	return s
}

func (c *Caller) self() (string, error) {
	c.selfOnce.Do(func() {
		p := c.Self
		if p == "" {
			p = "/proc/self/exe"
		}
		// /proc/self/exe is a symlink to the running binary: follow it
		// here (and only here).
		c.selfSum, c.selfErr = fileSHAOf(os.Open(p)) //nolint:gosec // the running binary
	})
	return c.selfSum, c.selfErr
}

func fileSHA(p string) (string, error) { return fileSHAOf(openNoFollow(p)) }

func fileSHAOf(f *os.File, err error) (string, error) {
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Check checks the plugin file of id: the checks of a program (owner,
// mode, safe folders, DESIGN.md section 4) and its SHA-256. It runs
// before every call, and in pullgate doctor.
func (c *Caller) Check(id string) (*Entry, error) {
	p := c.Catalog.Find(id)
	if p == nil {
		return nil, fmt.Errorf("plugin %s is not in the catalog %s. Fix: add a [[plugin]] with this id, or fix the plugin name in the instance config", id, c.Catalog.Path)
	}
	if err := config.CheckProgram(p.Path, c.UID); err != nil {
		return nil, fmt.Errorf("plugin %s: %w. Fix: install the plugin file owned by root, not writable by group or others, in folders only root can write", id, err)
	}
	want := p.SHA256
	if want == SelfSHA {
		s, err := c.self()
		if err != nil {
			return nil, fmt.Errorf("plugin %s: the SHA-256 of the running pullgate: %w", id, err)
		}
		want = s
	}
	got, err := fileSHA(p.Path)
	if err != nil {
		return nil, fmt.Errorf("plugin %s: read %s: %w", id, p.Path, err)
	}
	if got != want {
		if p.SHA256 == SelfSHA {
			return nil, fmt.Errorf("plugin %s: %s is not the running pullgate binary (its SHA-256 differs). Fix: if pullgate was just updated, wait for the next run; else set path to the pullgate binary", id, p.Path)
		}
		return nil, fmt.Errorf("plugin %s: the SHA-256 of %s is %s, but the catalog %s says %s. Fix: if you updated the plugin on purpose, write its new sha256 and version in the catalog; else reinstall it", id, p.Path, got, c.Catalog.Path, p.SHA256)
	}
	return p, nil
}

// Open makes the checks of Check on a file that it holds open, and
// returns that file: the program checks of the path, then the owner (the
// gate files' owner), the mode (not writable by group or others) and the
// SHA-256 of the open file itself. pullgate channel-exec runs the channel
// from this file, so the bytes that run are the bytes that were checked
// (DESIGN.md section 30). The caller closes the file.
func (c *Caller) Open(id string) (*Entry, *os.File, error) {
	p, err := c.Check(id)
	if err != nil {
		return nil, nil, err
	}
	f, err := openNoFollow(p.Path)
	if err != nil {
		return nil, nil, fmt.Errorf("plugin %s: open %s: %w", id, p.Path, err)
	}
	if err := checkOpen(f, c.UID); err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("plugin %s: %s: %w. Fix: install the plugin file owned by root, not writable by group or others", id, p.Path, err)
	}
	want := p.SHA256
	if want == SelfSHA {
		if want, err = c.self(); err != nil {
			_ = f.Close()
			return nil, nil, fmt.Errorf("plugin %s: the SHA-256 of the running pullgate: %w", id, err)
		}
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("plugin %s: read %s: %w", id, p.Path, err)
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		_ = f.Close()
		return nil, nil, fmt.Errorf("plugin %s: the open file %s does not have the SHA-256 of the catalog. Fix: if you updated the plugin on purpose, write its new sha256 and version in the catalog; else reinstall it", id, p.Path)
	}
	return p, f, nil
}

// Call runs one operation of plugin id. in is the contract's data; the
// one JSON result on stdout is decoded into out. A non-zero exit, a
// timeout, too much output or bad JSON is an *Error. Every check of the
// plugin file and of its user runs again before each call.
func (c *Caller) Call(ctx context.Context, id, op string, in, out any) error {
	p, err := c.Check(id)
	if err != nil {
		return err
	}
	ct, ok := contracts[p.Type]
	if !ok {
		return fmt.Errorf("plugin %s: the type %q is not known", id, p.Type)
	}
	cred, err := p.UserFor(op, c.Rules)
	if err != nil {
		return err
	}
	req := Request{Contract: p.Type, ContractVersion: ct.Version, Op: op, PluginID: id}
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		req.Data = b
	}
	stdin, err := json.Marshal(req)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, p.Timeout.Duration)
	defer cancel()
	stdout := &limitBuf{max: p.OutputLimit}
	stderr := &limitBuf{max: 4096}
	argv := append(append([]string{p.Path}, p.Args...), op)
	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"LC_ALL=C.UTF-8",
		"PULLGATE_PLUGIN_ID=" + id,
		"PULLGATE_PLUGIN_OP=" + op,
	}
	env = append(env, p.Env...)
	runErr := run(ctx, argv, env, cred, bytes.NewReader(stdin), stdout, stderr)
	switch {
	case ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		return &Error{ID: id, Op: op, Reason: fmt.Sprintf("timed out after %s (timeout in the catalog)", p.Timeout.Duration)}
	case ctx.Err() != nil:
		return &Error{ID: id, Op: op, Reason: "stopped"}
	case stdout.over:
		return &Error{ID: id, Op: op, Reason: fmt.Sprintf("wrote more than %d bytes (output_limit in the catalog)", p.OutputLimit)}
	case runErr != nil:
		return &Error{ID: id, Op: op, Reason: CleanReason(runErr.Error() + ": " + stderr.String())}
	}
	if b := bytes.TrimLeft(stdout.Bytes(), " \t\r\n"); len(b) == 0 || b[0] != '{' {
		return &Error{ID: id, Op: op, Reason: "its output is not one JSON object"}
	}
	dec := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	if err := dec.Decode(out); err != nil {
		return &Error{ID: id, Op: op, Reason: "its output is not one JSON object: " + CleanReason(err.Error())}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return &Error{ID: id, Op: op, Reason: "its output holds more than one JSON value"}
	}
	return nil
}

// DescribeCheck calls describe and checks the answer against the catalog
// entry: the same ID, the same type and contract version, every required
// operation, and the version of the catalog.
func (c *Caller) DescribeCheck(ctx context.Context, id string) (*Description, error) {
	var d Description
	if err := c.Call(ctx, id, Describe, nil, &d); err != nil {
		return nil, err
	}
	p := c.Catalog.Find(id)
	ct := contracts[p.Type]
	want := p.Version
	if want == SelfSHA {
		want = c.Version
	}
	switch {
	case d.ID != id:
		return nil, fmt.Errorf("plugin %s: describe says its id is %q. Fix: check the path in the catalog", id, CleanReason(d.ID))
	case d.Contract != p.Type || d.ContractVersion != ct.Version:
		return nil, fmt.Errorf("plugin %s: describe says contract %q version %d, but this pullgate needs %s version %d. Fix: install a version of the plugin for this pullgate", id, CleanReason(d.Contract), d.ContractVersion, p.Type, ct.Version)
	case d.Version != want:
		return nil, fmt.Errorf("plugin %s: describe says version %q, the catalog says %q. Fix: write the plugin's version in the catalog, with its sha256", id, CleanReason(d.Version), want)
	}
	for op, spec := range ct.Ops {
		if !spec.Optional && !contains(d.Operations, op) {
			return nil, fmt.Errorf("plugin %s: it does not have the operation %s, which every %s plugin needs", id, op, p.Type)
		}
	}
	return &d, nil
}

// Has reports whether a description lists op.
func (d *Description) Has(op string) bool { return contains(d.Operations, op) }

func contains(l []string, s string) bool {
	for _, v := range l {
		if v == s {
			return true
		}
	}
	return false
}

// limitBuf keeps at most max bytes and notes that more came. It has no
// ReadFrom, so every write goes through Write.
type limitBuf struct {
	b    bytes.Buffer
	max  int64
	over bool
}

func (b *limitBuf) Write(p []byte) (int, error) {
	if left := b.max - int64(b.b.Len()); int64(len(p)) > left {
		if left > 0 {
			b.b.Write(p[:left])
		}
		b.over = true
		return len(p), nil
	}
	return b.b.Write(p)
}

func (b *limitBuf) Bytes() []byte  { return b.b.Bytes() }
func (b *limitBuf) String() string { return b.b.String() }
