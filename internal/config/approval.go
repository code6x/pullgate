package config

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Approval channels and approvers (DESIGN.md section 30).
//
// listener.toml lists the channels ([[channel]]) and the people who may
// approve ([[approver]]). An instance may name a subset of them
// (approvers = [...]) and a level (approval_level). Root takes all of it
// from its own config files, never from a channel or a commit.

// ChannelTelegram is the full plugin ID of the Telegram channel, built
// into the pullgate binary.
const ChannelTelegram = "code6x.pullgate/channel-telegram"

// LegacyChannel and LegacyApprover are the names that the old keys of
// listener.toml (owner_id, chat_id, api_url, token_file) map to.
const (
	LegacyChannel  = "telegram"
	LegacyApprover = "owner"
)

// LegacyUntil is the last day on which the old keys of listener.toml are
// sure to work. They also keep working for at least six releases after
// 0.12.0 (until 0.18.0), whichever is later. pullgate doctor prints the
// new config and this date.
const LegacyUntil = "2027-06-30"

// The approval levels (DESIGN.md section 30, "Assurance levels").
const (
	LevelChat   = "chat"
	LevelSigned = "signed"
)

// MaxChannels is the most channels of one host. One for now: the build
// of more channels (pullgate-channel@NAME.service) comes in a later step
// of code6x/pullgate#137.
const MaxChannels = 1

// MaxApprovers is the most [[approver]] entries of one host.
const MaxApprovers = 32

// MaxChannelSettings is the largest settings of one channel, as JSON.
const MaxChannelSettings = 4096

// Channel is one [[channel]] of listener.toml.
type Channel struct {
	// Name is the local name of the channel. It has the rules of an
	// instance name.
	Name string `toml:"name"`
	// Plugin is the full plugin ID. For now only ChannelTelegram.
	Plugin string `toml:"plugin"`
	// SecretFile is the channel's secret (the bot token), a file that
	// only the channel's user can read. Root never reads it. Empty: the
	// systemd credential bot-token of the unit.
	SecretFile string `toml:"secret_file,omitempty"`
	// Settings go to the channel as they are. channel-telegram knows
	// chat_id (required) and api_url.
	Settings map[string]any `toml:"settings,omitempty"`
}

// Approver is one [[approver]] of listener.toml: one person on one
// channel.
type Approver struct {
	// Name is the person. One person may have one entry for each
	// channel, with the same name. An instance's approvers match on it.
	Name string `toml:"name"`
	// Channel is the name of a [[channel]].
	Channel string `toml:"channel"`
	// ID is the person's ID inside that channel (for Telegram, the user
	// ID, written as a string). The pair of channel and ID is unique.
	ID string `toml:"id"`
	// Update: this person may send /update and approve an update of
	// pullgate itself. Every approver may send the other commands, for
	// the instances whose approvers hold them.
	Update bool `toml:"update,omitempty"`
}

