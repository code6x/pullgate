package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gate"
	"github.com/code6x/pullgate/internal/macos"
	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/telegram"
	"github.com/code6x/pullgate/internal/tty"
)

const telegramAPI = "https://api.telegram.org"

// setup is "pullgate setup": the users, the first instance and the bot
// token. It writes nothing until every check passed, and never changes a
// file that is there.
func setup(ctx context.Context, root string, args []string, in *os.File, out io.Writer) error {
	flags := flag.NewFlagSet("setup", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	name := flags.String("instance", "", "")
	repo := flags.String("repo", "", "")
	branch := flags.String("branch", "main", "")
	apply := flags.String("apply", "", "")
	key := flags.String("deploy-key", "", "")
	hosts := flags.String("known-hosts", "", "")
	owner := flags.Int64("owner-id", 0, "")
	chat := flags.Int64("chat-id", 0, "")
	api := flags.String("api-url", telegramAPI, "") // tests: a fake Telegram on 127.0.0.1
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || !config.ValidName(*name) || *name == "listener" ||
		*owner <= 0 || *chat != *owner || !filepath.IsAbs(*apply) {
		return errors.New("the setup options are not complete. Fix: pass --instance NAME --repo URL --apply ABSOLUTE_SCRIPT --owner-id ID --chat-id ID (a private chat with the bot has the ID of its user)")
	}
	if err := config.CheckAPIURL(*api, telegramAPI); err != nil {
		return fmt.Errorf("--api-url: %w", err)
	}
	if err := initialize(root); err != nil {
		return err
	}
	lock, err := (state.Dir{Path: root}).Lock(false)
	if err != nil {
		return fmt.Errorf("setup: %w. Fix: stop the agent first (pullgate stop)", err)
	}
	defer func() { _ = lock.Close() }()
	cfgPath := filepath.Join(root, *name+".toml")
	listenerPath := filepath.Join(root, "listener.toml")
	script := filepath.Join(root, *name+"-apply")
	tokenPath := filepath.Join(root, "bot-token")
	for _, p := range []string{cfgPath, listenerPath, script, tokenPath} {
		if _, err := os.Lstat(p); err == nil {
			return fmt.Errorf("%s is there already. Fix: edit the config as root (sudo), or remove the file for a new setup", p)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	repoCfg := map[string]any{"url": *repo, "branch": *branch}
	if *key != "" || *hosts != "" {
		repoCfg["deploy_key"], repoCfg["known_hosts"] = *key, *hosts
	}
	instance, err := encodeTOML(map[string]any{"repo": repoCfg, "commands": map[string]any{"apply": []string{script}}})
	if err != nil {
		return err
	}
	if _, err := config.Parse(cfgPath, *name, instance); err != nil {
		return err
	}
	for flagName, p := range map[string]string{"--deploy-key": *key, "--known-hosts": *hosts} {
		if p == "" {
			continue
		}
		err := safedir.CheckParents(filepath.Dir(p), 0)
		if err == nil {
			err = safedir.CheckFile(p, 0, flagName == "--deploy-key")
		}
		if err != nil {
			return fmt.Errorf("%s: %w. Fix: copy it as root into %s (sudo install -o root -g wheel -m 600 FILE %s/)", flagName, err, root, root)
		}
	}
	lc := map[string]any{
		"instances": []string{*name},
		"channel":   []map[string]any{{"name": config.LegacyChannel, "plugin": config.ChannelTelegram, "settings": map[string]any{"chat_id": *chat}}},
		"approver":  []map[string]any{{"name": config.LegacyApprover, "channel": config.LegacyChannel, "id": strconv.FormatInt(*owner, 10), "update": true}},
	}
	if *api != telegramAPI {
		lc["channel"].([]map[string]any)[0]["settings"].(map[string]any)["api_url"] = *api
	}
	listenerCfg, err := encodeTOML(lc)
	if err != nil {
		return err
	}
	scriptText, err := os.ReadFile(*apply)
	if err != nil {
		return fmt.Errorf("read the apply script: %w. Fix: give the path of a script that root can read", err)
	}
	if !bytes.HasPrefix(scriptText, []byte("#!/")) {
		return fmt.Errorf("%s does not start with #!/ and the path of its interpreter. Fix: start it with #!/bin/sh, for example", *apply)
	}
	token, err := promptToken(in, out)
	if err != nil {
		return err
	}
	tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	info, err := telegram.New(*api, token).GetChat(tctx, *chat)
	if err != nil || info.Type != "private" || info.ID != *owner {
		return errors.New("Telegram does not confirm the private chat with the bot. Fix: send /start to the bot in Telegram, and check the ID and the token")
	}
	for _, u := range []string{config.DefaultListenerUser, config.DefaultCheckUser} {
		if err := macos.EnsureUser(ctx, u); err != nil {
			return err
		}
	}
	var written []string
	for _, f := range []struct {
		path string
		data []byte
		mode os.FileMode
	}{
		{script, scriptText, 0o755},
		{tokenPath, []byte(token + "\n"), 0o600},
		{cfgPath, instance, 0o644},
		{listenerPath, listenerCfg, 0o644},
	} {
		if err := state.WriteFileAtomic(f.path, f.data, f.mode); err != nil {
			for _, p := range written {
				err = errors.Join(err, os.Remove(p))
			}
			return err
		}
		written = append(written, f.path)
	}
	if _, err := gate.ResolveOwners(config.DefaultListenerUser); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "Setup is done. Next: pullgate doctor, then pullgate start.")
	return err
}

func encodeTOML(v map[string]any) ([]byte, error) {
	var b bytes.Buffer
	err := toml.NewEncoder(&b).Encode(v)
	return b.Bytes(), err
}

var tokenRE = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]{20,}$`)

// promptToken reads the bot token from the terminal in, without echo. No
// error holds what was typed.
func promptToken(in *os.File, out io.Writer) (string, error) {
	if !tty.Is(in) {
		return "", errors.New("the bot token is read only from a terminal. Fix: run pullgate setup in Terminal, with no pipe")
	}
	putBack, err := tty.HideInput(in)
	if err != nil {
		return "", fmt.Errorf("turn off the echo of the terminal: %w. The token was not asked. Fix: run pullgate setup in Terminal", err)
	}
	defer func() {
		putBack()
		_, _ = fmt.Fprintln(out)
	}()
	_, _ = fmt.Fprint(out, "Bot token (it is not shown): ")
	line, err := bufio.NewReader(io.LimitReader(in, 256)).ReadString('\n')
	if err != nil {
		return "", errors.New("the bot token was not read. Fix: paste it on one line, then press Enter")
	}
	token := strings.TrimSpace(line)
	if !tokenRE.MatchString(token) {
		return "", errors.New("this is not a bot token (it should look like 123456:ABC-...). Fix: copy the token from BotFather again")
	}
	return token, nil
}
