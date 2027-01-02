# pullgate threat model

Status: accepted for version 0.1 on 2026-11-11.

This file says what pullgate protects, from whom, and where it stops. Read
[DESIGN.md](DESIGN.md) first for the words and the flows.

## 1. The problem in one paragraph

A host that pulls its own config from a git repo changes whenever someone
pushes to that repo. Whoever can push (a person, a CI job, a stolen key)
can change the host, often as root. pullgate puts a person between the push
and the change: the host applies one exact commit only after its owner taps
Apply on a question that names that commit, and the rules of that gate live
on the host, out of reach of the repo.

## 2. What we protect

| asset | where it lives |
|---|---|
| the host itself (root) | the host |
| the gate: the instance config, the listener config, the units, the binary | `/etc/pullgate`, `/etc/systemd/system`, the binary path |
| the state: applied SHA, open questions, failed marks | `/var/lib/pullgate/NAME/state.json` |
| the deploy key (read-only) | `/etc/pullgate` |
| the bot token | the listener's token file or systemd credential |
| the GitHub token (only with sink-github, T24) | the `secret_file` of the sink, owned by `pullgate-sink` (by root for an old `[github]` block) |
| the approval decision | Telegram, the listener, the state |

## 3. Who we trust, and how much

| actor | trust |
|---|---|
| the owner (the person who taps) | Trusted. Their judgment is the check. |
| the owner's Telegram account and phone | Trusted. Anyone who can use this account can approve. |
| Telegram's servers | Trusted to deliver messages and to say truthfully who tapped. They see the question text: SHAs, commit subjects, file names and the summary output. |
| root on the host | Fully trusted. |
| the listener process and its user | Trusted only to pass on the owner's taps and `/check` messages. If it is taken over, it can approve an open question without the owner (T2), and start runs (at most one a minute, T18). It can never choose the SHA. |
| `check_user` and the `check`/`summary` commands | Not trusted with root. They read hostile data (T3). |
| the git server and everyone who can push | **Not trusted.** A commit may be hostile. |
| the network | Not trusted. SSH with a pinned host key protects the fetch. |
| other local users | Not trusted. |
| the `apply` and `health` commands | Trusted: the owner wrote them. They run as root on the approved tree. |
| GitHub, the release workflow on `main`, and the gh that `install.sh` pins | Trusted to build and serve the release that `install.sh` installs (T16, T17). |
| a release source (the GitHub API and release files for source-github) | Not trusted with the files. Core hashes them, and a verifier checks them against root's policy. A source of the catalog runs as root, so its code is trusted like root (T37). |
| the GitHub API of sink-github and of the promotion rule | Not trusted with any decision that applies more. It gets reports; its answers never change a deploy (T24). With `[promotion]` its answers decide **when** a commit is asked, but they can only make pullgate ask less (T34). |

## 4. What pullgate promises

1. **No change without a tap.** In `ask` mode, root runs `apply` only for a
   SHA whose question the owner approved (or that a taken-over listener
   approved, T2).
2. **The SHA is root's own.** The applied SHA is the one root put in the
   question. Nothing outside root's state can choose it.
3. **No code from a new commit runs before the tap, and never as root.**
4. **Forward only**, unless the host config says otherwise.
5. **The gate is not in the repo.** No commit can change who approves, what
   runs, or what is watched, except by an approved apply that installs it
   (T5).

## 5. Threats

Each threat says what an attacker can try, what stops it, and what is left.

### T1. A stolen bot token

*Attack.* Someone gets the bot token. They can call the Bot API as the bot:
read updates, send messages, edit them.

*Defense.* A token cannot make a tap from the owner's user ID; Telegram signs
nothing, but it reports the real sender of a `callback_query`, and the
listener checks `from.id` (an `[[approver]]` of its channel) and
`chat.id`. The decision names that approver, and root checks it again
against `listener.toml` and the `approvers` of the instance (DESIGN.md
section 30), so a tap of a known person who may not approve this
instance is refused. A thief who runs their own
`getUpdates` steals the updates from the listener (two pollers conflict),
so taps can get lost: lost taps deny, they do not approve. The thief can
send a fake question to the owner, with buttons whose codes the listener
does not hold; a tap on it does nothing, because the listener holds the
only list of codes, and root checks the code against its own state. The
thief can also read new taps of the owner (the code of an open question)
but a code alone is useless without write access to the inbox.
The thief can also edit the text of a real question, so that harmless text
sits above real buttons for a hostile SHA. The listener counts a tap only on
a message that was never edited, whose text is the text Telegram gave back
when the listener sent it (DESIGN.md section 9). These checks are the
code of channel-telegram, the approval channel plugin (DESIGN.md section
30); the conformance suite of channels tests each of them through the
plugin (another chat, changed text, an edited message, another message,
another code).

*`/check`.* A token cannot send a message as the owner either. A message
that the thief sends to the bot, or in another chat, comes with the
thief's own `from.id` (or the wrong `chat.id`); the listener ignores it,
gives no answer and logs no text (DESIGN.md section 9). The thief can read
the owner's `/check` messages, but that tells only that the owner wants a
check. Even a request that the thief could forge would only start a normal
run: it fetches and asks; in `ask` mode it never applies.

*Left.* The thief can show the owner false text (a fake "applied"
message), can hide questions, and can see the question text. Keep the
token in a file only the listener user can read, or a systemd credential.
Change it with BotFather when in doubt.

*More than one channel.* Each `[[channel]]` after the first has its own
secret (its own `secret_file`, or the credential of its own unit), never
the first channel's (DESIGN.md section 30, "More than one channel"). A
stolen token of one channel reaches only that channel: its approvers,
its chat. A decision there still needs an approver ID of that channel,
which root checks against the channel of the inbox folder.

*Private chats.* With `private_chats = true` (DESIGN.md section 30,
"Private chats"), one bot asks each approver in their own private chat.
No member of a group reads a question. A tap, a command or a signed
text counts only in the sender's own private chat (`chat.id` is
`from.id`), on the copy that the channel sent there; a tap on another
person's copy, in a group or from a stranger does nothing and gets no
answer. The channel sends a message of an instance only to the
approvers that root names for it. The thief of the token still reaches
every chat of the bot, as with one chat.

### T2. A compromised listener

*Attack.* An attacker runs code as the listener user.

*Defense.* The listener user can write only to the inboxes and the outboxes.
An approval holds a code, an action and an approver ID; root looks the
code up in its own state, so the
listener cannot name a SHA, cannot approve a commit that root did not ask
about, cannot pass the time limit, and cannot replay a used code. It can name
any approver ID of its channel: at the level `chat` root believes the
listener about who tapped (DESIGN.md section 30); it still refuses an ID
that is not an approver of the instance, and an update or an add
(T40) from an approver without `update = true`. It can write an `/add`
with fields, but root reads it only when root's own `[add] telegram` is
on, checks it as a request file, and still asks (T40). Root reads
inbox files with `O_NOFOLLOW`, caps their size, needs the listener as owner,
and rejects unknown fields. The forward-only rule still holds. The listener
user can write in the outbox and the inbox. Root never follows a path there:
the spool directories above them are root-owned, root opens them with
`os.OpenRoot`, and creates files with `O_CREAT|O_EXCL|O_NOFOLLOW` under a
random name. So a symlink that the listener plants cannot make root write
or change a file elsewhere. Root gives an outbox file the listener's group
with `fchown` on the open file, never through a path, and no spool
directory has the setgid bit. So the run unit keeps `RestrictSUIDSGID=yes`
(DESIGN.md section 4).

*More than one channel.* Each channel after the first runs as its own
user, with its own spool folders (`/var/spool/pullgate/_channels/N`)
that only that user owns. Root takes the channel of a decision from the
folder it read, and needs that channel's user as the file's owner. So a
channel that is taken over can name only the approvers of its own
channel, cannot write the inbox of another channel, and cannot read the
other channel's state or secret (channel-exec hides the spool but for
its own folders, and the state folders of the other channels). No two
channels share a uid or a group, and none shares one with a check user:
`run`, `apply`, channel-exec and `pullgate update` check it as root. A
compromised channel can still decide first: the first valid decision
wins, and a valid Skip in the same batch wins over an Apply. It can
fill its own inbox, but root takes at most 64 files of each channel at
one start, and a channel whose inbox root cannot read is left out
without holding back the others. The drift unit writes only the outbox
of its own instance, so drift notices go to the first channel only
(T31 is unchanged). `pullgate channel-wake` (root, every 10 seconds)
reads only the names of the files of the other channels and starts the
normal units, which check each file; a channel can make it start them
more often, as a channel can already make its path units start. When an apply ends a start, a decision of the batch
for another question that is still open goes back into its channel's
inbox: root writes it through `os.OpenRoot` with `O_EXCL|O_NOFOLLOW`
and gives it the channel's owner on the open file, and checks it again
at the next start. When such leftovers hold a Skip, only the Skip waits,
and when it cannot, root closes the question. A question of an older
pullgate (no channels recorded) can be decided only on the first
channel.

*Check requests.* The listener can also write check requests at any time,
without the owner. A request holds only a command and an approver ID:
root checks it like an approval (`O_NOFOLLOW`, regular file, owned by the
listener, at most 32 KiB, strict JSON), needs a known name with its
own command, and an approver of the channel in the instance's
`approvers` (`update = true` for `/update`). A later request adds its
approver to a file that root has not read yet, so a refused request
cannot replace one that root takes. A run that the path unit started
only for refused or bad files is a normal (timer) run, with no reply, at
most once a minute (it counts against the limit of T18); a refused
`/update` makes root look for nothing. As for a decision, root
believes the listener about who sent it. It cannot name a SHA, an
instance other than its own directory, or an action. It can only start
the normal run sooner, with the same sandbox, lock and rules. Root keeps
the limit (one run per minute from requests) in its own state, so the
listener cannot make root fetch more often by writing files; a bad file
is not a request (T18).

*Re-apply requests.* With `[drift] reapply = "ask"` (DESIGN.md section
25), the listener can also write the request `check/reapply`, a check
request with the command `reapply` and the approver who tapped, which
root checks against the instance's `approvers`. Root asks the normal question
about the **applied** SHA only when its own drift record says that the
last drift run found a drift on that SHA, not older than 24 hours, and the
instance is not paused, off, broken or held, has no open question, and is
within `questions_per_day` and one request per minute. So a stolen bot
token, or a listener that was taken over, can at most make root **ask**
about the applied commit while there is real drift, once a minute and
within `questions_per_day`. A listener that was taken over can approve
that question, as it can approve any open question: the effect is a new
run of `apply` on the commit that the owner approved and that was applied
before, never new code. Nothing is applied again by itself, also not in
`auto` mode. A failed apply of it is not rolled back; the SHA is held. With
`reapply = "off"` (the default) root takes no such request.

*The button "Update…"* on the notice of a new release (DESIGN.md section
15) writes the check request of `/update`, and no other file: the command
`update` and the approver who tapped. Root takes it only from an approver
with `update = true`, at most once a minute, and cannot tell it from
`/update`. It names no version. So the button gives a stolen bot token, or a
listener that was taken over, no new power: with it, they can at most make
root look for the newest release and **ask**.

*Receipts.* The listener writes a receipt for each outbox file it handled
(DESIGN.md section 8). Root reads them with the checks of an approval
(`O_NOFOLLOW`, regular file, owned by the listener, at most 16 bytes, one
of two fixed contents, at most 1000 per run). A receipt only changes a log
line (`asked`, or the warning `question not delivered`) and the `delivery`
line of the status. It is never an approval. A fake `sent` receipt hides
a lost question, which a compromised listener can do anyway by not
sending it.

*Left.* It can approve any open question (or a superseded one that has not
expired) without the owner, and it can hide or fake messages. So the
attacker still needs a hostile commit in the repo **and** the listener.
With check requests it can make root fetch and ask once a minute, and make
an `auto` instance apply a new commit sooner than the timer would; never a
commit that the timer would not apply.
Run the listener as its own user, with the hardened unit.
On systemd before 239 the shipped units do not start without a drop-in
(README, "The versions of git and systemd"). It replaces the list of
allowed system calls with a short list of blocked ones. So a channel, or a
`check` (T3), that is taken over reaches more of the kernel there, and a
bug in the kernel could give it root. An old systemd also ignores the
sandbox settings that it does not know. pullgate never writes the drop-in
by itself, and `pullgate doctor` keeps a note while the drop-in is there,
also after the host has a newer systemd. The fix is a newer systemd, and
then to remove the drop-in.

### T3. A hostile commit

*Attack.* Someone who can push writes a commit made to hurt the host before
or during the review.

- **Its content.** Before the tap, no file of the commit runs. git only
  reads objects. `check` and `summary` read files as data, as `check_user`
  (not root), in a read-only tree, inside the run unit's sandbox. A parser
  bug in them hits only `check_user`. They have a timeout and an output cap.
  A process of `check_user` that leaves its process group to fake a later
  check or summary is stopped with `kill -KILL -1` as `check_user` after
  each command, and by systemd when the run unit ends. Use one `check_user`
  per instance. An ID that the kernel would cut to 32 bits, and so could be
  root's, is refused.
- **The stronger sandbox (`check_sandbox = "systemd"`).** In the default
  sandbox, a parser bug in `check` or `summary` can still read every file
  that others may read (also of other services), send it over the network,
  and use memory and processes up to the run unit's limits. With
  `check_sandbox = "systemd"` each command runs in its own transient unit
  (DESIGN.md section 11): it sees only its trees, read-only, and none of
  pullgate's folders, has no network unless `check_network = true` (also
  no `/run`, so no socket of systemd-resolved or D-Bus to send a DNS query
  through), has
  `MemoryMax=`, `TasksMax=` and `RuntimeMaxSec=`, no capabilities, and
  every setting of the default sandbox; a test checks that no setting is
  weaker. A unit that does not start is a failed check (fail closed). Root
  takes nothing from the unit but its output and exit status, as before.
  *Left:* a parser bug still sees the whole tree and may lie in its output
  (a summary that hides a change, a check that passes); the question still
  shows root's own list of changed files and the watched-path warnings.
  The rest of the system that others may read (`/usr`, `/etc` outside
  pullgate's folders) is still readable. With `check_network = true` it
  can still send what it reads. A `check_user` in other groups is
  refused, because systemd would give the unit those groups. The unit is
  started by systemd as root: the run unit (root) asks for it, so this
  adds no power that root did not have.
- **A tree that changed.** Trees are written to a temporary name and renamed
  only when complete. Each process exports its own fresh trees and removes
  them at the end; `apply` never runs on a tree that a check, an earlier
  apply, or a crash left behind.
- **File names.** Each path part is checked: no `..`, no `.git`, no empty
  part, no NUL. Names with control or invisible characters, or with HTML,
  are cleaned and escaped before they are shown, so a name cannot fake a
  line of the question.
- **Commit subjects and summary output.** The same cleaning; HTML-escaped,
  each line capped. The output of a failed `check` keeps its end, so the
  reason is not cut away; root's tree paths in it become `NEW` and `OLD`.
  The head of the question (host, instance, SHA, the warnings) always
  comes first, before any text from the commit.
- **`WARN: ` lines of the summary in the head.** `summary` runs as
  `check_user` on the commit's tree, so a hostile commit may make it print
  `WARN: ` lines. They are shown only as cleaned code after `⚠ `, at most 10
  and a count, after the watched-path warnings. They never push out the
  fixed head lines (host, instance, SHA, the broken and held lines). Each
  is at most 220 characters after the escape, so all 10 take at most about
  2250 of the 3400 that the head may use: the watched-path warnings, root's
  own, always keep room. Path warnings that still do not fit are counted
  ("⚠ … and N more warnings"), as before. *Left:* a hostile summary can
  print decoy `WARN: ` lines first and push the owner's real ones into the
  "N more warnings from the summary" count; the owner's `summary` should
  print its own warnings first. They change nothing that root checks: the tap is bound to
  the code and the SHA in root's state.
- **Warnings that go missing.** The commit is the input of `summary`, so
  it can make `summary` fail, or make its output longer than the 64 KiB
  that root keeps, and the `WARN: ` lines are then not shown. The question
  says each of the two in the fixed part of its head, before the list of
  commits and files, so the commit cannot push that line out. With
  `summary_required = true` such a commit is not asked at all.
- **The report file of `apply`.** `apply` runs as root and is the owner's
  own command, but it may copy text from the tree. Root makes the file
  itself, in its own trees directory, and reads it only when it is still
  that same file (same device and inode, a regular file, opened with
  `O_NOFOLLOW`), at most 64 KiB. So `apply` cannot make root show another
  file by a symlink or a hard link. Its lines are cleaned and shown as code, at most
  10 lines and 1500 characters. A rollback and `health` get no report file.
- **The summary file of `apply`** (DESIGN.md section 11). Root makes and
  reads it like the report file. It takes only a small JSON object of a
  fixed form: counts and short names of one line, with no control or
  invisible character, at most 4 KiB. Anything else is dropped as a whole,
  with a log line that never quotes the file, and the apply is not
  changed. The names go to the chat as code, like all text from the repo. *Left:* root cannot tell that a name holds a secret. The recipe
  must write only names that every reader may see.
- **Hostile text shown as a link in a trusted message.** A commit picks its
  own file names, subjects and command output. Telegram turns text that
  looks like a domain or a URL (`README.md`, `login.example.com`), an
  `@username`, a `#tag` or a `/command` into something to tap, in a message
  from the owner's own bot, next to the Apply button. So all text from the
  repo is shown only inside `<code>` or `<pre>`, where Telegram makes none
  of these, and only through one function (DESIGN.md section 12). Link
  previews are off for every message, so a link that slips through still
  shows no preview. A test feeds hostile values into every field of every
  message kind. pullgate's own texts name a command only in `<code>` too:
  one tap on an old message must not pause, resume or ask again. A test
  reads the texts of the code for this.
- **A short SHA that looks right.** Messages show 12 characters of a SHA
  (48 bits). Someone could grind a commit whose short SHA matches one the
  owner expects. This does not change what is applied: root applies the
  full SHA from its own state, and the tap is bound to the question code,
  not to the text. The question also shows the full SHA once, on its last
  line, and `pullgate status` shows the full applied SHA.
- **Symlinks.** They are written as symlinks and never followed by
  pullgate. The tree is written with `O_NOFOLLOW|O_EXCL` into directories
  that pullgate made itself, so a symlink cannot make pullgate write
  outside the tree. A repeated name, or a path below a file or symlink,
  stops the export; git checks the objects on fetch (`transfer.fsckObjects`).
  A symlink whose target is absolute or holds `..` gets a warning in the
  head of the question, so the owner sees it before root's `apply` may
  follow it; `refuse_symlinks = true` refuses such a commit. A command that
  reads the tree must not follow symlinks blindly (the docs say so).
- **Large trees.** `max_files` and `max_tree_bytes` stop the export, also a
  tree of very many folders. The question has a fixed size. git output is
  capped. To compare a path with a `watch` pattern takes at most the parts of
  the path times the parts of the pattern, also with many `**`.
- **`.gitattributes` filters.** pullgate never checks out and never runs
  `git archive`; it writes blobs itself, so no `filter`, `textconv`,
  `export-subst` or `export-ignore` runs. git runs without system and
  global config, so no filter is defined anyway.
- **Submodules.** Not fetched, not written (`--no-recurse-submodules`, mode
  160000 is skipped), listed as a warning.
- **LFS.** Not used. An LFS pointer file is written as the small text file
  it is.
- **A hostile commit that the owner approves.** The apply then runs as root
  on purpose. pullgate cannot stop a bad change that the owner approves; it
  makes sure the owner sees the full SHA, the subjects, the changed files,
  and a warning for each watched path.

### T4. Root runs git where another user can write

*Attack.* If another user can write the git directory, they can set
`core.fsmonitor`, hooks, or `core.sshCommand` in `config`, and git runs
it as root.

*Defense.* Rule 6: root owns the clone in a root-only directory, checks the
git directory, all its contents and all parents before every git command,
and refuses on any problem. git runs with `core.hooksPath=/dev/null`,
`core.fsmonitor=false`, no system or global config, and an empty
environment. git 2.32 is the first one that can leave out the global config
(`GIT_CONFIG_GLOBAL`), and an older one ignores the variable without a
word. So pullgate checks the version before every git command and refuses
an older git, one whose version cannot be read, and one that does not run
(DESIGN.md section 6).

On Linux, root takes git only from `/usr/local/bin`, `/usr/bin` and `/bin`,
never from another folder in the `PATH` of its own process.

*Left.* The check believes what `git version` says. Whoever can replace the
git program is root already.

### T5. An approved apply that changes the gate itself

*Attack.* The repo holds the instance config, a unit, or the binary, and
`apply` installs them. A commit that weakens the gate (`mode = "auto"`, a
new owner ID, no watch list) is approved by mistake.

*Defense.* pullgate cannot know what `apply` installs. It reads its config
once per process, so the running apply and its rollback use the gate of
the process that started them. The owner should keep the gate files out of
the repo, or list them in `watch`, so the question shows "⚠ Watched path
changed" for them. A `watch` pattern that can match no path (`"gate/"`,
`"gate/[a"`) would give no warning, so a new config with one is refused,
and in a config that is there already it is read as the folder that it
names, with a line in every question and a problem in doctor (DESIGN.md
section 5). On macOS and Windows a pattern matches in any letter case, as
the volumes there do. What is left on macOS: some letters have two forms
that are one name there (`é`, `й`, `が`), so a pattern should have only
`a-z`, `0-9` and `. _ -`. The listener's owner ID and chat ID are in a separate
file that `apply` should not touch.

