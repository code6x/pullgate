# pullgate design

Status: accepted for version 0.1 on 2026-11-11.

pullgate lets a Linux host change only through its own updates. The host
pulls a git repo by itself. It applies a new commit only after its owner
taps **Apply** on a Telegram question that names that exact commit.

Read [THREAT-MODEL.md](THREAT-MODEL.md) next. It says what this design
protects, and where it stops.

## 1. Words

- **instance**: one repo that one host follows, with one config file
  `/etc/pullgate/NAME.toml`, one state directory and one lock. A host can
  have several instances. `NAME` matches `[a-z0-9][a-z0-9-]{0,31}`.
- **tip**: the commit that the configured branch points to after a fetch.
- **applied SHA**: the last commit that root applied with success. It is
  empty before the first apply.
- **held SHA**: the last SHA whose apply failed, while no newer apply has
  worked (section 10).
- **question**: one Telegram message that names one full SHA and has two
  buttons, Apply and Skip.
- **code**: a random one-time code of 128 bits (22 characters, base64url).
  The buttons carry it instead of the SHA.
- **approval**: a small file that the listener writes when the owner taps a
  button. It holds the code and the button (apply or skip). Nothing else.
- **tree**: a clean, read-only copy of the files of one commit, written by
  pullgate itself from git objects.
- **check request**: a small file that the listener writes when an
  approver sends `/check` or `/check NAME`. It holds no data from the
  message: only the command and the approver's ID, which root checks. It
  starts a normal run now, instead of at the next timer (sections 8, 9 and
  30).
- **pause file**: `/var/lib/pullgate/NAME/paused`. While it exists, the
  instance does nothing: no run, no apply.
- **update question**: a question that names one release of pullgate
  itself: its version and the SHA-256 of its tarball (section 15).

## 2. The rules

These rules come from issue #1. Each one has tests (section 14).

1. **The gate lives on the host, never in the repo.** What runs, who may
   approve and which paths get a warning come only from the host config:
   `/etc/pullgate/NAME.toml`, `/etc/pullgate/listener.toml` and the plugin
   catalog `/etc/pullgate/plugins.toml` (section 27). pullgate
   never reads any setting from the repo. A commit cannot change the gate.
   One instance may write these files, when root set it up: the config
   instance (section 38; switched off in this version). Its commit is data like
   any other, and changes the gate only after a tap on a question that shows
   each changed key, and within rules that only root can change.
2. **One exact commit.** The question shows the full SHA once, on its last
   line. Apply applies only that SHA, even when a newer commit arrives in
   between. The tap is bound to the question (its code), not to the text.
3. **No code from the new commit runs before Apply.** Before the tap,
   pullgate only fetches the commit and reads it with git. The optional
   `check` and `summary` commands may read the tree as data. They run as an
   unprivileged user (`check_user`), never as root, on a read-only tree.
4. **Only one process holds the bot token**: the listener. It runs as its own
   unprivileged user. It only connects out (`getUpdates` long-poll), it opens
   no port. It accepts a tap only from an `[[approver]]` of its channel in
   `listener.toml` (the old form: `owner_id`), in the configured chat, on
   an open question. All it can do is write a decision for that open
   question. The decision carries only the code (the `question_id`), the
   action and the approver's ID. Root looks up the SHA in its own state,
   and checks the approver itself against `listener.toml` and the
   `approvers` of the instance (section 30). The only other thing it can
   write is a check request for a command of an approver, such as
   `/check`. That request holds only the command and the approver's ID,
   which root checks as it checks a decision, and it only starts a normal
   run sooner (sections 8, 9 and 30). The re-apply request of a drift
   notice (section 25) is such a check request too, and root asks the
   normal question about the applied commit only when its own drift
   record shows a drift on it.
5. **Root does the apply.** It acts only on an approval whose code matches a
   question that root recorded itself, from an approver that root's own
   config allows for that instance, and only within the time limit of that
   question. By default it moves forward only: the new SHA must descend from
   the applied SHA. Going to an older or unrelated commit needs the explicit
   setting `allow_older = true`. Before the first apply there is no applied
   SHA, so any tip may be asked.
6. **Root never runs git in a directory another user can write.** Before
   every git command, root checks the git directory and every directory above
   it (section 6). git runs with hooks off and without system or global
   config. pullgate writes the tree itself from git objects: no filters, no
   submodules, no LFS.

## 3. Processes and users

| process | user | started by | holds |
|---|---|---|---|
| `pullgate run NAME` | root | a timer (`pullgate-run@NAME.timer`), or a path unit (`pullgate-check@NAME.path`) when a check request exists | the clone, the state, the deploy key |
| `pullgate apply NAME` | root | a path unit (`pullgate-apply@NAME.path`) when the inbox is not empty, or the auto approval exists | the state |
| `pullgate channel-exec [NAME]` | root, briefly, in the sandbox of its unit | a service (`pullgate-listen.service` for the first channel, `pullgate-channel@NAME.service` for each other one, `ExecStart=!…`) | nothing: it checks the channel plugin, makes the channel's mount namespace, drops to the channel's user and runs the channel (section 30) |
| the channel (channel-telegram, `pullgate plugin channel-telegram serve`; `pullgate listen` in older units) | `pullgate` (own user, the listener user) for the first channel; the `user` of its `[[channel]]` for each other one | `pullgate channel-exec` | its bot token, its list of open questions |
| `check`, `summary` | `check_user` (default `pullgate-check`) | `pullgate run` | nothing |
| `apply`, `health` | root | `pullgate apply` | what the owner's command needs |
| `pullgate status NAME` | root | the owner | nothing |
| `pullgate apply NAME --after-boot` | root | a service at each boot (`pullgate-boot@NAME.service`, only with `[commands] reboot`) | the state; it runs `health`, and on a failure the rollback `apply` and `reboot` (section 10, "An apply that ends with a reboot") |
| `reboot` | root | `pullgate apply` (also `--after-boot`, for a rollback), after `apply` exited 10 | what the owner's command needs |
| `pullgate drift NAME` | root, in a read-only unit | a timer (`pullgate-drift@NAME.timer`, optional) | nothing; it only reads the host (section 25) |
| `drift` | root, in the same read-only unit | `pullgate drift` | nothing |
| `pullgate deliver NAME` | root | a path unit (`pullgate-deliver@NAME.path`) when root queues an event, and a timer (`pullgate-deliver@NAME.timer`) | the events of the sinks; no instance lock (section 28) |
| a sink plugin | the user of the catalog (default `pullgate-sink`) | `pullgate deliver` | its `secret_file` (section 28) |
| `pullgate update` | root | a timer (`pullgate-update.timer`, daily), or a path unit (`pullgate-update.path`) for `/update` and a tap | the binary, the units, its own state (section 15) |
| `pullgate reboot` | root | a timer (`pullgate-reboot.timer`, after a boot and every 5 minutes), or a path unit (`pullgate-reboot.path`) for `/reboot` and a tap | its own state; after "Reboot now" the lock of every instance, and it runs the reboot command (section 33) |
| `pullgate add` | root | a timer (`pullgate-add.timer`, after a boot and every 10 minutes), or a path unit (`pullgate-add.path`) for `/add`, a tap and a new request in `/etc/pullgate/add` | its own state, `NAME.key` for the question; after Apply the steps of `bootstrap --add --recipe` (section 34) |

Root and the listener never talk directly. They use a spool directory
(section 8). Both units start the same `pullgate-run@NAME.service`, so a
run on `/check` has the same sandbox, the same lock and the same rules as a
run on the timer. systemd never starts one unit twice at once.

The run unit is sandboxed (read-only system, private `/tmp`, no new
privileges). The apply unit runs the owner's `apply` command as root, so it
can be less strict; each example sets what its `apply` needs.

## 4. Files

| path | owner, mode | what |
|---|---|---|
| `/etc/pullgate/NAME.toml` | root, 0600 or 0644 | the instance config |
| `/etc/pullgate/listener.toml` | root, 0640 group listener, or 0644 | the listener config |
| `/etc/pullgate/plugins.toml` | root, 0600 or 0644 | the plugin catalog (section 27); optional |
| the deploy key | root, 0600 | read-only SSH deploy key |
| the known hosts file | root, 0644 | the pinned SSH host key of the git server |
| the bot token file | the listener user, 0600 (or a systemd credential) | the bot token |
| `/var/lib/pullgate/NAME/` | root, 0711 | the state directory |
| `/var/lib/pullgate/NAME/repo.git` | root, 0700 | the bare clone |
| `/var/lib/pullgate/NAME/state.json` | root, 0600 | the state (section 9) |
| `/var/lib/pullgate/NAME/lock` | root, 0600 | the lock (`flock`) |
| `/var/lib/pullgate/NAME/paused` | root | the pause file |
| `/proc/sys/kernel/random/boot_id` | the kernel | the boot ID, new at each boot; only with `[commands] reboot` (section 10) |
| `/etc/systemd/system/pullgate-boot@.service` | root, 0644 | health after the boot; enabled only with `[commands] reboot` (section 10) |
| `/var/lib/pullgate/NAME/auto-approval` | root, 0600 | the approval that `auto` mode writes (section 13) |
| `/var/lib/pullgate/NAME/decision.json` | root, 0600 | the last decision that root took: action, SHA, the approver's name, channel, time (section 13) |
| `/var/lib/pullgate/NAME/apply-summary.json` | root, 0600 | the summary that the last apply wrote, after root's checks: counts and names of steps (section 11) |
| `/var/lib/pullgate/NAME/trees/` | root, 0711 | the trees of one process (section 6) |
| `/var/lib/pullgate/NAME/drift/` | root, 0700 | the drift folder; `pullgate run` makes it (section 25) |
| `/var/lib/pullgate/NAME/drift/last.json` | root, 0600 | the drift record: the last drift run and the last drift notice (section 25) |
| `/var/lib/pullgate/NAME/events/` and `events/SINK/` | root, 0700 | the events that wait for each sink, the sequence, the lost count, the delivery record; only with `[[sink]]` (section 28) |
| `/var/lib/pullgate/NAME/events/SINK/alerted` | root, 0600 | the time of the last notice of the sink's alert (section 28) |
| the GitHub token file (`secret_file` of sink-github) | `pullgate-sink`, 0600 (root, 0600 for an old `[github]` block) | the token of the GitHub deployments (section 22) and of the promotion rule (section 26); only sink-github reads it |
| `/var/lib/pullgate/NAME/git-refused` | root, 0600 | the time of the last notice that git is refused (section 6) |
| `/var/lib/pullgate/NAME/promotion-refused` | root, 0600 | the time of the last "token refused" notice of the promotion rule (section 26) |
| `/var/spool/pullgate/` and `/var/spool/pullgate/NAME/` | root, 0755 | the spool |
| `/var/spool/pullgate/NAME/outbox` | root, group listener, 0770 (no setgid) | messages from root to the listener |
| `/var/spool/pullgate/NAME/outbox/*.json` | root, group listener, 0640 | one message |
| `/var/spool/pullgate/NAME/inbox` | listener, 0700 | approvals from the listener to root |
| `/var/spool/pullgate/NAME/check` | listener, 0700 | check, status and pause requests from the listener to root |
| `/var/spool/pullgate/NAME/receipts` | listener, 0700 | receipts from the listener to root: which outbox files it sent (section 8) |
| `/var/lib/pullgate-listener/state.json` | listener, 0600 | the listener's open questions |
| `/var/lib/pullgate/_update/` and `.../tmp/` | root, 0700 | the state, the lock and the downloads of `pullgate update` (section 15) |
| `/var/lib/pullgate/_recipe/NAME/lock` | root, 0600, in 0700 folders | the recipe lock of an instance (section 17); while it is held it has the command, the process and the time of its holder in it |
| `/var/spool/pullgate/_update/` | as `NAME/` above | the outbox, inbox and check request of the updates |
| `/var/spool/pullgate/_channels/N/NAME/` and `.../_update/` | as `NAME/` above, with the user of that channel | the spool of the channel at place N (2 to 4) of `listener.toml` (section 30, "More than one channel") |
| `/var/lib/pullgate-channel-CHANNEL/state.json` | the user of that channel, 0600 | the open questions of each channel after the first |
| `/var/lib/pullgate/_host/` | root, 0700 | the lock and the record (`host-check.json`, root, 0600) of the host check, and for a short time the result for one apply (`apply-NAME.id`, `apply-NAME.json`, root, 0600) (section 32) |
| `/var/spool/pullgate/_host/outbox` | as `NAME/outbox` above | the notices of the host check, and the answers to `/host` |
| `/var/spool/pullgate/_host/check` | as `NAME/check` above | the request of `/host` (section 32) |
| `/var/lib/pullgate/_reboot/` | root, 0700 | the lock and the state (`state.json`, root, 0600) of `/reboot`: the open question, the marker with the boot ID, the last reboot (section 33) |
| `/var/lib/pullgate/_add/lock-told.json`, `.../_reboot/lock-told.json` | root, 0600 | the question that the owner was told about when the lock of the updates stayed busy (section 34) |
| `/var/spool/pullgate/_reboot/` (and `_channels/N/_reboot/`) | as `NAME/` above | the outbox, inbox and check request of `/reboot` |
| `/var/lib/pullgate-listener/alive` | the listener user, 0600 | written after a good contact of the channel with its service (for channel-telegram, a good poll), at most once a minute; root reads only its time, for the heartbeat (section 32) |
| the files of `heartbeat_url_file` and `heartbeat_fail_url_file` | root, 0600 | one https URL each: a secret (section 32) |
| `/usr/local/bin/.pullgate.prev` | root | the old binary during an update (a hard link) |

The paths can be changed with `--config-dir`, `--state-dir` and
`--spool-dir`, for tests.

**Checks of the gate files.** pullgate refuses to start when the instance
config, the deploy key, the known hosts file, or the program (the first
word) of a command is a symlink, is not owned by root, or can be written by
group or others; or when a directory above one of them fails the check of
section 6. A symlink on the way to a program (such as `/bin -> usr/bin`)
is allowed only when it is owned by root and the directory that holds it
passes the check too. The deploy key must also not be readable by group or others.
For an ssh URL, the path of the deploy key and of the known hosts file must
be an absolute path that git can use (on Linux and macOS with only
`A-Za-z0-9._/-` and no `..`); the error does not show it. The
listener checks `listener.toml` and its token file the same way (the token
file must be owned by the listener user). In tests, "root" means the user
that runs the test.

**Files in directories that the listener can write.** Root never follows a
path that the listener can change. It opens the spool directories with
`os.OpenRoot` (no symlinks out of the directory), fixes their owner and mode
through the open directory, creates files in them with
`O_CREAT|O_EXCL|O_NOFOLLOW` under a random temporary name and renames them
in the same directory. `/var/spool/pullgate` and `NAME/` are owned by root
and pass the check of section 6, so the listener cannot swap `outbox`,
`inbox` or `check` for a symlink.

**No setgid bit on the outbox.** Root gives each outbox file the group of
the listener user itself: it creates the file, then calls `fchown` on the
open file (group only) and `fchmod` to 0640, all before the rename. So the
listener never sees an outbox file with another group, and no directory
needs the setgid bit. This matters because `pullgate-run@.service` sets
`RestrictSUIDSGID=yes`, which refuses every `chmod` that sets a setuid or
setgid bit. Version 0.1.0 made the outbox `2770`, and its first run failed
under the unit (issue #19). The other choice was to remove
`RestrictSUIDSGID=yes` from the run unit. We keep it: the run unit runs as
root with `CAP_FOWNER`, and it must never make a setuid or setgid file.
`Ensure` also takes the setgid bit off an outbox made by 0.1.0. Removing a
bit is allowed under `RestrictSUIDSGID=yes`.

**Read back after set.** Each time root sets an owner or a mode (the spool
directories in `Ensure`, each outbox file in `Send`), it reads them back
with `fstat` on the same open file, and fails when they differ: "the
kernel did not keep the owner or the mode that pullgate set on … Fix: run
pullgate doctor". The run ends with this error before it writes a
question, so it never logs `asked` for a question that the listener
cannot read (issue #19: the kernel cleared a bit without an error). Because root is not in the
listener's group, the `fchown` needs `CAP_CHOWN`: every unit that runs
`pullgate run` or `pullgate apply` must keep it. Without it, root cannot
write to the outbox, and the owner gets no question and no reply.

## 5. The instance config

```toml
mode = "ask"              # "ask" (default), "auto" or "off"
on_failure = "rollback"   # "rollback" or "pause"; the code default is "pause"
host = "example-host"     # shown in each message; default: the host name

[repo]
url = "ssh://git@git.example.com/owner/config-repo.git"
branch = "main"
deploy_key = "/etc/pullgate/NAME.key"
known_hosts = "/etc/pullgate/NAME.known_hosts"
dir = "example-app"       # optional: the folder of the repo that is the tree of this instance

[commands]
# argv lists, no shell. The first word is an absolute path.
check = ["/usr/local/bin/check-config", "--strict"]   # optional
summary = ["/usr/local/bin/config-diff"]              # optional
summary_required = false                              # true: a failed summary sends no question
apply = ["/usr/local/sbin/install-config"]            # required
health = ["/usr/local/sbin/health-check"]             # optional
reboot = ["/usr/bin/systemctl", "reboot"]             # optional: apply may exit 10 (section 10)
boot_timeout = "30m"                                  # health after the boot; default 30m
check_user = "pullgate-check"
check_timeout = "5m"
apply_timeout = "30m"

[watch]
# A warning in the question for each changed path that matches.
# "*" matches inside one path part, "**" matches any number of parts.
paths = ["policy/**", "*.toml"]

[limits]
questions_per_day = 10    # default 10
approval_ttl = "12h"      # default 12h, at most 7 days
max_failed_tries = 1      # default 1; counts only with on_failure = "rollback"
max_files = 100000        # default 100000 files in one tree
max_tree_bytes = 1073741824  # default 1 GiB in one tree
allow_older = false       # default false (rule 5)
refuse_symlinks = false   # default false; true refuses a commit with a symlink that points out of the tree
settle = "30m"            # default 0 (ask at once); ask only when the tip has not changed for this long, at most 168h
reask_after = "24h"       # default 0 (never); ask a skipped or expired tip once more after this time (ask mode)

[listener]
user = "pullgate"         # the user of the listener; owns the inbox

[instances]               # optional: this instance is a manager (section 23)
gh = "/usr/bin/gh"
allow = [{ repo = "OWNER/REPO" }]

[config]                  # refused in this version: the config instance (section 38) is switched off
allow_auto = []
allow_empty_watch = []
allow_host_check_off = false
```

Unknown keys are an error. Every key must be written in lower case
(`a-z`, `0-9`, `_`; `Mode` is an error, in every config of pullgate:
section 20). An unknown mode or `on_failure` is an error. A
missing `apply` is an error. Every error names the file, the key and the fix.

There is no default for `on_failure` in the example configs: each example
sets it. The code default is `pause`, because it is the safe choice.

**The `[watch]` patterns** are paths of the repo, relative to its top (or
to `[repo] dir`): `"policy/**"`, never `"policy/"` or `"./policy/**"`. An
empty or absolute pattern is a config error. A pattern with an empty, `.`
or `..` part, or one that is broken (`"gate/[a"`), can match no path:

- `pullgate bootstrap`, a manager instance and `pullgate recipe update` do
  not write such a config. The error shows the right form.
- A config that is on a host already still loads, so an update of pullgate
  never stops an instance. pullgate reads the pattern as one that covers
  at least what was meant: `"gate/"` as `"gate/**"`, `"gate/[a"` as
  `"gate/**"`, `"x/../gate/**"` as `"gate/**"`. The head of each question
  about a new commit says so,
  `pullgate doctor` calls it a problem and shows the right form, and
  `pullgate status` and the journal of each run name it. A later release
  refuses it.

On macOS and Windows a pattern matches in any letter case, because the
volumes there usually take `Gate/a` and `gate/a` for one file: a commit
with `Ansible.cfg` gives the warning for `"ansible.cfg"`. The match may give
a warning for a name that is another file; those names come after the ones
that match as written. A commit with two names that are one file on the
host is refused, with a notice (section 6). On macOS, some letters have two
forms that are one name (`é`, `й`, `が`, all of Korean): pullgate does not
compare these forms, so use only `a-z`, `0-9` and `. _ -` in a pattern
there.

`"gate"` alone matches only a file of that name. When it is a folder of
the applied commit, doctor has a note. Doctor also has a note for a
pattern with `{a,b}`, a leading `!`, a space at an end, or the name of
`[repo] dir` in front: they are legal, but do not do what they seem to.

**The repo URL.** `ssh://…` and `user@host:path` use SSH (section 6). A path
that starts with `/`, or a `file://` URL, is a local repo. root runs git in
it too (`git-upload-pack`), so a local repo must pass the same check as the
clone (section 6): owned by root, nobody else can write it. Other URLs
(`https://`, `git://`, relative paths) are refused. The key and known hosts
paths may hold only `A-Za-z0-9._/-`, because git gives `GIT_SSH_COMMAND` to
a shell.

**`[repo] dir`** (code6x/pullgate#78). Several instances of one host may
follow one repo, each with its own folder, and share one deploy key: a
new instance then needs no new deploy key on the git host. Without
`dir`, nothing changes. `dir` is a path relative to the top of the repo:
only `A-Za-z0-9._/-`, it must not start with `-` or `/`, at most 255
characters, and no part may be empty, `.`, `..` or `.git` (in any case).
Else it is a config error. With it, the folder **is** the tree of the
instance:

- `PULLGATE_TREE` and `PULLGATE_OLD_TREE` hold only the folder (git reads
  `SHA:dir`). `check`, `summary`, `apply` and `health` never see the other
  folders. An applied commit that has no folder (`dir` was added later)
  counts as no old tree: `PULLGATE_OLD_TREE` is empty, every file of the
  folder is a changed file, and `PULLGATE_OLD_SHA` still names the
  applied commit.
- `PULLGATE_CHANGED_FILES`, the `[watch]` patterns, `max_files`,
  `max_tree_bytes` and the change list of the question are relative to
  the folder and count only it. The commit list ("Commits (N)") has only
  the commits that change the folder (`git rev-list` and `git log` with
  the literal path `:(top,literal)dir`).
- "The folder did not change" means: the same git tree ID of the folder
  (`git ls-tree SHA -- :(literal)dir`). It is exact; no patterns.
- Section 7 says how a run uses it. Files outside the folder are not part
  of the instance: sharing a file between instances is out of scope.

A shared key has a cost: a new key for one instance breaks all of them
at once. `pullgate doctor` notes a key that several instances use.

## 6. Git, safely (rule 6)

Before each git command, root checks the **git directory**:

- The git directory and each directory above it up to `/` must be owned by
  root (the running user) and not writable by group or others.
- One exception for a directory above: it may be writable by others when it
  is owned by root and has the sticky bit (like `/tmp`). Then no other user
  can rename or remove our directory in it.
- Every file and directory inside the git directory must be owned by root,
  must not be writable by group or others, and must be a regular file or a
  directory (no symlink, no special file).

If a check fails, pullgate stops with an error that names the path, and runs
no git.

**The version of git** (code6x/pullgate#233). pullgate needs git 2.32 or
newer, on every platform. The reason is `GIT_CONFIG_GLOBAL` (below): it came
in git 2.32, and an older git ignores it without a word. Such a git still
reads the global config of `HOME`. Here that is a folder of root, so not much
could come in, but the rule "no global config" (rule 6) would not hold, and
nobody would see it. The check is in `internal/gitx`, in front of every
git command: it runs `git version` (which reads no repo), and
refuses a git that is older, whose version cannot be read, or that does not
run or gives no answer in 30 seconds (fail closed). `2.32.0.rc1` is older
than 2.32.0, so it is refused. The error names the program, its version,
the version that is needed, and the fix, in one line. A good answer is kept
for the process, for the same file (its path, inode, size and time), so
one process runs `git version` once, and a long-running one (the Windows
agent) asks again when git was replaced. A bad answer is not kept.
On Windows this watches only the launcher `git.exe` of the config, not the
other files of Git for Windows that it starts.
The check comes before the clone is made and before the fetch, so a run
with an old git leaves nothing half made, and the next run works when git
was updated. The owner gets a notice with the reason and the fix, at most
once a day for each instance, and as the answer to each `/check`: a host
must not go silent, for example after an update of pullgate. An apply checks it before it saves `in_progress` (section 10),
so an apply with an old git leaves nothing half made either: no command
runs, and it is not a failed try. pullgate also uses `--no-write-fetch-head`
(git 2.29) and `--no-mailmap`; git 2.32 has both.

**Which git.** On Linux, pullgate looks for git only in `/usr/local/bin`,
`/usr/bin` and `/bin`, in this order. This is also the `PATH` of every git
command. The `PATH` of the pullgate process does not count, so `pullgate
doctor` and `pullgate bootstrap` in the shell of root check the git that the
units run. On Windows it is the `git.exe` of the config.

Each git command runs:

- with an empty environment, plus `PATH` (above), `HOME` set to the state
  directory, `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`,
  `GIT_TERMINAL_PROMPT=0`, `GIT_ASKPASS=`, `LC_ALL=C` and
  `GIT_SSH_COMMAND` (below);
- with these settings before the subcommand: `core.hooksPath=/dev/null`,
  `core.fsmonitor=false`, `protocol.allow=never`, `protocol.ssh.allow=always`,
  `protocol.file.allow=always` (for local repos, see section 5),
  `submodule.recurse=false`, `fetch.recurseSubmodules=false`,
  `core.attributesFile=/dev/null`, `transfer.fsckObjects=true`,
  `gc.auto=0` and `maintenance.auto=false`;
- with `--git-dir` set, never in a work tree;
- in its own process group, with a timeout that kills the group, and a cap
  on its output.

The fetch is:

```
git fetch --no-tags --no-recurse-submodules --no-write-fetch-head \
  --no-auto-gc -- URL +refs/heads/BRANCH:refs/pullgate/tip
```

`GIT_SSH_COMMAND` is `ssh -F /dev/null -i KEY -o IdentitiesOnly=yes
-o IdentityAgent=none -o UserKnownHostsFile=KNOWN_HOSTS
-o GlobalKnownHostsFile=/dev/null -o StrictHostKeyChecking=yes
-o CheckHostIP=no -o BatchMode=yes`. An ssh older than 8.5 would else write
the IP addresses of the server into the known hosts file; the key is checked
for the name in any case. The URL comes from the host config. It must not start
with `-`, so git cannot read it as an option. The branch must be a plain
name (`[A-Za-z0-9][A-Za-z0-9._/-]*`, no `..`).

Then `git rev-parse --verify refs/pullgate/tip^{commit}` gives the tip.
pullgate keeps `refs/pullgate/applied` on the applied SHA, so git never
loses it after a force push. No gc runs.

The other reads are `git merge-base --is-ancestor`, `git rev-list --count`,
`git log -z --no-mailmap --format=%s`, `git diff-tree -r -z --no-renames
--name-only` and `git ls-tree -r -z`.

**The tree.** pullgate never uses `git checkout` or `git archive`, because
both apply `.gitattributes` (filters, `export-subst`, `export-ignore`). It
reads `git ls-tree -r -l -z --full-tree SHA` and then each blob with
`git cat-file --batch`. It writes the files itself:

- Each path part must not be empty, `.`, `..` or `.git` (in any case), and
  must not hold a NUL. A bad path stops the export. So do two names that
  are one file on the volume of the host (macOS, Windows), and a name that
  is too long for the host.
- Regular files are written 0444 (0555 when the git mode is 100755), with
  `O_CREAT|O_EXCL|O_NOFOLLOW`, inside directories that pullgate made in this
  export. A repeated name, or a path below a file or a symlink of the tree,
  stops the export.
- Symlinks (mode 120000) are written as symlinks. pullgate never follows a
  symlink of a tree. A symlink whose target is absolute or holds `..` gets a
  warning in the question; with `refuse_symlinks = true` it stops the
  export. A symlink with no target, or whose target holds a NUL or has more
  than 4096 bytes, always stops it. A command that reads the tree must not follow symlinks blindly.
- Submodules (mode 160000) are skipped and listed in the question as a
  warning.
- The export stops when the tree has more than `max_files` entries, more
  folders than that (but 10000 are always fine), a path of more than 4096
  bytes, or more than `max_tree_bytes` bytes.
- The export goes to `trees/.tmp-RANDOM`. Only when it is complete does it
  get its final name. Then each directory gets mode 0555, and the top
  directory gets 0750 with group `check_user`.

**Fresh trees.** A tree belongs to one process. `pullgate run` exports the
trees for `check` and `summary`; `pullgate apply` exports fresh trees for
`apply`, `health` and a rollback. Each process removes its trees when it
ends, and removes trees that an earlier process left (after a crash) when it
starts. So a tree that a command changed, or a half-written tree, is never
used again.

## 7. One run (`pullgate run NAME`)

1. Read the config. Take the lock (`flock`, no wait). If another run or
   apply holds it, log "busy" and exit 0; but when a check request waits,
   wait for the lock instead (section 8). If the pause file exists, log
   "paused" and exit 0. If `mode = "off"`, log "off" and exit 0. When a
   check request waits, take it first (section 8); then paused and off
   send a reply ("NAME is paused" or "NAME is off"), and do not fetch.
2. If the state shows an apply in progress (section 10), write the pause
   file, report, and exit.
3. Make sure the clone and the spool directories exist with the right owners
   and modes (section 4). Fetch (section 6).
   **With `[repo] dir`** (section 5), root then picks the commit it acts
   on. `last_tip` in the state is the commit the instance acted on last:
   the open question, a marked tip, the held SHA, the failed SHA of the
   broken state, or the applied SHA (the latest wins). If the new tip
   descends from `last_tip` and its folder has the same git tree ID as
   the folder of `last_tip`, the run acts on `last_tip` instead of the
   tip: everything below sees no new commit. So a commit to another
   folder keeps the open question, the mark, the held SHA or the broken
   state as they are; it asks nothing, sends nothing, and does not start
   `settle` again (`tip_since` belongs to `last_tip`). It is no fix
   forward and no new refused tip. When no apply is held or broken, the
   applied SHA is a second target the same way: a tip on top of it with
   its folder changes nothing, so no question without a change is asked
   (the applied SHA comes first when `last_tip` is not on top of it, for
   example a refused older commit; such a commit is a target only for a
   tip that is not on top of the applied SHA either, so it never keeps a
   real fix forward silent). A tip that is the applied SHA is
   never mapped, and a `last_tip` that is not in the clone any more is no
   target. A tip that changes the folder works as without `dir`, so the
   forward-only check of step 5 still refuses a rewritten branch; a tip
   mapped to a refused commit keeps its mark and is silent. The state
   keeps the tip in `branch_tip` when it differs, for `pullgate status`.
   The rules that work on "the tip" (`--ask-again`, `/ask_again`,
   `reask_after`'s "it is still the tip", the replies to `/check`) so work
   on the acted-on SHA, and a `/check` reply first says that the branch
   tip does not change the folder. `reask_after` and `/ask_again` then ask
   about the acted-on commit itself: its folder is the folder of the tip.
4. Expire: each question in the state whose time is up is removed. If it was
   open, root asks the listener to edit it ("expired") and marks its SHA
   expired.
5. Decide:
   - tip = applied SHA: nothing to do. If a question is open, close it
     ("the branch is back to the applied commit").
   - tip = the SHA of the open question: nothing to do.
   - tip is the held SHA, or was asked before and the question expired or
     was skipped, or its check failed, or it was refused, or its check
     said "nothing to apply" (step 7), or it failed `max_failed_tries`
     times: nothing to do. `pullgate status NAME --ask-again` clears this
     mark, and also closes an open question for the tip (section 13).
   - **`reask_after`** (default 0, off): in `ask` mode, a tip marked
     skipped or expired is asked
     once more when its mark is at least `reask_after` old and it is still
     the tip. Asking sets the mark to asked; a second Skip or expiry sets
     a new mark time, so the next ask comes only after the next wait. It
     counts against `questions_per_day` like every question. `auto` mode
     has no Skip, so `reask_after` does nothing there.
   - **`settle`** (default 0, off): root keeps in its state the time it
     first saw the tip (`tip_since`). A new tip, or a clock that went back
     before that time, starts it again. While the tip is younger than
     `settle`, the run logs "settling" and stops: no check, no question,
     no notice. So three merges in ten minutes give one question, for the
     last one, and a writer cannot keep moving the branch to make the
     owner tap without reading. It also holds in `auto` mode. The time is
     root's own: the commit date is written by the writer and is not
     trusted. An open question for an older tip stays open while the new
     tip settles: it is closed only when the new tip is asked (step 9), as
     today while the new tip is checked. A state file from a version
     before `settle` has no `tip_since`; the first run sets it to now, so
     the tip it knew waits one settle time (fail closed).
   - tip is not a descendant of the applied SHA (an older commit, a force
     push, a rewritten branch) and `allow_older` is false: refuse. Send one
     notice for this SHA and mark it refused. When `allow_older` is true,
     ask, with a warning line at the top: "This commit is not a descendant
     of the applied commit." With no applied SHA, every tip is allowed.
   - **With `[repo] dir`, the tip has no folder:** before the first apply
     (no applied SHA), the run logs "waiting" and stops, with no message
     (a `/check` gets a reply): an instance may be set up before its data
     is committed. After an apply, the tip is refused with one notice and
     the mark `no-folder`; a later tip with no folder has the same (no)
     folder, so it acts on the same commit and is silent.
   - **`[promotion]`** (section 26): the tip must have had success in the
     environment `from` (and be `min_age` old there, and nothing failed
     there since). Else the run logs "waiting for promotion" and stops:
     no check, no summary, no question, no notice (a `/check` gets a
     reply). The next run looks again. This also holds in `auto` mode,
     for a fix forward, for a retry and after `--ask-again`. While a
     question is open, each run checks the environment again: a failure
     there removes the question (section 26).
   - the questions in the last 24 hours reached `questions_per_day`: log it,
     send one notice per day, and do not ask.
6. Export the tree of the tip, and the tree of the applied SHA
   (`PULLGATE_OLD_TREE`).
7. Run `check` as `check_user` (section 11). If it exits with status
   **3**, the commit has nothing to apply on this host (for example only
   docs, or files for other hosts): mark the SHA `nothing`, send no
   message, and do not ask. The applied SHA stays as it is, so the next
   question still lists every commit since the last real apply, and its
   check and summary still compare with the last applied tree. In the
   broken state (section 10) exit 3 is a failed check with its notice,
   so the owner sees that a fix forward was not asked. Any other
   non-zero status, a timeout or a signal is a failed check. If it fails, mark the SHA
   "check failed", send a notice with the end of its output, and do not
   ask. The same SHA is not checked again. In that output the tree paths
   (`PULLGATE_TREE`, `PULLGATE_OLD_TREE`) become `NEW` and `OLD`. The
   notice keeps the last lines, at most 10 and at most 1500 characters,
   so the reason (most tools print it last) is shown. A line longer than
   300 characters keeps its start and its end, with `…` between.
   When pullgate itself is stopped (a shutdown) during `check` or
   `summary`, the commit is not marked: the next run looks at it again.
8. Run `summary` as `check_user`, and build the message (section 12).
   If `summary` fails, or prints more than the 64 KiB that root keeps,
   the head of the question says so (section 12), unless
   `summary_required = true` in `[commands]`: then no question is sent,
   the commit is marked "check failed" with a notice, as a failed check,
   and it is not checked again. Use it when the summary carries lines the
   owner must never approve without (the `migrate` recipe sets it).
9. If a question is open, close it: root marks it superseded in its state,
   and asks the listener to edit it ("a newer commit replaced this
   question"). A tap that the listener took before the edit still counts
   for the old SHA (rule 2); section 9 says how.
10. `ask`: make a new code, record the question in the state (synced to
    disk) and write the question to the outbox. `auto`: record the question
    in the state the same way, but instead of a message, write the code to
    the auto approval file (section 13).

## 8. The spool

Each instance has `/var/spool/pullgate/NAME/outbox` and `.../inbox`.

**Outbox** (root writes, the listener reads and removes). One JSON file per
message, named `SEQ.json` with a 20-digit sequence number (nanoseconds),
written to a random `.tmp-*` name and renamed. The listener handles them in
name order and skips names that start with `.`. Kinds:

- `ask`: `question` (an id, unique per instance), `code`, `expires`
  (time), `text` (HTML, ready to send), `approvers` (the IDs of the
  approvers that root accepts for it, section 30);
- `edit`: `question`, `text`: replace the text of that question and remove
  its buttons. The listener forgets the code of the question;
- `notice`: `text`: a new message. In the spool of the updates
  (`_update`) it can also have `expires`: it is then the notice of a new
  release, with the button "Update…" until that time (section 15). The
  listener keeps it as a `drift` notice, below. Anywhere else, and after
  `expires`, it is sent with no button;
- `reply`: `question`, `text`: a reply to that question, or a new message
  when the listener does not know the question;
- `drift`: `text`, `expires`: a drift notice with the button "Apply the
  same commit again" (section 25). It holds no code. The listener keeps
  its message ID, the hash of its text and `expires`, at most one per
  instance (a newer one replaces it). After `expires` it is sent with no
  button.

A file the listener cannot read or parse is removed and logged. The owner
also gets one notice per round for such files: "an outbox message of
instance NAME could not be read and was removed", with the command
`pullgate status NAME --ask-again`. The notice shows no part of the file,
because it may be a question that the owner never saw. If a send fails for
a while (a network error, 429, 5xx), the listener tries again on the next
round, and drops the message after one day with a log line. A message that
Telegram refuses for good is dropped at once, with a log line.

After a send, the listener saves its state, then writes the receipt, then
removes the file. When the state cannot be saved (for example a full disk),
a question, an edit and a notice with a button keep their file until a save
works, because a code that is not saved could never be answered after a
restart; a notice and a reply change no state, so they go on to the receipt
and the removal. The listener keeps in memory what it sent of a file that
is still there, so no round sends it again, and one instance never holds
back the messages of the others.

**An instance that `listener.toml` does not list** in `instances`
(code6x/pullgate#311). No channel reads its outbox, so root writes no message
there: the text goes to the journal (section 13). What waits there already
must not come in one burst when the instance is added to the list. So each
`run` and `apply` of such an instance, also when it is paused, does this under
its lock, in this order:

1. It closes each question that was asked, and saves the state. So a late tap
   finds no question. The commit is asked again when the instance is in the
   list. When the state cannot be read or saved, the start stops here, and the
   outbox stays: a question whose message is gone must not stay open.
2. It removes the files of the outbox of each channel, also of a channel that
   is left out because its user cannot be looked up (section 30). A file whose
   name starts with `.` stays, as no channel reads it: a new file has such a
   name until it is complete. Only an old temporary file goes. The text of each
   message that root wrote goes to the journal, never its code or its signing
   link; another file is removed unread. Root removes nothing when another user
   can write a folder above the outbox, or when the outbox is not a real folder
   in the folder of the instance (a link): then the journal has the error.

Root does the removal, not the listener: the listener cannot tell an old
message of such an instance from one that waited while the network was down, and
that one must still be sent.

- A notice of a drift that was removed, and a closed question about a drift, do
  not count as sent: the next drift run sends the notice again when the instance
  is in the list. The removed notice still counts in `drift_notices_per_day`.
- *The list changes while a start runs.* A start looks again under the lock
  that `listener.toml` is the file that it read; else it is busy, and removes
  and applies nothing. When the list changes after that look, the start ends as
  it began. Added: its last messages are in the journal. Taken off: they wait
  in the outbox, and the next start moves them to the journal.
- Only a good `listener.toml` can say that an instance is not in the list. One
  that is missing or broken stops the instance as before.

**Receipts** (the listener writes, root reads and removes). For each
outbox file it handled, the listener writes `receipts/NAME`, where NAME
is the name of the outbox file: `sent\n` when the service of the channel took the message,
`failed\n` when it removed the file without a send (it could not read or
parse it, Telegram refused it for good, or it was a day old and no chat
got it). It writes
the receipt before it removes the outbox file. A receipt holds nothing
from the message. The spool of updates (`_update`) has no receipts.

Root keeps the outbox file name of each question in its state
(`"outbox"`), and reads the receipts (`TakeReceipts`): through
`os.OpenRoot` with `O_NOFOLLOW`, a regular file owned by the listener
user, at most 16 bytes, one of the two contents, at most 1000 per run.
Each file is removed; a bad one is logged. Then:

- After it writes a question, `pullgate run` waits up to 20 seconds for
  its receipt. `sent`: it logs `asked`, result `asked`. `failed`: the run
  fails, result `not-delivered`, with the fix (`pullgate doctor`, then
  `--ask-again`). No receipt yet: it logs `sent: the question is in the
  outbox; no receipt from the listener yet`, result `sent`.
- Each later run first takes the receipts. A `sent` receipt of a question
  logs `asked` then; a `failed` one logs the warning `question not
  delivered`. An open question with no receipt 3 minutes after it was
  asked gets the warning `question not delivered: no receipt from the
  listener`, once.
- `pullgate status` and `/status` show the line `delivery:` for an open
  question: `sent`, `waiting for the listener`, or `question not
  delivered` with the fix. It reads a receipt that no run took yet, and
  leaves it.

A receipt only changes log lines and the status. It is never an approval,
and root never acts on a commit because of it.

**Inbox** (the listener writes, root reads and removes). One file per tap,
`SEQ.json`, written to a `.tmp-*` name and renamed, at most 4 KiB, with
`{"question_id": "...", "action": "apply" | "skip", "approver": "...",
"evidence": {…}}` (section 30). `question_id` is the code of the question,
`approver` the ID of the person inside the channel (for Telegram the user
ID that tapped, as digits), and `evidence` is optional: the passkey
signature of the level `signed`, `{"credential_id", "client_data_json",
"authenticator_data", "signature"}`, each base64url (section 30). Unknown fields are
an error, and so are a level, a channel name or a SHA: root takes the
channel from the inbox folder and the SHA from its own state. An inbox
file of the old form `{"code", "action"}` is refused. Root opens each
file through `os.OpenRoot` with `O_NOFOLLOW`, needs a
regular file owned by the listener user, reads at most 4 KiB, and removes the
file before it acts. A bad file is logged and removed. Root removes `.tmp-*`
files older than one minute.

`pullgate-apply@NAME.path` watches the inbox (`DirectoryNotEmpty=`) and the
auto approval (`PathExists=`), and starts `pullgate apply NAME`. The apply
service has a start limit, so a stuck file cannot start it in a loop.

**Check requests** (the listener writes, root reads and removes). The
listener writes `/var/spool/pullgate/NAME/check/request` for `/check`
(section 9): a `.tmp-*` file renamed to that one fixed name, so many
requests before root reads them are one file. The content is one line of
strict JSON, `{"command":"check","approvers":["ID"]}`, at most 32 KiB:
the command, which must match the file name, and the IDs of the
approvers who sent it since root last read the file, oldest first, each
once, at most 32, as many as a host may have (section 30). A later request adds its approver to the
file and never replaces one that is there, so a request that root
refuses cannot hide one that it takes. It holds nothing else from the message: not the
text, not a SHA, not a code. Root takes a request only from an
`[[approver]]` of the channel in the instance's `approvers`; it removes
and logs any other. A check request can only start a normal run. It is
not an approval. `pullgate apply` takes nothing from this directory: it only
looks if a `/pause` waits, and then applies nothing (section 9).

`pullgate-check@NAME.path` watches the files `check/request`,
`check/status`, `check/pause`, `check/doctor` and `check/reapply` (the tap
on the re-apply button of a drift notice, section 25) (`PathExists=`; `resume`
and `ask-again` wait for the timer; another file there starts
nothing) and starts `pullgate-run@NAME.service`, the unit of the timer. `pullgate run`,
with the lock held (a run that had to wait for the lock, and then finds
no request, stops: another run took the request):

1. Reads and removes every file in the directory, with the checks of an
   approval: through `os.OpenRoot` with `O_NOFOLLOW`, a regular file owned
   by the listener user, at most 32 KiB. It must also have a known
   name (`request` for `/check`), and as its content exactly the strict
   JSON that the listener writes, with the command of that name and at
   least one approver of the channel in the instance's `approvers`
   (section 30).
   Root takes each file before it acts: it renames it to `.taken`, then
   reads and removes that, so a request that the listener writes
   meanwhile stays for the next run. `/pause` is last, and its file stays
   until the pause is in place (section 9, "The last command wins"). A bad
   file and each refused approver of a file are logged; the file is
   removed and is not a request. A file that cannot be taken is logged and
   stays. An error of the directory, or a `/pause` that cannot be taken, stops
   the run before it fetches; a `/pause` that was taken still pauses. A
   run that finds only bad or refused files goes on as a normal (timer)
   run, with no reply, and counts against the limit of step 2: when a
   check ran less than a minute ago, it stops (`check-limited`). So a
   person whom root refuses cannot make the host fetch more often than
   `/check` can, and cannot put off the timer's fetch (the timer counts
   from the end of the last run, `OnUnitInactiveSec`) by more than a
   minute.
2. **The limit**, kept by root in its own `state.json` (`check_at`), not
   by the listener: at most one run per minute (`CheckInterval`) starts
   from a check request. When the last one is less than a minute away
   (before or after, so a clock jump back of less than a minute does not
   pass it), the run removes the request and exits without a fetch. It
   sends one reply per minute: "A check ran less than a minute ago, so this
   /check was dropped." (`check_note`).
3. Paused or off: reply so, do not fetch.
4. Else the normal run (section 7). After it, a reply says what it found,
   unless the question or a notice says it already: "No new commit. The
   applied commit is SHA.", "the question for SHA is still open", "SHA was
   handled before (mark)", "the last apply of SHA failed and it is held",
   or, in `auto` mode, "New commit SHA … it is applied now, without a tap"
   (section 13). A run that fails sends "The check failed. See the journal
   of the host", without the error text. Only for a git that is refused
   (section 6), the reply has the reason and the fix.

**A request while the lock is held.** A run started by the timer exits
"busy" when another process holds the lock. A run that sees a check request
waits for the lock instead (`flock` with a wait), so the request is not
lost and the path unit does not start the run again and again. The lock
makes sure that two runs, or a run and an apply, never run at once. The
run unit's `TimeoutStartSec` caps the wait.

**The start limit.** Each check request starts the run unit. The path unit
has a trigger limit (`TriggerLimitBurst=10` in 60 seconds), which stops a
loop when a run fails before it removes the request. If the limit is hit,
systemd stops the path unit until the owner runs `systemctl reset-failed
pullgate-check@NAME.path` and starts it again. The run unit has no start
limit (`StartLimitIntervalSec=0`), so many requests never stop the timer.
So that commands never hit the limit, the listener writes at most one
`/check` per instance and sender in 10 seconds (`CheckGap`), and at most
5 request files per instance in a minute, 3 of them from one sender,
and `/pause`, the safety stop, has its own 4 new files a minute, also 3 of
them from one sender (kept in memory), so together they stay one below the trigger limit. A request added to
a file that root has not read yet starts nothing new and does not count. The
one that is left is for the moment when root takes the file just then: the
listener makes a new file and did not count it. (This is rare, and no hard
limit.) When the file has the sender already, the listener writes nothing (only
a `resume` of this sender alone gets a new time).
So one approver cannot use up the minute of the others. Root does not trust this: its own limit is the one above.

## 9. Questions and approvals

Root keeps its questions in `state.json`:

```
{ "id": 7, "code": "…", "sha": "…", "base": "…", "asked": time,
  "expires": time, "open": true, "outbox": "…", "delivery": "sent",
  "host": "…", "instance": "…", "repo_sha256": "…", "actions": ["apply", "skip"],
  "text_sha256": "…", "channels": ["telegram"] }
```

This is the question record of section 30: `code` is its `question_id`
and `base` its `old_sha`. A question of an older pullgate has no
`actions` and no `channels`: then they are `apply` and `skip`, and the one
channel of the host.

`outbox` is the name of the outbox file of the question, `delivery` what
its receipt said (`sent`, `failed`, or none yet; section 8).

`base` is the applied SHA when the question was asked. At most one
question is open. A superseded question stays in the list (`"open": false`)
until it expires, so that a tap that the listener took before the close
still counts (rule 2). The listener forgets a code when it handles the
`edit` that closes the question, so it cannot take a tap for it after that.
Every list entry is removed when it is answered or expires.

The client of the Bot API follows no redirect: the token is a part of each URL.

**The listener** calls `deleteWebhook` at start and then `getUpdates` with
`allowed_updates = ["callback_query", "message"]` and `limit = 20`. Anyone
can write to a bot, so 20 of the longest messages must fit the 4 MiB that
the client reads of one answer (it leaves about 200 KB for each). An
answer that is longer has its own error, and the client asks again with
`limit = 1`. It keeps the last 200
`update_id`s that it handled in its state file. An update with one of them
was handled before: it is ignored, a tap and a message alike. A lower ID
that is not in the list still counts, because Telegram may start the IDs
again at a random number after a quiet week. It accepts a tap only when all of
these hold, else it answers "This question is closed." and writes nothing:

- `from.id` is the `id` of an `[[approver]]` of its channel (the old
  form: `owner_id`), and `message.chat.id` is `chat_id` (with
  `private_chats = true`: `message.chat.id` is `from.id`, the tapper's
  own private chat, section 30, "Private chats");
- the data is `a:CODE` or `s:CODE`, and CODE is a code that it holds;
- the message ID is the message ID of that question (with
  `private_chats`, of its copy in that chat);
- the message was not edited (no `edit_date`), and its text is the text
  that Telegram gave back when the listener sent it (a SHA-256 of it is
  kept). So a token thief who edits the text above real buttons gets no
  tap counted (THREAT-MODEL.md T1);
- the question has not expired by the listener's clock;
- the question has no tap yet. After the first tap the listener forgets the
  code, so a second tap does nothing;
- the sender is one of the `approvers` that root put into the question
  (the IDs of the instance's approvers on this channel; section 30), and
  for a question about an update of pullgate, an approver with
  `update = true`. A tap that fails only this check writes nothing and
  does not use up the question, so an approver who may not approve the
  instance cannot block it. Root checks every decision again.

Then it writes the decision with `from.id` as `approver`, edits the
question with the name of that `[[approver]]` ("Apply tapped by NAME.
Waiting for the host." or "Skipped by NAME."), and answers the tap. The
listener keeps the name in memory (not in its state file, which an older
pullgate must still read), so a later tap of an approver of the channel
on that message is answered "Already decided by NAME." until the
listener restarts; anyone else gets "This question is closed.". The name
is of the tap that the channel took: when root refuses that decision,
root's reply says so. A question that root closed (an edit from the
outbox) has no name in the channel, and a late tap on it gets "This
question is closed.". Root checks every decision again (section 30,
"Root checks every decision"): a decision of an approver outside the
`approvers` of the instance is refused, logged, and writes nothing; the
question stays open in root's state, and root replies to it with the
reason and the command that asks again.

**A stop** (a restart) does not cut the update in work: its calls to
Telegram get 5 more seconds, so the approver sees that a tap or a command
was taken. No other update of the batch is handled, and no other file of
the outbox is sent: both come again after the start. A decision about a
question is saved, with the state, before these calls, so a kill does not
write it twice. A request (`/check`, a re-apply or a reboot tap) can come
twice after a kill: root then only answers or asks again.

**A tap on a drift notice** (section 25). The data of the button is the
fixed `reapply`. The listener accepts it with the checks of a question
tap, but `from.id` must be an `[[approver]]` of the channel (as for
every command, below), `message.chat.id` is `chat_id`, the message
ID is that of a drift notice with a button that it sent, the message was
not edited and has the same text hash, and its `expires` has not passed
(24 hours). Then it writes the request file `check/reapply` with the
command `reapply` and the approver's ID, and nothing else from the
message (root checks the approver, as for `/check`), edits the notice
("Re-apply asked …", no button), and forgets it, so a second tap does
nothing. Any other tap gets "This question is closed." and writes
nothing.

**A tap on the notice of a new release** (section 15). The data of the
button is the fixed `update`. The checks of the chat, the message ID, the
edit, the text and `expires` (7 days) are those of a drift notice. The
person must be an approver with `update = true`, as for `/update`. Then the
listener writes the request of `/update`, and nothing from the message,
edits the notice ("Update asked …", no button), and forgets it. The edited
notice ends with "If no question comes, send /update.": root can drop the
request because of its limit (section 15), and the button is used up then.
These taps write nothing:

- of somebody who is no approver, or in another chat: "This question is
  closed.";
- on a host that updates pullgate outside the listener (`no_update`, section
  30), where the button can be from before: "/update is not supported here.
  Update pullgate on the host with the release installer.";
- of an approver without `update = true`: the answer says why, and the
  button stays for the others;
- a second tap, a tap after `expires`, on an older notice, or on a message
  that was changed: "This button does not work any more. Send /update.";
- within 10 seconds of the last `/update` or tap: "Wait for its answer".
  The limit is one for both, and the button stays;
- when the request cannot be saved: the answer says so, and the button
  stays.

**`/status` and `/pause`** (code6x/pullgate#32). The same checks of the
sender, the chat and the edit hold, as for `/check`. The text is `/status`
(every instance), `/status NAME`, or `/pause NAME` (more words after NAME
are allowed and dropped: the reason never reaches root). When `instances`
holds exactly one name, `/pause` alone means that instance (as `/resume` and
`/ask_again` below): the menu sends a command without a name, and the safety
stop must work with one tap. With two or more, nothing is guessed: the
command writes nothing and gets the usage text with the list. A word after
the command is always read as NAME, so a wrong one is never replaced by the
only instance (`/pause because it is late` writes nothing). The answer names
the instance. The listener
writes a request file in the check directory: `status` or `pause`, with
the command and the approver's ID in it (as `check/request`), and nothing
else from the message. The
same command for the same instance from the same sender within a minute
writes nothing, and gets "this was asked a few seconds ago". A request over
the limit of section 8 gets "not sent". `/pause` never waits: a `/resume`
may have come in between, also on another channel, and a listener cannot know
that. Only its own limit holds (section 8): one new `pause` file more in the
minute gets "not sent". Root
takes the requests in its run, as check requests (owned by the listener,
a regular file, the exact form, an approver of the instance; any other
file is removed and does nothing):

- `pause`: if there is no pause file, root writes one with the reason
  `paused from the channel at TIME` (the prefix `state.ChannelPause`; no
  other reason starts with it). The text of a pause file that is there is never
  changed, so that a pause that pullgate or root set keeps its reason. It only
  gets the new time (see "The last command wins" below). The pause is never rate-limited; its reply goes out at most once a minute.
  A resume that lifts the pause (`/resume` or `status --resume`) ends that
  wait, so the next `/pause` is answered.
  The file is made with a hard link, which fails when the name exists, so
  a pause that root writes at the same moment is never replaced.
- `status`: root sends a notice with the facts of `pullgate status`
  (section 13), cleaned and in `<pre>`, at most once a minute. It is
  read-only.
- Then the normal run goes on, so a stream of `/status` never stops the
  fetches. After a `/pause`, the run ends as paused.

**`/doctor` and `/doctor NAME`** (code6x/pullgate#50) go the same way, with
the request file `doctor`, as `/status`: `/doctor` writes one request for
every instance. Root, in `pullgate run NAME`, after it takes the request,
runs the checks of section 18 for NAME with `Public` set, at most once a
minute (`doctor_at` in the state), and sends one notice. Root runs them,
not the listener, because some checks read root-only owners and modes
and read the outbox as the listener user. `Public` leaves out every check
that reads a secret: the token file, Telegram, and `git ls-remote` with
the deploy key; each is a note that says to run `pullgate doctor` as
root. The notice holds only the `PROBLEM` and `note` lines, the number of
`ok` checks and the summary, after `doctor.Redact`: URLs and git
addresses become `<address>`, runs of 32 or more key characters and bot
token forms `<secret>`, IP addresses `<ip>`, absolute paths outside
pullgate's own files `<path>`, and the host name of the system (and its
first label) `<host>`. Then it is cleaned and cut as command output
(section 12), in `<pre>`: when it is too long, the first lines are cut
and the summary stays. A config that does not load is named with its
file only, as its error may quote a value of the config (the repo url,
`api_url`); `pullgate doctor` as root shows why. A known limit: in a path
with spaces that is not pullgate's own, the words between the spaces stay
(the parts with a `/` go). The files that pullgate makes have no spaces;
such a path can only come from a config value that the owner chose. Root
saves `doctor_at` at once, also when the instance is paused or off, so the
limit holds then too. The normal run goes on after it, as after `/status`.

**`/resume NAME` and `/ask_again NAME`** (code6x/pullgate#33) go the same
way, with request files `resume` and `ask-again`. With exactly one instance,
they work without NAME, as `/pause`. They are limited, so
that they cannot undo a safety stop (and see "The last command wins" below):

- `resume`: root lifts the pause only if the pause file is one that
  `/pause` wrote: a regular file of root, with one link, of exactly one
  line `paused from the channel at YYYY-MM-DD HH:MM UTC`, or the line
  `paused from Telegram at YYYY-MM-DD HH:MM UTC` that older versions
  wrote (an older pullgate does not lift the new line). A pause by pullgate
  itself (a cut-off apply), by root (`pullgate status --pause`) or with
  any other text stays, and the reply says to run `pullgate status NAME
  --resume` as root. `/resume` never ends the broken state (section 10).
- `ask-again`: root clears only an open question for the last tip (its
  message may be lost; the next question has a new code) or an `expired`
  mark, and saves the state before the listener closes the message. It
  refuses every other case: a tip that is skipped, failed, held, refused,
  failed its check, the failed commit of the broken state, or an instance
  that is paused or off. When `resume` and `pause` come in one run, the
  pause wins, also when the `resume` was the later one: root does not act on the
  `resume`, so a pause that is there is never
  lifted and made again, and it answers once, that it is paused. Root's `pullgate status
  NAME --ask-again` still clears every mark.

**The last command wins, and in doubt `/pause`** (code6x/pullgate#297). The
listener and root work at the same time, and each channel has its own files, so
the order in which root reads them says little. Four rules:

- **An old `/resume` does nothing.** A `resume` counts only when its file is newer
  than the pause file. Else root removes and logs it, with no answer. So a
  `resume` that root could not take before, or that is on a channel that was left
  out for a run, never lifts a later pause. The file of a `resume` has the time
  when the listener got the message (not when it was sent: see the next rule). A
  second `/pause` gives the pause file the new
  time. When the listener adds an approver to a `resume` that
  waits, the file keeps the time of the first one: root may take that one in the
  same moment, and then it is in the new file once more. A second `/resume` of the
  same person alone gives the file the new time. The rule needs the clock and the
  file times: after the clock was set back, or on a file system that keeps only
  whole seconds, a left `/resume` can still win. When the time of the pause file is
  still to come, the times are not compared.
- **Only a `/resume` that was sent just now counts** (code6x/pullgate#325). A
  listener that was off gets an older message only when it starts again. So it
  writes no `resume` when the time of the message and the clock of the host differ
  by more than a minute, in both directions, or when the message has no time. It
  answers with both times and says to send it again. Telegram dates the message by
  its own clock, and the clock of the host can be some seconds off: that is why it
  is a minute. With a clock that is more than a minute off, each `/resume` gets
  this answer until the clock is right; `pullgate status NAME --resume` as root
  always works. A `/pause` always counts. Left: a `/resume` that comes less than a
  minute late can still lift a `/pause` that another channel got in that time. So
  can one that is late by as much as the clock is behind. And one that was written
  on a phone with no network gets its time when Telegram receives it.
- **Root reads `pause` last**, after the other files of all channels. So a
  `/pause` that comes while it reads a `resume` wins in the same run. `pullgate
  apply` looks too, and removes nothing: when a `pause` of an approver of the
  instance waits, a tap gets "ignored", and an auto approval is dropped.
- **A `/pause` is on the disk until the pause is in place.** Root renames `pause`
  to `.pause`, reads it there, writes the pause file, brings it to the disk, and
  only then removes `.pause`. When root stops in between (a crash, a power cut),
  the next run finds it. A new `pause` next to a `.pause` says nothing more and is
  removed. When the pause file cannot be written, or a `pause` cannot be taken or
  read because of the disk or the memory, the file stays, and the run stops before
  it fetches. `.pause` starts no run by itself: the timer does. Drop (a channel
  whose plugin was refused) removes it. An older pullgate does not know the name
  and leaves it there.

Telegram gives a message again after a crash of the listener, when it is not
saved as handled. So the listener saves its state before it writes a `resume`;
when it cannot, it writes none and says so.

**`/check`.** The listener writes a check request (section 8) only when all
of these hold, else it writes nothing:

- `from.id` is the `id` of an `[[approver]]` of its channel (the old
  form: `owner_id`), and `chat.id` is `chat_id`. The request names that
  approver, and root takes it only when the approver is in the instance's
  `approvers` (section 30). `/check` without a name writes a request for
  every instance, and each instance whose `approvers` do not hold the
  sender drops its request;
- it is a new message, not an edited one (no `edited_message`, no
  `edit_date`);
- the text is exactly `/check` (a request for every instance in
  `instances`) or exactly `/check NAME`, with one space and a NAME that is
  in `instances`. Nothing before, after or between: no second word, no new
  line. In a group, a tap on the menu sends `/check@my_pullgate_bot`: the
  listener takes its own name off before this check, and
  `/check@otherbot` does nothing ("The bot's name in a command", below).

Then it replies "Checking NAME…" to the message. A second `/check` for the
same instance from the same sender within 10 seconds writes nothing and gets "a check was asked
a few seconds ago" (section 8, the start limit). When a request cannot be
written (for example the host never ran pullgate for NAME, so the directory
does not exist), it replies that the request was not saved. To the owner in
the chat, a text that starts with `/check` but does not match gets the
usage text, which lists the instances and never repeats the message.

**`/help`.** When the text is exactly `/help`, from an approver of the
channel, in
`chat_id`, not edited, the listener replies with a fixed list: the
commands (every entry of the command table, below), the instance names from
`instances`, what Apply and Skip do, and the root commands for the host
(`pullgate status NAME`, `--pause`, `--resume`, `--ask-again`), at most
once per minute. The
listener does not know the mode or the pause file of an instance (root's
files), so the list points to `pullgate status NAME` for them. Any other
text of the owner in the chat that is not a command (does not start with
`/check`) gets one reply, "Not a command. Send /help for the list.", at
most once per minute (in memory), so a stuck client or a long paste cannot
fill the chat. A message of another user, or in another chat, or an
edited message, gets no answer, so the bot does not tell strangers that it
exists. A command for another bot gets no answer either, once the listener
knows its own name. The listener
never logs the text of a message: only why it was ignored and the sender
ID.

**The bot's name in a command** (code6x/pullgate#261). In a group,
Telegram adds the bot's name to a command that comes from a tap on the
menu: `/check@my_pullgate_bot`. The listener asks Telegram for its own
name with `getMe`, before it reads the first messages. The name never
comes from a message. Before every other check of a message, it looks at
the first word:

- `/COMMAND@NAME` with its own name (upper and lower case are the same):
  it takes `@NAME` off and keeps the rest of the text as it came. So
  `/check@my_pullgate_bot config-repo` is `/check config-repo`. All
  checks come after that, and they are the same as for a command without
  the name: the approver, the chat, not edited, the exact text.
- `/COMMAND@NAME` with any other name (also the own name with a typing
  mistake) is for another bot. It writes no request and sends no answer,
  also to an approver.
- No `@` in the first word, or nothing after it: the text stays as it
  came.

When `getMe` fails (it has a limit of 10 seconds), the listener logs only
the first failure and goes on. It asks again between two reads of the
messages, at most once a minute, until it knows the name. In that time it
cannot tell its own name from the name of another bot, so it refuses every
command with a name (fail closed): it writes no request, and an approver
in the chat gets the usage text of `/check` or "Not a command". A command
without a name works as always. A name that is known is not asked again:
after a change of the bot's username, restart the listener.

**One command table, and the menu** (code6x/pullgate#69). The command
handling, the `/help` list and the menu that Telegram shows when the owner
types `/` come from one table in `internal/listener/commands.go`, so they
cannot drift apart. A test checks that each name matches
`^[a-z0-9_]{1,32}$` (Telegram's rule), each menu text is plain text of 1
to 256 characters, and that there are at most 100. At start, after
`deleteWebhook`, the listener calls `getMyCommands` with the scope
`{"type": "chat", "chat_id": chat_id}` and, only when the list differs,
`setMyCommands` with the same scope. It sets no menu for any other scope,
so a menu set by hand in BotFather for other chats stays. In a group
chat, every member sees the menu; only the commands of an `[[approver]]`
count, for the instances whose `approvers` hold that approver. Both calls have
a 30 second limit. A failure (also "chat not found") is logged once and
never stops the listener; the next start tries again. The menu shows only
names and fixed texts; it holds no instance name and nothing of the host.
A tap on a menu entry sends the command without an instance (in a group
with the bot's name, above), so the text of a command that needs NAME says
so. Without NAME, `/pause`, `/resume` and `/ask_again` work when there is
only one instance; with two or more they answer with the list of instances.

The command to ask again is `/ask_again`, as Telegram allows no `-` in a
command name. `/ask-again` stays as an alias that is never shown. The
request file kind `ask-again`, the flag `--ask-again` and the state do not
change, so a root and a listener of different versions work together
during an update.

**Root** (`pullgate apply NAME`) takes the lock (with a wait). If the pause
file exists or `mode = "off"`, it removes the approvals, replies "ignored:
the instance is paused" (or off) to each question it knows, and exits.
Else it reads the approvals in name order. For each one:

1. find the question with that code in its own state, with a constant-time
   compare. No match: log and ignore. The code of the `auto` mode counts only
   when the mode is `auto` now, in the config that root read under the lock
   (macOS and Windows have no config instance and do not look). Else root
   drops the question and replies that the commit needs a tap; the next run
   asks.
2. check `asked <= now < expires` by its own clock. Else: drop the question,
   reply "expired", ignore.
3. remove the question from its state (synced), so the code works once.
4. `skip`: mark the SHA skipped, reply "skipped", next approval.
5. `apply`: take the SHA **from its own state**, never from the approval.
   Check again that the SHA descends from the applied SHA (unless
   `allow_older`, or there is no applied SHA). Else reply "refused" and
   ignore. Then apply it (section 10).

**An error before the apply starts** (code6x/pullgate#196). When step 5
fails before `in_progress` is saved (a git error or timeout in the check of
the SHA or of a fix forward, or the state cannot be written), no command
ran. Root ends the start with the error, and does not try the SHA again by
itself. It removes the mark `asked` of the SHA (its failed tries still
count), saves, and replies that nothing was applied, with the reason. Then:

- The SHA is the tip: the next run asks again with a new question and a new
  code, by the rules of section 7, and only a tap on that one applies it.
  The old code stays used. In `auto` mode the next run tries again.
- The branch has a newer commit: runs act only on the tip, so the SHA is
  not asked again, and the reply says so.
- A re-apply question: the next drift run sends its button again.
- The state cannot be saved either: the reply says so, and for the tip it
  names `--ask-again`. When already the save of step 3 failed, the state
  file still holds the question with its old code until it expires (for the
  tip, `--ask-again` ends it too). When a later save failed, the file holds
  the mark `asked` with no question, and only `--ask-again` or a new commit
  ends that.

`pullgate apply` does at most one apply. Approvals after it stay in the
inbox for the next start. After an apply, every open question whose `base`
is no longer the applied SHA is closed ("the applied commit changed"), and
its SHA mark is cleared, so the next run asks again with a correct summary.

## 10. The apply

Before the first step, root checks the version of git (section 6). A git
that is refused ends the apply there, as every other error before step 1
does: no command runs, no failed try is counted, no commit is held, and
nothing is rolled back. The question is used, so the owner is told to fix
git first, and the first run with a good git asks again (after a re-apply of
section 25: the next drift run sends its button again).

An apply that itself leaves an old git on the host, or none, and then fails
cannot be rolled back: the export of the old tree needs git. With
`on_failure = "rollback"` the instance becomes broken, and the reason names
git; with `"pause"` the commit is held, as after every failed apply.

The steps, with the state synced to disk at each arrow:

1. Write `in_progress = {phase: "apply", sha, old_sha}` →
2. Export fresh trees (section 6). Run `apply` as root in the tree of the
   SHA (environment in section 11). Then `health`, if it is set.
3. Both succeed: the applied SHA becomes this SHA, `refs/pullgate/applied`
   moves, `in_progress` and the held SHA are cleared, all SHA marks are
   dropped (a SHA that is not a descendant is refused again anyway) →
   report "applied".
4. One fails: count a failed try for this SHA →. Then by `on_failure`:
   - `rollback`, with an applied SHA: write `in_progress = {phase:
     "rollback", sha, old_sha}` →. Run `apply` with the last good SHA, then
     `health`. If that works, clear `in_progress` → and report "failed,
     rolled back to OLD". If it fails too, the instance becomes
     **broken** (below): write `broken = {since, sha, old_sha, reason}` and
     clear `in_progress` in one save →, and report it. With no applied SHA
     there is nothing to roll back to: hold the SHA, as with `pause`.
   - `pause`: do not roll back and do not write the pause file. The SHA
     becomes the held SHA. Clear `in_progress` →. It is not tried again,
     every report and `pullgate status` say that the last apply failed, and
     a **newer** commit is still asked, with the line "The last apply (SHA)
     failed." at the top. So the owner can fix it forward with a new commit.
   The applied SHA does not change after a failure. State moves forward
   only after success.

**Tries.** Every try needs a new question and a new tap (in `auto` mode, a
new run). With `rollback`, a SHA with fewer than `max_failed_tries` failed
tries is asked again on the next run; with `max_failed_tries` failed tries
it is not asked again until a new commit (or `--ask-again`). With `pause`,
a failed SHA is held at once and the count does not matter.

The count stays when a question closes without a decision: a tap that is
ignored (paused, off, a reboot that waits), a newer commit, a refused
channel, a question that could not be written, or an error before the apply
starts (code6x/pullgate#286). It starts again only here:

- After a good apply: all marks go.
- When a person asks again: `--ask-again`, or `/ask_again` for an open or
  expired question.
- When `run` or `apply` closes a question of a commit that has no try left:
  `on_failure` or `max_failed_tries` was changed while the question was open,
  or root ended the broken state (`--resume`) in that time. The commit is
  asked again as a new one.
- When the state file is full: it keeps the marks of the 500 newest commits.

In the broken state (below) the count stays, but it does not matter: a
commit that failed before and is a fix forward is asked, always with a tap.

**Broken.** After a failed rollback the host may be in a half state. A
plain pause would need root on the host for every such case, and most of
them are fixed by a new commit. So the instance becomes broken instead:

- One message goes out when it starts: the reason (the errors of the apply
  and of the rollback, each cut in the middle so that its end stays,
  code6x/pullgate#25) and the two ways out: a fix forward, or root on the
  host.
- The instance keeps fetching. It asks only for a **fix forward**: a tip
  that descends from the failed SHA, and is not the failed SHA or the old
  applied SHA. This holds with `allow_older` too. Any other tip is refused
  with a notice. The failed SHA is not tried again, whatever
  `max_failed_tries` says.
- The question has the lines "⚠ The instance is broken: an apply failed
  and pullgate could not roll it back. The host may be in a half state.
  This commit is a fix forward." and "Reason: …" at the top. The reason
  is in `<code>`, after the fixed line. In `auto` mode the owner is asked too:
  nothing is applied by itself on a half state. `questions_per_day`
  counts these questions.
- At the tap, root checks the fix forward rule again. A fix forward that
  succeeds (apply and `health`) ends the broken state. One that fails is
  **not** rolled back: the instance stays broken, the failed fix forward
  becomes the new failed SHA and reason, and the next newer commit is
  asked with the warning.
- The broken state never ends by itself. It does not stop a pause: a
  pause file still stops everything. Root ends it with `pullgate status
  NAME --resume`. No command from the channel can end it.
- During a fix forward, `PULLGATE_FAILED_SHA` is the failed SHA.
- When it starts, every question asked before is dropped (the open one
  is closed in the chat), so no tap on a question without the warning
  applies. The next run asks again.
- If the save of the broken state fails, `in_progress` stays in the file,
  and the next start pauses (a crash, below).

**A crash** leaves `in_progress` in the state. The next run or apply cannot
know what happened on the host. It writes the pause file, marks the SHA
failed and reports "the apply (or rollback) of SHA was cut off; check the
host, then run `pullgate status NAME --resume`".

### An apply that ends with a reboot (`[commands] reboot`)

Some changes run only after a reboot: an image-based host (the `bootc`
recipe) boots a whole OS image. An apply cannot live through a reboot: a
reboot during `apply` leaves the phase `apply`, and the next start pauses
(a crash, below). And an apply that reports "applied" before the reboot
would record a commit as live before it ever ran. So the config can name
a reboot command:

```toml
[commands]
reboot = ["/usr/bin/systemctl", "reboot"]   # optional
boot_timeout = "30m"                        # the most time health may take after the boot
```

Without `reboot`, nothing changes: an exit status 10 of `apply` is a normal
failure. With it, `apply` may exit **10**: "staged; a reboot finishes
it". A recipe template may set `reboot` (it names a program, like
`apply`). On Windows, `reboot` is a config error. The steps:

1. `apply` runs as in step 2 above (phase `apply`), stages the change for
   the next boot, and exits 10. `health` does not run now.
2. Root reads the kernel's boot ID (`/proc/sys/kernel/random/boot_id`, a
   UUID) and writes `in_progress = {phase: "boot", sha, old_sha, started,
   boot_id, staged, question}` →. `started` stays the start of the apply,
   so the GitHub deployment of the step is still found (section 22). In a
   rollback the phase is `boot-rollback`, and `failure` holds the reason
   of the failed apply. The new fields are absent from the file in every
   other phase: an older pullgate refuses unknown fields. If the boot ID
   cannot be read, root saves nothing new: the phase `apply` stays, and
   the next start pauses (fail closed). A saved boot ID that is not a UUID
   (a broken state file) never counts as a reboot: `--after-boot` fails
   with a fix.
3. It closes every other open question ("pullgate waits for the reboot";
   the next run after the boot asks again), so no tap that waits for the
   lock applies once the phase ends. It reports "SHA is staged. The host
   reboots now; pullgate reports after the boot.", with the report lines of `apply` (a rollback has none,
   section 11), and sends what waits for GitHub.
4. It runs `reboot` as root, for at most 2 minutes, with the environment
   of section 11: `PULLGATE_SHA` is the commit that boots (in a rollback,
   the last good one, with `PULLGATE_ROLLBACK=1`). If it fails, the phase
   stays, and a reply says "reboot the host by hand": the staged change is
   the next boot anyway, and a reboot by hand finishes the apply. A
   shutdown may end the command by a signal a moment before it stops
   pullgate, so after a signal root waits 10 seconds before that reply.
5. At each boot, `pullgate-boot@NAME.service` runs `pullgate apply NAME
   --after-boot`. It takes the lock and acts only in the phase `boot` or
   `boot-rollback`, and only when the boot ID differs from the saved one.
   While the instance is paused or off it runs no health, keeps the phase,
   and sends a notice: "the host rebooted, but NAME is paused, so health
   after the boot did not run", with the fix (resume, then `systemctl
   start pullgate-boot@NAME.service`). It does the same when git is
   refused (section 6) and there is a `health`: that is no failed health,
   and a rollback needs git too. Else it exports a fresh
   tree of the staged SHA and runs `health` with `PULLGATE_AFTER_BOOT=1`,
   for at most `boot_timeout` (no `health`: the boot is the check). Then:
   - success: step 3 above ("applied"), or "rolled back" after
     `boot-rollback`. The reply says "Health after the boot passed.";
   - failure: step 4 above, by `on_failure`. A rollback runs `apply` with
     the old tree, which may exit 10 again: phase `boot-rollback`, a second
     reboot, and health after it. A failed health after `boot-rollback`
     makes the instance broken, as a failed rollback does.
6. The same boot ID (no reboot yet): `--after-boot` does nothing.

The unit is `Type=exec`, not `oneshot`: a oneshot unit that
`multi-user.target` wants would hold the boot until it ends, so a
`health` that waits for the end of the boot (`systemctl
is-system-running --wait`) would wait for itself.

**During the phase `boot`**, `pullgate run` and `pullgate apply` do not
treat it as a cut-off. They do nothing else: `run` fetches nothing and
asks nothing (a `/check` gets the reply "pullgate waits for the reboot of
SHA"), and every approval that comes in gets the reply "pullgate waits for
the reboot of SHA" and is dropped. A re-apply after a drift (section 25)
is not asked. When the phase is older than 24 hours, a notice goes out,
and then one more each 24 hours while the phase lasts: "the host has not
rebooted yet", or, when the boot ID is new already, that health after the
boot has not run (the unit is not enabled, or it ran while the instance
was paused). The run unit cannot read the boot ID (`ProcSubset=pid`), so
there the notice says both: "the host has not rebooted yet, or health
after the boot has not run". While the instance is paused or off, `run`
stops before this, so no such notice goes out; `--after-boot` sends its
own notice after the reboot. `pullgate status NAME --resume` in this phase clears it as a
cut-off (section 13): the staged change may still be the next boot, so
check the host first. A `/resume` of a pause that root set says how to
lift only the pause file, so the wait stays.

**Crashes.** A crash or power loss before the save of step 2 is a
cut-off, as below (phase `apply`). A power loss after it is a reboot: the
boot ID is new, and health decides. That is safe, because `apply` exits
10 only after the staged change is in place and checked. A crash during
health after the boot leaves the phase: health runs again at the next
boot, or at `systemctl start pullgate-boot@NAME.service`. A
re-apply after a drift cannot end with a reboot: there, exit 10 is a
failure. The reboot is for the whole host: on a host with more than one
instance, it cuts off an apply of another instance that runs at the same
time, and that instance pauses (a crash, below).

**Changes to the gate.** An approved commit may change the gate itself: the
host config, the units, or the pullgate binary, when the `apply` command
installs them. pullgate reads its config once when a process starts, so a
rollback uses the commands of the process that did the apply. After a
reboot (section 10) a new process starts: health after the boot, and a
rollback from there, use the config as it is after the boot, so an
approved commit that changed the host config changed them too. Put the gate
files of the repo in the `watch` list, so the question warns about them.

## 11. Commands and their environment

Commands are argv lists. The first word must be an absolute path. No shell.
They run with an empty environment plus:

- `PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`
- `PULLGATE_INSTANCE`: the instance name
- `PULLGATE_SHA`: the full SHA of the commit
- `PULLGATE_OLD_SHA`: the applied SHA, empty on the first apply
- `PULLGATE_TREE`: the tree of `PULLGATE_SHA`, read-only
- `PULLGATE_OLD_TREE`: the tree of `PULLGATE_OLD_SHA`, read-only, empty on
  the first apply
- `PULLGATE_CHANGED_FILES`: the path of a read-only file with the paths
  that differ between the two SHAs, each one ended by a NUL byte (all paths
  on the first apply). Read it with `xargs -0`. A file, because a list of
  paths can be too long for the environment and a path can hold a newline.
- `PULLGATE_FAILED_SHA`: the held SHA, if there is one. The host may be
  part way to it, not at `PULLGATE_OLD_SHA`.
- `PULLGATE_ROLLBACK`: `1` during a rollback, else empty.
- `PULLGATE_DRIFT`: `1` for the drift command only (section 25).
- `PULLGATE_REAPPLY`: `1` for `apply` and `health` of the same commit
  again after a drift (section 25); not set otherwise.
- `PULLGATE_AFTER_BOOT`: `1` for `health` after the boot, in an apply that
  ends with a reboot (section 10); not set otherwise. The `reboot` command
  gets `PULLGATE_INSTANCE`, `PULLGATE_SHA` (the commit that boots),
  `PULLGATE_OLD_SHA` and `PULLGATE_ROLLBACK`, and no trees.
- `PULLGATE_INSTANCES_FILE`: only for a manager (section 23): a
  read-only JSON file of root with its view of the host. Only `check`
  and `summary` use it; `apply` and `health` make it again themselves.
- `PULLGATE_CONFIG_FILE`: only for `check` and `summary` of the config
  instance (section 38, switched off in this version): a read-only JSON file of
  root with the config of the host. `PULLGATE_CONFIG_SHA256`: only for its
  `apply`: what the tap is bound to.
- `PULLGATE_REPORT_FILE`: only for `apply`, and not in a rollback. The
  path of an empty file (root's, mode 0600, in the per-process trees
  directory) where `apply` may write short lines for the owner, for
  example "skipped step x on purpose". After `apply` (also when it
  failed), root reads the file: only a regular file, never a link
  (`O_NOFOLLOW`), at most 64 KiB. Its first 10 lines are added to the
  `applied` or `failed` message under "Report of apply:", each cleaned and
  shown as code (section 12), at most 1500 characters in all; a last line
  says how many lines were left out. A missing or empty file adds
  nothing. `health` does not get the file.
- `PULLGATE_SUMMARY_FILE`: only for `apply`, and not in a rollback. The
  path of an empty file, made and read like the report file, where
  `apply` may write a short summary of what it did ("The summary of an
  apply", below). The `summary` command does not get it: that one makes
  the text of the question.

**In a rollback**, `PULLGATE_SHA` and `PULLGATE_TREE` are the last good SHA
and its tree; `PULLGATE_OLD_SHA` and `PULLGATE_OLD_TREE` are the SHA that
just failed and its tree; `PULLGATE_CHANGED_FILES` lists the paths that
differ between them. So `apply` must be safe to run again on an older tree.

**The summary of an apply** (code6x/pullgate#153). The report file is
free text for the owner. The summary is a small, fixed form, so that it
can be shown to more readers. `apply` writes one JSON object to
`PULLGATE_SUMMARY_FILE`, into the file that is there (not a new file with
a rename):

```json
{"version": 1, "ok": 12, "changed": 2, "failed": 1, "skipped": 4,
 "changed_steps": ["web : install the config"], "failed_steps": ["db : start"]}
```

- `version` (1) and the four counts are required; a count is a whole
  number from 0 to 1000000. The two lists are optional: at most 20 names
  each, and none when the count is 0.
- A name is one line of 1 to 100 characters of plain text, with no control
  or invisible character. Root does not repair a name: a wrong one makes
  the whole summary bad.
- The file is at most 4 KiB. There is no key for a reason, a value, a diff
  or the text of an error, and an unknown key makes the summary bad.
- **The recipe writes only what every reader may see.** Root checks the
  form; it cannot know that a name holds a secret. A name must be text that
  the recipe or the repo chose, never output of a program.

After `apply` (also when it failed), and before `health`, root reads the
file with the checks of the report file and writes a good summary to
`/var/lib/pullgate/NAME/apply-summary.json`, with the SHA, the time and the
deployment of the apply (section 28). The record of the apply before is
removed when a new apply starts. A summary that is too large, broken or
not the file of root is dropped with one log line, which never holds text
of the file. An empty or missing file is no summary, and no log line. **A
summary never changes the result of the apply**, and nothing that pullgate
decides reads it. A rollback gives no summary: the record stays that of
the failed apply.

Who sees it: the `applied`, `failed` or "staged" message has the counts
and, of each list, the first names (at most 5, and at most about 500
characters), each as code (section 12), before the report lines. After a
reboot (section 10), only the "staged" message had them. A message that would be too long (section
12) keeps the counts without the names. `pullgate
status NAME` shows the counts and every name; `/status` only the counts
(section 13). With `summary = true` in a `[[sink]]` (off by default), the
events of that sink have it too, for example for GitHub, where everyone
who can read the repo reads it (sections 22 and 28).

Their working directory is `PULLGATE_TREE`. Their umask is 022. Each has a timeout
(`check_timeout`, `apply_timeout`); on timeout the whole process group is
killed and the command counts as failed. pullgate keeps at most 64 KiB of
their output. The output of `apply` and `health` goes to the journal; the
report shows only the exit status. `check` exits 0 to pass, 3 for
"nothing to apply on this host" (section 7, step 7), and anything else to
fail. `apply` exits 10 for "staged; a reboot finishes it", only with
`[commands] reboot` (section 10); without it, 10 is a failure. The output of `check` (its last lines)
and of `summary` goes into Telegram messages, after the cleaning of
section 12.

**check and summary (rule 3)** run as `check_user`, with its own group and no
other groups. When pullgate runs as root, `check_user` must not be root (uid
or gid 0), and must not be the listener user or share its group, because a
check that is taken over could then write approvals: pullgate refuses such a
config. When pullgate does not run as root (tests, a trial), it cannot change
user, so `check_user` must be the user that runs it. pullgate takes only an ID
up to 4294967294, for the check user, the listener user and the users of
plugins: the kernel cuts a bigger number to 32 bits, so 4294967296 would be 0,
root, and 4294967295 is no ID. A process of `check_user` could leave its
process group and live on. So after each `check` and `summary`, root runs
`kill -KILL -1` as `check_user`, which stops every process of that user; and
when the run unit ends, systemd stops everything left in its cgroup. Use one
`check_user` per instance. The run unit's sandbox (read-only system, private
`/tmp`, no new privileges) also applies to them.

**The systemd sandbox (`check_sandbox = "systemd"`, code6x/pullgate#86).**
The default sandbox above leaves `check_user` the whole file system to
read (what others may read), the network, and the limits of the run unit
only. With `check_sandbox = "systemd"`, root starts each `check` and each
`summary` in its own transient unit, with `systemd-run --wait --pipe
--quiet --collect --service-type=exec`, named
`pullgate-check-NAME-RANDOM.service`. The unit runs under systemd itself,
outside the run unit, so the run unit stays as strict as it is: a
bubblewrap, gVisor or microVM sandbox would need namespaces, `mount` or
`/dev/kvm`, which the run unit does not give its children. The unit has:

- `User=` and `Group=` the numeric ids of `check_user`. systemd gives a
  service the supplementary groups of its user, so root refuses to start
  the unit when `check_user` is in another group than its own
  (`/etc/group`), and the unit itself checks the groups that its process
  really has (`/proc/self/status`, also groups from NSS) before it runs
  the command: another group ends it with status 216, a failed start.
- The trees and the list of changed files bound read-only
  (`BindReadOnlyPaths=`) to `/run/pullgate-check/new`, `/old`, `/changed`
  and, for a manager, `/instances.json`. The environment names these paths.
  The working directory is `/run/pullgate-check/new`.
- `InaccessiblePaths=` for `/etc/pullgate`, `/var/lib/pullgate`,
  `/var/spool/pullgate`, `/var/lib/pullgate-listener`, and the config,
  state and spool folders that pullgate was started with. The settings of
  the recipes (`/etc/pullgate-recipes/NAME/`) stay readable.
- Every setting of `pullgate-run@.service` that applies to a process of
  `check_user`, with the same value (`ProtectSystem=strict`, `ProtectHome=`,
  `PrivateTmp=`, `PrivateDevices=`, the `Protect…` settings,
  `ProtectProc=invisible`, `ProcSubset=pid`, `RestrictNamespaces=`,
  `RestrictSUIDSGID=`, `MemoryDenyWriteExecute=`, `LockPersonality=`,
  `NoNewPrivileges=`, the system call filter, `UMask=0077`), and an empty
  `CapabilityBoundingSet=` and `AmbientCapabilities=`. A test
  (`TestUnitSandboxIsNeverWeaker`) reads the run unit and compares, so the
  strong sandbox is never weaker in any setting.
- `PrivateNetwork=yes`, `IPAddressDeny=any`,
  `RestrictAddressFamilies=AF_UNIX` and an empty, read-only `/run`
  (`TemporaryFileSystem=/run:ro`, so the sockets of systemd-resolved,
  D-Bus or nscd cannot send a DNS query out), unless
  `check_network = true`; then `AF_UNIX AF_INET AF_INET6`, as in the run
  unit, and `/run` as it is.
- `PrivateIPC=yes`, `MemoryMax=` from `check_memory`, `MemorySwapMax=0`,
  `TasksMax=` from `check_tasks`, `RuntimeMaxSec=` from `check_timeout`,
  `KillMode=control-group`.
- The environment of this section (through `env -i`), and `UnsetEnvironment=`
  for what systemd itself gives a service (`HOME`, `USER`, `LOGNAME`,
  `SHELL`, `INVOCATION_ID`, …), so nothing of systemd's
  `DefaultEnvironment=` comes in.
- systemd expands `$` in the arguments of a unit, so an argument of
  `check` or `summary` with a `$` is a config error with
  `check_sandbox = "systemd"`: it would mean something else than in the
  default sandbox.

The command line of the unit is `/usr/bin/env -i` with only the
variables of this section and `PATH`, then a short `/bin/sh -c` wrapper,
then the command. So the wrapper and the command get nothing of systemd's
own environment; only the wrapper shell adds `PWD` (and `SHLVL` and `_`
when `/bin/sh` is bash), as any `#!/bin/sh` check does for itself. The wrapper first traps `SIGHUP`, `SIGINT`, `SIGTERM`
and `SIGPIPE` (see below) and writes a start line, which root takes out
of the output; output without it means that the unit did not start, and
the check fails with the fixed reason. Then it checks the groups of its
process (above), and that the kernel set `memory.max`, `memory.swap.max`
(0) and `pids.max` of the unit's cgroup to `check_memory`, no swap and
`check_tasks` (cgroup v2; a host where systemd could not set them fails,
status 219). Then it runs the command with its stderr in its stdout.
Root reads that pipe with the cap of 64 KiB. The stderr of
`systemd-run` is then only what `systemd-run` says itself; it
goes to the journal, never into a message. Before the start, root checks
that the program is an ELF file or starts with `#!`: the shell would run
any other file (an empty or cut file) as a shell script, where the default
sandbox fails. A stop of the unit (`RuntimeMaxSec=`, a kill) is `SIGKILL`
(`KillSignal=SIGKILL`), because systemd counts a command that `SIGTERM`
ends as a success. The exit status is the status of the command
(`systemd-run --wait`): 0 passes, 3 is "nothing to apply on this host",
anything else fails, and so does a command that ran until
`check_timeout`, whatever its status. When the unit does not start
(`systemd-run` is missing or fails with a message, or the status is one of
systemd's own start errors, 200 to 243), the check fails with a fixed
reason ("the sandbox did not start: …"), and a summary shows that reason.
The cause goes to the journal only. The same holds when root does not
start the unit: a `check_user` in other groups, a program that is not an
ELF file or a `#!/…` script, a program in a folder that the unit hides
(pullgate's folders, and `/run` without the network; also through a
symlink), or a path for the unit with a space, a quote, a backslash,
`%`, `$` or a `:` (systemd would read it in another way). A program path with `=` is a config error (`env` would read it as a
variable). The wrapper runs the command as its child, not with `exec`, and
turns `SIGHUP`, `SIGINT`, `SIGTERM` and `SIGPIPE` to itself into exit 1
(the trap is its first command):
systemd counts a main process that one of these ends as a success, so a
check could otherwise pass by a `kill -TERM` of its own parent. A command
that a signal ends gives 128+N. *Left:* `sh` and `env` use `execvp`, which runs a
file that the kernel refuses (`ENOEXEC`) with `/bin/sh`; root checks the
first bytes of the program (ELF or `#!/…`), and the program is root's own
file from the config, so only a broken program of the owner gets there. `doctor` asks the
running manager for its version (`systemctl show --property=Version`),
not the `systemd-run` program.
Before the unit starts and after it ends, root runs `kill -KILL -1` as
`check_user`, so a unit that a killed pullgate left cannot touch the next
command. If pullgate is stopped during a command, it kills the unit
(`systemctl kill --signal=KILL`).

The four keys are a config error on Windows, and `check_network`,
`check_memory` and `check_tasks` are a config error without
`check_sandbox = "systemd"`. `check_memory` is from `32M` to `64G`, in `M`, `G` or `T` (powers of
1024; the default is `1G`), so it is a whole number of pages;
`check_tasks` is from 8 to 65536 (the default is 256). `PrivateIPC=`
came in systemd 248, the newest of the settings, so `pullgate doctor`
shows a problem for an older systemd. (The shipped units need systemd 239:
section 18.) `doctor` and `/doctor` show one line
for the sandbox: `ok check sandbox: systemd (no network, 1G, 256 tasks)`,
or `note check sandbox: default (…)`. With `"systemd"`, doctor also shows a
problem when `check_user` is in another group than its own, or when the
program of `check` or `summary` is in one of the folders that the unit
cannot see. A recipe template may set these keys
(section 20): they only make the sandbox stronger, or say that the
recipe's `check` needs the network, which the default sandbox has anyway.
When the config that is there has `check_sandbox = "systemd"`, a rewrite
from a recipe keeps the owner's four keys.

## 12. The message

The question is HTML (`parse_mode = HTML`), with link previews off:

```
pullgate on <b>HOST</b>, instance <b>NAME</b>
⚠ The instance is broken: an apply failed and pullgate could not roll it
  back. The host may be in a half state. This commit is a fix forward.
Reason: <code>reason</code>                (both only when broken, section 10)
⚠ The last apply (SHA) failed.            (only when a SHA is held)
⚠ This commit is not a descendant of …     (only with allow_older)
⚠ The summary command failed, so its warnings are missing: <code>reason</code>
⚠ The summary output was cut at 64 KiB; warnings may be missing.
⚠ [watch] in the host config is wrong: …   (section 5)
Apply this commit?
<code>SHORT SHA</code>
First apply: there is no applied commit yet. All N files are listed.
or: Since <code>SHORT APPLIED SHA</code>:
⚠ Watched path changed: <code>path</code>
⚠ <code>text of a WARN: line of the summary</code>
⚠ N more warnings from the summary          (only with more than 10)
⚠ Symlink out of the tree: <code>path</code> → <code>target</code>
⚠ Submodule skipped: <code>path</code>

Commits (N):
• <code>subject</code>
Changed files (N):
• <code>path</code>
Summary:
<pre>output of the summary command</pre>
Full: <code>FULL SHA</code>
```

**SHAs.** Every message shows a SHA as its first 12 characters, in
`<code>`. The question, as it is sent, shows the full SHA once, on its last line
("Full:"), so it can be copied and compared. That line stays after a cut.
(After a tap, the listener adds its note below it.) Logs,
the state and `pullgate status` keep the full SHA. Root applies the full
SHA from its own state, never a SHA from the text.

**pullgate's own commands are only shown as code.** A text of pullgate names
`/check`, `/pause`, `/resume`, `/ask_again`, `/reboot`, `/update` and `/add`
only inside `<code>`: else it is a link, and one tap on an old message sends
it. A test reads the texts of the code for this.

**Text from the repo is only shown as code.** Text from the repo, the
commit, or a command that ran on it (paths, subjects, symlink targets,
submodule paths, the output of `summary` and `check`, and errors that may
hold any of them) is put into a message only by `message.Code` (one line in
`<code>`), `message.Reason` (the reason of an error, also in `<code>`) or
`message.Output` (lines in `<pre>`). Telegram makes no link,
mention, hashtag or bot command of text inside `<code>` or `<pre>`, so a
file named `README.md` or `login.example.com` stays plain text. The escape
function is not exported, so other code cannot put repo text into a message
another way; a test also checks the gate code for its own HTML. Before that,
the text is cleaned: control and invisible characters (also right-to-left
marks, and all that Unicode calls "default ignorable") become `?` (newlines
stay only in the summary output), each line is
cut to 200 characters, and then it is HTML-escaped. The reason of an error
(`message.Reason`) is cleaned and escaped the same way, but cut in its
middle, because its end says why it failed or how to fix it: to 300
characters (800 for the broken state, which has two errors), and to at most
1000 after the escape. At most 50 commit subjects are read. Every message and every edit is sent with link previews
off.

**Warnings from the summary.** The `[watch]` list catches changed paths;
only the owner's `summary` can find other risky changes, because it reads
the tree. A line of the `summary` output that starts with `WARN: ` (exactly
these 6 characters, at the start of the line) is taken out of the `<pre>`
block and shown in the head, after the watched-path warnings, as
`⚠ <code>text</code>`: the text after the prefix, cleaned and cut to 200
characters like any repo text. A CRLF line end is not part of the text,
and a `WARN: ` line with no text is dropped. At most 10 such lines are shown; more give
one line "⚠ N more warnings from the summary". A summary with only `WARN: `
lines has no "Summary:" block. When `summary` failed, its output is not
used, so no warning comes from it; the head says "⚠ The summary command
failed, so its warnings are missing", with the reason. pullgate keeps the
first 64 KiB of the output; when there was more, the head says "⚠ The
summary output was cut at 64 KiB; warnings may be missing." Both lines are
fixed lines of the head: no number of files, subjects or warnings pushes
them out. A summary should print its `WARN: ` lines first, and the most
important one at the top: at most 10 are shown, in the order of the
output, so many harmless ones would push a bad one out. Join the lines of
one kind when there are more. With
`summary_required = true` no question is sent at all for a failed summary
or a cut output (section 7). A summary without `WARN: ` lines gives
the same message as before.

The message must fit one Telegram message (4096 characters). pullgate cuts
it to 3800 characters, counted on the escaped text in UTF-16 units: the head
(host, instance, SHA, the warnings) always stays, and when lines are left
out the last line says how many ("… 120 more lines left out"). The cut is on
whole lines, so it never splits an HTML tag or entity. The `<pre>` block is
closed after a cut. The body is cut from its end: first the rest of the
summary, then the file list, then the commits. The "Full:" line stays last.
When the head alone is too long, the path warnings (watched paths,
symlinks, submodules) are cut first and counted ("⚠ … and N more
warnings"); the summary warnings stay. Each summary warning line is at most
220 characters after the escape (200 plain characters fit), so 10 of them
take at most about 2250 and the watched paths keep room. Only when the fixed
head lines and the summary warnings alone do not fit (a very long broken
reason) are the last summary warnings counted in the "more warnings from
the summary" line, so that the message still fits.

## 13. Modes, limits, status

- `ask` (the default): as above.
- `auto`: no question. `pullgate run` records the question in its state and
  writes its code to `/var/lib/pullgate/NAME/auto-approval` (root-owned,
  0600). The path unit starts `pullgate apply`, which handles it like an
  approval from the inbox, then removes it, and reports. The apply needs
  the same checks (code, time, forward only), and on Linux the mode must
  still be `auto`. For development hosts.
  **A host with no bot** (Linux). A plain `auto` instance asks nothing, so it
  works with no `listener.toml`: `run` and `apply` go on with no approvers,
  and every decision and command of a channel is refused. A host whose
  `listener.toml` only went away has a bot, and its owner must not lose the
  brake and the messages. So this holds only when none of these is there:
  `listener.toml`, `bot-token` next to it, the state folder of the listener
  (`/var/lib/pullgate-listener`), and the record of `bootstrap`
  (`/var/lib/pullgate/bootstrap-owned.json`). Else `run` and `apply` stop
  (exit 78), also for a file that is broken, not safe or a link. Root looks
  again under the lock: a start that found no bot, and finds one of them
  there, is busy.
  *What still needs `listener.toml`:* an instance with `mode = "ask"`,
  `approvers`, `approval_level = "signed"`, `[config]`, `[instances]`,
  `[promotion]`, `[[sink]]`, `[github]` or `[drift] reapply = "ask"` (exit 78
  without it); `/update`, `/reboot`, `/add`, `pullgate host-check` and
  `pullgate status --host`; and every plugin that is not in the binary. The
  user of `[listener] user` must exist.
  *What is different.* No message is written to the outbox, as nobody would
  read it: its text goes to the journal, also the output of a failed check,
  and the drift text on each drift run. Everyone who may read the journal
  reads it. Nobody can pause from a chat: use `pullgate status NAME --pause`.
  In the broken state (section 10) a fix forward always needs a tap, so there
  it waits until root looks at the host and runs `pullgate status NAME
  --resume`. `mode = "off"` works with no file too.
  **An instance that is not in `instances`** of a good `listener.toml`
  (Linux). The host has a bot, but no channel serves this instance. It is as on
  a host with no bot: `run` and `apply` go on with no approvers, every decision
  and command of a channel is refused, the messages go to the journal, and a
  fix forward waits for root. What waits in its outbox is removed (section 8).
  With `mode = "ask"` nobody can answer: each `run` stops with an error, before
  the fetch, and `apply` finds no question. The error names the two ways out:
  add the instance to the list, or set `mode = "off"`. What
  `listener.toml` says is still checked: with `approvers` that name nobody,
  `run` and `apply` stop (exit 78). On macOS and Windows the agent runs only the
  instances in the list, so there nothing writes such messages.
  **`/check` on an `auto` instance** starts the run as the timer does, so a
  new commit is applied at once, without a tap. This is a choice: an auto
  instance applies every new commit within one timer period anyway, so
  `/check` only makes it sooner. It cannot apply a commit that the timer
  would not apply. The reply says "it is applied now, without a tap". Who
  does not want this keeps the instance in `ask` mode.
  **With `[commands] reboot`** (section 10), an `auto` instance reboots
  the host for a push with no tap. `pullgate doctor` prints a note for it.
- `off`: `pullgate run` and `pullgate apply` do nothing. `pullgate
  deliver` still hands the events that wait to the sinks (section 28),
  also when the instance is paused.

`pullgate status NAME` prints the mode, the applied SHA, the last tip (with
`[repo] dir`: `dir:`, `acted on:` and, when it differs, `branch tip:`, the
tip that does not change the folder; section 7), the open question,
the held SHA, the mark of the last tip (`nothing` reads "nothing (the check
found nothing to apply on this host)"), "settling until …" while the tip
waits for `settle`, the broken state ("broken since …, last error …"), the
pause file and an apply in progress, the line `drift:` (section 25), and
the line `decision:` with the last decision that root took: the action,
the SHA, the name of the approver and the channel ("mode auto" for a
decision of `mode = "auto"`), and the time. Root keeps it in its own
file, `decision.json` next to `state.json` (an older pullgate refuses
unknown fields of `state.json`, so a downgrade still reads the state),
with the approver's name from `listener.toml`, never an ID of a
channel. It is only a record: root writes it after the state, logs an
error to write it and goes on; a record that cannot be read is shown on
the line, and names nobody in a reply or an event.
After an apply that wrote a good summary (section 11), the line `summary:`
has its counts, its commit and its time. On the host, `pullgate status`
then also prints each name (`failed step:`, `changed step:`); `/status`
does not, because its message keeps only the last lines.
In the phase `boot` or `boot-rollback` (section 10), the line `in
progress:` says "waiting for the reboot since TIME (staged SHA)", or,
after the boot, "booted; health after the boot runs, or has not run
yet". `/status` comes from `pullgate-run@NAME.service`, which cannot read
the boot ID (`ProcSubset=pid`), so it says "waiting for the reboot, or for
health after the boot, since TIME (staged SHA)", and so does the daily
notice from a run.
With `[[sink]]` (or an old `[github]` block) it also shows one `sink:`
line for each sink: the events that wait, the last OK, the last error
(for sink-github, the HTTP code and a fixed reason), the dropped and the
lost ones (section 28). The last error of a retry that later passed is
not shown after the OK; the reason of a dropped or rejected event stays,
with its time. With `[promotion]` it has one line `promotion:`
with what the last run found (section 26). Flags:

- `--ask-again`: clear the marks of the last fetched tip (expired, skipped,
  check failed, nothing, refused, failed, held), so the next run asks again. If a
  question for the tip is open (for example its message was lost), root
  removes it from its state, then asks the listener to close its message.
  The next run asks again with a new question ID and a new code. An
  approval for the old code finds no question and does nothing, even one
  that the listener wrote before the close;
- `--pause`: write the pause file;
- `--resume`: remove the pause file, clear an apply in progress, and end
  the broken state (section 10). Run it only after you checked the host.
  An apply in progress that it clears sends the event `cut_off`; on
  GitHub it is the status "cut off" (section 22).

The listener (`pullgate listen --config /etc/pullgate/listener.toml`):

```toml
instances = ["config-repo", "playbooks"]
spool_dir = "/var/spool/pullgate"        # default
state_file = "/var/lib/pullgate-listener/state.json"
approval_level = "chat"                  # default; the floor of every instance

[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
secret_file = "/etc/pullgate/bot-token"  # or $CREDENTIALS_DIRECTORY/bot-token
[channel.settings]
chat_id = 123456789                      # the chat (the private chat with the owner)
api_url = "https://api.telegram.org"     # only tests change it

[[approver]]
name = "owner"
channel = "telegram"
id = "123456789"                         # the Telegram user ID, as a string
update = true                            # may send /update and approve an update
reboot = true                            # may send /reboot and tap Reboot now (section 33)
```

The old keys `token_file`, `owner_id`, `chat_id` and `api_url` at the top
still work (section 30, "The move from today's Telegram code"); they mean
the channel `telegram` and the approver `owner` with `update = true` and
`reboot = true`.

Several instances share one listener when they share one bot: two
`getUpdates` loops on one token conflict.

All processes log with `log/slog` to stderr; the units set
`SyslogIdentifier=pullgate`, so each step is in the journal. The bot token,
the deploy key and the code never appear in a log line or an error. An owner
may paste a secret into a config by mistake: an error for `token_file`,
`secret_file`, `deploy_key` or `known_hosts` that is no full path never shows the value,
nor does the error for a `[repo] url` that is not allowed (also an ssh URL
with a password), and an error of the TOML decoder shows the line and the
key name, not a quoted value or a long number. pullgate cannot see that a
text that starts with `/` is a secret.

## 14. Tests

Each rule and each limit has a test. The tests use a fake Telegram server
(`net/http/httptest`) and a local bare git repo as the remote. They need
`git`. On CI, a missing `git` is a failure, not a skip.

The end-to-end test (`test/e2e`, build tag `e2e`) builds the binary, makes a
bare repo with two commits, runs `pullgate run`, the listener against the
fake Telegram server, a tap, `pullgate apply`, and checks that the second
commit was applied. Then it sends `/check` and checks the request, the run
and the reply "No new commit". Another test moves a host from Telegram to a
channel that is not Telegram, with changes only in the config folder, and
checks the question, a refused choice, the apply and the report there; and
that a plugin that is not in the catalog, has another type or another
SHA-256 does not start, and that root then asks and applies nothing.

`test/git/oldest.sh` (CI job `oldest-git`) runs the tests of
`internal/gitx` with the oldest git that the README names (section 6): git
2.32.7, in an Alpine container that is pinned by its digest. The script
fails when the container has another version, when a test is skipped, and
when `MinVersion` in the code is not the version that it tests.

The tests of `install.sh` (`install_linux_test.go`, at the root) run the
script with `/bin/sh` against a fake release: a fake `curl`, `uname`, `gh`
and `pullgate`. They never use the network. They show that the script
installs nothing when a check fails (section 16), and that it installs when
all checks pass. CI also runs a pinned ShellCheck on the script.

`test/units/first-run.sh` runs on CI as root, on the throwaway runner. It
installs the binary and the units of `contrib/systemd/` as the README
says, with no drop-in. It runs the first `pullgate run` under the real
`pullgate-run@.service`, checks the owners and modes of section 4, then
runs `pullgate listen` under the real `pullgate-listen.service` against a
fake Telegram on `127.0.0.1`, and checks that the listener sent the
question and removed it from the outbox. At the end it runs
`systemctl enable` on the four units of the README (a list in the
script), and checks that each is `enabled`. It also follows the README's
update from 0.1.0 for the listener: the old unit with `add-wants`, then the
new unit and `reenable`. So a unit setting that breaks a run or the listener, or a unit
that cannot be enabled, fails CI. Without root, CI also runs
`systemd-analyze verify` on every unit, and `test/units/install-sections.sh`
checks that each unit the README tells you to enable has an `[Install]`
section with `WantedBy=`.

`internal/selfupdate` tests `pullgate update` with the real built-in
`install.sh` against a fake release (a fake `curl`, `gh` and `uname`, and
fake binaries): the question, the install, a wrong SHA-256, a failed
attestation, a wrong version (each before the question and on Apply), a
tarball that changed after the question, an older version, a newer release
while a question is open, Skip, an expired question, a listener that does
not start (rollback), a crash at each step, the daily notice (once, again
each day for a security release, off with `check = false`), and the unit
update (a changed unit, a new unit, a masked unit, a disabled unit, a
drop-in).

`test/units/full-loop.sh` (CI job `install-loop`, on each pull request
and on `main`) runs twice on separate throwaway runners:

1. The source-build run installs 900.0.0, built from the commit under
   test, using the README's marked `install-test:binary` block.
   `test/units/readme-block.sh --check` requires the marked `binary` and
   `doctor` blocks and rejects install commands in unmarked blocks.
   The other run starts at the latest stable published release,
   installed and verified by that tag's own `install.sh --version X.Y.Z`.
   After bootstrap, it compares the units with that tag's
   `contrib/systemd/` (`--start-units`), as the checkout holds the units
   of the build under test.
2. A local bare repo is the remote. A fake Telegram on `127.0.0.1`
   (`test/units/faketg.py --tap`) records each message and taps Apply on
   each question as the owner. The instance is a recipe, on a fake
   release server on `127.0.0.1` with a fake gh: `pullgate bootstrap
   --recipe` sets it all up, with no setup block before it and no
   `systemctl enable` after it (section 20).
3. A good commit: `pullgate run` under `pullgate-run@.service` asks (with
   `check` and `summary` as the check user), the listener (user
   `pullgate`) sends the question and writes the approval,
   `pullgate-apply@.service` applies it, and `pullgate status` shows it as
   applied.
   Then a commit moves the recipe to a new version: the recipe's `apply`
   runs `pullgate recipe fetch` and `pullgate recipe use` (section 21),
   and `pullgate status` shows the new version.
4. It restarts the listener and checks that it polls again.
5. A commit whose apply fails: the rollback runs, and its notice reaches
   the fake Telegram.
6. Both CI runs publish the build under test as 900.0.1 on a fake GitHub.
   A fake `/usr/bin/curl` serves local files, and `[updates] gh` points
   to a fake gh because the build under test has no attestation. The
   test edits a unit, adds a drop-in and sends `/update` on fake
   Telegram. The fake taps Apply. The running version uses its built-in
   `install.sh` to install 900.0.1. The test compares the installed
   binary and units with the build under test, checks that the drop-in
   stays in place, and waits for the restarted listener's report.
7. Each unit that bootstrap enables is `enabled` and `active`. The
   README's `doctor` block runs and all checks pass.

After each loop, the outbox must be empty and the listener must have
logged no error and no warning. So a message that root writes and the
listener cannot read fails the job.

The workflow **Install a release** (`install-release.yml`) runs the same
script against a published release: it installs the release with the
tag's own `install.sh --version X.Y.Z`, then runs
`full-loop.sh --installed X.Y.Z` with the README and units of the tag.
The Release workflow calls it after it publishes; it also runs on
`release: published` and by hand.

## 15. Updates of pullgate itself (`/update`)

This section is about Linux; the sections "Windows" and "macOS", each under
"`/update`", say what is different there.

The owner updates pullgate from Telegram. It is the same gate as for a
commit: one question that names one exact release, and a tap. What it
trusts: THREAT-MODEL.md, T20.

**The parts.** `pullgate update` runs as root, from
`pullgate-update.service`. Two units start it: `pullgate-update.timer`
(once a day) and `pullgate-update.path` (the check request or an approval
of the updates). It reads `/etc/pullgate/listener.toml` (it needs no
token), and uses its own state and spool, named `_update`
(`/var/lib/pullgate/_update/`, `/var/spool/pullgate/_update/`). An instance
name cannot start with `_`, so no instance can use them. The binary carries
two things of its own version: a copy of `install.sh` (section 16), and the
units of `contrib/systemd/` (`pullgate units` prints them as JSON, with the
list of units that the README enables).

**The listener** handles `/update` as `/check`: only exactly `/update`,
from an approver with `update = true` (the old form: `owner_id`), in
`chat_id`, not edited. It writes the check request
`_update/check/request` with the command `update` and the approver's ID
(nothing else from the message), at most one in 10 seconds, and replies
"Looking for a new release of pullgate…". Root takes the request only
from an approver with `update = true`; it removes and logs any other. A tap on an update question writes an approval to
`_update/inbox`, as for an instance (section 9). It sends what root puts
in `_update/outbox`. When any instance on the host (or the floor of
`listener.toml`) is at the level `signed`, the update question needs a
passkey signature over its update record (section 30), and a tap is
refused.

**Looking for a release.** Root asks the release source
`code6x.pullgate/source-github` (section 31, in this process) for the
newest release of `code6x/pullgate` (`resolve` with `latest`). When it
is not newer than this pullgate, it is up to date, and nothing is
downloaded. Else root gets three files with `fetch`: the tarball
`pullgate_X.Y.Z_linux_ARCH.tar.gz`, `SHA256SUMS`, and the bundle (the
evidence that the source names for the tarball, else
`pullgate_X.Y.Z.sigstore.json`), into a new folder of root,
`/var/lib/pullgate/_update/tmp/release` (0700), under the names that
`install.sh` uses. An error here (the release or a file is missing, no
answer) counts as "no answer from GitHub" below. Here source-github uses
the proxy of `https_proxy` (else `all_proxy`) and `no_proxy`, as curl in
`install.sh` did (a host name in `no_proxy` also matches its subdomains),
so a host that reaches GitHub only through a proxy can still update
(TLS, the SHA-256 and the attestation protect what comes through it).
`verify-release` gives gh the same proxy (`https_proxy`, `http_proxy` and
`no_proxy`, with the values that curl would pick; `all_proxy` becomes
`https_proxy` and `http_proxy`, because gh does not know it) and no other
variable of its environment: gh gets the trusted root of Sigstore online.
source-github and `verify-release` refuse a value that is not a plain
proxy URL, or that curl in `install.sh` would refuse and print, or skip
(a part of the login could end up in the host or in an error), with an error
that names the variable and does not show the value. The login of the
proxy is removed from the errors of gh, and source-github shows only the
status of a proxy that refuses, never its text. Recipe fetches give gh no proxy
(section 19).
These steps have 8 minutes and `install.sh` then 12: together the 20
minutes that `install.sh` had for its downloads before. Without
`[updates] gh`, `install.sh` picks the gh as in section 16, step 10: the
host's `/usr/bin/gh` when only root can change it and it is 2.93.0 or
newer, else the copy of the pinned gh that it keeps (step 10b), else
it downloads the pinned gh in these 12 minutes and keeps it. So a host
with no good `/usr/bin/gh` downloads gh once, not on every check; on a
slow link, set `[updates] gh`. `[updates] gh` is
passed as `--gh`, as before. `pullgate doctor` shows which gh `/update`
will use (section 18). Then root runs the
built-in `install.sh --check-only --from-dir
/var/lib/pullgate/_update/tmp/release --version X.Y.Z
--verify-with-installed` with `TMPDIR=/var/lib/pullgate/_update/tmp`,
and removes the folder after it. The script downloads no release file
(only the pinned gh, when `[updates] gh` is not set, the host has no
good `/usr/bin/gh` and no good kept copy); it does
the checks of section 16 on these files (the SHA-256 and the
attestation; it does not run the new binary before the tap), installs
nothing, and
prints lines that start with `@pullgate ` for root: `version X.Y.Z
security|normal`, `up-to-date X.Y.Z`, `fetched X.Y.Z`, `checked X.Y.Z
SHA256 security|normal`, `attestation-failed X.Y.Z`, and `notes X.Y.Z`
(below). Root itself checks
again that the version is newer than its own. `install.sh` prints
`fetched` after it took the files from the folder and has gh: a failure
before that line (a folder or file that is not safe, no gh) counts as
"no answer from GitHub" too, and one after it as a failed check. When
the binary on disk is newer than the release found (installed by hand
meanwhile), `install.sh --check-only --from-dir` says `up-to-date`.

**The notes, from the signed tarball** (code6x/pullgate#70). Each tarball
holds `CHANGELOG.md` of the tag, so it is covered by `SHA256SUMS` and the
attestation like the binary. Root passes `--notes-out
/var/lib/pullgate/_update/tmp/notes.md`. `install.sh` removes that file
first, and writes it only after every check passed: `CHANGELOG.md` of the
checked tarball, if it is a regular file of at most 256 KiB (else no notes,
never a failed check), then prints `notes X.Y.Z`. Root reads the file
(no symlink, a regular file, at most 256 KiB, UTF-8) only after that line,
and removes it after each look. It takes the sections of the versions newer
than the installed one, up to the new one (for 0.4.0 → 0.6.0: 0.5.0 and
0.6.0). It shows only `⚠ BREAKING CHANGES`, `Features`, `Bug Fixes` and
`Security`: a version line, the heading, one line per entry, with its text and the pull request
(`#67`); links, commit ids and the `, closes …` part are removed, and an
entry is cut at 200 characters. Control and invisible characters
become `?` (section 12), and all of it is HTML-escaped. At most 12 lines
and 1200 characters under the title line "What changed", then "… and N
more"; a version line or a heading is never shown without an entry. When the file has no
section for the new version, there are no notes. The text of the release
on GitHub (its body) is never shown: it is not signed and can change after
the release.

**A security release.** When there are notes, a release is a security
release when a version in that range has the section `### Security`
(release-please makes it from `security:` pull requests,
docs/releasing.md). The release body never counts: the release source
does not give it, and it is not signed. Without notes (an older
release, or no `CHANGELOG.md`), a release is not a security release.
Then:

- **Up to date**: nothing. For `/update`, a notice says so.
- **A newer release that passed every check**: for `/update`, root asks.
  From the timer, it sends one notice per release: the version, the notes
  (after "Installed: …"), the link to the release notes and "send /update
  to install it". A security
  release says so on the first line, and its notice comes again each day
  (23 hours) until it is installed. The notice has one button, "Update…"
  (below), and needs no tap. `[updates] check = false` in `listener.toml`
  stops the daily look and its notices; `/update` still works.
- **A release that failed a check** (after its files were downloaded):
  one warning notice per release ("failed a check, so it is not
  offered"), with the reason from `install.sh`. It never gets a question
  or the "/update to install it" hint, and has no button. When the check
  of the attestation failed (`attestation-failed`), the notice says that it
  can be a network error of this host or a release that is not genuine: gh
  needs the network for it, and its errors have no stable form. For
  `/update`, the warning comes each time.
- **No answer from GitHub** (before the download): a log line; for
  `/update`, a notice. **A proxy setting that is not a proxy URL**: a
  notice that names the variable, for each `/update`, and also from the
  timer, at most once in 23 hours: until it is fixed, no notice of a
  security release can come. A build from the source (`pullgate dev`) does
  nothing and says so: it cannot know which release is newer.

At most one `/update` per minute is acted on (`check_at` in root's state).

**The button "Update…"** (code6x/pullgate#307) is on the notice of a newer
release that passed every check, and on no other notice. A tap is a
request, not an approval. It does what `/update` of the same person does,
through the same code: the listener writes the same request file (section
9), so root cannot tell the two apart. Root then checks the approver, keeps
its limit of one per minute, looks for the **newest** release, checks it,
and asks the question below. The button names no version. So a tap on an old
notice does no harm: root asks about the release that is the newest then,
or says that there is none.

- The button works once on each channel, for 7 days. That is longer than for
  a drift notice (24 hours), because the notice of a normal release comes
  only once. A newer notice of a release ends the button of the older one:
  so the button of a security release works until its next daily notice.
  `/update` always works, and the text of the notice still says so.
- Root gives the button (`expires`) only when it could take the request: a
  channel that gets the notice has an approver with `update = true`, and
  `listener.toml` can be read. A Mac that cannot check a release gets
  another notice, with no button ("macOS", "`/update`"). A listener on a
  host that does not support `/update` shows the text alone.
- An update swaps the binary, so for a moment a listener of one version can
  read a file of another. The notice is therefore no new kind and has no new
  field: it is a `notice` with the field `expires`, which the listeners
  before it know and do not use for a notice. They show the text. A notice
  of an older root has no `expires`, so a new listener shows no button. The
  state of the listener has no new field either: the notice is in the list
  of the drift notices, with the instance `_update`. So an older pullgate
  can still read it when an update goes back.

**The question.** Root makes a new code, writes the question to its state
(synced), then to the outbox, as in section 7:

```
pullgate on <b>HOST</b>, update of pullgate
⚠ Security release. It fixes a security problem.   (only for one)
Update pullgate to <code>X.Y.Z</code>?
Installed now: <code>OLD</code>
<b>What changed</b> (from CHANGELOG.md in the checked file):   (with notes)
<b>X.Y.Z</b>
Features:
• the text of an entry (#67)
Release notes: https://github.com/code6x/pullgate/releases/tag/vX.Y.Z
File: <code>pullgate_X.Y.Z_linux_ARCH.tar.gz</code>
SHA-256: <code>…64 hex digits…</code>
```

The question that is sent again for `/update` while it is open has the
notes of that look too. The notes are never in the first line. The
installed pullgate makes the question, so the first release with this
code shows notes only from the update after it.

It can be answered for 12 hours. At most one update question is open.
When the timer or `/update` finds a newer checked release while a question
is open, root closes the old one ("a newer question replaced this one")
and asks again. When the installed version is the newest again (installed
by hand), it closes the question.

**Root's state**, `/var/lib/pullgate/_update/state.json` (root, 0600):
`question` (id, code, version, sha256, asked, expires), `notified` and
`warned` (release → time of its last notice), `check_at`, `check_note`,
`proxy_note` (the time of the last notice of a wrong proxy setting; gone
when the setting is right again, because an older pullgate refuses a state
with a field that it does not know),
and `in_progress` (version, from, started) while an update runs.

**Apply.** `pullgate update` takes the lock (`_update/lock`; every
bootstrap takes it too, section 17), reads the
approvals as in section 9 (code with a constant-time compare, time, once),
and takes the version and the SHA-256 **from its own state**. Skip: a reply,
nothing else. Apply, forward only (the version must be newer than its
own; never an older one from the channel):

1. Write `in_progress` (synced). Get the three files of the release
   X.Y.Z again through the release source, as above. An error installs
   nothing: root clears `in_progress` and reports why (no
   `.pullgate.prev` is made yet). Then give the old binary a second
   name, `DIR/.pullgate.prev` (a hard link), and sync the directory.
2. Run the built-in
   `install.sh --version X.Y.Z --sha256 SHA256 --forward-only --bin-dir
   DIR --verify-with-installed --from-dir
   /var/lib/pullgate/_update/tmp/release` (and `--gh` from `[updates]
   gh`). It does every check again on these files; the tarball must
   also have the SHA-256 of the question. It renames the new file over
   `DIR/pullgate` as its last step. Just before that, the new pullgate
   reads the configs of the host ("The configs of the host" below, with
   `--config-dir` and `--files`). A failure here installs nothing: root
   removes `.pullgate.prev`, clears `in_progress` and reports why.
3. Run `DIR/pullgate version`: it must print `pullgate X.Y.Z`.
4. Run `DIR/pullgate units` (the new binary). Check the list: only names
   `pullgate-*.service`, `.timer`, `.path`, at most 32 files of 64 KiB.
   Write each unit that differs from `/etc/systemd/system/NAME` (a
   temporary file, sync, rename), and keep the old content. A unit there
   that is a link (masked) is left alone. Drop-ins
   (`/etc/systemd/system/pullgate-*.d/*`) are never changed; they are
   listed in the report.
5. `systemctl daemon-reload`. For each unit that the README enables (for
   each instance in `instances`): when it is enabled, or new in this
   version, `systemctl reenable` and `systemctl restart` it. A unit that
   the owner disabled stays disabled. The listener is re-enabled here,
   but restarted last.
6. `systemctl restart pullgate-listen.service`, wait 5 seconds, and check
   `systemctl is-active pullgate-listen.service`.
7. Remove `.pullgate.prev`, clear `in_progress`, and write the report:
   "pullgate is updated: OLD → NEW", the units it installed, the links it
   left alone, and every drop-in. The new listener sends it.

When step 3, 4, 5 or 6 fails: rename `.pullgate.prev` back over
`DIR/pullgate`, write back the old unit files (and remove the new ones),
`daemon-reload`, restart the units and the listener, clear `in_progress`,
and report "the update failed: REASON. pullgate OLD is back". If the
rollback has problems too, the report says which, and how to fix it by
hand with `install.sh`.

**The configs of the host.** A new version may refuse a config that the
old one still reads: a later version will refuse a `[watch]` pattern that
can match no path, which this version only warns about. So before it is installed, on Apply, the new pullgate reads them:
`pullgate check-configs --config-dir DIR --files listener.toml,NAME.toml`.

- It runs only after the SHA-256 and the attestation of the new release
  were checked, and after the tap, like `pullgate version`. It runs as
  root, reads the files as each command does, and changes nothing.
- The old pullgate gives it the names of the files that it reads itself
  without an error: `listener.toml`, `plugins.toml` and every
  `NAME.toml` of the folder, also one that `listener.toml` does not list, and
  the `NAME.toml` of each instance in `listener.toml` (on Windows and macOS the
  file may be `App.toml` for the instance `app`).
  `plugins.toml` is the catalog (section 27) on Linux. Windows and macOS have
  no catalog: there it is the instance `plugins`. For an instance the check includes its approvers in
  `listener.toml`. A config that the old version refuses already is left out and
  named in the log: it cannot get worse, and the update may be the fix.
- The answer is one line: `ok`, or `refused: ` and the error of the first
  bad file, at most 1000 bytes, which names the file, the key and the
  right form. Any other answer, an error or a timeout counts as a no.
- After a no, nothing is installed, no unit is changed, and the report
  says why. The owner fixes the config and sends `/update` again.

The command and its answers are a contract between versions: each later
version must keep them, or no host can update to it. The check starts with
the version that has it as the **old** one: the update to the first version
with the check, from a version without it, is not checked. An install by
hand with `install.sh` or the installers of macOS and Windows does not ask.
Not part of the check: files that a config names (a key, a program) and the
users of the channels (`pullgate doctor` checks these), and a config that
changes after the check, while the update waits for a running apply on
macOS or Windows. A later version with a new rule for a config must add it
to `ConfigReader` (`internal/selfupdate/configs.go`), else the check says
`ok`.

**A crash** leaves `in_progress`. The binary is the old file or the new
one: each change of the name `pullgate` is a rename in one directory, after
a sync (THREAT-MODEL.md, T10). The next start reports "the update was cut
off" with what `pullgate version` says, and how to check the host. It does
not guess, and leaves `.pullgate.prev` (if step 1 made it) for the owner.

**The config** (in `listener.toml`, every key optional):

```toml
[updates]
check = true                # false: no daily look, no notices; /update works
listener_user = "pullgate"  # the listener user: owns the inbox of the updates
gh = "/usr/bin/gh"          # the gh that checks the attestation, as install.sh --gh
test_server = "http://127.0.0.1:8080"  # only for tests: a fake release server
```

There is no key to skip a check. `test_server` must be
`http://127.0.0.1:PORT`: source-github asks it instead of GitHub (its
API under `/api/v3`). It is only for tests with a fake release server.

**New release rules.** Each pullgate checks the next release of
pullgate with rules built into its binary (`pullgate verify-release`,
section 29): the repository and its stable ID, the release workflow on
`main`, a runner that GitHub hosts, and the names of the files. They
are a list of rule sets (`releaseRuleSets` in
`internal/selfupdate/verify.go`; the file names of each system are in
`verify_linux.go`, `verify_windows.go` and `verify_darwin.go`); a release passes when one set
accepts it, and a set is never read from a release, a bundle or a
commit. Normally the list has one set. When the rules must change
(another release workflow or file names), every host that runs an
older version would refuse the new release. So the
move takes two releases:

1. **The bridge.** A release that is built and signed under the old
   rules, and whose binary has two rule sets: the old and the new. Hosts
   take it with `/update` as any release. Its notes say that it is the
   bridge.
2. **The new rules.** A later release, built and signed only under the
   new rules. The bridge takes it with `/update`. A release after it may
   drop the old set.

The project keeps the bridge as the newest release for at least 30 days,
so the daily look of each host offers it. The file names are best kept.
If they must change, the bridge also needs both names in
`Updater.tarball` and `getRelease` (`internal/selfupdate/`) and in
`install.sh` (`tarball=`): the old one for a hand install of the bridge,
the new one for its `/update`. `cert_identity` in `install.sh` stays
old in the bridge and changes in the first release under the new
rules. A new repository or source needs more in the bridge: it must
also look for releases there (`Repo` and `Updater.source()`, the
release page, `repo=` in `install.sh`), so that it finds the first
release under the new rules.

**A host older than the bridge**, when the newest release is under the
new rules: it installs nothing and asks nothing. With a new workflow,
the check of the installed pullgate refuses the release, and the owner
gets a warning notice for it ("A release that failed a check", above):
once from the daily look, and again for each `/update`. The notice
cannot name the bridge, as the old binary does not know it. With new
file names, the release has no file of the old name, so the daily look
only logs it, and `/update` answers that it could not look for a new
release. The warning says not to install that release by hand; that is
right, as it is not the bridge. To move on, install the bridge by hand:
download `install.sh` of the bridge's tag and run it as root with
`--version BRIDGE` (section 16; it checks the bridge under the old
rules). After that, `/update` takes the new release. A test
(`internal/selfupdate/bridge_linux_test.go`) shows the path with the
fake release server, through `/update` with the real `install.sh`, the
question and the tap: the old host takes the bridge, a host older than
the bridge refuses the release under the new rules, and the bridge
takes it.

**Not yet**: signed commits (`git verify-commit`), a web UI.

## 16. The install script

`install.sh`, at the root of the repo, installs a release, or updates one.
It is a POSIX `sh` script. Root runs it on the host itself:

```sh
sh install.sh [--version X.Y.Z] [--bin-dir DIR] [--gh PATH] [--reinstall]
```

`pullgate update` runs the copy of this script that is built into the
binary, with seven more flags (section 15): `--check-only` (every check,
install nothing), `--sha256 HEX` (with `--version`: install only a tarball
with this SHA-256), `--forward-only` (never the same or an older
version), `--verify-with-installed` (step 11: the installed pullgate
checks the attestation, so the old version checks the new one),
`--from-dir DIR` (steps 6 and 8: take the files from DIR, download no
release file; only gh, pinned, when `--gh` is not given), and
`--config-dir DIR` with `--files A,B` (before the install, the new
pullgate must read these configs of the host). It reads the lines that start with `@pullgate ` on the standard
output.

All the work is in functions. Only the last line starts `main`, so a
download that stops in the middle runs nothing. The steps:

1. Clean the environment: remove `TAR_OPTIONS`, `GZIP`, `CURL_HOME`, the
   `SSL_CERT_*`, `OPENSSL_*` and `LD_*` variables, `GCONV_PATH`,
   `GLIBC_TUNABLES`, `GODEBUG`, `CDPATH`, `IFS` and more (the list and the
   reasons are in `clean_env` of the script). Set `LC_ALL=C`. As root, set
   `PATH=/usr/sbin:/usr/bin:/sbin:/bin`. Before that, it reads
   `GITHUB_TOKEN` into a shell variable that is not exported, and then
   removes `GH_TOKEN`, `GITHUB_TOKEN`, `GH_HOST`, `GH_ENTERPRISE_TOKEN`
   and `GITHUB_ENTERPRISE_TOKEN` from the environment: no program of the
   script gets a token. pullgate and gh run with a time
   limit (`timeout`): 60 seconds, and 300 seconds for the check of the
   attestation (step 11). curl has its own limit.
2. Read the arguments. `--version` must be `X.Y.Z`. A wrong argument
   exits with 64. After the checks of step 4, when `GITHUB_TOKEN` was set:
   it must have only `A-Z`, `a-z`, `0-9`, `_`, `.` and `-`, at most 2048
   of them (the token of a GitHub Actions job has dots and is longer
   than 255),
   `printf` must be a builtin of `sh`, and `curl --version` must say
   7.83.0 or newer; else the script stops.
3. Check the platform: Linux on amd64 or arm64 only.
4. Check the paths: only root may change the bin directory
   (default `/usr/local/bin`), each directory above it, the old binary and
   the `--gh` file. The old binary `DIR/pullgate` must be a regular file or
   missing, never a link. A directory that others can write may pass only
   above the checked path, and only with the sticky bit (as `/tmp`).
5. Make a temporary directory with `mktemp -d` in `TMPDIR` (default
   `/tmp`). Check `TMPDIR`, each directory above it, and the new directory.
6. Ask the GitHub API for the newest release, or for the release of
   `--version`. Its tag must be `vX.Y.Z` of that version. With
   `--from-dir` (it needs `--version` and `--verify-with-installed`),
   ask nothing: the version is the one of `--version`, which `pullgate
   update` found through its release source (section 31), and the
   release is not a security release here (the notes decide, section
   15). This built-in fetch is for a first install and a run by hand.
   With a token from `GITHUB_TOKEN` (step 1), only a call to a URL that
   starts with `https://api.github.com/` gets the header `Authorization:
   Bearer TOKEN`, so the rate limit of an IP address with no token (60
   an hour) does not apply. curl gets the header through a config on its
   standard input (`--config -`), never on its command line. The call
   still follows a redirect, but curl 7.83.0 and newer never send a
   header of a config to another host or another port after one (only
   `--location-trusted` would; 7.58.0 fixed the host, 7.83.0 the port),
   and `--proto-redir '=https'` keeps it on HTTPS. The token changes no
   check.
7. Run the old binary with `version`. The same version: nothing to do,
   exit 0, unless `--reinstall`. A newer installed version: nothing to do,
   unless `--version` asks for the older one; then it says that this is a
   downgrade. An unknown version (`pullgate dev`, no output, or it does not
   run): fail, unless `--reinstall`.
8. Download `pullgate_<version>_linux_<arch>.tar.gz`, `SHA256SUMS` and
   `pullgate_<version>.sigstore.json`. With `--from-dir`, copy them from
   DIR instead: DIR and each folder above it must pass the check of step
   4, and each file must be a regular file, not a link, of a user that
   may (root), not writable by others, within the size limits below.
   These downloads, and the one of gh in step 10, never get the token.
   Every download uses
   `curl -q --proto '=https' --tlsv1.2` and has a size limit: 1 MiB for the
   API answer, `SHA256SUMS` and the bundle; 64 MiB for a tarball.
9. `SHA256SUMS` must have exactly one line for the tarball, and the SHA-256
   must match.
10. Get gh, and say which one it is (its path, its version, and "the gh
    of --gh", "the host's gh" or "the pinned gh"):
    - The `--gh` file (gh 2.93.0 or newer; else the script stops).
    - Without `--gh`, the host's gh, `/usr/bin/gh` (`host_gh` in the
      script). It is checked in step 2's place, before any download, as
      `--gh` is: a regular file, not a link, owned by root (or by the user
      that runs the script, when it is not root), not writable
      by group or others, in folders that only root can change. If it is
      there but fails this check, the script stops: a file in `/usr/bin`
      that others can change is a broken host, not a reason to use
      another gh. If it passes, and `gh --version` says 2.93.0 or newer,
      the script uses it.
    - Else (no `/usr/bin/gh`, or it is older than 2.93.0, or prints no
      version that the script can read; the script says which), the
      kept copy of the pinned gh, `/usr/local/lib/pullgate/gh/2.102.0/gh`
      (`gh_keep_dir` in the script), when it passes every check of step
      10b. It is checked before it runs.
    - Else gh 2.102.0, downloaded and checked against the SHA-256 for
      this CPU that is written in the script. Only `bin/gh` is taken out
      of its tarball.

    gh runs with no token and an empty config.

10b. The kept pinned gh. At the end of a good run (an install, or a
    `--check-only` that passed), a gh that this run downloaded and
    checked in step 10 is kept as `/usr/local/lib/pullgate/gh/VERSION/gh`,
    with the SHA-256 of that file in `gh.sha256` next to it. The script
    writes a new folder `.new.XXXXXXXX` in `/usr/local/lib/pullgate/gh`
    and renames it to `VERSION`, so a half copy is never used. The
    folders are root's, mode 0755; `gh` is root's, 0755; `gh.sha256` is
    root's, 0644. The folders above must pass the check of step 2. Then
    the script removes the kept folders of other versions, and
    `.new.*` and `.old.*` folders that a stopped run left, but only when
    the copy of its own pin passes the checks below: a host always keeps
    one good copy. The SHA-256 in `gh.sha256` is the one of `bin/gh` as
    it came out of the checked tarball, taken before that file ran; the
    copy is kept only when it has this SHA-256. A link in
    `/usr/local/lib/pullgate/gh` or a folder above it is refused: nothing
    is kept or used there. A failure to
    keep is a warning, not a failure: the install is done, and the next
    run tries again.

    A kept copy is used (here, and by pullgate, section 19) only when the
    folder, `gh` and `gh.sha256` are not links, only root can change them
    and the folders above them, and the SHA-256 of `gh` is the one in
    `gh.sha256`. Else it is not used and never runs: the script says why,
    downloads the pinned gh, and replaces the copy. The SHA-256 of `gh`
    finds a file that changed after it was kept; it does not prove more
    than the download check did, because whoever can change the file as
    root can change the record too.

    Decision (code6x/pullgate#160): a host whose `/usr/bin/gh` is good
    gets no kept copy. The host's gh comes first in every check, so a
    copy would not be used. A host that loses its gh gets the copy at the
    next check of a new release by `/update` (the daily check runs
    `install.sh` only when a newer release is out), or at once from
    `install.sh --check-only --reinstall` as root, which keeps the pinned
    gh and installs nothing.
    The pin is moved by hand (docs/releasing.md, "Move the pinned gh"); a
    monthly workflow opens an issue when a newer gh is out.
11. Check the attestation of the tarball with the bundle:
    - With `--verify-with-installed` (`pullgate update` always gives it),
      run the installed binary: `DIR/pullgate verify-release --file
      TARBALL --bundle BUNDLE --sha256 HEX --gh GH`. It is the verifier
      verify-gh of section 29, in the old pullgate, with a policy that is
      built into it: the repository `code6x/pullgate` and its stable ID,
      the workflow `.github/workflows/release.yml`, the ref
      `refs/heads/main`, a runner that GitHub hosts, and a signed
      statement that names this file (`pullgate_X.Y.Z_linux_ARCH.tar.gz`)
      with its SHA-256. It hashes the file itself and refuses it unless
      the SHA-256 is the one of step 9. Without an installed binary the
      flag fails before any download.
    - Else (whenever the flag is left out: a first install, where there
      is no pullgate on the host to trust yet, and also a manual run of
      the script to update), run `gh attestation verify` itself, `--repo code6x/pullgate`,
      `--cert-identity
      https://github.com/code6x/pullgate/.github/workflows/release.yml@refs/heads/main`
      and `--deny-self-hosted-runners`. This gh is the trust anchor of
      a run without the flag: the owner gives it, or the script pins its
      SHA-256 (step 10), and the owner read the script (THREAT-MODEL.md
      T17 and T35).
12. Take only `pullgate` out of the tarball. Run `pullgate version` from the
    temporary directory. It must print `pullgate X.Y.Z` of the version
    asked for, and nothing else.
13. Copy it into the bin directory under a new name, mode 0755, owner
    root. Run `pullgate version` there again. Write it to the disk
    (`sync`), then rename it over the old binary. The rename is atomic: a
    new process gets the old file or the new one.
14. Print what to restart. The script restarts nothing.
    `pullgate-listen.service` runs the old binary until it is restarted.
    The timers and path units start a new process each time, so they get
    the new binary at their next start.

A trap removes the temporary directory and a new file that was not renamed
yet, at every exit. A failure exits with 1, and its last line says that
nothing was installed. What the script trusts: THREAT-MODEL.md, T17.

The script does not look at the versions of git and systemd: it installs
only the binary. `pullgate bootstrap` and `pullgate doctor` check them
(sections 17 and 18).

On Windows, `install.ps1` does the same checks on files that the owner
downloaded: the SHA-256 of `SHA256SUMS`, then the attestation, through
the installed `pullgate.exe verify-release` when there is one, else with
GitHub CLI after a check of gh (section "Windows", "Install and update").

## 17. Bootstrap (`pullgate bootstrap`)

`pullgate bootstrap` sets up a new host, as root, after the binary is
installed (README "Install"). It is the one command of the setup: it also
makes the users, the directories and the units, runs `pullgate doctor`,
and enables the units. Its goal: nobody types or pastes the owner ID or the
chat ID, and the token never shows.

```
pullgate bootstrap [--token-stdin] [--api-url URL]
    --instance NAME --repo URL [--branch B] [--apply PROGRAM] [--known-hosts FILE]
    [--repo-dir DIR] [--deploy-key FILE] [--instance NAME2 ...]
pullgate bootstrap --manager ...            (section 23)
```

`--repo-dir DIR` writes `[repo] dir` (section 5); it is not `--dir`,
because the recipe commands use `--dir` for the folder of the recipes.
`--deploy-key FILE` uses an existing key file, for instances that share
one repo and one key. It must be an absolute path of `A-Za-z0-9._/-`, a
regular file of root (no symlink), not readable or writable by group or
others, in a safe folder (rule 6); a local repo URL takes none. No new
key is made and none is shown to add on the git host. Each instance still
gets its own known hosts file. A kept `NAME.toml` keeps its folder and
its key: a `--repo-dir` or `--deploy-key` that differs is refused.

It must run as root, and `/etc/pullgate` and its parents must be safe
(rule 6). `--api-url` takes only `https://api.telegram.org` or a test
server on `http://127.0.0.1:PORT` (no user info): another server would see
the token and could plant the IDs. A test server gets a loud warning.
`listener.toml` lists only the instances of this run: give every instance
of the host in each run, or use `--add` (section 20) on a host that is
paired. `--recipe URL` makes the configs from a checked recipe instead
of `--apply` (section 20).

1. **Checks first.** Every instance name, URL and branch is checked, and
   an ssh URL to a host other than `github.com` needs `--known-hosts`. A
   new instance (no `NAME.toml`) needs `--apply`. Nothing is asked or
   written before these pass.
   The check users (below) and the binary of the units (below) are
   checked here too. So are the versions of the host
   (code6x/pullgate#233): a git that pullgate refuses (section 6), and a
   systemd older than 239 with a unit that has no drop-in for it (section
   18, "git and systemd"). A systemd version that cannot be read does
   not stop it here: doctor calls it a problem in step 5, and then no unit
   is enabled. `pullgate add` makes these checks before its question.
   A `NAME.toml` that is there is read here too: it must be good and fit
   the flags of this run, and for an ssh URL the files of its `deploy_key`
   and `known_hosts` must pass the checks of section 4. Bootstrap makes
   neither for a kept config (step 4), so without them it would wait for a
   key that nobody can add (code6x/pullgate#321).
   **Then the setup:** the base directories (below), then the listener
   user `pullgate` and the check user of
   each instance (`check_user` of an existing `NAME.toml`, else
   `pullgate-check-NAME`; it must not be the listener user and, with
   `--add`, not the user of a channel of `listener.toml`) are made with
   `useradd --system --no-create-home --user-group --shell
   /usr/sbin/nologin` when they do not exist. The base directories are
   made with the owner and the mode that `pullgate doctor` checks (the same
   table, `doctor.BaseDirs`: `/etc/pullgate` and `/var/spool/pullgate`
   root 0755, `/var/lib/pullgate` root 0711), set through the open
   directory (`O_NOFOLLOW`) and read back. The units that the binary
   carries are written to `/etc/systemd/system` (owner root, 0644; a unit
   that differs is replaced, so changes belong in a drop-in), then
   `systemctl daemon-reload`. A unit that differs is written only when
   the program that runs is `/usr/local/bin/pullgate`, the program that
   the units start (the same file: it compares the running file,
   `/proc/self/exe`, so a process that an update replaced counts as
   another program): the units of one version must start that version. Else bootstrap stops, before it writes anything, and
   says to install this version there first.
2. **The token.** On a terminal it prints "Waiting for the bot token", then runs
   `systemd-ask-password` with the terminal of bootstrap as its stdin (it
   shows `*` and not the token; not in the shell history, not an
   argument), or with `--token-stdin` reads the first line of stdin. When
   stdin is not a terminal and `--token-stdin` is not given, bootstrap
   stops in step 1, before it writes anything: `systemd-ask-password`
   would give the question to a password agent and wait with no end.
   Bootstrap itself turns the echo of the terminal off before it asks
   (`systemd-ask-password` does so only on a controlling terminal, which
   `su -c` does not give), and sets the terminal back after it, also when
   Ctrl-C killed the prompt.
   The token must look like a bot token. `getMe` checks it.
   The token is never printed, never in an error, never an argument, and
   never in the environment of a program that bootstrap starts: each one
   gets only `PATH` and `LC_ALL`.
3. **Pairing.** It makes a one-time code of 8 random digits, valid for 10
   minutes, and prints it on the console. It skips the updates that came
   before the code. It reads messages with `getUpdates`. A message that is
   not a number (for example `/start`) is skipped. Any other number is a
   wrong code; at 5 wrong codes it stops. The right code (compared in
   constant time) counts only from a **private** chat with a person: chat
   type `private`, the sender is not a bot, and the sender ID is the chat
   ID. The right code from a group or a channel stops it: the code is used
   up. Then it writes `bot-token` (root, 0600) and `listener.toml` (root,
   group of the listener, 0640; written first) with the channel `telegram`
   (`chat_id` from that message) and the approver `owner` (the sender's
   ID, `update = true` and `reboot = true`; sections 30 and 33), replacing any file that was there. A wrong code, a group, a
   timeout or an error writes nothing; an old `listener.toml` stays, and
   bootstrap says that it did not write it. It confirms the updates, so
   the listener does not see the code, and sends "paired" to the chat.
   There is no flag, config key or variable that sets these IDs.
4. **Each instance.** For an ssh URL: it makes `NAME.key` with `ssh-keygen
   -t ed25519` (an existing key is kept only if it is a regular file of
   root; a `.pub` without a key is refused), sets it to 0600, and prints the
   public key with "add it as a read-only deploy key". A key that this
   run made also goes to the owner's chat, in one message of the bot: the
   instance, the repo (without the user of the URL), the public line in
   `<code>`, "read-only: do not tick Allow write access", and for a repo
   on GitHub the link of its "Add deploy key" page. The chat is the one of
   the pairing; with `--add` it is the `chat_id` of the first channel, or
   with `private_chats` the private chat of its first approver with
   `update = true`, and root reads the bot token for this message (the
   owner and mode checks of `doctor --telegram`). A kept key, a shared
   key, and a key that `pullgate add` made for its question are not sent.
   A send that fails or takes longer than 15 seconds is one line of
   output, and bootstrap goes on. It writes
   `NAME.known_hosts` from the `github.com` ed25519 key that the binary
   carries, or from `--known-hosts FILE`, and prints the SHA256 fingerprint
   of each key, to compare with what the git host publishes. A local URL
   needs neither. If `NAME.toml` does not exist, it writes a minimal one:
   `mode = "ask"`, `on_failure = "pause"`, the repo, the key, the known
   hosts, `apply` and `check_user = "pullgate-check-NAME"`. An existing
   `NAME.toml` is kept, with its own repo, key and known hosts: then no
   key or known hosts file is made, and the probe uses the config. Then it runs `git ls-remote` (section 6: the same git
   flags and ssh options) every 10 seconds, for at most 30 minutes, until
   the branch can be read. The line that says so has the public key again. With `--deploy-key` the key is on the git host
   already: it tries once, and fails at once when git cannot read the
   branch, with the key in the error.
   Then it makes the state directory and the spool of the instance, as a
   run does (`state.Dir.Ensure`, `spool.Dirs.Ensure`, with read-back).
5. **Doctor, then the enable.** It runs `pullgate doctor` on the instances
   of the new `listener.toml` (with `--add`: only on the instances of this
   run, and the listener, so a problem of another instance does not stop
   an add), without the checks that the units are
   enabled and run (`BeforeEnable`). Any problem: it enables nothing and
   fails with "pullgate doctor found N problem(s) … no unit was enabled".
   Else it runs `systemctl enable --now` for every unit of `pullgate units`
   `enable` (NAME is each instance), but `systemctl enable` only for
   `pullgate-listen.service`, and then restarts it (so it reads the new
   `listener.toml`; one start, so no listener is killed in its first
   request), then doctor again with every check.
   A problem then fails bootstrap with "the units are enabled, but …".

**The lock of the updates.** Every bootstrap takes `_update/lock`
(`/var/lib/pullgate/_update/lock`, the lock of `pullgate update`,
section 15) around its writes that the whole host shares: the users and
the units (step 1), `listener.toml` and `bot-token` (step 3, and `--add`
in section 20), and the enable with doctor (step 5). So two bootstraps,
or a bootstrap and `/update`, never write them at the same time, and an
`--add` never loses the instance that another one added. It does not
hold the lock while it waits for the pairing code, for `git ls-remote`
or for a recipe's setup. Each time it takes the lock, it waits for it
at most 15 minutes, then stops with what to do. It checks the binary of
the units again under the lock: an update may have run while it waited.
It writes each config, recipe record and baseline under this lock too. When
it started as the installed pullgate and an update replaced that file, it
stops at its next lock, before the first write there, and says to run it
again: the old version may know other keys than the pullgate that reads the
config from now on. Only what a replace wrote is still put back. It knows that
it started as the installed one in three ways, and one is enough: the running
file is the installed one now, its first argument is the path of the installed
one (systemd gives that path), or the link `/proc/self/exe` says that this path
was deleted. (Only the first two work when the installed path is a link, or has one in it:
then a start by hand as `pullgate`, without the path, that is replaced in its
first moment is missed.) So it also counts when the file was replaced right after the
start, before the program could look (code6x/pullgate#290). When
`/proc/self/exe` cannot be read, it cannot tell, and it stops too.
`listener accept`, `approver add`, `pair` and `remove`, `host-config pair` and
`update` ask the same under this lock, and so do `recipe update` and `recipe
use` when the config instance is switched on (section 21). Bootstrap never takes an instance lock, so the `apply`
of an instance may run it while it holds its own lock. Two
fetches of the same recipe version at the same time use one folder: the
second one checks the folder of the first one (section 19 step 7).

**The recipe lock.** There is one for each instance,
`/var/lib/pullgate/_recipe/NAME/lock` (code6x/pullgate#288). Whoever runs the
`setup` of a recipe or writes `NAME.toml` and `NAME.recipe` of one holds it,
from the compare of these files to the last write: `bootstrap --recipe` (also of
a manager and of `/add`), `bootstrap --from-repo`, `recipe update` and `recipe
use`. Under it, and before the setup, bootstrap looks again if the record is
still the one that it read at its start. So the setup of an older version never
runs next to, or after, the install of a newer one, and `NAME.toml` and
`NAME.recipe` always name one version. The setup gets the lock file as an open
file: when bootstrap is killed and its setup goes on, the lock stays busy until
that setup ends, and every process that it started and that still has the file
open. A replace (section 34) keeps it until it
is done or the old config and record are back.

Bootstrap waits at most 15 minutes for it, `recipe update` and `recipe use` at
most 5 (an `apply` that calls them has a time limit). The put-back of a cut-off
replace does not wait: the next start of `pullgate add` tries again. When the
wait ends, nothing more is written, and the error names who holds the lock: the
command, its process and since when.

**The order of these locks** is the same everywhere: `_add/lock`, the lock of an
instance, its recipe lock, `_update/lock`. A program that holds one of them never
waits for one that comes before it. (Two exceptions wait with a limit and let go:
the config apply of section 38 and the reboot of section 33.) Bootstrap and the
`recipe` commands never wait for the lock of an instance, so the `apply` of an
instance may run them while it holds its own lock. With several instances,
bootstrap takes their recipe locks sorted by name. A `setup` must not call
bootstrap, `recipe update` or `recipe use` for its own instance: that would wait
for the setup itself, until the limit above.

**pullgate's own files.** `listener.toml`, `bot-token`, `NAME.key`,
`NAME.known_hosts` and the instance `mode` belong to pullgate. A later
config tool, for example Ansible run by an instance, must not write them.
`listener.toml` says so in its first lines.

Bootstrap records the SHA-256 of each of those files it writes and the
effective mode of each instance config it writes. For `listener.toml`
the hash leaves out comments and the `[updates]`, `[host_check]`,
`[reboot]` and `[add]` tables, which the owner edits by hand (sections
15, 32, 33 and 34). It saves the baseline
atomically in `/var/lib/pullgate/bootstrap-owned.json`, owned by root,
mode 0600. It holds the update lock for each write and its baseline update.
`--add` updates the listener hash after adding the instance names. If a
recorded listener config has changed, `--add` stops before rewriting it.
It keeps the token hash and the entries for other instances. A file kept
as-is, a shared deploy key supplied by path, and a mode carried over by
a recipe update do not get a new baseline. Older installs without a
baseline still use the regular doctor checks.

**An edit of `listener.toml` by hand** (code6x/pullgate#202). `pullgate
listener accept`, as root, records `CONFIG_DIR/listener.toml` as it is now,
so that an edit that root wants (for example `private_chats = true`) needs
no new pairing:

- It takes only a file that the loader accepts, that root owns, that no
  other user can write, and that is not a link, in safe folders.
- It prints every setting that the baseline covers (the channels, the
  approvers with their IDs, the passkeys, the instances). The baseline is
  a hash and not a copy, so it cannot print only what changed.
- It asks, and only `yes` goes on. It needs a terminal (stdin
  and stdout), and there is no
  flag that skips the question: so a commit, a recipe, a unit or a channel
  does not start it by accident. (A command that already runs as root can
  write the baseline itself; this is no fence against it.)
- Under the update lock it reads the file again. It records only the
  bytes that it showed; a file that changed meanwhile is refused.
- It changes only the entry `listener.toml` of the baseline, never the
  file. Without that entry there is nothing to accept. When the first
  channel is not channel-telegram, it also removes the entry `bot-token`,
  and says so before the question: that file now holds the secret of
  another plugin, which bootstrap did not write.

The messages of doctor and of `bootstrap --add` name the command.

## 18. Doctor (`pullgate doctor`)

`pullgate doctor [NAME] [--telegram] [--github] [--config FILE] [--unit-dir DIR]`
checks the setup of a host, as root. It prints one line per check: `ok`,
`note` (worth a look, not a problem), or `PROBLEM` with the fix in the same
line. It exits 1 when there is a problem, else 0. With NAME it checks that
instance, else every instance of `listener.toml`. It changes nothing, but
for one test file in each outbox, which it removes. A host with no
`listener.toml` has no bot when section 13 says so and systemctl says that
`pullgate-listen.service` is off. That is a `note`, and there doctor checks
every config of the host. Else the missing file is a problem. An instance
config that a good `listener.toml` does not list gets a `note`: no channel
serves it, and its messages go to the journal (section 13). With NAME and
`mode = "ask"` that is a problem, as nobody can approve. Without NAME, doctor
does not check such an instance. One in `auto` mode applies as root all the
same, so the last line names it as not checked, with the command that does.

`/doctor` from Telegram runs these checks too, without the ones that read
a secret, and redacted (section 9).

The checks:

- **git and systemd** (code6x/pullgate#233), also from `/doctor`. One line
  for each. *git:* the check of section 6; a git that is refused is a
  problem, and then doctor does not try to read the repo, so the deploy
  key does not get the blame. *systemd:* the shipped units need systemd
  239, because an older one does not know `@system-service` in
  `SystemCallFilter=`: it ignores the name, the list of allowed calls is
  nearly empty, and the unit dies with SIGSEGV before its first log line.
  The version comes from `systemctl show --property=Version`. Like every
  systemctl call of pullgate, it uses `/usr/bin/systemctl`, or
  `/bin/systemctl` when the first is not there (Ubuntu 18.04).
  So on an older systemd (or when its version cannot be read) doctor shows
  a problem that names each unit that has the group and no drop-in
  `/etc/systemd/system/UNIT.d/*.conf` that resets the list (an empty
  `SystemCallFilter=`, and no new list with `@system-service` after it).
  doctor reads the drop-ins as systemd does: only the lines of `[Service]`;
  a line that ends in a backslash goes on in the next one; quotes do not
  count; and the first line after the empty one says what the list holds,
  the allowed calls or, with `~`, the blocked ones. Only the folder of the
  template counts, not the one of a single instance. When every unit has
  the drop-in, it is a note: the units start, with a weaker sandbox
  (THREAT-MODEL.md T2). One more note names the units whose drop-in leaves
  no list at all (no `~` line after the empty one): they block no system
  call. On systemd 239 or newer, a note names each unit whose drop-in still
  removes its list of allowed calls, and the file to remove: the update of
  the host does not remove it, and it keeps the sandbox weak. Doctor reads
  the files and not the running units, so the note also says to restart the
  listener and the channels: they keep the old filter until then. It is one
  note
  for all units, before the line of git, because a reply to `/doctor` keeps
  only its last lines. The README has the drop-ins. They block the groups
  that the run unit blocks, without the ones that a unit needs (`@mount` for
  the listener and channel units, `@resources` for the wake unit). A test
  runs the commands of the README and compares the drop-ins with the units.
  pullgate never writes them by itself, and the shipped units stay as they
  are.
- **Version and units.** The version of the binary. Each unit that this
  version carries (`pullgate units`) is installed in `/etc/systemd/system`
  (else a problem); one that differs from it is a note. The units the
  README enables are enabled: the listener, `pullgate-apply@NAME.path` and
  `pullgate-run@NAME.timer` must be (else a problem); the check path unit
  and the update units are optional (a note). `pullgate-listen.service`
  must be active. `[updates] test_server` in `listener.toml` is a note
  (section 15: only for tests).
- **The lock of the updates** (code6x/pullgate#285). `_update` in the state
  folder must be a folder of root that only root can write, and its `lock` a
  file. A change of the host's config (section 38) that was cut off and is not
  put back is a problem, with the unit that puts the old files back; one that
  runs now is `ok`. When another command holds the lock, that is a note: it
  may only take long. While one of these problems stays, `/add`, `/reboot` and
  bootstrap do nothing. `/doctor` shows only that note and the problems of the folder:
  while a change is cut off, `pullgate run` puts it back or stops before it
  answers.
- **Host check** (section 32). Without `[host_check]` one `ok` line.
  With it: its program is a gate file; each heartbeat URL file is root's
  private file with one https URL (never printed); a URL file with
  `interval = "off"` is a problem; `pullgate-host-check.timer` must be
  enabled; a last run older than 2 × `interval` is a problem; a result
  that is not OK is a note.
- **Configs.** `listener.toml` is valid and safe (section 4), and lists
  NAME. The bot token file is owned by root (the systemd credential of the
  example unit) or by the listener user, with mode 0600. Each instance
  config is valid, and its gate files and programs pass the checks of
  section 4; `check_user` and the listener user exist and differ; the
  `[listener] user` is the same as `updates.listener_user`. An instance
  with `[repo] dir` gets an `ok` line that names its folder. A manager
  (section 23) in `auto` mode, with `on_failure = "rollback"`, or with
  a gh that is missing or older than 2.93.0 is a problem; an empty allow
  list or `test_server` is a note. A deploy key
  that several instances use is a note: a new key for one breaks all.
- **`[watch]` patterns** (section 5). One that can match no path is a
  problem. The plain name of a folder of the applied commit, `{a,b}`, a
  leading `!`, a space at an end, and a pattern that starts with
  `[repo] dir` are notes.
- **Changes to bootstrap files.** Local doctor compares the recorded
  hashes and the instance mode with the current values. A changed,
  missing or unreadable recorded `listener.toml` or `bot-token` is a
  problem. A recorded key, known hosts file or mode that differs gets a
  note. The regular safety checks still apply. Doctor also reports an
  unsafe or unreadable baseline as a problem. It prints no file contents,
  hashes or mode values for this check. Each fix says: find the tool that
  wrote the file and restore the expected value, or pair again without
  `--add` (listener config, token), run `pullgate listener accept` (a
  wanted edit of the listener config, section 17), remove the key and run bootstrap
  (a new deploy key), run bootstrap (known hosts), or set `mode = "ask"`.
  A missing state directory (before the first run) means no baseline.
  Telegram's `/doctor` skips this check because it reads secret files.
- **Owners and modes, as read back.** The type (a directory, or a regular
  file for `state.json`), and: the state directory, the clone, the
  trees, the drift folder, `state.json`, the spool, the outbox, the inbox, the check and the
  receipts directories have exactly the owner, the group and the mode of
  section 4 (setuid, setgid and sticky bits count). A path the first run
  has not made yet is a note.
- **The listener can read the outbox.** Root writes a test file to the
  outbox as `Send` does, under a name that starts with `.doctor-` (the
  listener skips names that start with `.`). Then doctor starts itself as
  the listener user, with its groups (`pullgate _doctor-read PATH`), and
  reads one byte of it. The test file is removed. It reads
  `listener.toml` the same way, as the listener user. `_doctor-read` reads
  one byte, follows no symlink, and prints nothing of the file.
- **The repo.** `git ls-remote` of the branch, with the deploy key and the
  pinned host key, as a run fetches, in a new temporary home.
- **Channels** (section 30): one line for each `[[channel]]`, with any
  plugin: its plugin, file and version, and the user that channel-exec
  runs it as. It makes the checks of channel-exec: the catalog entry, the
  type, the file and its SHA-256, the user (no two channels share a uid or
  a group), and describe (as the channel's
  user in a namespace that hides root's files). It checks the owner and
  the mode of the secret of each channel. For a plugin that is not
  channel-telegram the checks of a bot and a chat below do not run, and
  doctor reads the secret only for the hash of the baseline, until
  `pullgate listener accept` (section 17).
- **Telegram**, only with `--telegram`: `getMe` (the token works) and
  `getChat` with `chat_id` (the bot can reach the chat); with
  `private_chats = true`, `getChat` with the `id` of each approver of the
  channel (a problem when the bot cannot reach it, or when it is not a
  private chat). This runs for every Telegram channel: for a channel
  after the first, root reads its token from its `secret_file` (owned by
  the channel's user) or from `CONFIG_DIR/channel-NAME.secret` (owned by
  root), with mode 0600. The owner and the mode of these files are
  checked also without `--telegram`. Two channels with the same bot (the same `getMe`
  ID) is a problem: one bot has one reader, so taps get lost. A
  `chat_id` that is a group or a supergroup is a note: its members read
  every question, reply and approver name. No message is sent. The token
  is never printed.
- **Approvers** (section 30): for each instance, the line `approvals:
  level chat, on the channels …`, or a problem when nobody can approve it
  (root refuses to run it). For the old keys `owner_id`, `chat_id`,
  `api_url` and `token_file` of `listener.toml`, a note that names them,
  the date until which they keep working, and the exact `[[channel]]` and
  `[[approver]]` that replace them. From `/doctor`, the note only names
  the old keys: the new form holds the IDs.
- **Passkeys** (section 30), as root only: with `[signing]`, the page and
  the relying party ID, and for each `[[passkey]]` its approver, channel,
  algorithm and the fingerprint of its key (`SHA256:…`); a note when no
  passkey is enrolled. The loader has checked each key already.
- **GitHub**, for each sink of sink-github (section 22): the checks of a
  sink (section 28). For an old `[github]` block, a note that names it and
  prints the exact `[[sink]]` that replaces it, with the steps. Only with
  `--github`, and never from `/doctor`: the plugin's `check`, `GET
  /repos/OWNER/REPO` and `GET /repos/OWNER/REPO/deployments?per_page=1`
  with the token. The second one needs Deployments: read, so on a private
  repo it shows that the token has the permission. Doctor writes nothing
  to GitHub, and says: "Write access is checked only by the first post".
  The token is never printed.
- **Verifiers** (section 29): one line for each verifier that pullgate
  ships, from the binary, even when the catalog replaces its entry or
  cannot be read (recipe fetch uses verify-gh in its own process): its
  version and contract, and for verify-gh also the gh that a recipe
  fetch with no `--gh` uses, and why ("with the host's gh /usr/bin/gh,
  gh X.Y.Z", or "with the pinned gh 2.102.0 that install.sh keeps at …
  (there is no /usr/bin/gh)"), picked and checked as a fetch does
  (section 19, step 2), within 30 seconds, and never from `/doctor`; for
  verify-sigstore also its trusted root
  (`/etc/pullgate/sigstore-trusted-root.json`, read with the checks of a
  call; no root is fine, as verify-sigstore is not the default, but a
  root that is bad or that others can change is a note). No gh that a
  fetch can use is a note, not a problem: only a recipe fetch needs it.
  Its fix names `/update` (no root shell) and `install.sh` as root. A
  kept copy that is there but fails a check (a link, another user can
  change it, or its file changed) is a problem. A verifier of the catalog file
  gets the checks of every plugin (section 27); its line shows its
  version from `describe`, except from `/doctor`, which does not call
  `describe`.
- **The gh of `/update`** (sections 15 and 16, step 10), not from
  `/doctor`: one line `updates gh` that says which gh `install.sh` will
  use. With `[updates] gh`: that file, checked as verify-gh checks its
  gh; a check that fails is a problem. Without it, by the rule of
  `install.sh`: no `/usr/bin/gh` is ok (the kept pinned gh, "no
  download", or the pinned gh "downloaded on the next check and then
  kept"); a `/usr/bin/gh` that is not a regular file, that another user
  owns, or that others can change is a problem (`install.sh` stops); one
  that is too old or prints no version is a note (the pinned gh); else
  ok, the host's gh.
- **Release sources** (section 31): one line for each source that
  pullgate ships, from the binary (recipe fetch uses source-github in
  its own process): its version and contract. It makes no request to
  GitHub. A source of the catalog file gets the checks of every plugin
  (section 27).

- **Drift** (section 25): a note when `[commands] drift` is set and
  `pullgate-drift@NAME.timer` is not enabled, or the other way round; a
  note with the last result (the `drift:` line of `pullgate status`) and
  its age; and a note when the last drift run is older than three timer
  periods (3 hours) while the timer is enabled. The drift unit and timer
  are checked with the other units. None of these is a problem.

- **Reboot** (section 10): with `[commands] reboot`,
  `pullgate-boot@NAME.service` must be enabled (not only `enabled-runtime`, which is gone after the reboot), else a problem: no health
  runs after the boot, and the apply never ends. A note when the unit is
  enabled with no `reboot`, and a note for `mode = "auto"` with `reboot`:
  a push can reboot the host.

The README "Install" ends with `pullgate doctor`, and the CI install test
(`test/units/full-loop.sh`) runs that README block and needs exit 0.

## 19. Recipes (`pullgate recipe fetch`)

A recipe is an instance's scripts and config template, as `FILE.tar.gz` in
a GitHub release of the project that ships it (code6x/pullgate#55). This
section has the first step: fetch, check and unpack. README "Recipes" has
the format and the test options.

`pullgate recipe fetch URL [--gh PATH] [--bundle NAME] [--signer-workflow PATH] [--dir DIR] [--verifier ID] [--source ID]`,
or `pullgate recipe fetch FILE.tar.gz --source ID --base URL --project OWNER/REPO --version X.Y.Z [the same flags]`,
as root:

1. **The URL** must match
   `https://github.com/OWNER/REPO/releases/download/vX.Y.Z/FILE.tar.gz`
   as a whole (OWNER, REPO and FILE of `A-Za-z0-9_.+-`, not starting with
   `.`). For tests the same path on `http://127.0.0.1:PORT`, with a
   warning. source-github knows this form (section 31). With the second
   form, `--base` is the base URL of a release source of the catalog
   (`--source`, required), `--project` is OWNER/REPO (the repository that
   its build attestation must name, and the folder of the unpack),
   `--version` X.Y.Z, and FILE a name `FILE.tar.gz`.
2. **gh** is checked before any download (not with `--verifier`): an absolute path, a regular
   file owned by root and not writable by group or others, in safe
   directories (rule 6), version 2.93.0 or newer (the minimum of
   install.sh). It runs with only `PATH`, `LC_ALL`, an empty `HOME` and
   `GH_CONFIG_DIR`, so it has no token.

   Without `--gh` (and without `gh =` in a manager's config), the gh
   is picked by the rule of `install.sh` (section 16, step 10), in
   `internal/ghkeep`:
   - the host's `/usr/bin/gh` (its folder with links resolved), when it
     passes the check above and says 2.93.0 or newer;
   - a `/usr/bin/gh` that is there but is a link, not a regular file,
     or that another user owns or can change stops the command, and no
     other gh runs: that is a broken host;
   - else (missing, too old, or no version that pullgate can read) the
     copy of the pinned gh that `install.sh` keeps,
     `/usr/local/lib/pullgate/gh/VERSION/gh`, VERSION being the pin of
     the `install.sh` that this binary carries (a test checks that both
     agree). When that folder is missing (after an update that moved
     the pin, the `install.sh` of the old version kept its own pin), the
     newest other kept version, 2.93.0 or newer, is used instead. It is
     used only when it passes every check of section 16, step 10b (no links, only root can change it and its folders, and
     its SHA-256 is the one in `gh.sha256`), and it is checked before it
     runs. A copy that fails stops the command, and doctor shows it as a
     problem;
   - no kept copy stops the command with an error that names the fixes:
     `/update` (no root shell: its check of the next release keeps the
     pinned gh), or now, as root, `install.sh --check-only --reinstall`
     (it keeps the pinned gh and installs nothing), or `--gh PATH`.

   The fetch says which gh it uses, and why: "Checking with the host's
   gh …" or "Checking with the pinned gh 2.102.0 that install.sh keeps at
   … (there is no /usr/bin/gh)". The same rule is used by `recipe
   update`, `bootstrap --recipe`, `bootstrap --manager`, the manager's
   `apply` and verify-gh with no `gh` in its settings. A config repo
   cannot choose the gh: `--gh` is a flag of root's command line, and
   `[instances] gh` is in root's config.
3. **Downloads**, through a release source (section 31): source-github
   in this process, or `--source ID` of the catalog (it must have the
   user root for `fetch`; another user, an ID that is not in the catalog
   or not a source is refused before any download). `resolve` lists the
   files of the release vX.Y.Z; it must have FILE, `SHA256SUMS` and the
   bundle: `--bundle`, else the evidence that the source names for FILE,
   else `FILE.sigstore.json` (FILE without `.tar.gz`). Then `fetch` gets
   the tarball (at most 64 MiB), `SHA256SUMS` and the bundle (at most
   1 MiB each); core reads each into memory. An error is a failure.
4. **SHA-256**: `SHA256SUMS` must have exactly one line for FILE, and it
   must match. An add by a manager also pins the SHA-256 of its entry
   (section 23): another one is refused here, before anything is
   written.
5. **Attestation**, through a verifier (section 29), on a private copy
   (a folder of root, 0700), with the policy `github-actions`:
   OWNER/REPO, the workflow `.github/workflows/release.yml` (or
   `--signer-workflow`) and the ref `refs/heads/main`. Without
   `--verifier` it is verify-gh in this process, as root, with the gh of
   step 2 (`gh attestation verify` with the bundle, `--repo`,
   `--cert-identity https://github.com/OWNER/REPO/WORKFLOW@refs/heads/main`,
   `--cert-oidc-issuer`, `--deny-self-hosted-runners` and
   `--format json`), at most 5 minutes. `--verifier ID` names a verifier
   of the catalog instead: it runs as its catalog user, within its
   catalog time limit, and needs `listener.toml` (no plugin runs as the
   listener user or a check user). It must have the user root in the
   catalog, so that it can read the private copy: another user, an ID
   that is not in the catalog or not a verifier is refused before any
   download. `--gh` together with `--verifier` is refused. Core checks the claims of the answer
   against the policy, FILE and the SHA-256 of step 4. Then it prints
   the repo, the tag, the file, the source, the SHA-256, the identity and
   the verifier.
6. **Unpack** into `DIR/.tmp-*` (DIR is
   `/usr/local/lib/pullgate/recipes`; the folders are made 0755 and must
   pass the check of rule 6; `OWNER/REPO` is made only after every check).
   The record names the source and its base URL when it is not
   source-github.
   A pax global header (as `git archive` writes) is skipped. Only regular files and folders, with
   clean relative names of `A-Za-z0-9_.+-` and `/`; no `..`, no absolute
   path, no setuid, setgid or sticky bit, no entry named like the record;
   one file at most 16 MiB, all at most 64 MiB, at most 1000 entries
   in at most 1000 folders. A
   file gets 0755 when it has an execute bit, else 0644. Then the
   manifest is read (unknown keys refused); its `version` must be the X.Y.Z
   of the URL (the attestation names the file, not the tag, so a signed
   tarball of an older release put into a newer one is refused here); and
   the programs of `requires` are looked up. Then the record `.pullgate-recipe.json` (the SHA-256 of
   the tarball and of each file) is written, and the folder is renamed to
   `X.Y.Z`. Any failure removes the temporary folder: nothing is written.
7. **A version folder that is there already** is used only if it, and
   everything in it, is owned by root, not writable by group or others,
   with no setuid or setgid bit, and its files are exactly the files of
   its record with the same SHA-256, for the same tarball; `requires` is
   checked again. Else the error
   says to move it away. When another fetch of the same version renames
   its folder first, the fetch removes its own temporary folder and uses
   that one, with these checks.

Section 20 sets an instance up from a recipe; section 21 updates it.

## 20. Bootstrap from a recipe (`pullgate bootstrap --recipe`)

```
pullgate bootstrap [--add] --recipe URL [--gh PATH] [--bundle NAME] [--signer-workflow PATH]
    [--replace-config] --instance NAME --repo URL [--branch B] [--known-hosts FILE]
    [--recipe-instance NAME] [--instance NAME2 ...]
```

It is section 17 with the config of each instance made from the recipe's
template. `pullgate add` (section 34) runs the same steps for one
instance after a tap, from a request file of root, with no root shell.
The order:

1. **Checks** of section 17 step 1, and the recipe URL (section 19 step
   1). `--apply` is refused with `--recipe` (the template names the
   programs). `--gh`, `--bundle`, `--signer-workflow`, `--replace-config`
   and `--recipe-instance` need `--recipe`. A `NAME.toml` that is there
   already must load (section 5) and have the same repo URL (and branch,
   if `--branch` is given): a kept config keeps its repo. Every
   placeholder value is checked (step 3).
2. **Fetch** (section 19, with the same flags). Inside it, before the
   rename of the new folder (or on a folder that is there already), every
   instance gets its config from its template (step 3). A failure writes
   nothing: no recipe folder, no user, no unit, no config.
3. **The template.** Each `--instance NAME` picks the instance of the
   manifest named by `--recipe-instance`, else the one named NAME, else
   the only one. Its template is TOML with the placeholders `@NAME@`,
   `@HOST@` (the host name), `@REPO_URL@`, `@BRANCH@` and `@RECIPE_DIR@`
   (the version folder), filled in one pass. For a kept config,
   `@REPO_URL@` and `@BRANCH@` are its own. Another `@WORD@` is refused,
   and so is a value with `"`, `'`, `\`, a newline, another control
   character, or a `@WORD@`. The filled template must be TOML with every key in lower
   case (`a-z`, `0-9`, `_`: the TOML decoder matches keys without case,
   so `Mode` would set `mode`; every config of pullgate refuses such a
   key). It must not set `mode`, `[repo] deploy_key`, `[repo]
   known_hosts`, `[repo] dir`, `[commands] check_user`, `[listener]`,
   `[github]`, `[instances]` (section 23), `approvers`, `approval_level`
   or the channels (section 30: who may approve is host config); it may set
   `[repo] url` and `branch` only to `@REPO_URL@` and `@BRANCH@`. pullgate
   then sets `mode = "ask"`, the repo URL and branch, `[repo] dir` (from
   `--repo-dir`, or that of a kept config), the deploy key and
   the known hosts (`NAME.key`, or the `--deploy-key` file, and
   `NAME.known_hosts` for an ssh URL, or
   those of a kept config), and `check_user` (`pullgate-check-NAME`, or
   that of a kept config). A kept config keeps its `[github]` block as it
   is (section 22), and its `approvers` and `approval_level`, so a
   rewrite never widens who may approve. In full, a rewrite of a kept
   config (`--replace-config`, `recipe update`, `recipe use`) keeps:
   - the repo URL, branch and folder, the deploy key, the known hosts
     and `check_user`;
   - the `mode`, but only `recipe update` and `recipe use` (step 7);
   - `approvers` and `approval_level`;
   - `on_failure = "pause"` (also when the key is not set: it is the
     default). An old `"rollback"` is not kept, so a `"pause"` of the
     template always wins;
   - each key of `[limits]` that the template does not set. When the
     template sets another value, the value of the template counts, and
     the output names the lost one. Two keys have a safe side:
     `refuse_symlinks = true` is always kept, and `allow_older = true` is
     not kept. The output names both, and an `allow_older = true` that
     is new;
   - `[listener] user`;
   - the four sandbox keys, with `check_sandbox = "systemd"` (section 11);
   - `[github]`, `[promotion]` and the `[[sink]]` blocks.

   Every other key comes from the template: `host`, the commands and
   their timeouts, `[watch]` and `[drift]`. The result must pass the checks of section 5,
   without the file checks. It is written with a header that names the
   recipe; comments of the template are not kept.
4. **Users, directories, units**, then the token and the pairing, as
   section 17. With `--add`, no token is asked and no pairing is done
   (root reads the stored token only to send a deploy key that this run
   made, section 17 step 4):
   `listener.toml` must pass the checks of the listener (owner, mode,
   keys) and `bot-token` must be there. It prints the number of
   approvers, the chat ID and the instances it keeps. `--add` takes no `--token-stdin` and no
   `--api-url`.
5. **Each instance**: the deploy key and the host keys for a new config
   (section 17 step 4), and the wait for `git ls-remote`.
6. **The setup** of each instance, if its manifest entry has `setup`:
   the program of the recipe with its arguments, as root, in the version
   folder, with only `PATH` (section 19's search path), `LC_ALL=C`,
   `PULLGATE_INSTANCE` and `PULLGATE_RECIPE_DIR`, at most 30 minutes, in
   its own process group (killed at the timeout). Its output goes to the
   console. A failure stops bootstrap: no config is written and no unit
   is enabled; the instance is off, or keeps the config it had. The error
   says so. Only after every setup passed are the state and the spool of
   each instance made (so a failed setup leaves no state behind).
7. **`NAME.toml`**, only after every setup passed. If there is none, the
   template's config is written (root, 0600). The header names the
   recipe and holds no date, so the same recipe with the same values
   makes the same file. If there is one and it differs, the diff is printed (`-` the file, `+` the recipe) and the
   file is kept; with `--replace-config`, the old one is copied to
   `NAME.toml.bak-YYYYMMDD-HHMMSS` (root, 0600) and the new one written.
   A new config is in `ask` mode, also when the old one was `auto`.
8. **The record**, only when `NAME.toml` is now the recipe's config (written,
   or the same; not for a kept config that differs: then an old record
   is removed, so status does not name a recipe the config may not be), in
   `/etc/pullgate/NAME.recipe` (root, 0644, TOML): the URL,
   `OWNER/REPO`, the version, the file, its SHA-256, the version folder,
   the instance of the manifest, the bundle and signer workflow flags,
   the value of `@HOST@`, the time, and `managed_by` (the manager that
   added it, section 23; only then). `pullgate status NAME` and
   `/status` show the recipe and its version from it (a line `recipe:`),
   or say that it cannot be read. It is information: no check of a run
   reads it.
9. With `--add`, `listener.toml` is written again only now, with every
   key kept and the new names added to `instances`, so the listener does
   not ask for an instance that is not set up. Then doctor and the
   enable (section 17 step 5).

## 21. Updates of a recipe (`pullgate recipe update`, `pullgate recipe use`)

```
pullgate recipe update NAME (--version X.Y.Z | --url URL) [--reinstall] [--gh PATH] [--dir DIR]
pullgate recipe use NAME X.Y.Z [--dir DIR]
```

Both run as root, on an instance that has a record `NAME.recipe`
(section 20); without one, the error says to run `bootstrap --recipe`.

- **The new version.** `--version X.Y.Z` makes the URL from the record:
  the same release folder with `vX.Y.Z`, and the same file name with the
  old version replaced by the new one. `--url URL` gives it whole. It
  must be a recipe URL (section 19) of the same `OWNER/REPO` as the
  record; another project needs `bootstrap --recipe --replace-config`.
- **A recipe of another release source.** When the record has no URL
  but `source` and `base` (an instance that a manager added through the
  source of its allow entry, section 23), both commands take the
  source, the base, the project and the file name from the record, and
  only the new version from the command: the file name is the record's
  with the old version replaced, as for a URL (a file name without the
  version is refused). The base, the project and the file are checked as
  for `recipe fetch --base` (section 31). The source must be in the
  catalog and pass `source.CheckCatalog`, for `use` too, so a source
  that the owner removed is never used again; source-github runs in this
  process, as for the manager. `update` fetches the new version through
  that source, with every check of section 19. `use` takes only a folder
  whose record of the unpack names the same source, base and file, and
  no URL (an unpack of an older pullgate has no file: move that version
  folder away and fetch it again; a fetch or an add uses such a folder
  as before, as the SHA-256 of the tarball binds it).
  `--url` is refused for such an instance. The record keeps the source
  and base of the add: a later edit of the manager's allow entry does not
  change them; to move the instance to another source, set it up again.
- **Forward only.** A version older than the record's is refused, by
  both commands and by `bootstrap --recipe`. The same version is refused
  by `update` unless `--reinstall`; for `use` it is nothing to do (exit
  0), so an `apply` that runs again does not fail. Nothing is written
  when it is refused.
- **`update`** fetches the new version with every check of section 19
  (the `--bundle` and `--signer-workflow` of the record).
- **`use`** downloads nothing: the version folder must have been
  unpacked by `recipe fetch`. It must pass the checks of a folder that is
  there already (section 19 step 7) against its own record of the
  unpack, which also names the URL it came from and the `--bundle` and
  `--signer-workflow` of the fetch (they must be those of the instance
  record); `requires` is checked again. A version has no leading zeros
  (`1.2.3`, not `01.2.3`), so one version has one folder.
- **The config** is made again from the new template (section 20 step
  3), before anything is written, with the same local values: the repo
  URL, branch, folder (`[repo] dir`), deploy key path, known hosts and
  check user of `NAME.toml`, the
  `@HOST@` and the recipe instance of the record. The `mode` of
  `NAME.toml` is kept (the owner may have set it), and so is all that
  section 20 step 3 lists, for example `on_failure = "pause"` and the
  `[limits]` that the template does not set. The output names each value
  of `[limits]` that is lost. The old `NAME.toml` is
  kept as `NAME.toml.bak-YYYYMMDD-HHMMSS`. Then the record is written
  again, with the `managed_by` it had. The recipe's `setup` does not run: it runs only at the
  bootstrap.
- **The compare.** Before they write, both compare `NAME.toml` and
  `NAME.recipe` with what they read at the start. When one of them changed, they
  write nothing and say so. They hold the recipe lock (section 17) from the
  compare to the last write, so of two updates at the same time one writes both
  files, and the other one says that they changed. `use` downloads nothing, so it
  takes the lock before it reads the two files: after a wait it goes on from what
  the other program wrote. They do not take the lock of the
  updates: `pullgate update` holds it while it waits for the network, and an `apply`
  that calls them has a time limit. Only when the config instance (section 38) is
  switched on, they compare and write both files in one hold of that lock, also
  when the record cannot be written and the old config goes back. `bootstrap
  --recipe` compares `NAME.recipe` in the same way before the setup, and with
  `--replace-config` also `NAME.toml` before it writes it.
- **Folders.** The folder of the version before is kept. A version
  folder of the same recipe that is older than that one is removed when
  no record in `/etc/pullgate` names it (by its repo and version, or its
  folder) and no `/etc/pullgate/*.toml` holds its path. When a record or
  a config cannot be read, no folder is removed.
- **From an `apply`.** Both take no instance lock, so an instance's own
  `apply` may call them while it holds the lock. When the config instance
  changes this instance at the same time, the two can wait for each other, but
  not for ever: the config apply gives up after 6 minutes (section 38). An
  example: `recipe fetch
  URL` (it prints the folder last), then a run of the new version's
  playbook from that folder, then `recipe use NAME X.Y.Z`. The new config
  counts from the next run; the `apply` that runs now is the old one.
  A rollback does not undo a `recipe use`: the config stays on the new
  version, and forward only keeps it there. A recipe's `apply` must be
  able to roll back with the new version's scripts.

## 22. GitHub deployments (`sink-github`)

The plugin `code6x.pullgate/sink-github` is a sink (section 28). It
records each apply, rollback, hold, broken state and cut-off of an
instance in the config repo on GitHub as a **deployment** with
**deployment statuses**. The repo's Deployments page then shows which
commit is live on which host, and since when. It is part of the pullgate
binary (`pullgate plugin sink-github`), and none of its code is in root's
part: root only queues the events.

```toml
[[sink]]
name = "github"
plugin = "code6x.pullgate/sink-github"
secret_file = "/etc/pullgate/NAME.github-token"
settings = { repository = "owner/config-repo", environment = "example-host" }
# for GitHub Enterprise or a test: api_url = "https://ghe.example.com/api/v3"
```

**The settings.** `repository` is `OWNER/REPO`. `environment` has the
rules of an instance name. It is required because hosts that follow one
repo often use the same instance name: with one environment, a `success`
on host B would make the live deployment of host A `inactive`. `api_url`
has the rules of the Bot API url: `https` only, or `http://127.0.0.1:PORT`
for tests. Any other key is an error. A bad setting rejects each event,
and `pullgate doctor` names it. When `[repo] url` is on GitHub, the config
checks that `repository` names the same repo, without case.

**The token.** A fine-grained token for the one repo, with only
Deployments: read and write, in `secret_file`. The file holds only the
token; one newline at the end is removed, any other space, control
character or character that is not ASCII is an error. It is owned by the sink's user (`pullgate-sink`),
mode 0600, not a link. Only the plugin reads it. It never goes to root's
state, the events, the listener, the spool, Telegram, a log line, an
error, `pullgate status`, or the environment of the commands.

**What is posted.** One event posts one status, and creates the deployment
first when the sink knows no deployment for it yet.

| event | posts |
|---|---|
| `apply_started` | create a deployment for the SHA, then `in_progress` |
| `applied` | `success` (a fix forward: "applied: the fix forward passed …") |
| `failed`, outcome `rolling_back` | `failure`, "failed: the rollback to the commit before starts" |
| `rollback_started` | create a deployment for the old SHA, then `in_progress` |
| `rolled_back` | `success` on the old-SHA deployment: the old SHA is live again |
| `broken`, outcome `rollback_failed` | `error` on the old-SHA deployment, "broken: the rollback failed; the host may be in a half state" |
| `failed`, outcome `held` | `failure`, "held: the host may be in a half state" |
| `failed`, outcome `broken` | nothing (the `broken` event that follows posts) |
| `broken`, outcome `fix_forward` | `error`, "broken: the fix forward failed" |
| `cut_off` | `error` on the deployment of the phase, "cut off: check the host" |

In the phases `boot` and `boot-rollback` (section 10) the deployment of
the step stays `in_progress` while the host waits for the reboot: the
step keeps its deployment, and health after the boot sends its `applied`,
`failed`, `rolled_back` or `broken`.

`pullgate status NAME --resume` that clears an apply in progress sends the
same `cut_off`. `auto` mode posts the same. All other events post nothing
and are accepted. So a skip, an expired or refused tap, "applied
already", a failed check, a check that found nothing, and a settling tip
post nothing. A create has `ref` = the full SHA, the environment,
`task: "deploy"`, `auto_merge: false` (GitHub never merges anything),
`required_contexts: []` (this records what the host did; it does not wait
for CI), `production_environment: false`, `transient_environment: false`,
and no payload. Statuses keep `auto_inactive` (true). Each description is
fixed text of at most 140 characters: never output of a command, never a
host name. There are two exceptions. The first is the summary (below). The
second is the approver: the create of an apply and
its status `in_progress` end with ", approved by NAME" when the event
`apply_started` names an approver ("pullgate apply, approved by
second-admin"). The plugin sends the name only when it has the form of an
approver name of `listener.toml` (`[a-z0-9][a-z0-9-]{0,31}`); else it
leaves it out. Everyone who can read the deployments of the repo reads
the name: for a public repo, everyone.

**The summary of an apply** (off by default). With `summary = true` in
the `[[sink]]` (section 28), the status that ends the apply (`applied`,
`failed`, `broken` after a fix forward) also has the counts of the
summary that the recipe wrote and root checked (section 11), and the names
of the failed steps: "held: the host may be in a half state; ok 5, changed 2,
failed 1, skipped 0: db : start". The names of the changed steps are not
sent: GitHub shows only this one line, and they do not fit. The plugin
checks the summary again, writes `_` for `@`, `#` and `://` (so a name is
no mention and no full link), and cuts the line at 140 characters. When GitHub refuses the text
(`422`), it sends the status again with the fixed text only. The token
needs no new right. Everyone who can read the deployments of the repo
reads the summary: for a public repo, everyone. The old `[github]` block
has no such key.

**The remote id.** The plugin answers a remote id for the deployment of
the event (section 28): `ID@TAG/STATE`. `ID` is GitHub's deployment id.
`TAG` is a hash of the API url, the repository and the environment: an id
of other settings is rejected, so a status never goes to another repo or
server after the settings change. `STATE` is the last status that GitHub
took. Within one deployment each state comes once, so an event that is
sent again after its answer was saved posts nothing a second time. A stop
after GitHub took a post but before the delivery saved the answer sends
it again: GitHub then shows one more deployment or one more status of the
same state.

**Order and crash safety.** The events are queued after the state save
of their step (section 28), so there is no event of a step that never
started, and a crash before the save leaves no open deployment behind: the
next start cuts off the apply in progress, and its `cut_off` closes the
deployment. Delivery runs outside the lock, after the step: so the
`in_progress` status may come on GitHub after the apply command has
started, and, in a long outage, long after it ended. The order of the
statuses is kept.

**The answers.**

| answer | result |
|---|---|
| `201` | accepted |
| `201` on a create whose answer is cut off | retry (GitHub may then show one more deployment, with no status) |
| no answer, a timeout, `5xx`, `429`, `401`, `403`, `404` on a create | retry, for up to 24 hours (section 28) |
| `404` on a status, `409`, `422`, `3xx`, any other code | rejected: the event is dropped, with a line in `pullgate status` |

A `401`, a `403` that is not a rate limit, or a `404` on a create means
the token is refused. The plugin then answers an `alert`, "the GitHub
token of instance NAME is refused: make a new one for REPO with
Deployments: read and write". `pullgate run` sends a new alert as a
Telegram notice, at most once a day for each sink (section 28). The answer
is read up to 64 KiB, and only the deployment id is taken from it. A
redirect is never followed: a renamed repo answers with one, and the
reason says "the repo moved". TLS 1.2 or newer, no proxy (as in section
19), and no idle connections. GitHub's answer text is never logged or
shown: the reason has the HTTP code and fixed text, because `/status`
sends it to Telegram. A GitHub problem never changes the apply, the health
check, the rollback, the state or the messages.

**`pullgate doctor --github`** runs the plugin's `check`: a GET of the
repo and of one deployment, with the token. It writes nothing to GitHub.
Without `--github`, and from Telegram (`/doctor`), it is not run.

### The old `[github]` block

Before the plugin, the deployments were part of root's code, set with a
`[github]` block. That block still works until 2027-06-30:

```toml
[github]
repository = "owner/config-repo"                # required
environment = "example-host"                    # required: one per host
token_file = "/etc/pullgate/NAME.github-token"  # required
api_url = "https://api.github.com"              # optional
```

The config reads it as a `[[sink]]` named `github` of sink-github, with
`token_file` as `secret_file` and the other keys as settings. A
`[[sink]]` of sink-github, or one named `github`, next to a `[github]`
block is an error: one instance never has both, so the old sink is the
only one of sink-github that runs as root.
`pullgate deliver` runs this sink as root, not as `pullgate-sink`,
because the old token file is owned by root; this is the trust of the old
code, and it reads the token file only after the checks of a root secret
(owned by root, mode 0600, not a link, and in folders that only root can
write; `pullgate doctor` checks the same). It is the
pullgate binary itself, pinned to its own SHA-256 (section 27). The
checks of the old block stay: when `[repo] url` is on GitHub
(`git@github.com:owner/repo`, `ssh://git@github.com/owner/repo` or
`ssh://git@ssh.github.com:443/owner/repo`, with or without `.git`), it
must name the same repo, without case. A bad token file no longer stops
the instance: like any sink problem, it is a retry and a line in
`pullgate status`.

`pullgate doctor` names the old block and prints the steps and the exact
`[[sink]]` that replaces it: make the user `pullgate-sink` and copy the
token to `/etc/pullgate/NAME.sink-github-token`, owned by it, mode 0600
(the old file stays root's, so the old block works until the edit); then,
in one edit, remove the `[github]` block and add the `[[sink]]`; then
remove the old token file when no other instance names it. The copy
never overwrites a file that is there already (and when the old file has
the new name, the copy gets another one). The events and the delivery are the same before and
after.

The old queue, `/var/lib/pullgate/NAME/github/queue.json`, is no longer
read. Posts that waited in it when pullgate was updated are not sent.
`pullgate-deliver@.service` has `ProtectHome=yes` and `PrivateTmp=yes`:
a token file under `/root`, `/home`, `/run/user`, `/tmp` or `/var/tmp` is
hidden from it, and `pullgate doctor` says so, and prints no migration for it. Keep it in `/etc/pullgate`.
When the old token file fails its checks, doctor prints no `chown` or
`chmod` advice for it (on a link it would change the target): it says to
write the token to a new file.

**Recipes.** The `[github]` block and every `[[sink]]` are host config.
Every command that writes `NAME.toml` from a recipe template keeps them
as they are. A template with a `[github]` block or a `[[sink]]` is
refused, like one that sets `mode`.

**Promotion** (section 26) reads the deployments of another environment
before a question. Root does not read GitHub for it: `pullgate run` asks
the sink of sink-github with the optional `promotion` operation of the
sink contract (section 28), and sink-github reads GitHub as its own user
with its own token. So an instance with `[promotion]` migrates like any
other: `pullgate doctor` prints the `[[sink]]` that replaces the old
block. A GitHub that cannot be read makes the tip wait; a refused token
is a notice at most once a day.

**Windows.** Not supported yet: a `[github]` block or a `[[sink]]` is a
config error there.

## 23. Add instances from git (a manager instance)

After the first install of pullgate, the owner adds an instance the way
a config changes: a pull request in the **host repo**, a merge, `/check`
(or the timer), and a tap on Apply (code6x/pullgate#79). No login to the
host is needed, for any recipe whose setup needs no secret placed by
hand. Updates are not part of this: an instance's own `apply` updates
its recipe (section 21). A manager only **adds** instances.

For one instance with its own repo, and no manager, `/add` (section 34)
asks about a request file that root wrote, and adds the instance after a
tap.

**The host repo** has one folder for the manager, with only
`instances.toml`, and one folder per instance with its data
(`example-app/…`). All instances of the host use this one repo and one
deploy key (`[repo] dir`, section 5).

**The manager** is an ordinary instance on the host repo with `dir` set
to its folder, and an `[instances]` block. Its `check`, `summary`,
`apply` and `health` are pullgate's own `pullgate instances check`,
`summary`, `apply` and `health`. The names: the issue's proposal, kept;
"instances" is what the commands work on, and "manager" names the one
instance that does it.

```
pullgate bootstrap --manager [--add] [--token-stdin] --instance NAME --repo URL
    [--branch B] [--repo-dir DIR] [--known-hosts FILE] [--deploy-key FILE]
    [--gh PATH] [--allow OWNER/REPO ...] [--allow-test-server]
```

It sets the manager up as root: the only step of the host that needs a
root shell after the first install. (One instance can also be added with
no root shell: `/add`, section 34, from a request file of root, or with
the opt-in `[add] telegram`, from the chat.) On a new host it pairs, as section
17; on a paired host, `--add`. It takes one `--instance`, no `--apply`
and no `--recipe`; the folder is `--repo-dir`, by default the instance
name. Before anything is written it checks gh as `recipe fetch` does
(section 19 step 2), and that a kept `NAME.toml` is a manager. It writes:
`mode = "ask"`, `on_failure = "pause"`, the four commands, `check_user =
"pullgate-check-NAME"`, `apply_timeout = "60m"` (a setup alone may take
30 minutes), and `[instances]` with an `allow` entry for each
`--allow`, and `gh` only when `--gh` is given. `--allow-test-server` (`test_server = true`) is only for tests
with a fake release server.

```toml
[instances]
# gh = "/opt/gh/bin/gh"   # optional; gh 2.93.0 or newer, a file of root
allow = [
  { repo = "OWNER/REPO", signer_workflow = ".github/workflows/release.yml", min_version = "X.Y.Z" },
  { repo = "OWNER/OTHER", source = "example.tools/source-folder", base = "https://files.example.com/releases" },
]
test_server = false       # only tests: recipes on http://127.0.0.1:PORT
```

With no `gh`, the manager picks gh by the rule of section 19, step 2:
the host's `/usr/bin/gh` when it passes, else the pinned gh that
`install.sh` keeps. Decision (code6x/pullgate#160): `gh =
"/usr/bin/gh"`, which `bootstrap --manager` wrote before, is read as no
`gh`. It meant "the host's gh", and the rule still uses that gh when it
passes; on a host that loses its gh, the kept copy now works instead
of a failed add. Another path keeps its meaning.

`signer_workflow` defaults to `.github/workflows/release.yml`;
`min_version` is optional. **The host config of the release sources**
is the allow list: `source` is the release source of the project's
recipes (a plugin ID of the catalog, section 31; default
`code6x.pullgate/source-github`), and `base` its base URL (`https://`
with a host and an optional path, no user, query or trailing `/`;
default `https://github.com`; `http://127.0.0.1:PORT[/PATH]` only with
`test_server = true`). The verifier policy of each entry is the signer
workflow of `repo` on GitHub (section 29), and `min_version` the
minimum version. A source needs no credential for now (contract 1 has
none, and source-github sends no token); a credential file will be a
key of the entry, a file of the source's user that root never reads,
as `secret_file` of a sink (section 28). A bad `source` or `base` is a
config error; the error does not show a bad base, which may hold a
password. A repo twice, a bad workflow or version, or
`[instances]` without `[repo] dir` is a config error. A recipe's
template may not set `[instances]` (section 20), so only `bootstrap
--manager` and root make a manager. A host has one manager:
`bootstrap --manager` refuses a second one, and `pullgate doctor` shows
two as a problem (both could decide that one name is free).

**`instances.toml`** is data only:

```toml
[[instance]]
name = "example-app"
recipe = "https://github.com/OWNER/REPO/releases/download/vX.Y.Z/FILE.tar.gz"
sha256 = "…the SHA-256 of FILE, 64 hex digits in lower case…"
recipe_instance = "example"   # optional: --recipe-instance
```

Or, instead of `recipe`, the release names it:

```toml
[[instance]]
name = "other-app"
project = "OWNER/OTHER"
version = "X.Y.Z"
file = "FILE.tar.gz"
sha256 = "…"
```

An entry never chooses the release source or its base: there is no
such key (an unknown key is refused). Both come from root's `allow`
entry of `project`, so a commit can only pick a release of a project
that root allows, from the source that root names. A `recipe` URL is
for a project on source-github at `https://github.com` (or the `base`
of its entry, a test server); for a project whose entry names another
source or base, the URL form is refused. With `test_server = true` and
no `base`, a URL on any `http://127.0.0.1:PORT` is taken, as before
(only for tests: the pinned SHA-256 and the signer still hold).

**The rules** (`instances.Decide`). Only entries that are new since the
applied commit are acted on (before the first apply, every entry is
new): an entry records an add, not the running version. The commit is
refused, and no question is asked, when:

- `instances.toml` is missing, does not parse, has an unknown key (also
  `allow`: the allow list is root's) or a key not in lower case, or is
  larger than 64 KiB;
- an entry has a bad name, a name twice, a recipe URL that is not of
  section 19 step 1 (or both `recipe` and `project`, or a bad `project`,
  `version` or `file`), a SHA-256 that is not 64 hex digits in lower
  case, or a bad `recipe_instance`;
- an existing entry changed (its URL, SHA-256 or `recipe_instance`;
  the error names a changed project);
- an entry was removed while its instance is on the host (the error
  says how to remove one by hand; an entry whose instance was removed
  by hand may be removed, and is not added again);
- more than one entry is new;
- a new entry would act on a folder that another instance acts on
  (its name is the `[repo] dir` of another config, or a folder above
  it), or its name has a state or spool folder left from an instance
  removed by hand (move them away first);
- a new entry has the manager's own name, the name `listener`, or the
  name of an instance on the host that this manager did not add (a name
  this manager added is a new try of an add that failed late, and is
  allowed only with the URL (or the project, version, file, source and
  base), the SHA-256 and the `recipe_instance` of its record);
- its recipe is not of an `allow` entry, is older than its
  `min_version`, is on a test server without `test_server`, or is a
  URL for a project whose entry names another source or base.

On Apply, root gets the recipe through the source of the entry: in this
process for source-github, else through the catalog: `source.CheckCatalog`
checks its entry first (a source, `fetch` as root), and the caller
checks the plugin file (its owner, mode and SHA-256) before each call
(section 27). A source that is not in the catalog adds nothing. The recipe is then checked as `recipe fetch` checks it, with
the pinned SHA-256. The record `NAME.recipe` of an instance added
through another source has no URL but `source` and `base`. `pullgate
recipe update` and `recipe use` of such an instance go through that
source again (section 21). So the name form is
only for a project whose entry names a `source` other than
source-github; with source-github (any `base`) an entry gives the URL. The question shows the source
and base from root's allow list at the time of the question; on Apply,
root reads its allow list again. Only root can change it in between,
and the recipe must still have the pinned SHA-256 and the signer of
the entry.

A commit that changes no entry (for example a comment) is "nothing to
apply" (section 7 step 7: exit 3): no question.

**The view of the host.** `check` and `summary` run as the check user,
which cannot read the 0600 configs. So root's run writes
`trees/p-*/run-instances.json` (0444) and gives its path in
`PULLGATE_INSTANCES_FILE`: the manager's name, its allow list, its
`test_server`, the instances this manager added (`managed_by` in their
records, with their URL, SHA-256 and recipe instance), every instance
name of the host (`NAME.toml` files and `listener.toml`), the `[repo]
dir` of each config, and the names left in the state and spool folders
with no instance. A record that cannot be read stops the run (fail
closed). `apply` and `health` never read that file: they make the view
again from root's own files and decide again (THREAT-MODEL.md T3).

**`check`** exits 0 for an add or a removed entry, 3 for no change, and 1
with the reason on its last line for a refusal: the notice of a failed
check shows it. **`summary`** prints the add as a `WARN:` line, so the
question shows it at the top:
`⚠ add example-app: OWNER/REPO vX.Y.Z (its setup and apply run as root)`,
then the file, the pinned SHA-256, the recipe instance, the signer and
the data folder.

**`apply`** (root) refuses unless the config is a manager in `ask` mode
with `on_failure = "pause"` (in `auto` mode a merge would bring root code
with no tap; there is no rollback of what a setup did as root). Then it
decides again (above). For the new entry it runs `pullgate bootstrap
--add --recipe` (sections 17 and 20) in its own process, with: the host
repo and branch of the manager, `--repo-dir NAME`, the manager's deploy
key (`--deploy-key`) and known hosts, the manager's `gh`, the signer
workflow of root's allow entry, and the pinned SHA-256: the fetch refuses
a tarball with another SHA-256 before anything is written. The record of
the new instance gets `managed_by = "MANAGER"`. Bootstrap takes the lock
of the updates around its shared writes, and never an instance lock
(section 17), so it cannot wait for the manager's own lock. It writes
the units only when the running binary is the installed one, and doctor
checks only the new instance and the listener. `apply` writes one line
for the owner to `PULLGATE_REPORT_FILE`: what it added, or why the add
failed.

**A failed add** (a failed setup, a refused key, doctor) is held, as
every failure with `on_failure = "pause"`. Bootstrap is safe to run
again. To try again from the phone, commit any change to the manager's
folder (a comment line is enough): the entry is still new since the
applied commit, so the new commit is asked. `/ask_again` refuses a held
SHA (section 9).

**`health`** (root) checks only the instance that this commit added: its
config is valid, its record names this manager, and `systemctl
is-enabled` and `is-active` pass for `pullgate-run@NAME.timer` and
`pullgate-apply@NAME.path`. No network. A commit that adds nothing has
nothing to check.

**The apply unit** runs it as root: it must allow `useradd`, writes to
`/etc/pullgate`, `/etc/systemd/system`, `/usr/local/lib/pullgate`, the
state and spool folders, and `systemctl`. The unit of contrib/systemd
allows all of them; a hardened drop-in for the manager must too.

**`pullgate status`** of a manager shows `manager:` (its folder and the
allowed projects); of an added instance, `added by:`. **`pullgate
doctor`** shows a manager in `auto` mode, with `on_failure = "rollback"`,
or with a missing or too old gh as a problem, and an empty allow list or
`test_server` as a note.

**Out of scope:** updates (each instance's own job); removing an
instance (by hand); instances that do not come from a recipe; instances
made by hand before (they stay and are not managed); other forges than
GitHub; the first install of pullgate; Windows (a manager is refused
there).

## 24. The recipes that pullgate ships (`contrib/recipes/`)

pullgate's core stays a small gate ([docs/architecture.md](docs/architecture.md)).
The "how" of common deploys comes as recipes in pullgate's own releases.
They follow sections 19 to 21 like any other recipe. The frame:

- **Folder.** `contrib/recipes/NAME/`: the manifest, the template
  `NAME.toml.in`, the scripts, a `README.md`, and `settings.schema`.
  Shared code is in `contrib/recipes/lib/`; the build copies it into each
  tarball as `lib/`, because a tarball holds only plain files.
- **Release.** `contrib/recipes/build.sh VERSION DIST` packs the files
  that git tracks as `pullgate_X.Y.Z_recipe_NAME.tar.gz`, writes the
  version into the manifest, and fixes owner (0), mode (0755 or 0644, by
  the execute bit in git) and time (the last commit). `release.yml` runs
  it in the build job, so the tarballs are in `SHA256SUMS` and in the
  attestation. The publish job also uploads the bundle as
  `pullgate_X.Y.Z_recipe_NAME.sigstore.json`, the default name of
  `recipe fetch`, and runs `gh attestation verify` on each recipe with
  it. `install.sh`, `install.ps1` and `/update` pick their own tarball by
  its exact name, so these files do not change them. CI runs the same
  build on each pull request.
- **Host settings.** `/etc/pullgate-recipes/NAME/settings.toml` (NAME:
  the instance). Not in `/etc/pullgate`: `recipe update` and `recipe use`
  write `NAME.toml` again and read `/etc/pullgate/*.toml`, and the check
  user must read the settings. The scripts check the file and its folders
  as section 4 says (owned by root, not writable by group or others, no
  symlink), with a root-only parent sticky folder allowed above. The file
  holds no secret; a secret is its own 0600 file of root that only
  `apply` and `health` read. `lib/settings.awk` parses it as data (one
  level of `key = value`; an unknown key, a key twice or a wrong type is
  an error). The defaults are in `settings.schema`. `setup` writes a
  default file when there is none.
- **Programs** of the settings are absolute paths, checked before each
  use: a regular executable file of root, not writable by group or
  others, in safe folders; a symlink on the way must be root's. Base
  tools (`awk`, `cp`, `stat`, ...) come from the fixed `PATH` of
  section 11. In tests, `PULLGATE_RECIPE_TEST_UID` makes the test user's
  files count as "not root's"; pullgate never passes it, because a
  command gets only the variables of section 11.
- **Rules.** `check` and `summary` read the tree as data only. `apply`
  runs every rule of `check` again as root before it changes anything,
  because `check` is not trusted (THREAT-MODEL T3). `PULLGATE_REPORT_FILE`
  is written only when it is set (`pg_report`), so a rollback never fails
  on it.
- **Warnings.** The question shows at most 10 `WARN: ` lines (section 12).
  `lib/warnlines.py` gives each warning a rank (root on the host or the
  cluster, or deleted data, first), sorts them, and joins those of one
  kind when there are more than 10, the least bad kinds first. The
  `ansible`, `flux`, `migrate` and `quadlet` recipes use it; `compose` has
  its own join, with the same ranks for host paths. The fixed lines of
  `migrate` stay first.
- **Tests.** `contrib/recipes/recipes_test.go` builds the tarballs with
  `build.sh`, runs the scripts with the environment of section 11 and
  fake tools, and takes a tarball through `recipe fetch` from the fake
  release of `internal/recipe/recipetest`. CI runs ShellCheck on the
  scripts.

The recipes: `compose` ([contrib/recipes/compose/](contrib/recipes/compose/README.md)):
images pinned by digest; `check` refuses `build:`, `include:`,
`extends: file:`, an image with no digest, paths that leave the tree, and
a volume that binds a relative path, before any compose tool reads the
files, and `$` outside a few keys. With `require_healthcheck`, each service
in each file must have a health check with a test. `disable: true`
does not count as one, and a list must start with `CMD` or `CMD-SHELL` as
plain text: `NONE` there, also from a variable, turns the check off.
`test: NONE` as text is refused too: it runs a command named `NONE`.
`summary` warns for every option of a
named volume that brings in more than its own folder, and for `runtime`,
`gpus` and `annotations`;
`apply` checks again, copies the tree to a new folder
`/var/lib/pullgate-compose/NAME/SHA-TIME-PID/`, checks the copy, pulls,
moves `current`, and runs `up --pull never`. `health` waits for every
service that compose starts. It leaves one out only when `profiles`,
`scale` or `deploy.replicas`, joined over the files and `extends:` as
compose does it, turn it off; in an unclear case it waits.

`quadlet` ([contrib/recipes/quadlet/](contrib/recipes/quadlet/README.md)):
Podman Quadlet files at the top of the repo, images pinned by digest;
`check` refuses `AutoUpdate=` (with any value, and the auto update
label), `Pull=` other than `missing` or `never`, relative host paths,
`ServiceName=`, `Alias=`, `.kube`, `.build` and `.image` files, and a
file or unit name that the host or another instance uses; `apply` checks
again as root, pulls each digest, stops the units that are gone, writes
the files to `/etc/containers/systemd/pullgate-NAME/`, reloads systemd
and restarts what changed. `/var/lib/pullgate-quadlet/NAME/owned` lists
the files of each instance. It names a new file before the file is
written, and a removed one until the file is gone, so the next apply or
rollback also cleans up after an apply that stopped half way. A stop that
fails is fine only when systemd does not know the unit or refuses its file,
and the unit does not run. A unit of that name from another source is not
stopped. An `owned` list that cannot be read stops the apply. Apply also
starts inactive and failed units.
Before installing files, root saves starts and restarts in `pending` next
to `owned`. It clears each successful action. The next apply includes
unfinished actions for units still in the tree.

`ansible` ([contrib/recipes/ansible/](contrib/recipes/ansible/README.md)):
the playbooks of the repo, on the host itself. `check` and `summary` run
no Ansible program (each one loads code from the tree); they read the
YAML as data: which playbooks may run, which vars keys changed (values
only with `show_values = true`), and `WARN: ` lines for code that
Ansible loads from the tree. `apply` checks again as root, uses a private
temporary folder and its own `ANSIBLE_CONFIG`, runs `--check --diff`
first, then the real run; never `ansible-galaxy`. Its summary (section
11) has the counts of the play recap and task names as the YAML files of
the commit write them, never text of Ansible's output: Ansible fills in
the variables of a task name too. The template sets `on_failure =
"pause"`.

`flux` ([contrib/recipes/flux/](contrib/recipes/flux/README.md)): Flux
on Kubernetes. The gated `GitRepository` and its `Kustomization` objects
are made by hand, outside the repo. `check` reads the kustomization files
as data first and refuses a remote base, an absolute path, a path out of
the tree, `helmCharts:` and plugins before `kustomize build` runs (with
no Helm, no plugins, no exec, `LoadRestrictionsRootOnly`, no cluster
access); then it refuses the gated objects in the build, and every
source that is not pinned (a `GitRepository` without `ref.commit`, an
`OCIRepository` without a digest, a `Bucket`, a chart without one exact
version; the full list is in the recipe's README and THREAT-MODEL.md
T32). `apply` checks again as root, checks the live gated objects and
that the instance config has no `[repo] dir`, patches `spec.ref.commit`
with the full SHA, and reconciles; `health` waits until the source and each
Kustomization are Ready at that SHA. The template sets
`on_failure = "pause"`.

`bootc` ([contrib/recipes/bootc/](contrib/recipes/bootc/README.md)):
the OS image of an image-based host, one line `NAME@sha256:DIGEST` in
`bootc-image`. `check` refuses anything else and a name that is not in
the host's `allowed_images`; `apply` checks again as root, stages the
image (`bootc switch`, with `--enforce-container-sigpolicy` by default,
or `bootc rollback` in a rollback when the old image is bootc's rollback
deployment), checks the staged digest, and exits 10: an apply that ends
with a reboot (section 10). `health` checks the **booted** digest, and
after a boot that the system is `running` and the `post_boot_units` are
active. The template sets `reboot` and `on_failure = "rollback"`.

`migrate` ([contrib/recipes/migrate/](contrib/recipes/migrate/README.md),
[docs/database-migrations.md](docs/database-migrations.md)): database
migrations. The recipe knows no tool: each tool is an **adapter** behind
a fixed contract (`pullgate-migrate-adapter/1`: `describe`, `inspect`,
`up`, `status`; one JSON request on stdin, one JSON result on stdout).
dbmate, golang-migrate and Atlas are shipped adapters (`adapters/NAME`,
pinned with the tarball); an outside adapter is an absolute path in the
host settings, checked like any program once per command, and against
`adapter_sha256` before each call, so a commit can never choose or change
it. (For a shipped adapter, `adapter_sha256` covers only `adapters/NAME`,
not the `kit.py` and `lib/` files it imports; the tarball pins those.) `inspect`
runs as the check user, with no database URL, and reads the trees as
data only. The recipe keeps the rules that are the same for every tool:
an applied migration may not change or go (it compares the IDs and the
SHA-256 of `inspect` for the old and the new tree; a repeatable one only
with `allow_repeatable_changes`), no migration out of order, the fixed
`WARN: ` lines first ("no backup", code migrations, changed repeatable
migrations), and `summary_required`. `apply` fails at once in a
rollback, refuses an instance config with another `on_failure` than
`"pause"`, checks again, makes a backup (a failed backup migrates
nothing), then calls `up` with only the approved IDs and the URL in
`PULLGATE_DB_URL`. `up` refuses before any change when the tool would
run another ID, or when the database has an approved ID already (only on
the first apply, when every migration is approved, does that count as
"already applied"). Any result of `up` that is not a clean success or a
clean refusal is uncertain: the SHA is held, and the report says that the
database may have changed. The URL is in a root-only file that the check
user never reads. `conformance/suite.py` is the conformance suite that
every adapter passes; CI runs it on the shipped ones. Backups are
adapters too (`pullgate-migrate-backup/1`: `describe`, `preview`,
`create`, `verify`, `prune`): `postgres`, `mysql`, `sqlite` and `command`
are shipped (`backups/NAME`), an outside one is a path pinned by
`backup_sha256`. `create`, then `verify`, run before `up`; if either
fails, nothing is migrated. The receipt goes into the report and the
recipe's state (`state_dir`), and a receipt that holds the URL, its
password or a token is refused first. `backup = "none"` gives the first
`WARN: ` line of the question. `conformance/backup_suite.py` is their
suite.

The MySQL backup requires a TCP host and refuses socket URLs. The dump
uses TCP, and the printed restore command asks for TCP, even for
`localhost`: the client could otherwise ignore the port and use a
different server on the local socket.

## 25. The drift report (`pullgate drift`)

pullgate knows which commit it applied. The drift report says whether the
host **still** matches it: a person edits a file by hand, a package update
changes a service, a container is stopped. It only reports. It never
fixes, and it changes nothing on the host (code6x/pullgate#84).

**Drift** means: the drift command says that the host differs from the
applied commit.

### The drift command

Two optional keys of the instance config, and one limit:

```toml
[commands]
drift = ["/usr/local/sbin/config-drift"]   # optional; runs as root on the applied tree
drift_timeout = "15m"                      # the default

[limits]
drift_notices_per_day = 3                  # the default
```

- It is a command like the others (section 11): an argv list, an absolute
  program, a gate file (section 4). It gets the environment of section 11
  with `PULLGATE_SHA` and `PULLGATE_TREE` set to the **applied** SHA and a
  fresh tree of it (with `[repo] dir`, of its folder),
  `PULLGATE_OLD_SHA`, `PULLGATE_OLD_TREE` and `PULLGATE_CHANGED_FILES`
  empty, and `PULLGATE_DRIFT=1`. There is no `PULLGATE_REPORT_FILE`. Its
  working directory is the tree.
- Exit status, as `diff(1)`: **0** no drift; **1** drift, and its output
  says what; **anything else**, a timeout or a signal: the drift command
  failed.
- Its output is cut and cleaned like the output of a failed `check`
  (section 7, step 7: the last 10 lines, at most 1500 characters, `NEW`
  for the tree path), and shown only as code (section 12).
- It must print **stable** text: no times, no counters. pullgate compares
  the text with the last notice to know whether a drift is new.
- It must **only read**: use `--check`, `config`, `inspect`,
  `is-active`, `cmp`. A recipe may ship a drift command: the `ansible`
  recipe has `drift`, a `--check --diff` of the applied commit that prints
  one sorted line `PLAY / TASK` per changed task, with the names as the
  repo writes them: Ansible fills in the variables of a name, so its own
  output could show a value.
- Its output **leaves root's trust zone**: it goes to an outbox file that
  the listener user can read, and to Telegram. The drift command runs as
  root and can read every file, so it must print names and short facts
  ("policy.toml differs"), never the content of a host file, which may
  hold a secret that someone put there by hand.
- `drift_timeout` is at most 25 minutes: the unit stops a run after 30,
  and an apply that comes during a drift run waits for the lock (section
  9) until the drift run ends. A tap near the end of its time limit may so
  come too late and be refused as expired (fail closed).

### One drift run

`pullgate drift NAME` is started by `pullgate-drift@NAME.timer` (every
hour, with a random delay). The timer is optional: enable it when
`drift` is set. `pullgate units` carries both units, so `bootstrap` and
`/update` install them as the others.

1. Read the config. No `drift` command: log it and exit 0.
2. Take the instance lock **with no wait** (section 7). The lock file is
   opened read-only: `flock` works on it, and the state directory is
   read-only in the unit. Busy (a run or an apply): log "busy" and exit 0.
   So a drift run never sees a host in the middle of an apply. A missing
   lock file means that no run was ever made: nothing is applied. (The
   file may be there before the first run: the host check and `/reboot`
   make it, sections 32 and 33. Then step 3 finds no applied SHA.)
3. Do nothing, with a log line `not checked: …`, when: the pause file
   exists, `mode = "off"`, there is no applied SHA, an apply is in
   progress, the instance is broken, or a SHA is held. In these cases the
   owner knows already that the host may differ.
4. At most one drift run per 10 minutes, by root's own clock (`run_at` in
   the drift record), whatever the timer says; also when the clock went
   back by less than 10 minutes. (A clock that went back further allows
   one run at once; then the limit holds again.)
5. Save the time of the run, with the result `started`: a run that is
   stopped or killed never reads as "no drift". Export a fresh tree of the applied SHA into
   the trees folder (section 6), run the drift command as root with
   `drift_timeout`, and remove the tree. On the timeout the whole process
   group is killed.
6. Write the drift record, and send a notice when the rules below say so.

As root, `pullgate drift` runs only in `pullgate-drift@.service` (the unit
sets `PULLGATE_DRIFT_UNIT=1`); a run by hand is refused with the fix
`systemctl start pullgate-drift@NAME.service`, so the drift command never
runs as root outside the read-only unit. The tree is exported as for an
apply (section 6): with `refuse_symlinks`, a symlink out of the tree is a
failed drift command. Of the output, the last 64 KiB are kept.

`pullgate drift` never writes `state.json`, never asks a question, never
applies, never touches `refs/pullgate/*`, and queues no event (it
leaves the events of section 28 alone). A test compares the bytes of every
file in the state directory before and after drift runs.

### As which user, and why

**The drift command runs as root, in a unit whose file system is
read-only** (`pullgate-drift@.service`).

- **Root**, because drift lives in root's places: files under `/etc`,
  units, container state, package state. As the check user most of it is
  not readable, and the report would say "no drift" when there is one.
- **This adds no trust.** The drift command runs only on the **applied**
  commit: code that the owner approved, and that `apply` ran as root
  already. It never runs on a new commit (that is `check`'s job, as the
  check user). So rule 3 holds.
- **Read-only**, so that "it changes nothing" is true for files, not only
  a promise. The unit has `ProtectSystem=strict`, `ProtectHome=read-only`,
  `PrivateTmp=yes`, `PrivateDevices=yes`, `ProtectKernelTunables=yes`,
  `ProtectKernelModules=yes`, `ProtectKernelLogs=yes`,
  `ProtectControlGroups=yes`, `ProtectClock=yes`, `NoNewPrivileges=yes`
  and `KillMode=control-group`. A root process can undo these mounts, so
  the unit also has `SystemCallFilter=~@mount …` and a
  `CapabilityBoundingSet=` without `CAP_SYS_ADMIN`: it keeps `CAP_CHOWN`
  and `CAP_FOWNER` (to give each outbox file the listener's group,
  section 4), and `CAP_DAC_OVERRIDE` (to read files of other users). It
  has no `CAP_DAC_READ_SEARCH`, and `open_by_handle_at` is filtered: with
  them, a file of a read-only path could be opened through a writable
  one. It also has `RestrictNamespaces=yes` and
  `RestrictAddressFamilies=`. `ProtectSystem=strict` alone leaves
  `/dev`, `/proc` and `/sys` writable; the `Protect…` settings close them.
  The only writable paths are the drift folder of the instance, its
  trees folder and its outbox. `state.json` and the clone are read-only
  there: not even pullgate's own state can change in a drift run. The CI
  test `test/units/full-loop.sh` runs a drift command that writes to
  `/etc`, remounts `/` and writes to `/proc/sys` under the real unit:
  each try fails, and the drift is still recorded and sent.
- **What is left** (THREAT-MODEL.md T31): a read-only file system does
  not stop a command that asks a daemon over its socket (systemd,
  dockerd, podman) to change something. A drift command must only read.
  The unit cannot block those sockets without making the drift command
  blind.

Other choices, and why not: the check user (blind, above); a new
unprivileged drift user (the same problem, and one more user to set up);
root with the light sandbox of the apply unit (a mistake in a drift
command, for example a run without `--check`, would change the host).

### The notices

- **One notice per new drift.** The drift record keeps the SHA-256 of the
  cleaned output, and the applied SHA, of the last drift notice. A notice
  goes out when the drift command exits 1 and the hash or the applied SHA
  differs from the last one that was sent. The same drift on the next run
  sends nothing. A failed run in between does not change this.
- **Drift is gone**: one short notice, when a run exits 0 after a drift
  that was sent.
- **The drift command failed**: one notice per day at most, with the end
  of its output.
- At most `[limits] drift_notices_per_day` (default 3) notices in 24
  hours, of all three kinds. A drift that was not sent because of the
  limit is sent by a later run, when the limit allows.
- The notice:

  ```
  pullgate on <b>HOST</b>, instance <b>NAME</b>
  ⚠ Drift: the host differs from the applied commit <code>SHORT SHA</code>.
  <pre>output of the drift command</pre>
  Found: 2026-11-28 10:00 UTC
  ```

  `Found` is when this drift (this text, on this applied SHA) was first
  found.

### "Apply the same commit again" (`[drift] reapply`)

Putting the host back may be wanted or not, depending on the setup. So it
is an option of the host config:

```toml
[drift]
reapply = "off"   # the default: the notice only reports, with no button
# reapply = "ask" # the notice has the button "Apply the same commit again"
```

`"ask"` needs `[commands] drift`. With it, the drift notice (only the one
for a new drift, not "drift is gone" or a failed command) is an outbox
message of kind `drift` (section 8), whose button works for 24 hours.

- **The button is a request, not an approval.** A tap makes the listener
  write the request file `check/reapply` with the approver who tapped
  (section 9), as `/check` does. The listener keeps no code.
- **Root then asks the normal question.** `pullgate run` (started by the
  path unit) takes the request with the checks of a check request, after
  the normal run, so a new commit comes first. It asks only when **all**
  of these hold, else it replies why and asks nothing:
  - `reapply = "ask"` (with `"off"`, a request is logged and dropped);
  - root's own drift record says that the last drift run found a drift on
    the **applied SHA**, and it is not older than 24 hours;
  - the instance is not paused, off, broken or held, no apply is in
    progress, and no question is open;
  - `questions_per_day`, and one request per minute (`reapply_at` in
    `state.json`, by root's clock).
- The question is a normal question (code, buttons, time limit, the rules
  of section 9), with `"reapply": true` in `state.json`, the head line "⚠
  This commit is applied already. The host differs from it (drift found at
  TIME). Apply runs it again.", "Apply this commit again?", and the drift
  output (as code) instead of the commits and the files. It sets no SHA
  mark. A later run keeps it open while the branch tip is the applied
  commit; a new commit replaces it, as any question.
- **In `auto` mode** this asks too: nothing is applied again by itself (as
  in the broken state, section 10).
- **The button is not lost.** The listener forgets a notice after its tap.
  So when root does not ask (a rule above fails, the request came within a
  minute, a check ran within a minute), or the question expires, or its tap
  comes too late, or it could not be written, root clears the drift of the
  last notice in the drift record (`sent_hash`), and each such case gets a
  reply. If the drift stays, the next drift run sends the drift notice with
  its button again, within `drift_notices_per_day`. Skip does not do this:
  the same drift is not sent again.
- At the tap root also refuses the re-apply when `[drift] reapply` is not
  `"ask"` any more.
- **The apply.** `applySHA` refuses a SHA that is the applied SHA ("is
  applied already"); a question that root marked as a re-apply is the one
  exception. At the tap root checks again that the SHA is still the applied
  SHA, and that the instance is not broken or held. The environment:
  `PULLGATE_SHA` = `PULLGATE_OLD_SHA` = the applied SHA, both trees of it,
  an empty `PULLGATE_CHANGED_FILES`, and `PULLGATE_REAPPLY=1`.
  - Success: the applied SHA (and its time) stays; the drift of the drift
    record is cleared, so a drift that is still there is sent again by the
    next drift run; the report says "applied again".
  - Failure: **no rollback** (there is no older commit to go to), also
    with `on_failure = "rollback"`. The SHA becomes the held SHA, as with
    `on_failure = "pause"`. The applied SHA does not change. A newer
    commit is asked with the warning of a held SHA.
  - GitHub (section 22): a new deployment of the same SHA, then `success`
    or `failure`, as for any apply.
  - Skip: nothing is applied and no mark is set.

So a stolen bot token, or a listener that was taken over, can at most make
root **ask** about the applied commit while there is real drift, at most
once a minute and within `questions_per_day` (THREAT-MODEL.md T2).

### The drift record

`/var/lib/pullgate/NAME/drift/last.json` (root, 0600), read with unknown
fields refused: the time of the last run (`run_at`), the applied SHA it
checked, its result (`none`, `drift`, `failed`), its exit status (-1 for
a timeout, a signal or no start), the hash and the cleaned text of the
output, when the drift was found, the drift of the last notice
(`sent_hash`, `sent_applied`, `sent_at`), the last notice of a failed
command, and the times of the notices of the last 24 hours. `pullgate
run` makes the folder (root, 0700), because the drift unit cannot.

### Status and doctor

`pullgate status NAME` and `/status` have one line `drift:` with the last
result: `none (checked TIME on SHA)`, `found TIME on SHA, notice sent
TIME`, `a drift run started TIME on SHA and has no result yet`, `found TIME on SHA, no notice sent yet (…)`, `the drift command
failed TIME on SHA (exit N)`, `not checked yet`, or `no drift command`.
`pullgate doctor`: section 18.

### Windows

Not supported yet: a `drift` key is a config error there, as `[github]`
is.

## 26. Promotion between environments (`[promotion]`)

Many owners have a test host and a real host that follow the same config
repo. The safe order is: the test host applies a commit first, the commit
runs well there, and only then the real host gets it. With `[github]`
(section 22) or a `[[sink]]` of sink-github (section 28) each host
posts its applies to the repo's GitHub deployments, one environment per
host. With `[promotion]`, the real host
reads the environment of the test host, and asks about a commit only when
that commit has had `success` there. It makes pullgate ask **less**, never
apply more.

```toml
[promotion]
from = "test-host"  # required: for sink-github, a GitHub deployments environment of the same repo
min_age = "0s"      # optional, default 0s: no wait after the success there
sink = "github"     # optional: the [[sink]] that answers; the default is below
```

**The config.** The block needs a sink that answers the optional
`promotion` operation of the sink contract (section 28). sink-github
does. `sink` names that `[[sink]]`. Without `sink`:

- the one `[[sink]]` of `code6x.pullgate/sink-github`, or the old
  `[github]` block (it maps to that sink, section 22), also when other
  sinks are there. Two sinks of sink-github are a config error.
- With no sink of sink-github: the one sink that is not
  `code6x.pullgate/sink-http`, which has no `promotion`. More than one
  such sink, or none, is a config error. pullgate does not call
  `describe` to load a config, so a sink taken this way may not answer
  `promotion`: then every tip waits, and `pullgate doctor` reports it.
  The log lines "promoted" and "waiting for promotion", and `pullgate
  doctor`, name the sink that the rule asks.

sink-github uses its own `repository`, `api_url` and `secret_file`:
the rule reads the same repo with the same token as the posts.
Deployments: read, which the token of section 22 has already, is enough.
`from` has the rules of `[github] environment`. For sink-github it must
not be the `environment` of the sink's settings (this instance's own).

**The call.** In each check, root calls the plugin of the sink with the
operation `promotion`, as the sink's user (section 27; the old `[github]`
block runs as root, as its posts do). Root sends the sink's settings and
`secret_file`, `from`, the full SHA of the commit and root's clock
(`now`); never the commit, a file of it, or a secret. The plugin answers
one verdict: `ok` with `since` (S, rule 1), `no-success`, `failure` with
`failure` (the time, rule 3), or `unreachable` with a short reason, and
an optional `alert`. Root checks the answer: an `ok` without `since`, or
with a `since` more than 5 minutes after `now` (rule 1), a `failure` without its time, any other
verdict, a failed call, a timeout (the catalog's, at most 2 minutes), or
output that is not one JSON object are all a wait. Root runs rule 2
(`min_age`) itself. The `reason` is cleaned (one line, printable, at
most 200 characters) before `pullgate status` shows it; `alert` is
cleaned the same and escaped as HTML before the notice. A sink without
the operation answers with an error, so the tip waits; `pullgate doctor`
reports a problem when `[promotion]` names a sink whose plugin has no
`promotion` in `describe`, or when the catalog sets another user for
`promotion` than for `publish`. The call has the checks of every plugin
call (section 27): when root cannot load the catalog or the users of the
host's instances, the tip waits ("no sink to ask"), and the journal
says why. The rules below are what sink-github does; another sink that answers
`promotion` must keep them.
`min_age` is a time from `0s` to `720h` (the limit keeps a typo from
making a wait of years). A recipe template cannot set `[promotion]`, like
`[github]`; every command that writes `NAME.toml` from a recipe keeps the
block of the old `NAME.toml`. On Windows the block is a config error, as
`[github]` is.

**The success should mean "accepted", not only "applied".** A fixed wait
proves little when nothing uses the test host. So the test host's own
`health` runs acceptance tests (or its `apply` ends with them): its
`success` status comes only after they pass (section 22: `success` comes
after apply and health). Then the real host goes on at once, with the
default `min_age = "0s"`. A `min_age` makes sense only when the test host
is really used.

**The rule (exact SHA).** In `pullgate run`, step 5 of section 7, after
`settle` and the other checks of the tip, and before the export, `check`
and `summary`, the tip T may be asked only when **all** of these hold:

1. The environment `from` has a deployment with `sha` = T (the full SHA)
   and `task` = `deploy`, with a `success` status. S is the time of the
   first such `success`. A `success` that GitHub dates more than 5 minutes
   after root's clock does not count.
2. At least `min_age` has passed since S, by root's clock. With the
   default `0s` this always holds.
3. The environment `from` has no `failure` and no `error` status after S,
   of any deployment. A failure of anything on the test host after T went
   live there means the owner should look first. The way forward is a
   newer commit that passes the test host.

The calls, all `GET`, with the token: `/repos/OWNER/REPO/deployments?sha=T&environment=FROM&task=deploy`;
`/deployments/ID/statuses` of each; and, for rule 3,
`/deployments?environment=FROM`, newest first, back to the deployments
made 24 hours before S, with the statuses of each. 24 hours is the time
that pullgate tries a post before it drops it (section 22), so a later
status of an older deployment is not seen: a known limit. pullgate counts
the pages itself (10 items each, `page=1`, `2`, …) and never follows the
`Link` header, so no url comes from GitHub. At most 10 pages of the
deployments of T, 50 pages of the environment and 10 pages of the
statuses of one deployment; more is an answer that pullgate cannot read.
The list of the environment must be newest first, and must hold each
deployment of T from rule 1 in its time; else it is an answer that
pullgate cannot read. The HTTP
rules of section 22 hold: no redirect, TLS 1.2 or newer, no proxy, at
most 64 KiB read per answer, each call at most 5 seconds, all calls of
one check at most 30 seconds. Only the fields `id`, `sha`, `task`,
`environment`, `state` and `created_at` are read, and the filters of the
call are checked again on each item. GitHub's answer text is never logged
or shown. Without the block, a run removes the `promotion` field from
`state.json`, so an older pullgate can read the state again.

**While it waits.** Not promoted yet: the run logs "waiting for
promotion" and stops. No `check`, no `summary`, no question, no notice:
nothing new runs for a commit that may never be asked. A `/check` gets a
reply that says why. The next run looks again.

No answer from the sink (for sink-github: GitHub not reachable, a timeout,
a `5xx`, a `429`, a redirect), or any answer that pullgate cannot read:
the tip **waits** (fail closed). A
refused token (`401`, a `403` that is not a rate limit, `404`) gives the
once-a-day log line and notice (the time of the last one is in
`/var/lib/pullgate/NAME/promotion-refused`); sink-github's own alert for
the posts is separate. A token file that cannot be read is a wait too,
and `pullgate status` names the file. A run makes at most one check for each
commit: the tip, and each question that can still be applied (open or
replaced), each with the calls above; GitHub's rate limit of the token counts them all.

`pullgate status NAME` and `/status` have one line `promotion:` with what
the last run found (in `state.json`, field `promotion`, absent without the
block):

- `not checked yet (from FROM)`;
- `waiting: no success of SHA in FROM yet`;
- `waiting: success of SHA in FROM since TIME; asks after TIME`;
- `waiting: FROM had a failure at TIME after the success of SHA`;
- `waiting: no verdict from the sink NAME (REASON)`: the sink of the config,
  and its reason, cleaned (`state.json` keeps the status `waiting-github`,
  the name of older versions);
- `promoted at TIME: SHA, success in FROM since TIME`.

The question has one more head line: "Promoted from FROM: success since
TIME."

**After the question is asked.** While a question for T is open, each
run checks rule 3 again, before the fetch (step 3 of section 7), so a git
server that is down does not keep the question open. A new `failure` or
`error` in `from` after S **removes** the question from root's state, as
`--ask-again` does, marks T `promotion-failed`, saves the state, and then
asks the listener to edit its message ("FROM had a failure at TIME, after
the success of this commit there"). A tap on it, also one written before,
then finds no question and applies nothing; an auto approval of it finds
no question either. A question that a newer commit replaced (step 9 of
section 7) can still be applied by a tap (section 9), so it is checked the
same way and removed the same way. The mark keeps T from being asked again when the
failure is gone from GitHub later: only a newer commit with a success in
`from` is asked. `--ask-again` removes the mark, and then the rule decides
again: T still waits while the failure is in `from`. A tap that comes between the failure
on GitHub and the next run still applies: the window is one run interval
(and longer while the instance is paused or off, when `run` stops early;
`apply` does nothing then either). No answer
from the sink while a question is open changes nothing: the question stays.

`pullgate apply` makes no promotion call. It still sends its deployment
posts (section 22). A GitHub outage never blocks a tap.

**The other states.** In `auto` mode the rule holds too: an auto instance
applies only promoted commits. In the broken state a fix forward needs
promotion too: a fix that did not run on the test host has the same risk
as any other commit. In an emergency, root removes the block from
`NAME.toml`. `--ask-again` and `/ask_again` do not skip the rule.

**Known limits.**

- **A busy branch can wait for ever.** The rule looks only at the tip.
  When commits come faster than `min_age`, or faster than the test host
  applies them, no tip is ever promoted. pullgate asks only about the tip
  today.
- **The test host must act on the same commit.** A commit that the test
  host's `check` marks "nothing to apply" (exit 3) gets no deployment
  there, so the real host waits for it for ever. This rule fits hosts
  that apply the same things.
- **`[repo] dir` (section 5).** With `dir`, the test host posts
  deployments only for commits that change its own folder (it acts on an
  older commit with the same folder). The real host then waits when its
  tip is not that commit.
- **A lost `failure` of `from`.** The `from` host posts through its sink
  (section 28). An event that it loses (a full queue, a crash between the
  state save and the queue write, a rejected post, 24 hours of failed
  tries) never reaches GitHub, so rule 3 cannot see that failure.
- **Two notices for one refused token.** A refused token gives the
  notice of the promotion rule and the alert of the posts of the same
  sink, each at most once a day.
- **A busy `from` costs calls.** Rule 3 reads the statuses of each
  deployment of `from` back to 24 hours before S, in every run, also
  while a question is open. With many deployments there (more than 500,
  or more than the 30 seconds allow) each run waits with "GitHub not
  reachable". It fails closed; the status line names the reason.
- **Any token of the repo can post a `success`.** A fine-grained token is
  for a repo, not for an environment. A workflow that someone pushes to
  the repo can post one too, unless GitHub Actions or the environment is
  restricted (THREAT-MODEL.md T34).
## 27. Plugins (`/etc/pullgate/plugins.toml`)

A plugin is a program that does one kind of work for pullgate behind a
**contract**: a fixed set of operations with fixed JSON in and out. The
core names no tool and no service; a plugin does. Each contract (for
example the sinks of section 28) uses the mechanism of this section.

**The catalog.** Root's host config lists each plugin in
`/etc/pullgate/plugins.toml`, so on Linux no instance may be named `plugins`. The file is checked like the instance
config (section 4): owned by root, not writable by group or others, not
a symlink, in safe folders. A missing file is an empty catalog.

```toml
[[plugin]]
id = "example.tools/sink-example"    # full, stable ID: OWNER.PROJECT/NAME
type = "sink"                        # the contract
path = "/usr/local/lib/pullgate/plugins/sink-example"
args = []                            # optional, fixed arguments before the operation
version = "1.4.0"                    # what its describe reports
sha256 = "<64 hex digits>"           # sha256sum of the file
timeout = "30s"                      # optional: 1s to 10m, default 30s
output_limit = 65536                 # optional: 1024 to 1048576 bytes, default 65536
user = "pullgate-sink"               # the user of every operation
users = { publish = "pullgate-sink" } # optional: the user of one operation
env = ["EXAMPLE_LEVEL=2"]            # optional: NAME=value; not PATH, LD_*, PULLGATE_*
```

An instance config names a plugin only by its `id`. A commit can never
choose or change a plugin (rule 1): the repo is never read for this. A commit
of the config instance cannot change this file either (section 38). With a tap,
it can only name a plugin that root put here.

**The plugins that pullgate ships** are the pullgate binary itself, with
fixed arguments (`args = ["plugin", "NAME"]`), pinned with `sha256 =
"pullgate"` and `version = "pullgate"`: the file must be the same bytes as
the pullgate binary that runs, and describe must report its version.
pullgate adds an entry for each of them (a **builtin** entry) unless the
catalog has a `[[plugin]]` with the same `id`. So `pullgate update`
changes them in the same step as the binary, and they go through the same
catalog, checks and tests as any other plugin. Today they are
`sink-http`, `sink-github` (sections 28 and 22), `verify-gh` and
`verify-sigstore` (section 29), `source-github` (section 31), and
`channel-telegram` (section 30).

**Before each call** root checks again:

1. the plugin is in the catalog, and the operation is one of its
   contract;
2. the file: the checks of a program (section 4: not a symlink but for
   safe links on the way, owned by root, not writable by group or
   others, in folders only root can write);
3. its SHA-256 is the one of the catalog;
4. the user of the operation (below).

A plugin that fails a check does not run. The checks hold against every
user but root: only root can change the file between the check and the
start (for example `pullgate update`, which replaces the binary; then the
call fails, and the event waits for the next try).

**The call.** One operation per call (as CNI plugins do). Root runs
`PATH ARGS… OP` in `/`, in its own process group, with:

- stdin: one JSON object: `contract`, `contract_version`, `op`,
  `plugin_id`, and `data`, the input of the operation;
- the environment: only `PATH` (a fixed list), `LC_ALL=C.UTF-8`,
  `PULLGATE_PLUGIN_ID`, `PULLGATE_PLUGIN_OP`, and `env` of the catalog.
  Nothing of root's environment;
- stdout: one JSON object, at most `output_limit` bytes. More output,
  no JSON, or a second JSON value is a failure;
- a non-zero exit is a failure. Its reason is the first line of stderr
  (at most 4 KiB is read), cleaned: printable characters only, at most
  200 characters. A reason may show in a log line, `pullgate status` and
  Telegram, so a plugin must never write a secret to stderr;
- after `timeout` the whole process group is killed, and the call fails.

**describe.** Every plugin has the operation `describe`. It answers
`id`, `version`, `contract`, `contract_version`, `operations` and what
it can do (`can`, in the words of the contract). Root uses a plugin only
when describe gives the `id` and the `version` of the catalog and the
contract version of this pullgate, and lists every required operation.
`pullgate doctor` runs these checks and describe for each plugin, and
prints one line for each.

**Users.** The catalog chooses the user of each operation (`user`, or
`users.OP`), never the plugin. Root switches to it with no extra groups.
A plugin cannot give itself root: its file is owned by root and cannot
be changed by its user, and the unit sets no new privileges.

- No operation runs as the listener user, or as a user that shares its
  group: that user holds the bot token (rule 4). The one exception is a
  `channel` plugin (section 30), and only the one that a `[[channel]]`
  of `listener.toml` names: the first channel runs only as the listener
  user (`updates.listener_user` of `listener.toml`, because root takes
  decisions only from inbox files of that user), and each other channel
  only as the `user` of its `[[channel]]` (channel-exec sets it; the
  catalog's user does not count there). None runs as uid 0 or gid
  0, and never as a user that is a check user or shares its uid or group
  with one. Any other catalog entry of the type `channel` is refused.
  So no other plugin runs as a channel's user or in its group: the
  users of every `[[channel]]` are among the users that no plugin may
  run as.
- No operation runs as the `check_user` of any instance of the host (each
  `NAME.toml` of the config folder), or a user that shares its group: a check runs code of a commit before the tap, and
  could read the plugin's secret. A user that cannot be looked up is a
  refusal too. When the listener config or the config of any instance
  cannot be read, this list is not known, and no plugin runs on the host
  (for example, no event is delivered) until `pullgate doctor` is clean.
- An operation that **reads the commit before the tap** (its contract
  says which) gets data only, and never runs as root (uid or gid 0), as
  the check user rule of section 11 says (rule 3).
- Give each plugin its own system user. Root may be chosen for an
  operation that does not read the commit, but then the plugin runs with
  all of root's power, like an `apply` command.

**Not on Windows yet.** A call fails there with a clear error.

## 28. Lifecycle events and sinks (`[[sink]]`)

Root records what happens to an instance as **events**. A **sink** is a
plugin (section 27, type `sink`) that takes each event to a forge or a
service. An instance names its sinks in `/etc/pullgate/NAME.toml`:

```toml
[[sink]]
name = "hooks"                                 # the local name: [a-z0-9][a-z0-9-]{0,31}, not seq or kick
plugin = "code6x.pullgate/sink-http"           # an id of the catalog, type sink
secret_file = "/etc/pullgate/NAME.hooks-secret" # optional: owned by the sink's user, 0600
summary = false                                # optional: true adds the summary of an apply
[sink.settings]                                # sent to the plugin as they are (JSON, at most 4 KiB)
url = "https://hooks.example.com/pullgate"
```

At most 8 sinks. Root never reads `secret_file`: the plugin does, as its
own user. The question itself (its text, its code, its buttons) is never
in an event, and no sink sends it: `question_sent` only says that one
went out. Without `[[sink]]` nothing of this runs and no folder is made.

**The events.** Each is a CloudEvents 1.0 event in structured mode
(JSON): `specversion`, `id` (random, 128 bits, the same across retries),
`source` (`pullgate://HOST/INSTANCE`, `host` of the instance config, each character that a URI host may not hold made `-`),
`type` (`dev.pullgate.NAME`), `time`, `datacontenttype`, and `data`:
`event`, `instance`, `host`, `repo` (`[repo] url`, but empty for a local
path or `file:`), `sha`, `old_sha`,
`deployment`, `sequence` (per instance, it goes up by one; a lost
`events/seq` goes on after the newest waiting event), `outcome`,
`cdevent`, the CDEvents type where one fits, and `approver`: in
`approved`, `skipped` and `apply_started`, the name of the `[[approver]]`
whose decision root took. It is the label that the owner chose in
`listener.toml`, never the person's ID in a channel, and it is empty for
`mode = "auto"`. The data never holds
the output of a command (but for the names in `summary`, below), a
secret, or a path of the host.

`summary` is in the data only for a sink with `summary = true` (off by
default), and only in `applied`, `failed` and `broken` (after a fix
forward): the counts and the names of the changed and the failed steps,
as the recipe wrote them for this apply and root checked them (section
11). Root puts it only in the queue of that sink, and `pullgate deliver`
takes it out of an event that waited when the owner turned it off. A rollback has none: its
events, and `broken` after a failed rollback, never have the summary of
another deployment. With no good summary the event goes out without one.
Who can read what the sink posts can read these names.

| event | when | `sha`, `old_sha` | `deployment`, `outcome`, `cdevent` |
|---|---|---|---|
| `question_sent` | a question goes to the outbox (not in `auto` mode) | the tip, the applied SHA | |
| `approved` | a tap on Apply (or `auto`) passed root's checks | new, applied | |
| `skipped` | a tap on Skip | the commit, applied | |
| `apply_started` | the apply command starts | new, applied | a new deployment D1 |
| `applied` | apply and health passed | new, old | D1; `fix_forward` when it ended the broken state; `service.deployed` (first apply) or `service.upgraded` |
| `failed` | apply or health failed | new, old | D1; `rolling_back`, `held`, or `broken` (a fix forward failed; `broken` follows) |
| `rollback_started` | the rollback starts | old, new | a new deployment D2 |
| `rolled_back` | the rollback passed: the old commit is live again | old, new | D2; `service.rolledback` |
| `broken` | the rollback failed, or a fix forward failed | as its deployment | D2 `rollback_failed`, or D1 `fix_forward` |
| `cut_off` | an apply in progress was cut off (section 10), or `status --resume` cleared it | as its deployment | its deployment; `stopped` |
| `paused`, `resumed` | `/pause`, `/resume`, `status --resume` (`status --pause` takes no lock, so it queues no event) | | |

The `deployment` links the events of one apply, or of one rollback. It
is kept in `state.json` (`in_progress.deployment`), so a cut-off names the
deployment of the step that was cut off. An apply that ends with a reboot
(section 10) keeps it across the boot: `applied`, `failed`,
`rolled_back` or `broken` come from health after the boot, with the
deployment of the step that was staged. The staging itself is no event.
A re-apply of the applied commit (section 25) queues the events of an
apply (`approved`, `apply_started`, then `applied` or `failed` `held`),
with `sha` = `old_sha` and a new deployment.

**Root queues, under the lock.** Root writes each event **after** the
state save of its step, while it holds the instance lock: one file for
each sink in `/var/lib/pullgate/NAME/events/SINK/` (folders 0700, files
0600, owned by root, written and synced under a temporary name, then
renamed). This is fast and local: no plugin runs, no network. A crash
before the event is written loses it. When the step was still in
progress in the state file (`apply_started`, `rollback_started`), the
next start sends `cut_off` for it; the event of a step that ended
(`applied`, `rolled_back`, `failed`, `broken`, …) is lost with no
`cut_off`, because the saved state no longer names the step. At most 1000 events wait for one sink. When the
queue is full, the new event is lost, the count in
`events/SINK/lost` goes up, the log says so, and the apply goes on. A
problem with the queue is logged and never fails, holds or slows a step.
After each event root writes `events/kick`.

**Delivery, outside the lock.** `pullgate deliver NAME` (root, in
`pullgate-deliver@NAME.service`) is started by `pullgate-deliver@NAME.path`
when `events/kick` changes, and by `pullgate-deliver@NAME.timer` every 2
minutes. It takes its own lock (`events/deliver.lock`, no wait) and never
the instance lock. For each sink with events, it first checks the plugin with
`describe` (the type, the id, the version, the contract version; a
failure is a retry), then, oldest event first, it calls the operation
`publish`, as the user of the catalog. The
plugin gets the event, the settings, `secret_file`, and the remote ID it
gave before for the same deployment. The sink's user never reads root's
queue or state: it gets its event on stdin.

| answer | what happens |
|---|---|
| `accepted` | the event is removed; a `remote_id` is kept for later events of the same deployment |
| `retry` (also a failed call: a check of the plugin, a timeout, bad JSON, a non-zero exit) | the event waits: 30 seconds, then twice as long each time, at most 1 hour. Later events of the sink wait behind it, so the order holds |
| `rejected` | the event is dropped, with a log line |

An event is dropped after 24 hours of tries, or when a try of it fails
and it is older than 24 hours (it waited behind others that long). One run spends at most 5
minutes, shared out among the sinks, so a slow sink does not starve the
others; a sink whose time is up counts it as a retry. Delivery is **at least once**: a stop after the remote took an
event, and before root removed it, sends it again with the same `id`. A
receiver drops a duplicate by its `id`; a sink with remote state uses
the `remote_id`. `events/SINK/status.json` keeps the delivery record:
the remote IDs (the last 200), the try of the oldest event, the last OK,
the last error (the plugin's cleaned reason), and the counts.

`pullgate status NAME` and `/status` show one line for each sink: the
events that wait, the last OK, the last error, the dropped and the lost
ones. `pullgate doctor` checks each sink: its plugin (section 27), its
user, its `secret_file` (owned by the sink's user, mode 0600), and shows
the same line. When the plugin has the operation `check`, and the
catalog sets the same user for it as for `publish`, doctor calls it: the
plugin checks its settings and its secret, as its own user, and sends
nothing (the contract). A "not OK" is a problem with the plugin's
cleaned reason. `/doctor` does not call it.

**The sink contract** (version 1). `describe` lists in `can` what the
sink records: `deployment` (a deployment record, like the APIs of
GitHub, GitLab and Bitbucket Data Center), `commit_status` (a status on
the commit) or `event` (the event itself), and `promotion` when it has
the optional operation `promotion`: it reads only, gets a SHA, an
environment and root's clock, and answers the verdict of section 26. `publish` gets one event and
answers `{"result": "accepted" | "retry" | "rejected", "remote_id": "…",
"reason": "…", "alert": "…"}`; `remote_id` is opaque, at most 256
printable characters (a longer one is a retry), and may come with `retry`
or `rejected` too (for example the id of a create that the remote took
before it refused the status); an empty one keeps the id before. `alert` (optional) is a short text for the owner, such as "the token
is refused". The delivery keeps the last one in the sink's record, with
the time it last came. `pullgate run` sends it as a Telegram notice, "⚠
sink NAME: TEXT.", cleaned and in `<code>`, when it came again after the
last notice, and at most once a day for each sink; it writes
`events/SINK/alerted` first. An alert that stops coming gives no more
notices, and an accepted answer with a new `remote_id` and no alert (the
remote took the event, so the token works again) ends it. A bad answer (an unknown result, a
`remote_id` that is too long) changes neither the remote id nor the
alert.
`check` (optional) checks the settings and the secret, and changes
nothing. Every sink passes the conformance suite in
`internal/sink/sinktest`: bad JSON, a timeout, retry, rejected, a
duplicate delivery and a restart in the middle.

**sink-http** (`code6x.pullgate/sink-http`). An HTTPS POST of the event,
`Content-Type: application/cloudevents+json; charset=utf-8`, with the
header `X-Pullgate-Signature-256: sha256=HEX`, the HMAC-SHA256 of the
body made with the secret of `secret_file` (at least 16 characters, one
line). The receiver checks it before it trusts the event. Settings: `url`
only (https, or `http://127.0.0.1:PORT` for tests; no user info, query or
fragment). TLS 1.2 or newer, no proxy, no redirect followed, 20 seconds
for one POST. `2xx` is accepted; no answer, `408`, `425`, `429` and `5xx`
are retry; any other answer is rejected. A missing or bad secret file is
retry, so the owner can fix it before the events are dropped.

**sink-github** (`code6x.pullgate/sink-github`): section 22.

**Recipes.** `[[sink]]` is host config, like `[github]` (section 22): a
recipe template that sets it is refused, and every rewrite of `NAME.toml`
from a recipe keeps the blocks of the old file as they are.

**Windows.** Not supported yet: `[[sink]]` is a config error there.

## 29. Artifact verifiers (`verifier` plugins)

pullgate downloads files that it must trust: a recipe (section 19), a
release of itself (sections 15 and 16). Each comes with evidence, today a
Sigstore bundle of a GitHub Actions build. A **verifier** is a plugin
(section 27) of the type `verifier` that checks the evidence. pullgate
ships `code6x.pullgate/verify-gh`, which runs `gh attestation verify`.
Other verifiers can check other evidence (for example a bundle of a
GitLab CI job) without a change in core.

**The contract (version 1).** One operation besides `describe`:
`verify`. `describe` lists in `can` the profiles that the verifier can
check. `verify` gets:

```json
{"file": "/path/recipe.tar.gz", "name": "recipe.tar.gz",
 "sha256": "HEX", "evidence": "/path/bundle.sigstore.json",
 "policy": {"profile": "github-actions", "repository": "OWNER/REPO",
            "repository_id": "123", "workflow": ".github/workflows/release.yml",
            "ref": "refs/heads/main"},
 "settings": {}}
```

and answers `{"ok": true|false, "claims": {…}, "reason": "…"}`. The
claims are values of the signed evidence, never of the request:
`subject_name`, `subject_sha256`, `issuer`, `identity`, `repository`,
`repository_id`, `workflow` (the signer workflow URI), `ref`, `runner`
and `predicate_type`. `file` and `evidence` must be clean absolute paths
(so a tool never reads one as an option), `name` a file name without a
slash, and `sha256` 64 hex digits; core and the plugin both refuse other
input. `verify` does not read a commit, so the catalog may
run it as root.

**The policy** comes from root: from the host config and the release
that root asked for, never from the file, the bundle or a commit. Two
profiles:

- `github-actions`: the issuer is `https://token.actions.githubusercontent.com`
  (the only one; GitHub Enterprise Server is not supported yet), the
  repository is `OWNER/REPO` in the exact case of GitHub, the
  workflow is one exact file in `.github/workflows/`, and the ref is one
  exact `refs/heads/NAME` or `refs/tags/NAME`. The certificate identity
  and the signer workflow must both be
  `https://github.com/OWNER/REPO/WORKFLOW@REF`, the statement must be a
  build provenance (`https://slsa.dev/provenance/v1`), and the runner
  must be GitHub-hosted. With `repository_id`, the stable numeric ID of
  the repository must match too, so a repository that was deleted and
  made again under the same name is refused. Set it when you can.
- `keyless`: a keyless signature of another CI. The policy names the
  issuer (an https URL with a host, and no user, query or fragment) and
  the exact certificate identity, and nothing else. It does not check
  the type of the statement: anything that identity signed for the file
  is accepted.

**Core never trusts an "ok" alone.** After each answer, root checks the
claims against the policy, the file name and the SHA-256 that root
computed itself (`verify.Check`). A claim that is missing or different
is a refusal, even when the plugin said ok. So a verifier that is wrong
can refuse a good file, but it cannot make root accept a file whose
claims do not match. A verifier that lies about the claims too (it
reports what the policy wants) can make root accept any file: **the
verifier in the catalog is inside the trust boundary**, like root
itself (THREAT-MODEL.md T35). Before `verify`, root calls `describe`
and checks it against the catalog entry (section 27: the ID, the
contract and its version, the version, the op `verify`), and the plugin
must list the profile of the policy in `can`; the catalog itself refuses `verify` for
a plugin of another type. Every error, timeout and bad answer is a
refusal: nothing is used. The reason of a refusal is cleaned like any
plugin text (one line, at most 200 characters).

**verify-gh** (`code6x.pullgate/verify-gh`, profile `github-actions`).
It runs `gh attestation verify --bundle EVIDENCE --repo OWNER/REPO
--cert-identity IDENTITY --cert-oidc-issuer ISSUER
--deny-self-hosted-runners --format json -- FILE`, with no token, an empty home
and an empty config. It reads the claims of the first result whose
statement names the file with its SHA-256 and that meets the policy. Settings: `gh`, the absolute path of gh
(default: the rule of section 19, step 2: the host's `/usr/bin/gh`, else
the pinned gh that `install.sh` keeps). gh must be a file that only the plugin's user
or root can change, in safe folders, version 2.93.0 or newer. Its output
is read up to 4 MiB. In root's own process (the default of `recipe
fetch`) gh runs in its own process group, which is killed at the time
limit; through the catalog it stays in the plugin's process group, which
the catalog kills. The catalog entry is built in: the pullgate binary
with `plugin verify-gh`, pinned to itself, user `root` (as gh ran
before), time limit 5 minutes.

**verify-sigstore** (`code6x.pullgate/verify-sigstore`, profiles
`github-actions` and `keyless`). It checks a Sigstore bundle itself, with
the Go standard library only: no gh, no network, no new dependency, and
nothing that is tied to GitHub. It reads a Sigstore trusted root from
`/etc/pullgate/sigstore-trusted-root.json`: one JSON object, or several,
one a line. (Its setting `trusted_root` can name another path, but no
caller passes settings to a verifier of the catalog yet, so today it is
always this path.) The owner writes it as root, for example with `gh
attestation trusted-root > /etc/pullgate/sigstore-trusted-root.json`, and
renews it when Sigstore changes its keys. It must be a file that only the
plugin's user or root can change, in safe folders; it is read up to
4 MiB. verify-sigstore checks, and refuses on the first failure:

1. the bundle (version 0.1 to 0.3, up to 4 MiB) has one signing
   certificate and a DSSE envelope with one signature of an in-toto
   statement. A bundle with only a public key, or with a message
   signature (it signs the bytes, not the file name), is refused;
2. a transparency log entry of a log of the trusted root, whose key was
   valid at the entry's time: the entry is of the kind `dsse` 0.0.1, of
   this payload, this signature and this certificate; its signed entry
   timestamp is good with the log's key; and when the bundle has an
   inclusion proof, the proof leads to its root hash, and the checkpoint
   has that size and root and is signed by the log's key. An entry with
   no signed entry timestamp (a log that only gives a proof and a
   timestamp authority) is refused for now;
3. the certificate chains to a certificate authority of the trusted root
   that was valid then, at the time of the log entry (a Fulcio
   certificate lives for minutes), and may sign code;
4. the DSSE signature is good with the key of the certificate;
5. the statement names the file with its SHA-256. It also hashes the file
   itself, and refuses it when the SHA-256 is not the one of the request.

The claims are read from the certificate (the identity, and the Fulcio
extensions: the issuer, the signer workflow, the runner, the source
repository, its ref and its ID) and from the statement (the subject and
the predicate type). It does not check the signed certificate
timestamps of the certificate transparency logs; the transparency log
entry and its time are the proof that the certificate was used while it
was valid. Its catalog entry is built in like verify-gh's (user `root`,
5 minutes). verify-gh stays the default of `recipe fetch` and of
`pullgate update`: a host has no trusted root until its owner writes
one. `recipe fetch --verifier code6x.pullgate/verify-sigstore` uses it.

**Conformance.** Every verifier that pullgate ships passes the suite in
`internal/verify/verifytest`, for each profile it lists: a good fake
bundle is accepted, and a bundle with a wrong digest, a wrong file name,
the subject of another file, another workflow, another ref, another
signer identity, a statement that is not a build provenance, a
self-hosted runner, an unknown issuer, another repository or repository
ID, a bad signature, or no bundle at all is refused. The plugin itself refuses
a profile that it does not list. verify-sigstore passes it with bundles of
a made-up Sigstore (its own certificate authority and log), for both
profiles, the keyless one with a GitLab-style identity; it also passes on
the real bundle of the release v0.8.0 of pullgate with the public
Sigstore trusted root, and refuses every change of that bundle (the
payload, the signature, the time, the log index, the signed entry
timestamp, the proof, the checkpoint, the log, the kind of the entry).

**Where it is used.** `pullgate recipe fetch`, bootstrap, the update of
a recipe and the adds of a manager check each recipe through a verifier
(section 19, step 5): verify-gh in this process. Only `pullgate recipe
fetch` can name a verifier of the catalog instead, with `--verifier ID`. `pullgate doctor` shows each verifier
and its version (section 18), and names it on the line of a manager's
gh. `pullgate update` checks each new release of pullgate through the
verifier of the installed pullgate (`pullgate verify-release`, run by
`install.sh --verify-with-installed`, section 16, step 11): the old
version checks the new one, and a release never checks itself. A first
install has no pullgate to trust yet: `install.sh` then runs gh itself
(the host's gh, or the pinned gh on a host without one; the trust
anchor). On Windows, `install.ps1` does the same: an installed
`pullgate.exe verify-release` checks an update, and a first install runs
GitHub CLI itself after its checks (section "Windows"). A caller must give
the verifier the same bytes that it hashed and then uses: a regular file
that only root can write, in a folder that only root can write, from the
download until its use. On Windows: a file of the current user, SYSTEM
or Administrators that no other user can change, in folders that no
other user can change, with no reparse point.

## 30. Approval channels (spec; built in steps)

This section is a spec (code6x/pullgate#115), built in steps
(code6x/pullgate#137). Before it, Telegram was the only
way to approve, and its code was part of the core (sections 8 and 9). The
spec below makes Telegram the first **approval channel**, a plugin
(section 27). An owner can use another channel by a change of the host
config alone (the seventh step, and "Another channel plugin" below).

**What is built (the first step, 2026-12-10).** `[[channel]]` and
`[[approver]]` in `listener.toml`, with the old keys mapped to them (and
doctor's note); `approvers` and `approval_level` of an instance, and the
error for a config that cannot approve; the question record in root's
state; the new inbox format, and root's checks of every decision: the
question is open and not expired, the action is one of its `actions`, the
channel is one root asked on, the approver is an `[[approver]]` of that
channel and in the subset, and the level. Root puts the IDs of the
instance's approvers into the question in the outbox, so the listener
leaves a question open when someone else taps it. `run` and `apply` refuse
an instance that nobody can approve (exit 78), except a plain one in `auto`
or `off` mode on a host with no bot, or one that `listener.toml` does not list
(section 13); `status` (so `--pause` and
`--resume`), `drift` and the apply after a boot go on, with every
decision refused. A `listener.toml` that moved from the old keys to the
form that doctor prints still matches the baseline of bootstrap.
An update needs an approver with `update = true`. A recipe template
cannot set who approves.

**What is built (the second step).** The plugin type `channel` (contract
version 1, operations `describe` and `serve`, below), its conformance
suite (`internal/channel/channeltest`), and `channel-telegram` as a
builtin plugin (`pullgate plugin channel-telegram`, pinned with sha256 =
"pullgate", user `pullgate`) that passes it, with the checks of a tap of
section 9 as the choices it must refuse. A channel runs only as the
listener user (`updates.listener_user`), never as uid 0 or gid 0, and
never in the group of a check user (section 27, "Users").

**What is built (the third step).** `pullgate channel-exec`, below in
"Trust". `pullgate-listen.service` runs it (`ExecStart=!/usr/local/bin/pullgate
channel-exec`) for the first channel of the host. The unit keeps its
name: every host with a bot has it enabled, and `pullgate update` restarts it. Each
other channel has its own unit, `pullgate-channel@NAME.service` (the
sixth step). `pullgate doctor` checks the channel
plugin as it checks a used plugin, with describe and its `can`.

**What is built (the fourth step).** Commands name their approver, as
below in "A command": any `[[approver]]` of the channel may send a
command or tap a drift button, and root checks the approver against the
instance's `approvers` (`update = true` for `update`). A request file
that names no approver, or another command than its file name, is
removed and logged.

**What is built (the fifth step).** The level `signed`, as below in
"Assurance levels": the canonical records and their test vectors
(`internal/passkey`), root's checks of a signature and of the sign
count, `pullgate approver add`, and the signing page
(`contrib/signing-page`). As built, where the spec left a choice or the
code differs:

- The passkeys are their own tables, `[[passkey]]` with `approver`,
  `channel`, `credential_id` (base64url), `alg` (`ES256` or `Ed25519`)
  and `public_key` (base64 of the PKIX DER form), not keys inside the
  `[[approver]]`. `pullgate approver add` appends one at the end of
  `listener.toml`, so the owner's text and comments stay as they are; a
  table in the middle of the file could not be changed safely without a
  TOML writer. The new file is checked by the loader before it replaces
  the old one, with the same owner and mode. It writes under
  `_update/lock` (the lock of `pullgate update` and bootstrap), only when
  the file is still the one it loaded, and moves bootstrap's baseline of
  `listener.toml` to the new file when the old file matched it, so a
  later `bootstrap --add` sees no drift. Each enrollment gets a fresh
  random user handle, and the passkey's name holds the host label, so a
  second enrollment (on this host or another) never replaces an older
  passkey on the device.
- `[signing]` in `listener.toml` holds `rp_id`, `origin` (exactly the
  origin of the page: https, the relying party ID or a name under it),
  `page` (the URL of the page, on that origin) and
  `refuse_synced_passkeys`. Passkeys need `[signing]`.
- The relay is the chat of the channel. The page shows the signature as
  a short text (`pullgate-signed-v1:` and base64url of JSON with
  `question_id`, `action` and the four fields of the evidence); the
  approver sends it to the chat, and channel-telegram writes it into the
  inbox as the decision's evidence, after the checks of a tap: an
  approver of the question, in the configured chat, an open question
  that needs a signature, not edited. So the host opens no port, and the
  page talks to no server. The channel keeps the question open after a
  signed text (root may refuse it, and a later good one must still
  count), and passes on at most 5 texts for one question.
- The link of a question is `PAGE#r=RECORD&t=TEXT&rp=RP_ID`: the exact
  bytes of the record and of the text as base64url, and the relying
  party ID that the page passes to the passkey. The page hashes the
  record bytes as they are; it never builds JSON itself.
- The link holds the whole text of the question, so it is longer than a
  chat link. A question that Telegram refuses is not delivered (the run
  says so, and nothing is approved).
- `mode = "auto"` needs no decision, so it needs no signature either: it
  is the owner's own choice in root's config, which no channel, commit
  or recipe can set.
- A question at the level `signed` has one button, a link to the page.
  A tap of Apply or Skip (a forged callback) counts for nothing in the
  channel, and root refuses a decision without evidence.
- The update question keeps its record in root's state: the host, the
  version that ran when root asked, and its text. Its level is the
  highest of the floor and every instance on the host; an instance
  config that cannot be read counts as `signed` (fail closed), and the
  journal of `pullgate-update.service` says which. Root reads
  `listener.toml` (the approvers and the passkeys) and the level again
  under `_update/lock`, so an instance that bootstrap adds, or a key that
  the owner removes, while an update waits is counted; when it cannot
  read the file then, every decision is refused. An open update question of another level
  than the host's now is asked again.
- The sign counts are `/var/lib/pullgate/approvers.json` (root, 0600),
  written and synced under `/var/lib/pullgate/approvers.lock` before root
  acts. `pullgate approver add` stores the count of the registration
  too, so the first signature must be higher. A counts file that root
  cannot read strictly (no count, a null, other data) is an error, never
  a reset.
- The registration uses a discoverable passkey (`residentKey =
  "required"`), so the page needs no list of credential IDs when it
  signs. Root reads the key from the attested credential data (a small
  CBOR reader of the standard library); it does not check an
  attestation statement.
- `pullgate doctor` lists `[signing]` and the fingerprint of every
  passkey, as root (not in `/doctor`).

**What is built (the sixth step).** More than one channel, as below in
"More than one channel". As built:

- `listener.toml` has at most 4 `[[channel]]` tables. The first one
  runs in `pullgate-listen.service`, as before, as the listener user,
  with its spool `/var/spool/pullgate/NAME`. Each other one runs as the
  system user `pullgate-CHANNEL` (the `User=` of its unit; the key
  `user` may be left out, and when set it must be that name, so a
  channel name has at most 23 characters). It runs in
  `pullgate-channel@CHANNEL.service` (`channel-exec CHANNEL`; the name of
  the first channel is refused there), with its spool in
  `/var/spool/pullgate/_channels/N/NAME`, where N is its place in
  `listener.toml` (2 to 4; a short fixed path, not its name), its state in
  `/var/lib/pullgate-channel-CHANNEL/state.json` (the unit's
  `StateDirectory=`), and its secret from its own `secret_file`, else the
  credential `bot-token` of its own unit
  (`/etc/pullgate/channel-CHANNEL.secret`), never the first channel's (a
  `secret_file` of the first channel is refused).
- No two channels share a uid or a group, and no channel is, or shares
  a uid or group with, a check user of any instance: `run` and `apply`
  (with the owners they check, the first channel's included),
  channel-exec and `pullgate update` check it as root before they trust
  the owner of a channel's files. So with more than one channel, an instance config of
  the host that cannot be read stops `run` and `apply` of every
  instance (as it stops every plugin, section 27) until it is fixed. The state folders of the other channels are hidden
  from a channel and from the check sandbox.
  Two channels may use one plugin, each with its own user and secret.
  Two Telegram channels must not use the same bot: two
  `getUpdates` loops on one token conflict (Telegram answers 409 to one
  of them), and each loop takes, and so drops, the updates of the other
  chat, so taps get lost. To ask each person in their own chat with one
  bot, use `private_chats` (below, "Private chats").
- Root asks an instance on each channel where the instance has an
  approver, with the IDs of the approvers of that channel only. A
  channel where it has none never gets its questions, notices or
  replies. The question fails only when no channel's outbox could be
  written, and root records only the channels that got it; the update
  question too. `pullgate update` takes the requests before the
  decisions, so an error there loses no decision file. A channel
  whose user is missing, or whose spool root cannot make or read, is
  left out (logged); the others go on. With one channel, an inbox that
  cannot be read is an error, as before.
- Drift notices and their button go to the first channel only: the
  drift unit writes only the outbox of its instance.
- The messages of `pullgate update` go to each channel with an approver
  with `update = true`, and the notices of an instance to each channel
  with one of its approvers; there is no fallback to another channel.
- When a channel's inbox fails part way, the files that root took
  before the error stay in the batch (so a Skip among them still wins),
  and the rest waits.
- After the `[[channel]]` tables are reordered, a channel gets the spool
  of its new place. Files that the old owner left there are refused (the
  owner does not match); ask again with `pullgate status NAME
  --ask-again`. `run` (also when paused), `apply` and `pullgate update`
  remove the spool of each place after the configured channels (a
  channel removed), after the check of its parent folders, so its files
  are refused and its path units do not start again and again. A
  channel that is only left out keeps its place.
- The unit loads the credential `bot-token` from
  `/etc/pullgate/channel-NAME.secret` and does not start without it. A
  channel with `secret_file` needs a drop-in that clears
  `LoadCredential=`.
- `apply` reads the inboxes of every channel as one batch (at most 64
  files of each channel at one start), in the order of the `[[channel]]`
  tables and then of the file names. It checks
  each decision against the channel of its inbox folder. When the batch
  holds a valid Skip for a question, Skip wins over an Apply of another
  approver or channel. After a decision, root writes an edit "decided by
  NAME on the channel X" (NAME is the approver's name) to every other
  channel it asked; `pullgate update` does the same for its question.
  Root's replies name the approver too: "✅ Applied SHA by NAME." and
  "Skipped SHA by NAME." (nothing for `mode = "auto"`). Every later file of
  the batch, and every later decision, finds no open question and is
  refused. `pullgate update` does the same for an update question. A
  decision of the batch for another question that is still open (after
  an apply ended the start) goes back into its channel's inbox, owned
  by the channel's user, for the next start. A question of an older
  pullgate has no channels recorded: only the first channel may decide
  it.
- The path units watch only the first channel's spool: each watched
  path costs systemd an inotify instance, and a host with many instances
  would run out of them. For the other channels,
  `pullgate-channel-wake.timer` (pulled in by each
  `pullgate-channel@NAME.service`) runs `pullgate channel-wake` as root
  every 10 seconds. It reads only the names of the files in each other
  channel's inbox and check folder. It starts `pullgate-apply@NAME`,
  `pullgate-run@NAME` or `pullgate-update`, which check every file as
  for the first channel. So a tap on another channel takes up to about
  10 seconds more.
- `pullgate update` restarts each `pullgate-channel@NAME.service` that
  runs (`try-restart`) before the listener unit. `pullgate doctor`
  checks the user and the unit of each channel after the first, and runs
  no other plugin as the user of a channel.
- The approver IDs of each instance (T18b) are not part of the serve
  data yet: a channel shows commands to every approver of its own, and
  root checks each command against the instance's subset.

**What is built (the seventh step).** A `[[channel]]` may name any
plugin of the type `channel` (code6x/pullgate#239), as below in "Another
channel plugin". Before it, only channel-telegram was allowed.

A channel is the most sensitive plugin: it is where "who may approve"
reaches the host. So the core keeps every decision that matters, and a
channel only carries a question out and a decision back.

### What the core keeps

Root keeps the **question record** in its own state, as it keeps the
question today. A channel never chooses or changes any of it:

- `question_id`: a fresh random ID of 128 bits for each question (today's
  `code`). It is never used again, also not after a restart. Every
  channel (and a signing page) sees it, so no check may depend on it
  being secret; root still compares it in constant time.
- `host` (the host label), `instance`, and `repo_sha256` (the SHA-256 of
  the url of the config, so a private url never goes into a link).
- `sha` (the full SHA) and `old_sha` (the applied SHA).
- `actions`: what may be decided: `apply` and `skip` for a commit; for
  `/update`, `update` with the exact version and the SHA-256 of the
  release file (section 15); for a drift notice, `reapply`.
- `text_sha256`: the SHA-256 of the text that the core made for the
  question (section 12). A channel shows this text, cleaned, and may not
  change it.
- `asked` and `expires`.
- `decision`: empty until the first valid decision. One use: after it,
  every other decision for the question is refused.

The **approvers** are host config, never repo or channel data: in
`/etc/pullgate/listener.toml`, one `[[approver]]` for each person and
channel, with `name` (the person; one person may have one entry for each
channel, with the same name), `channel`, `id` (the person's ID inside that
channel; the pair of channel and ID is unique), and
for the level `signed` the person's passkey (credential ID, algorithm and
public key), enrolled on the host only (below).
An instance config may name a subset with `approvers = ["NAME", …]`; it
matches on `name`.

**A config that cannot approve is an error**, never a silent fallback:
an instance with no channel that can show a question and bring back a
decision *and* that has an approver of the instance's subset, an
`approvers` subset that is empty or names no `[[approver]]`, or a level
of `signed` (its own or the floor of `listener.toml`) with no approver
of the subset, on such a channel, that has a passkey. Root checks the
pairs of channel and approver, not each list alone. Root refuses to load the instance and says how to fix it, and
doctor shows it as a problem. Root never asks nobody, and never falls
back to `chat`.

`/resume` and `/update` keep their rules: `/resume NAME` holds only a
checked instance name (THREAT-MODEL.md T18b); an update is only the exact
version and SHA-256 that root wrote into the question record, never a
version that a channel names.

### What a channel does

A channel has the plugin type `channel` (contract version 1). Unlike a
sink, it is a long-running process: Telegram needs a long poll. The
catalog pins it like every plugin, and a unit
`pullgate-channel@NAME.service` runs `PATH ARGS… serve` (the path and the
args of the catalog entry, section 27) as the channel's user.
Root and the channel talk only through files of the spool (section 8),
as root and the listener do today: an outbox that root writes and the
channel reads, and an inbox that the channel writes and root reads.

- `serve` is the long-running operation. Its data on stdin (the request
  of section 27, at most 64 KiB, strict JSON) is: `channel` (the name of
  the `[[channel]]`), `settings` (its settings, as they are),
  `secret_file`, `approvers` (the `[[approver]]` entries of this channel
  only: `name`, `id`, `update`), `instances`, `spool_dir`, `state_file`
  (the channel's own state), `no_update`, and `host_check` (true when
  `listener.toml` has a `[host_check]` table: the channel also sends the
  notices of the spool folder `_host` and may write the request of
  `/host`, section 32). A request of another
  contract, version or operation, or with an unknown field, ends serve at
  once with a non-zero exit. A channel refuses to run as root.
- `describe` (one call, as in section 27) says what the channel can do,
  in `can`: `question` (show a question with its actions), `decision`
  (bring back a decision), `command` (bring back commands) and `notice`
  (show a notice). A channel without one of these does not offer it; a
  channel without `question` and `decision` cannot approve. `question`
  and `decision` go together: describe is refused when it lists one
  without the other.
- **A question** in the outbox holds the question record and the text.
  The channel shows the text with one button or choice for each action.
- **A decision** in the inbox holds only: the `question_id`, the
  `action`, the `approver` (the person's ID inside the channel) and,
  optionally, the `evidence` (a passkey signature, below). It holds no
  level, no channel name, no SHA, no version and no path. Root takes the
  channel from the inbox folder (and checks that the file's owner is that
  channel's user), the level from the evidence, and the SHA from its own
  record. An inbox file is at most 4 KiB of strict JSON.
- **A command** in the inbox is one of a fixed list: `check`, `status`,
  `pause`, `resume`, `ask_again`, `update`, `doctor`, with at most one
  instance name, checked with the rules of instance names, and the
  `approver` who sent it. The channel writes a `resume` only for a message that
  was sent just now (section 9): root does not know when it was sent. Root checks that the approver is an
  `[[approver]]` of that channel, in the instance's subset for a command
  of one instance, and with `update = true` for `update`. A command
  without a name (`/check`, `/status`, `/doctor`) means each instance
  whose subset holds that approver: root checks the subset for every
  instance after it expands the command, and leaves out the others. Commands never
  need `signed`: they only start, show or stop work, and an update still
  needs its own question. Root keeps its checks for each, as today
  (sections 9 and 15). No other text reaches root.

  As built: a command is a request file in the check folder of each
  instance it names (section 8), so the instance name is the folder, as
  for a decision, and `update` is `_update/check/request`. The file holds
  strict JSON, `{"command":"…","approvers":["…"]}`, and `reapply` (the tap on
  a drift notice, section 25) is one more command of the list. `/host` is
  `_host/check/request` with the command `host`, only from the first
  channel (section 32). A command
  without a name is a file in every instance's folder (`pause`, `resume` and
  `ask_again` may come without a name only when `instances` holds exactly
  one); root checks the
  approvers in each run and drops the file where none of them is in the
  subset. A later request of the same command adds its approver to the
  file that root has not read yet; it never replaces the ones there. The channel may leave out an approver it knows root will
  refuse, but root never relies on it. channel-telegram still lets only
  an approver with `update = true` send `/update`.
- **A notice** in the outbox is a short text from root (below).

**Root checks every decision**, in its run, under the instance lock: the
question is open and not expired by root's clock; the action is one of
its `actions`; the channel (its inbox) is one that root sent the question
to; the approver is an `[[approver]]` of that channel (approver IDs are
matched only within their own channel) and of the instance's subset; and
the level is the level of the host or higher. The level comes from the
evidence alone: a decision with evidence is checked as `signed` and is
refused when the signature fails (it never counts as `chat`); a decision
without evidence is `chat`. A decision that fails any check is
refused, logged, and writes nothing. Then root records the decision
(one use) and acts as today (section 10).

### Trust

A channel can say "approved", so it is trusted like a recipe, and more
narrowly than root:

- root installs it; the catalog pins it by version and SHA-256 (section
  27), and doctor checks it;
- it runs as its own user, which replaces today's listener user: never
  uid 0 or gid 0, never a check user, and not the user of another
  channel. For the type `channel`, the rule of section 27 "no plugin runs
  as the listener user, or as a user that shares its group" becomes "no
  other plugin runs as a channel's user, or as a user that shares its
  group". Each channel's spool folders have their own group, with only
  that channel's user in it, so no other plugin can write a question into
  its outbox;
- its long-running process is pinned too: the unit runs `pullgate
  channel-exec NAME` as root (the spec said `ExecStart=+…`; as built it
  is `!…`, below, and the unit hides no path that channel-exec reads). It reads the catalog and the
  channel's settings, makes the checks of section 27 ("Before each
  call": the catalog, the owner, the mode, the folders and the SHA-256 of
  the file) on a file it holds open, then makes its own mount namespace,
  drops to the catalog user, with no other groups, and runs `PATH ARGS…
  serve` from that open file. As built: NAME is optional (the one
  channel); a builtin channel (sha256 = "pullgate") runs from the running
  pullgate binary, wherever `install.sh --bin-dir` put it; the catalog entry must be of the type `channel`, its user
  passes the rules of section 27 ("Users"), and its describe must give
  `question` and `decision`; root makes the channel's spool folders
  first (`_update` too); the request of serve goes on stdin from a
  memory file; the channel's environment is only `PATH`, `LC_ALL`,
  `PULLGATE_PLUGIN_ID`, `PULLGATE_PLUGIN_OP`, the `env` of the catalog,
  and `CREDENTIALS_DIRECTORY` when the secret is a systemd credential of
  the unit. The unit runs it with `ExecStart=!…`, not `+`: `!` only
  keeps `User=` and `Group=` from applying, so every sandbox option of
  the unit still holds channel-exec and the channel (`ProtectSystem=strict`,
  `ProtectHome`, `PrivateTmp`, `PrivateDevices`, `ProtectProc=invisible`,
  the system call filter, the address families, `RestrictNamespaces=mnt`,
  and a capability bounding set of only what channel-exec needs). The
  unit hides no path that channel-exec reads. Inside that sandbox,
  channel-exec adds its own namespace (the hidden folders below), a
  private `/tmp` and `/var/tmp`, every mount read-only and without setuid
  (`mount_setattr`, recursive; on a kernel before 5.12, `/` and the
  hidden folders; only the channel's spool folders and its state folder
  are writable, with no setuid, no devices and no programs), `no_new_privs`, an empty capability bounding set, and
  no other groups. The state file and the secret file of the channel must
  not show a hidden folder: a state file inside one, or a state folder or
  secret path that is `/`, a hidden folder or a parent of one, is an
  error (a secret file inside `/etc/pullgate` is fine: it is bound back
  alone, read-only). `spool_dir` of `listener.toml` must be root's spool.
  Describe of the channel also runs as the channel's user in such a
  namespace (on a thread of its own), in channel-exec and in doctor, so
  the channel's user never runs where root's files show. Any failure
  stops channel-exec before the channel runs, and the unit starts it
  again after 10 seconds;
- it can write only into its own inbox: decisions for open questions, and
  commands of the fixed list. It cannot read root's state, the trees, the
  config of an instance, or another channel's files. File modes alone do
  not ensure this (an instance config may be 0644), so in its mount
  namespace `channel-exec` hides `/etc/pullgate`, `/var/lib/pullgate` and
  all of the spool (a tmpfs over it, with only the channel's own folders
  bound back), whatever their modes, before it drops its rights. It gives
  the channel only its own settings, on stdin. A channel that is added
  later is hidden from the others in the same way;
- its secret (a bot token, for example) is a file that only its user can
  read; root never reads it, except during `pullgate approver pair`
  ("Pairing and removing an approver"), `pullgate doctor --telegram`
  (section 18), which only calls `getMe` and `getChat` with it, and
  `pullgate bootstrap --add` that made a new deploy key (section 17 step
  4), which only calls `sendMessage`, once for each new key.

At the level `chat`, root must believe the channel's word that the
approver tapped, as it believes the listener today (rule 4). The level
`signed` removes that trust: the channel only carries a signature that it
cannot make.

### Assurance levels

The level is a host setting: `approval_level = "chat"` (the default) or
`"signed"` in the instance config; `listener.toml` may set a floor for
every instance.

- **`chat`**: the channel saw a known approver choose the action in the
  configured chat or room, on the original question message, and the
  message was not edited. For Telegram these are the checks of section 9
  and THREAT-MODEL.md T1, as today.
- **`signed`**: the approver signed the question record and the chosen
  action with a passkey (WebAuthn). The challenge is
  `SHA-256("pullgate-approval-v1\n" + RECORD + "\n" + ACTION)`. RECORD
  is the canonical record, as JSON with no spaces, these fields in this
  order, times as RFC 3339 in UTC with seconds, and strings as Go's
  `encoding/json` writes them:
  - a commit (and a drift re-apply): `kind` (`"commit"`), `question_id`,
    `host`, `instance`, `repo_sha256`, `sha`, `old_sha`, `actions`,
    `text_sha256`, `asked`, `expires`;
  - an update: `kind` (`"update"`), `question_id`, `host`, `version`,
    `file_sha256` (the release file), `installed` (the version that runs),
    `actions`, `text_sha256`, `asked`, `expires`.

  The build adds a test vector for each: a fixed record, its JSON bytes
  and its challenge. So one signature is good for one
  action only: a signed Skip can never be sent as an Apply. A host set to
  `signed` refuses a `chat` decision, also from the same person.

**Root's checks of a signature.** Root checks, in this order, and refuses
on the first failure: `clientDataJSON.type` is `webauthn.get`; its
challenge is exactly the challenge that root computes from its own record
and the action of the decision; `origin` is exactly the configured origin
(not only a host under the relying party ID); `crossOrigin` is absent or
false; `rpIdHash` is the SHA-256 of the configured relying party ID; the
flags UP (user present) and UV (user verified, a PIN or a biometric) are
set; the credential ID is one of the approver's; the signature over
`authData || SHA-256(clientDataJSON)` is good with the approver's public
key (ES256 or Ed25519 only). Root keeps the `signCount` of each
credential in its own state: when the stored count or the new count is
not zero, the new count must be higher than the stored one, else the
signature is refused and logged (a cloned key). One credential may sign
for several instances and for an update, so root reads, compares and
writes the count under one host-wide lock of the credentials
(`/var/lib/pullgate/approvers.lock`), held from the read until the new
count is synced to the disk, before it acts. The count never moves back. A synced passkey (the flag BE) always reports 0,
so the count proves nothing for it, and "the approver's device" is then
also the approver's cloud account; `refuse_synced_passkeys = true` in
`listener.toml` refuses such credentials. Both algorithms can be checked
with the Go standard library; the build adds a WebAuthn library only
with a reason in the pull request (AGENTS.md, "Dependencies").

**Enrollment of a passkey.** Only on the host, by root:
`pullgate approver add NAME --channel CHANNEL --id ID`. It prints a
one-time registration link to the static page (below) with a fresh
challenge; the owner makes the passkey there; the page shows the result
as a short text, and the owner pastes it into the same command. Root
checks the registration (the challenge, the origin, `rpIdHash`, UP and
UV, the algorithm ES256 or Ed25519; attestation `none` is allowed, as
the key is bound by this ceremony, not by its maker) and prints the
credential ID and a fingerprint of the key. It writes `credential_id`,
`alg` and the public key into a `[[passkey]]` of that `[[approver]]` in
`listener.toml` (root's, 0644 at most). A channel never takes part: a key that came
through a channel could be the attacker's. Doctor checks every entry. To
revoke a key, remove it from `listener.toml`.

**The signing page** is a static file on an https origin that the owner
controls (the relying party ID); pullgate serves no page (rule 4). The
channel's message links to it with the record and the actions. The page
shows host, instance (or version), the action, the full SHA and the old
SHA, the expiry and the text of the question, checks the text against
`text_sha256`, and computes the challenge itself from the record; it
never takes a ready challenge. The other fields (`question_id`,
`repo_sha256`, `asked`) it takes from the link as they are. Root
rebuilds the challenge from its own record, so a channel that puts a
false record into the link only gets a signature that root refuses. Core
cleans the text (section 12) before the question goes out; `text_sha256`
is the SHA-256 of exactly those UTF-8 bytes, and the channel and the page
show them as they are. The record and the text go in the fragment of the
link (after `#`), which the browser does not send to the server. The assertion goes back to the channel
without a port on the host: the page shows it as a short text, and the
approver sends it to the chat of the channel, which the channel polls
(as built; the chat is the relay). The
relay is not trusted: it can drop a signature but not make one. A page or
origin that an attacker changes can show one thing and sign another
(THREAT-MODEL.md T36).

**Update and level.** `/update` changes root's binary for every instance
on the host. Its question record is the update record above. It needs the
highest level of any instance on the host, and an approver that
`listener.toml` lists for the host (`update = true`), not one of an
instance subset.

### More than one channel

The instance config may name several channels. Root writes the question
to the outbox of each channel that can show it. The first valid decision
wins: root takes the inbox files under the lock, in the order in which
it reads them (never by a time that the channel set), and records one
decision. Root reads and checks every file of the batch first, and
records the decision only after that: when one batch holds different
valid actions for one question, `skip` wins and nothing is applied. Root then writes a `closed` entry
to the outbox of every other channel, and each channel closes or edits
its message ("This question for SHA was decided by NAME on the channel
X."). A decision that comes later
is refused as a decision for a closed question.

### Another channel plugin

The `plugin` of a `[[channel]]` is the full ID of any `[[plugin]]` with
`type = "channel"` in `/etc/pullgate/plugins.toml` (section 27). To go
from Telegram to it, root installs the plugin file, removes the state file
of the old channel, and changes three files of `/etc/pullgate`: the catalog
entry, the secret, and `listener.toml`. No instance config, unit or repo
changes. On Windows only channel-telegram works: the agent has it built
in, and the loader refuses any other.

Every rule of this section holds for it. As built:

- **Root checks the plugin, not only channel-exec.** `run`, `apply`,
  `pullgate update`, `pullgate reboot` and `pullgate add` check the plugin
  of each channel under their lock, before they read what it wrote and
  before they ask on it: it is in the catalog, it is of the type
  `channel`, and its file has the owner, the mode and the SHA-256 that
  section 27 needs. The channel-telegram that is part of the pullgate
  binary needs no check. A `[[plugin]]` with that ID replaces it, and is
  checked as any other; so a catalog that cannot be read refuses every
  channel, and no catalog is fine for a host that has only Telegram.
- **A channel that fails the check is refused.** It may still run, so:
  - Its decisions and requests are removed and logged, unread. They never
    count later, and they do not start the path units again and again.
    Its requests count for the limit of one check a minute. `run` and
    `apply` look at the plugin before they wait for the lock and again
    under it; one bad look is enough.
  - It is taken out of every open question. A question that no other
    channel got is closed, and its commit is asked again when the plugin
    is good (`/update`, `/reboot` and `/add` are sent again by a person).
    So the old question cannot be answered later. For a re-apply
    question, the next drift run sends its notice with the button again.
  - It gets no question and no drift notice (that one comes later). A
    notice, a reply or an edit of an instance goes to the other channels
    of the instance. With none, it waits in the outbox of the refused
    channel: the result of a boot, for example, must not get lost.
  - As the first channel, the command stops with the error (exit 78), and
    the approval of the `auto` mode is removed too (it is queued again
    later). A decision of a later, good channel waits until the first one
    is repaired; `pullgate-channel-wake.timer` starts the unit for it
    again and again until then, and each start fails.
  - As a later channel, it is left out, and the others go on. In
    `pullgate add`, a removed decision may have been a Skip, so an Apply
    in the same start is not used.
  - For the host check (section 32), a refused first channel counts as a
    listener that is not alive: no OK ping, no notice, and no answer to
    `/host`.
- **The check is of the file, not of the process.** After root changed
  both the file and the catalog, a process of the old file counts as the
  new plugin until its unit starts again. So stop the unit first (the
  README has the steps).
- **Its settings are not read by root.** They go to `serve` as they are
  (at most 4096 bytes), and `serve` must refuse settings that it does not
  know, with an error in the journal. Only for channel-telegram the loader
  checks `chat_id`, `private_chats` and `api_url`.
- **The IDs of its approvers** are 1 to 128 of the characters `A-Z a-z
  0-9 @ + _ . : = / -` (an account name, an e-mail or a chat address), so
  an ID is safe in a log line and in a message. On channel-telegram an ID
  is a string of digits.
- **Its secret** comes in the same way: `secret_file`, else the systemd
  credential `bot-token` of the unit. The name of the credential, and of
  the file `/etc/pullgate/bot-token` of the first channel, is the same for
  every plugin. A plugin that needs no secret still needs the file; it may
  be empty.
- **Doctor** has a line for each channel, with any plugin, and checks the
  owner and the mode of its secret (section 18).
- **Only for channel-telegram:** `pullgate approver pair`, the message of
  `bootstrap --add` with a new deploy key (with another first channel,
  bootstrap prints the key only), `doctor --telegram`, and `pullgate
  listen` (units from before channel-exec), which refuses another first
  channel. Bootstrap sets up Telegram; the owner changes it after that.

What a channel plugin must do, next to "What a channel does" above:

- The texts of root are at most 4096 characters, in a small part of HTML:
  only `<b>`, `<code>` and `<pre>`, with the text escaped (`&lt;`,
  `&gt;`, `&amp;`, `&#34;`, `&#39;`). Root has cleaned the text already
  (section 12). A channel may change the form, but not the words.
- It writes each file of the spool as section 8 says: a name that starts
  with `.tmp-`, then a rename, in its own folders only. After it showed a
  message it saves its state, then writes the receipt, then removes the
  outbox file, in this order.
- For the heartbeat of the host check (section 32), the first channel
  writes the file `alive` in the folder of its `state_file`, mode 0600,
  after a good contact with its service, at most once a minute. Without
  it no heartbeat is sent (fail closed).
- The state file may hold the state of the plugin that ran there before.
  channel-telegram refuses a state that it does not know, and says to
  remove the file. So remove it when you change the plugin.
- A `notice` in the spool of the updates can have `expires` (section 8):
  the notice of a new release. The channel must show its text. It may also
  show one button until that time. A choice on it follows section 9: only an
  approver with `update = true`, once, and it writes the request of `update`,
  never a decision. A channel without the button changes nothing: the text
  names `/update`.
- It passes the conformance suite, `internal/channel/channeltest`: that
  suite starts the plugin as a program, so the plugin may be in any
  language. The suite is a Go package of this repo, so it runs from a
  checkout of it: write a test as in `internal/channel/channeltest/room`,
  with the program, its version and a small `Chat`.

The tests use two channels that are not Telegram:
`internal/channel/channeltest/room` (it passes the suite, and the
end-to-end test moves a host from Telegram to it), and
`test/units/fakeroom.py` (step 14 of `full-loop.sh` runs it under the
real units).

### Private chats

With `chat_id`, a channel-telegram channel has one chat: a private chat
or a group. In a group, every member reads every question, also a member
who is not an approver, and a group can get new members. So
channel-telegram has a second form, with one bot and one `[[channel]]`
(code6x/pullgate#164):

```toml
[[channel]]
name = "telegram"
plugin = "code6x.pullgate/channel-telegram"
[channel.settings]
private_chats = true          # instead of chat_id
```

- In Telegram, the ID of a person's private chat with the bot is the
  person's user ID. So the channel needs no new ID: it sends to the `id`
  of each `[[approver]]` of the channel. A person must write to the bot
  once (`/start` in a private chat) before the bot can write to them.
- **Who gets what.** Root puts the IDs of the instance's approvers on the
  channel into every message of an instance: a question, a reply, an
  edit and a notice (and a drift notice). The channel sends each to the
  private chat of those approvers only. A message of an instance without
  IDs (from an older pullgate, when root could not load the approvers,
  or the notice about an outbox file that cannot be read) goes only to
  the approvers with `update = true`, never to every approver. A message about an update of pullgate
  or an add of an instance (section 34) goes only to the approvers with
  `update = true`, one about a reboot
  only to those with `reboot = true`, and a notice of the host check to
  every approver of the channel.
- **Copies.** The channel keeps every copy of a question (and of a
  notice with a button): the chat, the message ID and the SHA-256 of the text
  that Telegram gave back (`copies` in its state). A reply goes to each
  chat of the question, as a reply to the copy there; an edit changes
  every copy. A result of an update, a reboot or an add goes only to the
  approvers who have the flag (`update` or `reboot`) when it is sent: a
  person who lost the flag after the question gets no result.
- **A tap counts only in the tapper's own private chat:** `chat.id` is
  `from.id` (a group's ID is below 0), on the copy that the channel sent
  to that chat, with all other checks of section 9. The first tap wins:
  the channel edits every copy ("Apply tapped by NAME.") and removes
  every button. A tap on another copy after that does nothing. A
  command and a signed text count the same way only in the sender's own
  private chat, and the answer goes there. A tap anywhere else writes
  nothing and is answered "This question is closed."; a message of
  anyone else gets no answer. The limits of `/help` and of the hint
  "Not a command" are kept for each chat.
- **A chat that fails.** When the question cannot reach one approver's
  chat for a while (a network error, 429, 5xx), the other copies count
  at once, the listener saves them, and the outbox file stays: the next
  round sends only the missing copies. A chat that Telegram refuses for
  good (for example, the person blocked the bot) is logged and left
  out; it never makes the others lose the message, whatever the order of
  the chats. The same holds for a notice, a reply, a drift notice and an
  edit: while one chat fails for a while, the outbox file stays (at most a
  day), and the next round goes only to the chats that did not get it. For
  these, the listener keeps in memory who got the file, not in its state.
  So after a restart in that time, a chat can get a notice, a reply or a
  drift notice (with a new button) a second time: a second copy is better
  than a lost one, and the button only makes a request, which root checks:
  a re-apply by its own drift record (section 25); a reboot and an update by
  the approver and the limits of `/reboot` (section 33) and `/update`
  (section 15). Then root asks the normal question. For an update it first
  looks for the newest release and checks it. Without a restart, a notice
  with a button that was tapped in one chat before another chat got its copy
  is not sent there (one tap per notice). The later messages of that instance
  wait in this time, for every approver, so that their order stays; the
  messages of other instances do not wait.
- **A switch from `chat_id`.** A question or a drift notice that was
  sent to the old chat has no copies: it can no longer be tapped or
  edited (fail closed). Ask again with `pullgate status NAME
  --ask-again`.
  This edit by hand is drift of bootstrap's baseline: after it, root runs
  `pullgate listener accept` (section 17) and restarts the channel unit.
- The command menu is set for the private chat of each approver.
- `pullgate doctor --telegram` checks the chat of each approver (section
  18).
- A host has one `getUpdates` loop for the bot, so there is no conflict,
  and the channel can edit all copies at once.

### Pairing and removing an approver

`pullgate approver pair NAME [--channel CHANNEL] [--update]` adds an
`[[approver]]` for a Telegram channel, as root, without a typed ID:

- It refuses a name that is not valid or that the channel has already,
  and a channel that is not channel-telegram.
- **Root reads the bot token.** Only one `getUpdates` loop may run for a
  bot, so root stops the channel's unit (`pullgate-listen.service` for
  the first channel, `pullgate-channel@CHANNEL.service` for the others)
  (always: a unit that is starting again would read Telegram too), reads
  the token itself, and reads Telegram with it. The token is the
  channel's `secret_file`, else the credential file of its unit
  (`CONFIG_DIR/bot-token` for the first channel,
  `CONFIG_DIR/channel-CHANNEL.secret` for the others). Root opens it
  without following a link, in folders that only root can write, and
  takes only a regular file with no rights for group or others, of at
  most 4 KiB, in the shape of a token. It prints the bot's name, so that
  a swapped token shows. It starts the unit again when it ends, also on
  an error, if the unit was running before (`ActiveState` not
  `inactive` or `failed`, so also a unit that waits to restart). For
  at most 10 minutes the channel does not run: no questions go out, and taps and commands on
  this channel are lost (pairing reads them). A `pair` that is killed
  leaves the unit stopped: start it with `systemctl start`.
- It makes a one-time code, as bootstrap does (section 17): 8 random
  digits, valid for 10 minutes. The code counts only in a private chat
  with the bot, from a person (not a bot). A code from a group or a
  channel uses the code up. Five wrong codes stop it. A timeout, a
  wrong code, a group, or an ID that is an approver of the channel
  already writes nothing.
- It appends `# Paired by pullgate approver pair on DATE.` and the
  `[[approver]]` (with `update = true` when `--update` is given) to
  `listener.toml`. The write is the one of `pullgate approver add`: under
  the host-wide lock, only when the file did not change since it was
  read, through a temporary file with the same owner and mode, checked
  by the loader before the rename.
- It sends "you are paired as the approver NAME" to the new approver.
  With `chat_id`, it says that the approver must be in that chat too.

`pullgate approver remove NAME [--channel CHANNEL]` removes the
`[[approver]]` tables of NAME (on one channel, or on all) and the
`[[passkey]]` tables of NAME on those channels, as root:

- It refuses while an instance config (every `CONFIG_DIR/NAME.toml`,
  listed in `listener.toml` or not) names NAME in `approvers` and NAME
  would be gone from every channel, and it names the file.
- It refuses when an instance that can be approved today could not be
  after the removal (for example at the level `signed`, when NAME held
  the only passkey), and names the file.
- It refuses a `listener.toml` with the old keys at the top (as `pair`
  does): first replace them with the `[[channel]]` and `[[approver]]`
  that `pullgate doctor` prints.
- It removes only the exact lines of each table: the header, the keys,
  and the comment that pullgate wrote just before it. It refuses a table
  with a key that it does not know, and approvers or passkeys that are
  not written as `[[approver]]` or `[[passkey]]` tables (for example an
  inline array). Then the file is edited by hand.
- It loads the result and checks that exactly these tables are gone,
  before the rename (the same write as above). The flags `update` and
  `reboot` go with the table.
- It restarts the running channel units (`systemctl try-restart`), so
  the channel drops the person's taps and commands, also on copies sent
  before. It restarts them also when a step after the write of the file
  failed. Root checks every decision against the approvers that it
  loads for each run, so root refuses them at once.
- When no approver with `update = true` (or `reboot = true`) is left, it
  still removes the person (a lost phone must be easy to remove) and
  prints a warning: nobody can approve `/update` and `/add` (or
  `/reboot`) then.

After an edit of `listener.toml` by hand, restart the channel units.

### Notices

Notices (applied, failed, paused, drift, a new release …) stay a channel
capability (`notice`), and are not moved to the sinks of section 28:

- the owner decides in the channel, and some notices carry a button (a
  drift re-apply, an update). As today, such a button is only a request,
  a command of the fixed list from a checked approver: it never applies
  anything. Root then asks a normal question, with its own record and
  every rule of sections 10, 15 and 25 (at most one open question, not
  paused, broken or held, `questions_per_day`, re-apply still allowed,
  the applied SHA). Only the decision on that question can act, so a
  listener or channel that was taken over can at most make root ask
  (THREAT-MODEL.md T2);
- a sink is for machines (a dashboard, GitHub), cannot carry a decision,
  and is not trusted to show anything to the owner.

A notice may also go to sinks as an event, as today; a sink never
approves.

### The move from today's Telegram code

- Today's listener becomes the first channel plugin,
  `code6x.pullgate/channel-telegram`, built into the pullgate binary
  (`args = ["plugin", "channel-telegram"]`, pinned with sha256 =
  "pullgate"), so `pullgate update` updates it with the binary.
- Its config becomes a `[[channel]]` in `listener.toml` (name, plugin,
  `secret_file`, settings `chat_id` and `api_url`) and one `[[approver]]`
  for the owner, with `update = true`, so `/update` keeps working. The old keys `owner_id`, `chat_id`, `api_url` and
  `token_file` keep working for at least six releases and until a date
  that the build pull request writes down; until then they mean that
  channel and that approver. `pullgate doctor` prints the exact new
  config, as it does for an old `[github]` block (section 22), and a note
  with the date.
- The checks of a tap, the edit-hash check, `/check`, `/status`,
  `/pause`, `/resume`, `/ask_again`, `/update` and `/doctor` move with
  it, unchanged.
- `pullgate bootstrap` writes the new config. The Windows agent moves in
  a later step; until then it keeps its own Telegram code.

### What the build rewrites

The build changes these rules and sections, in the same pull request as
the code: rule 2 (the code becomes the `question_id`, seen by every
channel but never trusted alone), rule 4 (the listener, the bot token and
`owner_id` become a channel, its secret and its approvers), section 3
(users), section 4 (the files: `listener.toml` is no longer readable by
one listener group; each channel gets its secret file and its spool
folders), section 8 (one outbox and inbox for each channel; the inbox
format changes from `{"code","action"}` to `question_id`, `action`,
`approver` and `evidence`, at most 4 KiB, one owner for each folder),
section 9 (a channel's checks of a tap), section 12 (core cleans the
text, the channel shows it as it is), section 15 (the update record),
sections 17 and 18 (bootstrap and doctor: channels instead of the bot
token and the listener), section 25 (the drift button
stays a request; it names its approver), section 20 (a recipe template
may not set `approval_level`, `approvers` or the channels of an
instance: bootstrap sets them from root's defaults and the floor of
`listener.toml`), section 27 (the users and groups of a channel,
`channel-exec`), and THREAT-MODEL.md T1, T2, T18b and T21.

### No port

pullgate still opens no port. Every channel on the host connects out
only, as Telegram's long poll does today (rule 4). A channel that can
only receive webhooks needs a relay outside the host that the channel
polls; the relay is outside the gate, and at the level `chat` it is
trusted like the channel. At the level `signed` it can drop a decision,
but not make one.

## 31. Release sources (`source` plugins)

pullgate downloads files from releases: a recipe (section 19), and a
release of itself (sections 15 and 16). A **release source** is a
plugin (section 27) of the type `source` that finds a release of a
project and downloads its files. pullgate ships
`code6x.pullgate/source-github`, the releases of a project on
github.com; it is the only code of pullgate that knows the URLs of
GitHub releases. Other sources (GitLab releases, Forgejo releases, a
plain HTTPS folder with `SHA256SUMS`) need no change in core.

**A source is never trusted on its own.** What it downloads is checked
as before: core hashes each file itself, `SHA256SUMS` must match, and a
verifier (section 29) checks the evidence against root's policy. A
hostile source can refuse a release or give a bad file, which these
checks refuse; it cannot make root accept a file.

**The contract (version 1).** Every call gets a ref: `base`, the base URL
of the forge or server (`https://HOST[:PORT][/PATH]`, no user, query,
fragment or trailing `/`; `http` only for a test server on
`127.0.0.1:PORT`), and `project`, its path (one to four parts of
`A-Za-z0-9_.+-`, no `.` or `..`). Both come from root's command line,
or for a manager from root's allow entry of the project that a new
entry of `instances.toml` names, after a tap (section 23; a recipe URL
of the entry gives the base only when it is the base of that allow
entry, or, with `test_server`, a test server). A commit never chooses
the source plugin. Before any other call, core calls `describe` and checks
it (section 27: the ID, the contract and its version, the version, the
three operations). Besides `describe`, three operations; none reads a
commit:

- **`lookup`** `{"base", "project"}` answers `{"project": "…", "id":
  "…"}`: the canonical path of the project (for example the exact case
  of the forge), and its stable ID where the forge has one (it stays
  when the project is renamed, and changes when it is deleted and made
  again). `describe` lists `stable_id` in `can` when it gives one.
- **`resolve`** `{"base", "project", "version"}` (X.Y.Z, or `latest`
  when `describe` lists `latest` in `can`) answers `{"version": "X.Y.Z",
  "files": […], "evidence": {"FILE": "BUNDLE"}}`: the files of the
  release, and the evidence file of a file when it has one.
- **`fetch`** `{"base", "project", "version", "name", "dir", "max"}`
  downloads the one file `name` of the release into `dir`, at most `max`
  bytes, and answers `{"size": N}`. It writes only `dir/name`, as a new
  file (a file or a link there already is refused).

Core checks every request (also the plugin, in `pullgate plugin`), and
every answer: the version that was asked for (for `latest` an X.Y.Z),
at most 1000 file names of at most 255 characters of `A-Za-z0-9_.+-`
that do not start with `.` or `-`, each once, and evidence that is another file of the release; a
canonical path and an ID of at most 64 characters of `A-Za-z0-9_.:-`.
For `fetch`, core makes `dir` itself (never the caller): a new folder
of root, 0700, in the temporary folder of root; the new folder and each
folder above it must pass the check of rule 6 (a folder that others can
write only with the sticky bit, like `/tmp`), else nothing is called and
the error says to unset `TMPDIR`. After the call it reads `dir/name` itself:
the folder must hold only this entry, a regular file (opened without
following a link), at most `max` bytes. Then it removes the folder, in
every case. The size in the answer must be the size of the file.
Every error, timeout and bad answer is a failure: nothing is used.

**The user.** `fetch` writes into a folder of root, so a source of the
catalog must have the user root for `fetch`; `recipe fetch --source`
refuses another user before any download. Like a verifier, a source of
the catalog is inside the trust boundary of root (THREAT-MODEL.md T37):
add only sources you trust as much as root.

**source-github** (`code6x.pullgate/source-github`, `can`: `latest`,
`stable_id`). It serves only the base `https://github.com` (and a test
server on `http://127.0.0.1:PORT`, whose API is under `/api/v3`), and a
project OWNER/REPO.

- `lookup`: `GET https://api.github.com/repos/OWNER/REPO`: `full_name`
  (it must be OWNER/REPO in another case at most) and `id`.
- `resolve`: `GET https://api.github.com/repos/OWNER/REPO/releases/tags/vX.Y.Z`
  (or `/releases/latest`). The tag must be `v` and the version asked
  for; a draft is refused, and a pre-release only for `latest`. The files are the names of
  its assets; a name that pullgate cannot use is left out. The evidence
  of `FILE.tar.gz` is `FILE.sigstore.json`, or else the only
  `*.sigstore.json` of the release (pullgate's own releases have one
  bundle for all files).
- `fetch`: `GET https://github.com/OWNER/REPO/releases/download/vX.Y.Z/NAME`.

Every request has TLS 1.2 or newer and no proxy (only `pullgate update`
uses the proxy of `https_proxy`, section 15). A redirect must stay on
HTTPS (GitHub sends release files to its storage), at most 5. An answer
of the API is read up to 1 MiB (a release with some hundreds of assets
is refused). It sends no token: the API allows 60 requests an hour for
each IP address, and a fetch makes one. So a host must reach
`api.github.com` as well as `github.com` and its release storage, and a
fetch fails (nothing written) when the API refuses. Its catalog
entry is built in: the pullgate binary with `plugin source-github`,
pinned to itself, user `root` (as the downloads ran before), time limit
10 minutes.

**Conformance.** Every source that pullgate ships passes the suite in
`internal/source/sourcetest`, with a fake server: `describe`, `resolve`
of a version and of `latest`, `lookup`, `fetch` of the same file twice,
and the refusals: an unknown release, a release of another project, an
unknown file, a file over the limit, a link in the folder (the plugin
must not write through it), bad JSON and bad requests (an unknown key,
a name with a slash, a relative folder, no limit, `latest` for `fetch`,
a project with `..`, a base with a user or plain http), a ref that the
source does not serve, and a server that does not answer (the time
limit stops it). A second source of the tests, a plain folder on a web
server (`BASE/PROJECT/X.Y.Z/NAME`, every file listed in its
`SHA256SUMS`), passes the same suite, and installs a recipe end to end
through `recipe fetch`, checked by verify-gh.

**Where it is used.** `pullgate recipe fetch`, bootstrap, the update of
a recipe and the adds of a manager download each recipe through
source-github in this process, unless root names a source of the
catalog: `pullgate recipe fetch --source ID`, or the `source` of an
`allow` entry of a manager (section 23; the manager calls that source
on Apply, after `source.CheckCatalog`) (`--source
code6x.pullgate/source-github` is the one in this process, unless the
catalog has its own entry with that ID). A version folder is used again
only for a fetch of the same kind (a URL, or the same source and
`--base`); else the error says to move it away. A recipe fetched with the
second form (`--base`, `--project`) is checked and unpacked: bootstrap
`--recipe` takes a recipe URL and refuses its folder (its record has no
URL). The add of a manager sets up an instance from a recipe that the
source of root's allow entry names (section 23), and `recipe update`
and `recipe use` of such an instance go through the source of its
record (section 21); `recipe use` takes the folder of a fetch with the
second form when its source, base and file are those of the record. `pullgate doctor` shows each
shipped source and its version (section 18). `pullgate update` finds
each release of pullgate and gets its files through source-github in
this process, and the built-in `install.sh --from-dir` checks them
(sections 15 and 16): it downloads no release file then (only the
pinned gh, once, when `[updates] gh` is not set and the host has no
good `/usr/bin/gh` and no good kept copy). `install.sh` downloads a release by itself only for a
first install (where no pullgate and no plugin is on the host yet) and
for a run by hand: one fixed release URL on github.com, checked with the
host's gh, or the pinned gh on a host without one (section 16,
THREAT-MODEL.md T35).

## 32. The host check (`[host_check]`)

Each instance's `health` checks the change of that instance, and a failure
rolls back or holds that instance (section 10). Nothing checks the host as
a whole: after an apply of instance B, nothing checks what instance A set
up; between applies nothing runs; and when the host or the listener is
dead, no message comes at all. The host check is one check of the whole
host, set by root (code6x/pullgate#163). It only reports: it never rolls
back, holds or pauses anything, and it never changes the result of an
apply.

### The config

An optional table of `/etc/pullgate/listener.toml`. The owner edits it by
hand, as `[updates]`:

```toml
[host_check]
command = ["/usr/local/sbin/host-check"]  # an argv list, an absolute program, a gate file (section 4)
timeout = "2m"            # the default; 1s to 25m
interval = "1h"           # the default; 5m to 168h, or "off": only after applies and boots
notices_per_day = 3       # the default; 1 to 100
heartbeat_url_file = "/etc/pullgate/heartbeat-url"            # optional
heartbeat_fail_url_file = "/etc/pullgate/heartbeat-fail-url"  # optional, needs heartbeat_url_file
```

- Unknown keys, keys not in lower case, a relative program, and values out
  of range are config errors of `listener.toml` (the listener and root
  both refuse the file).
- **Why `listener.toml`, and not a repo or the instance config.** The host
  check watches the applies, so an apply must not be able to change or
  turn it off by a commit (rule 1, THREAT-MODEL.md T5). It is for the whole
  host, not one instance, and `listener.toml` is root's host-wide file.
  The names follow the issue; `heartbeat_*_url_file` say that the value is
  a path of a file, not a URL.
- The bootstrap baseline of `listener.toml` (section 18) leaves out
  `[host_check]`, as `[updates]`: the owner adds and changes it by hand.
  Doctor checks its values and its files at each run instead.
- On Windows the table is a config error (not supported yet).

### The command

As the drift command (section 25):

- It runs as **root**, with no tree, in `/`, with the environment `PATH`,
  `LANG=C.UTF-8` and `PULLGATE_HOST_CHECK=1` only, in a unit with the
  sandbox of `pullgate-drift@.service` (below).
- Its program is checked as a gate file before **each** run (owner root,
  not writable by others, safe folders). A program that fails the check is
  a failed check, and it does not run.
- Exit **0**: OK. Exit **1**: problems, one per line. **Anything else**,
  the timeout (the whole process group is killed) or a signal: "host
  check failed", with its last lines.
- It must only read, print names and short facts (never the content of a
  host file: its output goes to Telegram), and print stable text: no
  times, no counters, a fixed order.
- The output is cleaned and cut like the output of a drift command
  (section 12): each line cleaned, at most 300 characters; the record
  keeps the first 20 lines of problems, or the last 5 lines of a failed
  check. Of the output, the last 64 KiB are kept.

### When it runs

1. **After every apply and every rollback** of any instance: after the
   instance's `health`, after a rollback, after a failed apply that is
   held, after a failed fix forward, after an apply again (section 25),
   and after the health after a boot (section 10). The apply process saves
   its state first, then starts `pullgate-host-check@NAME.service` and
   waits for it, at most `timeout` plus 2 minutes. The message of the
   apply ("Applied …", "Rolled back …", "… failed …") gets one more line:
   `host check: OK`, or `⚠ host check: PROBLEMS (N)` and the first 5
   lines as code, or `⚠ host check failed (exit N)` and its last lines,
   or `⚠ host check: no result after this apply` when the unit wrote no
   result for it. The apply writes a random ID to
   `_host/apply-NAME.id` first; the run reads it under the lock of the
   host check, before the check, and writes its result with that ID to
   `_host/apply-NAME.json` (both root, 0600). The apply takes only a
   result with its own ID, so never the one of another run, and removes
   both files. When the lines would make the message longer than one
   Telegram message (section 12), only the first line is added, with
   "(the lines: pullgate status --host)", and the result is not marked as
   seen, so the timer sends its lines. None of these changes the
   result of the apply, its state, its events or its rollback.
2. **Once after each boot**: the first timer run after a boot (3 minutes
   after it) whose kernel boot ID differs from the one of the last run.
   When a run is cut before it has a result (its unit is stopped, or the
   host goes down), the next timer run runs the check again, also with
   `interval = "off"`. After 3 cut runs in a row (also when each one took
   the host down) it does not try again at once: the check counts as failed (with its notice), and the next run
   comes as usual.
   It waits while any instance has an apply in progress, also one staged
   for a reboot whose health after the boot has not run yet. A run after
   an apply also records the boot ID, so the run of point 1 after the
   health after a boot counts as the run after the boot.
3. **On the timer**: `pullgate-host-check.timer` starts
   `pullgate-host-check.service` every 5 minutes. It runs the check only
   when `interval` has passed since the last run of any kind (with one
   minute of slack), after a boot, or when the last run was after an
   apply and the apply did not show its result in full (also with
   `interval = "off"`). With `interval = "off"`, only point 1
   and 2 run, and a timer run only sends a result that the owner has not
   seen yet (a notice that `notices_per_day` held back), once the limit
   allows it. So the owner sets the interval in `listener.toml` and never
   edits the timer.

**Never during an apply.** A timer or boot run takes the lock of the host
check (`/var/lib/pullgate/_host/lock`) with no wait, then the lock of
each instance with no wait (opened read-only, as the
drift run, section 25), and holds them all while the check runs. It takes the
instances of `listener.toml` and every instance config in `/etc/pullgate`, as
one that is not in the list may apply too (section 13). When one
is busy, or an instance has `in_progress` in its state, it logs "busy:
…" and does nothing; the next timer run tries again. An instance that
never ran has no lock file, and its first run could apply during the
check. So the first step of the unit (`--prepare`, below) makes the
missing lock files, and a timer run that still finds none also logs
"busy" and does nothing. So it never sees a
half-applied host, and an apply that comes during a run waits for it (at
most `timeout`). One limit: an instance whose config is added
while the check already runs is not in its list, so its first run does
not wait for that one check. As with a drift run (section 25), a tap near the end of
the time limit of its question may so come too late and be refused as
expired (fail closed); keep `timeout` short (the default is 2 minutes).
An apply that was cut off keeps `in_progress` until the owner resolves it
(section 10; the log line says how, also for an instance that is off,
paused or gone): until then, timer and boot runs skip with a warning in the
journal, the heartbeat stops (so the outside watcher alerts), and doctor
reports the old last run. The run after an apply holds no instance lock (its own
apply holds the lock of its instance); it waits for the lock of the host
check, at most `timeout` plus one minute, then gives up with "busy".

### The notices

Only timer and boot runs send notices, to the outbox of the host check
(`/var/spool/pullgate/_host/outbox`), which the listener reads when
`listener.toml` has `[host_check]`. With more than one `[[channel]]`
(section 30, "More than one channel"), only the first channel gets
them: only its serve data has `host_check`, and root makes the spool
folder `_host` only for it. The record keeps a key of each result:
empty for OK, `problems:` and the SHA-256 of the cleaned lines, or
`failed`, and the key that the owner saw last (`sent_key`).

- A notice goes out when the key differs from the key that the owner saw
  last. So the same problems are sent once; other problems are sent; a
  failed check is sent once until the result changes; the first OK run
  sends nothing.
- **OK again**: one notice "✅ host check: OK again." when a run is OK after
  problems or a failure that the owner saw.
- A run after an apply sends no notice: the message of the apply shows
  its result. When that message is in the outbox of the first channel,
  the apply process writes its key as the one that the owner saw last
  (`sent_key`, under the lock of the host check), unless the owner saw the
  result of a newer run already (`sent_at` is the time of the run). When a newer run replaced the record
  meanwhile, its result stays unseen, also with the same problems as
  before. With
  `private_chats = true` on the first channel, it does so only when every
  approver of that channel is an approver of the instance, because each
  of them gets the notices. So problems that an "Applied" message showed
  are not sent again by the timer. When no message showed the result (the
  apply stopped waiting, the outbox could not be written, the instance
  has no approver on the first channel, or `listener.toml` does not list
  it), the next timer run runs the check again and sends what it finds
  then. Problems that are gone by that time are not sent.
- One limit: the apply process waits at most 10 seconds for that lock.
  When another check holds it longer, the record keeps what the owner saw
  before: a result may come once more, or, when the owner saw the same
  problems before an "OK" that could not be marked, they are not sent
  again. `/doctor` and `pullgate status --host` still show them.
- One limit with `private_chats = true`: root cannot see the chats. When
  the question did not reach the chat of one approver, the reply does not
  go there either, but its result counts as seen. That approver can read
  it with `pullgate status --host`.
- At most `notices_per_day` notices in 24 hours (default 3). A notice held
  back by the limit is sent by a later run, when the limit allows. A try
  that cannot write the outbox counts against the limit too.
- The notice:

  ```
  pullgate on <b>HOST</b>, host check
  ⚠ host check: PROBLEMS (2)
  <pre>the first 10 lines</pre>
  Found: 2026-12-10 12:00 UTC
  (the first run after a boot)
  ```

### The heartbeat (a dead-man's switch)

A check on the host cannot say "the host is down", and a dead listener
cannot send a notice. A watcher outside the host can: it waits for a ping
and alerts on silence.

- `heartbeat_url_file` and `heartbeat_fail_url_file` each name a file of
  root with one `https://` URL: owner root, mode 0600 or less, not a
  symlink, in safe folders, at most 2048 bytes, one URL with a host and no
  user info or fragment (a query is allowed). The URL is read only after
  this check, at each ping, and the open file is checked again.
- **The URL is a secret**: whoever has it can send "OK" pings and hide a
  dead host. It never goes to the journal, a log, the record, `pullgate
  status`, `pullgate doctor`, `/doctor` or Telegram; no error holds it
  (the error of the HTTP client holds the whole URL, so it is never
  logged). The journal gets only its host name and a fixed text.
- **Ping** (HTTPS GET, no body, no proxy from the environment, TLS 1.2 or
  newer, no redirects, a 10 second limit, any 2xx is a success) after a
  run with exit 0, **and** only while the listener is alive:
  `systemctl is-active pullgate-listen.service`, and the listener's alive
  file is less than 10 minutes old and was written after the last boot
  (its time is newer than now minus `/proc/uptime`: after a quick reboot
  the file of the old listener is still fresh). The listener writes this file
  (`alive`, next to its state file, or the state file's name with
  `.alive` added when the state file is itself named `alive`; mode 0600)
  after a good contact of
  the channel with its service (for channel-telegram, a good poll of
  Telegram), at most once a minute; root reads only its time, and its owner
  must be the listener user.
- **No ping** after problems, a failed check, or a dead listener: the
  silence is the alert. With `heartbeat_fail_url_file`, pullgate pings
  that URL then (for services that take an explicit fail ping).
- Pings go after every run, also after the runs after an apply. A failed
  ping (no answer, TLS, a redirect, an error status, the timeout, a URL
  file that fails its check) is only logged, and recorded as `failed` or
  `bad-file`. It never changes the result of the run, and never fails or
  blocks an apply (the apply's state is saved before the host check
  starts).
- The heartbeat needs the timer: doctor reports a problem when a URL file
  is set and `interval` is `"off"`. The watcher's period should be
  `interval` plus a grace time.
- Nothing of the host and nothing of the check output goes to the
  heartbeat service.

### The units

- `pullgate-host-check.service` (`pullgate host-check`) and
  `pullgate-host-check@.service` (`pullgate host-check --after-apply %i`)
  have every sandbox setting of `pullgate-drift@.service` with the same
  value: a read-only file system (`ProtectSystem=strict`), no
  `CAP_SYS_ADMIN`, the mount system calls filtered, `NoNewPrivileges`.
  The only writable paths are `/var/lib/pullgate/_host` and
  `/var/spool/pullgate/_host/outbox`. A test (`embed_test.go`) checks the
  unit files, and `test/units/full-loop.sh` runs a check that tries to
  write `/etc`, a `state.json` and an inbox under the real units: each
  try fails.
- A fixed first step, `ExecStartPre=+/usr/local/bin/pullgate host-check
  --prepare`, makes `/var/lib/pullgate/_host` (root, 0700) and the spool
  `_host` outside the sandbox, only when `[host_check]` is set. It also
  makes the lock file (and the state folders, as a run does) of each
  instance that never ran. A lock file that cannot be
  made is an error in the journal, and stops only the timer and boot runs.
  It runs no command of the owner.
- `TimeoutStartSec=60min`: a run after an apply may wait for the lock of
  the host check (`timeout` plus a minute), then run the check
  (`timeout`, at most 25 minutes).
- As root, `pullgate host-check` runs the check only with
  `PULLGATE_HOST_CHECK_UNIT=1`, which the units set; a run by hand is
  refused with the fix `systemctl start pullgate-host-check.service`.
- `pullgate-host-check.timer` is in the `Enable` list (bootstrap enables
  it, and `/update` enables it as a new unit). Without `[host_check]`
  each run logs "no host check" and ends.

### The record, status and doctor

`/var/lib/pullgate/_host/host-check.json` (root, 0600, read with unknown
fields refused): the time, boot ID and trigger (`first` for the first run ever, `timer`,
`boot`, `apply NAME`) of the last run, its result (`started` while it runs, so a killed
run never reads as OK; then `ok`, `problems`, `failed`), its exit, how
many runs in a row were cut before it, the
number of problems, the kept lines, the key and since when it holds, the
key that the owner saw and when, the times of the notices of the last
24 hours, and what the last run did with the heartbeat (`ok`, `fail`,
`silent`, `failed`, `bad-file`, `none`; never the URL).

`pullgate status --host` prints the last result, its time and trigger,
the kept lines, the interval, and the heartbeat.

### `/host`

`/host` on Telegram shows the same as `pullgate status --host`
(code6x/pullgate#168). It only reads: it never runs the check.

- **The listener** takes only exactly `/host`, from an approver of the
  first channel, in the chat of the channel, not edited. It writes the
  check request `_host/check/request` with the fixed command `host` and
  the approver's ID, nothing else. Its limits are those of `/status`: one
  a minute for each sender, 3 writes a minute of one sender and 6 of all.
  Without `[host_check]` in its data (also on every channel after the
  first) it writes nothing and says so. There is no `/host` on Windows.
- **Root**: `pullgate-host-status.path` starts
  `pullgate-host-status.service`, `pullgate host-check --answer`. It takes
  the request files of `_host` as every request (section 8): only the
  command `host`, from an `[[approver]]` of the first channel in
  `listener.toml`; any other file is removed and logged. It answers at
  most once a minute (`_host/answered-at`); a request before that is
  dropped with a log line. When that time cannot be written, it does not
  answer. When `listener.toml` cannot be read, nobody can be checked, and
  when its `spool_dir` is not the folder that root uses, the request is
  not in its spool: then it removes the requests with no answer and an error in the journal, so
  the path unit does not start it again and again.
- **The answer** goes to the outbox of `_host`: the result, its time and
  trigger, the first 10 kept lines (only as code, HTML-escaped), the
  interval and the heartbeat. It holds no heartbeat URL: the record has
  none, and root does not read the URL files for it. It is no notice: it
  does not count in `notices_per_day` and does not mark a result as seen.
- With `private_chats = true` the answer goes to each approver of the
  first channel, as the notices of the host check do. The reply of the
  listener ("Asking …") goes only to the sender.
- The service is read-only except for `/var/lib/pullgate/_host` and
  `/var/spool/pullgate/_host`, with no network. Before that sandbox, the
  same step as before a check (`--prepare`) makes these folders and the
  missing lock files of the instances; it reads no request. It does not take the lock
  of the host check, so it answers also while a check runs ("a run
  started …").

`pullgate doctor` (section 18): the program is a gate file; each URL file
passes its check (with `/doctor`, only its owner and mode: the file is
not read); a URL file with `interval = "off"` is a problem;
`pullgate-host-check.timer` must be enabled when `[host_check]` is set;
a last run older than 2 × `interval` is a problem; a result that is not
OK is a note.

## 33. Reboot with a tap (`/reboot`)

Many hosts keep automatic reboots off: the owner chooses the time, and
wants to see that the host comes back. `/reboot` does that from Telegram,
with the same gate as an update: a question, and a tap. After the boot,
one message says that the host is up again. What it trusts:
THREAT-MODEL.md, T39.

**Who may reboot.** Only an `[[approver]]` of `listener.toml` with
`reboot = true` (default off). The owner of the old keys (`owner_id`)
gets it, as it gets `update = true`, and the new form that doctor prints
keeps it. `update = true` does not allow `/reboot`, and `reboot = true`
does not allow `/update`. The flag lives only in root's `listener.toml`:
an instance config, a recipe or a commit cannot set it (rule 1). A commit of
the config instance can give it only to an account that root paired for this
commit, and it cannot change `[reboot]` (section 38).

**The listener** handles `/reboot` as `/update`: only exactly `/reboot`
(no words, no name of another bot, no new line), from an approver of the channel with
`reboot = true`, in the chat of the channel, not edited. It writes the
check request `_reboot/check/request` with the fixed command `reboot`
and the approver's ID; nothing else from the message. At most one in 10
seconds; it replies "Asking the host about a reboot…". Another approver
gets "Only an approver with `reboot = true` may send /reboot."; a
stranger gets nothing. The listener never reboots, and the request can
never name a command: root takes only `{"command":"reboot",…}` in the
spool `_reboot` (any other command, file name or key is removed and
logged). On Windows there is no `/reboot`.

**Root**, `pullgate reboot` in `pullgate-reboot.service`, takes its lock
(`_reboot/lock`). Then it takes the lock of the updates (`_update/lock`),
reads `listener.toml` and the level again, looks at the plugins of the
channels, and lets that lock go, as `/add` does (section 34). So who may
reboot, and the reboot command, never come from a config that the apply of
the config instance puts back (section 38). It waits at most 5 minutes for
this lock, also while a config change that was cut off is not put back. When
it does not get it, it ends with an error and takes nothing: the requests
and the taps stay for the next start, and the owner is told once, as for `/add`
(section 34, "A busy lock"). It also takes nothing when pullgate
was replaced since it started, by an update or by the way back to the old
version (section 17, how it knows that): the program that is installed then finds the request, and a state
that it can read. Nothing waits for `_reboot/lock` while it holds another
lock.

It takes the request only from an approver of that channel with
`reboot = true`. Then:

- **At the level `signed`** (any instance, or the floor of
  `listener.toml`, as for an update): a reboot with a passkey signature is
  not built yet, so root refuses `/reboot` with a notice, and any
  decision with evidence. Reboot such a host by hand.
- **A question is open**: a reply to it.
- **The last question is less than 10 minutes old** (asked, cancelled or
  expired): a notice "pullgate asks at most once in 10 minutes" (at most
  one a minute), and nothing else.
- **Else the question**, to every channel with an approver with
  `reboot = true`, with **Reboot now** and **Cancel** (the actions
  `apply` and `skip`):

```
pullgate on <b>HOST</b>, reboot of the host
Reboot this host? Asked by <b>second-admin</b>.
Reboot needed: yes (linux-image-generic, libc6)     (or: no)
Instances: all idle                                  (or each one that is not)
Uptime: 23 days

Reboot now waits for a running apply or update, at most until 07:15 UTC,
then reboots with <code>/usr/bin/systemctl reboot</code>. A message says when
the host is up again. The question expires at 07:10 UTC.
```

"Reboot needed" is yes when `/run/reboot-required` is a regular file; the
packages come from `/run/reboot-required.pkgs` (read with no symlink, at
most 64 KiB, each name cleaned, cut at 64 characters, at most 5 names,
then "and N more", HTML-escaped). The command is shown whole: an argument
with a space or another odd character, or an empty one, is in quotes, with
escapes as in `listener.toml`, so it is clear where each one ends. When the
question then does not fit in one message (3500 characters), root asks nothing,
and a notice says to put the command into a script of root. The state of an instance is `idle`,
`busy (a run or an apply)`, `paused`, `broken`, `a question is open`, or
that an apply is in progress or waits for its health after the boot. The
line shows only the instances that are not idle, at most 10, then "and
N more". "Up again" cuts the lines of the host check to their first line
when the message would pass 3500 characters.

**The question** can be answered for 10 minutes. Root keeps it in its
state (`question`: id, code, asked, expires, who asked, the channels, the
reboot command; 0.19.2 refuses a state with that command), and checks each
tap as for an update question: the code (constant-time), the time, a channel
that got the question, and an approver of that channel with
`reboot = true`. A tap of anyone else leaves the question
open. The code works once. A Cancel in the same batch as Reboot now wins.
An expired question is closed by the next start of the unit (its timer
runs every 5 minutes): "Expired: … Nothing was rebooted."

**Reboot now.** Root:

1. refuses when it started a reboot less than 10 minutes ago, or 3
   reboots in the last 24 hours (each start of the command counts, also one
   that failed; a reboot by hand is not counted), or
   when it cannot read the boot ID (`/proc/sys/kernel/random/boot_id`):
   then it could not tell that the host came back;
2. takes the lock of every instance of the host (those of
   `listener.toml`, every instance config in `/etc/pullgate`, and every
   folder of `/var/lib/pullgate` with an instance name), of the adds
   (`_add/lock`, section 34: an add runs a setup as root), of the updates
   (`_update/lock`, which bootstrap takes too) and of the host check
   (`_host/lock`). The lock of the adds comes first. When root holds the
   lock of the updates, it tries the lock of the adds again when it had no
   file, and lists the instances again, so an instance that was added while root
   waited is locked too. When an instance or an add is busy, root lets every
   lock go and starts again: the apply of the config instance holds its own
   lock and waits for the other instances (section 38), and an add waits for
   the lock of the updates, so root must hold none of these meanwhile. It
   waits for a busy lock, at most 5 minutes in all;
   then it refuses ("instance NAME is still busy after 5 minutes"). An
   instance that never ran has no lock file: root makes it (and the state
   folders, as a run does) and takes it, so the first run waits too. When
   it cannot be made, root refuses the reboot. An instance with an apply in progress, cut off, or staged
   for a boot (`in_progress` in its state) refuses the reboot: its own
   apply handles its reboot (section 10).
   The lock of the updates also refuses while a config change that was cut
   off is not put back;
3. with all these locks, reads `listener.toml` and the level again, and
   looks at the plugin of the channel again: the config may have changed
   while root waited. It refuses when the approver of the tap may not
   reboot any more, or when the reboot command is not the one that the
   question showed. The owner hears why, and the refusal does not count as a
   reboot. A question of 0.19.2 does not say which command it showed: root
   refuses its **Reboot now** before it takes a lock. Its **Cancel** works;
4. writes the marker (synced): the boot ID, the time, who asked and who
   tapped;
5. sends "Rebooting now. Asked by A, Reboot now tapped by B." and waits
   at most 15 seconds until the listener took it from the outbox;
6. runs the reboot command: `[reboot] command` of `listener.toml`, else
   `systemctl reboot`. An argv list, no shell, a program that is a gate
   file (section 4), with a fixed `PATH`, from `/`, at most 2 minutes.
   The stop of the unit (the shutdown) does not stop it;
7. keeps the locks until systemd stops the unit for the shutdown, so no
   new run or apply starts while the shutdown begins. An apply unit that
   was already waiting for its lock may get it while the host goes down;
   its context is cancelled then, and its state holds a cut apply as
   after a power loss (section 10).

When the unit is stopped after the tap and before the command, root
reboots nothing, removes the marker (this does not count toward the
limits), and replies "Not rebooted: …
stopped before the reboot command". When the command fails, root
removes the marker and replies with the error and the fix. When it returns 0 but the host is still up after 5
minutes, root removes the marker and sends a notice. A marker of the
current boot that is older than that (the start was cut) gets the same
notice from the next start.

**After the boot.** `pullgate-reboot.timer` starts the unit 4 minutes
after the boot, then every 5 minutes. When the marker holds an older
boot ID, root sends one notice and removes the marker (when no outbox
takes the notice, the marker stays and the next run tries again; after
24 hours it is dropped with a warning in the journal):

```
pullgate on <b>HOST</b>, reboot of the host
✅ <b>Up again</b> after 61 s (from "Rebooting now" to the new boot).
Asked by <b>second-admin</b>, Reboot now tapped by <b>owner</b> at 07:01 UTC.
Reboot needed: no
Instances: all idle
host check: OK                                        (with [host_check])
```

The time is from the marker to the start of the kernel (now minus
`/proc/uptime`). With `[host_check]` (section 32), root waits for the
result of the host check of this boot (its record holds the new boot
ID and a result), at most 15 minutes after the boot; then the message
says "no result of this boot yet" and points to `pullgate status
--host`. The health of instances that wait for a boot runs as before
(`pullgate-boot@NAME.service`, section 10). **If the host does not come
back**, pullgate cannot say so: the heartbeat of the host check
(section 32) is the outside alarm.

**The notice "A reboot is needed"** (`[reboot] notice = true`, off by
default). When `/run/reboot-required` is a regular file, no question is
open and no reboot runs, root sends one notice: the packages, the
uptime, the instances, and one button **Reboot now**. At most one in 24
hours while the file stays. The button is a drift-like notice of the
spool `_reboot` (kind `drift`, valid for 24 hours): a tap from an
approver with `reboot = true`, on the unchanged text, writes the same
request as `/reboot`, once. It never reboots: root asks the question
first, with all the rules above.

**The config** (in `listener.toml`, every key optional):

```toml
[reboot]
command = ["/usr/bin/systemctl", "reboot"]   # the default
notice = true                                  # default false

[[approver]]
name = "second-admin"
channel = "telegram"
id = "123456789"
reboot = true
```

**Root's state**, `/var/lib/pullgate/_reboot/state.json` (root, 0600,
unknown fields refused): `question`, `asked_at` (the last question),
`ask_note`, `reboot_at` (the last reboot), `reboots` (the reboots of the
last 24 hours), `marker`, `notice_at`, and `last` (who, when, and when it
was up again). `pullgate status --reboot`
prints who may send `/reboot`, the command, the notice setting, whether
a reboot is needed, the open question, a running reboot, and the last
one. Each step logs one line (`reboot request`, `asked`, `decision`,
`rebooting`, `up again`, and each refusal with its reason) with the
step `reboot`. `pullgate doctor` (section 18) has a line `reboot`: who may send
`/reboot` (with `/doctor`, only how many), and a problem when the
program of `[reboot] command` is not a gate file. The units are in its
check of the units, as every unit of the `Enable` list.

**The units.** `pullgate-reboot.path` (the request and the inbox of
`_reboot`) and `pullgate-reboot.timer` are in the `Enable` list, so
bootstrap enables them and `/update` enables them as new units.
`pullgate-reboot.service` runs as root with a light sandbox, as the
update unit: it must reach systemd to reboot. `pullgate channel-wake`
starts it for the files of a channel after the first.

**Not built**: a reboot at the level `signed`, planned reboot windows,
and rebooting other hosts.

## 34. Add an instance with a tap (`/add`)

Adding an instance from a recipe was a root shell step: `pullgate
bootstrap --add --recipe URL`. `/add` lets the owner add one from the
chat, with the same gate as an update: a checked recipe, a question, and
a tap. By default the fields of the new instance never come from a
message. Root writes them in a request file on the host; `/add` only says
"look now". Root may turn on an opt-in, `[add] telegram`, that also takes
the fields from `/add` with `key = value` lines, for recipes of the
projects that root lists ("The opt-in" below). What it trusts:
THREAT-MODEL.md, T40.

**Who may add.** Only an `[[approver]]` of `listener.toml` with
`update = true`: the flag of `/update`, because an add runs the setup of a
recipe as root, as an update runs a new binary. An approver without it
cannot send `/add` or tap an add question.

**The request.** Root writes `/etc/pullgate/add/NAME.toml`: a regular
file of root, not a link, that group and others cannot write, in folders
that pass rule 6, at most 4096 bytes. TOML, keys in lower case, and no
unknown key:

```toml
name = "example-app"                 # the new instance; the file is NAME.toml
recipe = "https://github.com/example-org/example-recipe/releases/download/v1.2.3/example-recipe_1.2.3_recipe.tar.gz"
sha256 = "<64 hex digits>"           # the pinned SHA-256 of the recipe file
recipe_instance = "app"              # optional: the instance of the manifest
signer_workflow = ".github/workflows/release.yml"   # optional, this default
repo = "git@github.com:example-org/config-repo.git"
branch = "main"                      # optional, this default
repo_dir = "hosts/example-host"      # optional: [repo] dir
deploy_key = "/etc/pullgate/config-repo.key"   # optional: share a key
known_hosts = "/etc/pullgate/git.example.com.known_hosts"   # optional
# replace = true                     # move an instance that is there ("Replace" below)
```

These are the fields of an entry of `instances.toml` (section 23) and of
`bootstrap --add --recipe` (section 20). Each value is at most 300
characters of printable ASCII with no space, so the question shows it in
full; a repo URL with a `:` before its last `@` (`user:password@`), a URL that is not ssh
with anything before an `@` (it may be a token), and a recipe URL with an
`@`, a query or a fragment are refused and never shown, and so is a repo with a `%` (git decodes it, so one repo could
have two names). A request with a test server
URL (`http://127.0.0.1:PORT`) is refused unless `listener.toml` has
`[add] test_server = true`, for tests only.

**The listener** handles `/add` as `/update`: only exactly `/add`, from
an approver of the channel with `update = true`, in the chat of the
channel (with `private_chats`, the sender's own private chat, section
30), not edited. It writes the check request `_add/check/request`
with the fixed command `add` and the approver's ID, nothing else. At most
one in 10 seconds; it replies "Looking for add requests on the host…".
With the opt-in off (the default), `/add` with any words after it writes
nothing and gets one fixed reply: the fields come from root's request
file, and root can turn the opt-in on with `[add] telegram = true` and
`telegram_allow`. Another approver gets "Only an approver with `update =
true` may send /add."; a stranger gets nothing.
Root takes only `{"command":"add",…}` in the spool `_add`. On Windows
there is no `/add`.

**Root**, `pullgate add` in `pullgate-add.service`, takes its lock
(`_add/lock`). Then it takes the lock of the updates (`_update/lock`),
reads `listener.toml` and the level again, looks at the plugins of the
channels, and lets that lock go. The apply of the config instance (section
38) holds the lock of the updates until it keeps the files that it wrote or
puts the old ones back. So who may approve, and what the chat may ask for,
never comes from a config that goes away again. `pullgate add` waits at most
15 minutes for this lock, also while a config change that was cut off is not
put back. When it does not get it, it ends with an error and takes nothing:
the requests and the taps stay for the next start. It also takes nothing when
an update replaced pullgate since it started: the next start is the new version.

**A busy lock** (code6x/pullgate#285). When a start of `/add` or `/reboot` ends
its wait with no lock, and a tap or a request waits, the owner gets one short
message: nothing was done, another change of the host still runs or was cut off,
or its lock is not safe, root looks at the tap or the request again by itself
(an expired question must be asked again), and `pullgate doctor` says more. It
is a reply to the open question for a tap, else a notice. It comes at most once
for each question, however often the service starts, and once for the requests
until a start gets the lock. Root writes that in `lock-told.json` before it
sends the message; when it cannot write it, or when that file was broken, it
sends nothing. When no channel takes the message, the next start tries again.
(It is no field of `state.json`: an older pullgate refuses a state with a field
that it does not know.) The message goes only to channels with an approver who
may do this, never to a refused one. For that, root reads the config again,
without the lock: the message decides nothing. It names no path, no file and not
the exact reason: these are in the journal and in `pullgate doctor`.

**The order of the locks** is `_add/lock`, then the lock of an instance (only
a replace), then the recipe lock of the instance (section 17), then
`_update/lock`. Bootstrap takes the last two itself, so `pullgate add` does not
hold them then. No holder of `_update/lock` waits for
`_add/lock`. Only the apply of the config instance waits for the locks of
other instances while it holds `_update/lock`. So it and a replace can wait
for each other, but not for ever: the config apply gives up after 6 minutes
for an instance, with nothing changed, and the add waits up to 15.

With what it read, root takes the requests and the taps of every channel.
Then:

1. **The look.** With no open question, it reads the request files in
   name order. A file that was added (`.done`), skipped or failed with
   the same content (by its SHA-256) is passed over; `/add` forgets the
   skipped and failed marks, at most once a minute. A file that is not a
   good request is not used; after `/add` the owner hears why.
2. **The checks before the question.** For a new instance (not
   `replace`), the name must be free: no `NAME.toml`, no `NAME.recipe`,
   not in `listener.toml`, no state or spool folder left from an old
   instance. No other instance may name
   `NAME.known_hosts` (the add writes it), and the check user
   `pullgate-check-NAME` may not be the user of a channel (every
   `bootstrap --add` checks this too, section 17 step 1). No other instance may use the
   same repo (`user@host:path` and `ssh://user@host/path` are one repo)
   with the same folder, a folder inside it, or one that holds it. At
   most 24 of these checks run in 24 hours. A `known_hosts` file must be
   a file of root that group and others cannot write, in safe folders,
   at most 64 KiB;
   the question shows its path, and Apply needs the same content. A
   `listener.toml` that differs from what bootstrap recorded is refused
   here too, because the add could not write the new name to it. That is
   also the case after a wanted hand edit of a `[[channel]]` or an
   `[[approver]]` (for example `private_chats = true`), until root runs
   `pullgate listener accept` (section 17; `pullgate approver pair` and
   `remove` record theirs). Then
   the steps 1
   to 3 of section 20: the recipe URL, the gh (section 19), SHA256SUMS,
   the pinned SHA-256, verify-gh, the unpack, and the config made from
   the template and checked. Nothing of the recipe runs, and nothing is
   written but the recipe folder (and the lock file of the updates, when
   it is not there). A check that fails tells the owner,
   with the reason, and marks the request failed.
3. **The deploy key.** For a repo on an ssh host with no `deploy_key`,
   root makes `NAME.key` now (ssh-keygen, root, 0600), so the question
   can show its public line. It makes the pair in a new private folder
   and links it into place, so a key that came up in the meantime is
   never replaced. A key that is there is shown and kept; it needs its
   `NAME.key.pub`, a regular file of root and not a link, which bootstrap
   reads and prints in its log. The public
   line always comes from the private key (`ssh-keygen -y`), never from
   a `.pub` file.
4. **The question**, with Apply and Skip, to every channel with an
   approver with `update = true`:

   ```
   pullgate on example-host, add of an instance
   ⚠ add example-app: example-org/example-recipe v1.2.3 (its setup and apply run as root)
   Recipe: https://github.com/…/example-recipe_1.2.3_recipe.tar.gz
   File: example-recipe_1.2.3_recipe.tar.gz, SHA-256 <64 hex digits>
   Verifier: code6x.pullgate/verify-gh passed: repo example-org/example-recipe, signer workflow .github/workflows/release.yml, ref refs/heads/main
   Recipe instance: app
   Repo: git@github.com:example-org/config-repo.git, branch main, folder hosts/example-host
   Request: /etc/pullgate/add/example-app.toml

   Add this deploy key on the git host first, read-only: do not tick Allow write access:
   ssh-ed25519 AAAA… pullgate-example-app
   GitHub: https://github.com/example-org/config-repo/settings/keys/new

   Apply adds the instance: … The question expires at 08:00 UTC.
   ```

   One question is open at a time, for one hour (time to add the deploy
   key). At most 6 questions in 24 hours.
5. **Apply.** The code works once. Root reads the request file again:
   it must pass the same checks and have the same SHA-256 as at the
   question, and a key made for the question must still be that file
   (its SHA-256), else nothing is added ("Not added"). If an inbox of a
   channel cannot be read, still holds taps after one take, belongs to
   a channel whose user cannot be looked up, or held taps of a refused
   channel (section 30), the Apply is not used (that
   inbox may hold a Skip): the question closes, and `/add` asks again.
   Then it runs the steps
   of `bootstrap --add --recipe` with the request's fields and the
   pinned SHA-256, the host keys of the question (from a private copy of
   the approved `known_hosts`), and the instance must be new (no `NAME.toml`, no
   record; checked again right before the setup): the recipe is fetched
   and checked again, the users,
   the setup of the recipe as root, the config, doctor, and the units.
   Before the first write to the config, the users or the units, bootstrap
   holds the lock of the updates, and root reads `listener.toml` once more:
   the approver of the tap must still have `update = true`, the level must
   not be `signed`, the plugin of the channel must not be refused, and
   `[add]` must still allow a request from the chat. Else the add fails, and
   nothing but the recipe folder was written. The same when an update
   replaced pullgate since the start.
   It waits up to 2 minutes for the deploy key on the git host. On
   success the request becomes `NAME.toml.done` (unless root changed it
   while the add ran: then it stays as a new request) and the reply is
   "✅ example-app is added". On a failure the reply is "❌ … was not
   added" with the reason; the request is marked failed, and `/add` asks
   again. When a late step failed and `NAME.toml` is there, the reply
   says so: run doctor and fix it, or remove the instance by hand.
6. **Skip and expiry** add nothing, remove the key that root made for
   the question (only when it is still that file, by its SHA-256, and no
   `NAME.toml` uses it, no other instance config names it as its
   `deploy_key`, and every config can be read; never a key that was
   there), and mark the request
   skipped. The timer does not ask about it again until the file
   changes; `/add` asks again.

At the level `signed` (section 30) nothing is asked: an add with a
passkey signature is not built yet.

**Replace** (`replace = true`). An instance that was set up by hand, with
its own scripts, moves to a recipe with a tap. It is the same way as an
add, with these differences:

- *What may be replaced.* `NAME.toml` must be there, load (section 5) and
  be in `listener.toml`, and its `[repo]` `url`, `branch` and `dir` must
  be exactly the `repo`, `branch` and `repo_dir` of the request (no
  `repo_dir` means no `dir`). `deploy_key` and `known_hosts` may be left
  out; when given, they must be the ones of the config. The config
  instance (section 38) is refused at once, also while it is busy: root
  changes it by hand. A manager
  instance, and an instance that a manager added, are refused, and so is
  a host or an instance with another listener user than `pullgate`. The
  deploy key and the host keys that stay must be safe files of root, and
  Apply needs the same host keys as at the question. Without
  `replace`, a name that is there is refused as before.
- *Only from a request file of root.* A request from the chat with
  `replace` is refused, also with the opt-in on: the chat may add an
  instance, but never take away the commands and checks that root gave
  one.
- *It waits* while the instance has an open question, or an apply that
  runs, was cut off, or waits for a reboot, or a state that cannot be
  read. The owner is told once ("⏳ … waits") and after each `/add`; each
  start of `pullgate add` looks again. A request that waits is no failed
  request and counts for no limit.
- *What stays.* Root does what `bootstrap --add --recipe
  --replace-config` does (section 20): the repo, the deploy key, the host
  keys, the check user, `approvers`, `approval_level`, `[github]`,
  `[promotion]`, the sinks, a systemd check sandbox, `on_failure =
  "pause"` and the `[limits]` that the recipe does not set stay (section
  20 step 3 has the full list). No key is
  made. The state of the instance (what was applied, a pause) stays too.
  The mode becomes `ask`.
- *The question* starts with the replace line. It shows each old command
  that differs from the recipe's (and says when the recipe has none), each
  setting of the old config that the new one does not keep, with the old
  and the new value, the settings that are new, and what is kept:

  ```
  pullgate on example-host, replace of an instance
  ⚠ replace example-app: example-org/example-recipe v1.2.3 (its setup and apply run as root)
  Recipe: … File: … Verifier: … Repo: … Request: …

  Old commands that go away:
  • apply: /usr/local/sbin/old-apply
  • health: /usr/local/sbin/old-health (the recipe has none)

  Old settings that go away or change:
  • commands.check_timeout: "9m" → not set
  • mode: "auto" → "ask"

  New from the recipe: commands.summary, limits.max_files 7

  Kept: the repo, the deploy key, the host keys, the check user, …
  ```

  A long value is cut in the middle, but every key is named. When they do
  not fit in one message, nothing is asked: the reason names `bootstrap
  --replace-config`, which prints the whole diff. An argument of a command
  that looks like a secret, or follows an option that does, and the values
  of `[github]`, `[promotion]` and the sinks show as "(not shown)". The
  journal gets no diff of the two configs, for the same reason.
- *Apply* needs the same request and the same `NAME.toml` (its SHA-256) as
  at the question. Root takes the lock of the instance (it waits up to 2
  minutes for a run to end) and holds it to the end, so no run or apply of
  the instance sees a half-done replace. When the instance is busy, the
  Apply changes nothing, the question is closed, and a later start asks
  again. Then root removes every question of the instance from its state:
  none is open, but a code that a newer question closed works until it
  expires, and it would apply a commit that only the old checks saw. Then
  the steps of `bootstrap` run. They check the SHA-256 of `NAME.toml`
  before the fetch, right before the setup, and under the lock of the
  updates right before the new config is written. A recipe that makes
  another config now than the question showed (another host name or
  pullgate) is refused before its setup runs.
- *A failure in the middle.* Up to the write of the new config (the
  checks, the units, git, the setup of the recipe) the old config was not
  touched. When a later step fails (the record, `listener.toml`, doctor
  before or after the enable, systemctl, a stop of the unit), root writes
  the old `NAME.toml` and the old `NAME.recipe` back, or removes the new
  record, so the old instance runs on. It never writes over a `NAME.toml`
  that someone else changed meanwhile: then it keeps that file and the
  copy, and says so. What the setup of the recipe changed on the host is
  not undone; the reply says that too.
- *A kill in the middle* (or a host that stops). Before the steps start,
  root writes `replacing` in its state: the SHA-256 of the old and the new
  config and of the recipe. The next start of `pullgate add` (after a boot
  or at the next timer) finds it, puts the old config and record back from
  their copies, tells the owner, and asks again. Until then `NAME.toml` is
  one whole file, the old or the new one. Root puts nothing back when the
  instance asked or applied with the new config since, or when
  someone changed the file: it says so, with the fix. While a run holds
  the lock of that instance, or another program its recipe lock, the next start tries again, and no other
  replace is asked or applied before. The end of a good replace is saved
  before the "✅" reply: a kill between the two keeps the new config, and
  only `pullgate status --add` and the journal show it.
  When the old `NAME.toml` is still there, only a left-over record is put
  right, whatever the instance did since. When the lock cannot be taken
  for another reason than a run (root removed the instance, for example),
  root puts nothing back, tells the owner the fix, and does not try again.
- *After a good replace* the reply says how to go back: Skip an open
  question, then the command that copies `NAME.toml.bak-…` back, and
  `NAME.recipe.bak-…` when the instance had a record before (else it
  removes `NAME.recipe`). A commit that was
  asked, skipped or failed before is not asked again: the next new commit
  gets the new checks. The same request file is not asked again either;
  after `/add` the owner hears that a change of the file asks again.

A `run`, `apply` or `drift` that read `NAME.toml` before it got the lock
compares it again under the lock. When it changed, that start ends as busy
and takes nothing from the spool; the next start reads the new config.

**Root's state**, `/var/lib/pullgate/_add/state.json` (root, 0600,
unknown fields refused): `question`, `asks` (the questions of the last 24
hours), `checks` (the checks before a question, of the last 24 hours), `look_at`, the `skipped`, `failed`, `waiting` and `done` marks by name, `replacing`, and
`from_chat` (who sent each request from the chat).
`pullgate status --add` prints who may send `/add`, the folder of the
requests, the open question, and the marks. Each step logs one line
(`asked`, `decision`, `adding`, `added`, `add failed`, `replacing`,
`replaced`, `replace failed`, and each refusal
with its reason) with the step `add`.

**The units.** `pullgate-add.path` (the requests and the inbox of `_add`,
and a change in `/etc/pullgate/add`) and `pullgate-add.timer` (5 minutes
after a boot, then every 10 minutes: the expiry, and a missed request)
are in the `Enable` list, so bootstrap enables them and `/update` enables
them as new units. `pullgate-add.service` runs as root with a light
sandbox, as the update unit: it makes users and units. It may run for 3
hours, longer than the limits of its steps together, so systemd does not
stop a setup halfway. At the end the add restarts the listener and each
other channel that runs (`try-restart`), because a channel sees only the
instances that it read at its start; `bootstrap --add` does the same.
`pullgate channel-wake` starts it for the files of a channel after the first.

**The opt-in: `/add` with fields** (off by default). On a host with no
manager and no instance that may write a request file, a request file
still needs a root shell. So root may let the chat send the fields:

```toml
[add]
telegram = true
telegram_allow = [
  { repo = "example-org/example-recipe" },   # signer_workflow: the default .github/workflows/release.yml
  { repo = "example-org/other-recipe", signer_workflow = ".github/workflows/build.yml" },
]
```

It is in root's `listener.toml` only. No commit changes it, also not one of
the config instance (section 38). Bootstrap and doctor do not count a hand edit of `[add]` as drift
(as `[updates]`, `[host_check]` and `[reboot]`). `telegram = true` needs
at least one entry (at most 32); each `repo` is `OWNER/REPO` of GitHub
and matches exactly, with the signer workflow. Windows refuses it.
`pullgate doctor` shows a note while it is on, with the projects, and
one for `[add] test_server`.

The message is `/add`, a new line, and then the lines of a request file:

```
/add
name = "example-app"
recipe = "https://github.com/example-org/example-recipe/releases/download/v1.2.3/example-recipe_1.2.3_recipe.tar.gz"
sha256 = "<64 hex digits>"
repo = "git@github.com:example-org/config-repo.git"
```

- **The listener** takes it only when the switch is on (root passes the
  switch to a channel plugin as `add_fields` of its serve data), from an
  approver with `update = true`, in the chat, not edited, with the fields
  on the lines after `/add`, at most 4096 bytes, at most one in 10
  seconds. It does not parse them. It writes them as they came, with the
  approver's ID, as `_add/check/add-request`
  (`{"approver":"ID","request":"…"}`); one waits at a time. Its reply
  says "Sent to root". It never logs the text.
- **Root**, with its switch off, removes that file unread and sends the
  fixed notice. With the switch on, it takes the file under its lock,
  before the taps of the same start (so a request that came while a
  question was open is refused, even when a tap closes that question) (a
  regular file of the listener user, not a link, strict JSON, at most
  4096 bytes of fields). It checks again, with its own `listener.toml`:
  the approver has `update = true` on that channel; no question is open;
  the last look was a minute ago or more (a request from the chat counts
  as a look); the host is not at the level `signed`; the daily limits of
  checks and questions are not reached; the fields pass the same parser
  (and set no `replace`, and name no `deploy_key`, no `known_hosts` and no local repo: those
  are paths of root's files, so only a request file of root may name
  them; `[add] test_server`, for tests only, allows a local repo)
  and limits as a request file; the recipe's `OWNER/REPO` and signer
  workflow are in `telegram_allow`; no request file of root has the
  name; and the name is free. A refusal adds nothing, keeps nothing, and
  sends one notice "❌ Not taken" with the reason; the log gets only a
  fixed class of the reason, never the text of the message. A request
  that passes
  becomes root's file `/var/lib/pullgate/_add/telegram/NAME.toml` (root,
  0600, in root's 0700 state folder), and then everything goes as for a
  file: the checks before the question, the deploy key, the question,
  the limits, Apply. Root records who sent it (`from_chat` in its state,
  by name, with the SHA-256 of the fields), and the question names that
  approver.
- **The question** starts with a fixed line before the add:

  ```
  ⚠ asked from the chat: the fields came from a message of owner, not from a file of root
  ⚠ add example-app: example-org/example-recipe v1.2.3 (its setup and apply run as root)
  ```

- **At Apply** root checks the switch and `telegram_allow` again: a
  request from the chat that they no longer allow is not added. A
  request from the chat is asked once: Skip, expiry, or a refused Apply
  remove it (and the key made for it), also a refusal right before the
  first write (step 5); to ask again, send it again.
  After a good add it becomes `NAME.toml.done` in that folder.

**Not built yet**: an add at the level `signed`, the switch as a flag of
`pullgate bootstrap`, and the removal of an instance.

## 35. The config of a host in a folder of its repo

A host should be made again from one repo: the data of its apps, and the
config of pullgate itself (code6x/pullgate#162). This section says what the
folder is and how it is checked. The gate still takes its config only from
`/etc/pullgate` (rule 1). One thing brings the folder there: `bootstrap
--from-repo` on a new host (section 36). The config instance (section 38), which
does it with a tap, is switched off in this version.

The folder (package `internal/hostfolder`; an example is in
`contrib/examples/host-folder`) holds only these files, all regular files
of at most 64 KiB, with no link and no folder below it:

- `listener.toml`, `plugins.toml` and `NAME.toml`: the same files as in
  `/etc/pullgate`, with the same keys.
- `NAME.recipe.toml`: the recipe of the instance. Either `recipe` (the URL
  of a file of a GitHub release), or `project`, `version`, `file`, `source`
  (a plugin ID of another release source) and `base`. Then `sha256`
  (required), and `recipe_instance` and `signer_workflow` (optional).
  `NAME.toml` is the whole config, not a change on top of the template of
  the recipe: so a review of the folder shows what the host will have.
- `NAME.known_hosts`: the public host keys for the repo of the instance.
  Needed for every ssh host but `github.com`.
- `README.md`: not read, but for the secret scan.

`pullgate config check DIR` checks a folder. It only reads it, it needs no
root and no host, and it prints every problem it finds. In this order:

1. **Names.** Any other file is refused, so a file with a wrong name is not
   left out in silence.
2. **Secrets.** This is before any parser of a config, because a parser
   may show a value in its error. The text of every file, with its comments,
   is searched for the forms of well-known tokens, private keys, and URLs
   with a password. Then each value: a key that is a secret by its name
   (`token`, `password`, `pass`, `api_key` ..., but not a plain `key`; also an argument `--token X`,
   `NAME=value` of `env`, and the query of a URL) may hold only a clean
   absolute path or a word like `none`; a text with 20 letters and digits in
   a row that look random (upper case, lower case and digits, mixed) is
   refused under any key but those of a `[[passkey]]`, which are public.
   The names of the keys are looked at in the same way, and the escapes of
   TOML are resolved first.
   `deploy_key`, `known_hosts` and each `..._file` must be a clean absolute
   path, and not below a folder where other users write (`/tmp`, `/home`,
   `/dev` ...); a `..._file` in the `settings` of a plugin is left to the
   plugin. An error names the file and the key or the line, never the value.
   A key of more than 16 parts and a nesting of more than 8 are refused: the
   TOML decoder would need too much memory. A long value that passes (a hex or base64 text, a URL) is left out of the
   errors of the parsers too: "(not shown)". This is a help against a
   mistake, not a proof that there is no secret: a hex text of 40 characters
   may be a token or the hash of a commit, so it passes.
3. **The parsers of the host**: `config.ParseListener`, `config.Parse` and
   `plugin.Parse` are the code of the loaders, without the checks of the
   file on the disk. An unknown key is an error. The old keys of
   `listener.toml` (section 30), `spool_dir` and `state_file` are refused.
4. **The files together.** `instances` and the `NAME.toml` files name the
   same instances. Each instance has an approver (`config.ApprovalFor`).
   A check user is not the listener user or the user of a channel, and no
   plugin runs as one of them. Each sink and channel names a plugin of its
   type, and the `source` of a recipe a release source of the catalog. An ssh
   repo has a `deploy_key` and a `known_hosts`. `known_hosts` is always
   `/etc/pullgate/NAME.known_hosts`: the file `NAME.known_hosts` of the
   folder is what goes there, and it must have a line for the host and port
   of the url (for a port that is not 22, `[host]:port`; ssh would also take
   a line without the port). A line is read as ssh reads it, and one with
   another character than plain ASCII is refused: it could show one key
   here and give ssh another one. A `deploy_key` in `/etc/pullgate` ends with `.key`; instances
   of one repo may share one. Each path of a command in the folder of the
   recipes is in the folder of the project and version that
   `NAME.recipe.toml` names; the path of a plugin, and a command of
   `listener.toml`, is in the folder of any recipe that the folder names. Two
   instances may use one recipe, but not two recipes of the same project and
   version (for example two files of one release): the host has one folder for
   each project and version (section 19), so only one of them could be set up.
   A test server (`test_server`, an `api_url` with
   `http://`) is refused.

`mode = "auto"`, an empty `watch`, and a recipe that no command uses are
allowed, with a note.

What it cannot check without the host: the owner and mode of the files,
that a program or a secret is there, the `settings` of a sink or channel
(the plugin checks them), and that the recipe passes its checks.

## 36. A host from its folder (`pullgate bootstrap --from-repo`)

`pullgate bootstrap --from-repo URL [--repo-dir DIR]` sets up a host from
the folder of section 35 (`internal/bootstrap/fromrepo.go`). Root starts it
by hand. It is the only command that takes config from a repo; no unit and
no message starts it, so rule 1 holds for every run of the gate.

1. **Read.** Root makes `/etc/pullgate/_host-repo.key` and
   `_host-repo.known_hosts` for an ssh URL (`_` starts no instance name),
   fetches the tip of the branch into a temporary folder with the git of
   section 6, exports only DIR, and checks it with `hostfolder.Parse`. A
   problem ends the run. With `--commit SHA` the tip must be that commit.
2. **Compare.** Each file of `/etc/pullgate` is missing, or has the same
   bytes as in the folder. A file that differs, an instance of the host that
   the folder does not have, or a recipe record that names another recipe (the
   project, the version, the SHA-256, the release source, its base or the file) is
   an error, and nothing of the folder is written. So this command never
   changes a gate that is there: that needs a tap. When nothing is missing,
   it runs doctor; with no problem it ends there. Such a run writes no file
   and calls no `systemctl` that changes something.
3. **Refuse.** `mode = "auto"` without `--allow-auto NAME`; a first channel
   that is not channel-telegram with `/etc/pullgate/bot-token`; a listener
   user other than `pullgate`.
4. **Users and units**, as section 17. The users are the ones that the
   folder names: the check users, the users of the later channels, and of
   the plugins. A user that is there already must have an ID from 1 to 999:
   commands of the folder run as it, so the account of a person is refused.
   The new ones are system users with no shell,
   and exist before the next step because a secret file belongs to one.
5. **Missing files.** Each secret file, each key outside `/etc/pullgate`,
   and each program of a plugin or of a command that is not in the folder of
   the recipes is looked for, not read. For a later channel with
   `secret_file`, also the drop-in that clears `LoadCredential=`: its unit
   does not start without it. All that are missing are named at once, and the
   run ends. The setup of a recipe may install programs, so a missing program
   of an instance with a recipe is only a ⚠ in the list of step 6. Another ⚠
   there says when `/etc/pullgate-recipes/NAME` is missing: the folder does
   not hold the settings of a recipe, and its setup writes the defaults,
   which may check less.
6. **Confirm.** It prints the commit and every setting of every file, with
   no comment and no control character, so that a new key is never left out.
   Then it repeats what matters most: the commands of root, the check and
   the summary (they run before the tap) with their user, each recipe, each
   plugin with its users and its environment, the fingerprints of each `NAME.known_hosts`,
   and each approver and passkey, with ⚠ at what
   weakens the gate. Nothing that the folder
   names has run before this. Then:
   - on a host that is not paired: the pairing of section 17. The sender of
     the code must be an `[[approver]]` of the first channel with `update =
     true`, and a `chat_id` of a private chat must be theirs. Root then
     writes `listener.toml` as it is in the folder, and `bot-token`.
   - on a host that is paired (a run that goes on): `yes` on the terminal, or
     `--commit SHA`.
7. **Recipes.** Each one that has no record, or whose recipe folder is gone,
   is fetched with the checks of section 19, the `sha256` and the signer
   workflow of the folder. Another release source runs from the catalog of the folder, with the rules of
   section 27: its file must have the pinned SHA-256.
8. **Keys.** One deploy key per `deploy_key` path. An instance whose repo is
   the host repo gets a copy of the key of step 1. All keys are shown (and
   sent to the chat) first; then root waits until git can read each repo.
9. **Setup and config.** Per instance: the setup of the recipe, the state
   and the spool, `NAME.toml` with the bytes of the folder, and the recipe
   record. Before the setup, and before each write, root looks again, under the
   lock of the updates, that no other program wrote the file, and that no update
   replaced this pullgate (section 17). `NAME.toml` and `NAME.recipe` are one:
   both must be as step 2 saw them, and root writes both in one hold of the lock.
   For an instance from a recipe, root holds its recipe lock (section 17) from the
   look before the setup to the last write, so no `recipe update` comes in between.
   So a `pullgate recipe update` that ended meanwhile keeps its newer record, and
   the older setup of the folder does not run. A record that is there already
   (step 2: it matches) stays as it is, with its manager (section 23): when only
   the folder of its recipe is gone, step 7 makes that again, and the setup does
   not run again. The files are recorded for doctor as those of any bootstrap;
   for `NAME.toml` that is its `mode`.
10. **Doctor, then enable**, as section 17, also the units of the later
    channels, `pullgate-drift@NAME.timer` of an instance with `drift`, and
    `pullgate-boot@NAME.service` of one with `reboot`.

**Limit.** A manager (section 23) of the folder starts with no applied commit,
so every entry of its `instances.toml` is new to it, and its rules (one new
instance per commit, none that is there already) refuse most old files. The
list of step 6 says so.

A run that stopped leaves only files that are the same as in the folder, so
the next run goes on where it stopped.

## 37. What a change of the folder does (`pullgate config diff`)

`pullgate config diff OLD NEW` compares two folders of section 35, key by key
(`hostfolder.Diff`). Both must pass the checks of `config check`. It only
reads, and needs no root.

- **One line per key**: the file, the dotted key, the old value and the new
  one. The values are whole: nothing is cut off. Each character that is
  not plain ASCII is written as an escape: it may be invisible, or look like
  another one. A key that a file does not have is `not set`.
- **An element of a table array has a name**, not a number:
  `approver["owner" on "telegram"].id`, `channel["telegram"].settings.chat_id`.
  So a new element does not look like a change of the others. A change of the
  order has its own line, because the first channel is special.
- `NAME.known_hosts` is compared by its hosts and the fingerprints.
- **No silent change**: a file that differs in its bytes always gives a line,
  also when only a comment changed.
- **`⚠ GATE`** marks each key that guards the gate. The list in the code is of
  the keys that do **not**, so a key that nobody thought of is marked:
  - `apply_timeout` and `boot_timeout` of `[commands]` in `NAME.toml`. The
    other two are marked: with a `check_timeout` that is too short, the
    questions lose the warnings of `summary`, and with such a `drift_timeout`
    no drift is found;
  - a higher version of the same recipe: the version in `NAME.recipe.toml` with
    its `sha256` and its file name. Each command is looked at alone: it has
    no mark when every argument is the same, or is the same path below the
    folder of the new version. An argument that is the folder itself, or a
    script that holds the path, is marked. A lower version is marked,
    because it may have a known hole.
    Another project, source, file name, signer workflow or instance
    of the recipe is marked, and so is a new `sha256` of the same version;
  - `README.md`, and a TOML file with a new comment or layout only.

  So all of `listener.toml` is marked, with `[host_check]` (`interval =
  "off"`, a removed table, a removed heartbeat file), and all of
  `plugins.toml`, the known hosts, `host` (each question shows it), `mode`, `on_failure`, `[repo]`,
  `[watch]`, `[limits]`, `allow`, and a file that is new or removed.

The exit code is 0 when the folders were compared, also with changes, and 1
when one has a problem or the output could not be written whole.

## 38. Changes of the config with a tap (the config instance)

**Switched off in this version: this part is not finished.** An instance config
with `[config]` is refused on every system, by the host and by `config check`,
`config diff` and `bootstrap --from-repo`, and so is every `pullgate
host-config` command. The one switch is `ConfigInstance` in
`internal/config/internal/onoff`. No config, environment variable, flag or commit
turns it on; the tests do (`internal/config/configtest`, and a build tag for
the end-to-end test). The rest of this section says how the part works when it
is on.

Before it is switched on, this must be solved: an `apply` that calls `pullgate
recipe use` or `recipe update` must not wait for a `pullgate update` that waits
for the network. With the part on, both commands take the lock of the updates
(section 21), and `pullgate update` holds it from start to end (section 15),
also while it looks for a release and downloads it. The `apply` may then run into
its `apply_timeout`.

After section 36, a change of the host's own config is a pull request in the
host repo, a merge, and a tap on Apply (code6x/pullgate#162). One instance
does it: the **config instance**. It watches the folder of section 35 as any
instance watches its repo. Its `check`, `summary`, `apply` and `health` are
pullgate's own `pullgate host-config check`, `summary`, `apply` and `health`
(`internal/hostconfig`). Linux only.

```toml
# /etc/pullgate/host-config.toml
mode = "ask"
on_failure = "pause"

[repo]
url = "git@github.com:example-org/host-repo.git"
branch = "main"
dir = "pullgate"
deploy_key = "/etc/pullgate/host-config.key"
known_hosts = "/etc/pullgate/host-config.known_hosts"

[commands]
check = ["/usr/local/bin/pullgate", "host-config", "check"]
summary = ["/usr/local/bin/pullgate", "host-config", "summary"]
apply = ["/usr/local/bin/pullgate", "host-config", "apply"]
health = ["/usr/local/bin/pullgate", "host-config", "health"]
summary_required = true
check_user = "pullgate-check-host-config"

[config]
allow_auto = []             # names that a commit may set to mode = "auto", or change while they are in it
allow_empty_watch = []      # names whose [watch] paths a commit may empty or replace
allow_host_check_off = false # a commit may weaken [host_check] or turn it off
```

**`[config]` is root's**, like `[instances]`. The folder holds a copy of this
file, as of every instance, but a commit that changes the `.toml`, the
recipe or the host keys of the config instance itself is refused: root
changes them by hand. A recipe template may not set `[config]`. The parser
refuses a config instance without `mode = "ask"` (or `"off"`),
`on_failure = "pause"`, `[repo] dir`, `summary_required = true` and exactly
the four commands above (any absolute path to the program), and one with
`drift`, `reboot`, `[instances]`, `[promotion]` or `allow_older`. A host has
one config instance; two are an error in the view below, and a problem in
doctor. Its `check_user` is only its own: code of another repo that runs as
the same user could change what the question shows.

**Who may tap.** Every approver of the config instance (`approvers`, or all
of the host) must have `update = true`: `config.ApprovalFor` gives an error
else, so root neither asks nor applies, the folder check refuses it, and
doctor shows it. When any instance of the host, or `listener.toml`, has the
level `signed`, the config instance must have it too: else a chat tap could
take the level away.

**The view of the host.** `check` and `summary` run as the check user, which
cannot read `/etc/pullgate`. So root's run writes `trees/p-*/run-config.json`
(0444, in a folder with a random name that no other user can list) and gives its path in
`PULLGATE_CONFIG_FILE`. It holds `listener.toml`, `plugins.toml`, each
`NAME.toml` and `NAME.known_hosts` as they are now, each recipe record in the
form of `NAME.recipe.toml`, the `[config]` rules, and the pairings (below).
Root first checks these files as a folder of section 35, with the secret scan:
a host whose config has a secret or an old key is not shown to the check
user, and nothing is asked. `NAME.toml` of the config instance is the file
that this process loaded.

**The compare is with the host, not with the last commit**: the commit is
what the host will have, so a change by hand that is not in the folder shows
up as a change back. The folder and the host are compared as section 37 does
it, with these three additions: `README.md` is left out; a missing
`NAME.known_hosts` is the key of GitHub, as in section 36; and a recipe is
compared by what it names, not by its text.

**`check`** exits 3 when nothing differs, 1 with the reasons for a refusal
(every one that it found), else 0. **Refused** (`hostconfig.Decide`):

1. The folder does not pass section 35 (also a secret in it).
2. An instance that is new or removed, a recipe record that differs, or a
   `drift` or `reboot` command that is new or removed (it needs a unit). The
   ways for them today are `/add`, a manager, `recipe update` and the hand;
   then the folder follows the host.
3. A change of the config instance itself (above).
4. A new person or chat without a pairing: an `[[approver]]` that is not on
   the host now with the same name, channel and ID; `reboot = true` for an
   account that does not have it; or another `chat_id` of a channel. Each
   needs a pairing for this exact commit (below). The name counts, because
   `approvers` of an instance and `[[passkey]]` name a person: another account
   under a name gets what this name has. A name that has a `[[passkey]]` keeps
   its account, also with a pairing: the key is of the person before. Use
   `pullgate approver remove` and `add` on the host.
   A `chat_id` of a group cannot be paired, so it is refused.
5. Any other change of who can speak for an approver, or of what only root
   sets: a channel that is
   new, removed, in another place or has another `plugin`, `secret_file` or
   setting than `chat_id`; a `[[passkey]]`,
   `[signing]`, `[updates]`, `[reboot]` (section 33), `[add]` (section 34). By
   hand only.
   A lower `approval_level` is refused too, for the host and for an instance,
   and one that would leave the config instance below another instance.
6. `mode = "auto"` for an instance that is not in it now, unless
   `allow_auto` names it. For an instance that is and stays in `auto` mode,
   also every change of its files with a `GATE` mark (another `url`, command
   or watch list). No later tap would follow. `allow_auto` allows it.
7. `[watch] paths` that keeps none of the patterns that the host has, unless
   `allow_empty_watch` names the instance. So an empty list, and also a
   list with only a useless pattern. The rule compares one commit with the host
   as it is now: two commits, each with its own tap, can replace a list.
8. `[host_check]` that gets weaker, unless `allow_host_check_off`: the table is
   removed, or it has another `command`, a longer `interval` or `"off"`, a
   lower `notices_per_day`, or, when the host has a heartbeat, any other
   `heartbeat_url_file` or `heartbeat_fail_url_file` (also a new one: with the
   URL of the good runs in it, a sick host would look healthy). `timeout` may
   change.
9. A sink that may get a secret, when no sink of the host is the same: the same
   plugin, `secret_file` and `settings`. Only the plugin knows which setting is
   an address. A sink may get a secret when it has a `secret_file` (or
   `token_file` of `[github]`), when its plugin gets one in another sink of the
   host, and always when pullgate does not ship its plugin: such a plugin may
   read a file that its settings, its `env` or its program name, and nobody can
   tell from the config. A file that no sink has yet is refused
   too: it may be the token of the bot, or a key. So root adds such a sink on the
   host first, and then to the folder. For the same reason an `allow` entry of a
   manager that names a release source which pullgate does not ship needs an
   entry of the host with the same `source` and `base`.
10. **A system user that the host does not have in this place now.** No commit
    names a system user (below): not another `check_user`, and nothing in
    `plugins.toml`, neither a new plugin, nor a change, nor a removal.
11. A key that nobody decided about (below).
12. More text than one question can show whole (below).

A value of the commit never starts a line in these errors, so a line that
starts with `Fix: ` is always text of pullgate. The errors of rule 1 and of the
level of the config instance are one line each: there, a `Fix: ` in the middle
can come from the commit.

**No commit names a system user** (rule 10). A file of the host belongs to a
user, not to a line of the config: it stays when the line goes. Who can read
what:

| The user of | can read | The key that names it |
|---|---|---|
| the listener (the first channel) | the bot token, `listener.toml`, the questions with their codes | `[updates] listener_user`, `[listener] user` (always the same user) |
| another channel | its `secret_file`, its questions | `user` of its `[[channel]]` |
| a sink plugin (also `pullgate-sink`, the user of the shipped ones) | the `secret_file` of each sink that runs as this user, and what its `settings`, `args`, `env` or program name | `user` and `users` of its `[[plugin]]` |
| a release source or a verifier | the same for its `args`, `env` and program; a source runs as root | the same |
| a check | the trees of the commit, and for the config instance the view: no secret. But root may have given it a file for its script | `check_user` |
| any of them that is not used any more, or that root made for something else | what it could read before | none |

The last row is why no rule looks only at the config: one commit removes a sink
and its plugin, a later one gives the user to a check, which runs code of a
commit before a tap, and the config of the host does not know the user any more.
So the host does not have to remember the old users. Every key of the table is
only for root: `check_user`, all of `plugins.toml`, `[[channel]]` and
`[updates]`. The way is by hand anyway, because root makes the user and puts the
program of a plugin on the host. Then root copies the file of the host into the
folder. When root takes a plugin or a channel away, root also removes first its
`secret_file` and then its user: a new user may get the number of an old one,
and with it every file that is left.

**Every key has a decision.** The table `fields` in
`internal/hostconfig/fields_linux.go` says for each key of `listener.toml`,
`plugins.toml` and `NAME.toml` who may change it. A test compares it with the
structs of the config: a new key without a decision fails the test, and a
commit that changes it is refused.

| Who | Keys |
|---|---|
| only root, by hand | `[[channel]]` but `chat_id`, `[[passkey]]`, `[signing]`, `[updates]`, `[reboot]`, `[add]`, `[config]`, all of `plugins.toml`, `check_user`, and old keys such as `token_file` and `spool_dir` |
| a tap and a pairing | `name`, `channel`, `id` and `reboot` of an `[[approver]]` (to remove one, or its `reboot`, a tap is enough); `chat_id` of a channel |
| a tap, with a rule above | `instances`; `approval_level`; `[host_check]` but `timeout`; `mode`; `known_hosts`; `drift` and `reboot` of `[commands]`; `[watch] paths`; `[listener] user` (only the user of `[updates]`); `plugin`, `secret_file` and `settings` of a `[[sink]]`, and `[github]`; `source` and `base` of an `allow` entry |
| a tap | `update` of an `[[approver]]`; all other keys of `NAME.toml`: `url`, `branch`, `dir`, `deploy_key`, the other commands and their limits, `approvers`, `host`, `on_failure`, `[limits]`, `[drift]`, `[promotion]`, `[instances]`, and `name` and `summary` of a sink |

**`summary`** prints one `WARN: ` line per changed key, so all of them stand
in the head of the question: first the ones that guard the gate, as
`GATE FILE: KEY: OLD → NEW` (the message puts the `⚠` before it), then the
others, as `change FILE: KEY: OLD → NEW`. Section 12 cuts a warning after
220 characters and shows at most 10. So a line that is longer is written in
parts that each fit, `GATE (1/3) …`; and when there are more than 10 lines,
the check refuses the commit and asks for smaller ones. After it built the
question of a config instance, root itself looks that every warning stands
whole in the text; if not, the commit is refused as by a failed check. The
values are plain ASCII, with escapes (section 37).

**What the tap is bound to.** The question record keeps a token
(`view_sha256`) of two hashes: one of the files and the rules of the view, and
one of the warning lines that the question showed. (0.19.2 refuses a state with
this key, also of a closed question. The README, "Update pullgate", has the
steps back to that version.) On Apply, root makes the
view again and compares the first: when the host changed since the question,
the old values that the owner read are wrong. Then nothing is applied, the
owner gets a message, and the next run asks again. `apply` gets the token in
`PULLGATE_CONFIG_SHA256`. Under the lock it makes the view and the lines again
itself, and applies nothing when either is not the same. So a check or a
summary that lied changes nothing.

**The pairing** (rule 4). Root runs on the host:

```
pullgate host-config pair --commit SHA [--channel NAME]
```

It is the pairing of section 17 on a channel of the host as it is now: a
one-time code on the terminal, sent from the new account in a private chat
with the bot. It writes `{commit, channel, id, time}` to
`/var/lib/pullgate/_config/paired.json` (0600). It changes no config. A
pairing is good for that commit, for 24 hours. It covers an `[[approver]]`
with that channel and ID (new, with another name, or with a new
`reboot = true`), and a new `chat_id` of that channel that is the
private chat of this ID (in Telegram the two are the same number), when the
ID is an approver with `update = true` in the folder. After the pairing, root
runs `pullgate status NAME --ask-again`, because the check refused the commit
before. So a new owner needs three things: root on the host, the code from the
new account, and the tap of somebody who may approve now.

**`apply`** (root) refuses unless `PULLGATE_INSTANCE` is the config instance
of root's own files. Then, while it holds the lock of the updates
(`_update/lock`) to the end:

1. It checks that it is still the program that `[commands] apply` names. When an
   update replaced that file while the old version waited for the lock, the old
   version changes nothing (`bootstrap` has the same check): the new one may
   read other keys. Then it reads the folder of the tree and makes the view
   again, compares the
   token, and decides again with the same code. It trusts nothing that the
   check said.
2. It takes the lock of each other instance whose files change, or of all when
   `listener.toml` or `plugins.toml` changes (at most 6 minutes for each). It
   refuses when one of them has an apply in progress, also one that waits for a
   reboot. It runs doctor once, to know the problems that were there before.
   All this can take minutes, so it then does step 1 once more: when root
   changed the config in the meantime, nothing is applied.
   Then it drops the open questions of these instances and an approval of the
   `auto` mode that waits: they show what the old config checked. Their next
   run asks again (for a drift: the next drift run). The failed tries of a
   commit still count for `max_failed_tries`. The old message keeps its
   buttons, but its code is not valid any more.
3. It writes the **journal**, `/var/lib/pullgate/_config/journal.json`
   (0600, synced): for each file that changes the old bytes, or that there was
   none, the hash of the new bytes, its mode and group; and the baseline of
   doctor. The old bytes must be those of the view: a file that somebody
   changed just now makes the apply fail.
4. It writes each new file with a temporary file, sync and rename. The file
   keeps its mode and group; a new one gets those of bootstrap. A file that is
   not as the journal says was changed by somebody else: the apply fails. It
   looks at this just before the rename, when the new text is on the disk. The
   restore does the same. A
   `plugins.toml` that is gone is removed.
5. When `listener.toml` or `plugins.toml` changed, it restarts the listener
   and the units of the later channels, and waits until they are active. A unit
   that did not run before is left alone. The other units read the config at
   each start.
6. **It runs `pullgate doctor`** on the whole host, against the baseline that
   the new files will have. This is the health check. Any problem that was
   not there in step 2 fails it. The age of the last host check does not
   count: a shorter `interval` would always fail. Then it reads the host and
   the folder once more, and they must be the same.
7. With no new problem, it saves the new baseline and ends. The journal stays
   for `health`.

**`health`** (root) takes the lock of the updates, and checks that the host is
the same as the folder of the commit. Then it removes the journal. That is the
moment when the change is done. Until then the lock of the updates is busy for
everybody else, also between `apply` and `health`: a journal whose
`pullgate apply` is alive (it holds the lock of the config instance) counts as
held. When `health` is killed after this moment, or the host crashes before the
state is saved, the new config stays. It is whole, and doctor and `health` found
it good; the commit is held, or the instance pauses, as after any crash.

Any error, a new problem of doctor or a stop puts back every old file and the
old baseline, restarts the same units, and removes the journal last. When a
unit does not start again, the journal goes all the same, because the files
are whole, and the error names the unit. When the
command was killed at `apply_timeout`, or when `health` failed or was killed,
the `pullgate apply` that started it does this. The apply fails;
`on_failure = "pause"` holds the commit. When `pullgate apply` put the old
config back, or could not, the message says so.

**A crash or a reboot in the middle** leaves the journal. Every `pullgate
run`, `apply` and `drift`, of any instance, looks for it before it reads
any config. Only the apply unit may write `/etc/pullgate`, so they start
`pullgate-apply@NAME.service` of the config instance and wait for it. It takes
the lock of the config instance (so it waits for an apply that is alive, also
when it runs its `health`) and the lock of the updates, and when the
journal is still there it puts the old files back as above. The timers start
a run after each boot. When the restore fails, the run ends with an error and
nothing is asked or applied. A file that has neither the old nor the new bytes
was written by somebody else: it stays, with a line in the log.
The state still has `in_progress`, so the config instance pauses with the
normal message (section 10). While the journal is there, nobody else gets the
lock of the updates: `update`, `bootstrap` and `approver` refuse, and
so do `recipe update` and `recipe use`. `add` waits at most 15 minutes and
`reboot` at most 5, then they refuse too (sections 34 and 33).

**A program that started before the journal** may have read a config that is
put back later. So what root read counts only in one of two cases:

- It was read, or compared with the files, under the lock of the updates: all
  commands of the line above, `listener accept` and `host-config`.
- It was compared under the lock of the instance, after a look for the
  journal: `run`, `apply` and `drift`. With a journal they stop, and ask,
  approve, apply and report nothing. The order matters. A change of the files
  that an instance uses takes the lock of that instance before it writes the
  journal. So with no journal, files that are the same now stay the same until
  the instance lets its lock go. The look takes no other lock, so on a host
  with no config instance nothing waits longer. The plugin catalog of
  `[promotion]` is read at the call, under the same lock.

An automatic approval that was written before is not enough either (section 9,
"Root", step 1). `status`, `doctor` and `units` may show a config that goes
away again. `deliver`, the host check and a `recipe fetch` by hand may use its
plugins once; they approve nothing and write no config.

**Out of scope for now:** new and removed instances, new versions of
recipes, groups as a new chat, new channels and passkeys, Windows and macOS.

## Windows

The Windows file checks use a handle opened without following the final reparse point. Managed files
and directories require a SYSTEM or Administrators owner and a DACL
that grants access only to those two SIDs. Files must have one hard link.
The runtime must validate parent directories before using these checks.

Token setup encrypts the token with machine-scope DPAPI. The
encrypted file needs the same access checks as other protected files.

Windows state uses an exclusive byte-range lock. State updates write
and flush a private temporary file, then replace the old state using
a write-through move on the same volume. New state paths get an ACL
at creation. The Linux state paths continue to use Unix modes and
`flock`.

The Windows Git runner takes an absolute Git for Windows executable
from a trusted installation. It must be git 2.32 or newer (section 6), and
`pullgate doctor` shows its version. It checks the protected clone and local
remote before invoking Git. The Windows export rejects symlinks and
paths that could name a device, an alternate stream, or a short alias.

The Windows config accepts PowerShell scripts as check, summary, apply
and health commands. It rejects auto mode: Windows needs a tap to apply.
It also rejects `check_sandbox`, `check_network`, `check_memory` and
`check_tasks`: there is one sandbox, with fixed limits (below, "`check`
and `summary`").

The Windows entry point runs one long-lived Task Scheduler task at boot,
as SYSTEM. Task Scheduler can start the existing console binary at boot
and restart it after failure without a Windows Service Control Manager
wrapper. The agent runs the listener beside a loop per instance. The
loops use the same state, spool and approval code as Linux. They poll the
spool every two seconds and fetch every minute, or on a check request.
The agent lock prevents two listener loops from sharing a token.

The Windows apply and health scripts run through Windows PowerShell
with no profile, no interactive prompts, and `-File`. The script path
and each argument go in their own argv slot. Windows places the process
in a Job Object when it starts. Closing the job stops its children. Git uses the all-users Git for Windows installation
and pinned SSH keys, or a protected local repository.

### Install and update

`install.ps1` checks the archive that the owner downloaded, as
`install.sh` does on Linux (sections 16 and 29). It first makes the
protected folder of pullgate (`%ProgramData%\pullgate`, owner
Administrators, access for SYSTEM and Administrators only, as
`pullgate init` makes it) when it is missing, and checks it. It copies
the three files into a new folder in it, made with the same ACL (and an
OWNER RIGHTS entry, so an owner that is not SYSTEM or Administrators
cannot change the ACL of a staged file). Programs of the same user that
run without elevation cannot change or swap a checked file before it is
used, which they could in the user's own profile. Then:

1. `SHA256SUMS` must have exactly one line for the archive, and the
   SHA-256 must match.
2. When `pullgate.exe` is installed already (an update), the installer
   checks that only SYSTEM, Administrators and TrustedInstaller can change
   it and its folders, and runs its `verify-release` with the archive,
   the bundle, the SHA-256 and the gh of Program Files. The old version
   checks the new one; the installer does not run
   `gh attestation verify` itself then. `verify-release` on Windows is
   the one of Linux: verify-gh in its own process, with the policy that
   is built into the binary (the repository and its stable ID, the
   release workflow on main, a runner that GitHub hosts, and the signed
   name and SHA-256 of the archive). It accepts only the name of the
   Windows archive, `pullgate_X.Y.Z_windows_amd64.tar.gz`. It checks the
   archive and the bundle with `CheckUserPath`: files of the current
   user, SYSTEM, Administrators or TrustedInstaller, that no other user
   can change, in folders that no other user can change, with no reparse
   point and one hard link. It checks gh as a managed file
   (`CheckSystemPath`: SYSTEM, Administrators or TrustedInstaller own it
   and its folders, and only they can change them), 2.93.0 or newer. gh
   runs with no token, and with an empty home, profile and config: a new
   folder with a random name in the Temp folder of Windows, made with an
   ACL for SYSTEM and Administrators only, so no other user can put a
   config or a trusted root of Sigstore there. At the time limit gh itself
   is killed; gh runs in no Job Object of its own, so a child that it
   started would keep running.
3. A first install has no pullgate to trust yet. GitHub CLI for all users
   (`Program Files\GitHub CLI\gh.exe`) is the trust anchor, as on Linux
   (THREAT-MODEL.md T35, "The first verifier"). The installer first
   checks it before it runs it: only SYSTEM, Administrators and
   TrustedInstaller may own it or a folder above it; others may only read
   and run them (the root of the drive and ProgramData may also let others
   add new files of their own, as pullgate's own checks allow); no
   reparse point and no access entry of another kind than allow or deny;
   and `gh --version` must say 2.93.0 or newer. Else it stops and says
   how to fix it. gh runs with a cleared environment (no token of the operator), and
   its home, profile and config in a new folder of the protected stage. Then it runs `gh attestation verify` with the bundle,
   the repository, the identity of the release workflow on main, and
   `--deny-self-hosted-runners`.
4. An installed `pullgate.exe` from before `verify-release` existed on
   Windows (its `help` does not list it) cannot check the update; the
   installer then checks it as a first install, with the checks of gh.
   That is the check of every install before; it does not check the
   repository's stable ID, which `verify-release` does. An installed
   `pullgate.exe` that others can change stops the installer; it never
   leads to this check.

The README's install commands check `gh.exe` and its folders up to the
root of the drive (the owner, who can change them, no reparse point, then
the version) before they run
`gh attestation verify` to check the archive that holds `install.ps1`.
`install.ps1` then checks gh with its folders, as above.


### `/update`

`/update` works as in section 15: the same request, checks, question,
level, approvers and texts. What is different on Windows:

- **The parts.** The agent runs the update code beside its instances. It
  takes `/update` and the taps, and looks for a new release once a day
  (first 10 minutes after its start). The notice of a new release has the
  button "Update…", with the rules of section 15. `[updates] check = false`
  stops only the daily look. State and spool are `state\_update` and
  `spool\_update` in the protected folder. The agent has no journal, so a
  message holds the full reason of a failure.
- **The checks.** There is no script. The agent gets the archive
  `pullgate_X.Y.Z_windows_amd64.tar.gz`, `SHA256SUMS` and the bundle into
  its protected folder with source-github (section 31), and does the
  checks of `install.ps1` itself: exactly one line of `SHA256SUMS`, the
  SHA-256, and `verify-release` of the running (old) version with the
  GitHub CLI of `[updates] gh`, or of Program Files. So the old version
  checks the new one, and nothing of the release runs before the tap. The
  notes come from `CHANGELOG.md` in the checked archive. `pullgate doctor`
  says when the GitHub CLI is missing or is not safe.
- **After the tap** the agent gets the files again, does every check
  again, and compares the SHA-256 with the one of the question. It writes
  the new binary (`new.exe`) and a copy of the old one
  (`pullgate-update.exe`) into `state\_update`, runs `version` of both,
  and saves their SHA-256 in its state. Before it saves them, the new
  binary reads the configs of the host (section 15, "The configs of the
  host"); when it refuses one, nothing is installed.
- **The update task.** Windows cannot replace the file of a running
  program, and the agent cannot judge its own successor. So the agent
  makes a second task, `pullgate-update`: SYSTEM, the old binary, the
  command `update-install`. It starts now and at each boot until it is
  done, then it removes itself. It:
  1. takes the lock of every instance (each one of `listener.toml`, and
     each one with a state folder), so no apply is cut off (it waits up to
     one hour, else nothing is installed);
  2. checks the SHA-256 of both files again;
  3. ends the `pullgate` task, and takes the lock that an agent holds
     while it runs (and `install-binary` while it writes), so no agent
     runs. `pullgate.exe` must still be the old file: when an
     administrator installed another version meanwhile, that one stays and
     the update ends. The way back has the same check;
  4. renames the new binary to `pullgate.exe` (atomic: the old or the new
     file, never a part of one), and starts the `pullgate` task;
  5. waits up to 90 seconds until the new agent wrote
     `state\_update\agent.json` (its version, process ID and start time),
     and 10 seconds more that this process still runs.

  When a step after 3 fails, the old binary comes back the same way and
  its agent starts. When that does not work either, the task and the state
  stay, and it is tried again: every 5 minutes by the task (for 90
  minutes), then by an agent that runs, which starts the task again, and at
  the next boot. The agent that runs also sends the report.
- **`agent.json` is a contract between versions.** The agent writes it
  after it loaded the token and every config. The update task of the old
  version reads it, so each later version must write the same file, or
  every update to it goes back.
- **A power cut or a shutdown.** The state says how far the update was,
  and the update task goes on at the next boot. Before step 3 it starts
  again at step 1, but at most 12 hours after the tap; after that nothing
  is installed. Later, with the old binary in place, it reports that
  nothing was installed; with the new one it does step 5, and the way back
  when that fails. When the old agent does not start here, the update stays
  and is tried again, as above. An update before step 3 with no update task for
  5 minutes is reported as cut off, and also a later one when the copy of
  the old binary is lost.
- **`install.ps1`** ends and removes the update task first, on an install
  and on `-Remove`. An install also ends an update that is not finished:
  the version that the administrator installed stays.
- **Downgrades are refused**, as on Linux: only a version newer than the
  running one is offered, and it is compared again at the tap.
- The first version with `/update` must be installed with `install.ps1`.

### `apply` and `health`

They run as SYSTEM after a tap, with Windows PowerShell and the script of
the protected folder. The environment is the `PULLGATE_*` variables of
section 11, plus the ones that Windows and most programs need:

- `PATH`: `System32`, the Windows folder and the folder of Windows
  PowerShell; `PATHEXT`: `.COM;.EXE;.BAT;.CMD`; `ComSpec`.
- `SystemRoot`, `windir`, `SystemDrive`, `ProgramData`, `ProgramFiles`.
- `TEMP` and `TMP`: a new folder for each run,
  `%SystemRoot%\Temp\pullgate-apply-RANDOM`. Only SYSTEM and Administrators
  can use it, because every user can create files in `%SystemRoot%\Temp`.
  The agent removes it after the run, and at its start the ones that a
  crash left.

The values come from Windows, never from the environment of the agent.
There is no `USERPROFILE` and no `APPDATA`. `check` and `summary` get the
same list, with their own folder for `TEMP`, `TMP`, `USERPROFILE`, `HOME`,
`APPDATA` and `LOCALAPPDATA`, and `PSModulePath` with only the modules of
Windows.
Without `PATHEXT` a script can run no program: PowerShell sets a missing one
to `.CPL`, and then it takes `icacls.exe` for a document. pullgate 0.19.1
and older gave `apply` and `health` only `PATH` (`System32`) and
`SystemRoot`.

### `check` and `summary`

They run before the question, as on Linux: a failed check means no
question, exit 3 means nothing to do, and the lines of the summary are in
the question. They must never run as SYSTEM or as an administrator. For
each run the agent makes a sandbox and removes it after:

- **A virtual account** (`internal/winsecure`, `NewAccount`). The agent
  gives a new random SID below `S-1-5-111` a name, and logs it on with the
  provider of Windows for virtual accounts. The account has no password, no
  profile and no entry in the list of users, and nothing on the PC names
  its SID. No later run has the same one.
- **A restricted token** of it: every privilege but
  `SeChangeNotifyPrivilege` is removed, and the integrity is low. Only
  these groups stay on: Everyone, LOCAL, Authenticated Users, This
  Organization, Users, and those of the logon itself (its logon SID, the
  type of authentication, the domain of virtual accounts). Every other
  group only denies: INTERACTIVE and the like, Administrators, and each
  group of the PC that the account is in through another group (on some
  PCs, INTERACTIVE is in Performance Log Users). The agent reads the token
  back, and refuses one with another user, another group, another privilege
  or a higher integrity. A group counts also when it is disabled, unless it
  only denies.
- **Its own folder**, `%SystemRoot%\Temp\pullgate-check-RANDOM`: SYSTEM and
  Administrators have full access, the account can only read, nobody else
  has access. It holds copies of the new and the old tree, the list of the
  changed files, and the script. The variables `PULLGATE_TREE`,
  `PULLGATE_OLD_TREE` and `PULLGATE_CHANGED_FILES` name the copies. Only the
  subfolder `work` can be written; `TEMP`, `USERPROFILE` and `APPDATA` point
  to it. So nothing in the protected folder needs an entry for the account,
  and what a check does to its copies does not reach the apply.
- **A job** with at most 1 GiB of memory and 256 processes, and no access to
  the desktop, the clipboard or the shutdown. It gets the environment above and
  nothing of the agent, and only the two handles of its input and output.
  `check_timeout` counts, and the output is cut at 64 KiB.
- **The privileges of the agent.** It turns the ones that it needs for this
  on in one thread only, so git, apply and health do not get them.
- **The end.** Closing the job ends its processes. Then the agent ends every
  process with the SID of the account, also one that a service of Windows
  (such as WMI) started outside the job, until none is in the list of
  Windows. When one still runs after 10 seconds, or keeps the output open,
  the run counts as failed, also after exit 3. The agent removes the folder
  with the backup privileges of SYSTEM, so an ACL that the account set does
  not keep a file. At its start it removes the folders that a crash left.

Every error on the way counts as a failed command: no check, no question.
A failed `summary` is named in the question, or stops it with
`summary_required = true`, as on Linux. The network is open, as in the
default sandbox on Linux. The script must stand alone: it cannot read other
files of the protected folder.

Why this and not something else:

- *A restricted token of SYSTEM* keeps the user SYSTEM. An ACL that names
  SYSTEM would still count, and the protected folder has only such entries.
- *LocalService or NetworkService* are used by services of Windows. A check
  could reach their processes and files, and they could reach the check.
- *A local user that pullgate makes* needs a password that must be kept, it
  can be logged on by others, and its files and tasks stay between runs.
- *An AppContainer* is a stronger wall, but Windows PowerShell 5.1 does not
  run well in it, and each program that a check needs would have to be made
  readable for it.

**Not on a PC in a domain.** There, Windows may let a virtual account use the
network as the computer account of the PC. We could not rule that out, so
the agent refuses the run. Then, or when Windows refuses the logon, every
check fails with that reason, and `/doctor` says so.

### What Windows does not have

`mode = "auto"`, `/reboot`, `/add`, `/host`,
recipes, sinks, plugins, drift reports, a manager instance, `check` and
`summary` on a PC in a domain, and the level `signed` (its decisions are refused: the sign counts are not built for
Windows). `/help` and `pullgate doctor` say what works.

## macOS

This section says what differs from Linux. What it does not name works as
on Linux, and most of it is the same code (files with the build tag
`unix`).

### The service

One launchd job, `/Library/LaunchDaemons/io.github.code6x.pullgate.plist`,
runs `pullgate agent` as root. launchd starts it at boot, with nobody
signed in, and again when it ends (`RunAtLoad`, `KeepAlive`). The agent has
a loop for each instance, as on Windows: it looks at the spool every two
seconds, and fetches every minute or on a check request. It reads the
config of the instance again for each run and each apply, so an edit of
`NAME.toml` counts from the next one. An edit of `listener.toml` needs a
restart of the job. A lock on the folder keeps a second agent out.

**The listener runs as its own user**, as on Linux, and not inside the
agent, as on Windows. The spool, its owners and its checks are those of
section 8. The agent starts `pullgate listen` as the user `_pullgate`, with
only its own group, a clean environment and the folder `/`. It gives it the
bot token through a pipe, never in an argument, the environment or a file.
The pipe stays open: the listener ends when it closes, so it never lives
longer than the agent. When the listener ends, the agent starts it again,
after 5 seconds at first and at most one minute.

Why not a second launchd job for the listener: launchd cannot hand a file
of root to a job of another user, so the token would have to belong to the
listener's user, and an update would have to stop and start two jobs.

### Files

Everything is in `/Library/pullgate`, a folder of root that others can
only read:

| path | owner, mode | what |
|---|---|---|
| `bin/pullgate` | root 0755 | the binary |
| `bin/gh` | root 0755 | the GitHub CLI that checks a release for `/update` |
| `NAME.toml`, `listener.toml` | root 0644 | the configs |
| `bot-token` | root 0600 | the bot token |
| `state/`, `spool/` | as in section 4 | state and spool |
| `listener/` | `_pullgate` 0700 | the state of the listener |
| `log/agent.log` | root 0600, folder 0700 | the log of the agent, with the output of apply and health |
| `tmp/` | root 0700 | the temporary folder of the agent |

Not `/etc` and `/var`: they are symlinks on macOS. Not `/usr/local`: on
many Macs a user who is not root owns folders in it (Homebrew). The agent
cuts its log at 10 MiB and keeps one older part, `agent.log.1`.

**The token** is in a file of root with mode 0600, not in the System
keychain. A program of root can read the System keychain too, so it would
protect the token no better. `pullgate setup` reads the token from the
terminal without echo, and never prints it.

**The setup** (`pullgate setup`) makes the two system users and one
instance. The approver comes from the pairing of section 17
(`internal/pairing`): setup prints a one-time code, and the person who sends
it in a private chat with the bot is the owner. No option sets an ID.
`--api-url` takes only the real Bot API or a test server on `127.0.0.1`. The
apply script is copied to `NAME-apply`, root 0700; its source may belong to
the user who runs `sudo`, but no other user may be able to change it.
`pullgate start` makes the launchd job. It takes the lock of each instance
first, so a new start does not cut off an apply. `pullgate stop` waits for
nothing.

**The checks** are the owner, mode and link checks of sections 4 and 6,
with three more for macOS:

- *Real paths.* `/etc`, `/var` and `/tmp` are symlinks to `/private/…`. A
  path of root's own files may have no symlink on the way, so such a path is
  refused, and the error names the real one.
- *Extended ACLs.* An ACL entry can give a user rights that the mode does
  not show. A file or folder with an entry that does anything but deny is
  refused (`internal/safedir/acl_darwin.go`), also one that only new files
  would inherit. An ACL that cannot be read is refused too.
- *Volumes that ignore owners.* On such a volume root sees every file as
  its own, and every user can change it. A path there is refused.

### Install, update and remove

`install-macos.sh` does all three; `/Library/pullgate/tmp` holds its files,
where only root can write. It installs nothing unless every check passes:

1. The SHA-256 of the archive `pullgate_X.Y.Z_darwin_ARCH.tar.gz` is the one
   line of `SHA256SUMS`.
2. The build attestation, with the identity of section 16. At a first
   install, gh checks it. Later the installed pullgate does
   (`pullgate verify-release`, section 29), so the old version checks the new
   one. The gh is a pinned version that the script downloads and checks
   against its own SHA-256; `--gh` gives another one. It is kept for `/update`.
   There is no gh of the host, as Homebrew's can be changed by a user.
3. The new program says that it is the version asked for.

Without `--version`, a newest release that is not newer than the installed
version changes nothing. An older `--version` is installed, and the script
says that this is a downgrade. gh and both programs run with a time limit
in these checks.

gh does not run on macOS 10.15 and 11. There, `--sha256` takes the place of
step 2: the owner checks the release on another computer, and the archive must
have exactly the SHA-256 that the owner gives.

Then the new program copies itself to its place, in one rename. When the
agent ran before, `pullgate start` restarts it, after it waited for a running
apply (at most a minute, else the update stops). The new agent and its
listener must stay up for ten seconds: an agent runs on when its listener ends
again and again, but then nobody can approve. Else the old program comes back
and starts again, and the script says when that one does not stay up either.
This does not prove that Telegram answers: a listener with no network waits
and tries again, so an update on a Mac that is offline is no bad version. A
listener that does not trust the certificate of Telegram ends, so a version
that cannot check certificates on this macOS is a bad one.
`pullgate doctor` on the Mac fails when the listener of a running agent does
not stay up, and warns when Telegram gave it no answer for five minutes.
`--remove` stops the agent at once, also in the middle of an apply, and
removes its launchd job. The files stay.

An install and a `--remove` first end the job of an `/update` that is not
finished: the version that the administrator installs stays. After an
install, the gh that checked the release is kept as `bin/gh`, for the next
`/update`.

### `/update`

`/update` and the notice of a new release work as on Windows, with the same
code (`internal/selfupdate/install_task.go`): the agent looks, asks and
checks, and a second process swaps the binary. Section "Windows",
"`/update`", has the steps. What is different on macOS:

- **The names.** The archive is `pullgate_X.Y.Z_darwin_ARCH.tar.gz`. State and
  spool are `state/_update` and `spool/_update`. The new binary is staged as
  `state/_update/new`, and the copy of the old one as
  `state/_update/pullgate-update`.
- **The update job.** In place of the task, the agent makes a second launchd
  job, `io.github.code6x.pullgate-update`: root, the copy of the old binary,
  the command `update-install`. launchd starts it now, at each boot, and
  again when it fails (`RunAtLoad`, `KeepAlive` with `SuccessfulExit` false).
  So a power cut or a crash in the middle does not end the update. It tries
  again every 5 minutes until the update is over. Then it removes its file
  and itself.
- **The agent** is stopped by taking its job out of launchd; the file of the
  job stays, so the agent also starts at a boot in the middle. The update
  job starts it again with the text of the old version for the job. When a
  new version changes that text, `pullgate doctor` warns until
  `pullgate start` ran once.
- **The new agent is judged** by `state/_update/agent.json` (version, process
  ID and start time), as on Windows, and by its listener, as
  `install-macos.sh` does: the listener must run, and must be the same
  process 10 seconds later. Else the old binary comes back.
- **The gh.** It is `[updates] gh` of `listener.toml`, else `bin/gh`, which
  `install-macos.sh` keeps. Never one of Homebrew, which a user can change.
  Only root may be able to change it and the folders above it.
- **A Mac that cannot check a release** has no such gh, or runs macOS 10.15 or
  11, where gh does not run. There, pullgate asks the release source only
  for the newest version, and downloads nothing. The owner gets one notice
  for a new release, and the same answer to `/update`: that the release was
  not checked, and the call of `install-macos.sh` that installs it (on 10.15
  and 11 with `--sha256`). It has no button, because `/update` cannot install
  there. No question is asked, and nothing is installed.
- `pullgate doctor` warns when no gh can check a release, when no approver
  has `update = true`, and when `[updates] test_server` is set. `/doctor`
  leaves these out: a message of the chat starts no gh.

`pullgate setup` gives the owner `update = true`. A Mac that was set up
before needs it by hand, after the install of a version with `/update`.
pullgate 0.19.2 and older refuse on macOS the key `update` of an
`[[approver]]` and the keys `check`, `gh` and `test_server` of `[updates]`,
also when they are `false`, and then do not start. So remove them before you
install such a version. `[updates] listener_user` may stay.

**The Intel build** has a patch of one function of Go, so that it starts on
macOS 10.15 and 11 (`internal/macosbuild`; docs/releasing.md, "The macOS
builds"). The patch asks macOS for the certificates of a checked chain one by
one, as Go did it before. macOS makes the check itself in both forms.

### git

`/usr/bin/git` is only a stub: without the command line tools of Apple it
opens a dialog, and waits. So pullgate never runs it. It takes the first git
of these folders: `/opt/local/bin` (MacPorts), `/usr/local/git/bin` (the git
installer for macOS), `/Library/Developer/CommandLineTools/usr/bin`. Only
root may be able to change the program and the folders above it, so the git
of Homebrew does not count. With no git, the run stops at its start and the
error says how to get one. The oldest git is 2.32, as on Linux (section 6).
The newest command line tools for macOS 10.15 hold git 2.24.3, which is
refused with a message that names the version needed; there, git must come
from MacPorts, or from its source, built into `/usr/local/git`. ssh is the
one of macOS.

### Commands

`apply` and `health` run as root in their own process group, with the
environment of section 11 and `PATH=/usr/bin:/bin:/usr/sbin:/sbin` (no
folder that a user may own). At the end, also a good one, and at a
timeout, every process of the group is killed. **There is no cgroup on
macOS:** a process that starts its own session or group (a daemon), or a
job that the script gave to launchd, `cron` or `at`, is not found and lives
on. When the agent itself is killed with SIGKILL, a running apply lives on
too; the next agent finds the apply cut off, as after a crash (section 10).

`check` and `summary` run as the user `_pullgatecheck`, never as root, with
no other group than those that macOS gives every local user (`everyone`,
`localaccounts`). Before and after each one, every process of that user is
killed, also one that left the group, until none is left; when one does not
end in 10 seconds, the command counts as failed. This is the "default"
sandbox of section 11 without the unit around it: there is no limit on memory, tasks or the
network, and the commands can read what every user of the Mac can read.
Only one runs at a time, as the kill would end the one of another
instance. `check_user` must exist, must not be root, and must not share a
user or a group with the listener, as on Linux.

### Sleep

A Mac that sleeps runs nothing. After it wakes, the next fetch is due at
most one minute later (the agent compares the time of the clock, not the
time that it was awake). A question that got too old in the sleep expires at
that run. Nobody could answer it then, so the same run asks again, with a
new code, when its commit is still the newest one. This needs no
`[limits] reask_after`, and counts for `questions_per_day`. The agent sees a
sleep when the clock went on by a minute more than the time that Go
measures, which stands still in a sleep. A timeout of a command counts only
the time that the Mac was awake.

### What macOS does not have

`/reboot`, `/add`, `/host`, recipes, plugins, sinks, `[promotion]`,
`[github]`, drift reports, a manager instance, the level `signed`, more
than one channel, and `check_sandbox` with its keys. Each such key in a
config is an error that names the key. `/help` and `pullgate doctor` say
what works. `mode = "auto"` works.
