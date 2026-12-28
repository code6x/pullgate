# Working on pullgate

pullgate lets a Linux host pull a git repo by itself and apply one exact
commit only after its owner taps Apply on Telegram. Read
[DESIGN.md](DESIGN.md) and [THREAT-MODEL.md](THREAT-MODEL.md) before you
change code. They are the rules the code must follow. Before you add a
feature, read [docs/architecture.md](docs/architecture.md): it says what
goes into core and what goes into a recipe.

## Layout

- `cmd/pullgate/` - the one binary. Subcommands: `run`, `listen`, `apply`,
  `status`, `doctor`, `bootstrap`, `update`, `reboot`, `add`, `units`, `recipe`,
  `instances`, `approver`, `config`, `host-config`, `channel-wake`, `version`.
- `cmd/macos-build/` - a tool of CI and the release, not shipped: the patch
  of Go for the Intel build of macOS, and the check of its symbols. Its code
  is in `internal/macosbuild/` (docs/releasing.md, "The macOS builds").
- `cmd/gh-pin-check/` - a CI tool, not shipped: the monthly check of the
  gh that `install.sh` pins (`.github/workflows/gh-pin.yml`). Its code is
  in `internal/ghpin/`.
- `internal/` - one package per part. Packages do not import `cmd/`.
  - `internal/config/` - the instance and listener configs, and the checks
    of the files they name (DESIGN.md sections 4 and 5).
  - `internal/safedir/` - the check that no other user can write a
    directory (rule 6, DESIGN.md section 6).
  - `internal/gitx/` - git, run safely: the version check (git 2.32 or
    newer), fetch, ancestry, log, diff, and the export of a tree without
    filters (DESIGN.md section 6). `gitpath/` is the fixed list of folders
    where it finds git on Linux.
  - `internal/state/` - the state file, the lock and the pause file.
  - `internal/spool/` - the outbox and inbox files between root and the
    listener (DESIGN.md section 8).
  - `internal/telegram/` - a small Bot API client. The token never shows in
    an error.
  - `internal/listener/` - `pullgate listen` (DESIGN.md section 9).
  - `internal/message/` - the text of the messages: cleaning, the watch
    list, the cut to one message (DESIGN.md section 12).
  - `internal/gate/` - `run`, `apply` and `status` (DESIGN.md sections 7,
    9, 10, 13).
  - `internal/hostfolder/` - the folder of a git repo that holds the
    config of a host: its checks (`pullgate config check`) and the
    comparison of two folders (`pullgate config diff`; DESIGN.md sections
    35 and 37). No side effects.
  - `internal/hostconfig/` - the config instance (`pullgate host-config`):
    the rules of what a commit may change in `/etc/pullgate`, the pairing,
    the apply with its journal, and the restore (DESIGN.md section 38).
  - `internal/doctor/` - `pullgate doctor`: one line per check of the
    setup (DESIGN.md section 18).
  - `internal/bootstrap/` - `pullgate bootstrap`: the setup of a host and
    its instances, also from a recipe with `--recipe`, or all from a folder
    of its repo with `--from-repo` (DESIGN.md sections 17, 20 and 36).
  - `internal/pairing/` - the one-time code that finds the owner of a bot
    (DESIGN.md section 17), for `bootstrap`, `approver pair` and `setup` on
    macOS.
  - `internal/tty/` - the terminal: is it one, and its echo off.
  - `internal/macos/` - macOS: the launchd job, the system users, the log
    (DESIGN.md, "macOS"). The commands are `cmd/pullgate/*_darwin.go`.
  - `internal/recipe/recipetest/` - a fake release server and a fake gh,
    for tests.
  - `internal/ghkeep/` - the gh that checks a recipe when no gh is
    given: the host's `/usr/bin/gh`, else the pinned gh that
    `install.sh` keeps (DESIGN.md sections 16 and 19). `ghkeeptest/`
    makes both as fakes, for tests.
  - `internal/recipe/` - `pullgate recipe fetch`: a recipe from a GitHub
    release, checked and unpacked (DESIGN.md section 19).
  - `internal/instances/` - `instances.toml` of a manager instance, the
    view of the host, and the rules of what one commit may add (DESIGN.md
    section 23). No side effects.
  - `internal/manager/` - `pullgate instances check|summary|apply|health`,
    the commands of a manager instance (DESIGN.md section 23).
  - `internal/plugin/` - the plugin catalog (`plugins.toml`), the checks
    before each call, the users, and the call itself (DESIGN.md section
    27).
  - `internal/sink/` - the sink contract: the events, the queue that root
    writes under the lock, and `pullgate deliver` (DESIGN.md section 28).
    `sinkhttp/` and `sinkgithub/` are the shipped sinks (`sinkgithub/` is
    the GitHub deployments of section 22, with a fake GitHub in
    `fakegh/`), `sinktest/` is the conformance suite every sink passes,
    and `firstparty/` runs the shipped plugins (`pullgate plugin NAME`).
  - `internal/verify/` - the artifact verifier contract and its policy
    (DESIGN.md section 29). `verifygh/` (`gh attestation verify`) and
    `verifysigstore/` (a Sigstore bundle, checked with the standard
    library; its tests use a made-up Sigstore and a real release bundle in
    `testdata/`) are the shipped verifiers, and `verifytest/` is the
    conformance suite every verifier passes. `verifytest/fakegh/` is a
    fake gh as a program, for the tests on Windows (`FakeGH` puts it in
    Program Files).
  - `internal/channel/` - the approval channel contract (DESIGN.md
    section 30): the type `channel`, its `describe` and `serve`.
    `channeltelegram/` is channel-telegram (the Telegram listener as a
    plugin), and `channeltest/` is the conformance suite every channel
    passes.
  - `internal/passkey/` - the level `signed` (DESIGN.md section 30): the
    canonical records and their test vectors, root's checks of a
    WebAuthn signature and of a registration (standard library only),
    and the sign counts under the host-wide lock. `passkeytest/` is a
    made-up authenticator for tests.
  - `internal/enroll/` - `pullgate approver add`: the enrollment of a
    passkey on the host; `pullgate approver pair` and `remove`.
  - `internal/selfupdate/` - `pullgate update`: the notice of a new release,
    `/update`, and the install with its units (DESIGN.md section 15). On
    Windows and macOS, the checks and the swap with the update task or
    job (`install_task.go`, `platform_task.go`; DESIGN.md, "Windows" and
    "macOS").
  - `internal/winsecure/` - Windows: the ACL checks of files, and the
    one-time account of check and summary (DESIGN.md, "Windows").
  - `internal/add/` - `pullgate add`: `/add` with a tap, the request
    files of root in `/etc/pullgate/add`, the checks before the
    question, and the add with the steps of `bootstrap --add --recipe`;
    `replace = true` moves an instance that is there to a recipe
    (DESIGN.md section 34).
  - `internal/reboot/` - `pullgate reboot`: `/reboot` with a tap, the
    reboot command after the locks, "Up again" after the boot, and the
    notice "A reboot is needed" (DESIGN.md section 33).