// normalizeChannels maps the old keys to one channel and one approver,
// or checks the new [[channel]] and [[approver]] tables. Then it fills
// TokenFile, ChatID and APIURL from the Telegram channel, which the
// listener uses.
func (c *Listener) normalizeChannels() error {
	legacy := c.OwnerID != 0 || c.ChatID != 0 || c.APIURL != "" || c.TokenFile != ""
	if legacy && (len(c.Channels) > 0 || len(c.Approvers) > 0) {
		return fmt.Errorf("%s: owner_id, chat_id, api_url and token_file are the old form of [[channel]] and [[approver]], and both forms are set. Fix: remove the old keys; pullgate doctor prints the new form", c.Path)
	}
	if legacy {
		switch {
		case c.OwnerID <= 0:
			return fmt.Errorf("%s: owner_id: it is missing. Fix: set the Telegram user ID of the owner", c.Path)
		case c.ChatID == 0:
			return fmt.Errorf("%s: chat_id: it is missing. Fix: set the chat ID (the private chat with the owner)", c.Path)
		}
		settings := map[string]any{"chat_id": c.ChatID}
		if c.APIURL != "" {
			settings["api_url"] = c.APIURL
		}
		c.Channels = []Channel{{Name: LegacyChannel, Plugin: ChannelTelegram, SecretFile: c.TokenFile, Settings: settings}}
		c.Approvers = []Approver{{Name: LegacyApprover, Channel: LegacyChannel, ID: strconv.FormatInt(c.OwnerID, 10), Update: true}}
		c.Legacy = true
	}
	switch {
	case len(c.Channels) == 0:
		return fmt.Errorf("%s: [[channel]]: there is none, so nobody can approve. Fix: add a [[channel]] with plugin = %q and an [[approver]] (README, section Configure)", c.Path, ChannelTelegram)
	case len(c.Channels) > MaxChannels:
		return fmt.Errorf("%s: [[channel]]: %d channels, but this pullgate runs at most %d. Fix: keep one [[channel]]", c.Path, len(c.Channels), MaxChannels)
	case len(c.Approvers) == 0:
		return fmt.Errorf("%s: [[approver]]: there is none, so nobody can approve. Fix: add an [[approver]] with name, channel and id", c.Path)
	case len(c.Approvers) > MaxApprovers:
		return fmt.Errorf("%s: [[approver]]: %d entries, at most %d", c.Path, len(c.Approvers), MaxApprovers)
	}
	names := map[string]bool{}
	for i := range c.Channels {
		ch := &c.Channels[i]
		key := fmt.Sprintf("%s: channel %d", c.Path, i+1)
		if !ValidName(ch.Name) {
			return fmt.Errorf("%s, name: %q is not a channel name. Fix: use [a-z0-9][a-z0-9-]{0,31}, such as \"telegram\"", key, ch.Name)
		}
		if names[ch.Name] {
			return fmt.Errorf("%s, name: %q is used twice. Fix: give each [[channel]] its own name", key, ch.Name)
		}
		names[ch.Name] = true
		if ch.Plugin != ChannelTelegram {
			return fmt.Errorf("%s, plugin: %q is not a channel that this pullgate runs. Fix: use %q", key, ch.Plugin, ChannelTelegram)
		}
		if s := ch.SecretFile; s != "" && (!filepath.IsAbs(s) || filepath.Clean(s) != s) {
			return fmt.Errorf("%s, secret_file: %q is not a clean absolute path", key, s)
		}
		b, err := json.Marshal(ch.Settings)
		if err != nil {
			return fmt.Errorf("%s, settings: cannot be sent as JSON: %w", key, err)
		}
		if len(b) > MaxChannelSettings {
			return fmt.Errorf("%s, settings: %d bytes as JSON, at most %d", key, len(b), MaxChannelSettings)
		}
		if err := c.telegramSettings(key, ch); err != nil {
			return err
		}
	}
	pairs := map[string]bool{}
	people := map[string]bool{}
	for i, a := range c.Approvers {
		key := fmt.Sprintf("%s: approver %d", c.Path, i+1)
		if !ValidName(a.Name) {
			return fmt.Errorf("%s, name: %q is not an approver name. Fix: use [a-z0-9][a-z0-9-]{0,31}, such as \"owner\"", key, a.Name)
		}
		if !names[a.Channel] {
			return fmt.Errorf("%s, channel: %q is not the name of a [[channel]]. Fix: name a [[channel]] of this file", key, a.Channel)
		}
		if !validTelegramID(a.ID) {
			return fmt.Errorf("%s, id: %q is not a Telegram user ID. Fix: write the user ID as a string of digits, such as id = \"123456789\"", key, a.ID)
		}
		if pairs[a.Channel+"\x00"+a.ID] {
			return fmt.Errorf("%s, id: the channel %s has this id twice. Fix: keep one [[approver]] for each person and channel", key, a.Channel)
		}
		pairs[a.Channel+"\x00"+a.ID] = true
		if people[a.Name+"\x00"+a.Channel] {
			return fmt.Errorf("%s, name: %s has two entries on the channel %s. Fix: keep one [[approver]] for each person and channel", key, a.Name, a.Channel)
		}
		people[a.Name+"\x00"+a.Channel] = true
	}
	switch c.ApprovalLevel {
	case "":
		c.ApprovalLevel = LevelChat
	case LevelChat:
	case LevelSigned:
		return fmt.Errorf("%s: approval_level: \"signed\" needs approvers with a passkey, and this pullgate cannot enroll one yet. Fix: use \"chat\", or remove the key", c.Path)
	default:
		return fmt.Errorf("%s: approval_level: %q is not a level. Fix: use \"chat\"", c.Path, c.ApprovalLevel)
	}
	return nil
}