Local doctor compares bootstrap-owned files and instance modes with the
baseline that bootstrap saves (DESIGN.md sections 17 and 18). It reports
drift from later config tools. The baseline is root-owned, mode 0600, and
holds file hashes and instance modes. Doctor never prints the hashes or
the compared values. Telegram's `/doctor` skips the comparison. A process
with root can change both the config and the baseline. `pullgate listener
accept` records a changed `listener.toml` (DESIGN.md section 17): it needs
root and a terminal, shows every channel, approver and passkey, and asks,
so that nobody accepts a planted approver without seeing it. This check is for
diagnosis and does not change run or apply decisions. The listener hash leaves
out the `[updates]` table, which the owner edits by hand, so a change of
`[updates] gh` or `listener_user` is not reported.

*The host check* (DESIGN.md section 32, T38). A commit cannot change,
weaken or turn off the host check, its timer, its run after a boot or its
heartbeat by itself: its table (`[host_check]`), its program and its two
heartbeat URL files are named only in root's `listener.toml`, never read
from a repo or an instance config, and its units come from the pullgate
binary (`pullgate units`, `/update`). But an approved apply runs as root
and can write any root file, so code cannot stop an approved commit that
changes `listener.toml`, the check program, a URL file or a unit. What the
code does: doctor checks the table and its files at each run (the program
is a gate file, each URL file is root's 0600 file with one https URL, the
timer is enabled, the last run is not older than 2 × `interval`); the
units are in doctor's unit check (a unit that differs from the binary's
copy is a note); and when the repo holds these files and `watch` lists
them, their change shows as a watched path in the question. The bootstrap
baseline leaves out `[host_check]`, as `[updates]`: the owner edits it by
hand, so a change of it is not reported as drift. A heartbeat that the
owner set up outside the host still alerts when an apply turns the check
or pullgate off: the pings stop.

*A rollback after such an apply.* If the new gate fails `health`, the
rollback runs the **old** apply on the old tree, with the commands of the
current process (the old gate). So a rollback puts the old gate files back
when `apply` installs them. If the new gate did break pullgate itself (for
example a bad binary that `apply` installed), the next run fails to start
and the owner sees the failed unit; the gate does not repair what `apply`
installed. Let `apply` not install pullgate: `/update` does that, with
every check of `install.sh` and a way back (T20).

*Left.* An approved commit can change everything. This is the price of
having the host manage itself.

*The better way.* A later version has the config instance for this
(DESIGN.md section 38, T44; switched off in this version): pullgate then
knows what changes, shows it key by key, refuses what one tap must not do, and
puts the old files back when doctor fails. An `apply` of another instance that
writes to `/etc/pullgate` is still as this threat says.

### T6. A rollback that fails

*Attack or accident.* `apply` fails, and running it again on the old tree
fails too. The host may be half changed. Or `apply` leaves a git on the
host that pullgate refuses (DESIGN.md section 6), and without git there is
no old tree to apply.

*Defense.* With `on_failure = "rollback"`, a failed rollback makes the
instance **broken** (DESIGN.md section 10) and reports it once, with the
reason. Nothing is applied until the owner taps Apply on a **fix
forward**: a newer commit on top of the failed one, asked with a strong
warning. The failed commit and the old commit are never asked again, and
no rollback is tried against the half state. In `auto` mode the owner is
asked too. Only a fix forward that passes `health`, or root with
`pullgate status NAME --resume`, ends it. It never ends by itself, and no
message from the channel ends it, so a stolen bot token or a compromised
listener (T2) cannot lift it: the most they can do is not deliver a tap.
A pause file still stops everything, also while broken. With `on_failure = "pause"` there is no
rollback: the failed SHA is held, and the owner can fix it forward. The
applied SHA does not change after a failure.

### T7. A force push or a rewritten branch

*Attack.* The branch is moved to a commit that does not descend from the
applied SHA, maybe to undo a fix or to hide history.

*Defense.* Forward only: the run refuses the tip, sends one notice, and marks
the SHA refused. Root checks it again at apply time. Only
`allow_older = true` in the host config allows it, and then the question
has a warning line.

### T8. An old commit offered again

*Attack.* The branch is set back to an older commit that was skipped,
failed, or was applied earlier (a downgrade).

*Defense.* An ancestor of the applied SHA is refused (T7). A SHA that was
skipped, failed its check, failed its apply, or whose question expired, is
not asked again unless `--ask-again` is used. The state keeps these marks.

### T9. A lost or stale approval

*Attack or accident.* A tap is lost; or a tap arrives late; or a tap is
replayed; or an old message is tapped.

*Defense.* A lost tap means no apply (fail closed); the question expires and
the SHA waits for a new commit or `--ask-again`. The listener forgets a code
after the first tap and after the question is closed, so a second tap, or a
tap on a closed or expired question, writes nothing. The listener also
keeps the last 200 update IDs it handled and ignores an update with one of
them, a tap or a `/check` alike. Root removes a question
from its state before it acts, so a replayed approval finds no question.
Root checks the time limit itself. `--ask-again` removes an open question
for the tip from root's state (its message may be lost), so a tap on it,
even one already written, finds no question; the new question has a new
code. A question lost in the outbox is not silent: the listener tells the
owner when it removes an outbox file that it cannot read, and names the
instance, but shows no part of the file. A tap on a superseded question that the
listener took before it handled the close still applies the old SHA
(rule 2); the forward-only check still holds then. When git or the state
fails after a tap and before the apply starts, nothing is applied; root
tells the owner, and the next run asks again with a new code (DESIGN.md
section 9). Only when the state cannot be saved at all (a full disk) does
root's file still hold the question with its old code, for the SHA that the
owner approved, until it expires.

### T10. A crash between apply and the state write

*Accident.* Power is lost while `apply` runs, or just after it, before the
state is written.

*Defense.* Root syncs `in_progress` to disk before it starts `apply`. On the
next start, `in_progress` means "unknown result": pullgate writes the pause
file, marks the SHA failed, and reports. It does not guess. The state is
written to a temporary file, synced, and renamed, so it is never half
written.

*An apply that ends with a reboot* (DESIGN.md section 10). `apply` exits
10 only after the change is staged for the next boot. Root then saves the
phase `boot` with the kernel's boot ID, synced, before it runs the reboot
command. A crash or power loss before that save leaves the phase `apply`:
the next start pauses, as above. A power loss after it is a reboot: the
boot ID is new, and health after the boot decides. If the boot ID cannot
be read, root does not save the phase `boot`, so the next start pauses.
A crash during health after the boot leaves the phase `boot`: health
runs again at the next start of `pullgate-boot@NAME.service`. See T33.

*The update of pullgate itself* (T20) has the same rule. Root syncs
`in_progress` before it touches the binary. The old binary gets a second
name (`.pullgate.prev`, a hard link in the same directory). `install.sh`
writes the new file under a temporary name, syncs it, and renames it over
`pullgate`; a rollback renames `.pullgate.prev` back. A rename in one
directory replaces the name in one step, so after a crash or a power loss
the host has the old binary or the new one, never none and never a part of
one. The next start of `pullgate update` sees `in_progress`, reports "the
update was cut off" with what `pullgate version` says, and does not guess.
A test stops the update at each step and checks this
(`TestCrashInTheSwap`).

### T11. A wrong clock

*Accident or attack.* The host clock jumps forward or back.

*Defense.* Time limits are checked by root with its own clock against times
it recorded itself: an approval counts only when `asked <= now < expires`.
A clock that goes back before `asked` denies. A clock that jumps forward
expires questions early: this denies too. The listener checks expiry with its
own clock as well. Timeouts of commands use the monotonic clock. The listener takes a
`/resume` only when the time that Telegram gave it is at most a minute away from
the clock of the host: with a wrong clock, nobody knows if a `/pause` is newer.

`settle` counts from the time root first saw the tip; a clock that goes
back before that time starts the wait again. A clock that is wrong and then
corrected forward can make the wait shorter, like `approval_ttl` above.
That only asks sooner; it never applies anything.

*Left.* A clock that is set far back while a question is open can keep that
question valid longer than `approval_ttl`. The code still works only once.

### T12. A replayed or forged inbox file

*Attack.* A local user, or the listener, puts files in the inbox.

*Defense.* Only the listener user can write the inbox. Root needs the
listener as the file owner, a regular file, at most 4 KiB, valid JSON
without unknown fields, a code that matches its state, and an approver of
the instance (DESIGN.md section 30). A refused decision writes nothing:
the question stays open. A bad file is
removed and logged. The path unit then has nothing left and stops.

*The check directory.* A check request has no code, so a code cannot
protect it. It needs none, because it cannot cause an apply: it only
starts the normal run, which asks (or, in `auto` mode, does what the timer
does). Only the listener user can write the directory. Root needs the
listener as owner, a regular file through `O_NOFOLLOW`, at most 32 KiB,
the name `request` and the command `check` with an approver of the
instance. Root removes every file in
the directory before it acts, and a bad file is not a request.
`pullgate apply` takes nothing from this directory. It only looks if a `/pause`
of an approver of the instance waits, and then it applies nothing; a name alone,
or a request that root refuses, does not stop it. A check request put in
the inbox is a bad approval. A run that finds only bad files removes them
and goes on as a normal run, without a reply, at most once a minute. The limit of T18 holds for
every valid request; the trigger limit of the path unit holds for every
file.

### T13. A hostile git server or network

*Attack.* A fake server, or a server that sends huge or broken data.

*Defense.* SSH with `StrictHostKeyChecking=yes` and a pinned known hosts file
from the host config; a read-only deploy key; no other protocols. ssh checks
the key for the host in the URL, not for its IP address (`CheckHostIP=no`). So
to revoke a key, name that host or `*` in the `@revoked` line. git has a
timeout and an output cap. The tree export has caps.

*Downloads of releases* (T17, T20). For `/update`, root also downloads
from GitHub, with the built-in `install.sh`: HTTPS only, also after a
redirect (`--proto '=https' --proto-redir '=https'`), TLS 1.2 or newer, a
size limit for each file (1 MiB, 64 MiB for a tarball), a time limit for
each download and 20 minutes for the whole script. A redirect may go to
another HTTPS host (GitHub serves its files from other hosts); the
SHA-256 and the attestation, not the host name, prove the file. The
script takes only the member `pullgate` out of the tarball, and only
after the attestation passed. GNU tar refuses members with `..` and
removes a leading `/`; a `pullgate` that is a link, a device or not a
regular file is refused. Root never runs anything else from the tarball.

### T14. Weak gate files

*Attack.* A local user can write the config, the deploy key, the known
hosts file, the program of a command, or a directory above one of them.

*Defense.* pullgate refuses to start then (DESIGN.md section 4).
`pullgate bootstrap` makes the same check of the two files for git of a
config that is there already, before it asks for the token (section 17). A local
repo URL must pass the same check as the clone, because root runs
`git-upload-pack` in it. The listener checks its own config and token file.
`pullgate doctor` runs the same checks on demand, and also reads back the
owners and modes of the state and the spool, so a weak file shows before
a run needs it (DESIGN.md section 18). Doctor runs as root and starts
itself as the listener user only to read one byte of its own test file
and of `listener.toml` (`_doctor-read` prints nothing of the file). As
the listener user it can read only what the listener can read.

### T15. Too many questions

*Attack.* Someone pushes many commits to tire the owner into tapping Apply.

*Defense.* At most one open question per instance; a newer tip replaces it.
`questions_per_day` caps the questions. A SHA is asked once, or once more
per `reask_after` after a Skip or an expiry; each of these counts against
`questions_per_day`. With `settle`, a tip is asked only when root has seen
it unchanged for that long, by root's own clock (not the commit date, which
the writer sets). So a writer who keeps moving the branch gets no question
at all, and the owner always has a question that stays the same while he
reads it.

*Check exit 3.* `check` runs as `check_user` on the commit's tree, so a
hostile commit can make it exit 3. That only marks the SHA `nothing`: no
question, no apply, and the applied SHA stays. It cannot apply anything,
and it is no worse than a check that fails. The next real commit is asked
with every commit since the last real apply, so nothing is hidden from the
owner. Root takes only the exit status; it reads nothing else from the
check.

*Left.* A writer can delay a question by pushing more often than `settle`.
That only delays; it never applies.

### T16. A bad release binary

*Attack.* The `pullgate` binary runs as root. Whoever can publish a release
ships code to root on every host that installs it.

*Defense.* A release is the merge of the release pull request on `main`
(docs/releasing.md); only the owner merges it. Only the release App can
create a `v*` tag, nobody can move one, releases are immutable, and only
runs on `main` can use the `release` environment, which holds the key of
the App. The build job is read-only and checks that the tag is the commit
of the run. Each tarball has a SHA-256 in `SHA256SUMS` and a build
provenance attestation tied to `release.yml` on `main`. Check both before
you install (docs/releasing.md, "Verify a download"), or let `install.sh`
check them (T17).

### T17. A bad install path

*Attack.* `install.sh` runs as root and puts a binary that root runs later.
An attacker tries to make it install a file that the release workflow did
not build, or an older build under a newer name. Or a local user changes a
file or a directory that the script uses while it runs. Or the
environment of root changes what `tar`, `curl` or `gh` do.

*What the script trusts.*

- **GitHub**: to serve the release files and the answer of its API over
  HTTPS, and to run the release workflow on its own runners.
- **The release workflow identity**: only
  `https://github.com/code6x/pullgate/.github/workflows/release.yml@refs/heads/main`,
  on a runner that GitHub hosts, may have built the tarball. Sigstore's
  public trusted root says whether the attestation is valid.
- **The gh**: a gh that the owner gives with `--gh`; else the host's
  `/usr/bin/gh`, when only root can change it (and the folders above it)
  and it is 2.93.0 or newer; else the pinned gh, gh 2.102.0, checked
  against a SHA-256 for each CPU that is written in the script, and kept
  in `/usr/local/lib/pullgate/gh/2.102.0/gh` after a good run (a new
  folder, renamed in one step; root's, 0755; the SHA-256 of the file in
  `gh.sha256`). A later run, and pullgate's recipe checks (T35), use the
  kept copy only when no other user can change it or a folder above it,
  it and its folder are not links, and its SHA-256 is the recorded one;
  else it is never run, and the script downloads and checks the pinned
  gh again and replaces it. The record finds a changed file; it adds no
  trust beyond the download check, since whoever can change the file as
  root can change the record too, and such a user owns the host already.
  The
  host's gh adds no new trust: root already trusts the package source
  that installed it, and recipe fetch already uses it. A `/usr/bin/gh`
  that another user owns or can change stops the script: the script
  never falls back to another gh then. A gh that is missing, too old, or
  prints no version gets the pinned gh. A host's gh may be older than the
  pin, but never older than `gh_min_version` (2.93.0): so an advisory
  about `gh attestation verify` must raise `gh_min_version`, not only move
  the pin (docs/releasing.md, "Move the pinned gh"). A host that had a
  bad `/usr/bin/gh` and updated with the pinned gh before now stops until
  the owner fixes the file or sets `[updates] gh`; `pullgate doctor` shows
  it. The output names the gh that checks.
  The pin is moved only by hand, in a reviewed pull request. A monthly
  workflow (`gh-pin.yml`) opens an issue when a newer gh is out, with its
  SHA-256s and the advisories of gh since the pinned version, so the pin
  does not get old unseen (docs/releasing.md, "Move the pinned gh"). The
  workflow can only write issues: it never changes `install.sh`.
- **The script itself**: the owner downloads it over HTTPS and reads it
  before running it.
- **The host**: root, and the programs in `/usr/sbin:/usr/bin:/sbin:/bin`.

*Defense.* (DESIGN.md section 16.) The script installs nothing unless every
check passes: exactly one line in `SHA256SUMS` for the tarball, and its
SHA-256 matches; `gh attestation verify` with the bundle of the release,
`--repo code6x/pullgate`, the identity above and
`--deny-self-hosted-runners`; the new binary prints `pullgate X.Y.Z` of the
version asked for. The attestation proves which workflow built a file, not
its version, so the version check stops an older build under a newer name.
The new binary runs only after the attestation passed. Every download has
a size limit, uses HTTPS only with TLS 1.2 or newer, and reads no
`.curlrc`. The script removes a list of variables that change `tar`,
`gzip`, `curl`, OpenSSL, gh, name lookups, libc and the dynamic loader, sets
`LC_ALL=C`, and as root uses a fixed `PATH`. It also removes the token
variables (`GH_TOKEN`, `GITHUB_TOKEN` and the others for gh) after it read
`GITHUB_TOKEN` into a variable that is not exported. pullgate and gh run with a time
limit (`timeout`), and curl has its own. It writes the new file to the disk before the rename. gh runs with no token and an empty config. Only root may
change the bin directory, the old binary, `TMPDIR`, the new temporary
directory and the `--gh` file, and each directory above them. A directory
above them that others can write is accepted only with the sticky bit, as
`/tmp` has. The old
binary must be a regular file, never a link. The new file replaces the old
one by a rename in the same directory, as the last step.

*What is left.* Whoever controls the release workflow on `main` (T16), or
GitHub itself, can ship a binary that passes. The script cannot check
itself: a changed copy of `install.sh` can do anything, so read it before
you run it. The list of removed variables is a block list: a variable that
is not on it, or one that acts before the first line runs (such as
`SHELLOPTS` when `sh` is bash), still reaches the programs. Who controls
root's environment controls root already; to be sure, start the script
with `env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin sh install.sh`. The proxy
variables stay on purpose: TLS and the attestation protect what comes
through a proxy. `verify-release` gives them to gh, and nothing else of
its environment; a proxy can stop the check, and then nothing is
installed. `pullgate update` refuses a value that is not a plain proxy
URL, or that curl would refuse and print, or skip: it never goes out with
no proxy, and it tells the owner which variable is wrong and never its
value. When a proxy refuses, the error has
only its status, never its text. What is left: a proxy whose answer Go
cannot read can put text into the journal, also the login, which it knows
already. The old binary runs once, as root, to print its version; only
root can change it, so this gives nothing new to an attacker. The script
restarts nothing.

*The optional token* (`GITHUB_TOKEN`, issue #127). It only lifts the rate
limit of the GitHub API; the release, `SHA256SUMS`, the attestation and
the version are checked as without it. The risk is that it leaks.
Defense: it goes only to a URL that starts with `https://api.github.com/`,
never to a release file or to the download of gh, and never on a
command line (`ps` shows that to every user): curl reads it from a config
on its standard input, and `printf`, a builtin of `sh` (the script checks
it), writes it there. curl 7.83.0 and newer never send a header of a
config to another host or port after a redirect (the script refuses an
older curl), and
`--proto-redir '=https'` keeps a redirect on HTTPS. Through a proxy, the
header is inside the TLS connection to `api.github.com`. The script never
prints it, and refuses a value with a character that a GitHub token does
not have, so it cannot add a line to the config of curl: it takes only
`A-Z`, `a-z`, `0-9`, `_`, `.` and `-` (at most 2048), with no `"`, `\`,
space, tab, new line or `#`, so the value cannot end the quoted string,
start an escape or add an option. `.` and `-` mean nothing inside it. No program of
the script gets it in its environment: not gh, not the new pullgate.
What is left: a user who can read the environment of root's process (root
itself) can read it, as before the script ran. Give it a token with no
permissions it does not need; for a public repository a token with no
scopes is enough. In CI the workflows give `install.sh` the job's own
read-only token on the standard input of `sudo env -i PATH=...`, so the
script gets only `PATH` and `GITHUB_TOKEN`, and the token is never on a
command line. (sudo's own `env_reset` is not enough: the runner's sudo
keeps many variables of the job.) A sudo with `log_input` would write the
standard input, so the token, to its I/O log; the runner does not set it.

### T18. Many check requests

*Attack.* The owner, by mistake, or a taken-over listener sends many
`/check` requests, so the host fetches all the time and loads the git
server.

