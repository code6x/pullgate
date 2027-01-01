# pullgate

pullgate lets a Linux, macOS or Windows host change only through its own
updates. The host pulls a git repo by itself. It applies a new commit only after its owner
taps **Apply** on a Telegram question that names that exact commit. Then
the host applies it, with a health check and a rollback or a hold.

- **The gate lives on the host.** What runs, who may approve and which paths
  get a warning come from `/etc/pullgate`, never from the repo. A commit
  cannot change the gate.
- **One exact commit.** The question shows a short SHA at the top and the
  full SHA once, on its last line. Apply applies only that full SHA, even
  when a newer commit arrives in between.
- **No code from the new commit runs before Apply.** Optional `check` and
  `summary` commands read the commit as data, as an unprivileged user.
- **The listener opens no port.** On Linux it is the approval channel
  channel-telegram: root checks it and hides its own files from it, then
  it runs as its own user and holds the bot token. So it does on macOS. On
  Windows it runs inside the SYSTEM agent.
- **Forward only** by default. A force push or an older commit is refused.
- **Root never runs git in a directory another user can write.**

It runs on Linux with systemd, on macOS with launchd and on Windows with
Task Scheduler. It needs
`git` 2.32 or newer and `ssh`, and on Linux systemd 239 or newer (an older
systemd needs a drop-in: see
[The versions of git and systemd](#the-versions-of-git-and-systemd)). No
server, no web UI.

Read [DESIGN.md](DESIGN.md) for how it works and
[THREAT-MODEL.md](THREAT-MODEL.md) for what it protects and where it stops.
[docs/architecture.md](docs/architecture.md) says what belongs in the core
of pullgate and what belongs in a recipe.

Found a security problem? Report it in private: [SECURITY.md](SECURITY.md).
Want to help? Start with [CONTRIBUTING.md](CONTRIBUTING.md).

## How it works

```
timer ──> pullgate run NAME (root)
            fetch ─> read the commit ─> check, summary (check_user)
            ─> question into the outbox
                     │
channel-telegram (own user, holds the token) ─> Telegram ─> owner taps Apply
                     │
            approval (only a one-time code) into the inbox
                     │
path unit ─> pullgate apply NAME (root)
            looks the code up in its own state ─> apply ─> health
            ─> success: report; failure: rollback or hold, and report
```

## Install on Linux

On Linux, pullgate runs on amd64 or arm64. There are three ways to get
the binary. See [macOS](#macos) for a Mac, and [Windows](#windows) for
Windows.

**With the install script** (as root, on the host itself). Download the
script, read it, then run it:

```sh
curl --proto '=https' --tlsv1.2 -fsSL -o /root/install.sh https://raw.githubusercontent.com/code6x/pullgate/main/install.sh
less /root/install.sh
sh /root/install.sh [--version X.Y.Z] [--bin-dir DIR] [--gh PATH] [--reinstall]
```

It installs the newest release, or the one of `--version`, as
`/usr/local/bin/pullgate` (or `DIR/pullgate`). It installs nothing unless
every check passes: the SHA-256 in `SHA256SUMS`, the build attestation of
the release (with `gh attestation verify`), and the version that the new
binary prints. It needs `curl`, `tar`, `gzip`, `sed` and GNU coreutils. Without
`--gh`, it uses the host's `/usr/bin/gh` when only root can change it and
it is gh 2.93.0 or newer. When `/usr/bin/gh` is missing, older, or prints
no version, it uses the pinned gh that it keeps in
`/usr/local/lib/pullgate/gh/VERSION/gh`; when there is no good kept copy,
it downloads the pinned gh, checks its SHA-256, and keeps it there after
a good run (root's, mode 0755, with its SHA-256 in `gh.sha256`; older
versions are removed). A kept copy that changed, that is a link, or that
another user can change is never used: the script downloads gh again and
replaces it. pullgate checks recipes with the same gh (section
[Recipes](#recipes)). When
`/usr/bin/gh` is there but another user owns it or can change it, the
script stops: fix its owner and mode (`chown root:root`, `chmod go-w`).
The output names the gh it uses. Distribution packages of gh are often
older than 2.93.0 (Ubuntu 24.04 ships 2.45.0). Install gh from GitHub's
package repository
(<https://github.com/cli/cli/blob/trunk/docs/install_linux.md>) to get its
fixes with the system updates, or leave it out and the script uses its
pinned gh. It replaces the old
binary only in the last step, and restarts nothing: it prints what to
restart. `/update` runs the same script with `--verify-with-installed`:
then the installed pullgate checks the attestation of the new release
(`pullgate verify-release`), so the old version checks the new one.
Add `--verify-with-installed` when you run it by hand to update, too;
without it, the script checks with gh itself.
Run it again to update, or update from Telegram with `/update`
(below). `--reinstall` installs the same version
again, or replaces a build of unknown version. Exit codes: 0 done or nothing
to do, 1 failure (nothing was installed), 64 wrong usage. To get the
script of one release, put its tag (`vX.Y.Z`) in the URL instead of `main`.
To start it with a clean environment, run it as
`env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin sh /root/install.sh`.

The script asks the GitHub API (`api.github.com`) for the release. With no
token, GitHub allows 60 such requests an hour for each IP address, and a
shared address (a CI runner, a NAT) can get `403`. `GITHUB_TOKEN` is
optional: when it is set, the script sends it only to
`https://api.github.com/`, never to a download of a release file or of gh,
and never to another host after a redirect. Any GitHub token works; it
needs no permissions for a public repository. The script reads it once,
removes it from the environment of every program it runs (gh and the new
pullgate get no token), and gives it to curl on its standard input, never
on a command line. It must have only `A-Z`, `a-z`, `0-9`, `_`, `.` and
`-`, at most 2048 of them (the token of a GitHub Actions job has dots), `sh` must
have `printf` as a builtin (dash and bash have), and curl must be 7.83.0
or newer; else the script stops. The token changes no check. Never put
the token on a command line (`env -i ... GITHUB_TOKEN=...`): a command
line shows it to every user of the host. To start the script with a clean
environment and the token, give the token on the standard input, from a
root shell where `GITHUB_TOKEN` is set (`printf` is a builtin of bash):

```sh
printf '%s\n' "$GITHUB_TOKEN" | env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin \
  sh -c 'IFS= read -r GITHUB_TOKEN && export GITHUB_TOKEN && exec sh /root/install.sh'
```

`sudo --preserve-env=GITHUB_TOKEN sh /root/install.sh` works too, but
sudo's `env_reset` is not `env -i`: the variables of the `env_keep` list
of sudoers stay, and some hosts keep many.

What it does and
what it trusts: [DESIGN.md](DESIGN.md) section 16 and
[THREAT-MODEL.md](THREAT-MODEL.md) T17.

**By hand.** Download a release and check it as
[docs/releasing.md](docs/releasing.md) says (section "Verify a download").
Then, as root:

<!-- install-test:binary -->
```sh
install -m 0755 pullgate /usr/local/bin/pullgate
```

**From the source**, with Go 1.26 or newer. Then install it as above:

```sh
CGO_ENABLED=0 go build -trimpath -o pullgate ./cmd/pullgate
```

Then set it all up with **`pullgate bootstrap`**, as root, on a console of
the host. It is the one command after the install: nothing else is made
or pasted by hand.

```sh
pullgate bootstrap --instance config-repo --repo git@github.com:example/config-repo.git \
    --apply /usr/local/lib/config-repo/apply.sh
```

1. **Users, directories, units.** It makes the listener user `pullgate`
   and the check user of each instance (`pullgate-check-NAME`, or the
   `check_user` of an existing `NAME.toml`) when they do not exist:
   system users with their own group, no home and no shell. It makes
   `/etc/pullgate` and `/var/spool/pullgate` (root, 0755) and
   `/var/lib/pullgate` (root, 0711), and writes the units of this version
   to `/etc/systemd/system` (a changed unit is replaced; keep your changes
   in a drop-in), then runs `systemctl daemon-reload`. It checks git and
   systemd first: with a git older than 2.32, or a systemd older than 239
   without the drop-ins, it stops before it writes anything
   ([The versions of git and systemd](#the-versions-of-git-and-systemd)).
2. Make a Telegram bot with BotFather first. Bootstrap asks for its token
   with `systemd-ask-password`, in the terminal where it runs: it does not
   show the token, does not keep it in the shell history, and does not
   take it as an argument. When stdin is not a terminal, bootstrap stops
   at once, before it writes anything (with ssh, use `ssh -t`). It checks
   the token with Telegram, and stores it as `/etc/pullgate/bot-token`
   (owner root, mode 0600). For automation, `--token-stdin` reads it from
   the first line of stdin instead. (Version 0.15.0 and older print no
   prompt and wait. Then run `systemd-tty-ask-password-agent --query` as
   root in a second session, and give the token there.)
3. **Pairing.** Bootstrap prints a one-time code of 8 digits, valid for 10
   minutes. Send it to the bot, in your **private** chat with it.
   Bootstrap takes your user ID and the chat ID from that message, and
   writes `/etc/pullgate/listener.toml`. Nobody types or pastes an ID, so
   a script that someone else wrote cannot plant one. A wrong code (5 of
   them stop it), a group chat or a timeout writes nothing. Stop
   `pullgate-listen.service` while bootstrap runs, if it is running.
4. For each `--instance NAME --repo URL` (and `--branch`, default `main`):
   it makes the deploy key on the host (`/etc/pullgate/NAME.key`; the
   private key never leaves the host) and prints the public key. Add it
   to the repo as a **read-only** deploy key. The bot sends the same line
   to your chat, to copy with one tap, with the link to the "Add deploy
   key" page for a repo on GitHub. A key that was there, or a shared one
   (`--deploy-key`), is not sent. Compare the key in the chat with the one
   on the terminal before you add it. If Telegram fails, bootstrap says so in
   one line and goes on. It pins the host key of the
   git server in `/etc/pullgate/NAME.known_hosts`: for `github.com` from
   the key that pullgate carries, with its fingerprint, to compare with the
   one GitHub publishes; for another git host from `--known-hosts FILE`
   (make it with `ssh-keyscan`, and compare the fingerprints). If
   `/etc/pullgate/NAME.toml` does not exist, it writes a minimal one with
   `--apply PROGRAM` (owner root, mode 0600); add `check`, `health` and
   `watch` as the examples below show. **Do not write `NAME.toml` before
   the first bootstrap:** a config that is there is kept, and then bootstrap
   makes no key and no known hosts file. If one of them is not there, it stops
   before it asks for anything, and says how to fix it. Then it waits until `git ls-remote`
   can read the branch; the line that says so shows the public key again.
   It also makes the state and the spool of each instance, as a run does.
5. **Doctor, then the units.** It runs `pullgate doctor` (below). Only when
   doctor finds no problem, it enables `pullgate-listen.service` and
   restarts it (one start, so it reads the new `listener.toml`), and runs
   `systemctl enable --now` for `pullgate-apply@NAME.path`,
   `pullgate-run@NAME.timer`, `pullgate-check@NAME.path` (for `/check`),
   `pullgate-deliver@NAME.path` and `pullgate-deliver@NAME.timer` (the
   events for the sinks; they end at once without `[[sink]]`)
   and `pullgate-update.timer` and `pullgate-update.path` (release notices
   and `/update`), `pullgate-host-check.timer` (the host check; it ends
   at once without `[host_check]`), `pullgate-host-status.path` (`/host`),
   and `pullgate-reboot.timer` and
   `pullgate-reboot.path` (`/reboot` and "Up again" after a boot), and
   `pullgate-add.timer` and `pullgate-add.path` (`/add` and the add
   requests of root). A problem enables nothing: fix it, and run bootstrap
   again. Then it runs doctor again, with the units running; a problem
   there leaves the units running: fix it, and run `pullgate doctor`.

Each run writes `listener.toml` with the instances of that run only: give
every instance of the host each time. To add an instance to a host that
is paired already, add `--add`: no token, no pairing; it keeps the IDs and
the other instances, and doctor checks only the new instances and the
listener.

Bootstrap writes the units only when it runs as `/usr/local/bin/pullgate`
(the program that the units start); install the version first. It takes
the lock of `pullgate update` (`/var/lib/pullgate/_update/lock`) while it
writes the users, the units and `listener.toml`, so it may wait a few
minutes while an update runs ("Waiting for …"). While it runs the setup
of a recipe, a `recipe update` or another bootstrap of the same instance
waits for it, and the other way round.

**Several instances on one repo, with one key.** Instances of one host
may share one repo: each gets its own folder of the repo
(`--repo-dir`, the key `[repo] dir`), and all use one deploy key
(`--deploy-key`). A new instance then needs no new deploy key on the
git host:

```sh
pullgate bootstrap --add --instance example-app --repo git@github.com:example/config-repo.git \
    --repo-dir example-app --deploy-key /etc/pullgate/config-repo.key \
    --apply /usr/local/sbin/install-example-app
```

`--deploy-key FILE` uses the key file of an instance that is set up
already (owner root, mode 0600). No new key is made and none is shown.
Bootstrap tries `git ls-remote` once with it and fails at once if the git
host refuses it. Each instance acts only on its own folder (see Config
below). A shared key has a cost: a new key for one instance breaks all
of them at once, so change it in every config and on the git host
together. `pullgate doctor` notes a shared key.

**From a recipe.** When the project of an instance ships it as a recipe
(below), one command sets it up, with its scripts and its config:

```sh
pullgate bootstrap --recipe https://github.com/OWNER/REPO/releases/download/vX.Y.Z/FILE.tar.gz \
    --instance config-repo --repo git@github.com:example/config-repo.git
```

`listener.toml`, the token, the deploy key, the known hosts file and the
instance `mode` belong to pullgate. Keep them out of other config tools.
Bootstrap saves a private record of what it writes so local doctor can
report changes made later.

Every step logs to the journal: `journalctl -t pullgate`.

Bootstrap runs doctor itself. Run it again any time, as root:

<!-- install-test:doctor -->
```sh
pullgate doctor
```

**`pullgate doctor [NAME] [--telegram] [--github]`** prints one line per check: `ok`,
`note` (worth a look, not a problem), or `PROBLEM` with the fix in the same
line. It exits 1 on any problem. It checks the versions of git and systemd;
that the units of this version
are installed and enabled and that the listener runs; that the configs,
the token file, the deploy key, the known hosts file and the programs are
safe; the owners and modes of the state and the spool directories, as the
kernel kept them; that the listener user can read the outbox (it tries it
with a test file); and that git can read the branch with the deploy key.
`--telegram` also asks Telegram whether the token works and the bot can
reach your chat (it sends no message), for every Telegram channel. Two
channels with the same bot are a problem; a chat that is a group gets a
note. `--github` reads the repo and its
deployments with the token of each GitHub sink (GET only). Run it after the install, after an
update, and whenever a question does not come. Before the first run, it
notes the directories that the first run makes.

If a recorded file or mode differs, doctor names it and gives a fix.
Changes to `listener.toml` or `bot-token` are problems. Changes to a deploy
key, known hosts file or instance mode are notes. Find the tool that
wrote it and restore the expected value. Or let bootstrap write it again:
pair again without `--add` for the listener config and bot token (for your
own edit of `listener.toml`, run `pullgate listener accept` instead); remove
the key (and its `.pub`) for a new deploy key; any run for the known hosts
file. Set a changed `mode` back to `"ask"` by hand.

Comments and the tables `[updates]`, `[host_check]`, `[reboot]` and `[add]`
of `listener.toml` are yours to edit: they are not checked. Pairing again
writes a new `listener.toml`, so copy these tables back after it.

**When a question does not come.** The listener writes a receipt for each
message it sends. A run logs `asked` only after the receipt. Without one,
it logs `sent` (the question is in the outbox), and the next run warns
`question not delivered` after 3 minutes. `pullgate status NAME` shows it
in the line `delivery:`. Run `pullgate doctor`, fix what it says, then
`pullgate status NAME --ask-again`.

To see the version of a binary, run `pullgate --version` or
`pullgate version`. Both print `pullgate X.Y.Z` and exit 0. A build from
the source without `-ldflags "-X main.version=..."` prints `pullgate dev`.

## Commands: `/help`

Send the bot `/help` to get the list of commands, the instances of this
listener, what Apply and Skip do, and the `pullgate status` commands for
the host. Any other text from you (not a command) gets one short reply:
"Not a command. Send /help for the list.", at most once a minute.
Messages from other users, or in other chats, get no answer.

When you type `/` in the chat with the bot, Telegram shows a menu of these
commands. The listener sets this menu at each start, only for your chat
(`chat_id`), and only when it differs. A menu that you set by hand in
BotFather for other chats is not changed. If Telegram refuses (for example
"chat not found" when you never wrote to the bot), the listener logs it
once and goes on; send `/help` once and restart `pullgate-listen.service`
to get the menu. If `chat_id` is a group, every member of the group sees
the menu, but only the taps and commands of an `[[approver]]` count. A tap
on a menu entry sends the command without an instance. If the host has only
one instance, `/pause`, `/resume` and `/ask_again` then mean that one. With
two or more instances, they answer with the list of instances.

**In a group**, Telegram adds the bot's name to a command from the menu:
`/check@my_pullgate_bot`. This works as `/check`, for every command, and
you can add an instance: `/check@my_pullgate_bot NAME`. A command with the
name of another bot gets no answer. With only one bot in the group, you can
also type the command without the bot's name; when the bot does not see it,
reply to a message of the bot. With two pullgate bots in one group, always
use the name, so that only that bot takes the command. This matters most on a
host with one instance: there a `/pause` or `/resume` without a name works at
once, also when Telegram gives it only to the bot of the other host.

The listener asks Telegram for its own name at its start. If that fails, it
logs it once and tries again, at most once a minute. Until then, a command
with a name gets "Not a command", or the usage text of `/check`: type it
without the name. With two pullgate bots in one group, do not do this,
because the other host may take the command: use `pullgate status NAME` on
the host (with `--pause` to stop the instance). If you change the username of the bot, restart
`pullgate-listen.service`.

The command to ask again is `/ask_again` (Telegram allows no `-` in a
command). The old `/ask-again` still works.

## Check now: `/check`

The timer runs every 5 minutes. After a push you do not have to wait: send
the bot `/check` (all instances) or `/check NAME` (one instance). The
listener answers "Checking NAME…" and writes a check request.
`pullgate-check@NAME.path` then starts the normal run at once. You get the
usual Apply question, or "No new commit (the applied commit is …)", or
"NAME is paused" / "NAME is off" (then nothing is fetched).

- Only an approver of the instance (its `approvers`, below), in your
  chat, counts. The text must be exactly
  `/check` or `/check NAME` (in a group, also with the bot's name after the
  command). Other messages get no request. Edited messages
  do not count.
- `/check` never applies anything in `ask` mode: it only fetches and asks.
  **In `auto` mode, `/check` applies a new commit at once, without a tap**,
  as the timer would a few minutes later.
- Root allows at most one run per minute from `/check`. More requests in
  that minute are dropped, with one reply. The listener also takes at most
  one `/check` per instance and sender in 10 seconds, and at most 5
  commands per instance in a minute, 3 of them from one sender, plus 4
  `/pause`.
- `pullgate-check@NAME.path` stops after 10 starts in a minute. Then
  `/check` waits for the timer until you run
  `systemctl reset-failed pullgate-check@NAME.path` and
  `systemctl start pullgate-check@NAME.path`.
- Without `pullgate-check@NAME.path`, the request waits for the next timer
  run.

## Status and pause: `/status`, `/pause`, `/resume`, `/ask_again`

If the host has only one instance, you can leave NAME out of `/pause`,
`/resume` and `/ask_again`: one tap in the menu is enough. The answer names
the instance. A wrong NAME does nothing, also then. So `/pause because it is
late` does not pause.

- `/status` (all instances) or `/status NAME`: the mode, the applied
  commit, the last tip, the open question, the last decision (Apply or
  Skip, who decided, and when), paused or not and why, broken or not. It changes nothing. At most one answer per instance a minute.
- `/pause NAME`: pauses the instance. Nothing is fetched, asked or applied
  until you send `/resume NAME` (or root runs `pullgate status NAME --resume`). If it is
  paused already, the old pause stays as it is. A reason after NAME is not
  sent to the host.

- `/resume NAME`: lifts a pause that `/pause` set. Whoever holds the bot
  token can do that too: if you suspect the token, pause as root. **In `auto`
  mode, `/resume` can apply a waiting commit at once, without a tap.** If you
  tapped it by mistake, send `/pause NAME` (NAME is optional only when the
  host has one instance). It counts only when it was sent just now: one that
  waited in Telegram while the host was off does nothing, and the answer says so.
  Any other pause (one
  that pullgate set itself after a cut-off apply, or one that root set)
  stays: run `pullgate status NAME --resume` as root.
- `/ask_again NAME`: asks again about the newest commit, but only when its
  question expired or was lost. A commit that was skipped, failed, held or
  refused is not asked again from Telegram; root can, with
  `pullgate status NAME --ask-again`.

As with `/check`, only an approver of the instance, in your chat, counts,
and the listener only writes a small request file; root checks who sent
it and does the work.

## Check the setup from Telegram: `/doctor`

`/doctor` (all instances) or `/doctor NAME` asks root to run the checks
of `pullgate doctor` that need no secret. The answer lists each problem
and each note with its fix, how many checks passed, and the summary. It
leaves out the checks that read a secret: the bot token, Telegram, and
git with the deploy key. For those, run `pullgate doctor` as root.

The answer never shows an IP address, a key or a token, the host name, a
git address, or a path outside the files of pullgate (`/etc/pullgate`,
`/var/lib/pullgate`, `/var/spool/pullgate`, `/usr/local/bin/pullgate`,
`/usr/local/lib/pullgate` and the `pullgate-*` units): such text shows as
`<ip>`, `<secret>`, `<host>`, `<address>` or `<path>`. Root answers at most
once a minute per instance. The checks run inside the sandbox of
`pullgate-run@NAME.service`, so they see what a run sees.

## Update pullgate: `/update`

Once a day `pullgate-update.timer` looks for a new release of pullgate. For
each new release that passes the checks of `install.sh` (the SHA-256 and
the build attestation), the bot sends one notice: the version, what
changed, the link to the release notes, and "send /update to install it".
"What changed" comes from `CHANGELOG.md` in the checked tarball, never
from the text of the release on GitHub (which is not signed): the
features, fixes and security fixes of each version newer than yours, one
short line each, at most 12 lines. Then a release is a security release
only when that text has a `Security` section. pullgate 0.4.0 and older
make the question without notes, so you see notes from the update after
the first release that has this. A release that fixes
a security problem says so first, and its notice comes again each day
until it is installed. A notice never installs anything.

The notice has one button, **Update…**. A tap on it is the same as
`/update`: root looks for the newest release again, checks it, and sends the
question below. If no question comes, send `/update`. The button works once
on each channel, for 7 days, and only for an approver with `update = true`.
Another approver is told why nothing was asked. A newer notice, for example
the daily one of a security release, ends the button of the older one. After
7 days, send `/update`. The installed version makes the notice, so you see
the button from the first release after the update that brings it. A warning
about a release that failed a check has no button.

The first look runs within an hour after the timer starts, and makes the
directories that `/update` needs. To have it at once, run
`systemctl start pullgate-update.service`.

To install it, tap **Update…** on the notice, or send the bot `/update`:

1. The listener answers "Looking for a new release of pullgate…" (to a tap:
   "Update asked.").
2. Root checks the newest release again and sends a question with the
   version, what changed, the link to the release notes, the tarball for this CPU, and
   its SHA-256, with **Apply** and **Skip**.
3. On **Apply**, root installs only that tarball, with every check of
   `install.sh` done again. Before the install, the new pullgate reads
   `listener.toml`, `plugins.toml` and the config of each instance. When it
   refuses one, nothing is installed, and the bot names the file, the key and
   the right form: fix it, then send `/update` again. The installed version
   starts this check, and 0.19.2 and older do not have it: after an update
   from one of them, run `pullgate doctor`. Then root installs the units of
   `contrib/systemd/` of the new version where they differ from yours,
   runs `systemctl daemon-reload`, re-enables and restarts the units, and
   restarts the listener last.
4. The new listener sends the report: the old and the new version, the
   units it installed, and your drop-ins (`/etc/systemd/system/pullgate-*.d/`).
   Check that you still need each drop-in.

If the new listener does not stay active, root puts the old binary and the
old units back, and reports why. pullgate never installs an older version
from Telegram; to install one, run `install.sh --version X.Y.Z` by hand.
`install.sh` does not check the configs, and an older version refuses a file
with a key that it does not know: remove such keys first. A build from the
source (`pullgate dev`) does not update itself.

**Back to 0.19.2.** It refuses the state of an open `/reboot` question, also of
one that a `/reboot` from before makes while you work. So do these steps as root,
in this order:

1. Stop the units that start `pullgate reboot`:

   ```sh
   systemctl stop pullgate-reboot.path pullgate-reboot.timer pullgate-channel-wake.timer
   ```

2. Wait until none runs:

   ```sh
   systemctl is-active pullgate-reboot.service pullgate-channel-wake.service
   ```

   Both lines must say `inactive` or `failed`. At `activating`, wait and look
   again.
3. Run `pullgate status --reboot`. It must say `question: none`. If a question is
   open, run the command of step 1 with `start` in place of `stop`, tap **Cancel**
   (or wait 20 minutes), and begin again with step 1.
4. Install the old version and restart the bot:

   ```sh
   sh /root/install.sh --version 0.19.2
   systemctl restart pullgate-listen.service
   ```

   Also restart `pullgate-channel@NAME.service` of each other channel, if you
   have one.
5. Start the units again. A `/reboot` that somebody sent meanwhile is asked now:

   ```sh
   systemctl start pullgate-reboot.path pullgate-reboot.timer
   ```

   With another channel, also start `pullgate-channel-wake.timer`.
6. Run `pullgate doctor`. It must show no problem.

Keep your changes to a unit in a drop-in (`systemctl edit UNIT`): an
update replaces the unit files. A unit that you disabled stays disabled,
and a masked unit is left alone.

The settings, in `/etc/pullgate/listener.toml` (all optional):

```toml
[updates]
check = false               # no daily look and no notices; /update still works
listener_user = "pullgate"  # the user of the listener (default "pullgate")
gh = "/usr/bin/gh"          # the gh that checks the attestation, as install.sh --gh
                            # (default: the host's /usr/bin/gh, or the kept pinned gh)
```

`pullgate update` finds the release and gets its files through the
release source `code6x.pullgate/source-github`
([DESIGN.md section 31](DESIGN.md#31-release-sources-source-plugins)),
so the host must reach `api.github.com`, `github.com` and GitHub's
release storage, where `github.com` redirects the downloads (directly,
or through the proxy of `https_proxy`, which `gh` gets too). `gh` must
reach `tuf-repo-cdn.sigstore.dev` for the trusted keys of Sigstore, in
the same way. Set the proxy in a drop-in of `pullgate-update.service`
(`systemctl edit pullgate-update.service`):

```ini
[Service]
Environment=https_proxy=http://proxy.example:3128
```

Always write the scheme (`http://`, `https://` or `socks5h://`) and the
port: for `http://` with no port, pullgate and `gh` use 80, and curl in
`install.sh` uses 1080. Write a host name with other letters than `a-z` in
its `xn--` form, or curl refuses it.

A login (`http://USER:PASSWORD@HOST:PORT`) must have each special
character as `%XX` (`@` is `%40`, `/` is `%2F`), and systemd needs that
`%` twice: `%%40`. Every user of the host can read `Environment=`: with a
login, put the line in a file of root (`0600`, `https_proxy=…` with one
`%`) and name it with `EnvironmentFile=`. When the value is not a proxy
URL, `/update` and the daily look send a notice that names the variable.
pullgate 0.15.0 and older give `gh` no proxy, so on such a
host `/update` fails: run `install.sh` once by hand. Without `gh`, `install.sh` uses
the host's `/usr/bin/gh` by the rule of the install above, else the
pinned gh that it keeps; it downloads the pinned gh only when it has no
good kept copy, and then keeps it, so the next checks download no gh; `pullgate doctor` shows which gh `/update` will use (the line
`updates gh`). On a slow link with no good `/usr/bin/gh`, set `gh`. Then
the built-in `install.sh --from-dir` checks those files and downloads no
release file (only the pinned gh, when it needs it). `install.sh`
downloads a release by itself only when you run it by hand, for example
for the first install.

For tests only, `test_server = "http://127.0.0.1:PORT"` in `[updates]`
makes `pullgate update` ask a fake release server on this host instead.
Do not leave it set: any user who can listen on that port can hide new
releases. `pullgate doctor` shows a note while it is set.

To use `/update` on a host that runs an older version: install this
version with `install.sh`, copy the units of `contrib/systemd/` again, run
`systemctl daemon-reload`, and enable the two new units:
`systemctl enable --now pullgate-update.timer pullgate-update.path`.
How it works: [DESIGN.md](DESIGN.md) section 15; what it trusts:
[THREAT-MODEL.md](THREAT-MODEL.md) T20.

## Reboot with a tap: `/reboot`

A host with automatic reboots off needs a reboot by hand after each
kernel or libc update. With `/reboot`, an approver reboots the host from
Telegram and sees it come back, with no login to the host.

Allow it per person in `/etc/pullgate/listener.toml`. It is off by
default; the owner of the old keys (`owner_id`) has it (to turn it off
there, move to the new form that `pullgate doctor` prints, and remove
`reboot = true`). Only root's `listener.toml` can set it: never a repo, a
recipe or an instance config.

```toml
[[approver]]
name = "second-admin"
channel = "telegram"
id = "123456789"
reboot = true                # may send /reboot and tap Reboot now
```

1. Send the bot `/reboot` (exactly that). The listener answers "Asking
   the host about a reboot…". It writes only a request with a fixed
   content; root decides.
2. Root sends a question with **Reboot now** and **Cancel**: who asked,
   whether a reboot is needed (and which packages, from
   `/run/reboot-required.pkgs`), the state of each instance, the uptime,
   and the reboot command. It expires after 10 minutes. The command is always
   shown whole. When it is too long for one message, nothing is asked: put it
   into a script of root, and name the script in `command`.
3. On **Reboot now**, root waits for a running apply, update or host
   check, at most until 5 minutes after the question expires. When it holds
   every lock (so no new apply starts), it sends "Rebooting now" with who
   asked and who tapped, and runs the reboot command. It refuses with a
   reason when an apply is still busy, is in progress, or was cut off, when
   you may not reboot any more, and when the command is not the one that the
   question showed. After an update from 0.19.2 or older it also refuses a
   question that the old version asked: send `/reboot` again.
4. After the boot, one message: "Up again after N s", who asked, the
   state of each instance, and the result of the host check of this boot
   when `[host_check]` is set (it waits for it up to 15 minutes after the
   boot).

Root asks at most once in 10 minutes, and starts at most one reboot in
10 minutes and 3 in 24 hours. A tap of anyone without `reboot = true` leaves the question
open. If the host does not come back, pullgate cannot say so: set up the
heartbeat of the host check (see "Host check"). At the approval level
`signed`, `/reboot` is refused for now: reboot such a host by hand.

The settings (all optional):

```toml
[reboot]
command = ["/usr/bin/systemctl", "reboot"]   # the default; a gate file, an argv list
notice = true                                  # default false
```

With `notice = true`, root sends one notice "A reboot is needed" when
`/run/reboot-required` appears (at most once a day while it stays), with
a **Reboot now** button. The button only asks the question above; it
never reboots by itself.

The units: `pullgate-reboot.path` (the request and the taps) and
`pullgate-reboot.timer` (after a boot and every 5 minutes: "Up again",
the expiry of the question, the notice) start
`pullgate-reboot.service`. `pullgate status --reboot` shows who may send
`/reboot`, the command, an open question and the last reboot. On a host
that runs an older version, `/update` enables the two new units; after a
hand install, run
`systemctl enable --now pullgate-reboot.timer pullgate-reboot.path` and
`systemctl start pullgate-reboot.service` (it makes the folders that
`/reboot` needs). How it works: [DESIGN.md](DESIGN.md) section 33; what
it trusts: [THREAT-MODEL.md](THREAT-MODEL.md) T39.

## Recipes

A project that uses pullgate can ship an instance as a **recipe**: its
scripts and a config template, as a `.tar.gz` in a GitHub release, with
`SHA256SUMS` and a build attestation, as pullgate's own releases have.
`pullgate bootstrap --recipe URL` sets an instance up from one (below);
`pullgate recipe fetch URL` only checks and unpacks it.

```
pullgate recipe fetch URL [--gh PATH] [--bundle NAME] [--signer-workflow PATH] [--dir DIR] [--verifier ID] [--source ID]
pullgate recipe fetch FILE.tar.gz --source ID --base URL --project OWNER/REPO --version X.Y.Z [the same flags]
```

As root, it downloads `URL`, checks it, and unpacks it. The last line it
prints is the folder of the recipe.

- `URL` must be `https://github.com/OWNER/REPO/releases/download/vX.Y.Z/FILE.tar.gz`:
  no other host, no `latest`, no query.
- The download goes through a **release source**, a plugin
  ([DESIGN.md section 31](DESIGN.md#31-release-sources-source-plugins)).
  The default is `code6x.pullgate/source-github`, in pullgate itself: it
  asks the GitHub API for the files of the release `vX.Y.Z` (no token,
  so 60 requests an hour for each IP address; the host must reach
  `api.github.com`; a draft is refused, and a pre-release is never the newest release), then downloads
  them.
  `--source ID` names a source of `/etc/pullgate/plugins.toml` instead;
  it must have `user = "root"` there. With the second form, a source
  that is not GitHub names the recipe by its base URL, its project, its
  version and its file name; bootstrap takes a URL, so such a folder
  serves `recipe use` of an instance that a manager added through that
  source (below). A source is never
  trusted on its own: the checks below are the same for every source.
- From the same release it gets `SHA256SUMS` (exactly one line for
  `FILE.tar.gz`, and the SHA-256 must match) and the attestation bundle:
  the bundle that the source names for the file (for source-github
  `FILE.sigstore.json`, with `FILE` without `.tar.gz`, or else the only
  `*.sigstore.json` of the release), or the name of `--bundle NAME`.
- It runs `gh attestation verify` with `--repo OWNER/REPO`,
  `--cert-identity https://github.com/OWNER/REPO/.github/workflows/release.yml@refs/heads/main`
  and `--deny-self-hosted-runners`, and the signed statement must name
  `FILE.tar.gz` with its SHA-256. `--signer-workflow .github/workflows/NAME.yml`
  names another workflow of the same repo. No flag skips a check.
  gh must be 2.93.0 or newer, a file of root that only root can change.
  Without `--gh PATH`, it is the host's `/usr/bin/gh` when it passes,
  else the pinned gh that `install.sh` keeps in
  `/usr/local/lib/pullgate/gh/VERSION/gh`, checked against its recorded
  SHA-256 before it runs. A `/usr/bin/gh` that another user can change
  stops the fetch. The output says which gh it uses. On a host with no
  gh and no kept copy, send `/update` in the channel (its check of the next
  release keeps the pinned gh, no root shell), or now, as root, run
  `install.sh --check-only --reinstall` (it keeps the pinned gh and
  installs nothing).
  `pullgate recipe update` and `bootstrap --recipe` use the same rule.
  gh runs with no token and an empty config.
  This check is the verifier `code6x.pullgate/verify-gh`, run as root.
  `--verifier ID` uses another verifier of `/etc/pullgate/plugins.toml`
  instead. It needs `listener.toml`, and the verifier must have
  `user = "root"` in the catalog to read the file; not with `--gh`.
  pullgate checks the claims of its answer again.
- Before it writes anything it prints the repo, the tag, the file, the
  source, its SHA-256 and the signer identity.
- It unpacks into `/usr/local/lib/pullgate/recipes/OWNER/REPO/X.Y.Z/` (or
  `--dir DIR` instead of `/usr/local/lib/pullgate/recipes`), through a new
  temporary folder and a rename, with the record `.pullgate-recipe.json`
  (the SHA-256 of the tarball and of each file). A folder that is there
  already is used only if only root can write it and it matches its record.
- Limits: the tarball 64 MiB, one file 16 MiB, all files 64 MiB, 1000
  entries.

**The format.** The tarball holds only plain files and folders: no link,
device, absolute path, `..`, or setuid, setgid or sticky bit. A file with
an execute bit gets mode 0755, any other 0644; the owner is root. At its
root, the manifest `pullgate-recipe.toml`:

```toml
format = 1
version = "1.2.3"              # must be the tag of the release, without the v

[[instance]]
name = "example"               # the default instance name
config = "example.toml.in"     # the template of /etc/pullgate/NAME.toml
requires = ["python3"]         # programs that must be in the PATH of root
setup = ["setup"]              # optional: a program of the recipe
```

An unknown key, a name that is not an instance name, or a path that is
not a file in the recipe is refused. `version` is signed with the tarball,
the tag in the URL is not: a tarball of another release is refused. A program of `requires` is looked up
in `/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`; a
missing one stops it, and nothing is written.

**The template** is the TOML of `/etc/pullgate/NAME.toml`, with these
placeholders only: `@NAME@` (the instance name), `@HOST@` (the host name),
`@REPO_URL@` and `@BRANCH@` (from `--repo` and `--branch`), and
`@RECIPE_DIR@` (the folder of the unpacked recipe, for the paths of its
programs). An example: [contrib/examples/config-file/](contrib/examples/config-file/)
(`pullgate-recipe.toml` and `config-repo.toml.in`).

```toml
host = "@HOST@"

[repo]
url = "@REPO_URL@"
branch = "@BRANCH@"

[commands]
check = ["@RECIPE_DIR@/check.sh"]
apply = ["@RECIPE_DIR@/apply.sh"]
```

A template may not set `mode`, `[repo] deploy_key`, `[repo] known_hosts`,
`[commands] check_user` or `[listener]`: pullgate writes `mode = "ask"`,
the deploy key, the host keys and the check user itself, so a recipe never
picks `auto` mode or a key. Every key must be in lower case. Another placeholder, or a value with a quote,
a backslash or a newline, is refused, and the result must be a valid
instance config. Comments of the template are not kept.

**Set up an instance from a recipe:**

```
pullgate bootstrap [--add] --recipe URL [--gh PATH] [--bundle NAME] [--signer-workflow PATH]
    [--replace-config] --instance NAME --repo URL [--branch B] [--known-hosts FILE]
    [--repo-dir DIR] [--deploy-key FILE] [--recipe-instance NAME] [--instance NAME2 ...]
```

It does all of `pullgate bootstrap` (Install, above), and:

1. It checks everything first, then fetches the recipe as `recipe fetch`
   does, and makes the config of each instance from its template. A
   failure writes nothing.
2. `--instance NAME` takes the recipe's instance of that name, or the
   only one; `--recipe-instance R` takes the instance R of the recipe
   under the name NAME. A recipe may hold more instances: give one
   `--instance` for each one to set up.
3. If `/etc/pullgate/NAME.toml` exists, it is kept, and bootstrap prints
   how the recipe's config differs from it. `--replace-config` writes the
   recipe's config instead, and keeps the old one as
   `NAME.toml.bak-YYYYMMDD-HHMMSS`. A kept config keeps its repo, folder
   (`[repo] dir`), deploy key, host keys and check user; `--repo`, and
   `--repo-dir` and `--deploy-key` when given, must be the same. A
   template may not set `[repo] dir`: the folder is host config, from
   `--repo-dir`.
4. The recipe's `setup`, if it has one, runs once as root in the recipe
   folder, with only `PATH`, `LC_ALL`, `PULLGATE_INSTANCE` and
   `PULLGATE_RECIPE_DIR`, before `NAME.toml` is written. If it fails, no
   config is written and no unit is enabled.
5. It writes `/etc/pullgate/NAME.recipe`: the recipe, its version and its
   SHA-256 (not for a kept config that differs from the recipe's: then an old record is removed). `pullgate status NAME` shows it in the line `recipe:`.

With `--add`, the host must be paired already: bootstrap asks for no token
and does no pairing. It reads the stored token only to send you a deploy
key that it just made. It prints the owner ID, the chat ID and the
instances that it keeps, and only adds the new names to `listener.toml`.
A `listener.toml` that fails the checks of the listener is refused.

**Update a recipe** (DESIGN.md section 21), as root:

```
pullgate recipe update NAME (--version X.Y.Z | --url URL) [--reinstall] [--gh PATH]
pullgate recipe use NAME X.Y.Z
```

`recipe update` fetches the new version with the same checks as the
first install, writes `NAME.toml` again from the new template with the
same values (repo, folder, key, host keys, check user, host). The `mode`
stays, and so do `on_failure = "pause"`, who may approve, and each key of
`[limits]` that the template does not set (but never `allow_older =
true`); the output names each limit that is lost. It
keeps the old one as `NAME.toml.bak-…`, and writes the record. It goes
**forward only**: an older version is refused, and the same one needs
`--reinstall`. The folder of the version before is kept until the next
update. The recipe's `setup` runs only at the bootstrap.

When an `apply` must run code of the new version before the switch (for
example the new playbook first), use the split form from the `apply`
itself: `pullgate recipe fetch URL` (the last line it prints is the new
folder), run what you need from there, then `pullgate recipe use NAME
X.Y.Z`. Both are safe while the `apply` holds the instance lock. When a
bootstrap of the same instance runs, `recipe use` waits for it, at most 5
minutes, then it fails and names it. `recipe update` waits too, but when the
bootstrap changed the config or the record meanwhile, it writes nothing and says
to run it again. The new
config counts from the next run. `recipe use` of the version in use does
nothing, so an `apply` that runs again does not fail.

**Test a recipe in your own CI.** Two options make an end-to-end test
possible with no network:

- `--gh PATH`: a fake gh. It is called as `gh --version` (it must print
  `gh version X.Y.Z …`) and as `gh attestation verify FILE --bundle FILE
  --repo OWNER/REPO --cert-identity ID --deny-self-hosted-runners --format
  json`. It must print the JSON of the real gh; pullgate reads
  `[{"verificationResult":{"statement":{"subject":[{"name":"FILE.tar.gz","digest":{"sha256":"…"}}]}}}]`.
  Like the real one, it must be owned by root and not writable by others.
- A release server on `http://127.0.0.1:PORT`: give the URL
  `http://127.0.0.1:PORT/OWNER/REPO/releases/download/vX.Y.Z/FILE.tar.gz`.
  The server serves `FILE.tar.gz`, `SHA256SUMS` and the bundle from the
  same folder. pullgate prints a loud warning. Only `127.0.0.1` is
  allowed, as for `--api-url`.

Both work for `pullgate bootstrap --recipe` too, with `--api-url
http://127.0.0.1:PORT` for a fake Telegram, or `--add` on a host that
your test has paired already.

### Recipes that pullgate ships

Each release of pullgate also ships recipes for common kinds of deploy,
signed by its own release workflow like the binaries. Their URL is

```
https://github.com/code6x/pullgate/releases/download/vX.Y.Z/pullgate_X.Y.Z_recipe_NAME.tar.gz
```

The version of a recipe is the version of pullgate. Each release ships
every recipe again; `pullgate recipe update NAME --version X.Y.Z` moves an
instance to the recipe of a newer release. The release also has the
attestation bundle under the name of each recipe
(`pullgate_X.Y.Z_recipe_NAME.sigstore.json`), so no `--bundle` is needed.

| recipe | what it deploys | docs |
|---|---|---|
| `compose` | `docker compose` or `podman compose`, every image pinned by digest | [contrib/recipes/compose/](contrib/recipes/compose/README.md) |
| `quadlet` | Podman Quadlet units, every image pinned by digest, no `AutoUpdate=` | [contrib/recipes/quadlet/](contrib/recipes/quadlet/README.md) |
| `ansible` | the Ansible playbooks of the repo, on the host itself, with a dry run first, and a drift command (a dry run of the applied commit) | [contrib/recipes/ansible/](contrib/recipes/ansible/README.md) |
| `migrate` | database migrations with dbmate, golang-migrate or Atlas, a backup first, never rolled back | [contrib/recipes/migrate/](contrib/recipes/migrate/README.md), and [docs/database-migrations.md](docs/database-migrations.md) |
| `flux` | Flux on Kubernetes, pinned to the approved commit (`spec.ref.commit`), then Ready at it | [contrib/recipes/flux/](contrib/recipes/flux/README.md) |
| `bootc` | the OS image of an image-based host (bootc), pinned by digest: staged, a reboot, health after the boot | [contrib/recipes/bootc/](contrib/recipes/bootc/README.md) |

**Host settings.** A recipe needs a few settings per host: which tool,
which files, how long to wait. They are not in `/etc/pullgate/NAME.toml`
(`recipe update` writes that file again from the template) and not in the
repo (a commit cannot change the gate). Each recipe reads
`/etc/pullgate-recipes/NAME/settings.toml`, with `NAME` the instance:

- Its `setup` writes the file with the defaults and comments when there
  is none. `recipe update` and `recipe use` never touch it.
- The folder and the file are owned by root, mode 0755 and 0644, not
  writable by group or others, no symlink, in safe folders. The check
  user reads it, so it holds **no secret**. A secret goes into its own
  file of root (mode 0600), and the settings name its path; only `apply`
  and `health` read it.
- One `key = value` per line: strings, `true` or `false`, whole numbers,
  lists of strings on one line, and `#` comments. An unknown key is an
  error. It is read as data by `lib/settings.awk`, never run.
- Programs are absolute paths (for example `docker = "/usr/bin/docker"`),
  each a file of root that no one else can write.

**For developers.** The recipes are in `contrib/recipes/NAME/`, with the
shared shell code in `contrib/recipes/lib/`. `sh contrib/recipes/build.sh
VERSION DIST` packs each one with the files of `lib/`, the version in its
manifest, and a fixed owner, mode and time. The release workflow and CI
use it. The scripts are POSIX `sh`; every `apply` runs the rules of its
`check` again as root before it changes anything, and writes to
`PULLGATE_REPORT_FILE` only when it is set (not in a rollback). The tests
in `contrib/recipes/recipes_test.go` run the scripts with fake tools, and
take a built tarball through `recipe fetch` from a fake release.

## Keep the config of a host in its repo

The files of `/etc/pullgate` can have a copy in a folder of a git repo,
for example `pullgate/` of the host repo
([contrib/examples/host-folder](contrib/examples/host-folder)):

| File | What it is |
|---|---|
| `listener.toml` | as on the host, with the `[[channel]]` and `[[approver]]` tables. Every instance in `instances` has a `NAME.toml` here |
| `NAME.toml` | as on the host, one for each instance |
| `NAME.recipe.toml` | the recipe that the instance is set up from: `recipe` (the URL of the release file) and `sha256`; optional `recipe_instance` and `signer_workflow`. For another release source: `project`, `version`, `file`, `source` and `base` instead of `recipe` |
| `NAME.known_hosts` | the public host keys of the git host. `github.com` needs none |
| `plugins.toml` | as on the host, when it has one |
| `README.md` | your notes |

**No secret goes in git.** The bot token, a deploy key, a password or a
heartbeat URL stays in a file of root on the host, and the folder has only
its path (`secret_file`, `deploy_key`, `heartbeat_url_file`).

Check the folder, on any Linux machine, as any user, also in CI:

```sh
pullgate config check pullgate/
```

It reads the files with the parsers of the host and changes nothing. It
refuses an unknown key or file, a bad value, a name in one file that the
others do not have, a path that is no good place for a file of root, a
command of another version of the recipe than `NAME.recipe.toml` has, two
recipes of the same project and version (a host has one folder for both), and a
value that looks like a secret (it names the key, never the value). It
prints a note for `mode = "auto"` and for an empty `watch`. The exit code
is 1 when it finds a problem.

The check looks only at the files. `pullgate doctor` checks the host.

To see what a change does, compare two versions of the folder, for example
`main` and a pull request, each in its own folder:

```sh
pullgate config diff old/pullgate new/pullgate
```

```
        config-repo.toml: commands.apply_timeout: "10m" → "20m"
⚠ GATE config-repo.toml: mode: "ask" → "auto"
⚠ GATE listener.toml: host_check.interval: "1h" → "off"
3 change(s), 2 of them of the gate.
```

Each key has its own line, with the whole old and new value. `⚠ GATE` marks a
key that guards the gate: who approves, what is asked, what runs. Only a few
keys have no mark: `apply_timeout` and `boot_timeout`, and a higher version of the
same recipe.

### Make a host from its folder

On a new host, install pullgate (above), put your own scripts and secret
files where the folder names them, and run as root:

```sh
pullgate bootstrap --from-repo git@github.com:example/host-repo.git --repo-dir pullgate
```

It does the steps of `pullgate bootstrap` for every instance of the folder:

1. It makes one deploy key for the host repo. Add it on the git host,
   read-only. (`--deploy-key FILE` takes a key that is there already.)
2. It reads the folder of the branch `main` (`--branch`), and checks it as
   `pullgate config check` does.
3. It makes the users and the units. When a secret file or a program is
   missing, it names all of them, with their owners, and stops. Place them,
   then run it again.
4. It shows every setting of the folder, then what runs as root, what runs
   before your tap, and who may approve. Then it asks for the bot token. You
   confirm with the code, as with any bootstrap: **read the list first.** The
   Telegram account that sends the code must be an `[[approver]]` with
   `update = true` in the folder.
5. It fetches and checks each recipe, makes the deploy keys, runs the setup
   of the recipes, writes the config files as they are in the folder, runs
   `pullgate doctor`, and enables the units only when doctor passes.

The settings of a recipe (`/etc/pullgate-recipes/NAME`) are not in the
folder. Without them the setup of the recipe writes its defaults, and these
may check less than your old host did. The list of step 4 has a ⚠ for it: to
keep the settings, stop there and put the old folder on the host first.

When it stops in the middle, run it again: it goes on. It then asks you to
type `yes`, or takes `--commit SHA`, the commit that you read. When every file
is the same and doctor passes, a run changes nothing.

It never changes a config that is on the host already: when a file differs
from the folder, it names the file and stops. An instance with
`mode = "auto"` needs `--allow-auto NAME`. A user of the folder that exists
already must be a system user, never the account of a person. A manager in the
folder (below) is set up too, but all entries of its `instances.toml` are new
to it on a new host: it refuses a commit with more than one new entry, or with
an instance that the folder has too. After the setup, the host does not
read the folder by itself.

### Change the config of a host later

**In this version no commit changes the config of a host.** A change of the
folder does nothing on the host by itself. Root makes the change:

1. Change the file in `/etc/pullgate` by hand, as root. For a new instance, use
   `/add` or a manager (below); for a new version of a recipe, `pullgate recipe
   update`.
2. After an edit of `listener.toml`, run `pullgate listener accept` in a terminal
   and restart the bot: `systemctl restart pullgate-listen.service` (and
   `pullgate-channel@NAME.service` of each other channel).
3. Run `pullgate doctor`.
4. Copy the file into the folder too, so that the folder says what the host has.

An instance config with a `[config]` block is refused, on the host and in the
folder. It is for the **config instance**, which will apply the folder after a
tap. That part is not finished, so it is switched off ([DESIGN.md](DESIGN.md),
section 38). Remove the block, and the whole instance when it was only for this.

## Add instances from git

After the first install, you can add an instance with no login to the
host: a pull request in a **host repo**, a merge, `/check` (or wait for
the timer), and a tap on Apply. This works for any recipe (above) whose
setup needs no secret that you place by hand. It only **adds**
instances: each instance updates its own recipe in its `apply`
(`pullgate recipe update`).

**The host repo** has one folder for the manager with `instances.toml`,
and one folder per instance with its data:

```
manager/instances.toml
example-app/policy.toml
```

**Once, as root:** set up the manager instance. It uses the host repo,
the folder `manager`, and only the projects you allow:

```sh
pullgate bootstrap --manager --add --instance manager \
    --repo git@github.com:example/host-repo.git \
    --allow example-org/example-recipe
```

On a new host leave out `--add`: it pairs first, as above. It makes the
deploy key of the host repo (add it on GitHub, read-only), and writes
`/etc/pullgate/manager.toml` (see
[contrib/examples/manager](contrib/examples/manager/manager.toml)): `ask`
mode, `on_failure = "pause"`, the commands `pullgate instances check`,
`summary`, `apply` and `health`, `apply_timeout = "60m"`, and:

```toml
[instances]
# gh = "/opt/gh/bin/gh"   # optional (--gh PATH); default: the host's /usr/bin/gh,
#                         # else the pinned gh that install.sh keeps
allow = [
  { repo = "example-org/example-recipe", signer_workflow = ".github/workflows/release.yml" },
]
```

Only root changes `allow`, in this file: add `min_version = "X.Y.Z"` to
an entry to refuse older releases. The host repo cannot change it.

A project that does not release on GitHub: add `source` (a release
source of `/etc/pullgate/plugins.toml`) and `base` (its base URL) to its
entry, for example `{ repo = "example-org/example-recipe", source =
"example.tools/source-folder", base = "https://files.example.com/releases" }`.
Its build must still be attested by the signer workflow of `repo` on
GitHub. Its entries in `instances.toml` then name `project`, `version`
and `file` instead of `recipe` (see below), and the manager gets the
recipe from that source only. `pullgate recipe update NAME --version
X.Y.Z` and `pullgate recipe use NAME X.Y.Z` of such an instance get the
new version through the same source and base (its record names them),
after the checks of the catalog; `--url` does not fit it.

**Then, from your phone:** add an entry to `manager/instances.toml`, and
the data folder of the new instance, in one pull request:

```toml
[[instance]]
name = "example-app"
recipe = "https://github.com/example-org/example-recipe/releases/download/v1.2.3/example_1.2.3_recipe.tar.gz"
sha256 = "…the SHA-256 of the file (sha256sum FILE)…"
recipe_instance = "example"   # optional: which instance of the recipe
```

For a project whose `allow` entry names a `source` other than
source-github, name the release instead of `recipe` (only then):

```toml
project = "example-org/example-recipe"
version = "1.2.3"
file = "example_1.2.3_recipe.tar.gz"
```

Merge it. The manager asks, with the add at the top: `⚠ add
example-app: example-org/example-recipe v1.2.3 (its setup and apply run
as root)`. Tap Apply. Root checks the recipe as `recipe fetch` does, and
that the file has the pinned SHA-256, then sets the instance up as
`pullgate bootstrap --add --recipe` does: on the host repo, with
`[repo] dir = "example-app"` and the manager's deploy key, so no new key
is needed. The new instance then asks about its folder in its first run.

The rules:

- One commit adds at most one instance. Only entries that are new since
  the last applied commit count.
- Never change an entry: updates are the job of the instance itself.
- Never remove an entry while its instance is on the host. To remove
  one, as root: `systemctl disable --now pullgate-run@NAME.timer
  pullgate-apply@NAME.path pullgate-check@NAME.path`, remove it from
  `instances` in `listener.toml`, run `pullgate listener accept` (else the
  next add is refused), move `/etc/pullgate/NAME.*`,
  `/var/lib/pullgate/NAME` and `/var/spool/pullgate/NAME` away. Then
  remove the entry.
- The name of a new instance is also its folder: it may not be the
  folder of another instance.
- A refused `instances.toml` (another project, a changed entry, two new
  entries, …) gets no question, only a notice with the reason.
- A failed add is held. Fix the cause, then commit any change to
  `manager/` (a comment line is enough) to be asked again.
- The manager must stay in `ask` mode with `on_failure = "pause"`:
  `pullgate instances apply` refuses anything else, and `pullgate doctor`
  shows it as a problem.

Who can merge to the host repo and gets one tap from you can run root
code from any release of an allowed project: allow only projects you
trust as much as root (THREAT-MODEL.md, T26).

## Add an instance with a tap: `/add`

`/add` adds one instance from a checked recipe, after a question and a
tap, with no root shell for the add itself. By default the fields never
come from the chat: root writes a request file on the host, and `/add` only asks
root to look now. Only an `[[approver]]` with `update = true` may send
`/add` and tap the question.

1. As root, write `/etc/pullgate/add/NAME.toml` (root, 0600; the file
   name is the instance name):

   ```toml
   name = "example-app"
   recipe = "https://github.com/example-org/example-recipe/releases/download/v1.2.3/example-recipe_1.2.3_recipe.tar.gz"
   sha256 = "<the SHA-256 of the recipe file>"
   recipe_instance = "app"                    # optional
   repo = "git@github.com:example-org/config-repo.git"
   # branch = "main"                          # optional, this default
   # repo_dir = "hosts/example-host"          # optional: [repo] dir
   # deploy_key = "/etc/pullgate/config-repo.key"   # optional: share a key
   # known_hosts = "/etc/pullgate/git.example.com.known_hosts"   # optional
   # signer_workflow = ".github/workflows/release.yml"   # optional, this default
   # replace = true                           # move an instance that is there, see below
   ```

2. `pullgate-add.path` sees the file (or send `/add`). Root checks the
   name, fetches the recipe, checks its SHA-256 and verify-gh, and makes
   the config from the template. Nothing of the recipe runs yet. For a
   repo on an ssh host with no `deploy_key`, root makes `NAME.key` now.
3. The question shows the recipe, its version and SHA-256, what
   verify-gh checked, the repo, branch and folder, and the public deploy
   key with the GitHub page to add it. Add the key **read-only** first.
4. **Apply** runs the steps of `pullgate bootstrap --add --recipe`: the
   recipe is checked again, the setup of the recipe runs as root, then
   the config, doctor and the units. The reply says "✅ example-app is
   added", and the request becomes `NAME.toml.done`. **Skip** adds
   nothing and removes the key that root made for the question.

`/add` and `bootstrap --add` refuse when `listener.toml` differs from
what bootstrap recorded. `pullgate approver pair` and `remove` record
their changes. A change of a `[[channel]]` or an `[[approver]]` by hand
(for example to `private_chats = true`, or `update = true`) is not
recorded: after it, run `pullgate listener accept` (see "Who may
approve"). The tables `[updates]`, `[host_check]`, `[reboot]` and `[add]`
may change.

A question is open for one hour, one at a time, at most 6 in 24 hours. A
check that fails, a failed add, or a Skip is not asked again until the
file changes; `/add` asks again. `/add` with words after it is refused,
unless root turned on the opt-in below.
At the level `signed`, nothing is asked for now. `[add] test_server =
true` in `listener.toml` allows a recipe on `http://127.0.0.1:PORT`, for
tests only.

The units: `pullgate-add.path` (the request, the taps and the folder
`/etc/pullgate/add`) and `pullgate-add.timer` (after a boot and every 10
minutes: the expiry, and a missed request) start `pullgate-add.service`.
`pullgate status --add` shows who may send `/add`, the open question and
the requests that were skipped, failed or added. On a host that runs an
older version, `/update` enables the two new units; after a hand
install, run `systemctl enable --now pullgate-add.timer pullgate-add.path`
and `systemctl start pullgate-add.service`. How it works:
[DESIGN.md](DESIGN.md) section 34; what it trusts:
[THREAT-MODEL.md](THREAT-MODEL.md) T40.

### Move an instance with its own scripts to a recipe: `replace = true`

An instance that you set up by hand can move to a recipe with a tap. Write
the same request file, with the `name`, `repo`, `branch` and `repo_dir`
that the instance has now, and with `replace = true`. Leave `deploy_key`
and `known_hosts` out: the instance keeps its own.

- The question starts with `⚠ replace NAME: OWNER/RECIPE vX.Y.Z (its setup
  and apply run as root)`. It names the old commands that go away, and
  each setting of the old config that the new one does not keep. An
  argument that looks like a secret is not shown, but keep secrets out of
  the commands anyway.
- **Apply** does what `pullgate bootstrap --add --recipe URL
  --replace-config` does. The repo, the deploy key, the host keys, the
  check user, the approvers, `[github]`, `[promotion]`, the sinks,
  `on_failure = "pause"` and the `[limits]` that the recipe does not set
  stay (but never `allow_older = true`), and so does what was applied. The mode becomes `ask`. The old config is
  copied to `NAME.toml.bak-…`; your old scripts stay on the disk.
- While the instance has an open question or an apply runs, the replace
  waits, and a message says so. Answer that question first.
- When a step fails, the old config is there again and the instance runs
  on. When the host stops in the middle, the next start of `pullgate add`
  puts it back and tells you. What the setup of the recipe did to the host is not undone.
- To go back after a good replace, run the command of the reply as root:
  it copies `NAME.toml.bak-…` over `NAME.toml`, and puts back or removes
  `NAME.recipe`. Skip an open question of the instance first.

It works only from a request file of root, never from the chat. A manager
instance, and an instance that a manager added, cannot be replaced.

### The opt-in: `/add` with fields from the chat

On a host with no manager and no instance that writes request files, a
request file still needs a root shell. As root, you can let the chat
send the fields instead. It is **off by default**. Turn it on in
`/etc/pullgate/listener.toml`, then restart `pullgate-listen.service`:

```toml
[add]
telegram = true
# Only recipes of these projects, signed by this workflow (the default
# is .github/workflows/release.yml):
telegram_allow = [{ repo = "example-org/example-recipe" }]
```

Then send `/add` with the fields of a request file on the next lines:

```
/add
name = "example-app"
recipe = "https://github.com/example-org/example-recipe/releases/download/v1.2.3/example-recipe_1.2.3_recipe.tar.gz"
sha256 = "<the SHA-256 of the recipe file>"
repo = "git@github.com:example-org/config-repo.git"
```

Root checks it as a request file (the same parser, size and rules), and
also that the project and signer workflow are in `telegram_allow`. The
chat may not set `replace`, and may not name `deploy_key`, `known_hosts`
or a local repo (paths of root's files): for those, root writes a request
file. If
anything is wrong, a "❌ Not taken" message says why and nothing is kept.
Else the question comes as above, with a first line `⚠ asked from the
chat`. Skip or expiry removes the request; send it again to ask
again.

**The risk:** whoever controls the Telegram account of an approver with
`update = true` can then add an instance from any release of a listed
project, and run its setup as root after a tap (THREAT-MODEL.md, T40).
List only projects you trust as much as root.

## Config

The instance config `/etc/pullgate/NAME.toml`:

```toml
mode = "ask"              # "ask" (default), "auto" (no question; for development hosts) or "off"
on_failure = "rollback"   # "rollback" or "pause"; the default is "pause"
host = "example-host"     # shown in each message

[repo]
url = "ssh://git@git.example.com/owner/config-repo.git"
branch = "main"
deploy_key = "/etc/pullgate/NAME.key"
known_hosts = "/etc/pullgate/NAME.known_hosts"
dir = "example-app"       # optional: the instance acts only on this folder of the repo

[commands]
check = ["/path/to/check"]       # optional; runs as check_user; a failure means no question;
                                 # exit 3 means "nothing to apply on this host": no question, no message
summary = ["/path/to/summary"]   # optional; runs as check_user; its output is in the question;
                                 # a line that starts with "WARN: " is shown at the top of the question
                                 # (at most 10 of them: print the most important first)
summary_required = false         # true: a failed summary, or one longer than 64 KiB, sends no question (as a failed check)
apply = ["/path/to/apply"]       # required; runs as root after Apply; the first 10 lines it
                                 # writes to $PULLGATE_REPORT_FILE are added to the applied/failed message
                                 # (a summary, counts and names of steps, for $PULLGATE_SUMMARY_FILE is
                                 # shown there and in "pullgate status": DESIGN.md section 11)
health = ["/path/to/health"]     # optional; runs as root after apply
drift = ["/path/to/drift"]       # optional; runs as root on the applied commit, read-only;
                                 # exit 1 means drift (see "Drift report")
drift_timeout = "15m"
reboot = ["/usr/bin/systemctl", "reboot"]  # optional; apply may exit 10: "staged; a reboot finishes it"
boot_timeout = "30m"             # the most time health may take after the boot
check_user = "pullgate-check"
check_sandbox = "default"        # "default" or "systemd": a transient unit for each check and summary
# check_network = false          # only with "systemd": true gives check and summary the network
# check_memory = "1G"            # only with "systemd": the most memory, "32M" to "64G" (M, G or T)
# check_tasks = 256              # only with "systemd": the most processes and threads, 8 to 65536

[watch]
# A warning for each changed path that matches: "gate/**" for all of the
# folder gate, not "gate/" or "gate". pullgate doctor checks them on Linux.
# On macOS and Windows the letter case does not count. On macOS, use only
# a-z, 0-9 and . _ - in a pattern: "é" or "й" has two forms there.
paths = ["policy/**", "*.toml"]

[limits]
questions_per_day = 10
approval_ttl = "12h"
max_failed_tries = 1
allow_older = false
settle = "0"           # e.g. "30m": ask only when the branch has not changed for this long
reask_after = "0"      # e.g. "24h": ask a skipped or expired commit once more after this time
drift_notices_per_day = 3

[drift]
reapply = "off"        # or "ask": the drift notice has the button "Apply the same commit again"
```

The commands get these environment variables: `PULLGATE_SHA`,
`PULLGATE_OLD_SHA`, `PULLGATE_TREE` (a clean, read-only copy of the commit),
`PULLGATE_OLD_TREE` (the same for the applied commit),
`PULLGATE_CHANGED_FILES` (a file with the changed paths, each ended by a NUL
byte), `PULLGATE_FAILED_SHA`, `PULLGATE_ROLLBACK` and `PULLGATE_INSTANCE`
(and, for `apply`, `PULLGATE_REPORT_FILE` for a few lines to the owner and
`PULLGATE_SUMMARY_FILE` for a short summary with counts and names of steps;
`PULLGATE_INSTANCES_FILE` for a manager, above; `PULLGATE_DRIFT` and
`PULLGATE_REAPPLY` for the drift report, below; `PULLGATE_AFTER_BOOT` for
health after a boot, in "Applies that need a reboot").
The full list of keys and what they do is in [DESIGN.md](DESIGN.md),
sections 5 and 11.

**One folder of the repo: `[repo] dir`.** With `dir`, the folder **is**
the tree of the instance: `PULLGATE_TREE` and `PULLGATE_OLD_TREE` hold
only that folder, and the changed files, the `[watch]` patterns,
`max_files`, `max_tree_bytes` and the commit list of the question are all
relative to it and count only it. A commit that does not change the
folder (its git tree ID is the same) changes nothing for the instance: an
open question stays open, a Skip or a held commit stays as it is, and
`settle` does not start again. `pullgate status NAME` shows the commit
the instance acted on (`acted on:`) and the newer branch tip that does
not change the folder (`branch tip:`). Before the first apply, a commit
without the folder waits quietly, so you can set up the instance before
its data is in the repo. A folder that was applied and is gone later is
refused, with one notice. `dir` is a path relative to the top of the
repo, with no `..`, `.git` or empty part. Files outside the folder are
not part of the instance: do not share a file between instances.

**A stronger sandbox for check and summary: `check_sandbox = "systemd"`.**
`check` and `summary` read text from the repo before the tap, so that text
may be hostile. By default they run as `check_user` inside the sandbox of
`pullgate-run@.service`: a read-only system and a private `/tmp`, but
`check_user` can still read every file that others may read, and use the
network. With `check_sandbox = "systemd"`, pullgate asks systemd to start
each `check` and each `summary` in its own transient unit
(`systemd-run`), as `check_user`, with:

- only the trees and the list of changed files, read-only, under
  `/run/pullgate-check/` (`PULLGATE_TREE` is `/run/pullgate-check/new`,
  `PULLGATE_OLD_TREE` is `/run/pullgate-check/old`);
- no `/etc/pullgate`, `/var/lib/pullgate`, `/var/spool/pullgate` or
  `/var/lib/pullgate-listener` at all. The settings of the recipes
  (`/etc/pullgate-recipes/NAME/`) stay readable;
- no network and no `/run` (`check_network = false`), at most `check_memory` of memory
  and no swap, at most `check_tasks` processes and threads, and
  `check_timeout`;
- every setting of the default sandbox, and no capabilities.

Use it when your `check` or `summary` parses files from many writers (YAML,
compose files, SQL), or runs a large parser. It needs systemd 248 or newer with cgroup v2
(`pullgate doctor` checks the version), a `check_user` in no other groups than its
own, `check` and `summary` programs outside pullgate's own folders
(for example in `/usr/local/lib`), and no `$` in their arguments (systemd
would expand it). A command that needs the network, for
example to check a signature on a registry, needs `check_network = true`,
or move that step to `apply`. A recipe says so in its README. A recipe
template may set these keys; `pullgate recipe update` and
`bootstrap --replace-config` keep a `check_sandbox = "systemd"` that you
set. `pullgate doctor` and `/doctor` show which sandbox an instance uses.

**What happens when an apply fails** is your choice per instance:

- `on_failure = "rollback"`: pullgate runs `apply` again with the last good
  commit, then `health`. So `apply` must be safe to run again on an older
  tree. If the rollback fails too, the instance is **broken**: the host
  may be in a half state. pullgate tells you once, with the reason. Then it
  asks only for a fix forward (a newer commit on top of the failed one),
  with a warning, also in `auto` mode, and tries no rollback. A fix forward
  that works ends it, or root runs `pullgate status NAME --resume` after a
  look at the host.
- `on_failure = "pause"`: no rollback. The failed commit is held and not
  tried again. A newer commit is still asked, with a warning at the top, so
  you can fix it forward.

`pullgate status NAME` shows the state. As root:
`pullgate status NAME --pause` stops the instance,
`pullgate status NAME --resume` starts it again, and
`pullgate status NAME --ask-again` asks about the tip again. If a question
for the tip is still open (for example its Telegram message was lost), it
closes that question too: the next run sends a new question, and the Apply
button of the old one no longer works.

### Who may approve

`/etc/pullgate/listener.toml` lists the channel and the people who may
approve (DESIGN.md section 30). `pullgate bootstrap` writes it, with you
as the approver `owner`:

```toml
instances = ["config-repo"]

[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
[channel.settings]
chat_id = 123456789          # the private chat with you, or a group

[[approver]]
name = "owner"
channel = "telegram"
id = "123456789"             # the Telegram user ID, as a string
update = true                # may send /update and approve an update
reboot = true                # may send /reboot and tap Reboot now
```

Add an `[[approver]]` for each other person who may tap Apply or Skip,
or send commands (`/check`, `/status`, `/pause`, …), in that chat. Each
command names who sent it, and an instance takes it only from one of its
`approvers` (below). Only an approver with `update = true` may send
`/update`, tap **Update…** and approve an update of pullgate, and only one
with `reboot = true` may send `/reboot` (see "Reboot with a tap"). Both are
off by default; the owner of the old keys (`owner_id`) has both.
`update = true` also allows `/add` (see "Add an instance with a tap").

An instance config may allow only some of them, by name:

```toml
approvers = ["owner"]        # default: every [[approver]]
```

A tap of anyone else is refused and logged, and the question stays open.

**Each person in their own private chat.** In a group, every member
reads every question, also a member who is not an approver, and a group
can get new members. To ask each approver in their own private chat
with the same bot, set `private_chats = true` instead of `chat_id`:

```toml
[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
[channel.settings]
private_chats = true

[[approver]]
name = "owner"
channel = "telegram"
id = "123456789"
update = true

[[approver]]
name = "second-admin"
channel = "telegram"
id = "987654321"
```

Each approver of an instance then gets its questions, replies and
notices in their own chat with the bot. A tap or a command counts only
there. The first tap wins: every copy shows "Apply tapped by NAME." and
loses its buttons. Messages about `/update` and `/add` go only to approvers
with `update = true`, and about `/reboot` only to those with `reboot = true`.
Each approver must send `/start` to the bot once, so that the bot may
write to them. `pullgate doctor --telegram` checks each chat. Do not run
two channels with the same bot: taps get lost.

**Add and remove an approver.** As root on the host:

```sh
pullgate approver pair second-admin              # --channel telegram, --update
pullgate approver remove second-admin            # --channel telegram
```

`pair` stops the channel for at most 10 minutes, prints a one-time
code, and waits for it in a private chat with the bot (never a group).
The person who sends it becomes the approver `second-admin`: nobody
types an ID. Without `--update` they cannot approve `/update` or `/add`.
`remove` takes out the `[[approver]]` and its `[[passkey]]` tables. It
refuses while an instance config names the person in `approvers`, and
says which file. `pair` starts the channel again if it ran before, and
`remove` restarts the running channels. If you edit `listener.toml`
by hand, restart the channel units after it
(`systemctl restart pullgate-listen.service`, and
`pullgate-channel@NAME.service` for each other channel).

**After an edit of a `[[channel]]` or an `[[approver]]` by hand** (for
example from `chat_id` to `private_chats = true`), `pullgate doctor`
reports "bootstrap drift", and `bootstrap --add` and `/add` refuse the
host, because the file is not the one that bootstrap recorded. When the
edit is yours, accept it as root, in a terminal:

```sh
pullgate listener accept
```

It checks the file, shows its channels, approvers and other settings, and
asks. After `yes` it records the file as it is now. It does not change
`listener.toml`, and you do not pair again. If you did not make the edit,
do not accept it: find what wrote the file.

**What a group shows.** In a group, every member sees each question,
each reply and each name of an approver, and anyone who can add members
can add more readers. Only approvers can tap or command, but the others
can read. Use private chats when that matters.

**Who tapped.** In a group, Telegram does not show who tapped a button.
So pullgate names the approver (the `name` of the `[[approver]]`, never
the ID): the question changes to "Apply tapped by second-admin.", the
answer of the host says "✅ Applied 1a2b3c4 by second-admin.", the
other channels show "decided by second-admin on the channel telegram",
and a later tap on the question answers "Already decided by
second-admin.". `pullgate status NAME` shows the last decision on the
line `decision:`, and the events `approved`, `skipped` and
`apply_started` carry the name as `approver`.
A command of anyone else (`/pause NAME`, `/check`, …) is dropped for that
instance and logged on the host.
A config that nobody can approve (an empty list, a name that is not an
`[[approver]]`) is an error: the instance does not run, and
`pullgate doctor` names it. A recipe cannot set `approvers`.

**A host with no bot (Linux).** With only plain `mode = "auto"` instances you
need no bot and no `listener.toml`: nothing is asked. The user of `[listener]
user` must still exist. An instance there may not use `approvers`,
`approval_level = "signed"`, `[config]`, `[instances]`, `[promotion]`,
`[[sink]]`, `[github]` or `[drift] reapply = "ask"`, and there is no
`/update`: use `install.sh`. Its messages go to the journal, where everyone
who may read the journal reads them. To pause it: `sudo pullgate status NAME
--pause`. After a failed rollback nothing can ask you about a fix: look at the
host, then run `sudo pullgate status NAME --resume`. `pullgate doctor` checks
such a host too.

Do not start `pullgate-listen.service` there; best is not to have the unit file
at all. A start leaves `/var/lib/pullgate-listener`, and then pullgate takes
the host for one that had a bot. Such a host stops without `listener.toml` (exit 78), so that a lost
file does not take the brake from you. Only a listener that never ran from its
unit, set up by hand with its token and state in other places, leaves no trace.
If you started the unit by mistake, or want to end a bot on purpose
(`bootstrap-owned.json` also holds what doctor compares to see that a deploy
key, the known hosts or a mode changed; doctor cannot do that any more):

```sh
sudo systemctl disable --now pullgate-listen.service
# The same for each other channel: pullgate-channel@NAME.service
sudo systemctl reset-failed pullgate-listen.service
sudo rm -f /etc/systemd/system/pullgate-listen.service
sudo systemctl daemon-reload
sudo rm -f /etc/pullgate/listener.toml /etc/pullgate/bot-token /var/lib/pullgate/bootstrap-owned.json
sudo rm -r /var/lib/pullgate-listener
sudo pullgate doctor
```

**An instance that is not in `instances` (Linux).** A host with a bot can have
an instance that nobody hears of: leave it out of `instances` in
`listener.toml`. No channel serves it, so:

- in `mode = "auto"` it works. Its messages go to the journal, where everyone
  who may read the journal reads them (`journalctl -t pullgate`);
- in `mode = "ask"` nobody can approve. It applies nothing, and each run fails
  with an error that says how to fix it: add it to `instances`, or set `mode =
  "off"`;
- no tap and no command counts for it. To pause it: `sudo pullgate status NAME
  --pause`. After a failed rollback, look at the host, then run `sudo pullgate
  status NAME --resume`;
- `pullgate doctor` has a note for it, but does not check it. `sudo pullgate
  doctor NAME` does.

A folder with the config of a host (`pullgate config check`, `bootstrap
--from-repo` and the config instance) cannot have such an instance: each
`NAME.toml` there must be in `instances`.

You can add it later: put it in `instances`, run `sudo pullgate listener
accept`, and restart the channel units (above). You get the messages from then
on. The old ones are in the journal, and are not sent. A commit that waits for
a tap is asked again.

The old keys `owner_id`, `chat_id`, `api_url` and `token_file` at the top
of `listener.toml` still work until at least 2027-06-30 (and for six
releases after 0.12.0). `pullgate doctor` prints the exact
`[[channel]]` and `[[approver]]` that replace them.

**Signed approvals.** At the level `chat` (the default) the channel's
word that an approver tapped is enough. At the level `signed` the
approver signs each decision with a passkey (a security key, or the
passkey of a phone), so a stolen chat account or a broken channel cannot
approve. Root checks the signature against its own record of the
question. To use it:

1. Put the signing page (`contrib/signing-page/`: `index.html`,
   `sign.js`, `sign.css`) on an https site that you control, for example
   `https://approve.example.com/`. It is a static page; it sends nothing
   to any server.
2. Tell the host where it is, in `listener.toml`:

   ```toml
   [signing]
   rp_id = "example.com"                      # your domain
   origin = "https://approve.example.com"     # the site of the page
   page = "https://approve.example.com/index.html"
   # refuse_synced_passkeys = true            # only keys that cannot be copied
   ```

3. Enroll each approver's passkey on the host, as root:

   ```sh
   pullgate approver add owner --channel telegram --id 123456789
   ```

   It prints a link. Open it on the device with the passkey, make the
   passkey, and paste the text that the page shows back into the
   command. It prints the key's fingerprint and adds a `[[passkey]]` to
   `listener.toml`. To revoke a key, remove its `[[passkey]]`.
4. Set `approval_level = "signed"` in an instance config, or in
   `listener.toml` for every instance.

A question then has one button, "Sign with a passkey". It opens the page,
which shows the host, the instance, the full commit and the text of the
question. Tap "Sign apply" or "Sign skip", then send the text that the
page shows to the chat. Apply and Skip taps count for nothing on such a
question. `/update` needs `signed` when any instance on the host does.
Commands (`/check`, `/pause`, …) never need a signature.

**How the channel runs.** `pullgate-listen.service` starts
`pullgate channel-exec` as root, inside the sandbox of the unit. It checks the channel plugin of
`listener.toml` (for Telegram, the pullgate binary itself) and its SHA-256
on the file it holds open, and that its user is the listener user
(`updates.listener_user`, default `pullgate`). Then, in its own mount
namespace, it hides `/etc/pullgate`, `/var/lib/pullgate` and the spool
(but for the channel's own folders), makes `/tmp` private and `/`
read-only, drops to that user with no other groups and no new
privileges, and runs the channel. So the channel cannot read an instance
config or root's state, whatever their modes. The journal of the unit
shows "the channel passed its checks" at each start; `pullgate doctor`
checks the same plugin.

**More than one channel.** A host may have up to 4 `[[channel]]`
tables, for example a second Telegram bot in another chat. The first
one runs in `pullgate-listen.service`. Each other one needs a user of
its own and its own unit. As root:

1. Make its user: `useradd --system --no-create-home pullgate-backup`.
2. Put its bot token in `/etc/pullgate/channel-backup.secret` (root,
   mode 0600).
3. Add the `[[channel]]` below to `listener.toml`.
4. Start its unit: `systemctl enable --now pullgate-channel@backup.service`.

The unit gives the channel `/etc/pullgate/channel-NAME.secret` as its
credential. To use `secret_file` instead, clear `LoadCredential=` in a
drop-in (`systemctl edit pullgate-channel@NAME.service`).

```toml
[[channel]]
name = "backup"              # it runs as the user pullgate-backup
plugin = "code6x.pullgate/channel-telegram"
[channel.settings]
chat_id = 987654321

[[approver]]
name = "helper"
channel = "backup"
id = "987654321"
```

Root asks each instance on every channel where it has an approver
(drift notices go to the first channel only). The
first valid decision wins, and the other channels show that it was
decided there. A tap on a channel after the first takes up to about 10
seconds more (`pullgate-channel-wake.timer` looks for it). When Apply
and Skip come in at the same time, Skip wins.
A later tap is refused. `pullgate doctor` checks the user and the unit
of each channel.

**Another channel than Telegram.** pullgate ships only channel-telegram,
but a `[[channel]]` can run any plugin of the type `channel` (Linux only).
A channel can say "approved", so install only one that you trust like a
recipe that runs as root. No instance config, unit or repo changes. As
root, for the first channel:

1. Copy the plugin to a folder that only root can write, for example
   `/usr/local/lib/pullgate/plugins/channel-example`, mode 0755.
2. Add it to `/etc/pullgate/plugins.toml` (mode 0644):

   ```toml
   [[plugin]]
   id = "example.chat/channel-example"
   type = "channel"
   path = "/usr/local/lib/pullgate/plugins/channel-example"
   version = "1.0.0"
   sha256 = "…"                # sha256sum of the file
   user = "pullgate"           # the listener user; pullgate-NAME for a later channel
   ```

3. Stop the channel, and remove the state of the old plugin:
   `systemctl stop pullgate-listen.service` and
   `rm -f /var/lib/pullgate-listener/state.json`.
4. Put the secret of the new channel in `/etc/pullgate/bot-token` (root,
   mode 0600; the name is the same for every plugin; an empty file when it
   needs no secret).
5. In `listener.toml`, change the `[[channel]]` and its approvers. The
   plugin says which settings it knows and what the ID of a person is:

   ```toml
   [[channel]]
   name = "example"
   plugin = "example.chat/channel-example"
   [channel.settings]
   server = "https://chat.example.com"

   [[approver]]
   name = "owner"
   channel = "example"
   id = "@owner:chat.example.com"
   update = true
   ```

6. `systemctl start pullgate-listen.service`, then
   `pullgate listener accept` and `pullgate doctor`. For a question that
   was open, run `pullgate status NAME --ask-again`.

To update the plugin, stop the channel first, or the old one still counts
until its next start: `systemctl stop pullgate-listen.service`, replace the
file, change `version` and `sha256` in `/etc/pullgate/plugins.toml`, then
`systemctl start pullgate-listen.service` and `pullgate doctor`.

pullgate checks the plugin (its file, SHA-256 and type) at each start of
the channel and before each question and decision. When a check fails, it
asks nothing there and applies nothing. What the channel wrote is removed,
and its open questions are closed; after the fix, pullgate asks about the
commit again.

If you no longer trust a plugin: stop its unit, take its `[[plugin]]` out of
`plugins.toml`, and start each root unit once: `pullgate-run@NAME.service`
of each instance, `pullgate-update.service`, `pullgate-reboot.service` and
`pullgate-add.service`. For a first channel each start fails, and that is
right: it closes the questions that the plugin has seen, and removes what
it wrote. When such a start does not fail, or the journal says `busy`,
another start was still at work: start the unit again.

`pullgate approver pair` works only with Telegram: for another channel,
write the `[[approver]]` by hand. How to write a channel plugin: DESIGN.md
section 30, "Another channel plugin".

## GitHub deployments (optional)

If the config repo is on GitHub, pullgate can post each apply to it as a
**deployment**. The repo's **Deployments** page (on the right of the repo
page, and at `https://github.com/OWNER/REPO/deployments`) then shows, for
each host, which commit is live and since when, with the history:

| on the host | on GitHub |
|---|---|
| the apply starts | a new deployment of the commit, `in_progress` |
| applied | `success`: this commit is live; the one before becomes `inactive` |
| failed, rolled back | `failure` on the new commit; the old commit gets a new deployment and `success` |
| failed, the rollback failed too (broken) | `failure`, then `error` on the old commit |
| failed, held | `failure` |
| a fix forward passed or failed | `success` or `error` |
| an apply that was cut off | `error`: "cut off: check the host" |

It is off by default. It is the shipped sink `code6x.pullgate/sink-github`
(see [Events and sinks](#events-and-sinks-optional)). A GitHub problem
(GitHub down, a timeout, a refused token, a bad token file) never stops or
changes a deploy: the events wait in a root-only queue and go out later,
for up to 24 hours. The status of an apply may show on GitHub a little
after the apply started.

The description of a deployment names the approver who tapped Apply, for
example "pullgate apply, approved by second-admin" (nothing in `auto`
mode). It is the `name` of the `[[approver]]` in `listener.toml`, never
the Telegram ID. Everyone who can read the deployments of the repo can
read it, so for a public repo, everyone: choose names that you are fine
to show, such as `owner` or `second-admin`.

**The summary of each apply on GitHub** is off by default. With `summary =
true` in the `[[sink]]`, the last status of an apply also says what it
did, when the recipe writes a summary (the `ansible` recipe does): "held:
the host may be in a half state; ok 5, changed 2, failed 1, skipped 0: db : start".
It has the counts and the names of the failed steps, cut at the 140
characters that GitHub allows: never a value, a diff or the text of an
error. All names are on the host, in `pullgate status NAME`. **Everyone who
can read the repo can read it; for a public repo, everyone.** The names can
say how the host is set up, so turn it on only when that is fine. The token
needs no other right than the one below (Deployments: Read and write).

**1. Make a token.** On GitHub: Settings, Developer settings, Personal
access tokens, **Fine-grained tokens**, Generate new token. Pick:

- an **expiry date** (make a new token before it ends; pullgate tells you
  once a day when GitHub refuses the token);
- **Repository access: Only select repositories**, and only the config
  repo;
- **Repository permissions: Deployments: Read and write**, and nothing
  else (GitHub adds Metadata: Read itself).

**2. Put it on the host.** As root, make the system user `pullgate-sink`
(no home, no shell), if no other sink made it yet. Write only the token to
`/etc/pullgate/NAME.github-token`, then make the file owned by
`pullgate-sink` with mode 0600. The token is read only by the sink, as
that user, never by root.

**3. Add the sink** to `/etc/pullgate/NAME.toml`:

```toml
[[sink]]
name = "github"
plugin = "code6x.pullgate/sink-github"
secret_file = "/etc/pullgate/NAME.github-token"   # pullgate-sink, mode 0600
settings = { repository = "owner/config-repo", environment = "example-host" }
# summary = true   # optional: also the summary of each apply (who can read it: above)
# for GitHub Enterprise, add to settings: api_url = "https://ghe.example.com/api/v3"
```

- **One environment for each host.** Hosts that follow one repo often use
  the same instance name, so the environment must be different for each
  host, not for each instance. If two hosts shared one, a `success` on one host would make
  the other host's deployment `inactive`, and GitHub would show the wrong
  commit.
- **Everyone who can read the repo sees the environment names**, and when
  each apply happened, failed, became broken or was cut off. On a public
  repo, use a name that does not name the host (for example `site-a`).
- **Deployment events start workflows.** Each deployment and status sends a
  `deployment` or `deployment_status` event. A GitHub Actions workflow with
  `on: deployment` or `on: deployment_status` runs the workflow file of the
  deployed commit, with the repo's secrets, and webhooks and apps get the
  events too. Someone with the token could start them for any commit. So:
  **no deployment workflows and no deployment webhooks on the config
  repo.**

**4. Check it**, as root: `pullgate doctor NAME --github` reads the repo
and its deployments with the token (it writes nothing; write access is
checked only by the first post). `pullgate status NAME` shows the line
`sink github`: what waits, the last OK and the last error. A recipe never
sets a `[[sink]]`, and `bootstrap --recipe`, `recipe update` and `recipe
use` keep the sinks of the old `NAME.toml`. Linux only.

**The old `[github]` block.** Before pullgate had sinks, this was a
`[github]` block with `repository`, `environment`, `token_file` and
`api_url`, and a token file owned by root. It still works until
2027-06-30: pullgate reads it as the sink `github`, and runs that sink as
root. `pullgate doctor` names it and prints the exact `[[sink]]` that
replaces it, with the steps (make `pullgate-sink`, copy the token to a
file of its own, then in one edit remove the `[github]` block and add the
`[[sink]]`). The GitHub posts are the same before and
after. Posts that waited in the old queue when you updated pullgate are
not sent. With `[promotion]` the same steps hold: the promotion rule
asks the sink of sink-github, the old block or the `[[sink]]`.

## Promotion (optional)

Many owners have a test host and a real host that follow the same config
repo. With `[promotion]`, the real host asks about a commit only when the
test host has applied it with `success`, as GitHub deployments show
(section "GitHub deployments" above). It makes pullgate ask **less**,
never apply more. Both hosts post with sink-github (a `[[sink]]`, or the
old `[github]` block), each with its own `environment`. The real host
asks its sink of sink-github: the plugin reads GitHub as its own user,
with its own token. Root never reads the token.

On the real host, in `/etc/pullgate/NAME.toml`:

```toml
[promotion]
from = "test-host"  # the environment of the test host
min_age = "0s"      # optional, default 0s: ask at once after the success there
# sink = "github"   # optional: the [[sink]] that answers
```

Without `sink`, pullgate takes the one sink of
`code6x.pullgate/sink-github`, also when other sinks are there. With two of
them, name one. With none of them, it takes the one sink that is not
`code6x.pullgate/sink-http` (sink-http cannot answer). With more than one
such sink, name one. Another sink can answer too, when its plugin has the
operation `promotion`; trust it as you trust the test host, because it
decides when a commit is asked. Set `sink` when the instance has a sink
that pullgate does not ship: else a change of the `[[sink]]` blocks can
change which one decides. `pullgate doctor` and the log name it. A sink without that operation makes every
commit wait, and `pullgate doctor` says so.

- A run asks about the tip only when the environment `from` has a
  deployment of **this exact commit** with `success`, and **no `failure`
  and no `error`** of any deployment there since that success. Until then
  the run logs "waiting for promotion" and does nothing else: no check, no
  summary, no question. The next run looks again.
- **No answer from the sink** (GitHub not reachable, a rate limit), an answer that pullgate
  cannot read, or a sink plugin that fails: the commit waits. A refused token gives a notice once a
  day.
- A failure in `from` while the question is open **closes the
  question** at the next run: a tap on it applies nothing, and the same
  commit is not asked again. The way forward is a newer commit that
  passes the test host.
- `pullgate status NAME` and `/status` show a line `promotion:`, for
  example `waiting: no success of SHA in test-host yet` or
  `promoted at TIME`. The question has the line "Promoted from test-host:
  success since TIME."
- It also holds in `auto` mode, for a fix forward in the broken state,
  and after `--ask-again`. In an emergency, remove the block.
  `pullgate apply` never asks GitHub: an outage never blocks a tap.

**Make the success mean "accepted".** A wait proves little when nobody
uses the test host. Let the test host's `health` run your acceptance
tests: pullgate posts `success` only after `apply` and `health` pass, so
the real host is asked as soon as the tests pass. On the test host:

```toml
[commands]
apply = ["/usr/local/lib/pullgate/apply.sh"]
# health runs after apply; a failure is a failed apply (a rollback or a
# hold, by on_failure), and GitHub gets "failure", so the real host waits.
health = ["/usr/local/lib/pullgate/acceptance-tests.sh"]
apply_timeout = "30m"   # the most time of apply, and of health
```

```sh
#!/bin/sh
# /usr/local/lib/pullgate/acceptance-tests.sh (root, 0755): exit 0 only
# when the host really works.
set -eu
curl --fail --silent --max-time 10 https://test-host.example.com/health >/dev/null
/usr/local/lib/pullgate/smoke-tests.sh
```

Use `min_age` only when the test host is really used, for example
`min_age = "24h"` for a day of real use.

**Known limits.**

- **A busy branch can wait for ever.** Only the tip is asked. When commits
  come faster than the test host applies them (or than `min_age`), no tip
  is promoted.
- **The test host must act on the same commit.** A commit that the test
  host's check marks "nothing to apply" (exit 3), or, with `[repo] dir`,
  a commit that does not change the test host's folder, gets no
  deployment there, and the real host waits for it.
- **Any token of the repo can post a `success`.** A fine-grained token is
  for a repo, not for an environment. Give each host its own token, and
  use `mode = "auto"` with `[promotion]` only when every host with a token
  of the repo is trusted as much as the real host (THREAT-MODEL.md T34).

A recipe never sets `[promotion]`; `bootstrap --recipe`, `recipe update`
and `recipe use` keep the block. Linux only. The details:
[DESIGN.md section 26](DESIGN.md#26-promotion-between-environments-promotion).

## Drift report

pullgate knows which commit it applied. With a **drift command** it also
finds out when the host no longer matches it: a file edited by hand, a
package update that changed a service, a stopped container. It only
reports. It never fixes anything.

1. Write a drift command, or take one from a recipe. It runs as root, in a fresh copy of the **applied** commit
   (`PULLGATE_TREE`, with `PULLGATE_SHA` and `PULLGATE_DRIFT=1`). It exits
   **0** when the host matches, **1** when it differs (its output says
   what), and anything else when it cannot tell.
2. Set it in `/etc/pullgate/NAME.toml`:

   ```toml
   [commands]
   drift = ["/usr/local/sbin/config-drift"]
   drift_timeout = "15m"   # the default
   ```

3. Start the timer, which runs it every hour: as root,
   `systemctl enable --now pullgate-drift@NAME.timer`. The timer is
   optional, so `bootstrap` does not enable it (only `bootstrap --from-repo`
   does, for an instance of the folder with `drift`).

Rules for the drift command:

- **Only read.** Use `--check`, `--diff`, `config`, `inspect`,
  `is-active`, `cmp`. The unit makes the file system read-only, but it
  cannot stop a command that asks systemd, Docker or Podman to change
  something (`systemctl restart`, `docker stop`). Never do that.
- **Print names, not content**: "policy.toml differs", not a diff of the
  host file. The output goes to Telegram, and a host file may hold a
  secret that someone put there by hand.
- **Print stable text**: no times, no counters, a fixed order. pullgate
  sends a notice only when the text (or the applied commit) changes, so
  the same drift is reported once.

An example that compares one installed file with the tree:

```sh
#!/bin/sh
# /usr/local/sbin/config-drift
[ -e /etc/app/app.conf ] || { echo "/etc/app/app.conf is missing"; exit 1; }
cmp -s "$PULLGATE_TREE/app.conf" /etc/app/app.conf
case $? in
0) exit 0 ;;
1) echo "/etc/app/app.conf differs from the applied commit"; exit 1 ;;
*) echo "cmp could not compare /etc/app/app.conf"; exit 2 ;;
esac
```

What you get on Telegram:

- one notice for each new drift, with the end of the output;
- "Drift is gone" once, when the host matches again;
- a notice when the drift command fails, at most once a day;
- at most `[limits] drift_notices_per_day` (default 3) in 24 hours.

**Apply the same commit again.** With

```toml
[drift]
reapply = "ask"
```

the drift notice has the button **Apply the same commit again** (for 24
hours). The tap is only a request: the host then sends the normal question
about the applied commit, with the drift in it, and you tap Apply or Skip
as for any commit. It asks only when its own last drift run found a drift
on the applied commit (at most a day ago), the instance is not paused,
off, broken or held, no question is open, and `questions_per_day` allows
it. Also in `auto` mode it asks. `apply` gets `PULLGATE_REAPPLY=1`, and
`PULLGATE_SHA` and `PULLGATE_OLD_SHA` are the same commit. A failed apply
is not rolled back (there is no older commit); the commit is held, and a
newer commit is asked, so you can fix it forward. The default
`reapply = "off"` only reports.

A drift run does nothing while the instance is paused, off, broken, holds
a failed commit, or has no applied commit yet. When a run or an apply
holds the lock, it logs "busy" and skips this time. It runs at most once
per 10 minutes, and `drift_timeout` is at most 25 minutes; an apply that
comes during a drift run waits for it.
`pullgate status NAME` and `/status` show the last result in the line
`drift:`, and `pullgate doctor` says when the timer and the config do not
match, or the last drift run is old.

Rules and details: [DESIGN.md section 25](DESIGN.md#25-the-drift-report-pullgate-drift).

## Host check

A host often runs several instances. Each instance's `health` checks
only that instance's change. The **host check** checks the whole host:
what all instances set up, and what can break between applies (a full
disk, a crashed service, an expired certificate, a change by hand). It
only reports. It never rolls back or holds a commit: that is the job of
`health`.

1. Write a check, as a file of root (for example
   `/usr/local/sbin/host-check`). It runs as root, with no tree. It exits
   **0** when all is well, **1** when there are problems (one per line),
   and anything else when it cannot tell.
2. Add the table to `/etc/pullgate/listener.toml` (by hand; it never
   comes from a repo):

   ```toml
   [host_check]
   command = ["/usr/local/sbin/host-check"]
   timeout = "2m"            # the default; at most 25m
   interval = "1h"           # the default; 5m to 168h, or "off"
   notices_per_day = 3       # the default
   ```

3. As root: `systemctl restart pullgate-listen.service` (the listener
   then reads the notices of the host check; with more than one
   `[[channel]]`, only the first channel gets them) and
   `systemctl enable --now pullgate-host-check.timer pullgate-host-status.path`
   (bootstrap and `/update` enable them; without `[host_check]` each run does nothing).

When it runs:

- **After every apply and every rollback** of any instance, also after
  the health after a boot. The message of the apply gets one more line:
  `host check: OK`, or `⚠ host check: PROBLEMS (N)` with the first 5
  lines. It never changes the result of the apply.
- **Once after each boot** (3 minutes after the boot, when no apply waits
  for its health after the boot), and then **every `interval`**. With
  `interval = "off"`, only after applies and after boots.
- **Never during an apply**: a timer run skips the time when a run or an
  apply of any instance holds its lock, and tries again 5 minutes later.

What you get on Telegram from the timer and boot runs: a notice only when
the result changes (new problems, other problems, a failed check), one
"host check: OK again" when the problems end, and at most
`notices_per_day` in 24 hours. Problems that the message of an apply
showed already on the first channel are not sent again. With
`private_chats`, the next timer run sends them again, if they are still
there, when some approver of that channel is not an approver of the
instance: that person did not get the message.

**`/host`** on Telegram shows the last result, when it ran and what
started it, the first 10 lines, and what the last run did with the
heartbeat, as `pullgate status --host` on the host. It does not run the
check, and it never shows a heartbeat URL. Any approver of the first
`[[channel]]` may send it; root answers at most once a minute. When no answer comes, see
`journalctl -u pullgate-host-status.service` and `systemctl status
pullgate-host-status.path`.

Rules for the check, as for a drift command:

- **Only read.** It runs in `pullgate-host-check.service`, where the file
  system is read-only, but a command that asks systemd, Docker or Podman
  to change something is not stopped. Never do that.
- **Print names, not content**, and **stable text**: no times, no
  counters, a fixed order.

```sh
#!/bin/sh
# /usr/local/sbin/host-check
out=$(
	use=$(df --output=pcent /var | tail -n 1 | tr -dc 0-9)
	[ "$use" -lt 90 ] || echo "/var is over 90% full"
	systemctl is-active --quiet app.service || echo "app.service is not active"
	systemctl --failed --plain --no-legend | awk '{print "failed unit: " $1}' | sort
) || exit 2
[ -z "$out" ] && exit 0
printf '%s\n' "$out"
exit 1
```

`pullgate status --host` shows the last result, its time and what started
it, and the heartbeat. `pullgate doctor` checks the program and the URL
files, that the timer is enabled, and says when the last run is older
than 2 × `interval`.

### The heartbeat (a dead-man's switch)

A check on the host cannot say "the host is down", and a dead listener
cannot send a notice. A watcher **outside** the host can: it waits for a
ping and alerts on silence. Any service with push or cron monitors works,
hosted or self-hosted.

```toml
[host_check]
command = ["/usr/local/sbin/host-check"]
interval = "1h"
heartbeat_url_file = "/etc/pullgate/heartbeat-url"            # optional
heartbeat_fail_url_file = "/etc/pullgate/heartbeat-fail-url"  # optional
```

- Each file holds one `https://` URL, such as
  `https://monitor.example.invalid/ping/EXAMPLE`, and must be owned by
  root with mode 0600 (`install -m 0600 /dev/null /etc/pullgate/heartbeat-url`,
  then write the URL). The URL works as a password: whoever has it can
  send "OK" pings and hide a dead host. pullgate never prints it, in the
  journal, `status`, `doctor` or Telegram; it logs only its host name.
- pullgate pings the URL (HTTPS GET, 10 seconds, no body, no redirects)
  after a run that ended with exit 0, **and** only while the listener is
  alive: `pullgate-listen.service` is active, and the last good contact of
  the channel with its service (for Telegram, a good poll) is less than 10
  minutes old.
- On problems, a failed check or a dead listener it does not ping, so the
  watcher alerts. With `heartbeat_fail_url_file` it pings that URL then,
  for services that take an explicit fail ping.
- A failed ping goes only to the journal. It never fails or blocks an
  apply.
- The heartbeat needs the timer: `doctor` reports a problem when a URL
  file is set and `interval` is `"off"`. Set the watcher's period to
  `interval` plus a grace time (for example 15 minutes).

Rules and details: [DESIGN.md section 32](DESIGN.md#32-the-host-check-host_check).

## Applies that need a reboot

Some changes run only after a reboot, for example a new OS image on an
image-based host. pullgate cannot report such a change as applied before
the host has booted it. With a **reboot command**, `apply` can say
"staged; a reboot finishes it", and pullgate reports after the boot:

1. Set the reboot command in the instance config:

   ```toml
   [commands]
   reboot = ["/usr/bin/systemctl", "reboot"]
   boot_timeout = "30m"   # the default: the most time health may take after the boot
   ```

2. Enable the boot unit: `systemctl enable pullgate-boot@NAME.service`.
   It runs `pullgate apply NAME --after-boot` at each boot. `pullgate
   doctor` shows a problem when `reboot` is set and the unit is not
   enabled.

3. Make `apply` stage the change and **exit 10** only when the staged
   change is in place and checked. Health does not run then.

After the tap, `apply` exits 10. pullgate saves "waiting for the reboot"
with the kernel's boot ID, replies "SHA is staged. The host reboots now",
and runs the reboot command. After the boot, the boot unit sees a new boot
ID, runs `health` with `PULLGATE_AFTER_BOOT=1`, and replies "Applied …
Health after the boot passed.". A failed health rolls back or holds by
`on_failure`; a rollback may be staged and reboot again.

- Without `reboot`, exit 10 is a normal failure.
- While pullgate waits for the reboot, it fetches nothing and asks
  nothing. A tap gets the reply "pullgate waits for the reboot of SHA".
  `pullgate status` shows `in progress: boot: waiting for the reboot since
  …`; `/status` cannot see the boot ID, so it shows "waiting for the
  reboot, or for health after the boot".
- If the reboot command fails, reboot the host by hand: pullgate reports
  after that boot. After one day with no reboot, a notice says so, and
  one more each day.
- A reboot while the instance is paused or off runs no health; a notice
  says how to start it after the resume.
- The boot unit also runs the rollback `apply` when health fails. Give it
  the same drop-in as `pullgate-apply@NAME.service`.
- A power loss after the staging counts as the reboot: health decides.
- In `mode = "auto"`, a push can reboot the host with no tap.
  `pullgate doctor` shows a note for it.
- Windows has no `reboot`.

The `bootc` recipe uses this ([contrib/recipes/bootc/](contrib/recipes/bootc/README.md)).
Rules and details: [DESIGN.md section 10](DESIGN.md#10-the-apply).

## Example 1: a config file and a service reload

A service reads one policy file from a private repo. pullgate checks the
file, shows a diff of it in the question, copies it into place and reloads
the service. A failed health check rolls back to the last good file.

Files: [contrib/examples/config-file/](contrib/examples/config-file/)

- `config-repo.toml`: `on_failure = "rollback"`, a watch on `policy.toml`.
- `check.sh`: the file must exist, be small and be plain text.
- `summary.sh`: `diff -u` of the old and the new tree.
- `apply.sh`: install the file and `systemctl reload`.
- `health.sh`: `systemctl is-active`.
- `drift.sh`: `cmp` of the installed file and the applied tree, and `systemctl is-active`; it prints only what differs, never the file; for the drift timer.

## Example 2: ansible-playbook on the tree

A server runs `ansible-playbook` locally on the approved commit. Running an
older playbook again can do more harm than good, so this example holds a
failed commit instead of rolling back.

Files: [contrib/examples/ansible/](contrib/examples/ansible/)

- `playbooks.toml`: `on_failure = "pause"`, watches on `ansible.cfg`,
  `site.yml` and sudoers files.
- `apply.sh`: `ansible-playbook --connection local site.yml` in the tree.

There is no `check` here: `ansible-playbook --syntax-check` loads
`ansible.cfg` and plugins from the tree, and that is code from the commit
before Apply.

The `ansible` recipe that pullgate ships
([contrib/recipes/ansible/](contrib/recipes/ansible/README.md)) does all
of this for you, with a `check` and a `summary` that read the files only
as data, and a dry run as root after Apply. Its README says what the
question can show before the tap, and why.

## Events and sinks (optional)

Root can report what happens to an instance (a question sent, an approval,
an apply, a failure, a rollback, a cut-off, a pause) as
[CloudEvents](https://github.com/cloudevents/spec/blob/main/cloudevents/spec.md)
to one or more **sinks**. A sink never holds or fails an apply: root only
writes the event to a local queue, and `pullgate-deliver@NAME.service`
hands it to the sink later, with retries, as the sink's own user.

pullgate ships two sinks: `code6x.pullgate/sink-github` records the
applies as GitHub deployments (see
[GitHub deployments](#github-deployments-optional)), and
`code6x.pullgate/sink-http` POSTs each event to a url,
signed with HMAC-SHA256. As root, make its own system user
`pullgate-sink` (no home, no shell), and a random secret of at least 16
characters in `/etc/pullgate/config-repo.hooks-secret` (for example the
output of `openssl rand -hex 32`), owned by `pullgate-sink`, mode 0600.

Then add to `/etc/pullgate/config-repo.toml`:

```toml
[[sink]]
name = "hooks"
plugin = "code6x.pullgate/sink-http"
secret_file = "/etc/pullgate/config-repo.hooks-secret"
[sink.settings]
url = "https://hooks.example.com/pullgate"
```

With `summary = true` in a `[[sink]]` (before `[sink.settings]`), the
events `applied`, `failed` and `broken` (after a failed fix forward) also have the summary that the
recipe wrote: the counts and the names of the changed and the failed
steps. It is off by default, and set for each sink: turn it on only when
everyone who reads what the sink posts may read those names.

The receiver checks the header `X-Pullgate-Signature-256: sha256=HEX`
(the HMAC-SHA256 of the body with the secret) and drops an event whose
`id` it has seen. `pullgate status NAME` shows a line for each sink with
its last error, and `pullgate doctor` checks the sink, its user and its
secret file. An event is a report: it never approves anything. The
events, the queue and the contract:
[DESIGN.md section 28](DESIGN.md#28-lifecycle-events-and-sinks-sink).

## Plugins

A plugin does one kind of work for pullgate behind a fixed contract. The
plugins of a host are listed in `/etc/pullgate/plugins.toml`, owned by
root (an example: [contrib/examples/plugins.toml](contrib/examples/plugins.toml)).
Each entry has a full ID, the type, the path, the version, the SHA-256 of
the file, a timeout, an output limit and the user of each operation.
Before each call, root checks the file (owner, mode, folders) and its
SHA-256; a changed file does not run. A commit never chooses a plugin.
Keep this file correct: while pullgate cannot read it, or one entry is
wrong, it asks nothing and applies nothing, also with only Telegram and
also for `/update`, because an entry may replace the Telegram channel. Run
`pullgate doctor` after each change. No file at all is fine.

The plugins that pullgate ships need no entry: they are the pullgate
binary itself, and `pullgate update` updates them with it. Add an entry
only for another plugin, or to change the user or the limits of a shipped
one. `pullgate doctor` checks each plugin and prints one line for it,
also for each shipped verifier, with its version (and for verify-gh, the
gh that a recipe fetch uses and why: "the host's gh", or "the pinned gh
… that install.sh keeps"; a note when neither can be used, and a problem
when the kept copy changed).
The rules: [DESIGN.md section 27](DESIGN.md#27-plugins-etcpullgatepluginstoml).

The shipped plugins are the sinks `sink-http` and `sink-github`, the
verifiers `verify-gh` and `verify-sigstore`, the release source
`source-github`, and the approval channel `channel-telegram` (the
Telegram listener as a plugin, DESIGN.md section 30; for another one see
"Another channel than Telegram" above). The first channel runs as
the listener user (`updates.listener_user` of `listener.toml`, default
`pullgate`), and no other plugin may run as that user. A verifier checks the evidence of a download (a
recipe or a release), for example a Sigstore bundle, against a policy of
the host; pullgate then checks the claims of the answer again. verify-gh
runs `gh attestation verify`; its one setting is `gh`, the path of gh.
verify-sigstore checks a Sigstore bundle itself, with no gh and no
network, for a GitHub build or a keyless signature of another CI (for
example GitLab): an in-toto statement in a DSSE envelope, logged in the
transparency log as an entry of the kind `dsse` (other kinds, such as
`intoto`, are refused for now). It reads the Sigstore trusted root at
`/etc/pullgate/sigstore-trusted-root.json` (a verifier of the catalog gets
no settings yet), which you write as root:

```sh
gh attestation trusted-root > /etc/pullgate/sigstore-trusted-root.json
pullgate recipe fetch URL --verifier code6x.pullgate/verify-sigstore
```

Renew the file when Sigstore changes its keys; `pullgate doctor` shows
it. verify-gh stays the default.
The rules: [DESIGN.md section 29](DESIGN.md#29-artifact-verifiers-verifier-plugins).

## The systemd units

[contrib/systemd/](contrib/systemd/) has the units. Their
`systemd-analyze security` scores (systemd 255, 2026-11-11; lower is
better):

| unit | score | why |
|---|---|---|
| `pullgate-listen.service` | 1.2 OK | own user, no capabilities, read-only system |
| `pullgate-channel-wake.service` | not measured | root, read-only, no network: every 10 seconds (its timer) it starts the apply, run or update unit for the files of a channel after the first |
| `pullgate-channel@.service` | not measured | each channel after the first (see "More than one channel"); the same sandbox as `pullgate-listen.service`, and channel-exec drops to the channel's own user |
| `pullgate-run@.service` | 2.4 OK | root, but only the capabilities it needs to run `check` as `check_user`, to stop it on a timeout, and to fix the spool; read-only system |
| `pullgate-update.service` | not measured | it installs pullgate and its units as root, and restarts them, so its sandbox is light |
| `pullgate-reboot.service` | not measured | `/reboot` (see "Reboot with a tap"): root, with the light sandbox of the update unit, as it must reach systemd to reboot |
| `pullgate-add.service` | not measured | `/add` (see "Add an instance with a tap"): root, with the light sandbox of the update unit, as it makes users and units |
| `pullgate-drift@.service` | not measured | root, so that the drift command can read root's files, but the file system is read-only, with no `CAP_SYS_ADMIN`, no mount calls and no `open_by_handle_at`; only the drift and trees folders and the outbox of the instance can be written |
| `pullgate-host-check.service`, `pullgate-host-check@.service` | not measured | the host check (see "Host check"): the same sandbox as the drift unit; only the folder `/var/lib/pullgate/_host` and its outbox can be written. A fixed first step (`ExecStartPre=+`, `pullgate host-check --prepare`) makes these two folders, and the missing lock files of the instances, outside the sandbox |
| `pullgate-host-status.service` | not measured | `/host` (see "Host check"): root, as it reads the record of the host check, but the file system is read-only except the folder and the spool of the host check, with no network and no command of the owner |
| `pullgate-boot@.service` | not measured | health after the boot, only with `[commands] reboot` (see "Applies that need a reboot"); it runs your `health` command as root, with the same light sandbox as the apply unit. Give it the same drop-in |
| `pullgate-apply@.service` | 7.9 EXPOSED | it runs your `apply` command as root, which must change the system. Add a drop-in for what your `apply` needs (`systemctl edit pullgate-apply@NAME.service`) |

The run unit sets `MemoryDenyWriteExecute=yes`, which also holds for
`check` and `summary`. A command that needs a JIT (for example Node.js) does
not work there.

### `/add` or `/reboot` says that another change still runs

Then root could not get the lock of the updates in time, and did nothing. Your
tap is kept, and pullgate tries again by itself. When the question expires
before that, send the command again. When this stays, run
`pullgate doctor` as root: the line "lock of the updates" says when a change of
the host's config was cut off, or when others can write the folder of the lock,
each with the fix. An update or a bootstrap that takes long is no problem.

### The versions of git and systemd

`pullgate doctor` has one line for each. `/doctor` in Telegram shows a
problem with them too.

**git 2.32 or newer.** pullgate runs git as root and keeps every config
from outside out of it, with `GIT_CONFIG_GLOBAL`. That variable came in
git 2.32. An older git ignores it without a word, so pullgate refuses an
older git: `pullgate run` stops before it fetches, `pullgate apply` applies
nothing and does not count it as a failed apply, and `pullgate bootstrap`
stops before it writes anything. The owner gets a notice, at most once a
day, and as the answer to each `/check`. The same holds for a git whose version
cannot be read, and for a test version of 2.32.0 (`2.32.0.rc1`). The error
names the git, its version and the fix. This holds on Windows too.

| system | its git | |
|---|---|---|
| Ubuntu 22.04, Debian 12 and newer | 2.34, 2.39 | works |
| Debian 11 | 2.30 | too old |
| Ubuntu 20.04 | 2.25 | too old |
| Ubuntu 18.04 | 2.17 | too old |

On a system with an older git, install a newer one from a package
repository that you trust, or build it. On Linux, pullgate looks for git only
in `/usr/local/bin`, `/usr/bin` and `/bin`, in this order, whatever the
`PATH` of your shell is. So give a git that you build from source the prefix
`/usr/local` (without it, git goes to the home folder of the user who builds
it): `make prefix=/usr/local`, then as root
`make prefix=/usr/local install`. An older pullgate did not check the
version, and ran with git 2.29 to 2.31. On such a host, update git before
you update pullgate.

**systemd 239 or newer.** Five units name the group `@system-service` in
`SystemCallFilter=`. It came in systemd 239. An older systemd ignores the
name and keeps a list of allowed system calls that is nearly empty. Then
the unit dies at its start with SIGSEGV and logs nothing
(`code=killed, status=11/SEGV` in the journal). On such a host, make a
drop-in for each of the five units, before `pullgate bootstrap`. As root:

<!-- old-systemd -->
```sh
dropin() {
  mkdir -p "/etc/systemd/system/$1.d"
  printf '[Service]\nSystemCallFilter=\nSystemCallFilter=%s\n' "$2" \
    >"/etc/systemd/system/$1.d/50-old-systemd.conf"
}
groups='@swap @reboot @module @raw-io @clock @debug @cpu-emulation @obsolete'
dropin pullgate-run@.service "~@resources @mount $groups"
dropin pullgate-deliver@.service "~@resources @mount $groups"
dropin pullgate-listen.service "~@resources $groups"
dropin pullgate-channel@.service "~@resources $groups"
dropin pullgate-channel-wake.service "~@mount $groups"
systemctl daemon-reload
```

The empty `SystemCallFilter=` removes the list of the unit. The next line
blocks groups of system calls: every group that the run unit blocks, but not
those that a unit needs. The listener and channel units need `@mount`
(`pullgate channel-exec` makes its own mount namespace), and the wake unit
may use `@resources`.

**This is a weaker sandbox.** The shipped units allow a list of system
calls and block all others. With the drop-in, a unit blocks a few groups
and allows all others. So a `check` command or a channel that is taken over
reaches more of the kernel. All other settings of the units stay, but an
old systemd also ignores the settings that it does not know (it logs each
one). pullgate never writes this drop-in by itself: without it,
`pullgate bootstrap` stops and `pullgate doctor` shows a problem; with it,
doctor shows a note, and one more for the units whose drop-in has no `~`
line, as they then block nothing. When the host has systemd 239 or newer,
remove the five files and run `systemctl daemon-reload`: they are not needed
then, and keep the sandbox weak. A note of doctor names those that are
still there. Doctor reads only the files: a listener or a channel that runs
keeps the weak filter until it starts again. So also run `systemctl restart
pullgate-listen.service`, and the same for each
`pullgate-channel@NAME.service` that runs.

The run and listener units were seen to start with such drop-ins on
systemd 237 (Ubuntu 18.04, pullgate 0.7.0). The one of the listener blocked
only `@resources` then. CI does not test an old systemd, and nothing older
than 237 was tried.

Two more things need a newer systemd:

- `LoadCredential=` (the bot token, from a file that only root can read)
  came in systemd 247. On an older one, put the token in a file of the
  listener user (`pullgate`, mode 0600), name it as `secret_file` in
  the `[[channel]]` of `listener.toml`, and run `pullgate listener accept`.
- `check_sandbox = "systemd"` needs systemd 248 (section [Config](#config)).

### Update from 0.1.0

To update a host from 0.1.0: update the binary, and copy the units of
`contrib/systemd/` of the new version to `/etc/systemd/system/` again.
The copy replaces the unit files, so keep your own changes in drop-ins
(`systemctl edit UNIT`); `systemctl cat UNIT` shows them. Then do the two
steps below.

**The run unit (issue #19).** In 0.1.0 the first `pullgate run` failed
under `pullgate-run@.service` with
`chmod .../outbox: operation not permitted`. A host may have a drop-in
with `RestrictSUIDSGID=no` for the run unit. Newer versions do not need it.

1. Find the drop-in: `systemctl cat pullgate-run@NAME.service` shows each
   file and its path. It is in `/etc/systemd/system/pullgate-run@.service.d/`
   or in `/etc/systemd/system/pullgate-run@NAME.service.d/`.
2. Remove the line `RestrictSUIDSGID=no`, or the whole file when that is
   all it holds.
3. Run `systemctl daemon-reload`.

The next run takes the setgid bit off the outbox by itself.

**The listener at boot (issue #20).** In 0.1.0, `pullgate-listen.service`
had no `[Install]` section, so `systemctl enable` did nothing and the
listener did not start after a reboot. Every host updated from 0.1.0 must
enable it again. A host may have the workaround
`systemctl add-wants multi-user.target pullgate-listen.service`. That made
the same link that `systemctl enable` makes now
(`/etc/systemd/system/multi-user.target.wants/pullgate-listen.service`), so
there is nothing to remove first (systemd has no `remove-wants`). With or
without the workaround, run:

```sh
systemctl daemon-reload
systemctl reenable pullgate-listen.service
ls -l /etc/systemd/system/multi-user.target.wants/pullgate-listen.service
```

`reenable` removes the old link, if there is one, and makes it again from
the new `[Install]` section. The `ls` shows the link.

## Development

```sh
go test -race ./...
go vet ./...
golangci-lint run --build-tags e2e
go test -race -tags e2e ./test/e2e/...
```

CI runs the install commands of this README as written: each install
block above has an `<!-- install-test:… -->` comment before it, and
`test/units/full-loop.sh` runs those blocks as root, then a full loop
under the units. Keep that comment when you change a block.

To send a change, read [CONTRIBUTING.md](CONTRIBUTING.md). The full rules
for changes are in [AGENTS.md](AGENTS.md). To report a security problem in
private, read [SECURITY.md](SECURITY.md).

## How this project is made

AI agents write most of the code, and other AI agents review it. A person
decides what is built and released, and answers for it.

You may use AI tools for your change too. You answer for what you send:
understand it, run it, and keep it small. Say in the pull request which
tool wrote a big part of it.

## License

Apache-2.0. See [LICENSE](LICENSE).

## macOS

pullgate runs on a Mac as a launchd job. It starts at boot, with nobody
signed in.

| Mac | the oldest macOS | tested |
|---|---|---|
| Apple silicon (`darwin_arm64`) | 13 | CI, on a current macOS |
| Intel (`darwin_amd64`) | 10.15, as best effort | CI, on macOS 15, and by hand on macOS 10.15.8 with 0.19.2 (2026-12-26). **macOS 11: not tested** |

Apple no longer fixes security bugs in macOS 10.15 and 11. pullgate cannot
protect a Mac whose system has known holes. The Intel build has a small patch
of Go for these two systems. When Go needs more than a small patch, their
support ends.

pullgate needs git 2.32 or newer, from Apple's command line tools
(`xcode-select --install`), from the git installer for macOS or from
MacPorts. It does not use the git of Homebrew: a user who is not root can
change it. The newest command line tools of macOS 10.15 have git 2.24.3,
which is too old. There, use MacPorts, or build git from its source into
`/usr/local/git`: pullgate looks there too. Only root may be able to change
that git and the folders above it, also `/usr/local`.

**When you build git on a Mac:** git's own build takes libraries of Homebrew
when they are there. Another user can change these, and root would load them at
the next fetch. pullgate does not check the libraries of git. So turn this off,
in the folder of git's source:

```sh
cat > config.mak <<'E'
prefix = /usr/local/git
NO_HOMEBREW = 1
NO_FINK = 1
NO_DARWIN_PORTS = 1
NO_GETTEXT = 1
NO_OPENSSL = 1
NO_CURL = 1
NO_EXPAT = 1
NO_PERL = 1
NO_PYTHON = 1
NO_TCLTK = 1
NO_RUST = 1
E
make
otool -L git
```

The first line is the name of git itself. Every other line must be a file in
`/usr/lib` or `/System/Library`. If not, do not install it. Then:

```sh
sudo make install
```

This git has no curl, so it fetches over ssh only.

### Install on a Mac

Download the script, read it, then run it:

```sh
curl -fsSLO https://raw.githubusercontent.com/code6x/pullgate/main/install-macos.sh
less install-macos.sh
sudo sh install-macos.sh
```

It installs the newest release (`--version X.Y.Z` for another one). A release
has files for macOS when it lists `pullgate_X.Y.Z_darwin_arm64.tar.gz` and
`pullgate_X.Y.Z_darwin_amd64.tar.gz`; 0.18.0 and older have none. It checks
the SHA-256 and the build attestation before it installs. For the
attestation it downloads GitHub CLI, checks it against a SHA-256 in the
script, and keeps it for `/update`. Everything of pullgate is in
`/Library/pullgate`, and only root can change it. Behind a proxy, give it on
the command line: `sudo https_proxy=http://HOST:PORT sh install-macos.sh`.
Put no password into it: other users of the Mac can see it while the script
runs.

**An old macOS.** GitHub CLI does not run on macOS 10.15 and 11. Check the
release on another computer
([how](docs/releasing.md#verify-a-download), with
`pullgate_X.Y.Z_darwin_amd64.tar.gz`), then give the SHA-256 of the file that
you checked. The Mac installs only a file with this SHA-256:

```sh
sudo sh install-macos.sh --version X.Y.Z --sha256 THE_SHA256
```

### Set up a Mac

You need the token of your own bot (from @BotFather). For a repo over SSH,
put a deploy key that can only read the repo, and the known hosts file of
the git host, into `/Library/pullgate` as root:

```sh
sudo install -o root -g wheel -m 600 deploy-key known-hosts /Library/pullgate/
sudo /Library/pullgate/bin/pullgate setup \
  --instance config-repo --repo ssh://git@git.example.com/owner/config-repo.git \
  --deploy-key /Library/pullgate/deploy-key --known-hosts /Library/pullgate/known-hosts \
  --apply "$PWD/apply.sh"
sudo /Library/pullgate/bin/pullgate doctor
sudo /Library/pullgate/bin/pullgate start
sudo /Library/pullgate/bin/pullgate status config-repo
```

`setup` makes two system users, `_pullgate` (the listener) and
`_pullgatecheck` (`check` and `summary`). It reads the bot token without
showing it. Then it prints a one-time code: send it to the bot in a private
chat, and you are the approver. It copies your script to
`/Library/pullgate/config-repo-apply`, as a file of root.

The script gets the same `PULLGATE_*` variables as on Linux. Its `PATH` is
`/usr/bin:/bin:/usr/sbin:/sbin`. pullgate kills what the script leaves in its
process group. macOS has no cgroup, so a process that starts its own session
lives on: start a service with `launchctl`, not in the script.

For `check`, `summary` and `health`, put the scripts as root into
`/Library/pullgate` and name them in `/Library/pullgate/config-repo.toml`
([Config](#config)). They count from the next run. After an edit of
`listener.toml`, run `sudo /Library/pullgate/bin/pullgate start` again.

- **Paths:** `/etc`, `/var` and `/tmp` are links on macOS. pullgate refuses a
  path with a link; the error names the real one (`/private/etc/…`).
- **Sleep:** after a sleep, a fetch that was missed runs at once. A question
  that got too old while the Mac slept (for more than a minute) is asked
  again, when its commit is still the newest one.
- **Log:** `sudo tail -n 50 /Library/pullgate/log/agent.log`

**What works on macOS:** `check`, `summary`, `apply` and `health`, the modes
`ask`, `auto` and `off`, and the commands `/check`, `/status`, `/pause`,
`/resume`, `/ask_again`, `/doctor`, `/update` and `/help`. Not on macOS:
`/reboot`, `/add`, `/host`, recipes, plugins, sinks, promotion, drift
reports, a manager instance, the level `signed`, and `check_sandbox`. Each
key of a config that does nothing on macOS is an error that names the key.

### Update pullgate on a Mac

Send `/update` to the bot. pullgate looks for a newer release, checks its
SHA-256 and its build attestation, and asks; **Apply** installs it. It waits
for a running apply. When the new version refuses a config of the Mac,
nothing is installed, and the bot says which file and key to fix. When the
new version or its listener does not stay up, the old one comes back, also
after a reboot in the middle. pullgate also looks
once a day and sends a notice with the button **Update…**, which does the
same as `/update`; `[updates] check = false` in `listener.toml`
stops the daily look.

- Only an approver with `update = true` can send `/update`. `pullgate setup`
  writes it. A Mac that you set up with 0.19.2 or older does not have it.
  First install the new version with the script (below). Then add
  `update = true` to your `[[approver]]` in `/Library/pullgate/listener.toml`,
  and run `sudo /Library/pullgate/bin/pullgate start`. Not the other way
  round: 0.19.2 and older refuse the key and then do not start.
- The check needs GitHub CLI 2.93.0 or newer that only root can change. The
  install script keeps one in `/Library/pullgate/bin/gh`. When
  `sudo /Library/pullgate/bin/pullgate doctor` finds none, run the script once
  with `--version` and the installed version.
  `gh = "/path/to/gh"` in `[updates]` names another one. A gh of Homebrew is
  refused: another user can change it.
- **macOS 10.15 and 11:** GitHub CLI does not run there. You still get the
  notice of a new release, with no button, but `/update` only tells you to use
  the script with `--sha256` ([An old macOS](#install-on-a-mac)).

The first version with `/update` on macOS needs the install script. It is
always the way by hand too:

```sh
curl -fsSLO https://raw.githubusercontent.com/code6x/pullgate/main/install-macos.sh
sudo sh install-macos.sh
```

The installed pullgate checks the new release, with the rules built into it.
The script then replaces the binary and restarts the agent; it does not cut
off a running apply. When the new version or its listener does not stay up,
the old one comes back. Six minutes after the update,
`sudo /Library/pullgate/bin/pullgate doctor` says if Telegram answers it. When
the installed version is the newest one already, the script does nothing.
`--version` with an older version is a downgrade; the script says so, and does
it. It also ends an `/update` that is not finished. The script does not ask
the new version about the configs first, as `/update` does. A version that
refuses one does not start.

**Back to 0.19.2 or older:** these versions refuse the keys of `/update`.
First edit `/Library/pullgate/listener.toml`: remove `update` from every
`[[approver]]` (also `update = false`), and `check`, `gh` and `test_server`
from `[updates]`. Then run the script with `--version`. With one of these
keys left, the old version does not start. When pullgate ran before, the
script then puts the newer one back.

### Remove pullgate from a Mac

```sh
sudo sh install-macos.sh --remove
```

This stops pullgate at once and removes its launchd job. **It cuts off an apply
that runs:** look at `pullgate status` first. The files stay, with the bot
token, the configs and the state. To delete them and the two users too:

```sh
sudo rm -rf /Library/pullgate
for u in _pullgate _pullgatecheck; do
  sudo dscl . -delete /Users/$u
  sudo dscl . -delete /Groups/$u
done
```

## Windows

Windows 10 or Windows Server 2016 and newer on amd64 are supported. Install
Git for Windows (2.32 or newer) and GitHub CLI for all users in Program
Files. Use an
elevated Windows PowerShell console for the steps below. The boot task
runs under SYSTEM, so it keeps running after you sign out.

### Install

Download these three files from the same release into a private folder.

- `pullgate_X.Y.Z_windows_amd64.tar.gz`
- `pullgate_X.Y.Z.sigstore.json`
- `SHA256SUMS`

Replace `X.Y.Z` with the release version in the following commands. Run
them in the folder with the downloads. They first check GitHub CLI before
they run it: only SYSTEM, Administrators and TrustedInstaller may own or
change `gh.exe` and the folders above it (up to the root of the drive),
and it must be 2.93.0 or newer. Then they verify the archive before
running the installer inside it. The installer checks gh again.

```powershell
$version = 'X.Y.Z'
$archive = "pullgate_${version}_windows_amd64.tar.gz"
$bundle = "pullgate_${version}.sigstore.json"
$gh = Join-Path ([Environment]::GetFolderPath('ProgramFiles')) 'GitHub CLI\gh.exe'
$sid = [System.Security.Principal.SecurityIdentifier]
$trusted = 'S-1-5-18', 'S-1-5-32-544', 'S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464'
for ($p = $gh; [System.IO.Path]::GetDirectoryName($p); $p = [System.IO.Path]::GetDirectoryName($p)) {
    $acl = Get-Acl -LiteralPath $p
    $open = @($acl.GetAccessRules($true, $true, $sid) | Where-Object { $_.AccessControlType -eq 'Allow' -and $trusted -notcontains $_.IdentityReference.Value -and -not ($_.PropagationFlags -band 'InheritOnly') -and ([long]$_.FileSystemRights -band 0x500D0156) })
    if ((Get-Item -LiteralPath $p -Force).Attributes -band 'ReparsePoint' -or $trusted -notcontains $acl.GetOwner($sid).Value -or $open.Count) { throw "Other users can change $p. Install GitHub CLI for all users in Program Files." }
}
if (@(& $gh --version)[0] -notmatch '\Agh version ([0-9]+\.[0-9]+\.[0-9]+)( |\z)' -or [version]$Matches[1] -lt [version]'2.93.0') { throw 'Install GitHub CLI 2.93.0 or newer for all users in Program Files.' }
& $gh attestation verify $archive --bundle $bundle --repo code6x/pullgate --cert-identity 'https://github.com/code6x/pullgate/.github/workflows/release.yml@refs/heads/main' --deny-self-hosted-runners
if ($LASTEXITCODE -ne 0) { throw 'Release verification failed.' }
tar.exe -xf $archive install.ps1
if ($LASTEXITCODE -ne 0) { throw 'Could not extract the installer.' }
powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\install.ps1 -Version $version
```

The installer checks the checksum and attestation itself. On a first
install it checks GitHub CLI again, with its folders, and runs it. It
installs the binary in `%ProgramData%\pullgate` and registers a disabled
boot task.
The protected directory permits access only to SYSTEM and Administrators.

### Set up

Start a private chat with your bot. Have your bot token and numeric
Telegram user ID at hand. The chat ID in a private chat with the bot
equals your user ID.

For SSH, put the read-only deploy key and the pinned known hosts file in
the protected directory. Set each file's owner to SYSTEM or Administrators
and let its ACL inherit from the directory. For a local repository, put
the bare repo under the same protected directory and omit the SSH flags.
After writing to a local bare repo, check that Git-created files and
directories still belong to SYSTEM or Administrators and inherit the
protected ACL. A file owned by the signed-in user makes the fetch fail
even when that user is an administrator.

```powershell
$root = Join-Path $env:ProgramData 'pullgate'
$binary = Join-Path $root 'pullgate.exe'
$ownerId = [long](Read-Host 'Your numeric Telegram user ID')
& $binary setup --instance config-repo --repo 'ssh://git@git.example.com/config-repo.git' --deploy-key (Join-Path $root 'deploy-key') --known-hosts (Join-Path $root 'known-hosts') --apply 'C:\example\apply.ps1' --owner-id $ownerId --chat-id $ownerId
if ($LASTEXITCODE -ne 0) { throw 'Setup failed.' }
& $binary doctor config-repo
if ($LASTEXITCODE -ne 0) { throw 'Doctor found a problem.' }
Enable-ScheduledTask -TaskName pullgate
Start-ScheduledTask -TaskName pullgate
& $binary status config-repo
```

Setup copies the PowerShell script into the protected directory. It takes
the bot token without echo and stores it with machine-scope DPAPI. Keep
the bot token out of command arguments and config files.

The script runs only after a tap for the exact commit. It gets the same
`PULLGATE_*` variables as Linux, including `PULLGATE_TREE` and
`PULLGATE_SHA`. It receives any arguments from the `[commands] apply`
list after the absolute script path. Use `exit 0` for success and a
nonzero code for failure. See the [example script](contrib/windows/apply.ps1).
The script also gets these variables of Windows: `PATH`, `PATHEXT`,
`ComSpec`, `SystemRoot`, `windir`, `SystemDrive`, `ProgramData`,
`ProgramFiles`, `TEMP` and `TMP`. It gets no others, so there is no
`USERPROFILE` and no `APPDATA`. `PATH` has only the folders of Windows: give
the full path of any other program, such as Git. `TEMP` is a new folder that
only administrators can use, and it is removed after the run. In pullgate
0.19.1 and older the script got only `PATH` and `SystemRoot`, and then
PowerShell cannot run a program such as `icacls.exe`: update pullgate.

**Before the question: `check` and `summary`.** Both are optional. Copy the
scripts into the protected folder as an administrator, and name them in
`config-repo.toml`:

```toml
[commands]
check = ['C:\ProgramData\pullgate\check.ps1']
summary = ['C:\ProgramData\pullgate\summary.ps1']
```

Then restart the `pullgate` task. A check that fails stops the question, and
you get its output. The lines of the summary are in the question. Start from
the examples [check.ps1](contrib/windows/check.ps1) and
[summary.ps1](contrib/windows/summary.ps1). The scripts never run as SYSTEM or
as an administrator: each run has its own account that exists only for it. It
can read copies of the files of the commit (`PULLGATE_TREE`) and what
every user of the PC can read. It can write only in `$Env:TEMP`. It cannot
read the bot token or other files of `C:\ProgramData\pullgate`, so put all
code in the one script. `check_sandbox`, `check_network`, `check_memory` and
`check_tasks` do not work on Windows. On a PC in a Windows domain, `check`
and `summary` do not run.

The first cmdlet of a script (for example `Write-Output`) can take long on a
PC with many PowerShell modules: about 22 seconds on a CI runner, in each run
of `check` and of `summary`. `check_timeout` counts this time.

Its listener runs as part of the SYSTEM agent.

What works on Windows: check and summary scripts before the question,
apply and health scripts after a tap, the modes
`ask` and `off`, and the commands `/check`, `/status`, `/pause`,
`/resume`, `/ask_again`, `/doctor` and `/update`. Not on Windows yet:
`mode = "auto"`, `/reboot`, `/add`, `/host`, recipes, plugins, sinks, drift reports, a manager instance, the level
`signed`, and `check` and `summary` on a PC in a domain. `/help` and `pullgate doctor` say the same.

### Update or remove

**From Telegram:** send `/update`. The PC looks for a new release, checks
it (the SHA-256, and the build attestation with GitHub CLI), and asks.
After a tap on Apply it checks the files again, and the new version reads the
configs of the PC: when it refuses one, nothing is installed, and the bot
says which file and key to fix. Then it waits for a running apply,
replaces `pullgate.exe` and restarts the task. When the new version does
not start, the old one comes back. A message says how it ended. The
installed version starts the check of the configs, and 0.19.2 and older do
not have it. In an update from one of them, a new version that refuses a
config does not start, and the old one comes back. An older
version is never installed. Once a day the PC also looks for a new release
and sends a notice with the button **Update…**, which does the same as
`/update`; `[updates] check = false` in `listener.toml` stops
that (an older `setup` wrote this line). `pullgate doctor` says if
GitHub CLI is ready for `/update`. The first version that has `/update`
must be installed on the PC, as below.

**On the PC:** verify and extract `install.ps1` from the new release and run
the install commands again with the new version. Wait for any apply to
finish first. On an update, the installed `pullgate.exe` checks the new
archive (`pullgate.exe verify-release`, with the release rules built into
it), so the old version checks the new one, and the installer does not run
`gh attestation verify` itself. An installed version from before
`verify-release` existed on Windows cannot do this; the installer then
checks the archive with GitHub CLI, as on a first install. The installer replaces the executable and restarts a task
that was running. The config and state stay in ProgramData.

To remove the boot task and stop the agent, run
`powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\install.ps1 -Remove`.
The protected data, including the token and executable, stays in
`%ProgramData%\pullgate`. An administrator can delete that directory
after saving any data they want to keep.
