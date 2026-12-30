//go:build linux

// Package channeltelegram is channel-telegram, the Telegram approval
// channel that pullgate ships (DESIGN.md section 30): "pullgate plugin
// channel-telegram describe|serve". serve is the listener of section 9,
// with the same checks of a tap; it gets its config from root on stdin,
// as the channel contract says, and never reads listener.toml.
package channeltelegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/code6x/pullgate/internal/channel"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/listener"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/telegram"
)

// Version is what describe reports: the version of pullgate.
var Version = "dev"

// Describe is the answer of describe.
func Describe() plugin.Description {
	return plugin.Description{
		ID: channel.Telegram, Version: Version, Contract: channel.Type, ContractVersion: channel.ContractVersion,
		Operations: []string{plugin.Describe, channel.OpServe},
		Can:        []string{channel.CanQuestion, channel.CanDecision, channel.CanCommand, channel.CanNotice},
	}
}

// settings are the settings of channel-telegram in [[channel]].
type settings struct {
	ChatID       int64  `json:"chat_id"`
	PrivateChats bool   `json:"private_chats"`
	APIURL       string `json:"api_url"`
}

// Config is the listener config that serve builds from its data. It
// checks the settings again: the channel trusts root's checks of
// listener.toml no more than it must.
func Config(in channel.ServeIn) (*config.Listener, error) {
	var s settings
	dec := json.NewDecoder(bytes.NewReader(in.Settings))
	dec.DisallowUnknownFields()
	if len(in.Settings) == 0 || dec.Decode(&s) != nil {
		return nil, errors.New("the settings of the channel are not chat_id (or private_chats) and api_url. Fix: set [channel.settings] chat_id in listener.toml")
	}
	chat := s.ChatID
	switch {
	case s.PrivateChats && chat != 0:
		return nil, errors.New("the settings chat_id and private_chats = true are both set. Fix: keep one in [channel.settings] of listener.toml")
	case !s.PrivateChats && chat == 0:
		return nil, errors.New("the setting chat_id is not a number, or is 0. Fix: set chat_id in [channel.settings] of listener.toml, or private_chats = true")
	}
	if s.APIURL == "" {
		s.APIURL = "https://api.telegram.org"
	}
	if err := config.CheckAPIURL(s.APIURL, "https://api.telegram.org"); err != nil {
		return nil, fmt.Errorf("the setting api_url: %w", err)
	}
	if in.SecretFile == "" {
		return nil, errors.New("the channel has no secret_file. Fix: set secret_file in the [[channel]] of listener.toml, or give the unit a systemd credential named bot-token")
	}
	c := &config.Listener{
		TokenFile: in.SecretFile, ChatID: chat, PrivateChats: s.PrivateChats, APIURL: s.APIURL,
		Instances: in.Instances, SpoolDir: in.SpoolDir, StateFile: in.StateFile,
		Channels: []config.Channel{{Name: in.Channel, Plugin: channel.Telegram}},
	}
	if in.HostCheck {
		// Only its presence counts here: the listener sends the notices
		// of the spool folder _host. Root alone reads the real table.
		c.HostCheck = &config.HostCheck{}
	}
	// Only the switch: root checks the opt-in and telegram_allow itself.
	c.Add.Telegram = in.AddFields
	for _, a := range in.Approvers {
		c.Approvers = append(c.Approvers, config.Approver{Name: a.Name, Channel: in.Channel, ID: a.ID, Update: a.Update, Reboot: a.Reboot})
	}
	return c, nil
}

// Serve runs "pullgate plugin channel-telegram OP" and returns the exit
// code. serve runs until ctx ends.
func Serve(ctx context.Context, log *slog.Logger, op string, stdin io.Reader, stdout, stderr io.Writer) int {
	fail := func(code int, format string, a ...any) int {
		_, _ = fmt.Fprintf(stderr, format+"\n", a...)
		return code
	}
	switch op {
	case plugin.Describe:
		if _, err := channel.ReadRequest(stdin, op); err != nil {
			return fail(2, "%s", err)
		}
		if err := json.NewEncoder(stdout).Encode(Describe()); err != nil {
			return fail(2, "write the answer: %v", err)
		}
		return 0
	case channel.OpServe:
	default:
		return fail(2, "unknown operation %q", plugin.CleanReason(op))
	}
	in, err := channel.ReadServeIn(stdin)
	if err != nil {
		return fail(2, "%s", err)
	}
	euid := os.Geteuid()
	if euid == 0 || os.Getegid() == 0 {
		return fail(78, "channel-telegram must not run as root, nor with the group root (rule 4). Fix: give the channel its own user in the catalog; pullgate channel-exec starts it")
	}
	cfg, err := Config(in)
	if err != nil {
		return fail(78, "%s", err)
	}
	tok, err := cfg.ReadToken(uint32(euid)) //nolint:gosec // a uid fits
	if err != nil {
		return fail(78, "the bot token: %s", err)
	}
	l := &listener.Listener{Cfg: cfg, TG: telegram.New(cfg.APIURL, tok), Log: log, NoUpdate: in.NoUpdate}
	if err := l.Load(); err != nil {
		return fail(1, "%s", err)
	}
	log.Info("listening", "channel", in.Channel, "instances", cfg.Instances)
	if err := l.Run(ctx); err != nil {
		return fail(1, "%s", err)
	}
	return 0
}