*Defense.* Root allows at most one run per minute from the check directory.
It keeps the time in its own state, not in the listener. A run that finds a
request inside that minute removes it, does not fetch, and sends at most one
reply per minute. A clock that goes back by less than a minute does not
pass the limit. Many `/check` messages before root reads them are one
file (a fixed name). The path unit starts the same run unit as the timer,
and systemd never starts it twice at once; the lock keeps a run and an
apply apart. A run that sees a request while the lock is held waits for
it, instead of starting again and again. The listener writes at most 5
request files per instance in a minute, 3 of them from one sender, and 4
new `/pause` files, so a
burst of commands from the approvers does not reach the trigger limit of
the path unit, and one approver cannot use up the minute of the others.

*Left.* One fetch per minute, and one reply per minute. A taken-over
listener can write requests fast enough to hit the trigger limit of the
path unit; systemd then stops the path unit, and `/check` does nothing
until the owner resets it (DESIGN.md section 8). The run unit has no start
limit, so the timer goes on. This denies; it never approves. A clock jump back of more than
a minute allows one more run.

### T18b. `/status`, `/pause`, `/resume`, `/ask_again`, `/doctor`, `/host` from a stolen token or the listener

*Attack.* Someone with the bot token, or a compromised listener, sends
`/status` or `/pause`, or writes the request files directly.

*Defense and what is left.* The request files hold only their kind and
the approver who sent it; root checks that approver against the
instance's `approvers`, reads its own state and acts. A listener can name
any approver of its channel, so the instance subset limits a stolen
approver account, not a compromised listener. So the most they can do:

- **See a status**: the mode, the SHAs, the open question, the pause and
  broken reasons. With the token they can read the questions anyway, which
  show more. The status holds no key or token. It shows the error texts
  that were sent in notices already (the broken reason), and nothing new.
  Root answers at most once a minute, and a `/status` never skips the
  normal run, so a stream of them cannot stop the fetches.
