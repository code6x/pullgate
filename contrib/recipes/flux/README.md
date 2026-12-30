# The flux recipe

This recipe puts pullgate in front of [Flux](https://fluxcd.io/) on
Kubernetes. Flux normally follows a branch, so every push goes live with
no person in between. With this recipe, Flux follows one exact commit
(`spec.ref.commit` of a `GitRepository`). pullgate asks the owner about a
new commit; after the tap it **pins** Flux to that commit and waits until
Flux has applied it. No operator, no change to Flux.

It is one of the recipes that pullgate ships (README "Recipes that
pullgate ships"): `pullgate_X.Y.Z_recipe_flux.tar.gz` in each release.

## Setup

pullgate runs on a machine that can reach the API of the cluster (for
example an admin host), and follows the same repo as Flux. Flux keeps its
own read access to the repo.

**1. The gated objects, made once by hand, outside the repo.** A
`GitRepository` that the recipe pins, and the `Kustomization` objects
that build from it:

```yaml
apiVersion: source.toolkit.fluxcd.io/v1
kind: GitRepository
metadata:
  name: example-app
  namespace: flux-system
spec:
  interval: 10m
  url: ssh://git@git.example.com/example-org/config-repo.git
  secretRef:
    name: example-app-deploy-key
  ref:
    branch: main
    commit: 0123456789abcdef0123456789abcdef01234567   # the commit that runs now
---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: apps
  namespace: flux-system
spec:
  interval: 10m
  sourceRef:
    kind: GitRepository
    name: example-app
  path: ./clusters/example
  prune: true
```

`kubectl apply -f` this file once. **These objects must not be in the
repo.** Many Flux setups keep their own objects in the repo
(`flux-system/gotk-sync.yaml`, with `ref.branch`). Then Flux would apply
that file, take the pin away again, and follow the branch with no gate.
So `check` refuses a commit whose build has the gated `GitRepository` or
one of the gated `Kustomization` objects. If your repo has
`flux-system/gotk-sync.yaml`, take it out of the path that these
Kustomizations build.

With `spec.ref.commit`, Flux fetches the branch and checks out that
commit. The commit must be on the branch: pullgate only asks about
commits of the branch.

Do not set `dir` in `[repo]` of the instance config: Flux builds `path`
from the top of the repo, so the check must read the whole repo too.
`apply` reads the instance config (`instance_config`, by default
`/etc/pullgate/NAME.toml`) and refuses to run when it sets `dir`.

The gated `GitRepository` must not have `spec.ignore`, `spec.include`,
`spec.sparseCheckout` or `spec.suspend`: each one would make Flux build
other files than the check read, or keep the old artifact. `apply`
checks this before the patch.

A gated Kustomization must not be suspended: the pin would move, and the
other Kustomizations would apply while this one does not. `apply`
refuses it.

Only the Kustomizations of the settings may read the gated
`GitRepository`. `apply` lists the Kustomizations and `HelmChart` objects
of all namespaces and refuses to run when another one uses the gated
source (also one of another pullgate instance with another path, or a
`HelmRelease` with a chart from it): no rule of this instance would read
what it applies. Use one `GitRepository` for each instance. A Flux
`ArtifactGenerator` (`source.extensions.fluxcd.io`) is not listed: do not
make one on the gated source.

No `GitRepository` in the repo may point to this same repo: it could pin
another commit (also of another branch) that the owner never saw. `apply`
compares its `spec.url` with the URL of the gated source and of
`[repo]` in the instance config, and refuses it.

**2. The Role.** A service account with only what the recipe needs:
`get` and `patch` on the one `GitRepository`, `get` and `patch` on
the Kustomizations of the settings (`flux reconcile` sets an annotation),
each by its name (`resourceNames`), and, in a `ClusterRole`, `list` on
Kustomizations and HelmCharts in all namespaces (to find another one on
the gated source; `list` cannot be limited by name). The `list` shows the specs of
all Kustomizations, with their `postBuild.substitute` values: keep no
secret there.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: pullgate-example-app
  namespace: flux-system
rules:
- apiGroups: ["source.toolkit.fluxcd.io"]
  resources: ["gitrepositories"]
  resourceNames: ["example-app"]
  verbs: ["get", "patch"]
- apiGroups: ["kustomize.toolkit.fluxcd.io"]
  resources: ["kustomizations"]
  resourceNames: ["infra", "apps"]
  verbs: ["get", "patch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: pullgate-example-app-list
rules:
- apiGroups: ["kustomize.toolkit.fluxcd.io"]
  resources: ["kustomizations"]
  verbs: ["list"]
- apiGroups: ["source.toolkit.fluxcd.io"]
  resources: ["helmcharts"]
  verbs: ["list"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: pullgate-example-app-list
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: pullgate-example-app-list
subjects:
- kind: ServiceAccount
  name: pullgate-example-app
  namespace: flux-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: pullgate-example-app
  namespace: flux-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: pullgate-example-app
subjects:
- kind: ServiceAccount
  name: pullgate-example-app
  namespace: flux-system
```

Write a kubeconfig for that service account to a file of root, mode
0600, for example `/etc/pullgate/example-app.kubeconfig`. Only `apply`,
`health` and `setup` read it; the check user never gets it.

**3. Bootstrap.**

```sh
pullgate bootstrap --recipe https://github.com/code6x/pullgate/releases/download/vX.Y.Z/pullgate_X.Y.Z_recipe_flux.tar.gz \
    --instance example-app --repo git@git.example.com:example-org/config-repo.git
```

`setup` runs once, as root. It writes
`/etc/pullgate-recipes/example-app/settings.toml` with the defaults if
there is none. Set `source`, `kustomizations`, `path` and `kubeconfig`
there, and run the bootstrap again: `setup` then checks the tools and that
it can read the gated objects.

The host needs `kubectl`, `flux`, `kustomize` (or `kubectl kustomize`) and
`python3` with PyYAML.

## Settings

| key | default | what |
|---|---|---|
| `kubectl`, `flux` | `/usr/bin/kubectl`, `/usr/bin/flux` | the programs |
| `kustomize` | `/usr/bin/kustomize` | the program for `kustomize build`; empty: `kubectl kustomize` |
| `python3` | `/usr/bin/python3` | python3 with PyYAML |
| `kubeconfig` | | the kubeconfig of the service account: a file of root, mode 0600 |
| `instance_config` | `/etc/pullgate/NAME.toml` | the instance config of pullgate; `apply` refuses it with `[repo] dir` |
| `namespace` | `flux-system` | the namespace of the gated objects |
| `source` | | the name of the gated `GitRepository` |
| `kustomizations` | | the gated `Kustomization` objects, reconciled and waited for in this order |
| `path` | `.` | the folder of the repo that they build (their `spec.path`) |
| `health_timeout` | `600` | seconds to wait for Ready at the commit |
| `health_interval` | `5` | seconds between two looks |

## Pinned artifacts

The gate covers git. Anything that Flux takes from elsewhere must be
pinned too, else it changes with no tap. So `check` refuses, in the built
objects:

- a `GitRepository` without an exact `spec.ref.commit` (a branch, a tag or
  a semver can move);
- an `OCIRepository` without `spec.ref.digest` (`sha256:…`);
- a `Bucket` (it cannot be pinned);
- a source with `spec.suspend` set to anything but `false`: Flux keeps its old artifact when
  its pin changes, so it does not count as pinned;
- a kind of a Flux API group that the recipe does not know (a new kind
  may follow a ref that moves);
- a document with `items:` (a `List`): Flux applies each item, but the
  rules read only the outer object;
- a YAML merge key (`<<`), here and in the kustomization files: YAML
  parsers do not agree on which key wins;
- a `${` in any key: after the substitution it could be another key
  (like `items`);
- a `HelmRelease` or `HelmChart` without one exact chart version (no `*`,
  `>`, `<`, `^`, `~`, `x` or range), and a `HelmRelease` whose `chartRef`
  is not in the repo (so its pin cannot be checked);
- a `sourceRef` of a `Kustomization`, `HelmRelease` or `HelmChart`, or a
  `GitRepository` `spec.include`, that names a source that is not in the
  repo (only a `HelmRepository` may be outside), or names the gated
  `GitRepository` (a new `Kustomization` on it would apply a folder that
  no rule read);
- every object of a Flux API group that the recipe does not know (the Flux
  Operator's `fluxcd.controlplane.io`, `source.extensions.fluxcd.io` with
  its `ArtifactGenerator`), and every `ExternalArtifact`: they can change
  with no tap;
- a `${…}` variable in the kind, name or namespace of any object, or
  anywhere in a Flux object: Flux's `postBuild` substitution would change
  it after the check;
- in any object, a `${` that is not one closed `${NAME}`,
  `${NAME:=default}` or `${NAME:-default}` (a plain default) in the same
  value or key: Flux substitutes the YAML text of the object, so an open
  `${X:=` could take in the next fields and change them;
- a SOPS encrypted object that is not a `Secret` (`apiVersion: v1`), and
  `ENC[…]` in the kind, name or namespace of any object or anywhere in a
  Flux object: Flux decrypts after the check, into any object;
- an object with `kustomize.toolkit.fluxcd.io/ssa: Ignore` or
  `IfNotPresent`, `kustomize.toolkit.fluxcd.io/reconcile: disabled` or
  `kustomize.toolkit.fluxcd.io/prune: disabled` (it would stay after its
  removal), as
  a label or an annotation, and a `${…}` or `ENC[…]` in any label or
  annotation (Flux would change them after the check): Flux
  would keep an object of the cluster that was not checked.

A `sourceRef` matches a source of the build only with the same kind,
namespace and name (an object with no namespace matches only a reference
with no namespace).

Use an OCI `HelmRepository` with a pinned `OCIRepository` where you can.
An exact chart version from a `HelmRepository` is a name, not a pin of
the content: the chart server can publish that version again with other
content, and Flux could install it later with no tap. Only a `chartRef`
to an `OCIRepository` with a digest pins the content.

## check (the check user, data only)

**First the raw files.** `kustomize build` fetches a URL in `resources:`
(a remote base) before any rule could refuse it. So `check` first reads
every `kustomization.yaml` of `path` and of the folders it names, with a
YAML parser that loads data only, and with no YAML alias. kustomize reads
keys in any case, so the keys are folded to lower case first; a key that
is not ASCII, and two keys with the same folded name, are refused. A
`.sourceignore` anywhere in the commit is refused: Flux would apply other
files than the check read. Then it refuses:

- every key that the recipe does not know, also `helmCharts:` (this recipe
  never enables Helm in kustomize; pin a chart in a `HelmRelease`) and
  `openapi:`;
- in `resources:`, `components:`, `bases:`, `crds:`, `configurations:`,
  `patchesStrategicMerge:`, `patches:`, `patchesJson6902:`,
  `replacements:` and the files of `configMapGenerator:` and
  `secretGenerator:`: a URL, an absolute path, a path out of the tree
  (also through a symlink), a symlink followed by `..`, a path that is
  not in the commit, and a path
  that kustomize could read as a remote repo (a `:`, `@`, `?` or `\`, or a
  first folder with a dot, like `github.com/…`);
- a `patches:` or `patchesJson6902:` entry that is not a mapping, a patch file with `ENC[` (Flux decrypts patches before its build), a
  `configMapGenerator:` or `secretGenerator:` file or literal with
  `ENC[` (Flux decrypts them before its build too, so the content and the
  name hash would differ), a generator file that is a kustomization file
  (Flux may write it before its build), and
  an inline `patchesStrategicMerge` entry (use `patches:` with `patch:`);
- a generator, transformer or validator that is not in the recipe's list
  of kustomize's own (`apiVersion: builtin`, no Helm), that names a
  function, or that is a folder. The file keys of a builtin
  (`path`, `paths`, `files`, `envs`, `env`) follow the path rules above.

For one more wall, set `check_sandbox = "systemd"` in the instance config
(the main README): then `check` has no network, so a fetch fails.

**Then** it runs `kustomize build --load-restrictor
LoadRestrictionsRootOnly PATH`, with no Helm, no plugins and no exec
functions, in a private `HOME`, and with no cluster access. Then it reads
the objects as data and refuses:

- the gated `GitRepository` or a gated `Kustomization`;
- an object that breaks a rule of "Pinned artifacts".

It exits 3 ("nothing to apply") when the built objects of the old tree and
the new tree are the same, but never after a failed apply
(`PULLGATE_FAILED_SHA` is set): Flux may still be pinned to the failed
commit, so a commit with the old objects must still be asked. Two values that PyYAML reads the same but Kubernetes does not (`1e-05` and `"1e-05"`) count as a change.

## summary (the check user, data only)

The objects that are new, removed or changed (`kind namespace/name`).
`WARN: ` lines come first, the most important at the top (with more than
10, those of one kind are joined in one line): a `ClusterRole`,
`ClusterRoleBinding` or `CustomResourceDefinition`, a removed `Namespace`, a changed `Secret` (by
name only, never a value), `hostPath`, `privileged: true`,
`hostNetwork: true`, and every Flux object. For a Flux object the line
also shows where it points (`url`, `commit`, `digest`, `tag`, `branch`,
`version`, `path`, its source and chart; a joined line has only the first
of them, and a user in the `url` shows only as "with a user"): the recipe does not read the content behind another source, so
the owner must judge it. A last line says that Flux
applies this with its own variable substitution and decryption
(`postBuild`, SOPS), so the cluster sees more than this list.

## apply (root, after the tap)

1. The rules of `check` again, and the build again, as root: `check` is
   not trusted. Then it reads each gated `Kustomization` from the cluster
   and stops unless its `spec.sourceRef` is `SOURCE`, its `spec.path` is
   `path` of the settings, it has no `spec.components`, `spec.patches`,
   `spec.targetNamespace`, `spec.ignore`, `spec.commonMetadata`,
   `spec.images`, `spec.namePrefix` or `spec.nameSuffix`, and
   its `postBuild.substituteFrom` names no ConfigMap or Secret that the
   repo makes. It also stops if the gated
   `GitRepository` has no full `spec.ref.commit`, or has `spec.ignore` or
   `spec.include`. `setup` checks the
   same.
2. Pin: `kubectl patch gitrepository SOURCE --type merge` with
   `spec.ref.commit` = the full SHA.
3. `flux reconcile source git SOURCE`, then
   `flux reconcile kustomization K` for each Kustomization of the
   settings, in their order.
4. Two lines for the "applied" message: what was pinned and reconciled.

## health (root)

It waits up to `health_timeout` until:

- the `GitRepository` has `status.artifact.revision` at the full SHA
  (`main@sha1:SHA`, `sha1:SHA`, or the older `main/SHA`) and `Ready=True`;
- each Kustomization of the settings has `Ready=True`,
  `status.lastAppliedRevision` at the full SHA, and
  `status.observedGeneration` equal to `metadata.generation`.

A Ready state that comes after `health_timeout` (a slow read) is a
failure too; each read has a 30 second limit. On failure, what is not well comes last, cleaned.

## Rollback

pullgate's rollback runs `apply` with the last good tree, so Flux is
pinned to the old commit again, and with `prune: true` it removes the new
objects. A CRD, a removed field or the data of an app may not go back
cleanly, so the template sets `on_failure = "pause"`. Use
`on_failure = "rollback"` only when the objects have no state, for example
a plain app with no CRD and no volume.

## Tests

The Go tests (`contrib/recipes/flux_test.go`) use a fake `kubectl`, `flux`
and `kustomize` that record each call. There is no test against a real
cluster yet (`kind` with `flux install`).
