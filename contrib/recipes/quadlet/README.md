# The quadlet recipe

This recipe deploys containers as systemd units with Podman Quadlet. The
repo holds Quadlet files (`web.container`, `app.network`, `data.volume`,
`app.pod`). Every image is pinned by digest, and auto update is refused.
The owner taps Apply on one commit, and that commit fixes exactly what
runs.

It is one of the recipes that pullgate ships (README "Recipes that
pullgate ships"): `pullgate_X.Y.Z_recipe_quadlet.tar.gz` in each release.

## Set it up

```sh
pullgate bootstrap --recipe https://github.com/code6x/pullgate/releases/download/vX.Y.Z/pullgate_X.Y.Z_recipe_quadlet.tar.gz \
    --instance example-app --repo git@git.example.com:example-org/config-repo.git
```

`setup` runs once, as root. It writes
`/etc/pullgate-recipes/example-app/settings.toml` with the defaults if
there is none, and checks Podman (5.0 or newer), systemctl, and the
folders. The host needs Podman 5.0 or newer (for `.pod` files and for
Quadlet files in sub-folders) and `python3`. Rootful only: rootless
Quadlet is not supported.

## The repo

Quadlet files at the top of the repo:

```ini
# web.container
[Container]
Image=example/app:1.4@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
Network=app.network
Volume=data.volume:/data
HealthCmd=curl -f http://localhost/

[Install]
WantedBy=multi-user.target
```

Version 1 takes `.container`, `.network`, `.volume` and `.pod` files.
Other files are allowed only when the setting `files` allows them (by
default `*.md` and `.gitignore`).

## Why AutoUpdate= is refused

`AutoUpdate=registry` (or `local`, or the label
`io.containers.autoupdate`) lets `podman-auto-update.timer` pull a new
image and restart the unit, with no commit and no tap. That is a change
that the owner never approved. So `check` refuses any `AutoUpdate=` line,
with any value. An image changes only with a new commit that names its
new digest.

## The settings

`/etc/pullgate-recipes/NAME/settings.toml`, with `NAME` the instance. The
same format and rules as every recipe that pullgate ships (README
"Recipes that pullgate ships"): owned by root, mode 0644, no secret.

| key | default | what it does |
|---|---|---|
| `podman`, `systemctl`, `python3` | `/usr/bin/...` | the programs: absolute paths to files of root |
| `quadlet` | | the Quadlet program for a dry run in `check` (for example `/usr/libexec/podman/quadlet`); empty: no dry run |
| `files` | `["*.container", "*.network", "*.volume", "*.pod", "*.md", ".gitignore"]` | the files that the repo may hold (`*` stays in one folder) |
| `verify`, `verify_in`, `verify_key`, `verify_identity`, `verify_issuer`, `cosign` | `"off"`, `"check"` | `cosign verify` of each image, as in the compose recipe |
| `registry_auth` | | a folder of root with `auth.json` (mode 0600) for the registry login; only `apply` reads it |
| `unit_dir` | `"/etc/containers/systemd"` | `apply` writes the files to `UNIT_DIR/pullgate-NAME/` |
| `quadlet_dirs` | `["/usr/share/containers/systemd", "/run/containers/systemd"]` | other Quadlet folders, checked for names that are used already |
| `system_unit_dirs` | the systemd unit folders | checked for unit names that are used already |
| `state_dir` | `"/var/lib/pullgate-quadlet"` | `NAME/owned`: the list of the files of this instance; `NAME/pending`: the starts and restarts that apply still has to do |
| `health_timeout`, `health_interval` | `300`, `5` | seconds |

## check (the check user, data only)

It reads the files as text with a small parser of the unit file format
(sections, `Key=Value`, repeated keys, comments). It runs no code from
the commit. The parser is strict, so that it reads each line as Podman
and systemd do: a file with a control character (other than a tab and
the line end), a backslash (an escape, or a line that goes on), or the
word `autoupdate` anywhere (in any case, also across spaces) is refused.
It refuses the commit when:

- a file name is not `[A-Za-z0-9_.@-]+` with one of the four endings, a
  Quadlet file is not at the top, a file is a symlink, or a file is not
  allowed by `files`; a `.kube`, `.build`, `.image` or `.artifact` file,
  or a drop-in folder (`web.container.d/`): each can name images or code
  in another way;
- a `.container` has no `Image=`, an `Image=` has no `@sha256:` digest of
  64 hex digits, a file has two `Image=`, or an `Image=` is in another
  section than `[Container]` (or `[Volume]` of a `.volume`);
- a section is not the one of its kind (`[Container]` in a `.container`)
  or `[Unit]`, `[Service]`, `[Install]`, `[Quadlet]`; or a key of these
  four is not in this list (they can act on other units, or on the podman
  process of root): `[Unit]` `Description`, `Documentation`, `After`,
  `Before`, `Wants`, `Requires`, `PartOf`, `StartLimitIntervalSec`,
  `StartLimitBurst`; `[Service]` `Restart`, `RestartSec`,
  `TimeoutStartSec`, `TimeoutStopSec`, `ExecStartPre`, `ExecStartPost`,
  `ExecStop`, `ExecStopPost`, `ExecReload`; `[Install]` `WantedBy`;
  `[Quadlet]` `DefaultDependencies`. `Wants=`, `Requires=`, `After=`,
  `Before=` and `PartOf=` may name only units of the repo and
  `network-online.target`, `network.target`, `local-fs.target`,
  `remote-fs.target`, `time-sync.target`, `nss-lookup.target`;
  `WantedBy=` only `multi-user.target` or `default.target`;
- `PodmanArgs=` or `GlobalArgs=` with an option that changes the image or
  the root file system (`--infra-image`, `--rootfs`, `--image`, `--pull`,
  `--root`, `--runtime`, and a few more);
- any `AutoUpdate=` line, with any value, the label
  `io.containers.autoupdate`, or auto update in `PodmanArgs=`;
- `Pull=` is not `missing` or `never`;
- a host path in `Volume=`, `Mount=` or `EnvironmentFile=` is relative:
  the files are copied, the tree is not kept;
- `ServiceName=`, `ContainerName=`, `VolumeName=`, `NetworkName=` or
  `PodName=`: the names come from the file names, so they cannot take the
  name of something else;
- two files make the same unit (`db-volume.container` and `db.volume`
  both make `db-volume.service`);
- a file name is used by another instance (its `owned` list), or by a
  file in another Quadlet folder, or the unit it makes
  (`web.container` makes `web.service`, `app.network` makes
  `app-network.service`; for `getty@tty1.container` also the template
  `getty@.service`) exists on the host already, or another instance's
  file makes it. `check` checks what it can read; `apply` checks it all
  again as root, and also asks systemd (`systemctl show`): a unit that
  systemd knows from another source is refused;
- the dry run fails, when `quadlet` is set:
  `QUADLET_UNIT_DIRS=TREE QUADLET -dryrun`.

It exits 3 when no Quadlet file at the top of the repo changed.

## summary (the check user, data only)

Per file: new, removed, or changed. For a `.container`: the image
(`old → new`, 12 characters of each digest) and the names of the changed
keys (`Container.Environment`), never their values. `WARN: ` lines come
first, the most important at the top; with more than 10, those of one kind
are joined in one line. They are for `PodmanArgs=`, `GlobalArgs=`,
`ContainersConfModule=`,
`AddCapability=`, `AddDevice=`, `SecurityLabelDisable=true`,
`Network=host`, `UserNS=host`, `Network=container:…`, a `[Service]`
section with `ExecStartPre=`, `ExecStartPost=`, `ExecStop=`,
`ExecReload=` or another `Exec…=` (they run on the host as root), a
bind mount (`Volume=` or `Mount=`) of an absolute host path,
`EnvironmentFile=`, a `.volume` with `Device=`, a `Network=`, `UserNS=`
or `Pod=` that is not a file of the repo, a named volume that is not a
file of the repo, a `Mount=` that is not a bind, `Unmask=`, `Mask=`,
`Sysctl=`, `SeccompProfile=`, the `SecurityLabel…=` keys, and
`NoNewPrivileges=false`.

The summary does not show a diff of the units that Quadlet makes: they
hold the values of `Environment=` and other keys, and the summary goes to
Telegram.

## apply (root, after the tap)

1. The rules of `check` again, as root, with every name that the host
   and the other instances use. With `verify` on, the signatures again.
2. `podman pull` of every image by digest. A failed pull changes no file.
   In a rollback, an image that is on the host is not pulled.
3. `systemctl stop` of each unit whose file is gone, before its file goes.
   A unit that systemd does not know, or whose file it refuses, and that
   does not run, is fine: an apply that stopped half way leaves such a
   unit. A unit of the same name from another source is not stopped.
4. Before installing files, root saves the planned starts and restarts in
   `state_dir/NAME/pending`. It removes each entry after systemctl succeeds.
   After a failure or crash, the next apply retries unfinished work for
   units still in the approved tree, even if their files already match.
   It adds the new names to the list of the files of this instance
   (`state_dir/NAME/owned`), writes the files to
   `/etc/containers/systemd/pullgate-NAME/` (a temporary name, then a
   rename), removes the files that are gone, and then takes their names
   off the list. So after an apply that stopped half way, the next apply
   or rollback removes each file that is not in its tree.
5. `systemctl daemon-reload`: the Quadlet generator makes the units.
6. `systemctl restart` of each unit whose file changed, or that uses a
   `.network`, `.volume` or `.pod` file that changed; `systemctl start`
   of each new unit. Units with `[Install]` are enabled by the generator.
   Template units (`name@.container`) are written but not started. Then
   it starts each inactive or failed unit of the instance (for example
   one that a failed apply stopped before a rollback).
7. The report of the `applied` message: what was started, restarted and
   stopped, and a line if `podman-auto-update.timer` is on (it does
   nothing for these units).

**A changed `.network` or `.volume`.** Quadlet makes these units with
`podman network create --ignore` and `podman volume create --ignore`, so
a network or a volume that exists already keeps its old settings. The
summary and the report say so. For the change to count, remove the
network or the volume on the host (`podman network rm`, `podman volume
rm`: this deletes the data of a volume), then apply again. The recipe
never removes a volume by itself.

## health (root)

It waits up to `health_timeout` seconds until `systemctl is-active` is
`active` for each unit of the instance, and each container with
`HealthCmd=` is `healthy` (`podman inspect` of the container: the name
of `ContainerName=`, or `systemd-NAME`). It looks at least twice. A
failed unit or an unhealthy container fails at once. On failure, the
units that are not well come last.

## Rollback

The template sets `on_failure = "rollback"`. pullgate's rollback runs
`apply` again with the last good tree: the old files and the old digests,
which are still on the host. A rollback brings back the old images,
**never the old data**. An app whose new version changes its database
needs `on_failure = "pause"`.

## Not in this recipe

Rootless Quadlet; `.kube`, `.build`, `.image`, `.artifact` files and
drop-in folders; files that the units need from the repo; pruning old
images.