- **Pause an instance.** This only stops work: it never applies or
  approves anything. A thief can deny work in other ways already (not
  deliver a tap). Root never changes the text of a pause file that is there (it
  makes the file with a hard link, which fails if the name exists, and a second
  `/pause` only gives it a new time), so a
  `/pause` cannot replace the reason of a safety pause, and a later
  limited `/resume` (code6x/pullgate#33) cannot use it to lift one.
- **Commands of other approvers.** Any approver of an instance may send
  its commands, not only one with `update = true`: `/check`, `/status`,
  `/pause`, `/resume` (which lifts a `/pause` that another approver
  sent), `/ask_again`, `/doctor` and the drift button. An approver
  outside the instance's `approvers` cannot; and the listener limits
  each sender on its own, so such an approver cannot hold back the
  requests of the others either. Root believes the listener about who
  sent a command, as for a decision (T1).

  *Left.* The listener does not know the subsets, so approvers outside
  an instance's subset count toward its limits too. With more than one
  channel this is still so: the serve data holds the approvers of the
  channel, not of each instance (DESIGN.md section 30, the sixth step). Two of them can keep
  its 5 request writes of a minute in use (at most 3 each), so the other commands
  for it get "not sent" for as long as they go on. Two of them can do the
  same to `/pause` (4 new files a minute, at most 3 of one sender). One of them
  can also send a refused `/check` each minute: root then fetches (as
  the timer would) and drops an approved `/check` in the same minute with
  "a check ran less than a minute ago". Root still refuses all of theirs.
  The owner can always pause as root (`pullgate status NAME --pause`). And when root
  takes a request file while the listener adds an approver to it, the
  approvers that root took can go into the new file once more: their
  command runs a second time, a second later. That is harmless for every
  command but `/resume`: run twice, it could lift a `/pause` that came in
  between. So the new file keeps the time of the first `/resume`, and root acts on
  none that is older than the pause (DESIGN.md section 9). The listener user can
  give its file any time. That is no new power: a compromised listener can send a
  `/resume` at any moment.

*`/doctor`* (code6x/pullgate#50). A token holder or a compromised
listener can make root run the checks of `pullgate doctor` that need no
secret, at most once a minute per instance, and read the answer. What
they learn: the version of pullgate; which pullgate units are installed,
changed, enabled and active; whether the configs are valid; the owners
and modes of pullgate's own directories; whether the listener can read
the outbox; and the user names of `check_user` and the listener. They do
not learn the token (root does not read it for `/doctor`), the deploy key
or the git address (no `git ls-remote` runs), an IP address, the host
name, or a path outside pullgate's own files: `doctor.Redact` replaces
them, and a test with a known fake value of each checks it. The request
file holds only its kind, so the listener cannot choose what root checks
or where. This is acceptable: the facts are about the setup of pullgate
and show what to fix, the token already shows the instance names and the
questions, and a wrong setup is something the owner wants to see. The
checks only read, but for the test file in the outbox that doctor writes
and removes; the once-a-minute limit keeps a stream of `/doctor` from
loading the host, and a `/doctor` never skips the normal run.

*`/host`* (code6x/pullgate#168). A token holder or a compromised listener
can make root send the last result of the host check, at most once a
minute, and read it: the result and its time, what started it (also the
name of the instance of an apply), the first lines of the check, the
interval, and whether the last heartbeat ping was sent. The notices show
most of it already. It holds no heartbeat URL (a test checks it): root
does not read the URL files for it. The request file holds only the fixed
command and who sent it, so nobody can choose what root reads, run the
check, or change its record. Any approver of the first channel may send
it, not only one of every instance: the notices of the host check go to
all of them too.

*`/pause`, `/resume` and `/ask_again` without a name*
(code6x/pullgate#296). When the listener serves exactly one instance, these
mean that instance, so one tap on its menu pauses, resumes or asks again.
This is no new power: it counts only as a command of an approver, with the
same checks of the sender, the chat and the edit, and the same limits. The
request file is the same as with the name, and root's checks do not change.
A token holder or a compromised listener could name the instance already.
With two or more instances nothing is guessed, and a wrong name is never
replaced.

*Left.* An approver can tap a menu entry by mistake; the answer names the
instance. `/resume` is next to `/pause` in the menu, and in `auto` mode the
run that lifts the pause can apply a waiting commit with no further tap. A
`/pause` sent right after it is not dropped, also within the same minute and
from another channel (up to the limit of new `/pause` files), and it wins over
each older `/resume`, also one that root reads later (DESIGN.md section 9; not
always when the clock of the host is wrong or was set back in between, or when the
listener of another channel was off and got the older `/resume` less than a minute
late: else it is not written). In a group with
several pullgate bots, a command without a bot's name can reach more than
one of them, or only another one than the approver means (Telegram's privacy
mode gives it to the bot that wrote last). Each host with one instance then
acts on it: a `/resume` can lift a `/pause` there, and a `/pause` can stop
the wrong host while the meant one goes on. The answer names the instance,
not the host, so two instances with the same name look alike. Telegram puts the bot's name into a command from the menu. Type
the name too (README, "In a group"). A host with one instance already acts
on `/check` and `/reboot` without a name in the same way.

*`/resume` and `/ask_again`* (code6x/pullgate#33) can undo a stop, so
they are limited. `/resume` lifts only a pause whose file is exactly what
`/pause` writes (root's regular file, one link, one line in that form):
the only pause a thief could set anyway. So if the owner suspects the
token or the listener, the owner pauses as root (`pullgate status NAME
--pause`): a token holder can lift a `/pause`. `/resume` moves the file
aside and checks that it is the file it checked, so a pause that root
writes at the same moment is put back and stays. A pause that pullgate set after a
cut-off apply, or that root set, stays, and so does the broken state
(T6). `/ask_again` clears only an expired mark or an open question; it
never re-asks a commit that the owner skipped or that failed, was held or
was refused, so a thief cannot re-ask a skipped commit and hope for a
wrong tap. A new question still needs the owner's tap, and counts in
`questions_per_day`.

Apart from that, they cannot approve or change the state: the state directory is
root's (0700), and any other file in the check directory is removed and
does nothing (a test).

*The command menu* (code6x/pullgate#69). The listener sets the menu of
the owner's chat only, with fixed names and texts from its command table;
the menu holds no instance name, path or other fact of the host. A token
holder can change the menu too, but a menu entry only fills in a command
text: the owner still sees what is sent, and a command does only what the
listener allows for it. A failed menu call is logged and never stops the
listener, so a refused menu cannot be used to stop the questions.

*The bot's name in a command* (code6x/pullgate#261). In a group, a command
from the menu comes as `/check@my_pullgate_bot`, and a group can have
several bots, also the pullgate bots of two hosts. A `/pause` or
`/reboot` for one host must not work on the other. So the listener takes
only its own name off a command. It gets the name from Telegram (`getMe`),
never from the message. A command with any other name does nothing. While
the name is not known, a command with a name writes no request. The
listener takes the name off before all checks, and changes none of them:
the approver, the chat, no edit, the exact text. So `/pause@NAME` with its
own name pauses the only instance of a host (above), and with another name it
does nothing. A failed `getMe` never stops the listener, and
each try ends after 10 seconds, at most one try a minute, so it cannot be
used to stop the taps.

### T19. What the bot tells

*Attack or accident.* Someone sends the bot messages to learn what it runs,
or the owner's client sends many messages.

*Defense.* Only an `[[approver]]` of the channel, in the owner's chat,
gets an answer: `/help`, the usage text of `/check`, or "Not a command". Others get nothing, so the bot
does not tell strangers that it exists. A command with the name of another
bot gets nothing either, also from an approver, once the listener knows its
own name (before that, an approver gets the usage text or "Not a
command"). The `/help` text is fixed: the
commands, the instance names and the `pullgate status` commands. It holds
no secret, no path and nothing about the host beyond the instance names,
which every question shows too (with the `host` value). It never repeats the text of a message.
The `/help` reply and the "Not a command" reply are each sent at most
once per minute. The message of `/add` and `/reboot` that nothing was done,
because the lock of the updates stayed busy, is a fixed text (a reply to a replace also names
its instance) with no path, no file name and not the exact reason. Root sends it at
most once for each question, and for requests at most once until a start gets
the lock. So a service that starts again and again does not fill the chat, and
somebody who controls the listener user gets at most two from `/add` and two from
`/reboot` while the lock stays busy: one for the open question and one for the
requests
(`TestAddTellsABusyLockOnce`, `TestRebootTellsABusyLockOnce`).

*Many or long messages from a stranger.* Anyone can write to a Telegram
bot. These messages get no answer, change nothing and approve nothing.
They also cannot stop the taps and commands: `getUpdates` asks for at most
20 updates, so the largest answer stays far below the 4 MiB that the
client reads, and an answer that is still too long is asked again for one
update alone. So the listener handles every update and moves on. One
update alone that is longer than 4 MiB would hold it up: it never skips an
update that it did not read. A message of Telegram is far smaller, and the
journal would name the error.

*Left.* Someone with the bot token can read the help, as they can read
every question. Telegram gives the updates in order, so a tap or a
`/pause` that comes after a very large number of messages waits until the
listener has read them. `pullgate status NAME --pause` on the host does
not wait. A stranger who sends wrong codes while a pairing runs can make
that pairing stop (T21); then nothing is written.

### T20. The update of pullgate itself (`/update`)

The update replaces the program that is the gate. A wrong or bad binary
removes the gate on that host. So it has the same rules as a commit, and
more checks.

*Attack: a bad binary.* An attacker serves a tarball that the release
workflow did not build, or an older build under a newer name.
*Defense.* Root runs the copy of `install.sh` that is built into the
running binary, so the code that checks is the code that was checked and
installed before. **Before the question is sent** it checks the SHA-256
from `SHA256SUMS`, and the installed pullgate checks the attestation
(`install.sh --verify-with-installed`, which runs `pullgate
verify-release`: verify-gh with the release bundle, the release workflow
identity, the stable ID of the repository, and the signed name and
SHA-256 of the file). So the old version checks the new one; the new
binary never checks itself. No code of the release runs before the
tap: `--check-only` does not run the new binary. The files come through
the release source source-github (T37), into a new folder of root;
`install.sh --from-dir` copies them and checks them as it checks a
download, so a source cannot skip a check. On Apply it gets the
files again and does every check of T17 again, and also runs the new
binary's `pullgate version` and `pullgate check-configs`. On Apply, the tarball must also have the SHA-256 that the
question showed (`--sha256`), so Apply installs only that file (rule 2). The
attestation check is required. There is no setting that skips it.
`[updates] gh` names the gh that checks, as `install.sh --gh` does; it must
be gh 2.93.0 or newer and only root may change it. Without it, `install.sh`
picks the host's gh, or the kept pinned gh (downloaded once when there is
no good kept copy) on a host without one, by the rule of T17, and
`pullgate doctor` shows which one. A release that fails a
check gets a warning notice, never a question, and never the "/update" hint
or the button "Update…".

*Attack: a change of the release rules.* The rules that check the next
release are built into the running binary as a list of rule sets
(DESIGN.md section 15, "New release rules"). A release, its bundle or a
commit cannot add a set. A bridge release, built and checked under the
old rules, carries the old and the new set; so the move to new rules
always passes through one release that the old rules checked. Whoever
can sign under the old rules can ship a bridge with any new set, but
that is the same power they have over any release (T16). A host older
than the bridge refuses a release under the new rules and installs
nothing.

CI checks the published starting release with its own installer and
real attestation verification. The update to the unsigned build under
test uses fake download and attestation tools on the throwaway runner
(DESIGN.md section 14).

*Attack: a stolen bot token.* The thief can send `/update` as a message,
but only an approver with `update = true`, in the owner's chat, counts
(rule 4), and a message holds nothing: the listener writes only the
command `update` and the approver's ID, and root checks that approver
again. A
forged request only makes root look for a release and ask. The thief
cannot tap as the owner (T1). This holds for the button "Update…" on the
notice of a new release too: a tap counts only from an approver with
`update = true`, on the notice as the listener sent it, once. When the thief
edits the notice or sends a copy of it, a tap on it writes nothing. Root
takes the version and the SHA-256 from its own state, never from the
approval.

*Attack: a compromised listener.* It can write requests and approvals in
`/var/spool/pullgate/_update/`, as for an instance (T2, T12). An approval
counts only with the code of the open question, within 12 hours, once. It
cannot name a version or a file. The button "Update…" is no way around the
limit of `/update`: it writes the same request, and root acts on one per
minute.

*Attack: a published release that is bad* (T16 failed). Forward only:
root never installs the same or an older version from the channel (its own
check, and `install.sh --forward-only`). The owner taps Apply after reading
the release notes. The notes in the question and the notice come only
from `CHANGELOG.md` in the tarball, read after the SHA-256 and the
attestation passed, and HTML-escaped; the release body on GitHub is never
shown. So whoever can only edit the release page cannot put text into the
question. The "Security release" flag comes from that signed text too,
never from the release body: an edited body can neither make a release
look urgent nor hide that it is. Without notes, a release is not a
security release. A release is never installed without a tap on Apply: the
daily notice only says "send /update", and its button "Update…" only asks
for the question. The owner can install a pinned version by
hand with `install.sh --version X.Y.Z`.

*Accident: the new version refuses a config of the host.* Its instance
would stop, and with a bad `listener.toml` also the way to fix it from
Telegram. So on Apply, after the checks of the SHA-256 and the
attestation, the new binary reads the configs first (`pullgate
check-configs`, DESIGN.md section 15). Only the answer `ok` goes on; a
refusal, an error, a timeout or another answer installs nothing. The report
shows the error, which can hold a key or a value of the config; a config
holds no secret, only the paths of files with one. The command gives the
new binary no new power: it runs as root after the tap anyway. An update
from a version without the check is not checked.

*Accident: the new binary does not start.* Root keeps the old binary as
`.pullgate.prev` until the new one works: it runs `pullgate version`, gets
the units of the new binary (`pullgate units`), installs the ones that
changed, reloads systemd, restarts the units, restarts the listener last,
and checks that the listener is still active 5 seconds later. When a step
fails, it puts the old binary and the old unit files back, reloads,
restarts the listener, and reports. The new listener sends the report of
a good update, so the report also shows that it runs.

*The units.* Root writes only files named `pullgate-*.service`, `.timer`
or `.path` in `/etc/systemd/system`, at most 32 of 64 KiB, that the new
(attested) binary carries. A unit that is a link (for example masked) is
left alone. Drop-ins are never changed: they are listed in the report, so
the owner sees a workaround that a release made unneeded. A unit that the
owner disabled stays disabled; only a unit that is new in this version is
enabled.

*Accident: a bootstrap and an update at the same time.* Both write the
units, and bootstrap writes `listener.toml`. Every bootstrap takes
`_update/lock`, the lock of the update, around those writes (DESIGN.md
section 17), and waits at most 15 minutes for it each time. So the update never
finds a half-written unit, and two `--add` never lose an instance from
`listener.toml` (`TestAddWaitsForTheUpdateLock`,
`TestTwoAddsAtTheSameTimeKeepBothInstances`). Bootstrap writes no unit
that differs when the program that runs is not `/usr/local/bin/pullgate`,
the program the units start: else an older or a test build could put its
units under the installed version (`TestUnitsOnlyFromTheInstalledBinary`).

*Name space.* The updates use `/var/lib/pullgate/_update/` and
`/var/spool/pullgate/_update/`. An instance name matches
`[a-z0-9][a-z0-9-]{0,31}`, so no instance can be named `_update`, and an
instance named `pullgate` has its own directories (`TestUpdateQuestionsAreTheirOwn`).

*Left.* Whoever controls the release workflow on `main`, or GitHub, can
ship a binary that passes (T16); the owner's tap is the last check. A
build from the source (`pullgate dev`) does not update itself.

### T21. Setup: a planted owner ID, the token entry, the pairing code

*Attack.* The person who sets up a host pastes a script that someone else
wrote. The script writes its own `owner_id` into `listener.toml`, and so
gets the bot and every Apply. Or the token leaks: into the shell history,
a process list, a log, or the environment of a child program. Or someone
else sends the pairing code first, or guesses it.

*Defense.* `pullgate bootstrap` (DESIGN.md section 17):

- The IDs come only from the Telegram message that carries the one-time
  code. No flag, config key or variable sets them; a planted
  `listener.toml` is replaced at the pairing. Bootstrap writes them as
  the `[[approver]]` `owner` (with `update = true`) and the `chat_id` of
  the `[[channel]]` (DESIGN.md section 30). A recipe template cannot set
  `approvers`, `approval_level` or the channels of an instance, and a
  rewrite from a recipe keeps those that the owner set. Bootstrap writes
  only the first channel; the owner adds another `[[channel]]`, its user
  and its secret by hand, as root. Bootstrap refuses unknown
  options, such as `--owner-id`. `--api-url` takes only the real Bot API
  or a test server on `127.0.0.1`: a pasted script cannot send the
  pairing through a server that changes the sender ID. The listener's
  `api_url` is parsed the same way, so `http://127.0.0.1:80@host` is
  refused.
- The code is 8 random digits, valid for 10 minutes, printed only on the
  console of the host. 5 wrong codes stop the pairing, so a guess works
  with a chance of 5 in 100 million. The right code counts only from a
  private chat with a person; from a group it stops the pairing, because
  others saw it. A wrong code, a group or a timeout writes nothing.
- The token is read with `systemd-ask-password` on the terminal of
  bootstrap, whose echo bootstrap turns off (no history, no argument), or
  from stdin. Without a terminal and without `--token-stdin`, bootstrap
  stops: the question never goes to a password agent of another session.
  The token is checked with `getMe`, stored with mode 0600, and never
  printed. Programs that bootstrap starts get only `PATH` and `LC_ALL`.
- The deploy key is made on the host; only the public key is printed, and
  only from a regular `.pub` file that holds one public key line. A new
  one also goes to the owner's chat, so that a phone can copy it. For
  this, `bootstrap --add` reads the bot token as root, with the checks of
  `pullgate doctor --telegram` (T36). The message names the repo:
  `OWNER/REPO`, or the git host and the path, never the user of the URL.
  Telegram and every member of the chat can see it.
  The host key of `github.com` comes from the binary, with its fingerprint
  shown; another git host needs a file that the owner checked.
- The setup is part of bootstrap, so nothing is pasted for it: the users
  are made with fixed `useradd` options and checked names, and a
  `check_user` that is the listener user is refused before anything is
  written (T2). So is, for every way to add an instance (`bootstrap
  --add`, the apply of a manager, `/add`), a check user that is the user
  of a channel: with a channel `check-x`, the name `x` is refused. A check
  runs code of a commit before the tap, and could write the decisions of
  that channel. The units come from the binary itself. The directories
  get the owner and the mode that doctor checks, and are read back. No
  unit is enabled unless `pullgate doctor` finds no problem.

*Left.* Someone who sees the console of the host during the pairing can
send the code first. Check the chat: bootstrap sends "paired" to the chat
that won. A pasted script can still do anything else as root; bootstrap
only takes away the quiet way to plant the owner ID. Someone who has the
bot token can send a message that looks like the one with the deploy key,
but with their own key: the owner would then give them read access to the
repo. So the message says to compare the key with the terminal of the
host. If the failed run
leaves an old `listener.toml`, bootstrap says that it did not write it.

### T22. A hostile or swapped recipe

*Attack.* Someone gives the owner a recipe URL of another project, or
changes a release file, a redirect, or the download on the way, so that
root unpacks scripts that it later runs. Or the tarball holds a link, a
`..` path or a setuid file, to write or keep a file outside the recipe
folder. Or a local user changes an unpacked recipe before root uses it.

*Defense.* Only a GitHub release URL is taken (a test server only on
`127.0.0.1`, with a warning). The tarball must match the one line of
`SHA256SUMS`, and `gh attestation verify` must prove that the release
workflow of that same repo, on `main`, on a GitHub-hosted runner, built a
file of that name and SHA-256. No flag skips a check; gh is a file of root
and has no token. Before it writes anything, pullgate prints the repo,
the tag, the SHA-256 and the signer, so the owner sees whose code it is.
The manifest must name the version of the tag, so a signed tarball of
an older release, put into a newer release, is refused.
The unpack takes only plain files and folders with clean names, refuses
special bits, and has size limits; it goes through a temporary folder, so
a failure leaves nothing. The folders are root's and are checked as rule 6
says; a folder that is there already must match its record.

*Left.* A recipe is code that will run as root (its `apply`, its `setup`).
The checks prove where it comes from, not that it is good: trust the
project as you would trust its install script. A project whose release
workflow is taken over can sign a hostile recipe.

*The recipes that pullgate ships* (DESIGN.md section 24) are signed by
pullgate's own release workflow, as its binaries are, and T22 applies to
them in full: trust them as you trust pullgate. Their host settings
(`/etc/pullgate-recipes/NAME/settings.toml`) are host config: a commit
cannot change them (rule 1). Each script checks that the file and its
folders are root's and that no one else can write them, and parses it
as data, never as code.

### T23. Code and config from a recipe, set up as root (`bootstrap --recipe`)

*Attack.* A recipe (T22) tries to get more than its scripts: its config
template sets `mode = "auto"` so commits apply with no tap, names a deploy
key or host keys of its choice, makes the checks run as root or as the
listener user, or points the repo at another one. Or a value that the
owner gives (the repo URL, the branch, the host name) holds a quote or a
newline, to add a key to the config. Or a host that is paired is paired
again with `--add`, to swap the owner ID.

*Defense.* The template is checked before anything is written: inside the
fetch, before the recipe folder is renamed into place. It may use only
the fixed placeholders `@NAME@`, `@HOST@`, `@REPO_URL@`, `@BRANCH@` and
`@RECIPE_DIR@`; another one is refused. A value with a quote, a backslash,
a newline or another control character is refused. A template that sets
`mode`, `[repo] deploy_key`, `[repo] known_hosts`, `[repo] dir`,
`[commands] check_user`, `[listener]` or `[instances]` (T26), or sets `[repo] url` or `branch` to other
values than the owner gave, is refused. A key that is not in lower case
is refused too, in a template and in every config: the TOML decoder
matches keys without case, so `Mode = "auto"` would set the mode past a
check that looks for `mode`. pullgate writes `mode = "ask"`,
the repo, the key, the host keys and the check user itself, and the
result must pass the checks of any instance config. A config that is
there already is kept (its diff is shown); `--replace-config` replaces
it with a backup, and keeps its repo, key, host keys and check user.
`--add` takes no token and does no pairing: it keeps every key of
`listener.toml`, which must pass the listener's checks, and only adds
instance names. The recipe's `setup` runs as root with only `PATH`,
`LC_ALL`, `PULLGATE_INSTANCE` and `PULLGATE_RECIPE_DIR`: never the token.
A failed `setup` writes no config and enables no unit.

*Accident: a bootstrap and a recipe update of one instance at the same time.*
Without a lock, the setup of an older version could run as root over the files
of the newer one. Both hold the recipe lock of the instance (DESIGN.md section
17) from their compare to their last write, and bootstrap looks at the record
again under it, before the setup (`TestUpdateWaitsForTheSetupOfABootstrap`,
`TestNoOldSetupAfterAnUpdate`, `TestTwoUpdatesAtTheSameTime`). Only root can
write its folder; a folder that others can write is refused.

An update (`recipe update`, `recipe use`) goes forward only, so an
attacker cannot bring back an older signed version with a known bug;
`update` has every check of the first install, and `use` takes only a
root folder that matches its own record of the unpack, with the same
template checks. Both keep the repo, folder (`[repo] dir`), key, host
keys, check user, mode and `[github]` block of `NAME.toml`, `on_failure =
"pause"`, `refuse_symlinks = true`, and the limits that the template does
not set (DESIGN.md section 20 step 3), and only for a recipe of the same `OWNER/REPO` as the
record. A rollback does not undo a `recipe use` (forward only).
For an instance that a manager added through another release source
(its record has `source` and `base`, no URL), both take the source, the
base, the project and the file name from root's own record; the command
gives only the version. The source must pass `source.CheckCatalog`
before it runs as root, for `use` too, and `use` takes only a folder
whose record of the unpack names the same source, base and file. A
commit cannot change any of them: the manager wrote the record as root,
from root's allow entry. Later edits of the allow entry do not change
the record; to move the instance to another source, set it up again.

*Left.* The recipe's `apply`, `check`, `health` and `setup` are its own
code, and `setup` runs as root once, at the setup. A template may still
pick the programs, the limits (for example `allow_older`) and the watch
list. An update names an `allow_older = true` that is new, and each limit
of the owner that is lost, in its output. Read the template, or the config it writes, as you would read an
install script.

### T24. The GitHub token and the deployment reports (`sink-github`)

With the sink `code6x.pullgate/sink-github` (DESIGN.md section 22), a
plugin holds a GitHub token and calls the GitHub API. For the posts, root
holds no GitHub code and no token: it only queues the events (T33). The
promotion rule (T34) is the plugin's too: with `[promotion]`, `pullgate
run` calls the operation `promotion` of the sink, which makes GETs as the
sink's user with the sink's token. Root never reads the token.

*What a deployment shows.* The description of an apply names the
approver who tapped (DESIGN.md section 22): the `name` of the
`[[approver]]`, a label that the owner chose, never the person's ID in
a channel, and only in the form of an approver name. Everyone who can
read the repo's deployments reads it; for a public repo, everyone. The
README says to choose names that may be shown.

*The summary of an apply* is on GitHub only when the owner sets `summary =
true` for the sink. Then the last status of an apply has the counts and
the names of the failed steps: names that the recipe wrote for its
readers, checked by root (T3, "The summary file of `apply`") and by the
plugin again. They are text of the repo or of the recipe, not of the host's
output, but root cannot know what a recipe puts there: a recipe that
writes a secret as a name shows it. The names can also say how the host
is set up, so on a public repo leave it off, unless the names may be
shown. `@`, `#` and `://` become `_`, so a name has no `@NAME`, no `#NUMBER`
and no full link. Turning it off also takes the summary out of the events
that still wait. The text is also in the `deployment_status` event: a workflow that puts the
description in a shell script would run it (one more reason for no
deployment workflows, below).

*What the token can do.* It should be a fine-grained token for one repo
with only Deployments: read and write (GitHub adds Metadata: read). It
cannot push code, change settings or read secrets. But each new deployment
and each status sends a `deployment` or `deployment_status` event. These
events start GitHub Actions workflows with `on: deployment` or
`on: deployment_status`, which run the workflow file **of the deployed
commit**, with the repo's secrets; they also reach webhooks and apps.
Someone with the token can create deployments for any commit of the repo,
and so start those workflows for any commit; every apply starts them too.
**Advice:** no deployment workflows and no deployment webhooks on the
config repo. On a public repo, everyone can also see when each apply
happened, failed, became broken or was cut off, and the environment name
(so it must not name a host there).

*What stops misuse.* The token file belongs to the sink's user
(`pullgate-sink`, mode 0600); that user is not the listener user and not a
check user of any instance of the host (T32), so a check that is taken
over cannot read it. The token never goes to root's state, the events,
the listener, the spool, Telegram, a log line, an error, `pullgate
status`, or the environment of `check`, `summary`, `apply` and `health`
(tests use a known fake token and look for it everywhere). A recipe
template cannot set `[github]` or `[[sink]]`. Every description is fixed
text, but for the name of the approver and the summary (above). The client takes no proxy, no redirect and no TLS older than 1.2,
reads at most 64 KiB of an answer and only the deployment id from it, and
never logs or shows GitHub's answer text. The remote id that the delivery
keeps holds no secret: the deployment id, a hash of the API url, the repo
and the environment, and the last state. An id of other settings is
rejected, so it is never sent to another server.

*The old `[github]` block.* Until 2027-06-30 it still works, as the sink
`github` of sink-github, run by `pullgate deliver` **as root**, because
its token file is owned by root. This is the trust of the old code, where
root itself called GitHub, and not more: the plugin is the pullgate binary
itself, pinned to the SHA-256 of the running binary (T32); it reads the
token only after the checks of a root secret (root, 0600, not a link, in
folders only root can write); and it reads nothing of the commit. A
`plugins.toml` entry for sink-github keeps its own user. An instance with
`[github]` may have no other `[[sink]]` of sink-github, so a new sink of
it never runs as root. `pullgate doctor`
names the old block and prints the `[[sink]]` that moves the token to
`pullgate-sink`, also for an instance with `[promotion]`: the promotion
rule (T34) asks the same sink, so it moves with it.

*GitHub cannot change a deploy.* An event is a report in a root-only
queue, delivered outside the instance lock (T33). GitHub down, slow, or
answering with any error never changes the apply, the health check, the
rollback, the state or the messages, and adds no time to an apply. A bad
token file no longer stops the instance: it is a retry, and a line in
`pullgate status`. A refused token gives one notice a day: the plugin
answers an alert, which root cleans, puts in `<code>` and sends at most
once a day. With `[promotion]` (T34) this is no longer all: GitHub's
answers decide when a commit is asked, and a GitHub problem or a bad
token file makes the tip wait. They can never make pullgate ask or apply
a commit that it would not ask or apply without the block.

*Left.* Someone who steals the token can start deployment workflows and
write false deployment statuses, so the Deployments page can lie; it is a
report, never a source of truth for an apply. With `[promotion]`, a false
`success` can make a commit asked sooner, and a false `failure` can hold
promotion back (T34). A fine-grained token is for a repo, not for an
environment: the token of **any** host that posts to the repo can post
statuses in any environment of it. Give the token an expiry
date, and make a new one when it is refused. A hostile sink plugin can
send a false alert, at most once a day; it is cleaned, marked with the
sink's name, and never a button.

### T25. Instances that share one repo and one key (`[repo] dir`)

*Attack.* Several instances of a host follow one repo, each with its own
folder (`[repo] dir`), and share one deploy key. A writer of the repo
uses a commit to another folder to get past a decision of the owner: to
replace an open question, to ask again for a commit that the owner
skipped, to ask after a held or failed apply, to restart `settle`, or to
show the owner a question without a change. Or a template or a writer
moves the folder of an instance to another folder, or out of the repo
(`..`, an absolute path, `.git`).

*Defense.* `dir` is host config: a recipe template that sets it is
refused (T23), and `recipe update` and `recipe use` keep it. A `dir` that
is absolute, has `..`, `.git`, an empty part or a character other than
`A-Za-z0-9._/-` is a config error; git reads it as a literal path
(`:(literal)`), never as a pattern. For each instance the folder is the
tree: the commands, the changed files, the watch list, the limits and the
commit list see only it. Root keeps the commit it acted on last (the open
question, a mark, the held, failed or applied commit) in `last_tip`. A
new tip that descends from it and has the same git tree ID of the folder
leaves everything as it is: no question, no message, no new `settle`
time, and the marks of that commit still hold. With no held or broken
apply, a tip on top of the applied commit with its folder is silent too,
so a writer cannot show the owner a question without a change. A tip
that changes the folder is handled as any new tip, so the forward-only
check of T7 refuses a rewritten branch as before. An apply exports the
folder of the SHA of its own question, from root's state.

*Left.* A file outside the folder is not part of the instance, even if
its `apply` reads it from the host. Sharing one key means that a new key
for one instance breaks all of them at once (`pullgate doctor` notes a
shared key), and a key that leaks gives read access to every folder of
the repo. Use one repo per host, not one repo for hosts that must not see
each other's files.

### T26. Instances added from git (a manager instance)

A manager (DESIGN.md section 23) adds an instance after a merged commit
of the host repo and one tap. An add runs a recipe's `setup` and later
its `apply` as root. So: **merge rights on the host repo plus one tap of
the owner give root code from any project on root's allow list.** That
is the same power that a tap on any instance gives the commit it names
(T3, T5); the manager only makes it reach a new instance.

*Attack: a merged commit asks for more.* A writer of the host repo
commits an `instances.toml` that adds a recipe of another project, an
older release, a file with another SHA-256, an instance with the name of
one made by hand or of the manager, two adds at once, a changed entry, or
an `allow` key. *Defense.* What may be added is in root's own config
(`[instances] allow`, with the signer workflow, `min_version`, and the
release source and its base); the host repo cannot change it (`allow`,
`source` or `base` in `instances.toml` is an unknown
key), and a recipe's template may not set `[instances]`, so a recipe
cannot make the instance it adds a manager with its own list
(`TestRecipeDeny/instances`). A host has one manager. A new try of an
add that failed late must name the same recipe and SHA-256 as its
record. A new instance may not take the folder of another instance,
nor the state left by one removed by hand. `check` refuses each case, so no question is asked
(`TestDecideRefuses`, `TestManagerAsksOnlyForAGoodAdd`). Root does not
trust `check` (T3): `instances apply` makes the view of the host again
from its own files and refuses the same cases, also when the file that
`check` got says otherwise (`TestApplyRefusesAsRoot`). Only an entry
that is new since the applied commit is acted on, and at most one per
commit, so one tap adds one named instance, which the question shows at
its top ("⚠ add NAME: OWNER/REPO vX.Y.Z (its setup and apply run as
root)").

*Attack: a swapped release.* *Defense.* The fetch checks `SHA256SUMS`,
the attestation with root's signer workflow, the repo and the file
(T22), and the SHA-256 pinned in the entry, which the owner merged and
the question shows: another tarball is refused before anything is
written (`TestApplyRefusesAnotherSHA256`, `TestFetchPinnedSHA256`). A
recipe URL on a test server is refused unless root's config has
`test_server = true` (only for tests).

*Attack: a merge with no tap.* *Defense.* `instances apply` refuses a
manager in `auto` mode, and one with `on_failure = "rollback"` (what a
setup did as root cannot be rolled back); `pullgate doctor` shows both
as a problem. A failed add is held; it is tried again only after a new
commit and a new tap.

*Attack: a stolen bot token.* It gives nothing new: without a merged
commit there is no question, and the thief cannot tap as the owner
(T1). `/ask_again` refuses a held add.

*Accident: two adds, or an add and `/update`, at the same time.*
*Defense.* Every bootstrap takes the lock of the updates around its
writes of `listener.toml`, the users and the units (T20), and never an
instance lock, so the manager's own lock cannot deadlock with it. An
add writes units only when the running binary is the installed one, and
its doctor checks only the new instance and the listener, so a problem
of another instance cannot stop it, and it never hides one either (the
next `pullgate doctor` shows it).

*Left.* A merged commit plus one tap gives root code from any release of
an allowed project at or above `min_version`: allow only projects whose
release workflow you trust as much as root. A writer can show the owner
many questions (one per commit), limited by `questions_per_day` and
`settle`. The added instance shares the manager's deploy key (T25).

### T27. A hostile compose file (the `compose` recipe)

*Attack.* A commit to a repo that the `compose` recipe follows tries to
run code or read host files before the tap, or to make the question show
one thing while another runs: `build:` (code from the repo on the host),
an image by tag (the registry serves another image after the tap), an
`include:` of a host path or a URL (a compose tool reads it by itself),
an `env_file` or a secret file of `/etc/shadow`, a symlink in the repo to
a host file, a `$VAR` in a path, a mode or an image that `.env` fills in
only at apply time, a `COMPOSE_FILE` in `.env`, a `provider:` that runs a
host program, or a key twice so that two readers see two values. Or it
uses two compose files, or `extends:`, so that the recipe and the compose
tool join them in different ways. Or a
container that mounts the project rewrites the compose file that root
runs at the next rollback. Or it hides a `privileged: true` among other
changes.

*Defense.* `check` reads the files as data with PyYAML's safe loader
(no tags, a key twice is refused, line ends that readers do not agree on
are refused, a limit on size and on the number of values) and refuses all of the above **before** any compose tool reads
the files. Then `compose config --no-interpolate` may check the model; it
needs no daemon. `apply` runs the same rules again as root, because
`check` is not trusted (T3), copies the tree to a new folder for every
apply (never one that a container could have changed), and checks that
copy too. With `require_healthcheck`, these checks refuse a service that
turns its health check off with `disable: true`, or with a `test` list that
does not start with a plain `CMD` or `CMD-SHELL` (`NONE`, or a variable that
can be `NONE`), even in a second file or a service another extends.
A bind mount of a compose file or `.env` is refused. Every
`image:` of every file must carry a digest, also one that another file or
service replaces, so the approved commit fixes what runs. The image in
the question and in `cosign verify` is worked out as compose does it:
`extends:` inside each file first, then the files in their order; with `verify` on, `cosign verify` checks each
digest against a policy in the host settings. The summary shows names and
keys, never values, and puts its `WARN: ` lines for risky settings first.
It works out the changed keys and the warnings for each file and each
service of `extends:` on its own, so a harmless value in one file never
hides a risky one in another. The worst warnings come first, over all
services, and more than the 10 that the question shows are joined, so many
harmless ones do not push out `privileged: true` or a mount of `/`. Each
option of a named volume counts on its own (`device`, the folders in `o`,
the type, the driver), and two names of one volume share their warnings,
so no option hides another. A relative or empty `device` of a bind is refused:
compose makes it a path in the repo, where a symlink can lead anywhere. It compares the text
of numbers, because YAML readers do not agree on them. When it cannot read
the applied files, a warning says so and every service counts as new.
`health` works out in the same way which services are off (`profiles`, no
replicas) and which may exit; in an unclear case it waits, and then fails,
so a commit does not hide a service that did not start.

*Left.* After the tap, the containers run what the images hold, as the
compose file says: a privileged container or a bind mount of `/` is root
on the host. The warnings name the common ones; the owner must read
them. The recipe reads only the files, so it cannot see the options of a
volume that is already on the host, or of an external one. A rollback brings back the old images, never the old data.

### T28. A hostile Quadlet file (the `quadlet` recipe)

*Attack.* A commit to a repo that the `quadlet` recipe follows tries to
change the host with no tap: `AutoUpdate=registry` lets
`podman-auto-update.timer` pull and start a new image later; an image by
tag can change after the tap. Or it takes the name of a unit of the host
(`sshd.container` would make `sshd.service`, and the generator's unit
wins over the vendor one), or of another instance's file, or uses
`ServiceName=` or `Alias=` for the same. Or it hides a
`[Service] ExecStartPre=`, which runs on the host as root.

*Defense.* `check` reads the files as text with a strict parser: a
control character, a backslash (an escape or a line that goes on) or the
word `autoupdate` anywhere is refused, so it reads each line as Podman
and systemd do. Only a short list of `[Unit]`, `[Service]` and
`[Install]` keys is taken, and no `…Name=` key. It refuses `AutoUpdate=`,
`Pull=` other than `missing` or `never`, images with no digest,
`ServiceName=`, `Alias=`, relative host paths, `.kube`, `.build` and
`.image` files, and every file or unit name that another instance, another
Quadlet folder or the host's unit folders use. `apply` runs the same
rules again as root, where it can read every folder. It retries failed
units only from this checked tree. The root-owned `pending` file records
unfinished starts and restarts before install. Only unit names generated
from the checked tree can be started or restarted on retry. The root-owned
`owned` list names each file before it is written, so a rollback finds it;
`apply` stops only a unit that systemd made from a file of the instance.
The summary puts
`WARN: ` lines first for `PodmanArgs=`, capabilities, host namespaces,
`[Service] Exec…=` lines and bind mounts of host paths.

*Left.* After the tap, a unit runs what its file says, as root: a
privileged container or an `ExecStartPre=` is root on the host. The
warnings name them; the owner must read them.

### T29. A hostile Ansible repo (the `ansible` recipe)

*Attack.* A commit makes Ansible run its code before the tap: an
`ansible.cfg`, a plugin folder, an inventory that is a program, or a
Jinja lookup, all of which every Ansible program loads, even
`--syntax-check`. Or it hides which playbooks will run.

*Defense.* `check` and `summary` run no Ansible program. They read the
YAML with PyYAML's safe loader. The summary names the playbooks that may
run (erring on the side of "may run"), the changed vars keys, and puts
`WARN: ` lines first for code that Ansible loads from the tree. `apply`
runs as root only after the tap, with a config of its own (not the
tree's `ansible.cfg`, unless the host settings say so), and never
downloads collections. The summary of the apply (T3, "The summary file of
`apply`") holds no text of Ansible's output, because each part of it can
hold a secret, also the name of a task with a variable in it. It has only
the counts of the play recap, fixed texts, and task names as the YAML
files of the commit write them.

*Left.* After the tap, the playbooks run as root: they are code that the
owner approved. The dry run is also code of the commit, so it runs only
after the tap.

### T30. A migration that cannot be undone (the `migrate` recipe)

*Attack or accident.* A commit drops a column or a table. A rollback, or
an owner who sets `on_failure = "rollback"`, runs the older migrations
folder against the newer database. Or a commit rewrites a migration that
ran already, so the history in the repo no longer matches the database.
Or the summary hides a `DROP` among other changes.

*Defense.* `apply` makes a backup before each migration (a failed backup
migrates nothing), fails at once in a rollback, and refuses an instance
config whose `on_failure` is not `"pause"`. `check` refuses a changed or
removed applied migration and one out of order. The summary puts
`WARN: ` lines first for destructive SQL, contract steps and "no
backup". The database URL is in a file of root (0600) that only `apply`
and `health` read; the recipe passes it by environment where the tool
allows it.

*The adapters.* Each tool is an adapter behind a fixed contract. A commit
can never choose or change one (rule 1): the adapter is a name in the host
settings (a lookup of `adapters/NAME` in the recipe tarball, which
`recipe fetch` checked) or an absolute path there, checked like every
program (root's, not writable by others, safe folders) once per command,
and against `adapter_sha256` before each call. For a shipped adapter,
`adapter_sha256` covers only `adapters/NAME`; the tarball pins the
`kit.py` and `lib/` files that it imports. The programs in `[adapter_settings]`
get the same check. `inspect` runs as the check user before the tap
(rule 3): it gets no database URL (the recipe removes
`PULLGATE_DB_URL` from its environment), and the conformance suite checks
that it does not connect, does not change the tree, and does not print
the URL. The recipe does not trust the result of `inspect` for its rules:
it checks every file and SHA-256 that `inspect` names against the folder
itself. An `inspect` that crashes, takes too long or prints bad JSON
fails `check` and `summary`, and with `summary_required = true` (set by
the template) no question is sent, so the owner never approves without
the fixed lines. `up` runs as root after the tap with only the approved
IDs and the URL in `PULLGATE_DB_URL`, never in argv; it must refuse
before any change when the tool would also run another ID, and when the
database has an approved ID already (or is at a version that is not a
file of the commit): else a commit could get a migration approved that
never runs, for example after a held failure moved the database ahead of
the applied commit. Only the first apply, when every migration of the
folder is approved, counts such IDs as "already applied". The first apply
means no applied commit **and** no earlier `up` of the instance: `apply`
writes a root-only mark (`up-ran` in the recipe's `state_dir`) before the
first `up`, and removes it only after a clean refusal. The mark of an
earlier version of the recipe (`BACKUP_DIR.up-ran`) still counts. So a first apply that failed and is held
(no applied commit yet, but the database moved) is not first again. A result of
`up` that is not a clean success or a clean refusal, or that names an ID
that was not approved, is uncertain: the SHA is held (`on_failure =
"pause"`), and the report says the database may have changed. An adapter
runs as the user of the command (root for `apply` and `health`): it is
trusted like the tool itself, so the owner pins an outside one by its
SHA-256 and reads it first.

*The backup adapters.* The same rules: a name (`backups/NAME`) or a path
in the host settings, pinned by `backup_sha256`, never chosen by a commit.
`preview` runs as the check user with no URL. `create` and `verify` run as
root after the tap, before `up`, with the URL in `PULLGATE_DB_URL`: a
backup that fails either one migrates nothing, so a "started" or partial
backup, an old file or a backup of another database does not let a
migration through. The receipt goes to the owner's chat, so the recipe
refuses one that holds the URL, its password, a URL with a password, or
something like a token or a signed URL (a text match: it can miss a
secret in another form, so an outside adapter must leave secrets out; a
weak password that is also a name of the URL, the instance or the
settings, such as `postgres`, is not told apart from that name). When
`create` or `verify` fails, the error of the apply (in the log of the
apply, not the chat) holds the adapter's last line only when the same
check finds no secret in it; the adapter's stderr itself goes to the log
of the apply, as the output of the migration tool does.
`prune` of the shipped adapters removes only files with the exact backup
name in the folder of the instance.

The MySQL backup requires a TCP host and refuses socket URLs. The dump
uses TCP, and the printed restore command asks for TCP, even for
`localhost`: the client could otherwise ignore the port and use a
different server on the local socket.

*Left.* The warnings are text matches; they also fire on words in
comments and strings, so they are hard to hide, but SQL built at run time
can still miss them. A migration runs as the database user of the URL,
with all its rights; with SQLite it runs as root on a file, and `ATTACH`
or `VACUUM INTO` can write any file (the summary warns). golang-migrate
takes the URL only in argv (for Postgres the password goes by
`PGPASSWORD`). The backups stay on the host. An adapter can only refuse
when the database is behind as far as the tool's status shows it: dbmate
gets a folder with only the approved files, so it cannot run another
one; an `atlas migrate status` that prints nothing is refused, except on
the first apply, when every migration is approved (the report says that
the check was not possible, and `atlas migrate apply` gets the number of
approved files). An instance set up before
the adapters keeps its config, so it may lack `summary_required = true`
until `pullgate recipe update`; `setup` says so. A `code` migration can do anything as the database
user; the question says that pullgate does not check it.

### T31. A drift command that changes the host (`pullgate drift`)

The drift command (DESIGN.md section 25) runs as root, on a timer, with
no tap. It runs only on a fresh tree of the **applied** commit: code that
the owner approved and that `apply` ran as root already. It never runs on
a new commit, so a writer of the repo cannot make root run new code with
it (rule 3 holds). Its program is a gate file of the host config, like
`apply` (rule 1).

The risk is a mistake in the drift command itself, for example a run of
a tool without `--check`. pullgate limits what that mistake can do:

- `pullgate-drift@.service` makes the file system read-only
  (`ProtectSystem=strict`, `ProtectHome=read-only`, the `Protect…`
  settings for `/dev`, `/proc` and `/sys`). The only writable paths are
  the drift folder, the trees folder and the outbox of the instance.
  `state.json`, the clone and `refs/pullgate/*` cannot change.
- Root could undo the mounts, so the unit has no `CAP_SYS_ADMIN` and
  filters the mount system calls. `NoNewPrivileges=yes` stops a setuid
  program from getting more.
- The CI test runs a drift command that tries to write `/etc`, remount
  `/` and write `/proc/sys` under the real unit; each try must fail.
- The drift run takes the instance lock with no wait, so it never runs
  during an apply, and it never writes `state.json`, asks, applies or
  queues an event. A test compares every file of the state directory
  before and after.
- Its output goes to Telegram only as code, cut and cleaned like the
  output of `check` (DESIGN.md section 12). The notices are limited
  (`drift_notices_per_day`), and one drift is sent once. On a host with no
  bot, or when `listener.toml` does not list the instance (T36), the text goes
  to the journal instead, on each drift run.

**Root's data in the output.** The drift command runs as root, and its
output goes to an outbox file that the listener user can read, and to
Telegram. Before the drift report, only the output of `check` and
`summary` (as `check_user`, which cannot read root's files) went there. A
drift command that prints a diff of a host file could so send a secret
that someone wrote into that file by hand. The docs and the examples say:
print names and short facts, never the content of a host file. The
`drift` of the `ansible` recipe follows T29: no text of Ansible's output,
only the names of plays and tasks as the YAML files of the applied commit
write them, and how many tasks a line stands for. What is left there: a
name that is only a variable, with a value that is also a name in the
repo, shows as that name.

**What is left.** A read-only file system does not stop a command that
asks a daemon over its socket (systemd, dockerd, podman) to change
something: `systemctl restart`, `docker stop`. The unit cannot block those
sockets without making the drift command blind. A drift command must only
read; the README says so. The owner writes it, or takes it from a recipe
that they trust, as with `apply`.

### T32. A hostile, swapped or careless plugin

A plugin (DESIGN.md section 27) is a program that root starts. The risks:

- **A commit chooses or changes a plugin.** It cannot. The catalog is
  `/etc/pullgate/plugins.toml`, a gate file of the host (rule 1). An
  instance config names a plugin only by its ID. pullgate never reads a
  plugin, its ID or its settings from the repo.
- **The plugin file is swapped.** Before each call, root checks the file
  like a program of a command (owner root, not writable by group or
  others, safe folders, no symlink but safe ones on the way) and its
  SHA-256 against the catalog. A changed file does not run; the error
  names the file and the two hashes. A plugin of pullgate itself is
  pinned to the bytes of the running binary.
  Root checks the file and then starts it by its path. Between the two,
  only root can change it: the file and each folder above it must be
  root's and not writable by others. So the pin finds a plugin that
  changed between calls (an update, a mistake), not a change by root in
  the same moment, and root can do anything anyway.
- **A plugin gives itself more power.** The catalog chooses the user of
  each operation. The plugin cannot write its own file or the catalog,
  so it cannot change them. No operation runs as the listener user
  (rule 4: the bot token), and none as a check user (a check runs code
  of a commit before the tap, and could read a plugin's secret). A user
  that cannot be looked up is a refusal. An operation that reads the
  commit before the tap never runs as root (rule 3). The units set
  `NoNewPrivileges=yes`, so a setuid program gives a plugin nothing
  there. `pullgate doctor` run by hand from a root shell also calls
  `describe` and a sink's `check`, outside a unit: the user switch is the same, but without
  that unit setting. A plugin also gets the sandbox of
  `pullgate-deliver@.service` (for example `MemoryDenyWriteExecute=yes`);
  a plugin that needs more must say so, and the owner changes the unit
  with a drop-in.
- **A plugin reads root's secrets.** It gets only its input on stdin and
  a fixed environment: none of root's environment, no file of root's
  state. As its own user, it cannot read root's files.
- **A plugin hangs or floods.** A timeout kills its process group, and
  its output is cut at `output_limit`. Both are failures, never a hang.
- **A plugin's text.** Its reason may reach a log, `pullgate status` and
  Telegram: one line, printable characters only, at most 200 characters.
  A plugin must never write a secret to stderr.

**What is left.** A plugin that runs as root (the catalog allows it for an
operation that does not read the commit) has all of root's power, like an
`apply` command. Give each plugin its own user. A plugin whose author is
hostile can do what its user can do; trust a plugin as you trust a recipe.

### T33. A sink that is slow, down, hostile, or reads too much

A sink (DESIGN.md section 28) gets the lifecycle events of an instance.

- **A sink holds or fails an apply.** It cannot. Under the instance lock
  root only writes a small file for each sink, in its own folder. No
  plugin runs there and no network is used. `pullgate deliver` runs the
  plugins in its own unit, without the instance lock. A test runs a sink
  that hangs and fails: two applies finish, the state does not change,
  and the failure shows only in the sink's status line. A full queue
  (1000 events) loses the new event and counts it; the apply goes on.
- **A sink reads root's queue or state.** The events folder is root's,
  0700, and each file is 0600. The plugin runs as its own user and gets
  one event on stdin; its environment holds nothing of root's. A test
  checks the owners and the modes.
- **A sink's secret.** `secret_file` is owned by the sink's user, mode
  0600. Root never reads it. With the secret, the sink's user can do
  what the secret allows at the remote (for `sink-http`: sign events, so
  a receiver would trust a forged event from that user). Give each sink
  its own user, and a secret for this one use.
- **A forged event.** A receiver of `sink-http` checks the HMAC-SHA256
  header with the shared secret. Without that check, anyone who can reach
  the receiver can send it an event. An event is a report: **no event,
  webhook or sink ever approves anything.** Only a tap of the owner on the
  question does (rule 5).
- **A sink that lies.** A sink can answer `accepted` and drop the event,
  or send it elsewhere. The event holds the instance, the host label, the
  repo url, SHAs and outcomes: no secret, no command output, no path of
  the host. Add only sinks that you trust with that. A sink with `summary
  = true` also gets the counts and the step names of each apply; no other
  sink does (T24 says what they can show). A test checks the queue of each
  sink.
- **A sink's text.** Its reason shows in `pullgate status`, `/status` and
  doctor: one line, printable characters only, at most 200 characters.
- **A lost event.** Delivery is at least once while the event waits, but
  an event is lost when the queue is full, after 24 hours of tries, when
  the sink rejects it, or when root crashes between the state save and
  the queue write. The state on the host, not the sink, is the record.

### T35. A verifier that is wrong, lies, or is swapped

A verifier (DESIGN.md section 29) decides whether a downloaded recipe or
release may be used. The risks:

- **A forged or swapped bundle.** A bundle of another file, of another
  repository, workflow or ref, from a self-hosted runner, or from an
  unknown issuer. The verifier checks the signature; then root checks the
  claims against its own policy, the file name and the SHA-256 it
  computed itself. Any difference is a refusal. The conformance suite
  tests each of these cases for every shipped verifier.
- **A verifier that says ok for a bad file.** Root never trusts the "ok"
  alone: the claims must match the policy. A verifier that lies about the
  claims too (it says what the policy wants) is the one thing root cannot
  see. So the verifier is trusted like root: its file is checked and
  pinned by the catalog (T32), and only the owner of the host changes the
  catalog. A plugin of pullgate itself is pinned to the running binary.
- **A path that a tool reads as an option.** The file and the bundle
  must be clean absolute paths, checked by core and by the plugin, and
  verify-gh puts the file after `--`.
- **The file changes after its hash.** The caller hashes the file, gives
  the verifier the same file, and uses the same bytes: a regular file
  that only root can write, in a folder that only root can write, from
  the download until its use.
- **The policy comes from the attacker.** It cannot: the policy is built
  by root from the host config and the release it asked for, never from
  the file, the bundle or a commit.
- **A tool on the way is swapped.** verify-gh checks gh before each use:
  an absolute path, a file that only its user or root can change, in safe
  folders, and version 2.93.0 or newer. gh runs without a token, with an empty
  home and config, and its output is read up to 4 MiB.
- **doctor runs gh.** For the line of verify-gh, `pullgate doctor`
  (never `/doctor`) runs `gh --version` as root, within 30 seconds, with
  no token and an empty home. It checks the file first (owner, mode,
  folders), and does not run a gh that fails those checks; only then
  does the version show. (The line of a manager's gh is the older check
  of a fetch, section 23.)
- **verify-sigstore and its trusted root.** verify-sigstore trusts the
  logs and certificate authorities of the trusted root file, so that file
  is inside the trust boundary, like the catalog: a file of root (or the
  plugin's user), in safe folders, checked before each read, and
  written only by the owner. A stale root refuses good bundles after
  Sigstore changes its keys (fail closed); it never accepts more. It
  checks the log entry (its signed time, its proof and checkpoint, and
  that it is of this signature and certificate) and the chain at the
  logged time, so a certificate is only good while it was valid. It does
  not check the certificate transparency timestamps of the certificate.
  A bundle with a message signature is refused, because it does not sign
  the file name.
- **The first verifier.** A verifier must not be checked only by
  itself. A first install has no pullgate on the host yet, so
  `install.sh` runs gh itself: a gh that the owner gives (`--gh`), else
  the host's gh, or the pinned gh on a host without one (gh 2.102.0 with
  the SHA-256 that is written in the script, which the owner reads before
  running it; T17). That gh is the trust anchor. From then
  on, `pullgate update` passes `--verify-with-installed`: the installed
  pullgate (`pullgate verify-release`, verify-gh with a policy built into
  the binary) checks each new release before it is installed, so each
  new verifier is checked by the old one. On Windows, `install.ps1` does
  the same: an installed `pullgate.exe` checks an update with its
  `verify-release`, and a first install runs GitHub CLI for all users
  after it checks that the gh is 2.93.0 or newer and that only SYSTEM and
  Administrators can change it (DESIGN.md, "Windows", "Install and
  update"). An installed `pullgate.exe` that has no `verify-release` yet
  gets the check of a first install. The installer stages the files in a
  folder that only SYSTEM and Administrators can change, inside the
  protected folder of pullgate, and gh gets a home that only they can
  use, and runs gh with a cleared environment: programs of the operator
  that run without elevation cannot swap a checked file or plant a token,
  a config or a trusted root for gh. The README's first-install commands,
  which check the archive that holds `install.ps1` and then run it, work
  in the operator's download folder and console: that first step trusts
  the operator's own session, as on Linux the owner trusts the shell in
  which they read and run `install.sh`.
- **A verifier that hangs or fails.** The catalog's time limit kills it.
  An error, a timeout or a bad answer is a refusal: nothing is used.
- **The gh of verify-gh, when no gh is given.** `recipe fetch`, `recipe
  update`, `bootstrap --recipe`, `bootstrap --manager`, the manager's
  `apply` and verify-gh with no `gh` setting pick gh by the rule of T17:
  the host's `/usr/bin/gh` when only root can change it and it is 2.93.0
  or newer; a `/usr/bin/gh` that another user can change, or a link,
  stops the command and no other gh runs; else the pinned gh that
  `install.sh` keeps, used only after its checks (no links, only root can
  change it and its folders, its SHA-256 is the one recorded). A kept
  copy that fails a check never runs and is never "fixed" by running it:
  the command stops, doctor shows a problem, and `/update` or
  `install.sh` replaces it with a new download that passed the SHA-256
  of the pin. The kept copy is the same file that `install.sh` already
  trusted for a first install, so it adds no new trust anchor. A config
  repo cannot choose the gh: `--gh` is root's flag, `[instances] gh` is
  in root's config, and the kept folder is root's.

- **Where it is used.** `pullgate recipe fetch` checks each recipe
  through a verifier: verify-gh in its own process by default, or
  `--verifier ID` of the catalog, which must have the user root (it
  must read the private copy of root; another user is refused before any
  download). The private copy is in a new 0700 folder of root under the
  temporary folder of the process; the unpack uses the bytes in memory
  that were hashed, not the copy. Only the owner on the command line names it;
  a commit, a recipe or `instances.toml` cannot.

**What is left.** A hostile verifier in the catalog can accept any file.
Add only verifiers that you trust as much as root. The trust root of
Sigstore that gh uses is gh's own; pullgate does not check it.

### T36. Approval channels (spec; built in steps)

DESIGN.md section 30 makes Telegram the first approval channel, a plugin.
These are the threats that the build must close, and how. The first step
is built: the approvers, the subsets, root's checks of every decision,
and the error for a config that cannot approve (DESIGN.md section 30,
"What is built"). The second step is built too: the plugin type
`channel`, its conformance suite, and `channel-telegram` as a builtin
plugin. The suite runs the channel as a program and checks what root
relies on: a decision holds only the question ID, the action and the
approver; a stranger, an approver outside the question's approvers, an
expired or closed question, a second choice, and (for channel-telegram)
each check of a tap of T1 decide nothing; an update needs an approver
with `update = true`; and the channel writes only its inbox, its check
requests and its receipts. A channel runs only as the listener user,
never as root, and never in a check user's group; no other plugin runs
as the listener user. The third step is built: `pullgate channel-exec`
runs the channel from `pullgate-listen.service`. It checks the plugin
file and its SHA-256 on the file it holds open, the channel's user and
describe, then hides `/etc/pullgate`, `/var/lib/pullgate` and the spool
(but for the channel's own folders) in its own mount namespace, makes `/`
read-only, and drops to the channel's user with no other groups, no new
privileges and no capabilities. So a channel that is taken over cannot
read an instance config (also one of mode 0644), root's state or the
folder of another channel, and cannot write outside its spool folders and
its state folder (`test/units/first-run.sh` checks each of these under
the real unit). The fourth step is built too: a command (and a tap on a
drift button) names its approver, and root checks it against the
channel's approvers and the instance subset (`update = true` for an
update). So an approver without `update = true` may send `/check`, and
an approver outside an instance's subset cannot pause it. The unit runs channel-exec with `ExecStart=!`, so the
whole sandbox of the old listener unit still holds it and the channel
(`ProtectSystem=strict`, `ProtectHome`, private `/tmp` and `/dev`,
`ProtectProc=invisible`, the system call filter, the address families),
with two changes that channel-exec needs as root: the filter allows the
mount and the user calls, and `RestrictNamespaces=mnt` allows a mount
namespace. The channel has no capability to use either. Describe of the
channel runs in the same kind of namespace, so the channel's user never
runs where root's files show: a channel that is taken over cannot read
them through `/proc/PID/root` of another process of its user. The sixth step is built: more than one
channel. Each channel after the first runs in
`pullgate-channel@NAME.service` as its own user, with its own spool,
state and secret (T1, T2). Root asks on each channel where the instance
has an approver, reads every inbox as one batch, lets a valid Skip win,
records one decision, tells the other channels that it was decided,
and refuses every later decision (tests: `TestFirstDecisionWins`,
`TestSkipWinsInOneBatch`, `TestUpdateSkipWinsAcrossChannels`). The fifth step is built: the level `signed`. Root rebuilds the
canonical record of each question from its own state, checks the passkey
signature over it and the chosen action (every check below, with the
Go standard library), and writes the sign count under the host-wide lock
before it acts. `pullgate approver add` enrolls a key on the host only.
The signing page (`contrib/signing-page`) is a static file; its result
comes back as a text that the approver sends to the chat, so the chat is
the relay and the host opens no port. Root refuses evidence on a host
without `[signing]`, and every `signed` config without a passkey, so a
host never falls back to `chat` silently. The seventh step is built: a
`[[channel]]` may name any plugin of the type `channel`, not only
channel-telegram.

- **A channel plugin that is not from pullgate.** Its code can say
  "approved" for an approver of its channel, so root's trust in it is the
  trust in channel-telegram (below), and the owner chooses it in the host
  config: no commit, recipe or channel can. It is pinned by SHA-256 in the
  catalog, and channel-exec checks the file that it holds open. Root checks
  the catalog entry, the type and the file again under the lock of `run`,
  `apply`, `update`, `reboot` and `add`, before it reads a decision or
  asks. When the check fails, also for a catalog that cannot be read, a
  channel that still runs decides nothing: what it wrote is removed, and it
  is taken out of every open question, so an "approved" that it wrote
  then does not count after the owner repaired the catalog
  (`TestChannelPluginRefused`, `TestFirstChannelPluginRefused`,
  `TestRefusedBeforeTheLockStaysRefused`,
  `TestUpdateRefusedChannel`, `TestRebootRefusedChannel`,
  `TestAddRefusedChannel`, `TestAnotherChannelRefused`). It gets no
  question, and the watcher of the host check gets no OK
  (`TestRefusedFirstChannel`). A `[[plugin]]` that replaces
  channel-telegram is checked too (`TestReplacedTelegramPluginRefused`).
  Rest risk: root sees that a plugin is bad only when a start looks at it
  in that time, and it checks the file and not the process: after root
  changed the file and the catalog, an old process counts until its unit
  starts again. So an owner who no longer trusts a plugin stops its unit,
  removes it from the catalog, and starts each root unit once (README).
  Root does not read its settings, and takes only IDs of a small set of
  characters. It gets the same user, namespace, spool and secret rules as
  channel-telegram (`test/units/full-loop.sh`, step 14). At the level
  `signed` it cannot make a decision at all.
- **A channel says "approved" for a question that the owner did not
  approve.** At the level `chat` root believes the channel, as it believes
  the listener today (T1): the channel is pinned in the catalog, runs as
  its own user, and can only write decisions for open questions. At the
  level `signed` root checks a passkey signature over its own question
  record, with the approver's public key from the host config: a channel,
  a relay or a stolen chat account cannot make it.
- **A decision for something else.** A decision holds only the question
  ID, the action, the approver and the evidence. Root takes the SHA, the
  version and the instance from its own record (rule 5), and the signed
  challenge is made from that record and the chosen action, so a
  signature of another host, instance, SHA or action never matches: a
  signed Skip cannot be sent as an Apply. An action that is not in the
  record is refused.
- **Replay.** Each question has a fresh random ID; a decision is one use;
  root checks the expiry by its own clock. A decision for a closed,
  decided or expired question is refused and logged.
- **A downgrade.** The level is host config. A channel, a commit or a
  recipe cannot set it, and a decision carries no level: root takes it
  from the evidence. A decision with a bad signature is refused, never
  taken as `chat`. A host set to `signed` refuses a `chat` decision, also
  from the same person. `/update` needs the highest level of any instance
  on the host, and an approver that the host lists for updates
  (`update = true`), not one of an instance subset. A config that cannot
  approve (no channel that can, no approver, `signed` with no passkey) is
  an error, never a fallback to `chat`.
- **`auto` mode with no `listener.toml`.** Nothing needs an approver there, so
  `run` and `apply` go on with none (DESIGN.md section 13). It opens no way
  in: only root can remove `listener.toml`, `auto` is a choice in root's
  config, and with no approvers every decision and command of a channel is
  refused. An instance that uses anything that needs the file stops. The
  risk is a host with a bot that loses only this file: its owner could not
  pause it any more, a request that waits would be removed, and the messages
  would go to the journal. So `run` and `apply` stop there while anything of
  a bot is left: the token, the state folder of the listener, or the record of
  `bootstrap`; they look again under the lock. *Left.* A listener that never
  ran from its unit, set up by hand with a token in another place, leaves
  none of these. `pullgate doctor` calls the missing file a problem while the
  unit is on. On a host with no bot, everyone who may read the journal reads
  the messages: the output of a failed check, and the drift text and the
  report of `apply`, which come from root commands and may show data of the
  host.
- **An instance that `listener.toml` does not list.** No channel serves it, so
  root takes no approver for it: a decision or a command in its inbox, also
  from a listener that still runs with the old list, is refused, and its open
  questions are closed. With `mode = "ask"` it applies nothing. Only a good
  `listener.toml` can say this; a missing or broken one stops `run` and `apply`
  as before, and they look again under the lock. Everyone who may read the
  journal reads its messages, as above. Root also moves what waits in its
  outbox to the journal. The listener user can write in that folder, so root
  shows only the text of files that root owns, reads them with `O_NOFOLLOW` and
  a limit of 64 KiB, and removes all others unread. It opens the outbox inside
  the folder of the instance, which only root can write, and removes nothing
  when a link is in its place. The code of a question and the signing link are
  never shown.
- **A planted passkey.** A key enrolled through a channel or a page could
  be the attacker's (like a planted owner ID, T21). Enrollment is only
  `pullgate approver add` as root on the host: root makes a fresh
  challenge, checks the registration (the challenge, the origin,
  `rpIdHash`, UP, UV, ES256 or Ed25519), prints the key's fingerprint,
  and appends a `[[passkey]]` to root's `listener.toml` (the file is
  checked by the loader before it replaces the old one). A channel never
  takes part. The page that makes the key is the owner's own static page;
  a page that an attacker changed during enrollment could plant the
  attacker's key, so compare the fingerprint with the one the device
  shows where it can. `pullgate doctor` lists the fingerprint of every
  enrolled key. Revocation is removing the `[[passkey]]`.
- **The relay of a signature.** The page shows the signature as a text,
  and the approver sends it to the chat of the question; the channel
  writes it into the inbox as the decision's evidence. The chat and the
  channel can drop or delay it, but not make or change one: root checks
  it against its own record. The channel still checks that the sender is
  an approver of the question in the configured chat, so a stranger's
  text is dropped early. A Telegram tap on a question that needs a
  signature counts for nothing, in the channel and in root.
- **A weak signature.** Root checks the type, the exact challenge, the
  exact origin, no cross-origin, the relying party hash, user presence
  and user verification, the credential ID, and ES256 or Ed25519 only. A
  sign count that is not higher than the stored one (when either is not
  zero) is refused (a cloned key). A synced
  passkey reports no count; the host can refuse synced passkeys.
- **One channel as another.** The channel is the inbox folder, and the
  file's owner must be that channel's user; a decision names no channel.
  Approver IDs count only within their own channel.
- **An approver that the host does not know.** Approvers are host config
  (`[[approver]]`), per channel. A channel cannot add one: the ID it
  reports must be in the list for that channel and that instance.
- **A channel reads or changes the gate.** It runs as its own user, not
  root, not a check user, and not the user of another channel. It reads
  its outbox and writes its inbox; root checks the owner, the type and
  the exact content of each inbox file, as it checks the listener's files
  today (section 8 of DESIGN.md). Its commands are a fixed list with one
  checked instance name (T18b).
- **Two channels race.** Root takes the decisions under the instance
  lock, in the order it reads them (not a time that a channel set); the
  first valid one wins, and the others get "closed". When one batch holds
  Apply and Skip for one question, Skip wins. Two decisions can never
  both apply.
- **The signing page lies.** The page shows host, instance, action, the
  full SHA and the text, and computes the challenge itself from what it
  shows; it never takes a ready challenge. So a channel that puts a false
  record into the link gets only a signature that root refuses. A page or
  origin that an attacker changes can show one thing and sign another,
  and root cannot see it: the page is a static file on an origin that the
  owner controls (the relying party ID); keep it as safe as the host
  config.
- **A port on the host.** None: every channel connects out (rule 4). A
  webhook relay is outside the host; at `chat` it is trusted like the
  channel, at `signed` it can only drop a decision.
- **Notices.** A notice is not a decision. A button on a notice (a
  drift re-apply, an update) is only a request: root then asks a normal
  question with every rule of today, and only its decision acts (T2). The
  button of an update writes the request of `/update`, with its approver and
  its limits (T20). A sink never approves (T33).
- **Another plugin writes a question.** Each channel's spool folders have
  their own group with only that channel's user in it, and no other
  plugin may run as that user or in that group. So a sink or a verifier
  cannot put a false text next to a real `question_id`.
- **A recipe lowers the level.** A recipe template may not set
  `approval_level`, `approvers` or the channels of an instance
  (section 20); bootstrap takes them from root's defaults and the floor.
- **Commands.** A command names its approver, and root checks it (the
  channel's approvers, the instance subset, `update = true` for an
  update). Commands never need `signed`.

- **The channel's own process.** systemd starts it, so `pullgate
  channel-exec` (with full rights, outside the unit's hidden paths)
  checks the file and its pin as root, hides root's config, state and the
  other spool folders in its own mount namespace, and only then drops to
  the channel's user and runs it.

- **Approvers have the owner's power.** An approver can approve every
  instance whose `approvers` holds them (by default every instance), and
  can pause, resume and check them. Only `/update` and `/add` need
  `update = true`, and `/reboot` needs `reboot = true`. Each approver is one more phone
  that can approve a change that root applies. Keep the list short, and
  use `approvers` in an instance config to narrow it.
- **A planted approver.** An `[[approver]]` typed by hand can carry an
  ID that a person who set up the host gave on purpose (T21).
  `pullgate approver pair` closes this as bootstrap's pairing does for
  the owner: the ID comes from Telegram, from the private chat in which
  the one-time code came. A code from a group uses the code up and
  writes nothing.
- **Pairing reads the bot token as root.** For at most 10 minutes root
  stops the channel and reads the token itself. It opens it without
  following a link, in folders that only root can write, checks its
  rights and shape, and never prints it. It prints the bot's name, so a
  swapped token shows. The channel does not run during this time: taps
  and commands on it are lost, and must be sent again. `pullgate doctor
  --telegram` also reads the token of each channel as root: it checks
  the owner (root, or the channel's user for a `secret_file`) and mode
  0600, follows no link, and only calls `getMe` and `getChat`. `pullgate
  bootstrap --add` reads the token of the first channel with the same
  checks, only when it made a new deploy key, and only calls
  `sendMessage`, once for each new key (T21).
- **Two channels with one bot.** One bot has one reader, so one channel
  would take the other's taps. `pullgate doctor --telegram` shows it as
  a problem (the same `getMe` ID).
- **A removal that stops an instance.** `pullgate approver remove`
  refuses while an instance config names the person, or when an
  instance could no longer be approved (for example the only passkey of
  a `signed` instance), and names the file. It does not refuse when no
  approver with `update` or `reboot` is left (a lost phone must be easy
  to remove): it warns that nobody can approve `/update`, `/add` or `/reboot`
  until one is set.
- **A removed approver.** `pullgate approver remove` restarts the
  channel units, so the old buttons and commands of the person do
  nothing in the channel. Root loads the approvers for each run and
  refuses their decisions at once. An edit by hand needs a restart of
  the channel units; until then root still refuses.

**What is left.** At the level `chat`, a hostile or broken channel
process, or a stolen approver account, can approve an open question, as
a listener that was taken over or a stolen owner account can today (T1;
the bot token alone cannot). Use `signed` where that matters. With a synced passkey,
the approver's cloud account can sign too. Commands stay at `chat` on
every host: a stolen chat account can still pause, resume or ask again,
as in T18b, but not approve on a `signed` host.

### T37. A release source that is wrong, hostile or swapped

A release source (DESIGN.md section 31) finds a release and downloads
its files. The risks:

- **A bad file, or a file of another release.** The source is never
  trusted on its own. Core hashes what it downloaded, `SHA256SUMS` must
  match, and a verifier checks the evidence against root's policy, the
  file name and the SHA-256 (T35). A source that gives a bad file, a
  file of another project or version, or a swapped bundle is refused by
  these checks, as a swapped file from GitHub was before.
- **A source that refuses or hangs.** The catalog's time limit (10
  minutes for source-github) kills it. A refusal, a timeout or a bad
  answer is a failure: nothing is written. A source can stop an install
  or a fetch, never make one happen.
- **A file name that is a path, or an answer that is too large.** Core
  checks every answer: names of `A-Za-z0-9_.+-` that do not start with
  `.` or `-`, at most 1000, each once; evidence that is another file of
  the release; the version that was asked for. The plugin checks the
  request too.
- **A link or an extra file in the download folder.** Core makes a new
  0700 folder of root for each `fetch`, never the caller, and checks it
  and the folders above it (rule 6: a folder that others can write only
  with the sticky bit), so no other user can rename it or put a link in
  its place. The private copy for the verifier gets the same check. It reads only `dir/name`: the
  folder must hold only this entry, a regular file, opened without
  following a link, at most the limit. A plugin writes a new file only
  (`O_EXCL`, no link followed). Core removes the folder in every case.
- **The update of pullgate.** `pullgate update` gets the files of a
  release of pullgate through source-github, and the built-in
  `install.sh --from-dir` checks them as before (T20): the SHA-256, the
  attestation through the installed pullgate, the SHA-256 of the
  question on Apply. `[updates] test_server` (root's `listener.toml`)
  may point source-github at `http://127.0.0.1:PORT` only, for tests.
  Only root writes that file. While it is set, any local user who can
  listen on that port can answer: they cannot install a release (the
  checks above still hold), but they can hide new releases. `pullgate
  doctor` shows a note while it is set.
  The release body is not used any more: a release is a security
  release only when the signed `CHANGELOG.md` says so.
- **The ref comes from the attacker.** The base URL and the project come
  from root's command line, or for a manager from root's allow list: a
  new entry of `instances.toml`, a commit, names only a project, a
  version and a file (or a GitHub URL), and is refused unless its
  project is in root's allow list and the owner taps Apply (section 23,
  T26). A commit never chooses the source plugin or its base: the
  `source` and `base` of the project's allow entry do, which only root
  writes, and `instances.toml` has no such key. A URL for a project
  whose entry names another source or base is refused. Root can edit
the allow entry between the question and the tap; Apply then uses the
new source, but the recipe must still have the pinned SHA-256 and the
signer of the entry. The source of
  the catalog passes the checks of each call (section 27) before it
  runs, as root. The release itself never chooses the ref.
- **A network attacker or a redirect.** source-github uses TLS 1.2 or
  newer with no proxy (`pullgate update` uses the proxy of
  `https_proxy`, as curl did before: TLS, the SHA-256 and the
  attestation still hold), and a redirect must stay on HTTPS, at most 5. A
  test server on plain http is only `127.0.0.1`, with a warning.
- **A source with root's power.** `fetch` writes into a folder of root,
  so a source of the catalog runs `fetch` as root, like the downloads
  before. A hostile source of the catalog therefore has root's power on
  the host: it is inside the trust boundary, like a verifier (T35) and
  the catalog itself (T32). Only the owner on the command line names one
  (`recipe fetch --source`), the allow entry of a manager, or the
  record `NAME.recipe` that root wrote from that entry (`recipe update`,
  `recipe use`, T23); a commit, a recipe or `instances.toml`
  cannot. A plugin of pullgate itself is pinned to the running binary.
- **The GitHub API.** source-github asks the API for the files of a
  release. It sends no token, so nothing secret leaves the host; the API
  allows 60 requests an hour for each IP address, so a host behind a
  busy address may be refused for a while (a failure, nothing written).

**What is left.** A hostile source of the catalog runs as root. Add only
sources that you trust as much as root.

### T38. The host check and its heartbeat (`[host_check]`)

The host check (DESIGN.md section 32) runs a command of root, as root,
after every apply, after a boot and on a timer, with no tap, and pings an
optional heartbeat URL. The risks:

- **A commit turns off or weakens the check that watches it.** The table,
  the program and the URL files are named only in root's
  `listener.toml`, never in a repo or an instance config. A commit
  cannot change them by itself (rule 1). An approved apply can (T5): see
  the limit there.
- **A mistake in the check changes the host.** It runs in
  `pullgate-host-check.service` or `pullgate-host-check@.service`, with
  the sandbox of the drift unit (T31): a read-only file system, no
  `CAP_SYS_ADMIN`, no mount calls. Only its own folder
  (`/var/lib/pullgate/_host`) and its outbox can be written; no
  `state.json`, no inbox, no clone. A test checks the unit files, and the
  CI test of the real units runs a check that tries to write `/etc`, a
  `state.json` and an inbox: each try fails. As with drift, a command
  that asks a daemon over its socket to change something is not stopped:
  a host check must only read. The fixed `--prepare` step runs outside
  the sandbox (`ExecStartPre=+`); it makes two folders and the missing
  lock files of the instances, and runs nothing of the owner.
- **The check blocks, skips or changes an apply.** The apply saves its
  state, events and result first; the host check runs after that, and
  its result is only a line of the message. It never rolls back, holds
  or pauses. A check that hangs is killed after `timeout`, and the apply
  waits at most `timeout` plus 2 minutes for its unit, then sends its
  message with "no result" (and the timer sends the result later). A
  timer run never runs during an apply: it takes each instance lock with
  no wait and skips the run when one is busy or has no lock file, so an apply waits for a
  timer run at most `timeout` (at most 25 minutes). A tap that waits so
  past the time limit of its question is refused as expired: the gate
  fails closed. The host lines are cut so
  that the message of the apply stays one Telegram message.
- **Root's data in the output.** As drift (T31): the output goes to an
  outbox that the listener user can read, and to Telegram. The docs say:
  print names, never the content of a host file.
- **Too many notices.** One notice per change of the result, one "OK
  again", at most `notices_per_day` in 24 hours.
- **The heartbeat URL is a secret.** Whoever has it can send "OK" pings
  and hide a dead host. It lives in a file of root, mode 0600, that is
  checked (owner, mode, not a symlink, safe folders) before each read.
  It never goes to the journal, a log, the record, `status`, `doctor`,
  `/doctor` or Telegram, and no error holds it: the HTTP client's error
  holds the whole URL, so it is never logged; the journal gets only the
  host name and a fixed text. Only `https://` is accepted, no redirect is
  followed (a redirect could send the secret path to another host), and
  no proxy from the environment is used. Nothing of the host and nothing
  of the check output is sent.
- **A false "alive".** The heartbeat is pinged only after exit 0 while
  the listener unit is active and its alive file is fresh and from this
  boot. The boot is seen by the clock: when a host without a hardware
  clock starts with a clock that is behind, an alive file from before the
  boot can count until it is 10 minutes old. A listener
  that was taken over (T2) can keep its alive file fresh and drop the
  notices; it could hide problems from the owner in other ways already.
  The check itself runs as root and does not trust the listener for its
  result. A host that is down, or a pullgate that no longer runs, stops
  the pings, and the outside watcher alerts.
- **A failed ping.** It is only logged; the watcher alerts on the
  silence anyway. It never changes a run or an apply.
- **The channel and the folder `_host`.** `pullgate channel-exec` lets the
  first channel see the spool folder `_host`, and only when `listener.toml`
  has a `[host_check]` table (the `host_check` field of the serve data).
  A channel after the first never gets it. Root
  writes notices and the answers to `/host` there, and reads only the
  request of `/host` (T18b): no inbox and no receipt of `_host` is ever
  read. `_host` is not an instance name, so nothing can be approved
  through it.

**What is left.** An approved apply can change or remove `[host_check]`,
its program, its URL files or its units (T5). The host check makes
silence visible only with the heartbeat, which the owner sets up outside
the host.

### T39. A reboot from Telegram (`/reboot`)

`/reboot` (DESIGN.md section 33) lets an approver reboot the host with a
question and a tap. A reboot changes no file, but it stops every service
of the host for a while. The risks:

- **Someone who may not reboot asks or taps.** Only an `[[approver]]` of
  root's `listener.toml` with `reboot = true` counts, on its own channel.
  The flag is off by default; only the owner gets it (the owner of the
  old keys, and the owner that bootstrap pairs).
  The listener drops strangers early, but root checks the flag again for
  each request and each tap, with `listener.toml` read again under the
  lock of the updates, and once more right before the reboot, when it holds
  every lock. So the flag of a config that the apply of the config instance
  puts back (DESIGN.md section 38) never counts. A tap of anyone else leaves
  the question open.
- **A listener that was taken over** (T2), or a channel plugin user with
  an approver that has the flag, can write a `/reboot` request, read the
  question with its code from the outbox, and write "Reboot now" for
  that approver. At the level `chat` root believes the channel about who
  tapped (as for every question). Unlike an instance question (which
  needs a new commit) or an update question (which needs a new signed
  release), the reboot question can be asked at any time. So such a
  process can reboot the host with no person: at most once in 10 minutes
  and at most 3 times in 24 hours (root's own count, in its state). It
  can never name the command, change the locks, or reboot during an
  apply.
- **The request names a command, or carries text.** The listener writes
  only `{"command":"reboot","approvers":[ID]}` in
  `_reboot/check/request`, the fixed form of every request. Root takes
  only that command in that spool, in that exact form; any other
  command, file name or key is removed and logged. Nothing of the
  message (no words after `/reboot`, no edit, no other chat) is used.
- **The reboot command comes from somewhere else.** It is
  `[reboot] command` of root's `listener.toml`, else `systemctl reboot`
  in root's code: an argv list, no shell, a program that is a gate file,
  with a fixed `PATH`. A commit, a recipe or an instance config cannot
  set it, change it, or turn `/reboot` on (rule 1). An approved apply
  can change `listener.toml` (T5); the command of a change that is put back
  never runs, and root runs only the command that the question showed: when
  it changed since, or the question is of a version that kept no command, root
  refuses the reboot. The question shows the whole command, with quotes where
  an argument could be read as two. When it does not fit, nothing is asked: a
  command with a harmless start and its end cut off would get a tap that it
  should not get.
- **A reboot cuts an apply.** Root takes the lock of every instance of
  the host (of `listener.toml`, of each instance config, and of each
  state folder), of the adds, of the updates and of the host check; it waits at most
  5 minutes, then refuses. An apply in progress, cut off, or staged for a
  boot refuses the reboot too. Root keeps the locks until the shutdown
  stops it. The lock file of an instance that never ran is made first, so
  its first run waits too. One gap remains, and the state of the cut
  apply holds it (T10), as after a power loss: an apply unit that was
  already waiting for its lock can get it after the shutdown stopped
  root, with its context cancelled.
- **Reboot loops and old taps.** Root asks at most once in 10 minutes,
  starts at most one reboot in 10 minutes, and at most 3 in 24 hours. The question expires after 10
  minutes, and its code works once: the code is gone before the reboot,
  so a tap that comes after the boot is refused. The notice "A reboot is
  needed" is off by default, comes at most once a day, and its button
  only writes the same request as `/reboot`: root asks again.
- **An update that goes back.** When its program was replaced after its start,
  also in the first moment, `pullgate reboot` takes and writes nothing: the
  installed version could not read its state, and `/reboot` would not work any
  more. How it was started tells it, and a rename does not change that.
- **A false "Up again", or none.** "Up again" needs a marker that root
  wrote before the command, with a boot ID that differs from the
  current one. A failed command removes the marker and says so; a host
  that stays up is reported after 5 minutes. If the host does not come
  back, pullgate cannot report it; the heartbeat of the host check
  (T38) is the outside alarm.
- **The level `signed`.** A host at the level `signed` refuses `/reboot`
  for now: a reboot with a passkey signature is not built, and a chat tap
  must not be enough there.
- **Root's data in the messages.** The question and "Up again" show the
  host name, the instance names and states, the uptime, the package
  names of `/run/reboot-required.pkgs` (cleaned, cut and escaped), the
  reboot command of `listener.toml`, and the lines of the host check, as
  its own notices do (T38). Nothing else of the host.

**What is left.** An approver with `reboot = true` (or a stolen
Telegram account of one, or a listener that was taken over) can stop the
host's services for the time of a reboot, at most 3 times in 24 hours.
The owner of the old keys gets the flag with this version, and `/update`
enables the new units: set `reboot = false` for that approver (in the new
form of `listener.toml`) to turn `/reboot` off. Give the flag only to
people who may do that.

### T40. An add of an instance from Telegram (`/add`)

`/add` (DESIGN.md section 34) adds an instance from a checked recipe
after a question and a tap. Its setup and its apply run as root, so an
add is worth as much as an update of pullgate.

- **Someone who may not add asks or taps.** Only an `[[approver]]` of
  root's `listener.toml` with `update = true` counts, on its own channel.
  The listener drops the others early; root checks the flag again for
  each request and each tap, with `listener.toml` read again under the
  lock of the updates. A tap of anyone else leaves the question open.
- **A tap with the rights of a config that goes away again.** The apply of
  the config instance (T44) writes a new `listener.toml`, looks at the host
  with doctor, and may put the old file back. It holds the lock of the
  updates all that time. So root reads who may approve, and `[add]`, only
  under that lock, and waits for it before it takes a request or a tap. When
  the lock does not come free, nothing is taken. Right before the first
  write of an approved add, root reads both once more under the lock: an
  approver who lost the flag in the meantime adds nothing.
- **The message names the instance, the recipe or the repo.** With the
  opt-in `[add] telegram` off (the default), it cannot. The listener
  writes only `{"command":"add","approvers":[ID]}` in
  `_add/check/request`; `/add` with words writes nothing. Root takes
  only that command in that spool, and does not read the spool file of
  `/add` with fields while its own switch is off. Every field of the add
  comes from a request file of root in `/etc/pullgate/add`: a regular
  file of root, not a link, that group and others cannot write, in
  folders that pass rule 6, at most 4096 bytes, strict TOML with no
  unknown key. Who can write there is root already.
- **The opt-in `/add` with fields.** When root turns `[add] telegram` on,
  the chat can name the fields, so whoever controls the Telegram account
  of an approver with `update = true` can ask for an add of a recipe of an
  allowed project, and can also tap Apply. That is root code from a
  release that matches its pinned SHA-256 and passes verify-gh for a
  project and signer workflow in root's `telegram_allow`: the same power
  as a writer of a manager's host repo plus the tap (T26). This is why it
  is off by default, and why the project list is root's and is exact.
  What still holds: the switch and the list are only in root's
  `listener.toml` (no commit changes them, also not one of the config instance:
  T44); root checks
  them again when it takes the request and again at Apply; the fields go
  through the parser, the size limit and the name checks of a request
  file; a refused one is removed and never kept; the question starts
  with a fixed `⚠ asked from the chat` line, so the owner sees that the
  fields did not come from root; and every check before the question
  (SHA-256, verify-gh, the template) and every limit still runs. A
  request from the chat may not name `deploy_key`, `known_hosts` or a
  local repo (`/path`, `file://`): they are paths of root's files, and a
  chat must never make root read a file or a repo of its choice (an
  error or a question could show it). Only a request file of root names
  them. `[add] test_server`, a switch of root for tests only that doctor
  notes, allows a local repo from the chat. The bot token alone
  cannot send as an approver (T1): Telegram sets the sender. A listener
  that was taken over (T2) can write such a request with the switch on,
  but it cannot do more than with the switch off plus naming an allowed
  recipe: root still asks, and a question with the chat line still
  needs the tap.
- **A listener that was taken over** (T2), or a channel plugin user with
  an approver that has the flag, can write `/add`, read the question with
  its code from the outbox, and write Apply for that approver. So such a
  process can add an instance that root asked about, with no person. It
  cannot choose what: the request is root's, the recipe must match the
  pinned SHA-256 and pass verify-gh for its repo and signer workflow, and
  the code works once. Root asks at most 6 add questions in 24 hours,
  and checks at most 24 requests (a download and verify-gh each).
- **The request or the recipe changes after the question.** At Apply,
  root reads the request again: the SHA-256 of its content must be the
  one of the question, and the name must still be free. A `known_hosts`
  file of the request must be a safe file of root, and have the same
  content as at the question. The recipe is
  fetched again and must match the pinned SHA-256 and pass verify-gh
  (section 20). A change adds nothing.
- **A hostile recipe or a hostile repo.** The same as a recipe of
  `bootstrap --recipe` (T20, T35) and an instance's own commits (T3, T5):
  the question shows the recipe, its version, its SHA-256 and what
  verify-gh checked, and says that its setup and apply run as root. The
  owner decides. Each commit of the new instance is asked again, as for
  any instance.
- **The name or the folder of another instance.** Root refuses a name
  with a config, a recipe record, an entry in `listener.toml`, or a state
  or spool folder left from an old instance, and a repo and folder that
  another instance uses (or holds), with the URL forms of one repo
  counted as one. It refuses a name whose `NAME.known_hosts` another
  instance uses (the add writes that file), and one whose check user
  would be the user of a channel (as every way to add an instance, T21).
  At Apply the instance must still be new, checked again
  right before the setup of the recipe runs. Two adds of the same name
  at the same moment (`/add` and a manager) are not locked against each
  other: a window remains while the first one runs its setup, before it
  writes `NAME.toml`.
- **A replace of an instance that is there** (`replace = true`). It takes
  away commands and settings that root chose, for example a check, a
  health command or a watch list, so the tap may make an instance weaker.
  Only a request file of root can ask for it: a request from the chat with
  `replace` is refused, whatever `[add]` says. The repo, branch and folder
  must be exactly those of the instance, so a replace never points an
  instance at another repo; its key, host keys, check user, approvers and
  level stay, so it never widens who may approve. The question names every
  command and setting that goes away, or is not asked. Apply is bound to
  the SHA-256 of the old config, of its host keys and of the new config
  that the question showed: a config that changed since is not replaced,
  and a recipe that makes another one now is refused before its setup. Root holds the lock of the instance, and a run or an apply
  that read the old config before it got the lock ends and starts again,
  so no commit is asked with the old check and applied by a mix. It waits
  for an open question, and removes older codes that have not expired
  before the setup runs. Any step that fails leaves the old config, or
  puts it back; after a kill, the next start does. *Left:* the
  setup of the recipe runs as root before that, and what it did is not
  undone; and after a kill the new config may count, before doctor
  looked at it, until that next start. A question it asks in that time
  keeps it in place. The question sends the old commands with their arguments to
  the chat. Root hides an argument that looks like a secret, but it cannot
  know every form, and the journal gets neither config: a secret does not belong in a command.
- **The deploy key.** Root makes `NAME.key` for the question only when
  the request names no shared key, shows only its public line, and tells
  the owner to add it read-only. Skip and expiry remove it only when it
  is still the same file (its SHA-256) and no `NAME.toml` uses it; a key
  that was there is never removed. The private key never leaves the host.
  A `NAME.key.pub` that is a link is refused: bootstrap prints that file
  in its log, and the link could lead to the private key.
- **A secret in a URL.** A request with a repo or recipe URL that may
  hold a password or a token is refused, and no message, log or state
  shows the URL.
- **Old taps and loops.** One question at a time, for one hour; its code
  works once. A skipped or failed request is not asked again by the
  timer until its file changes; `/add` asks again, at most once a minute.
- **The level `signed`.** A host at the level `signed` asks nothing: an
  add with a passkey signature is not built, and a chat tap must not be
  enough there.
- **Root's data in the messages.** The question shows the host name, the
  request path, the recipe URL and file, its SHA-256, the repo URL,
  branch and folder, and the public deploy key line. A replace also shows
  the old commands and the settings that change. Nothing else of the
  host. A failure shows the error of the step, as bootstrap prints it.

**What is left.** An approver with `update = true` (or a stolen Telegram
account of one, or a listener that was taken over) can add an instance
that root wrote a request for. With the opt-in on, they can also add one
from any release of a project in `telegram_allow`: list only projects you
trust as much as root, and keep the opt-in off when a request file is
enough. Leave no request in `/etc/pullgate/add`
that should not be added; the `.done` files are the record of what was.

### T41. The config of a host in git (`pullgate config check`)

*Attack.* The config of the host is copied to a folder of a repo
(DESIGN.md section 35). A secret goes into git with it. Or the folder has a
config that the host would refuse, or read in another way than the reviewer.

*Defense.* The folder holds paths of secrets, never a secret: `pullgate
config check` refuses the forms of well-known tokens and keys anywhere in
the text, a key with the name of a secret whose value is no path, and a long
text of mixed letters and digits that looks random. It does so before the
parser of a config runs, and never prints the value. A long value that it
lets pass (hex, base64, a URL) is left out of every error, so the log of a
CI run does not show it either. The other checks are the
code of the host's loaders, so a config means the same in both places, and
an unknown file or key is an error. The command only reads the folder.
An ordinary run of the gate does not read the folder: rule 1 stays as it is.
Only root, by hand, sets up a host from it (T42). The config instance, which
changes a host from it with a tap, is switched off in this version (T44).

*Left.* The scan cannot know every form of a secret: a short password under
a harmless name passes, and so does a token of only hex digits, which looks
like a hash. A secret that was committed once is in the history:
make a new one. The folder shows the setup of the gate (who may approve,
what is watched, which commands run) to everybody who can read the repo:
use a private repo.

### T42. A new host from a folder that somebody else changed (`bootstrap --from-repo`)

*Attack.* Somebody who can push to the host repo, but not approve, changes
the folder before the owner sets up a host from it (DESIGN.md section 36):
their own ID as approver, `mode = "auto"`, a recipe or a plugin of their own,
a `host_check` that runs their command as root.

*Defense.* The command runs only when root starts it on the host. Before
anything that the folder names runs, it prints the commit, every setting of
the folder, and again the ones that matter most: the commands of root, the
check that runs before a tap and its user, the recipes with their SHA-256,
the plugins with their environment, and the approvers. A command never runs as
the account of a person: a user that exists must be a system user. The
owner confirms with the one-time code, which shows only on the terminal, or
with `yes` or `--commit SHA` when the host is paired already. The account
that sends the code must be an approver with `update = true` in the folder,
and a private `chat_id` must be its chat: a folder where the attacker
replaced the owner sets up nothing. `mode = "auto"` needs a flag on the
command line. A recipe passes the checks of a download (section 19 of
DESIGN.md) and its pinned hash; a plugin has the pinned hash of the catalog.
On a host that has a config, a folder that differs changes nothing: the
command cannot be used to weaken a gate.

*Left.* The attacker can add a second approver, a recipe or a command next
to the good ones. Only the printed list shows it: the owner must read it, or
read the commit and give `--commit`. The folder does not hold the settings of
a recipe (`/etc/pullgate-recipes/NAME`): without them its setup writes the
defaults, which may check less than the old host did. The list has a ⚠ for
that. Users with the names of the folder are
made before the confirmation; they have no shell and no password. A copy of
the key of the host repo is the key of each instance of the same repo: it can
only read that repo.

### T43. A change of the gate that looks harmless in git (`config diff`)

*Attack.* A pull request to the host repo changes a key that guards the gate,
hidden in a long diff: a moved table, a new approver between others, a value
with control characters, or a removed key whose default is weaker.

*Defense.* `pullgate config diff` (DESIGN.md section 37) reads both versions
with the parser of the host and prints one line per key that differs, old and
new value whole, with an escape for each character that is not plain ASCII. `⚠ GATE` marks every key
but those on a short list of harmless ones, so a new or unknown key is marked.
A removed key has a line too. A higher version of a recipe has no mark only when
the source, the project and the file name stay the same. A command has its
own line: it has no mark only when it runs the same files of the recipe with
the same arguments.

*Left.* It shows, it does not stop: it is a help for the reviewer of the pull
request, and no host runs it. A new version of a recipe can do anything as
root: its release notes and its diff need their own review. A key that is not
set shows no default.

### T44. A commit that changes the gate through the config instance

**Switched off in this version: this part is not finished.** Every host refuses
an instance config with `[config]`, so no commit has this way to the gate
(DESIGN.md section 38). The rest says how it is guarded when it is on.

*Attack.* The config instance (DESIGN.md section 38) writes the gate files
from a folder of the host repo. Somebody who can push there tries to make
themselves an approver, to turn off a tap or a warning, or to hide such a
change between others. Or they wait for one tap by mistake.

*Defense.* Nothing changes without a tap of an approver with `update = true`,
on a question that has one line per changed key, old and new value whole, the
ones of the gate first and with `⚠ GATE`. A question that cannot show all of
them is not sent. The commit is compared with the host as it is. The tap is
bound to that state of the host and to the lines that the question showed: when
root finds others, it applies nothing.

What the config instance refuses, whatever the question showed (a tap on a
new command is still root on the host; see *Left*):
- let a new account or a new chat approve, put another account under the name
  of an approver, or let an account reboot the host. It needs root on the
  host, who runs a pairing for this exact commit, and a one-time code from
  the account. A name with a passkey keeps its account in any case;
- change what speaks for an approver: a channel, its plugin, its bot, a
  passkey, or a lower approval level;
- change what the chat may do on the host: `[add]` (T40) and `[reboot]` (T39);
- turn an instance to `auto`, or change a key of the gate of an instance that
  is in `auto` mode;
- empty a watch list or replace all of it in one commit, or weaken the host
  check or its heartbeat;
- add or change a sink that may get a secret, when no sink of the host has the
  same plugin, secret file and settings. A plugin that pullgate does not ship
  always counts, because only it knows which files it reads. The same for an
  `allow` entry of a manager with a release source that pullgate does not ship
  and another base;
- name a system user: change `plugins.toml` or a `check_user`. The secret file
  of a sink stays on the host when the sink and its plugin go, and so does its
  user. Else one commit could remove them, and a later one give the user to a
  check, which runs code of a commit before a tap, or to another plugin. The
  host cannot know who had a user before, so it does not try: only root names
  users, by hand;
- change the config instance itself, which has these rules, `[updates]`, or add
  and remove instances and recipes;
- change a key that has no decision in pullgate's own table of all keys
  (DESIGN.md section 38). A new key is refused until somebody decides.

Root's file can allow a change of `auto` mode, of a watch list and of the host
check: the first two by the name of the instance,
and the host check with a key of its own. A secret in the
folder is refused before a parser runs.

The owner reads the reason of a refusal, and it can hold a value of the commit.
Such a value starts no line, so a line that starts with `Fix: ` is always from
pullgate; in the middle of a line, a value can still hold that text. A
`check_user` that is not a plain name is in no command to run.

The check user decides what is asked, but not what is applied: root reads
the tree and its own files again, with the same code. The check is pullgate's
own binary, which reads TOML as data, and its user runs no other code. If it
showed wrong lines all the same, root's own lines are not the ones that the tap
is bound to, and nothing is applied. The view gives the check user the config of the host; it has
no secrets, and root scans it before it writes it.

The change is whole or not there: the old files are in a journal before the
first write, and the journal stays until `pullgate doctor` found no new problem
and `health` passed. A failure of `apply` or `health`, a
timeout, a crash or a reboot puts them back before any instance asks, applies
or looks for a drift again. This holds also for a program that read the new
config before it went back: root looks for the journal under the lock of the
instance, and then compares the files. An approval of the `auto` mode counts
only when the mode is `auto` at the moment of the apply. A command that writes
a config (`bootstrap`, `recipe update`, `approver` and others) compares it
under the lock of the updates, so it never undoes a change that was approved
while it ran. It also writes nothing when an update replaced its program. The
apply can wait some minutes for a lock. So it
compares the host with the question again after the wait, and each file once
more just before it replaces it: a change that root made in the meantime is not
lost (see *Left* for the last moment). It also stops when
an update replaced pullgate while it waited. An
open question of an instance whose config changes is dropped: its code would
apply a commit that the old config checked. The count of failed tries stays.
When the host crashes just after `health` passed, the new config stays: it is
whole and checked, and the instance pauses until a person looked.

*Left.* The tap is still what decides about the rest: a commit can name another
command that runs as root (which can read each secret of the host),
another `url` of an instance in `ask` mode, or a wider `allow`. Each has its `⚠ GATE` line; the owner must read
it. One approver can remove another one, or give them `update = true`, with one
tap. A line for a key that does not guard the gate starts with `⚠` too; the
word `GATE` tells them apart. After a new `chat_id`, the message with the result
may not arrive in the old chat.
After a commit removed a sink, its secret file is still on the host. No commit
gives its user another program, but root can by mistake. So remove the file by
hand too, and the user when no plugin has it.
Two commits, one after the other, can replace a watch list: the first adds a
pattern, the second removes the old ones. Each has its tap and its `⚠ GATE`
line with the old and the new list.
Between the last look at a file and the rename that replaces it is a moment
with no lock: an edit of root exactly then is lost. An editor holds no lock of
pullgate, so do not edit `/etc/pullgate` while an apply of the config instance
runs.
Between a crash and the first run after the boot, the listener may run with
the new `listener.toml`, and the host check and the sinks with their new
config: the owner approved them, but doctor did not check them.
The sinks (`pullgate deliver`), the host check and a `recipe fetch` by hand
take no such lock. They may use a plugin or a setting of a config once that
goes back a moment later. They approve nothing and write no config.
A compromised listener can approve such a commit as it can any other
(T2); the level `signed` stops that, and the config instance must have it when
any instance has it.

## 6. Out of scope

- An attacker who is root on the host.
- A program that a command runs and that pullgate did not check (for
  example a tool that `apply` calls by name). The owner writes `apply`.
- An attacker who controls the owner's Telegram account. (With the
  opt-in `[add] telegram` on, such an attacker can add an instance from
  an allowed project: T40.)
- A bad change that the owner approves on purpose.
- Signed commits (planned later).

## Windows

The Windows file check rejects untrusted owners, missing or null DACLs,
access grants to other SIDs, unknown ACE types, final reparse points and
files with multiple hard links. A caller must first establish that an
untrusted local user cannot replace or redirect parent directories.

Machine-scope DPAPI protects a token blob taken off the machine. Any
account on the machine that obtains the blob may decrypt it. The ACL
therefore protects the blob from other users. SYSTEM and Administrators
are trusted.

Windows state reads reject a file with a wider ACL or multiple hard
links. The Windows state layer assumes the caller has validated the
ancestors of the state directory. A failed lock or failed write must
stop the operation before it applies a commit.

Windows export refuses backslashes, device names, alternate data
streams, and characters used in shortened aliases. The Windows Git
helper handles local repositories under the protected root and SSH
with pinned host keys. The caller must supply Git from an administrator-controlled install.
pullgate checks the ACLs of `cmd\git.exe`, `usr\bin\ssh.exe` and the
folders above them. It trusts the ACLs of the rest of the Git install
(`mingw64\bin`, `usr\bin` and their DLLs), which SYSTEM also runs. The
default Program Files ACL lets only administrators write there; an
administrator who widens it gives SYSTEM code to whoever can write.

The Windows config rejects automatic apply.
The token reader accepts only a DPAPI blob from a protected file.
Plaintext tokens are refused.

The Windows agent and its listener run as SYSTEM, in one Task Scheduler
task. Unlike the Linux listener, the Windows listener is part of the
trusted gate. Code execution in that process gives SYSTEM access. A
stolen bot token alone still cannot send a tap as the configured owner
or select a SHA outside the gate's open question.

The Windows agent verifies the system paths that contain ProgramData
and Git. Ordinary users may have read access to system paths and may
create their own children in ProgramData. The ACL check rejects grants
that allow them to replace existing protected entries. The system path
check accepts hard-linked system files because NTFS enforces their ACL
under every name. Managed gate files still require one link. An apply or
health script must be under the protected root, and also a check or
summary script. The approval still names one full SHA from the gate's own
state.

**`apply` and `health` on Windows** run as SYSTEM and get a fixed list of
variables (DESIGN.md, "Windows", "`apply` and `health`"). The values come
from Windows, not from the environment of the agent. `PATH` has only folders
that administrators can change. `TEMP` is a new folder for each run that only
SYSTEM and Administrators can use: in the open `%SystemRoot%\Temp`, a user of
the PC could make a folder with a known name first, and SYSTEM would run what
is in it. Every user can also create folders in `%ProgramData%`, so a script
must not trust a folder there that it did not make or check.

**`check` and `summary` on Windows** read files that nobody approved yet
(DESIGN.md, "Windows", "`check` and `summary`"). The commit may be hostile,
so a script that runs or parses a file of it may be taken over. Then:

- *It has no rights to take.* It runs under a virtual account that exists
  only for this run, not under SYSTEM. The token has no administrator
  group, no privilege that helps to become another user (such as
  `SeImpersonatePrivilege`), and low integrity. Only the groups that
  every user has (such as Users) and those of the logon itself stay on.
  Every other group, such as Performance Log Users, only denies. The agent
  checks the token before it uses it. No account, or a token with more rights: the command
  does not run, and nothing is asked.
- *It cannot read the bot token, the deploy key, the configs, the state or
  the spool.* Their ACL has no entry for it, and pullgate adds none: the
  account gets copies of the trees and of the script in its own folder.
- *It cannot change what is applied.* It can only read its copies, and the
  apply uses its own export.
- *It cannot stay.* The job ends its processes, and the agent ends every
  process of its SID after that. It cannot delay the end of a run with an
  output that stays open: there is a limit, and then the run failed. A
  scheduled task or another job that it left with a service of Windows would
  belong to a SID that never logs on again. A process that such a service
  starts for it only after that is not ended; it has the same few rights.
- *It has no name in the network.* On a PC in a domain, where it might get
  the one of the PC, the commands do not run.
- *It can lie in its own output*, as on Linux: a summary that a commit took
  over can show wrong lines. The other parts of the question come from the
  agent.
- *What stays open.* It can read what every user of the PC can read, use the
  network, and fill the disk through its `work` folder until the run ends. A bug
  in the Windows kernel gives it the PC; the wall is the one between two
  users of Windows, as on Linux.

**`/update` on Windows** (T20; DESIGN.md, "Windows", "`/update`"):

- *A bad binary.* The running version does the checks of T20 before the
  question and again after the tap (SHA-256, attestation with the policy
  built into it, the SHA-256 of the question). It uses the bytes that it
  checked. There is no key to skip a check. No code of the release runs
  before the tap.
- *A swap of a checked file.* The files, the staged binaries and the
  state are in the protected folder, which only SYSTEM and Administrators
  can change. A download first goes to a new folder with the same ACL in
  the Temp folder of Windows. The update task checks the SHA-256 of the
  staged files against the state before it uses them.
- *The update task* runs as SYSTEM, as the agent does. Its program is the
  old binary in the protected folder, with fixed arguments. Only an
  administrator can change the task. It acts only on an update that the
  agent wrote to its state after a tap and after every check.
- *A new version that does not work.* The old binary comes back when the
  new agent does not start, or ends within 10 seconds. A new version that
  starts but has another fault stays, as on Linux.
- *A stopped gate.* An update stops the agent for some seconds. It waits
  for a running apply first. While no agent runs, nothing is applied.
- *The fake release server of tests* (`[updates] test_server`) can only be
  on 127.0.0.1 and only an administrator can set it. The attestation check
  stays.

## macOS

The threats and answers are those of Linux, with these differences
(DESIGN.md, "macOS"):

- *The listener* (T2) runs as its own user, `_pullgate`, and holds the bot
  token, as on Linux. It has no systemd sandbox around it: a listener that is
  taken over can read what every user of the Mac can read, and use the
  network. It cannot read the token file, the deploy key or the state of
  root, and it cannot select a commit. It gets the token through a pipe.
- *A hostile commit in `check` or `summary`* (T3) gets the rights of
  `_pullgatecheck`, a user that owns nothing. The only wall is the one
  between two users of macOS. It can use the network, and take memory and
  processes until its time limit. All its processes are killed at the end. A
  `cron` or `at` job that it made for its user can start again later, with
  the same few rights, and could disturb a later check, as with the default
  sandbox on Linux.
- *Files that others can change* (T4, T14): an ACL can give rights that the
  mode does not show, and a volume can ignore owners. Both are refused.
- *A git that another user can change* would run as root. pullgate takes git
  only from folders where only root can write, never from Homebrew. It
  checks the program and the folders above it, and trusts the rest of that
  install (its libraries and helper programs). For a git that was
  built from source, this is also each library that it was linked with, in
  any folder. The README has the build options that use no library of
  Homebrew.
- *An apply that leaves something running* (T3): the process group is
  killed, but macOS has no cgroup. A process that left the group lives on, as
  root. The owner writes `apply`, so this is a fault and no attack; but a
  commit that `apply` runs code of can use it, as it can use everything else
  that root can do.
- *Another administrator of the Mac* can become root with `sudo`, and is
  trusted as root is.
- *The setup* (T21) pairs with the same one-time code as `pullgate
  bootstrap`. No option sets an owner ID or another server of Telegram.
- *A swapped release* (T17): `install-macos.sh` makes the checks of
  `install.sh`: SHA-256, build attestation, version. With `--sha256`, for a
  Mac where gh does not run, the owner answers for the attestation. The
  script itself comes over HTTPS from the repo, as on Linux: read it first.
- *`/update`* (T20; DESIGN.md, "macOS", "`/update`") has the answers of
  Windows: the old version checks the new one before the question and again
  after the tap, uses the bytes that it checked, and runs no code of the
  release before the tap. The staged files, the state and the kept gh are in
  folders where only root can write. The update job runs as root, as the
  agent does, from the copy of the old binary, and acts only on an update that
  the agent wrote to its state after a tap. Only root can change the job. A
  new version whose agent or listener does not stay up goes back; one with
  another fault stays.
- *A new release on a Mac that cannot check it* (macOS 10.15 and 11, or no
  gh): only its version number is shown, as GitHub gives it over HTTPS. It is
  never offered or downloaded, and the message says that it was not checked.
  Somebody who controls that answer could name a version that does not exist;
  `install-macos.sh` still checks what it installs.
- *The kept gh* is as old as the last run of `install-macos.sh`. An old one
  can refuse a good release, but accepts no false one that the release
  policy in pullgate refuses. pullgate refuses a gh older than 2.93.0.
- *The patch of Go* in the Intel build touches the TLS check. macOS still
  decides if a chain is good; the patch only changes how Go gets its
  certificates for the check of the host name. A build stops when Go changes
  these files, and CI runs Go's own tests of the check by macOS with the
  patch, on an Intel Mac. A fault here could let a false server take the bot
  token, see the code of a question and answer it as the owner. It still could
  not choose the commit: that needs a push to the repo.
- *macOS 10.15 and 11* get no security fixes from Apple any more. pullgate
  cannot protect a Mac whose system has known holes.

### T32. A hostile Flux repo (the `flux` recipe)

*Attack.* A commit takes the gate away: it adds the gated
`GitRepository` with `ref.branch` (Flux would apply it and follow the
branch), or a source that is not pinned (a branch, a tag, a chart range),
so the cluster changes later with no tap. Or it makes `kustomize build`
fetch or run something before the tap: a remote base, a plugin, an exec
function, Helm.

*Defense.* `check` runs as the check user with no kubeconfig. It reads
the kustomization files as data first, with keys folded to lower case as
kustomize reads them. It refuses unknown keys, URLs and paths kustomize
could read as a remote repo, absolute paths, paths out of the tree or not
in the commit, `helmCharts:` and plugins before `kustomize` reads them. `kustomize build` runs with no Helm, no plugins, no exec,
and `LoadRestrictionsRootOnly`. The built objects may not hold the gated
objects, any source that is not pinned, a `sourceRef` to a source outside
the repo or to the gated one, a Flux Operator object or an
`ExternalArtifact`, a `${…}` that `postBuild` could change in a name or a
Flux object, a SOPS object that is not a Secret or `ENC[…]` in a name or
a Flux object or a patch or a generator input, an apply policy that
keeps an unchecked object, a `${` that does not close in the same value
(Flux substitutes the YAML text, so it could take in the next fields), a
suspended source, a Flux kind it does not know, a document with `items:`,
YAML aliases,
non-ASCII keys, and a `.sourceignore`. `apply` does all
of it again as root before the patch, checks that each gated
`Kustomization` builds the checked path from the gated source with no
`spec.components`, `spec.patches`, `spec.targetNamespace`, name prefix or
suffix, and no `postBuild` variables from
an object of the repo, that the gated source is pinned to a commit and has no `spec.ignore`,
`spec.include`, `spec.sparseCheckout` or `spec.suspend`, that no gated
Kustomization is suspended, that the
instance config has no `[repo] dir`, that no other Kustomization or `HelmChart` of the
cluster reads the gated source, and that no `GitRepository` of
the build points to this same repo (it could pin a commit that the owner
never saw), and pins
the full SHA from pullgate. The summary shows where each new or changed
Flux object points (URL, commit, digest, version, path), so the owner can
judge a new source.

*Left.* Flux applies with its own `postBuild` substitution (from
variables kept outside the repo) and the SOPS decryption of Secrets in the
cluster, which the summary cannot show. Objects that
Flux already has from elsewhere (not in the repo) are not checked. The
content of another pinned source of the repo is not read by the rules: a
pin fixes it, but the owner must trust it. A chart version of a
`HelmRepository` is a name, not a pin of the content: the chart server
can publish it again. The service account can list all Kustomizations
and HelmCharts of the cluster, with their specs. A Flux `ArtifactGenerator`
on the gated source made by hand outside the repo is not found. The same-repo check compares
URLs as text, so a mirror of the repo under another path is not found. `apply` rebuilds as root with
network access; the rules above are what keeps it local. The
kubeconfig of the recipe can patch the gated `GitRepository`: whoever
gets root on the pullgate host can pin any commit of the branch.

### T33. A commit that reboots the host (`[commands] reboot`)

*Attack or accident.* A commit makes pullgate reboot the host, or it keeps
the instance waiting for a reboot that never comes. Or a hostile listener
(T2) or a stolen bot token tries to start a reboot.

*Defense.* A reboot needs `[commands] reboot` in the host config, which a
commit cannot change by itself (rule 1). Exit 10 of `apply` counts only
with it; without it, exit 10 is a normal failure. `apply` runs only after
a tap in `ask` mode, so in `ask` mode no commit reboots the host without
a tap. The listener and the bot token can only write approvals with a
code from root's state, as before (T2): they cannot run the reboot
command by other means. A taken-over listener can approve an open
question without the owner (T2 *Left*), and that apply may then end with
a reboot: the reboot has the same guarantees and limits as the apply. At
the staging root closes every other open question, so no tap waits to
apply after the boot. The boot ID comes from the kernel
(`/proc/sys/kernel/random/boot_id`), not from the repo or the listener,
and must be a UUID. During the phase `boot`, root applies nothing else:
`run` asks nothing, and every tap that comes in is dropped with a reply.
After one day with no reboot, a notice says so, and one more each day.
A reboot while the instance is paused or off runs no health, and a notice
says so. A re-apply after a drift
(DESIGN.md section 25) cannot end with a reboot: there, exit 10 is a
failure. Health after the boot checks the booted system, and a failure
rolls back or holds by `on_failure`, as any failed apply.

*Left.* In `auto` mode every commit is applied with no tap (DESIGN.md
section 13), so with `reboot` a push can reboot the host. `pullgate
doctor` prints a note for this. The reboot command runs as root and is
trusted like `apply`. A host that reboots by itself during the phase
`boot` (a power loss) runs health after that boot: that is safe, because
`apply` exits 10 only when the staged change is in place. pullgate cannot
see whether the boot loader booted the staged change: health must check
it (the `bootc` recipe checks the booted image digest).

*The `bootc` recipe.* The repo names one image by digest; the host's
`allowed_images` decides which image names it may boot, so a commit can
pick only another digest of an allowed image (rule 1), and a new name is
a `WARN: ` line. `check` reads one line as data and runs no bootc. With
`sigpolicy = true` (the default), `bootc switch` also needs the host's
signature policy (`/etc/containers/policy.json`) to accept the image, so a
digest that a push names but no trusted key signed is not staged. Without
a policy that demands signatures, the tap is the only check of what the
image holds. `/etc` and `/var` are kept across images: a rollback of the
image does not roll back data there. bootc's own
`bootc-fetch-apply-updates.timer` would follow a tag and reboot with no
tap: `setup` and `apply` refuse to run unless it is masked, disabled or
not there, and not active. A deployment that the recipe cannot read never
counts as the wanted image, and health fails when anything else is the
next boot. Image names
must name their registry host, so `registries.conf` never picks one. The reboot is for
the whole host: an apply of another instance that runs at the same time
is cut off, and that instance pauses (fail closed).

### T34. Promotion between environments (`[promotion]`)

*Attack or accident.* A commit is asked on the real host before it ran
well on the test host. Or someone makes GitHub say that it did.

*Defense.* The rule (DESIGN.md section 26) only removes questions: a
tip that is not promoted is not checked, not summarized and not asked. In
`ask` mode nothing is applied without a tap, as before. In `auto` mode a
commit is applied only when it is promoted; a faked `success` can make it
apply sooner than a real test would allow, but never a commit that the
instance would not apply without the block. No answer from the sink
(for sink-github: GitHub not reachable), a
timeout, a rate limit, a redirect, an answer larger than 64 KiB, an
answer that pullgate cannot read, or more pages than it reads: the tip
waits (fail closed). The rule uses the exact full SHA, `task = deploy`
and the environment `from`, and checks these again on each item of the
answer. pullgate counts the pages itself and never follows a url from
GitHub (no `Link` header, no redirect), so the token goes only to
`api_url`. Root never reads the token: `pullgate run` calls the operation
`promotion` of the sink (DESIGN.md sections 26 and 28), which runs as the
sink's user (`pullgate-sink`; root only for the old `[github]` block, as
its posts, T24). Root sends the settings, `from`, the SHA and its clock,
never the commit or a secret. Root does not trust the answer more than
GitHub's: a failed call, a timeout, output that is not one JSON object,
an unknown verdict, an `ok` without a time or with one more than 5
minutes after root's clock, and a `failure` without a time are all a
wait; root runs `min_age` itself, and cleans the reason and the alert
(and escapes the alert as HTML) before it shows them. sink-github shows GitHub's answer text nowhere (fixed text with the
HTTP code only), and the tests look for the fake token everywhere, also
after the promotion calls. A `failure` or an
`error` in `from` after the success removes the question from root's
state (the open one, and one that a newer commit replaced), so a tap on
it applies nothing. `pullgate apply` makes no promotion
call, so a GitHub outage never blocks a tap. A recipe template cannot set
the block.

*Left.*

- **Any token of the repo can post a false `success` in `from`.** A
  fine-grained token is for a repo, not for an environment, so the token
  of any host that posts to the repo can do it. In `ask` mode this only
  makes a question come sooner; in `auto` mode it can make a commit apply
  without the test. Give each host its own token, and use `auto` mode with
  `[promotion]` only when every host with a token of the repo is trusted
  as much as the real host.
- **Someone who can push to the repo can post a false `success` too**: a
  workflow on a pushed branch can get `deployments: write`, unless GitHub
  Actions or the environment `from` is restricted. So in `auto` mode
  `[promotion]` is no defense against a pusher; `auto` without the block
  applies every push anyway (DESIGN.md section 13).
- **A `failure` that the `from` host loses never reaches GitHub.** The
  `from` host's events go through its sink (T33), and some can be lost: a
  full queue, a crash between the state save and the queue write, an
  event that GitHub rejects, or 24 hours of failed tries. Rule 3 then
  cannot see the failure, and the real host may promote the commit; in
  `auto` mode it may apply it. The `from` host's `pullgate status` shows
  lost and dropped events.
- **The plugin of the sink decides when a commit is asked**, and in
  `auto` mode when it is applied. It can never make pullgate ask more
  than without the block. A plugin that lies can answer `ok` for any SHA,
  as a stolen token can on GitHub. Root installs the plugins and the
  catalog pins each one (DESIGN.md section 27), so a plugin is as trusted
  as the owner made it. It may be a plugin that pullgate does not ship,
  named in `[promotion] sink`, or, without `sink`, taken as the only one
  that is not sink-http (DESIGN.md section 26): then a change of the
  `[[sink]]` blocks can change which plugin decides. Use `[promotion]`
  only with a sink whose plugin you trust with that, and set `sink` when
  the instance has a sink that pullgate does not ship. The log lines
  "promoted" and "waiting for promotion", and `pullgate doctor`, name the
  sink.
- **GitHub, or anyone with a token, can hold promotion back** by posting
  a `failure` in `from`, or by being down. That is a denial: the owner
  sees it in `pullgate status` (`promotion: waiting: …`). In an emergency,
  root removes the block from `NAME.toml`.
- **A busy branch can wait for ever**, and a commit that the test host
  does not deploy (its check exits 3, or `[repo] dir` on the test host)
  is never promoted. DESIGN.md section 26 lists these limits.
- A tap that comes after a failure on GitHub, but before the next run
  checks it, still applies: the window is one run interval.
- A status of a deployment made more than 24 hours before the success is
  not read for rule 3.
