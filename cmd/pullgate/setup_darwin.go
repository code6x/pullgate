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
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gate"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/macos"
	"github.com/code6x/pullgate/internal/pairing"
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
	api := flags.String("api-url", telegramAPI, "") // tests: a fake Telegram on 127.0.0.1
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || !config.ValidName(*name) || *name == "listener" || !filepath.IsAbs(*apply) {
		return errors.New("the setup options are not complete. Fix: pass --instance NAME --repo URL --apply ABSOLUTE_SCRIPT; nobody types an ID, the pairing finds it")
	}
	// As bootstrap on Linux (THREAT-MODEL.md T21): a pasted command cannot
	// send the token and the pairing to another server.
	if *api != telegramAPI {
		if err := config.CheckAPIURL(*api, telegramAPI); err != nil || !strings.HasPrefix(*api, "http://127.0.0.1:") {
			return fmt.Errorf("--api-url takes only %s, or a test server on http://127.0.0.1:PORT. Fix: leave it out", telegramAPI)
		}
	}
	if local, err := gitx.LocalPath(*repo); err != nil {
		return fmt.Errorf("--repo: %w", err)
	} else if local == "" && (*key == "" || *hosts == "") {
		return fmt.Errorf("--repo is an ssh url, so it needs --deploy-key FILE and --known-hosts FILE. Fix: make a key that can only read the repo, and put both files in %s as root", root)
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
	scriptText, err := readScript(*apply)
	if err != nil {
		return err
	}
	if !bytes.HasPrefix(scriptText, []byte("#!/")) {
		return fmt.Errorf("%s does not start with #!/ and the path of its interpreter. Fix: start it with #!/bin/sh, for example", *apply)
	}
	token, err := promptToken(ctx, in, out)
	if err != nil {
		return err
	}
	tg := telegram.New(*api, token)
	tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	me, err := tg.GetMe(tctx) // no error of telegram holds the token
	if err != nil {
		return fmt.Errorf("the token does not work: %w. Fix: check the network, and copy the token from BotFather again", err)
	}
	owner, chat, err := pairing.Pair(ctx, tg, pairing.Options{
		Stop: "make sure that no other program uses this bot",
		Bot:  me.Username, TTL: 10 * time.Minute, Poll: 25, Now: time.Now, Again: "pullgate setup",
		Say: func(format string, a ...any) { _, _ = fmt.Fprintf(out, format+"\n", a...) },
	})
	if err != nil {
		return err
	}
	settings := map[string]any{"chat_id": chat}
	if *api != telegramAPI {
		settings["api_url"] = *api
	}
	listenerCfg, err := encodeTOML(map[string]any{
		"instances": []string{*name},
		"channel":   []map[string]any{{"name": config.LegacyChannel, "plugin": config.ChannelTelegram, "settings": settings}},
		"approver":  []map[string]any{{"name": config.LegacyApprover, "channel": config.LegacyChannel, "id": strconv.FormatInt(owner, 10), "update": true}},
	})
	if err != nil {
		return err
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
		{script, scriptText, 0o700},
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

// readScript reads the script that setup copies. Its owner may be the user
// who runs sudo, but no other user may be able to change it.
func readScript(p string) ([]byte, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // the path that root gave
	if err != nil {
		return nil, fmt.Errorf("read the apply script: %w. Fix: give the path of the script itself, not of a link", err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o022 != 0 || fi.Size() > 1<<20 {
		return nil, fmt.Errorf("the apply script %s is not a regular file of at most 1 MiB that only its owner can change. Fix: chmod go-w %s", p, p)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if owner := strconv.Itoa(int(st.Uid)); !ok || (st.Uid != 0 && int(st.Uid) != os.Geteuid() && owner != os.Getenv("SUDO_UID")) {
		return nil, fmt.Errorf("the apply script %s belongs to another user (uid %s). Fix: check what is in it, then sudo chown root %s", p, owner, p)
	}
	if err := safedir.CheckMore(p); err != nil {
		return nil, fmt.Errorf("the apply script: %w", err)
	}
	return io.ReadAll(f)
}

var tokenRE = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]{20,}$`)

// promptToken reads the bot token from the terminal in, without echo. No
// error holds what was typed.
func promptToken(ctx context.Context, in *os.File, out io.Writer) (string, error) {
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
	// Ctrl-C ends the wait: the read itself does not see it.
	var line string
	read := make(chan error, 1)
	go func() {
		var err error
		line, err = bufio.NewReader(io.LimitReader(in, 256)).ReadString('\n')
		read <- err
	}()
	select {
	case <-ctx.Done():
		return "", errors.New("the setup was stopped. Nothing was written")
	case err = <-read:
	}
	if err != nil {
		return "", errors.New("the bot token was not read. Fix: paste it on one line, then press Enter")
	}
	token := strings.TrimSpace(line)
	if !tokenRE.MatchString(token) {
		return "", errors.New("this is not a bot token (it should look like 123456:ABC-...). Fix: copy the token from BotFather again")
	}
	return token, nil
}
