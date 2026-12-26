# pullgate architecture

Status: decided on 2026-11-28.

This page says what pullgate is, what goes into its core, and what goes
into a recipe. Read it before you add a feature. It does not repeat
[DESIGN.md](../DESIGN.md): it links to its sections.

In short: **pullgate core stays a small gate. The "how" of each kind of
deploy lives in signed recipes ("drivers") that call tools that exist
already. Artifacts are pinned by digest or SHA-256 in git. Core has no
templating language, no operator, no package manager and no container
runtime.**

## 1. pullgate is a gate

Core does only this (on Linux; macOS and Windows have their own notes in
[DESIGN.md "macOS"](../DESIGN.md#macos) and
["Windows"](../DESIGN.md#windows)):

1. Fetch a branch safely ([DESIGN.md section 6](../DESIGN.md#6-git-safely-rule-6)).
2. Show one exact commit in a question
   ([section 9](../DESIGN.md#9-questions-and-approvals),
   [section 12](../DESIGN.md#12-the-message)).
3. Ask the owner on an approval channel: Telegram, or another channel
   plugin of the host config
   ([section 30](../DESIGN.md#30-approval-channels-spec-built-in-steps)).
4. Apply that commit as root, only after the tap
   ([section 10](../DESIGN.md#10-the-apply)), or with no tap in `auto`
   mode, when the host config says so
   ([section 13](../DESIGN.md#13-modes-limits-status)).
5. Run the health check, when the host config has one.
6. When the apply or the health check fails: roll back, or hold the
   commit.
7. Report to the channel. Other reports, such as GitHub deployments, are
   sinks: plugins that get the events outside the lock
   ([section 28](../DESIGN.md#28-lifecycle-events-and-sinks-sink), [section 22](../DESIGN.md#22-github-deployments-sink-github)).

The rules of the gate are in [DESIGN.md section 2](../DESIGN.md#2-the-rules).
What they promise is in
[THREAT-MODEL.md section 4](../THREAT-MODEL.md#4-what-pullgate-promises).

## 2. Three places, three owners

| place | holds | who changes it |
|---|---|---|
| the host config (`/etc/pullgate`, and the host settings of recipes) | the gate: who approves, what runs, what is watched, which signers and images are trusted | root on the host |
| the repo | the change: data and config, and, after the tap, code that the owner approved | anyone who can push; the owner approves the exact commit in the question (or the host config sets `auto` mode) |
| a recipe | the "how": scripts that call existing tools | the project that signs it; pinned by version and SHA-256 |

A setting that decides **whether** something runs, or **who** may say so,
lives in the host config. A commit cannot change it by itself (rule 1).
Only an approved apply can install new gate files
([T5](../THREAT-MODEL.md#t5-an-approved-apply-that-changes-the-gate-itself)). A
manager instance only adds instances from the repos and signers that its
host config allows, after a tap
([DESIGN.md section 23](../DESIGN.md#23-add-instances-from-git-a-manager-instance)).

## 3. Drivers are recipes

Each kind of deploy is a recipe
([DESIGN.md section 19](../DESIGN.md#19-recipes-pullgate-recipe-fetch)).
Its `check` and `summary` read the tree as data only, as the check user.
Its `apply` and `health` call the tool, as root, after the tap.

| driver | issue |
|---|---|
| compose (Docker or Podman) | [#80](https://github.com/code6x/pullgate/issues/80) |
| Quadlet | [#81](https://github.com/code6x/pullgate/issues/81) |
| Ansible | [#82](https://github.com/code6x/pullgate/issues/82) |
| database migrations | [#83](https://github.com/code6x/pullgate/issues/83) |
| Flux | [#87](https://github.com/code6x/pullgate/issues/87) |
| bootc | [#88](https://github.com/code6x/pullgate/issues/88) |

How to write a recipe: [README "Recipes"](../README.md#recipes). The frame
of the recipes that pullgate ships (their folder, their release, their
host settings) is in
[DESIGN.md section 24](../DESIGN.md#24-the-recipes-that-pullgate-ships-contribrecipes)
and [README "Recipes that pullgate ships"](../README.md#recipes-that-pullgate-ships).

## 4. What belongs in core

Only what is part of the gate itself, or what every driver needs in the
same way:

- the question and its rules;
- the state;
- the sandbox of `check` and `summary`
  ([#86](https://github.com/code6x/pullgate/issues/86));
- the frame of the drift report
  ([#84](https://github.com/code6x/pullgate/issues/84));
- promotion between environments
  ([#85](https://github.com/code6x/pullgate/issues/85)): the rule is in
  core; the read of the deployments is the optional `promotion`
  operation of a sink plugin
  ([#131](https://github.com/code6x/pullgate/issues/131));
- an apply that ends with a reboot: the part of
  [#88](https://github.com/code6x/pullgate/issues/88) that is in core.
- the host check and its heartbeat: one check of the whole host after
  each apply, after a boot and on a timer
  ([DESIGN.md section 32](../DESIGN.md#32-the-host-check-host_check)).
  It decides what watches the host, so it is set only by root.
- a reboot of the host with a tap (`/reboot`), and the "Up again"
  message after the boot
  ([DESIGN.md section 33](../DESIGN.md#33-reboot-with-a-tap-reboot)).
  It decides who may reboot, so the flag and the command are set only by
  root.

**The test for a new feature:** if it decides **whether** something runs,
or **who** may say so, it is core. If it decides **how** something is
installed, it is a recipe.

## 5. Artifacts are pinned and signed

What runs must be exact:

- A commit names container images by their `@sha256:` digest.
- A recipe is fetched by its version, and checked against the SHA-256 in
  its release and its build attestation
  ([DESIGN.md section 19](../DESIGN.md#19-recipes-pullgate-recipe-fetch)).
  A manager instance also pins the SHA-256 in git
  ([section 23](../DESIGN.md#23-add-instances-from-git-a-manager-instance)).
- pullgate itself is checked by `install.sh`
  ([section 16](../DESIGN.md#16-the-install-script)), and an update
  installs only the version and SHA-256 in the question
  ([section 15](../DESIGN.md#15-updates-of-pullgate-itself-update)).

Why: a tag or `latest` can change after the tap. Then the owner approves
one thing, and another thing runs. A driver refuses what is not pinned
(for example [#80](https://github.com/code6x/pullgate/issues/80),
[#81](https://github.com/code6x/pullgate/issues/81) and
[#87](https://github.com/code6x/pullgate/issues/87)). A hostile or swapped
recipe is threat
[T22](../THREAT-MODEL.md#t22-a-hostile-or-swapped-recipe).

## 6. What pullgate will not build, and why

- **No templating language.** The question must show what will run. A
  template that is filled in at apply time is code from the repo. Filling
  it in before the tap would run that code before the tap (rule 3). Tools
  that render (kustomize, `docker compose config`) may run in `check`
  only when they read data only
  ([#87](https://github.com/code6x/pullgate/issues/87)).
- **No operator**, that is, a controller that runs all the time and
  changes things by itself. The gate is a person's tap on one commit.
  Flux and Argo CD exist. A recipe pins them to the approved commit
  (Flux: [#87](https://github.com/code6x/pullgate/issues/87)).
- **No package manager.** apt, dnf, nix and the like exist, and they have
  their own signatures. A recipe can call them.
- **No container runtime.** Docker and Podman exist. Recipes call them
  ([#80](https://github.com/code6x/pullgate/issues/80),
  [#81](https://github.com/code6x/pullgate/issues/81)).

The reason for all four: each one would make the root part of pullgate
much larger, with more ways to break, and would copy tools that are
mature already. The value of pullgate is a small core that a person can
read and review.

## 7. Where to go next

- [DESIGN.md](../DESIGN.md): how pullgate works, and its rules.
- [THREAT-MODEL.md](../THREAT-MODEL.md): what it protects, and where it
  stops. Hostile commits are
  [T3](../THREAT-MODEL.md#t3-a-hostile-commit).
- [README "Recipes"](../README.md#recipes): how to write and use a recipe.
- The issues of this page:
  [#80](https://github.com/code6x/pullgate/issues/80),
  [#81](https://github.com/code6x/pullgate/issues/81),
  [#82](https://github.com/code6x/pullgate/issues/82),
  [#83](https://github.com/code6x/pullgate/issues/83),
  [#84](https://github.com/code6x/pullgate/issues/84),
  [#85](https://github.com/code6x/pullgate/issues/85),
  [#86](https://github.com/code6x/pullgate/issues/86),
  [#87](https://github.com/code6x/pullgate/issues/87),
  [#88](https://github.com/code6x/pullgate/issues/88).
