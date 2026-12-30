# Releasing pullgate

pullgate uses [release-please](https://github.com/googleapis/release-please).
A release is the merge of the release pull request. **Only the owner merges
it.**

## Pull request titles

Every pull request is squash merged, and its title becomes the commit
message on `main`. So the title must follow
[Conventional Commits](https://www.conventionalcommits.org/). The PR title
workflow (`.github/workflows/pr-title.yml`) checks it. Its job
"Conventional Commits title" is a required check of `main`.

The workflow is a plain `pull_request` workflow with one shell step: no
token, no action from outside. Until 2026-12-03 it was a
`pull_request_target` workflow with an action; then every run ended with
`startup_failure`, the required check never reported, and no pull request
could be merged (#119). **Watch for this:** if a pull request waits for
"Conventional Commits title" and the run of "PR title" shows
`startup_failure` or never starts, the check is broken, not the title. Fix
the workflow; do not remove the required check.

The workflow file now comes from the pull request itself. So read a pull
request that changes `pr-title.yml` before you trust its green check.

| type | release | changelog section |
|---|---|---|
| `security` | patch | Security (see below) |
| `feat` | minor (patch before 1.0) | Features |
| `fix` | patch | Bug Fixes |
| `perf` | patch | Performance Improvements |
| `revert` | patch | Reverts |
| `docs` | patch | Documentation |
| `chore`, `ci`, `test`, `refactor`, `build`, `style` | none | hidden |

A `security:` pull request makes a section `### Security` in the release
notes and in `CHANGELOG.md`. `pullgate update` reads it from
`CHANGELOG.md` in the checked tarball (DESIGN.md section 15): the notice of such
a release says so first, and comes again each day until the release is
installed. Use `security:` only for the fix of a security problem.

## What happens

1. After every push to `main`, the **Release** workflow runs release-please.
   When a commit makes a release, it opens a release pull request, titled
   like `chore(main): release 0.1.0`. It changes `CHANGELOG.md` and
   `.release-please-manifest.json`.
2. **Before you merge it, read the version and every line of the
   changelog.** This text becomes the release notes, and the update
   question of every host shows it (from `CHANGELOG.md` in the tarball).
3. When you merge it, release-please makes the tag (`v0.1.0`) and a
   **draft** release.
4. The `build` job (read-only) checks that the tag is the commit of the run,
   builds static binaries for Linux amd64 and arm64 (`CGO_ENABLED=0`,
   `-trimpath`), packs each with `LICENSE`, `README.md` and `CHANGELOG.md` into
   `pullgate_<version>_linux_<arch>.tar.gz`. It also builds Windows amd64
   and packs `pullgate.exe`, `install.ps1`, `LICENSE`, `README.md` and `CHANGELOG.md` into
   `pullgate_<version>_windows_amd64.tar.gz`, and both macOS programs with
   `contrib/macos/build.sh` into `pullgate_<version>_darwin_<arch>.tar.gz`
   ("The macOS builds" below). It packs each recipe of
   `contrib/recipes/` with `contrib/recipes/build.sh` into
   `pullgate_<version>_recipe_<name>.tar.gz` (DESIGN.md section 24). It
   writes `SHA256SUMS` for all the archives.
5. The `publish` job checks the files and the tag again, makes a signed
   build provenance attestation (`pullgate_<version>.sigstore.json`, and
   the same bundle as `pullgate_<version>_recipe_<name>.sigstore.json`
   for each recipe), checks the tarballs with it, uploads everything to the draft release and
   publishes it. The release is never public without its files.
6. The `install-test` job runs the **Install a release** workflow
   (`install-release.yml`): on a fresh runner, it installs the release
   with its own `install.sh --version`, runs the README install commands
   of the tag, and a full loop under the units (`test/units/full-loop.sh`).
   On two fresh Macs (Apple silicon and Intel), it installs the release
   with its `install-macos.sh`. A failure here does not undo the release: fix it in a `fix:` pull
   request and make a new release. You can also start this workflow by
   hand, with a version from 0.3.0 on. The Release run keeps its
   concurrency group until this job ends (up to 20 minutes): do not merge
   other pull requests in that time, so no Release run waits and gets
   cancelled.

If `build` or `publish` fails, the release stays a draft. Fix the problem
in a new `fix:` pull request and merge the next release pull request.

## One-time setup

Until this setup is done, the `release-please` job skips itself. In the
**Release** workflow runs it shows as "skipped". Nothing else breaks.

### Why a GitHub App

release-please could use the built-in `GITHUB_TOKEN`. But GitHub does not
start workflows for a pull request or a push that `GITHUB_TOKEN` made. So CI
and the PR title check would not run on the release pull request, and it
could not pass the required checks. A token from a GitHub App does start
workflows.

An App is also better than a personal access token: it does not belong to a
person, it has only the permissions it needs, and each token from it expires
after one hour.

### Steps

One App can serve several repositories of the organization. Give each
repository its own private key. Then you can delete one key without
breaking the others. The keys do not keep the repositories apart: any key
of the App can get a token for every repository the App is installed on.
If a repository must be kept apart, give it its own App.

If the organization already has a release App, skip step 1, and check in
step 2 that its settings match step 1.

1. Create the App. In the organization, open
   **Settings → Developer settings → GitHub Apps → New GitHub App**.
   - **GitHub App name**: any free name, for example `<organization>-release`.
   - **Homepage URL**: the URL of this repository.
   - **Webhook**: clear the **Active** box. The App needs no webhook.
   - **Repository permissions**:
     - **Contents**: Read and write. It creates the release branch, the tag
       and the release.
     - **Pull requests**: Read and write. It opens the release pull request
       and adds labels and comments to it.
     - Leave all other permissions at "No access". GitHub adds
       **Metadata: Read-only** by itself.
   - **Where can this GitHub App be installed?**: **Only on this account**.
   - Click **Create GitHub App**.
2. Open the App page: **Settings → Developer settings → GitHub Apps →
   Edit** next to the App. Copy the **Client ID**.
3. Open **Credentials → Key pairs** and click **New key**. Your browser
   downloads a `.pem` file. Use this key only for this repository.
4. Find the key's fingerprint:

   ```sh
   echo "SHA256:$(openssl rsa -in path/to/key.pem -pubout -outform DER | openssl sha256 -binary | openssl base64 -A)"
   ```

   Check that the **Key pairs** page shows this exact value next to the new
   key. If it does not, stop: the path is wrong, or the file is not the new
   key.
5. Install the App: **Install App** → your organization →
   **Only select repositories** → add `<organization>/pullgate` →
   **Install** (or **Save**, if the App is already installed on other
   repositories).
6. Make the `release` environment first: **Settings → Environments → New
   environment**, name `release`, and set **Deployment branches and tags**
   to **Selected branches** with only `main`. Then only runs on `main` can
   read its secrets. Save the private key as a secret of this environment,
   then the Client ID and the fingerprint as repository variables:

   ```sh
   gh secret set RELEASE_APP_PRIVATE_KEY --repo <organization>/pullgate --env release < path/to/key.pem
   gh variable set RELEASE_APP_CLIENT_ID --repo <organization>/pullgate --body '<Client ID>'
   gh variable set RELEASE_APP_KEY_FINGERPRINT --repo <organization>/pullgate --body '<the line from step 4>'
   ```

   Do not save the key as a repository secret: then workflow runs on other
   branches could read it too. The workflow does not use the fingerprint.
   It tells you which key on the **Key pairs** page belongs to this
   repository.
7. Delete the `.pem` file from your computer.
8. Repository settings:
   - a ruleset for `main`: pull requests only, the required checks, no
     force push;
   - two rulesets for `v*` tags. **release tags**: **Restrict updates**
     and **Restrict deletions**, with an empty bypass list. **release tag
     creation**: **Restrict creations**, with only the App in the bypass
     list. Two rulesets are needed because a bypass entry skips every rule
     of its ruleset; with one, the App could also move or delete tags;
   - immutable releases on.

The `release` environment has **no required reviewer**. The
`release-please` job uses it on every push to `main`, so a reviewer would
hold every merge, not only releases. The gate is the merge of the release
pull request, which only the owner does. This holds only while the owner is
the only person who can merge to `main`. If you give someone else write
access, limit who can merge in the ruleset for `main`.

The next push to `main` runs release-please with the App.

If a key leaks, delete it on the **Key pairs** page at once, make a new key
(steps 3 to 7), and look for tags, releases and merged pull requests that
you did not expect. A token made with the old key can still work for up to
one hour.

## Verify a download

```sh
VERSION=0.1.0
ARCH=amd64
U="https://github.com/code6x/pullgate/releases/download/v$VERSION"
curl -fLO "$U/pullgate_${VERSION}_linux_${ARCH}.tar.gz"
curl -fLO "$U/SHA256SUMS"
curl -fLO "$U/pullgate_${VERSION}.sigstore.json"
sha256sum --ignore-missing -c SHA256SUMS
gh attestation verify "pullgate_${VERSION}_linux_${ARCH}.tar.gz" \
  --bundle "pullgate_${VERSION}.sigstore.json" \
  --repo code6x/pullgate \
  --cert-identity "https://github.com/code6x/pullgate/.github/workflows/release.yml@refs/heads/main" \
  --deny-self-hosted-runners
```

Both checks must say OK before you install the binary.

## The macOS builds

`contrib/macos/build.sh` makes both programs on Linux, with the newest Go.
Go's linker puts an ad-hoc signature on the one for Apple silicon, which
that Mac needs. There is no signature of an Apple developer account: a file
that `curl` downloads has no quarantine mark, so macOS does not ask for one.

Officially Go 1.27 needs macOS 13. In fact Go calls one function that macOS
10.15 and 11 do not have: `SecTrustCopyCertificateChain`, in `crypto/x509`.
For the Intel build, `internal/macosbuild` replaces this one call, through
`go build -overlay`. **This is a part of the TLS check.** So:

- The build stops when a file of Go is not one that the patch was made for
  (a list of SHA-256s for each file). Then compare the new file with the old
  one, read what Go changed, and only then add its SHA-256, and change the
  patch when it needs it. CI finds this with each pull request
  (`macOS builds`), before a release. That check is not a required one.
- **A release does not wait for macOS.** When the macOS build fails, Linux and
  Windows go out, and this release has no macOS files: the Release run shows
  an error, and its `install-test` fails on the two Macs. Macs keep the
  version that they have. Fix the build in a `fix:` pull request, and make a
  new release.
- CI runs Go's own tests of the check by macOS (`TestPlatformVerifier`,
  `TestHybridPool`) with the patch and the newest Go, on an Intel Mac. It
  fails when Go skips one of them.
- The build stops when the program imports a symbol that is not in
  `internal/macosbuild/symbols-10.15.txt`. Add one only when Apple's
  documentation says that macOS 10.15 has it.
- When Go needs more than a small patch, the support of macOS 10.15 and 11
  ends: remove the overlay, and say so in the README.

## The agent file on Windows and macOS

After `/update` on Windows and macOS, the update task (or job) of the old
version waits for `agent.json` of the new agent in `state/_update`
(DESIGN.md, "Windows" and "macOS", "`/update`"). Keep its name and its fields `version`, `pid` and `started`.
Without it, every PC and every Mac goes back to the old version.

## New release rules

When the release workflow or the file names change, old hosts would
refuse the new release. (A new repository or source needs more; see
DESIGN.md.) Make a bridge release
first (DESIGN.md section 15, "New release rules"):

1. Add the new rule set to `releaseRuleSets` in
   `internal/selfupdate/verify.go`, after the old one (the names of the
   archives are in `verify_linux.go` and `verify_windows.go`). Release it
   under the old rules. Say in its notes that it is the bridge.
2. Keep it as the newest release for at least 30 days.
   Keep the file names if you can; if not, see DESIGN.md for the other
   places that must know both names. Keep `cert_identity` in
   `install.sh` as it is.
3. Then change the release itself to the new rules (and `cert_identity`
   in `install.sh`), and release.
4. A later release may remove the old rule set.

`install.sh` makes the same checks, and checks the version of the new
binary too (README.md, section "Install").

## Move the pinned gh

A first install with `install.sh`, without `--gh` and without a good
host gh, downloads gh, checks it against a SHA-256 in the script, and
keeps it in `/usr/local/lib/pullgate/gh/VERSION/gh`. pullgate checks
recipes with that kept copy on a host with no good gh. Three lines of
`install.sh` pin it: `gh_version`, `gh_sha256_amd64` and
`gh_sha256_arm64`. One Go constant names the version too:
`ghkeep.Version` in `internal/ghkeep/ghkeep.go`, the folder that
pullgate looks in (`TestVersionIsThePin` checks that both agree).
Dependabot does not see them.

The **gh pin** workflow (`.github/workflows/gh-pin.yml`) watches the pin.
It runs on the 3rd of each month, and by hand (Actions, "gh pin", "Run
workflow"). When a newer gh is out, it opens one issue titled "Update the
pinned gh to X.Y.Z", or updates the open one. The issue has the release
link, the two SHA-256 lines from `gh_X.Y.Z_checksums.txt`, the result of
`gh attestation verify --repo cli/cli` on the runner for each tarball,
and the advisories of `cli/cli` published after the pinned version came
out (those that name attestation first). An advisory published earlier is
not listed, even when it affects the pinned version. When a check of a
tarball does not pass, the issue says so at the top and the run fails.
The run also fails when the advisories cannot be read. The workflow only
writes the issue; it never changes `install.sh`. Its code is `cmd/gh-pin-check` and `internal/ghpin`, tested
with a fake GitHub.

`install-macos.sh` pins the same version of gh for a Mac, with the SHA-256s
of its zip files (`gh_X.Y.Z_macOS_amd64.zip` and `…_arm64.zip`). Move it in the
same pull request, after the same checks of these two files. `TestPinnedGhMacOS`
checks that both scripts name the same version, and the same oldest gh for
`--gh` (`gh_min_version`): change that one in both scripts too.

To move the pin:

1. Download both tarballs and the checksums file yourself, and check
   them. Do not copy the SHA-256s from the issue without this check:

   ```sh
   V=2.106.1
   U="https://github.com/cli/cli/releases/download/v$V"
   for a in amd64 arm64; do curl -fLO "$U/gh_${V}_linux_${a}.tar.gz"; done
   curl -fLO "$U/gh_${V}_checksums.txt"
   sha256sum --ignore-missing -c "gh_${V}_checksums.txt"
   for a in amd64 arm64; do
     gh attestation verify "gh_${V}_linux_${a}.tar.gz" --repo cli/cli
   done
   ```

   Both checks must pass for both tarballs.
2. Read the advisories in the issue, first those that name attestation.
3. Change the three lines in `install.sh` together, in one pull request:
   `gh_version` and the SHA-256 for each CPU, and `ghkeep.Version` in
   `internal/ghkeep/ghkeep.go`. After the update, a host keeps the new
   pin at its next check of a release by `/update` (when it has no good
   host gh) and then removes the copy of the old one. Until then, the new
   pullgate checks recipes with the kept copy of the old pin, after the
   same checks (`ghkeep.Rule.Kept`). Do not change
   `gh_min_version` unless an advisory says that older versions are not
   safe; then change it in `TestPinnedGh` too. Raise it for every advisory
   about `gh attestation verify` with `--bundle` or `--cert-identity`:
   `install.sh` uses the host's gh when it is `gh_min_version` or newer,
   so moving the pin alone does not keep an unsafe gh of the host out.
4. Change the version in the docs that name it (`grep -rn` for the old
   version in `README.md`, `DESIGN.md` and `THREAT-MODEL.md`).
5. Run `go test -race ./...`. `TestPinnedGh` checks the format and that
   the two SHA-256s differ, and the `install.sh` tests run the script
   against a fake release.
6. The pull request gets the security review, like every change. Write
   the version, the release link and the result of both checks in it.
   The issue closes with the merge (`Fixes #N`).
