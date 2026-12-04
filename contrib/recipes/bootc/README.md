# The `bootc` recipe

An image-based host ([bootc](https://bootc-dev.github.io/bootc/): Fedora
CoreOS style, CentOS and RHEL image mode) boots a whole OS image from a
registry. With this recipe, a config repo names that image by digest, and
pullgate is the gate: one commit, one exact image, one tap.

A new image runs only after a reboot. So this recipe uses pullgate's
**apply that ends with a reboot** (README "Applies that need a reboot"):
`apply` stages the image and exits 10, pullgate reboots the host, and
`health` runs after the boot, from `pullgate-boot@NAME.service`.

## What is in the repo

One file, `bootc-image` (the setting `file`), with one line:

```
registry.example.com/example-org/example-os@sha256:0123…(64 hex digits)
```

The name is the full name with the registry host, with no tag; the
digest pins the image. For a multi-arch image, the digest of the index
(what `skopeo inspect` gives) is fine: bootc keeps the reference as it was
given, and the recipe compares that digest. Kernel arguments are not
handled.

## Setup

```sh
pullgate bootstrap --recipe https://github.com/code6x/pullgate/releases/download/vX.Y.Z/pullgate_X.Y.Z_recipe_bootc.tar.gz ...
```

The first run writes `/etc/pullgate-recipes/NAME/settings.toml` and stops.
Set `allowed_images`, then run the bootstrap again. The setup checks the
tools and that the host boots a bootc image, and enables
`pullgate-boot@NAME.service`.

**Turn off bootc's own updates.** Many bootc images enable
`bootc-fetch-apply-updates.timer`, which runs `bootc upgrade --apply`: it
follows a tag and reboots with no tap. `setup` and `apply` refuse to run
unless it is masked, disabled or not there, and not active. Fix:
`systemctl mask --now bootc-fetch-apply-updates.timer`.

The settings (`/etc/pullgate-recipes/NAME/settings.toml`; the check user
reads it, so no secret goes there):

| key | default | what |
|---|---|---|
| `bootc` | `/usr/bin/bootc` | the bootc program |
| `systemctl` | `/usr/bin/systemctl` | for health |
| `python3` | `/usr/bin/python3` | reads the image file and the JSON of `bootc status` (no other module) |
| `file` | `bootc-image` | the file at the top of the repo. If you change it, change `[watch] paths` in `/etc/pullgate/NAME.toml` too, so the question marks a change to this file |
| `allowed_images` | (none: set it) | the images that this host may boot, by name, with no tag and no digest. The host decides this, never the repo (rule 1) |
| `sigpolicy` | `true` | `bootc switch --enforce-container-sigpolicy`: the host's `/etc/containers/policy.json` must accept the image |
| `post_boot_units` | (none) | units that must be active after the boot |
| `health_timeout` | `600` | seconds that health waits for the system and the units |
| `health_interval` | `5` | seconds between two looks |

The template sets `reboot = ["/usr/bin/systemctl", "reboot"]`,
`boot_timeout = "30m"`, `apply_timeout = "60m"` (a download) and
`on_failure = "rollback"`.

## What each command does

- **`check`** (the check user, data only, no bootc): refuses a file that
  is missing, a symlink, not one line, an image with no digest (a tag is
  not pinned), a name with a tag or not in lower case, and a name that is
  not in `allowed_images`. It exits 3 when the image did not change
  (but not after a failed apply).
- **`summary`**: `digest: sha256:OLD → sha256:NEW`, a `WARN: ` line when
  the image **name** changes, and the line "Apply stages the image. The
  host then reboots. pullgate reports after the boot."
- **`apply`** (root, after the tap):
  1. the rules of `check` again;
  2. `bootc status --json`: the wanted image is booted and nothing else
     is staged: exit 0 (nothing to stage; health runs at once). When a
     rollback to another image is queued (the boot loader fell back from
     a failed image), `bootc rollback` first puts the booted image first
     again;
  3. in a rollback (`PULLGATE_ROLLBACK=1`), when the old image is bootc's
     rollback deployment and nothing is staged: `bootc rollback` (no
     download; not again when it is queued already, because it swaps the
     boot order); else `bootc switch --transport registry
     [--enforce-container-sigpolicy] NAME@sha256:DIGEST`. Never `--apply`:
     the reboot is pullgate's step. When the failed image is staged and the
     old one is booted (an apply that failed before the reboot), the switch
     stages the old image again: one reboot more, but the failed image is
     not the next boot;
  4. `bootc status` again: the staged image (or the queued rollback) must
     be the wanted one, else exit 1;
  5. writes `staged NAME@sha256:DIGEST` to the report (not in a rollback)
     and exits 10.
- **`health`** (root): the **booted** digest must be the wanted one (else
  the boot loader fell back, or another image booted: fail), and nothing
  else may be the next boot (no staged deployment, no queued rollback). After a boot
  (`PULLGATE_AFTER_BOOT=1`), `systemctl is-system-running --wait` must say
  `running` (`degraded` fails, and the failed units are shown). Each unit
  of `post_boot_units` must be active.

The JSON fields it reads are those of bootc 1.1 (`status.booted`,
`status.staged`, `status.rollback`, each `image.image.image`,
`image.image.transport`, `image.imageDigest` and `incompatible`, and
`status.rollbackQueued`). A deployment that it cannot read (not from a
registry, not a `sha256` digest, `incompatible`) never counts as the
wanted image, nor as "nothing": `apply` and `health` fail.

## Rollback

bootc keeps the deployment that booted before. So a failed health after
the boot runs `apply` with the last good commit: `bootc rollback`, a
second reboot, and health of the old image after it. If that fails too,
the instance is broken, and pullgate asks only for a fix forward.

**`/etc` and `/var` are kept across images.** A rollback of the image does
not roll back what the new image changed there, for example a database
that an app migrated. Use `on_failure = "pause"` for such hosts.

## Out of scope

Kernel arguments; `bootc upgrade`, which follows a tag (a tag is not
pinned); soft reboots; boot counting in the boot loader (greenboot and
the like may run beside it: health sees a fallback by the booted digest);
several hosts at once.