// telegramSettings checks the settings of channel-telegram and fills
// the fields that the listener reads.
func (c *Listener) telegramSettings(key string, ch *Channel) error {
	var chat int64
	for k, v := range ch.Settings {
		switch k {
		case "chat_id":
			n, ok := v.(int64)
			if !ok || n == 0 {
				return fmt.Errorf("%s, settings: chat_id must be a number, not 0. Fix: set the chat ID (the private chat with the owner), such as chat_id = 123456789", key)
			}
			chat = n
		case "api_url":
			s, ok := v.(string)
			if !ok {
				return fmt.Errorf("%s, settings: api_url must be a string. Fix: remove it, or use \"https://api.telegram.org\"", key)
			}
			if err := CheckAPIURL(s, "https://api.telegram.org"); err != nil {
				return fmt.Errorf("%s, settings: api_url: %w", key, err)
			}
			c.APIURL = s
		default:
			return fmt.Errorf("%s, settings: %q is not a setting of %s. Fix: use chat_id and api_url only", key, k, ChannelTelegram)
		}
	}
	if chat == 0 {
		return fmt.Errorf("%s, settings: chat_id is missing. Fix: set the chat ID (the private chat with the owner)", key)
	}
	c.ChatID = chat
	c.TokenFile = ch.SecretFile
	return nil
}

