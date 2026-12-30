# The compose recipe

This recipe deploys a set of containers with `docker compose` or `podman
compose`. Every image must be pinned by digest. The owner taps Apply on
one commit, and that commit fixes exactly what runs.

It is one of the recipes that pullgate ships (README "Recipes that
pullgate ships"). Its folder in each release is the tarball
`pullgate_X.Y.Z_recipe_compose.tar.gz`.

## Set it up

```sh
pullgate bootstrap --recipe https://github.com/code6x/pullgate/releases/download/vX.Y.Z/pullgate_X.Y.Z_recipe_compose.tar.gz \
    --instance example-app --repo git@git.example.com:example-org/config-repo.git
```

The recipe's `setup` runs once, as root, before the config is written:

1. It writes `/etc/pullgate-recipes/example-app/settings.toml` with the
   defaults and comments, if there is no such file. `recipe update` and
   `recipe use` never change it.
2. It checks the runtime, `python3` with PyYAML, and the state folder.
3. It refuses the host if a compose project named `example-app` exists
   and this recipe did not make it.

If a check fails, edit the settings and run the bootstrap again.

The host needs: `docker` with the compose plugin (2.20 or newer), or
`podman` with `podman compose`; `python3` with PyYAML (Debian and Ubuntu:
`apt install python3-yaml`); and `cosign` only if `verify` is on.

## The repo

A compose file at the top of the repo: `compose.yaml`, or the list in the
setting `files`. Every service needs an image pinned by digest:

```yaml
services:
  web:
    image: example/app:1.4@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
    env_file: app.env
    volumes:
      - ./config:/config:ro
```

A tag before the digest is fine. The runtime uses the digest; the
question shows the tag as a label only.

## The settings

`/etc/pullgate-recipes/NAME/settings.toml`, with `NAME` the instance. The
folder and the file are owned by root, with mode 0755 and 0644, not
writable by group or others, and no symlink. The check user reads the
file, so it holds **no secret**. Public files that the settings name (a
cosign public key) go into the same folder.

The format: one `key = value` per line, with strings (`"..."` or
`'...'`), `true` or `false`, whole numbers, lists of strings on one line,
and `#` comments. An unknown key or a wrong type is an error. The file is
read as data; it is never run.

| key | default | what it does |
|---|---|---|
| `runtime` | `"docker"` | `"docker"` or `"podman"` |
| `docker`, `podman` | `"/usr/bin/docker"`, `"/usr/bin/podman"` | the program of the runtime: an absolute path to a file of root |
| `python3` | `"/usr/bin/python3"` | the Python that reads the compose files |
| `files` | `["compose.yaml"]` | the compose files, relative to the top of the repo |
| `model_check` | `true` | run `RUNTIME compose config --no-interpolate --quiet` in `check` |
| `require_healthcheck` | `false` | refuse a service with no healthcheck |
| `verify` | `"off"` | `"off"`, `"key"` or `"keyless"`: `cosign verify` of each image |
| `verify_in` | `"check"` | `"check"`: in `check` and again in `apply`; `"apply"`: in `apply` only |
| `verify_key` | | `verify = "key"`: the name of the public key file in the settings folder |
| `verify_identity`, `verify_issuer` | | `verify = "keyless"`: the certificate identity and its OIDC issuer |
| `cosign` | `"/usr/bin/cosign"` | the program of cosign |
| `registry_auth` | | a folder of root with `config.json` (mode 0600) for the registry login. Only `apply` reads it. |
| `state_dir` | `"/var/lib/pullgate-compose"` | where `apply` keeps the copies of the project |
| `health_timeout` | `300` | seconds that `health` waits |
| `health_interval` | `5` | seconds between two looks of `health` |

Every program is checked before it runs: an absolute path, a file of
root that no one else can write, in folders of root. No script looks a
program up in `PATH`.

## check (the check user, data only)

`check` reads the compose files as data, with PyYAML's safe loader. It
runs no code from the commit. It refuses the commit (exit 1, the reason
on the last line) when:

- a service has no `image:`, has `build:`, or has `pull_policy: build`;
- a service has `provider:` (it runs a program on the host), or the file
  uses `models:` (not pinned by digest), or an `x-podman` key (podman-compose
  reads it to change how a service runs);
- an image has no `@sha256:` digest of 64 hex digits. This counts for
  every `image:` in every file, also one that a later file or a service
  with `extends:` replaces;
- a value uses `$` (a variable that compose fills in from `.env` at apply
  time), except in `environment`, `labels`, `annotations`, `command`,
  `entrypoint`, `healthcheck` and `ports`. So the question shows the
  paths, modes and images that run;
- a file uses `include:`, or `extends:` with `file:`, or `extends:` of a
  service that is not in the same file (compose follows `extends:` inside
  each file, before it joins the files);
- a path that compose reads (`env_file`, `label_file`, `secrets.*.file`,
  `configs.*.file`) or the source of a relative bind mount is absolute
  (bind mounts may be absolute), holds `..` or `$`, or has a symlink on
  its way. A compose file or `.env` that is a symlink is refused too;
- a `driver_opts.device` with `bind` is empty or not an absolute path:
  compose would make it a path in the repo, where a symlink can lead anywhere;
- the options `driver_opts.o` of a volume are longer than 4096 characters,
  or those of all volumes than 262144;
- a file, or the services with those they extend, hold far more values than
  any real project: the summary would not be ready in time;
- a volume, network, secret or config has a name that YAML readers do not
  take for text (`true`, `null`, with no quotes);
- a key is not a key of the compose file format, a key (or `<<`) is set
  twice (also in a mapping that `<<` merges), or a YAML tag is used (only `!!str` on a value is fine);
- a file is not UTF-8, or holds a line end that not every YAML reader
  knows (U+0085, U+2028, U+2029);
- a line of `.env` is not `KEY=value` (or `export KEY=value`), or it sets
  a `COMPOSE_` or `DOCKER_` variable (they change how compose runs: the
  host settings decide that);
- a long-syntax volume has a `type` other than `bind`, `volume` or
  `tmpfs` (an `image` volume is not pinned by digest);
- a relative bind mount holds a compose file or `.env` (for example
  `.:/app`): a container could change the files that compose reads;
- a volume that compose reads as a Windows path (`c:/data:/data`, also
  with a one-letter volume name);
- `require_healthcheck = true`, and a service has no healthcheck, or turns it
  off with `disable: true` or `test: ["NONE"]`. A `test` list must start with
  `CMD` or `CMD-SHELL` as plain text, not as a variable. `test: NONE` as text
  is refused too: it does not turn the check off, but runs a command named
  `NONE`, so the container is normally unhealthy. The rule checks each file
  and each service, including a service used by `extends:`.

These rules run **before** any compose tool reads the files: a compose
tool follows `include:` by itself, even to a path outside the repo or a
URL. Then, if `model_check = true`, `RUNTIME compose config
--no-interpolate --quiet` checks the whole model. It needs no access to
the daemon. If it cannot run as the check user (for example, a
`podman compose` provider with no `--no-interpolate`), set `model_check =
false`: the recipe's own checks are then the whole check.

`check` exits 3 ("nothing to apply on this host") when no compose file,
`.env`, file that the project reads, or bind mount source in the repo
changed.

**Signatures.** With `verify = "key"` or `"keyless"`, `check` runs
`cosign verify` on each image digest. The policy is in the settings,
never in the repo. A failed verify fails `check`, so no question is
asked. Notes:

- `cosign` needs the network to reach the registry (and Rekor, for
  keyless). With `check_sandbox = "systemd"` in `[commands]` (the
  stronger sandbox, see the README of pullgate), set
  `check_network = true`, or set `verify_in = "apply"`.
- The check user has no registry login. For a private registry, set
  `verify_in = "apply"`.

## summary (the check user, data only)

Per service: new, removed, or its image changed (`old → new`, 12
characters of each digest, and the tag as a label). For other changes:
the names of the changed keys, never their values (`environment:` often
holds secrets). `.env` changed: one line, no values. With several files
and `extends:`, the image is the one that compose runs.

A key counts as changed when its value changed in **any** of the files, or
in a service that it extends, also when another file sets the same key. The
summary compares the text of the file: YAML readers do not agree on plain
values such as `1:20`, `010` or `on`. So `5` and `"5"` count as different.

A long name of an image gets lines of its own, after the line with both
digests. A long name of a volume or network is cut in the middle.

If the recipe cannot read the applied compose files (for example, an
older version of the recipe allowed them), the summary starts with
`WARN: the applied compose files cannot be compared`, and every service
is shown as new, with all its warnings.

`WARN: ` lines come first, for each new or changed service. The recipe
looks at each file and at each service of `extends:` on its own, and shows
the warnings of all of them, because compose joins lists such as `volumes`
and `cap_add`. So a warning may name a setting that a later file turns
off. The worst come first, over all services: `privileged`, host
namespaces and networks, and mounts of `/` or of a runtime socket; then
`cap_add`, devices and `security_opt`; then mounts of folders like `/etc`;
then other mounts. The question shows 10 of these lines and counts the
rest, so with more than 10 the recipe joins them: one line for each kind,
with the services, and one for the mounts of a service or of the top-level volumes. **When the
question says "more warnings from the summary", read the diff before you
tap.** The settings that give a warning: `privileged: true` (also in a
`post_start` or `pre_stop` hook), `cap_add`,
`network_mode`, `pid`, `ipc`, `userns_mode`, `uts` or `cgroup` set to
`host` or to another container's (`container:` or `service:`), a network
that is the host's, `devices`, `device_cgroup_rules`, `volumes_from`, `security_opt`
with anything but `no-new-privileges` and the default profiles, `use_api_socket`,
`gpus`, `runtime`, devices in `deploy`, `annotations` other than
`org.opencontainers.image.*` (the container runtime acts on them: runc sets
systemd properties of the host with `org.systemd.property.*`), or a bind mount
of any absolute host path (for example `/`, `/etc`, `/root`, or the
Docker or Podman socket), or a named volume that brings in more than its
own folder.

For a named volume, each option counts on its own, because Docker decides
by all of them together which one it mounts:

- `driver_opts.device` always gives a warning, also when it is only a
  label. The one exception is the plain word `overlay` of a real overlay;
- the folders of an overlay and a second disk in `driver_opts.o`. No other
  option of `o` is shown: it may be a password;
- a `driver_opts.type` such as `proc` or `sysfs`: it mounts a file system
  of the host's kernel, whatever `device` says;
- a path with `..`, or an overlay folder with `\`, counts as the worst: the
  recipe cannot say where it ends;
- a `driver` other than `local`;
- two names of the file that are one volume for Docker (the same `name:`,
  or a `name:` like `PROJECT_KEY`): a service that uses one gets the
  warnings of both.

The recipe reads only the files. It cannot see how a volume that is
already on the host was made: Docker keeps the old options of a volume when
the file changes, and an `external` volume can be of another project.

When the top-level `volumes` or `networks`
change, such a named volume and the network
`host` (by `name`, or as an external network) get a `WARN: ` line too, and the summary names the changed
top-level keys.

## apply (root, after the tap)

1. It runs every rule of `check` again, as root: `check` is not trusted
   (THREAT-MODEL T3). With `verify` on, it verifies the signatures again.
2. It copies the tree to a new folder `STATE_DIR/NAME/SHA-TIME-PID/`
   that only root can write, also for the commit that runs now (a
   rollback): a container may have changed the folder it runs from. It
   runs the rules on that copy, and `compose -p NAME pull` there. A
   failed pull changes nothing that runs.
3. It moves the link `STATE_DIR/NAME/current` to the new folder (a new
   link, then a rename). It keeps the folder before, and removes older
   ones.
4. It runs `compose -p NAME up -d --remove-orphans --pull never` from the
   new folder.
5. It writes the changed images to the report of the `applied` message.

The project name is the instance name. The tools run with a private
`HOME`; the registry login comes only from `registry_auth`.

## health (root)

It waits up to `health_timeout` seconds until each service runs and, if
it has a healthcheck, is `healthy`. It looks at least twice, so a
container that crashes right after the start fails. A container that
restarts in that time fails. A service with `restart: "no"` (the default)
or `"on-failure"` (`deploy.restart_policy` goes before it) that exited with 0 is done (a one-shot service). A
service of a profile, or with 0 replicas (`scale` or `deploy.replicas`), is
not waited for. All these keys count as in compose: also from
another file or from a service that is extended (`extends`). In an unclear
case it waits. On failure, the services that are not well come last.

It reads the containers by their label `com.docker.compose.project`, with
`RUNTIME ps` and `RUNTIME inspect`, the same for Docker and Podman.

**Relative bind mounts are for config.** A bind mount like
`./config:/config` points into the copy of one commit. Each apply makes a
new copy and removes the older ones, so what a container writes there is
lost. Keep data in named volumes, or in an absolute host path.

## Rollback

The template sets `on_failure = "rollback"`. pullgate's rollback runs
`apply` again with the last good tree: the old compose files with the old
digests. Those images are still on the host, so a rollback does not pull;
`up` uses `--pull missing`.

**After an update of this recipe**, its rules also hold for a rollback: a
rollback to a commit that the new rules refuse fails. Then the version
that failed stays on the host, and the instance is broken until you apply
a commit that fixes it (or use `pullgate status NAME --resume`).
Before you update the recipe, make sure that the applied compose files
pass the rules of the new version. If they do not, first apply a commit
that repairs them.

**A rollback brings back the old images, never the old data.** If a new
version of an app changes its database, the old version may not read it
any more. For such an app, set `on_failure = "pause"` in
`/etc/pullgate/NAME.toml`, and keep a backup before the change.

## Docker or Podman

One tarball serves both. `requires` in the manifest lists only `python3`,
which every host needs: pullgate checks `requires` of every instance of a
recipe at fetch. `setup` checks the runtime of the settings.

`podman compose` hands the work to another program (`docker-compose` or
`podman-compose`). `apply` runs `compose -p NAME --project-directory DIR
-f FILE pull` and `up -d --remove-orphans --pull never` (`--pull missing`
in a rollback): the provider must accept these flags. `docker-compose`
2.20 or newer does; podman-compose is not supported. `health` and `setup` use only `podman ps` and
`podman inspect`, which do not depend on the provider. The tests of the
recipe use a fake Docker. Rootless Podman is not supported.

## Not in this recipe

Building images; `include:` and `extends:` with `file:`; Swarm and
`docker stack`; pruning old images; rootless Podman; volumes and data.
