// Package channel is the contract of an approval channel (DESIGN.md
// section 30): the plugin type "channel", what its describe may say, and
// the data that its long-running operation serve gets on stdin.
//
// A channel only carries a question out and a decision back. Root keeps
// the question record and checks every decision itself: a channel never
// chooses a SHA, a version, a level or a path.
package channel

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
)

// Type is the plugin type of a channel.
const Type = "channel"

// ContractVersion is the version of the channel contract.
const ContractVersion = 1

// OpServe is the long-running operation of a channel: it reads its
// outbox and writes its inbox until it is stopped. pullgate channel-exec
// starts it; the plugin call of section 27 (with its timeout) never does.
const OpServe = "serve"

// What a channel can do (describe's "can").
const (
	CanQuestion = "question" // show a question with one choice for each action
	CanDecision = "decision" // bring back a decision
	CanCommand  = "command"  // bring back commands of the fixed list
	CanNotice   = "notice"   // show a notice
)

// Can are the words of the contract, in order.
var Can = []string{CanQuestion, CanDecision, CanCommand, CanNotice}

// Telegram is the ID of channel-telegram, built into the binary.
const Telegram = config.ChannelTelegram

// DefaultUser is the user of channel-telegram unless the catalog says
// another: the listener user of the units and of bootstrap.
const DefaultUser = "pullgate"

func init() {
	plugin.Register(Type, plugin.Contract{Version: ContractVersion, Ops: map[string]plugin.Op{
		OpServe: {},
	}})
	plugin.Builtins = append(plugin.Builtins, plugin.Entry{
		ID: Telegram, Type: Type, Path: "/usr/local/bin/pullgate", Args: []string{"plugin", "channel-telegram"},
		Version: plugin.SelfSHA, SHA256: plugin.SelfSHA, User: DefaultUser,
	})
}

// Approver is one [[approver]] of this channel, as serve gets it.
type Approver struct {
	Name   string `json:"name"`
	ID     string `json:"id"`
	Update bool   `json:"update,omitempty"`
	// Reboot: the approver may send /reboot (DESIGN.md section 33).
	Reboot bool `json:"reboot,omitempty"`
}

// ServeIn is the data of serve. channel-exec builds it from root's
// listener.toml; the channel cannot read that file.
type ServeIn struct {
	// Channel is the name of the [[channel]].
	Channel string `json:"channel"`
	// Settings are the settings of the [[channel]], as they are.
	Settings json.RawMessage `json:"settings,omitempty"`
	// SecretFile is the path of the channel's secret. Root reads it
	// only in the cases of DESIGN.md section 30.
	SecretFile string `json:"secret_file,omitempty"`
	// Approvers are the [[approver]] entries of this channel only.
	Approvers []Approver `json:"approvers"`
	// Instances are the instances of the host (their spool folders).
	Instances []string `json:"instances"`
	// SpoolDir is the spool; the channel sees only its own folders.
	SpoolDir string `json:"spool_dir"`
	// StateFile is the channel's own state file.
	StateFile string `json:"state_file"`
	// NoUpdate is true when this host updates pullgate outside the
	// channel (no /update).
	NoUpdate bool `json:"no_update,omitempty"`
	// HostCheck is true when listener.toml has a [host_check] table: the
	// channel also sends the notices of the host check, from the spool
	// folder _host (DESIGN.md section 32). Root makes that folder and
	// lets the channel see it only then.
	HostCheck bool `json:"host_check,omitempty"`
	// AddFields is true when listener.toml has [add] telegram = true:
	// the channel passes /add with key = value lines to root (DESIGN.md
	// section 34). Root checks the opt-in again and decides.
	AddFields bool `json:"add_fields,omitempty"`
}

// MaxServeIn is the largest request of serve on stdin.
const MaxServeIn = 64 << 10

// ServeInFor is the data of serve for the [[channel]] name of l.
func ServeInFor(l *config.Listener, name string) (ServeIn, error) {
	i := slices.IndexFunc(l.Channels, func(c config.Channel) bool { return c.Name == name })
	if i < 0 {
		return ServeIn{}, fmt.Errorf("%s: there is no [[channel]] named %q. Fix: use the name of a [[channel]] of that file", l.Path, name)
	}
	ch := l.Channels[i]
	in := ServeIn{Channel: ch.Name, SecretFile: l.TokenFile, SpoolDir: config.ChannelSpool(l.SpoolDir, i), StateFile: l.ChannelStateFile(i)}
	// The notices of the host check go to the first channel only
	// (DESIGN.md section 32).
	in.HostCheck = i == 0 && l.HostCheck != nil
	in.AddFields = l.Add.Telegram
	if i > 0 {
		// Never the secret of the first channel: its own secret_file,
		// else the credential bot-token of its own unit.
		in.SecretFile = ""
		if d := os.Getenv("CREDENTIALS_DIRECTORY"); d != "" && filepath.IsAbs(d) {
			in.SecretFile = filepath.Join(d, "bot-token")
		}
	}
	for _, n := range l.Instances {
		if !slices.Contains(in.Instances, n) {
			in.Instances = append(in.Instances, n)
		}
	}
	if ch.SecretFile != "" {
		in.SecretFile = ch.SecretFile
	}
	if len(ch.Settings) > 0 {
		b, err := json.Marshal(ch.Settings)
		if err != nil {
			return ServeIn{}, fmt.Errorf("%s: the settings of the channel %s: %w", l.Path, name, err)
		}
		in.Settings = b
	}
	for _, a := range l.Approvers {
		if a.Channel == name {
			in.Approvers = append(in.Approvers, Approver{Name: a.Name, ID: a.ID, Update: a.Update, Reboot: a.Reboot})
		}
	}
	return in, nil
}

