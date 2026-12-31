package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/code6x/pullgate/internal/passkey"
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

// channelPluginRE is the form of a full plugin ID (plugin.ValidID; that
// package imports this one).
var channelPluginRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}/[a-z0-9][a-z0-9-]{0,62}$`)

// approverIDRE is the form of a person's ID inside a channel that is not
// channel-telegram: an account name, a number, an e-mail or a chat
// address. It has no space, quote, control character or HTML character,
// so it is safe in a log line and in a message.
var approverIDRE = regexp.MustCompile(`^[A-Za-z0-9@+_.:=/-]{1,128}$`)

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

// MaxChannels is the most channels of one host. The first runs in
// pullgate-listen.service, each other one in
// pullgate-channel@NAME.service.
const MaxChannels = 4

// ChannelsDir is the folder of the spool of every channel but the first:
// SPOOL/_channels/N/INSTANCE/{outbox,inbox,check,receipts}, where N is
// the place of the [[channel]] in listener.toml (2 to MaxChannels). The
// first channel keeps SPOOL/INSTANCE, as before more channels. "_"
// starts no instance name. A number, not the name: the path units watch
// fixed paths (systemd cannot watch a glob in the middle of a path).
const ChannelsDir = "_channels"

// ChannelSpool is the spool folder of the channel with the index i of
// listener.toml: base for the first, base/_channels/(i+1) for the others.
func ChannelSpool(base string, i int) string {
	if i == 0 {
		return base
	}
	return filepath.Join(base, ChannelsDir, strconv.Itoa(i+1))
}

// ChannelStateFile is the state file of the channel with the index i:
// state_file for the first, and for the others state.json in the folder
// pullgate-channel-NAME next to its folder (the StateDirectory of
// pullgate-channel@NAME.service).
func (c *Listener) ChannelStateFile(i int) string {
	if i == 0 {
		return c.StateFile
	}
	return filepath.Join(filepath.Dir(filepath.Dir(c.StateFile)), "pullgate-channel-"+c.Channels[i].Name, "state.json")
}

// ChannelUser is the user of the channel with the index i:
// updates.listener_user for the first channel, and pullgate-NAME for each
// other one, the User= of pullgate-channel@NAME.service (so the unit's
// credential and state folder belong to it).
func (c *Listener) ChannelUser(i int) string {
	if i == 0 {
		return c.Updates.ListenerUser
	}
	return ChannelUserPrefix + c.Channels[i].Name
}

// ChannelOfUser is the channel that runs as user. A new instance must not
// get such a check user: a check runs code of a commit before the tap,
// and could write the decisions of that channel, so root would refuse
// every channel of the host (plugin.DistinctChannels).
func (c *Listener) ChannelOfUser(user string) (string, bool) {
	for i := range c.Channels {
		if c.ChannelUser(i) == user {
			return c.Channels[i].Name, true
		}
	}
	return "", false
}

// ChannelUserPrefix starts the user of every channel after the first.
const ChannelUserPrefix = "pullgate-"

// maxUserName is the longest user name that useradd makes.
const maxUserName = 32

// MaxApprovers is the most [[approver]] entries of one host.
const MaxApprovers = 32

// MaxChannelSettings is the largest settings of one channel, as JSON.
const MaxChannelSettings = 4096

// Channel is one [[channel]] of listener.toml.
type Channel struct {
	// Name is the local name of the channel. It has the rules of an
	// instance name.
	Name string `toml:"name"`
	// Plugin is the full plugin ID: ChannelTelegram, or on Linux any
	// plugin of the type channel in plugins.toml. pullgate channel-exec
	// and root (plugin.BadChannels) check it against the catalog.
	Plugin string `toml:"plugin"`
	// SecretFile is the channel's secret (the bot token), a file that
	// only the channel's user can read. Root never reads it, except
	// during pullgate approver pair, pullgate doctor --telegram and
	// pullgate bootstrap --add with a new deploy key (DESIGN.md sections
	// 30, 18 and 17). Empty: the
	// systemd credential bot-token of the unit.
	SecretFile string `toml:"secret_file,omitempty"`
	// Settings go to the channel as they are. channel-telegram knows
	// chat_id (or private_chats) and api_url, which the loader checks.
	// The settings of any other plugin are not read here: its serve
	// checks them.
	Settings map[string]any `toml:"settings,omitempty"`
	// User is the channel's own user, which owns its spool folders and
	// runs it: updates.listener_user for the first channel, pullgate-NAME
	// for each other one. It may be left out; when it is set, it must be
	// that user.
	User string `toml:"user,omitempty"`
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
	// Reboot: this person may send /reboot and tap "Reboot now"
	// (DESIGN.md section 33). Only listener.toml sets it.
	Reboot bool `toml:"reboot,omitempty"`
}

// normalizeChannels maps the old keys to one channel and one approver,
// or checks the new [[channel]] and [[approver]] tables. Then it fills
// TokenFile from the first channel, and ChatID, PrivateChats and APIURL
// too when it is channel-telegram.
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
		c.Approvers = []Approver{{Name: LegacyApprover, Channel: LegacyChannel, ID: strconv.FormatInt(c.OwnerID, 10), Update: true, Reboot: true}}
		c.Legacy = true
	}
	switch {
	case len(c.Channels) == 0:
		return fmt.Errorf("%s: [[channel]]: there is none, so nobody can approve. Fix: add a [[channel]] with plugin = %q and an [[approver]] (README, section Configure)", c.Path, ChannelTelegram)
	case len(c.Channels) > MaxChannels:
		return fmt.Errorf("%s: [[channel]]: %d channels, but this pullgate runs at most %d. Fix: keep at most %d [[channel]] tables", c.Path, len(c.Channels), MaxChannels, MaxChannels)
	case len(c.Approvers) == 0:
		return fmt.Errorf("%s: [[approver]]: there is none, so nobody can approve. Fix: add an [[approver]] with name, channel and id", c.Path)
	case len(c.Approvers) > MaxApprovers:
		return fmt.Errorf("%s: [[approver]]: %d entries, at most %d", c.Path, len(c.Approvers), MaxApprovers)
	}
	names := map[string]bool{}
	telegram := map[string]bool{}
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
		telegram[ch.Name] = ch.Plugin == ChannelTelegram
		if !channelPluginRE.MatchString(ch.Plugin) {
			return fmt.Errorf("%s, plugin: %q is not a full plugin ID. Fix: use %q, or the id of a [[plugin]] with type = \"channel\" in plugins.toml", key, ch.Plugin, ChannelTelegram)
		}
		if runtime.GOOS == "windows" && !telegram[ch.Name] {
			return fmt.Errorf("%s, plugin: %q does not run on Windows: the agent has only the Telegram channel built in. Fix: use %q", key, ch.Plugin, ChannelTelegram)
		}
		if s := ch.SecretFile; s != "" && (!filepath.IsAbs(s) || filepath.Clean(s) != s) {
			return fmt.Errorf("%s, secret_file: %s. Fix: give the full path of a file of the channel's user, or remove the key", key, NotASecretPath)
		}
		b, err := json.Marshal(ch.Settings)
		if err != nil {
			return fmt.Errorf("%s, settings: cannot be sent as JSON: %w", key, err)
		}
		if len(b) > MaxChannelSettings {
			return fmt.Errorf("%s, settings: %d bytes as JSON, at most %d", key, len(b), MaxChannelSettings)
		}
		if telegram[ch.Name] {
			if err := c.telegramSettings(key, ch, i == 0); err != nil {
				return err
			}
		}
		if i == 0 {
			c.TokenFile = ch.SecretFile
		}
		if i > 0 {
			if len(ChannelUserPrefix+ch.Name) > maxUserName {
				return fmt.Errorf("%s, name: %q is too long for the user %s%s of its unit (at most %d characters). Fix: use a shorter name", key, ch.Name, ChannelUserPrefix, ch.Name, maxUserName)
			}
			if ch.User != "" && ch.User != ChannelUserPrefix+ch.Name {
				return fmt.Errorf("%s, user: %q, but the channel runs as %s%s, the user of pullgate-channel@%s.service. Fix: remove user, or set it to %q", key, ch.User, ChannelUserPrefix, ch.Name, ch.Name, ChannelUserPrefix+ch.Name)
			}
			for j := range i {
				if ch.SecretFile != "" && filepath.Clean(ch.SecretFile) == filepath.Clean(c.Channels[j].SecretFile) {
					return fmt.Errorf("%s, secret_file: it is the secret of the channel %s. Fix: give each channel its own secret", key, c.Channels[j].Name)
				}
			}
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
		if telegram[a.Channel] && !validTelegramID(a.ID) {
			return fmt.Errorf("%s, id: %q is not a Telegram user ID. Fix: write the user ID as a string of digits, such as id = \"123456789\"", key, a.ID)
		}
		if !approverIDRE.MatchString(a.ID) {
			return fmt.Errorf("%s, id: %q is not the ID of a person inside a channel. Fix: write the ID as the channel plugin says, with 1 to 128 of the characters A-Z a-z 0-9 @ + _ . : = / -", key, a.ID)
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
	if err := c.checkPasskeys(); err != nil {
		return err
	}
	switch c.ApprovalLevel {
	case "":
		c.ApprovalLevel = LevelChat
	case LevelChat:
	case LevelSigned:
		if len(c.Passkeys) == 0 {
			return fmt.Errorf("%s: approval_level: \"signed\" needs an approver with a passkey, and there is no [[passkey]]. Fix: add [signing], enroll a passkey with pullgate approver add, or use \"chat\"", c.Path)
		}
	default:
		return fmt.Errorf("%s: approval_level: %q is not a level. Fix: use \"chat\" or \"signed\"", c.Path, c.ApprovalLevel)
	}
	return nil
}

// Signing is [signing] of listener.toml: the relying party of the
// passkeys (DESIGN.md section 30, "Assurance levels").
type Signing struct {
	// RPID is the relying party ID: a domain that the owner controls.
	RPID string `toml:"rp_id"`
	// Origin is the exact origin of the signing page: https://NAME, the
	// relying party ID or a name under it.
	Origin string `toml:"origin"`
	// Page is the URL of the signing page (contrib/signing-page), on
	// Origin.
	Page string `toml:"page"`
	// RefuseSyncedPasskeys refuses a synced passkey (the flag BE).
	RefuseSyncedPasskeys bool `toml:"refuse_synced_passkeys"`
}

// Relying is the relying party for the checks of a signature.
func (s *Signing) Relying() passkey.Relying {
	if s == nil {
		return passkey.Relying{}
	}
	return passkey.Relying{RPID: s.RPID, Origin: s.Origin, RefuseSynced: s.RefuseSyncedPasskeys}
}

// Passkey is one [[passkey]] of listener.toml: a passkey of one
// [[approver]], enrolled on the host by pullgate approver add. A channel
// never takes part in it.
type Passkey struct {
	// Approver and Channel name the [[approver]].
	Approver string `toml:"approver"`
	Channel  string `toml:"channel"`
	// CredentialID is base64url.
	CredentialID string `toml:"credential_id"`
	// Alg is "ES256" or "Ed25519".
	Alg string `toml:"alg"`
	// PublicKey is base64 of the PKIX DER form of the key.
	PublicKey string `toml:"public_key"`
}

// MaxPasskeys is the most [[passkey]] entries of one host.
const MaxPasskeys = 64

// checkPasskeys checks [signing] and every [[passkey]].
func (c *Listener) checkPasskeys() error {
	if s := c.Signing; s != nil {
		if err := s.Relying().Check(); err != nil {
			return fmt.Errorf("%s: [signing]: %w. Fix: set rp_id = \"example.com\" and origin = \"https://approve.example.com\"", c.Path, err)
		}
		u, err := url.Parse(s.Page)
		if err != nil || u.Scheme+"://"+u.Host != s.Origin || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return fmt.Errorf("%s: [signing] page: %q is not a page on the origin %s. Fix: give the URL of the signing page, such as \"%s/sign.html\"", c.Path, s.Page, s.Origin, s.Origin)
		}
	}
	if len(c.Passkeys) == 0 {
		return nil
	}
	if c.Signing == nil {
		return fmt.Errorf("%s: [[passkey]]: there is no [signing]. Fix: add [signing] with rp_id, origin and page", c.Path)
	}
	if len(c.Passkeys) > MaxPasskeys {
		return fmt.Errorf("%s: [[passkey]]: %d entries, at most %d", c.Path, len(c.Passkeys), MaxPasskeys)
	}
	c.creds = map[string]map[string][]passkey.Credential{}
	ids := map[string]bool{}
	for i, p := range c.Passkeys {
		key := fmt.Sprintf("%s: passkey %d", c.Path, i+1)
		var ap *Approver
		for j := range c.Approvers {
			if c.Approvers[j].Name == p.Approver && c.Approvers[j].Channel == p.Channel {
				ap = &c.Approvers[j]
			}
		}
		if ap == nil {
			return fmt.Errorf("%s: approver %q on channel %q is not an [[approver]]. Fix: name the approver and the channel of an [[approver]], or remove the passkey", key, p.Approver, p.Channel)
		}
		cr, err := passkey.ParseCredential(p.CredentialID, p.Alg, p.PublicKey)
		if err != nil {
			return fmt.Errorf("%s: %w. Fix: enroll the passkey again with pullgate approver add", key, err)
		}
		if ids[string(cr.ID)] {
			return fmt.Errorf("%s: credential_id is used twice. Fix: keep one [[passkey]] for each key", key)
		}
		ids[string(cr.ID)] = true
		if c.creds[ap.Channel] == nil {
			c.creds[ap.Channel] = map[string][]passkey.Credential{}
		}
		c.creds[ap.Channel][ap.ID] = append(c.creds[ap.Channel][ap.ID], cr)
	}
	return nil
}

// Credentials are the passkeys of the approver with the id on the
// channel.
func (c *Listener) Credentials(channel, id string) []passkey.Credential {
	return c.creds[channel][id]
}

// telegramSettings checks the settings of channel-telegram and fills
// the fields that the listener reads.
func (c *Listener) telegramSettings(key string, ch *Channel, first bool) error {
	var chat int64
	private := false
	for k, v := range ch.Settings {
		switch k {
		case "private_chats":
			b, ok := v.(bool)
			if !ok {
				return fmt.Errorf("%s, settings: private_chats must be true or false. Fix: set private_chats = true, or remove it and set chat_id", key)
			}
			private = b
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
			if first {
				c.APIURL = s
			}
		default:
			return fmt.Errorf("%s, settings: %q is not a setting of %s. Fix: use chat_id (or private_chats) and api_url only", key, k, ChannelTelegram)
		}
	}
	switch {
	case private && chat != 0:
		return fmt.Errorf("%s, settings: chat_id and private_chats = true are both set. Fix: keep one: chat_id for one chat (private or a group), or private_chats = true to ask each approver in their own private chat", key)
	case !private && chat == 0:
		return fmt.Errorf("%s, settings: chat_id is missing. Fix: set the chat ID (the private chat with the owner), or set private_chats = true", key)
	}
	if first {
		// The fields of the first channel, as the old keys had them.
		c.ChatID = chat
		c.PrivateChats = private
	}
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

// RebootApprover returns the approver with the id on the channel when it
// may ask for a reboot of the host (reboot = true).
func (c *Listener) RebootApprover(channel, id string) (Approver, bool) {
	a, ok := c.ApproverFor(channel, id)
	return a, ok && a.Reboot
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
	b.WriteString("\n[[approver]]\nname = " + strconv.Quote(a.Name) + "\nchannel = " + strconv.Quote(a.Channel) + "\nid = " + strconv.Quote(a.ID) + "\nupdate = true\nreboot = true\n")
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
	// Relying is the relying party of the passkeys, and Page the URL of
	// the signing page ([signing]). Empty when the host has none.
	Relying passkey.Relying
	Page    string
	// creds is channel -> approver ID -> passkeys, only the subset.
	creds map[string]map[string][]passkey.Credential
}

// Credentials are the passkeys of the approver with the id on the
// channel, when the approver is in the subset of the instance.
func (a *Approval) Credentials(channel, id string) []passkey.Credential {
	if a == nil {
		return nil
	}
	if _, ok := a.byID[channel][id]; !ok {
		return nil
	}
	return a.creds[channel][id]
}

// WithPasskeys sets the relying party, the page and the passkeys, for
// tests: creds maps channel -> approver ID -> keys.
func (a *Approval) WithPasskeys(r passkey.Relying, page string, creds map[string]map[string][]passkey.Credential) *Approval {
	a.Relying, a.Page, a.creds = r, page, creds
	return a
}

// Inbox is the first channel of the host: its spool is SPOOL/INSTANCE.
func (a *Approval) Inbox() string { return a.inbox }

// Uses is true when the instance has an approver on the channel.
func (a *Approval) Uses(channel string) bool {
	if a == nil {
		return false
	}
	_, ok := a.byID[channel]
	return ok
}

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
	if inst.Config != nil {
		// A tap there may change who approves: only for those who may
		// update pullgate itself (DESIGN.md section 38).
		for _, ap := range l.Approvers {
			if (subset == nil || subset[ap.Name]) && !ap.Update {
				return nil, inst.errf("approvers", "the [[approver]] %s on the channel %s has no update = true, so they may not approve the config of the host. Fix: name only approvers with update = true in approvers of this instance", ap.Name, ap.Channel)
			}
		}
	}
	a := &Approval{Level: level, byID: map[string]map[string]string{}, inbox: l.Channels[0].Name, creds: l.creds}
	if l.Signing != nil {
		a.Relying, a.Page = l.Signing.Relying(), l.Signing.Page
	}
	for _, ch := range l.Channels {
		// Every channel that runs can show a question and bring back a
		// decision: channel-exec does not start one whose describe does
		// not say so, and root leaves out a channel whose plugin does not
		// pass the checks of the catalog (plugin.BadChannels).
		ids := map[string]string{}
		keys := false
		for _, ap := range l.Approvers {
			if ap.Channel == ch.Name && (subset == nil || subset[ap.Name]) {
				ids[ap.ID] = ap.Name
				keys = keys || len(l.creds[ch.Name][ap.ID]) > 0
			}
		}
		if len(ids) == 0 {
			continue
		}
		// Every approver of the subset may send commands, which never
		// need "signed"; root asks only on a channel where one of them
		// can sign.
		a.byID[ch.Name] = ids
		if level == LevelSigned && !keys {
			continue
		}
		a.Channels = append(a.Channels, ch.Name)
	}
	if len(a.Channels) == 0 && level == LevelSigned {
		return nil, inst.errf("approval_level", "\"signed\" needs an approver of this instance with a passkey, on a channel that can ask, and there is none. Fix: enroll a passkey with pullgate approver add for an approver of the instance, or use \"chat\"")
	}
	if len(a.Channels) == 0 {
		return nil, inst.errf("approvers", "no approver of this instance is on a channel that can ask, so nobody can approve. Fix: add an [[approver]] of the instance to a [[channel]] in %s, or change approvers", l.Path)
	}
	return a, nil
}

// UpdateLevel is the level of an update of pullgate itself: the highest
// level of any instance on the host, and the floor of listener.toml
// (DESIGN.md section 30, "Update and level"). An instance config that
// cannot be read counts as "signed" (fail closed), and comes back as an
// error to log.
func (c *Listener) UpdateLevel(uid uint32) (string, []error) {
	level := LevelChat
	if c.ApprovalLevel == LevelSigned {
		level = LevelSigned
	}
	var errs []error
	// Every instance config of the folder, also one that listener.toml
	// does not list: root runs it all the same.
	names := slices.Clone(c.Instances)
	found, err := InstanceNames(filepath.Dir(c.Path))
	if err != nil {
		errs = append(errs, fmt.Errorf("the update needs the level signed until the folder %s can be read: %w", filepath.Dir(c.Path), err))
		level = LevelSigned
	}
	for _, n := range found {
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	for _, n := range names {
		inst, err := Load(filepath.Dir(c.Path), n, uid)
		if err != nil {
			errs = append(errs, fmt.Errorf("the update needs the level signed until the config of %s can be read: %w", n, err))
			level = LevelSigned
			continue
		}
		if inst.ApprovalLevel == LevelSigned {
			level = LevelSigned
		}
	}
	return level, errs
}

// UsePasskeys sets [signing] and the [[passkey]] entries, and checks
// them as the loader does (for callers that build a Listener in code,
// such as tests).
func (c *Listener) UsePasskeys(s *Signing, ps []Passkey) error {
	c.Signing, c.Passkeys = s, ps
	return c.checkPasskeys()
}