// validTelegramID is a Telegram user ID: a positive number, as digits.
func validTelegramID(s string) bool {
	if s == "" || len(s) > 19 || s[0] == '0' {
		return false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return err == nil && n > 0
}

// ApproverFor returns the [[approver]] with the id on the channel, from
// all of listener.toml (not only a subset).
func (c *Listener) ApproverFor(channel, id string) (Approver, bool) {
	for _, a := range c.Approvers {
		if a.Channel == channel && a.ID == id {
			return a, true
		}
	}
	return Approver{}, false
}

// UpdateApprover returns the approver with the id on the channel when it
// may approve an update (update = true).
func (c *Listener) UpdateApprover(channel, id string) (Approver, bool) {
	a, ok := c.ApproverFor(channel, id)
	return a, ok && a.Update
}

// NewForm is the [[channel]] and [[approver]] text that replaces the old
// keys owner_id, chat_id, api_url and token_file. "" when the file uses
// the new form already.
func (c *Listener) NewForm() string {
	if !c.Legacy {
		return ""
	}
	ch, a := c.Channels[0], c.Approvers[0]
	var b strings.Builder
	b.WriteString("[[channel]]\nname = " + strconv.Quote(ch.Name) + "\nplugin = " + strconv.Quote(ch.Plugin) + "\n")
	if ch.SecretFile != "" {
		b.WriteString("secret_file = " + strconv.Quote(ch.SecretFile) + "\n")
	}
	keys := make([]string, 0, len(ch.Settings))
	for k := range ch.Settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b.WriteString("[channel.settings]\n")
	for _, k := range keys {
		switch v := ch.Settings[k].(type) {
		case int64:
			b.WriteString(k + " = " + strconv.FormatInt(v, 10) + "\n")
		case string:
			b.WriteString(k + " = " + strconv.Quote(v) + "\n")
		}
	}
	b.WriteString("\n[[approver]]\nname = " + strconv.Quote(a.Name) + "\nchannel = " + strconv.Quote(a.Channel) + "\nid = " + strconv.Quote(a.ID) + "\nupdate = true\n")
	return b.String()
}

// Approval is what root checks for each decision of one instance: the
// level, the channels it asks on, and the approvers of its subset on
// each channel (DESIGN.md section 30, "Root checks every decision").
type Approval struct {
	Level string
	// Channels are the channels that root asks on.
	Channels []string
	// byID is channel -> approver ID -> approver name, only the subset.
	byID map[string]map[string]string
	// inbox is the channel whose decisions come to the inbox of the
	// instance: the one channel of the host.
	inbox string
}

// Inbox is the channel whose decisions come to the inbox of the
// instance.
func (a *Approval) Inbox() string { return a.inbox }

// Approver returns the name of the approver with the id on the channel,
// when the channel is one of the instance's and the approver is in the
// instance's subset. Approver IDs match only within their own channel.
func (a *Approval) Approver(channel, id string) (string, bool) {
	if a == nil || id == "" {
		return "", false
	}
	n, ok := a.byID[channel][id]
	return n, ok
}

// IDs are the IDs of the approvers of the instance on the channel,
// sorted.
func (a *Approval) IDs(channel string) []string {
	if a == nil {
		return nil
	}
	ids := make([]string, 0, len(a.byID[channel]))
	for id := range a.byID[channel] {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// NewApproval is an Approval for tests and for callers that build it
// from known parts: approvers maps channel -> id -> name.
func NewApproval(level string, channels []string, approvers map[string]map[string]string) *Approval {
	in := ""
	if len(channels) > 0 {
		in = channels[0]
	}
	return &Approval{Level: level, Channels: channels, byID: approvers, inbox: in}
}

// ApprovalFor checks that the instance can approve with the channels and
// approvers of l, and returns what root checks for each decision. A
// config that cannot approve is an error, never a fallback.
func ApprovalFor(inst *Instance, l *Listener) (*Approval, error) {
	level := LevelChat
	if inst.ApprovalLevel == LevelSigned || l.ApprovalLevel == LevelSigned {
		level = LevelSigned
	}
	if level == LevelSigned {
		return nil, inst.errf("approval_level", "\"signed\" needs an approver of the instance with a passkey, and this pullgate cannot enroll one yet. Fix: use \"chat\", or remove the key")
	}
	known := map[string]bool{}
	for _, ap := range l.Approvers {
		known[ap.Name] = true
	}
	var subset map[string]bool
	if inst.Approvers != nil {
		subset = map[string]bool{}
		for _, n := range *inst.Approvers {
			if !known[n] {
				return nil, inst.errf("approvers", "%q is not the name of an [[approver]] in %s. Fix: name an approver of that file, or add the [[approver]]", n, l.Path)
			}
			subset[n] = true
		}
	}
	a := &Approval{Level: level, byID: map[string]map[string]string{}, inbox: l.Channels[0].Name}
	for _, ch := range l.Channels {
		// Every channel of this pullgate (channel-telegram) can show a
		// question and bring back a decision.
		ids := map[string]string{}
		for _, ap := range l.Approvers {
			if ap.Channel == ch.Name && (subset == nil || subset[ap.Name]) {
				ids[ap.ID] = ap.Name
			}
		}
		if len(ids) == 0 {
			continue
		}
		a.Channels = append(a.Channels, ch.Name)
		a.byID[ch.Name] = ids
	}
	if len(a.Channels) == 0 {
		return nil, inst.errf("approvers", "no approver of this instance is on a channel that can ask, so nobody can approve. Fix: add an [[approver]] of the instance to a [[channel]] in %s, or change approvers", l.Path)
	}
	return a, nil
}