// ReadRequest reads one request of the plugin protocol from stdin, for
// the operation op: contract channel version 1, at most MaxServeIn
// bytes, with no unknown field.
func ReadRequest(stdin io.Reader, op string) (plugin.Request, error) {
	var req plugin.Request
	raw, err := io.ReadAll(io.LimitReader(stdin, MaxServeIn+1))
	if err != nil || len(raw) > MaxServeIn {
		return req, fmt.Errorf("bad request: stdin cannot be read, or is larger than %d bytes", MaxServeIn)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return req, fmt.Errorf("bad request: not the JSON of the plugin protocol (%s)", plugin.CleanReason(err.Error()))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return req, errors.New("bad request: more than one JSON value on stdin")
	}
	if req.Contract != Type || req.ContractVersion != ContractVersion || req.Op != op {
		return req, fmt.Errorf("bad request: op %q, contract %q version %d; this plugin is the %s contract version %d, called as %q", plugin.CleanReason(req.Op), plugin.CleanReason(req.Contract), req.ContractVersion, Type, ContractVersion, plugin.CleanReason(op))
	}
	return req, nil
}

// ReadServeIn reads the request of serve from stdin (ReadRequest) and
// checks its data.
func ReadServeIn(stdin io.Reader) (ServeIn, error) {
	var in ServeIn
	req, err := ReadRequest(stdin, OpServe)
	if err != nil {
		return in, err
	}
	dec := json.NewDecoder(bytes.NewReader(req.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, fmt.Errorf("bad request: the data of serve: %s", plugin.CleanReason(err.Error()))
	}
	switch {
	case !config.ValidName(in.Channel):
		return in, errors.New("bad request: the data of serve has no valid channel name")
	case in.SpoolDir == "" || in.StateFile == "":
		return in, errors.New("bad request: the data of serve has no spool_dir or state_file")
	case len(in.Instances) == 0:
		return in, errors.New("bad request: the data of serve lists no instance")
	case len(in.Approvers) == 0:
		return in, errors.New("bad request: the data of serve lists no approver of the channel")
	}
	for _, p := range []string{in.SpoolDir, in.StateFile, in.SecretFile} {
		if p != "" && (!filepath.IsAbs(p) || filepath.Clean(p) != p) {
			return in, errors.New("bad request: a path of the data of serve is not a clean absolute path")
		}
	}
	seen := map[string]bool{}
	for _, n := range in.Instances {
		if !config.ValidName(n) || seen[n] {
			return in, errors.New("bad request: the data of serve lists a bad instance name, or one twice")
		}
		seen[n] = true
	}
	for _, a := range in.Approvers {
		if !config.ValidName(a.Name) || a.ID == "" || len(a.ID) > 128 {
			return in, errors.New("bad request: the data of serve lists a bad approver")
		}
	}
	return in, nil
}

// Request is the request of op with data, as root sends it.
func Request(op string, data any) ([]byte, error) {
	req := plugin.Request{Contract: Type, ContractVersion: ContractVersion, Op: op}
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return nil, err
		}
		req.Data = b
	}
	return json.Marshal(req)
}

// CheckCan checks the can of a description: only words of the contract,
// and a channel that shows questions also brings back decisions.
func CheckCan(d *plugin.Description) error {
	for _, c := range d.Can {
		if !slices.Contains(Can, c) {
			return fmt.Errorf("plugin %s: describe: %q is not a word of the channel contract (%v)", d.ID, plugin.CleanReason(c), Can)
		}
	}
	if slices.Contains(d.Can, CanQuestion) != slices.Contains(d.Can, CanDecision) {
		return fmt.Errorf("plugin %s: describe: can question and can decision go together: a channel that shows a question must bring back its decision", d.ID)
	}
	return nil
}

// CanApprove reports whether a channel with this description can
// approve: it shows a question and brings back a decision.
func CanApprove(d *plugin.Description) bool {
	return slices.Contains(d.Can, CanQuestion) && slices.Contains(d.Can, CanDecision)
}