- `embed.go` - the files that the binary carries: `install.sh` and the
  units of `contrib/systemd/`. The tests of `install.sh` are in the same
  package.
- `contrib/` - example systemd units and example configs.
- `contrib/signing-page/` - the static signing page of the level
  `signed` (DESIGN.md section 30). Its code is tested with node by
  `internal/passkey/signing_page_test.go`.
- `contrib/recipes/` - the recipes that pullgate ships (DESIGN.md section
  24): one folder per recipe, shared code in `lib/` (`warnlines.py`: the
  order of the `WARN: ` lines), `build.sh` for the
  release and CI, and the tests in `recipes_test.go`.
- `install.sh` - installs or updates a release on a host, after its checks
  (DESIGN.md section 16). Its tests are `install_linux_test.go`, at the
  root. CI runs a pinned ShellCheck on it.
- `install-macos.sh` - installs, updates and removes a release on a Mac
  (DESIGN.md, "macOS"). Its tests are in
  `cmd/pullgate/agent_darwin_test.go` (build tag `e2e`, in CI on two Macs).
- `contrib/macos/build.sh` - builds and packs both macOS programs, for the
  release and CI.
- `test/e2e/` - the end-to-end test. Build tag `e2e`.
- `docs/database-migrations.md` - how to change a database through
  pullgate (the `migrate` recipe).
- `docs/architecture.md` - what is core and what is a recipe. Read it
  before you add a feature.
- `docs/releasing.md` - how releases are made and checked. Only the owner
  merges a release pull request (`chore(main): release …`).
- `.claude/agents/security-reviewer.md` - the security review every change
  gets. `.agents/skills/security-reviewer/SKILL.md` is its Codex form: a
  thin skill that only points to the agent file.

## Commands

```sh
go test -race ./...
go vet ./...
golangci-lint run --build-tags e2e
go test -race -tags e2e ./test/e2e/...   # needs git
```

## Rules

- **This repository is public.** Never add a real host name, domain name,
  endpoint name, IP address, MAC address, VPN or tailnet name, serial
  number, device name or ID, key (public or private), secret (token,
  password, one-time code), user or chat ID of a setup, private name of a
  person, household or company, path of a private setup, or the name,
  issue or link of a private repository. This holds for code, tests, docs,
  commits, branch names, pull requests and issues. Public services that the
  code calls (for example the Telegram API and GitHub, with its published
  host keys), loopback addresses in tests and the Git author line are fine.
  Use example names: `example-host`, `config-repo`, `git.example.com`, and
  IP addresses from `192.0.2.0/24`. Test keys and tokens are made by the
  test.
- **Never log, print or return a secret value** (the bot token, the deploy
  key, a one-time code), not even in an error or a test failure.
- **Fail closed.** Every error, timeout, cancel or unclear case means: do
  not apply, do not approve.
- **Root trusts nothing from the listener, the repo, or the commit** except
  a code that matches its own state. It takes the SHA from its own state.
- **Every change has tests**, and they test the deny paths, not only the
  happy path.
- **Every change gets a security review** by the agent in
  `.claude/agents/security-reviewer.md` before it is committed. Fix what it
  finds. If you do not fix a finding, say why in the pull request.
  Claude Code: run it as the `security-reviewer` subagent. Codex: use the
  `security-reviewer` skill (it reads and applies the same file). The agent
  file is the one source: when you add or rename an agent, or change its
  `description`, change its skill in `.agents/skills/` the same way.
- **If a change alters** what a message shows, what root or the listener
  checks, what runs as which user, or where a file goes, update DESIGN.md
  and THREAT-MODEL.md in the same pull request. If it changes the config, a
  unit or a command, update the README and `contrib/` too.
- **Dependencies:** the standard library and `github.com/BurntSushi/toml`.
  Anything else needs a reason in the pull request.
- **Git:** one feature branch and one pull request per change. Pull request
  titles follow [Conventional Commits](https://www.conventionalcommits.org/)
  (`feat:`, `fix:`, `docs:`, `test:`, `ci:`, `chore:`). Pull requests are
  squash merged. Never push to `main` directly.
- **Open work is a GitHub issue** with a "Done when" checklist, never a TODO
  file.
- **Every error says how to fix it**: what is wrong, where (the file and key,
  or the step), and how to fix it.
- **Docs** use plain English and short sentences. Many readers are not
  native speakers. Dates are absolute (`2026-11-11`).
