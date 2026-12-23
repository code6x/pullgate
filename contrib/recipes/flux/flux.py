"""The data side of the flux recipe of pullgate.

It reads kustomization files and the output of "kustomize build" as data
only (PyYAML safe_load). It never runs a tool and never talks to a
cluster. The shell scripts of the recipe call it; README.md of the recipe
says what each rule is for. Run it with python3 -I.

  flux.py rules    --tree T --path P            (the raw files, before kustomize)
  flux.py objects  --built F --source NS/NAME --kustomization NS/NAME...
  flux.py same     --built F --old F            (exit 3: the same objects)
  flux.py summary  --built F [--old F]
  flux.py health   --sha SHA --source F --kustomization F...  (exit 10: wait)
  flux.py gated    --file F --source NS/NAME --path P   (a gated Kustomization)
  flux.py instance --file F                     (the instance config: no [repo] dir)
  flux.py others   --file F --source NS/NAME --kustomization NS/NAME...
"""

import argparse
import json
import os
import re
import sys
import urllib.parse

import yaml

sys.path.insert(0, os.path.join(os.path.dirname(os.path.realpath(__file__)), "lib"))
from warnlines import HOST_DIR, OTHER_DIR, ROOT, STRONG, cut, one_line, warn_lines  # noqa: E402

MAX_FILE = 4 << 20
MAX_FILES = 2000
MAX_DOCS = 20000
MAX_LIST = 256 << 20  # a list of all Kustomizations or HelmCharts of a cluster
KUSTOMIZATION_NAMES = ("kustomization.yaml", "kustomization.yml", "Kustomization")

# The keys of a kustomization.yaml that this recipe knows, in lower case.
# kustomize reads keys in any case (Go's encoding/json), so the keys are
# folded to lower case before any rule, and every other key is refused.
LIST_PATH_KEYS = ("resources", "components", "bases", "crds", "configurations", "patchesstrategicmerge")
PLUGIN_KEYS = ("generators", "transformers", "validators")
DATA_KEYS = ("apiversion", "kind", "metadata", "namespace", "nameprefix", "namesuffix", "commonlabels",
             "commonannotations", "labels", "images", "replicas", "vars", "sortoptions", "buildmetadata",
             "generatoroptions")
OTHER_KEYS = ("patches", "patchesjson6902", "configmapgenerator", "secretgenerator", "replacements")
KNOWN_KEYS = set(LIST_PATH_KEYS + PLUGIN_KEYS + DATA_KEYS + OTHER_KEYS)
REFUSED_KEYS = {
    "helmcharts": "needs Helm, which this recipe never enables (pin the chart in a HelmRelease instead)",
    "helmchartinflationgenerator": "needs Helm, which this recipe never enables",
    "helmglobals": "needs Helm, which this recipe never enables",
    "openapi": "can load a schema from a URL",
}
# The builtin plugins that a generators or transformers entry may name, and
# their keys that name files.
BUILTIN_FILES = {
    "patchtransformer": ("path",),
    "patchjson6902transformer": ("path",),
    "patchstrategicmergetransformer": ("paths",),
    "configmapgenerator": ("files", "envs", "env"),
    "secretgenerator": ("files", "envs", "env"),
    "replacementtransformer": (),
    "labeltransformer": (),
    "annotationstransformer": (),
    "namespacetransformer": (),
    "prefixsuffixtransformer": (),
    "prefixtransformer": (),
    "suffixtransformer": (),
    "imagetagtransformer": (),
    "replicacounttransformer": (),
    "hashtransformer": (),
    "sortordertransformer": (),
}

FLUX = "toolkit.fluxcd.io/"
# The Flux API groups and kinds this recipe knows. Every other kind of a
# Flux group is refused: a new kind may follow a ref that moves.
FLUX_KINDS = {
    "source.toolkit.fluxcd.io": {"GitRepository", "OCIRepository", "HelmRepository", "HelmChart", "Bucket", "ExternalArtifact"},
    "kustomize.toolkit.fluxcd.io": {"Kustomization"},
    "helm.toolkit.fluxcd.io": {"HelmRelease"},
    "notification.toolkit.fluxcd.io": {"Alert", "Provider", "Receiver"},
    "image.toolkit.fluxcd.io": {"ImageRepository", "ImagePolicy", "ImageUpdateAutomation"},
}
FLUX_GROUPS = tuple(FLUX_KINDS)
# Flux's postBuild substitution works on the YAML text of an object. A
# ${...} that does not close in the same string could take in the next
# fields. Only ${NAME}, ${NAME:=default} and ${NAME:-default} with a plain
# default are allowed, in one string.
PLAIN_VAR = re.compile(r"\$\{[A-Za-z_][A-Za-z0-9_]*(:?[-=][^${}\n\r]*)?\}")
EXACT_VERSION = re.compile(r"^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$")
DIGEST = re.compile(r"^sha256:[0-9a-f]{64}$")
SHA = re.compile(r"^[0-9a-f]{40}([0-9a-f]{24})?$")


class Refused(Exception):
    pass


def clean(s, n=200):
    """One line of text from the repo or the cluster, safe to show."""
    s = "".join(c if c.isprintable() else "?" for c in str(s))
    return s if len(s) <= n else s[: n - 3] + "..."


def load_all(path):
    st = os.lstat(path)
    if not os.path.isfile(path) or os.path.islink(path):
        raise Refused(f"{path} is not a regular file")
    if st.st_size > MAX_FILE:
        raise Refused(f"{path} is larger than {MAX_FILE} bytes")
    with open(path, "rb") as f:
        data = f.read()
    docs = safe_docs(data, path)
    if len(docs) > MAX_DOCS:
        raise Refused(f"{path} has more than {MAX_DOCS} documents")
    return docs


class NoDupLoader(yaml.SafeLoader):
    """SafeLoader that refuses a key twice in one mapping (PyYAML keeps the
    last one without a word)."""

    def construct_mapping(self, node, deep=False):
        seen = set()
        for k, _ in node.value:
            if k.tag == "tag:yaml.org,2002:merge" or getattr(k, "value", None) == "<<":
                # YAML parsers do not agree on which key wins with <<.
                raise Refused("a YAML merge key (<<) is used. Fix: write the keys out")
            key = self.construct_object(k, deep=True)
            try:
                if key in seen:
                    raise Refused(f"the key {clean(key)} is there twice in one mapping. Fix: keep one")
                seen.add(key)
            except TypeError:
                raise Refused("a key of a mapping is not a plain value. Fix: use plain keys")
        return super().construct_mapping(node, deep)


def safe_docs(data, what):
    """YAML documents as data, with no alias: an alias can make a small
    file very large in memory."""
    try:
        for ev in yaml.parse(data, Loader=yaml.SafeLoader):
            if isinstance(ev, yaml.AliasEvent):
                raise Refused(f"{what} uses a YAML alias (*name). Fix: write the value out")
        return list(yaml.load_all(data, Loader=NoDupLoader))
    except yaml.YAMLError as e:
        raise Refused(f"{what} is not valid YAML: {clean(e)}")


def is_url(s):
    return "://" in s or s.startswith(("git@", "github.com/", "gitlab.com/", "bitbucket.org/")) or "?ref=" in s or "//" in s.lstrip("./")


def remote_like(rel):
    """kustomize reads an entry as a remote repo before it looks for a local
    folder. Refuse every form it may read so: a scheme, user@host:path,
    host:path, a query, and a first folder that looks like a host name
    (github.com/..., GitHub.com/..., git.example.com/...)."""
    if is_url(rel) or is_url(rel.lower()) or any(c in rel for c in ":@?\\"):
        return True
    parts = [x for x in rel.split("/") if x not in ("", ".", "..")]
    return len(parts) > 1 and "." in parts[0]


def fold(o, what):
    """The keys of a mapping, all the way down, in lower case, as kustomize
    matches them. Two keys that fold to the same name are refused."""
    if isinstance(o, dict):
        out = {}
        for k, v in o.items():
            if not str(k).isascii():
                raise Refused(f"{what}: the key {clean(k)} is not ASCII (kustomize folds such keys in its own way). Fix: use ASCII keys")
            lk = str(k).lower()
            if lk in out:
                raise Refused(f"{what}: the key {clean(k)} is there twice (kustomize reads keys in any case). Fix: keep one")
            out[lk] = fold(v, what)
        return out
    if isinstance(o, list):
        return [fold(v, what) for v in o]
    return o


class Walker:
    def __init__(self, tree):
        self.tree = os.path.realpath(tree)
        self.seen = set()

    def inside(self, base, rel, what):
        if not isinstance(rel, str) or rel == "":
            raise Refused(f"{what}: an entry is not a path")
        if rel.startswith("/"):
            raise Refused(f"{what}: {clean(rel)} is an absolute path. Fix: use a path inside the repo")
        if remote_like(rel):
            raise Refused(f"{what}: {clean(rel)} is a URL (a remote base), or looks like one to kustomize (a :, @, ? or \\, or a first folder with a dot). Only files of the commit are allowed. Fix: copy it into the repo, under a folder name without a dot")
        joined = os.path.join(base, rel)
        full = os.path.realpath(joined)
        if full != os.path.realpath(os.path.normpath(joined)):
            raise Refused(f"{what}: {clean(rel)} goes through a symlink and then .., which kustomize reads in another way. Fix: use a path without a symlink before ..")
        if full != self.tree and not full.startswith(self.tree + os.sep):
            raise Refused(f"{what}: {clean(rel)} is outside the tree (also through a symlink). Fix: use a path inside the repo")
        if not os.path.lexists(joined) or not os.path.exists(full):
            raise Refused(f"{what}: {clean(rel)} is not in the commit. kustomize could read a missing path as a remote repo. Fix: add it, or remove the entry")
        return full

    def folder(self, d, rel):
        """d is a folder that kustomize reads as a kustomization."""
        if d in self.seen:
            return
        self.seen.add(d)
        if len(self.seen) > MAX_FILES:
            raise Refused(f"more than {MAX_FILES} kustomizations")
        found = [n for n in KUSTOMIZATION_NAMES if os.path.lexists(os.path.join(d, n))]
        if not found:
            raise Refused(f"{rel or '.'} has no kustomization.yaml")
        if len(found) > 1:
            raise Refused(f"{rel or '.'} has more than one kustomization file ({', '.join(found)})")
        name = os.path.join(rel, found[0]) if rel else found[0]
        docs = load_all(os.path.join(d, found[0]))
        if len(docs) != 1 or not isinstance(docs[0], dict):
            raise Refused(f"{name} is not one YAML mapping")
        k = fold(docs[0], name)
        for key in k:
            if key in REFUSED_KEYS:
                raise Refused(f"{name}: {key} is not allowed: it {REFUSED_KEYS[key]}")
            if key not in KNOWN_KEYS:
                raise Refused(f"{name}: the key {clean(key)} is not known to this recipe, so it cannot check it. Fix: remove it, or ask for it in an issue")
        for key in PLUGIN_KEYS:
            for e in self.items(k, key, name):
                self.plugin(d, e, f"{name} {key}")
        for key in LIST_PATH_KEYS:
            for e in self.items(k, key, name):
                if key == "patchesstrategicmerge" and isinstance(e, str) and "\n" in e:
                    raise Refused(f"{name}: an inline patchesStrategicMerge entry is not supported. Fix: use patches: with patch:")
                full = self.inside(d, e, f"{name} {key}")
                if key == "patchesstrategicmerge":
                    self.no_sops(full, f"{name} {key}")
                if key in ("resources", "components", "bases") and os.path.isdir(full):
                    self.folder(full, os.path.relpath(full, self.tree))
        for key in ("patches", "patchesjson6902", "replacements"):
            for p in self.items(k, key, name):
                if not isinstance(p, dict):
                    raise Refused(f"{name} {key}: an entry is not a mapping (kustomize could read it as a path or a URL). Fix: use - path: FILE or - patch: TEXT")
                if "path" in p:
                    full = self.inside(d, p["path"], f"{name} {key}")
                    if key != "replacements":
                        self.no_sops(full, f"{name} {key}")
                if "ENC[" in str(p.get("patch", "")):
                    raise Refused(f"{name} {key}: a patch is SOPS encrypted. Flux would decrypt it after this check. Fix: do not encrypt patches")
        for gen in ("configmapgenerator", "secretgenerator"):
            for g in self.items(k, gen, name):
                if isinstance(g, dict):
                    if "ENC[" in json.dumps(g.get("literals"), default=str):
                        raise Refused(f"{name} {gen}: a literal is SOPS encrypted. Flux would decrypt it after this check, and the name hash would change. Fix: use a SOPS encrypted Secret instead")
                    self.files(d, g, ("files", "envs", "env"), f"{name} {gen}", sops=True)

    def no_sops(self, full, what, kind="patches"):
        """Flux decrypts patch and generator files before its build, so they
        must be plain: else they could change objects after this check."""
        if os.path.isfile(full):
            if os.path.getsize(full) > MAX_FILE:
                raise Refused(f"{what}: {os.path.relpath(full, self.tree)} is larger than {MAX_FILE} bytes. Fix: make the file smaller")
            with open(full, "rb") as f:
                data = f.read(MAX_FILE + 1)
            if b"ENC[" in data:
                raise Refused(f"{what}: {os.path.relpath(full, self.tree)} is SOPS encrypted. Flux would decrypt it after this check. Fix: do not encrypt {kind}; use a SOPS encrypted Secret")

    def files(self, d, g, keys, what, sops=False):
        for key in keys:
            v = g.get(key)
            if v is None:
                continue
            for f in v if isinstance(v, list) else [v]:
                f = str(f)
                if key == "files" and "=" in f:
                    f = f.split("=", 1)[1]
                full = self.inside(d, f, f"{what} {key}")
                if os.path.basename(full) in KUSTOMIZATION_NAMES:
                    # Flux may write the kustomization file before its
                    # build, so its content would differ from this check.
                    raise Refused(f"{what} {key}: {clean(f)} is a kustomization file. Flux may change it before its build. Fix: read another file")
                if sops:
                    # Flux decrypts generator files before its build: the
                    # content, and so the name hash, would differ from
                    # what this check built.
                    self.no_sops(full, f"{what} {key}", "generator inputs")

    def items(self, k, key, name):
        v = k.get(key)
        if v is None:
            return []
        if not isinstance(v, list):
            raise Refused(f"{name}: {key} is not a list")
        return v

    def plugin(self, d, e, what):
        """A generator, transformer or validator: only kustomize's builtin
        ones that read no file out of the commit, never a plugin (an exec or
        a container function)."""
        if isinstance(e, str) and "\n" not in e:
            full = self.inside(d, e, what)
            if os.path.isdir(full):
                raise Refused(f"{what}: {clean(e)} is a folder. This recipe cannot check what a folder of plugin configs builds. Fix: name each config file")
            docs = load_all(full)
        else:
            docs = safe_docs(e, what) if isinstance(e, str) else [e]
        for doc in docs:
            if not isinstance(doc, dict):
                raise Refused(f"{what}: an entry is not a YAML mapping")
            doc = fold(doc, what)
            md = doc.get("metadata") if isinstance(doc.get("metadata"), dict) else {}
            ann = md.get("annotations") if isinstance(md.get("annotations"), dict) else {}
            kind = str(doc.get("kind", "")).lower()
            if doc.get("apiversion") != "builtin" or any("function" in str(a).lower() for a in ann) or kind not in BUILTIN_FILES:
                raise Refused(f"{what}: {clean(doc.get('kind'))} is a plugin, or a builtin this recipe does not allow (apiVersion {clean(doc.get('apiversion'))}). Only these builtins are allowed: {', '.join(sorted(BUILTIN_FILES))}")
            self.files(d, doc, BUILTIN_FILES[kind], what)
            for r in doc.get("replacements") or []:
                if isinstance(r, dict) and "path" in r:
                    self.inside(d, r["path"], f"{what} replacements")


def cmd_rules(a):
    tree = os.path.realpath(a.tree)
    w = Walker(tree)
    start = w.inside(tree, a.path, "path in the settings") if a.path not in ("", ".") else tree
    if not os.path.isdir(start):
        raise Refused(f"the path {clean(a.path)} of the settings is not a folder of the commit")
    w.folder(start, "" if start == tree else os.path.relpath(start, tree))
    for d, dirs, files in os.walk(tree):
        dirs[:] = [x for x in dirs if x != ".git"]
        if ".sourceignore" in files:
            raise Refused(f"{os.path.relpath(os.path.join(d, '.sourceignore'), tree)}: Flux would leave files out of what it applies, so it would apply other objects than this recipe checked. Fix: remove the .sourceignore")


def objects(path):
    out = []
    for doc in load_all(path):
        if doc is None:
            continue
        if not isinstance(doc, dict):
            raise Refused("the build output holds a document that is not an object")
        if "items" in doc:
            # Flux applies each item of a list as an object of its own, and
            # the rules here read only the outer object.
            raise Refused(f"the build output holds a {clean(doc.get('kind'))} with items (a list of objects). Fix: write each object out on its own")
        md = doc.get("metadata") or {}
        out.append((str(doc.get("kind", "")), str(md.get("namespace") or ""), str(md.get("name") or ""), doc))
    return out


def ref(s):
    ns, _, name = s.partition("/")
    if not ns or not name:
        raise Refused(f"{clean(s)} is not NAMESPACE/NAME")
    return ns, name


def spec(doc):
    s = doc.get("spec")
    return s if isinstance(s, dict) else {}


def strings(o, path=""):
    """Every key and string value of a document, all the way down: (the
    path of keys where it is, the text, whether it is a key)."""
    if isinstance(o, dict):
        for k, v in o.items():
            p = f"{path}.{k}" if path else str(k)
            yield p, str(k), True
            yield from strings(v, p)
    elif isinstance(o, list):
        for i, v in enumerate(o):
            yield from strings(v, f"{path}[{i}]")
    elif isinstance(o, str):
        yield path, o, False


def open_var(doc):
    """The key path of a key with any ${ (after the substitution it could
    be another key, like items), or of a value with a ${ that is not a
    plain, closed variable (PLAIN_VAR). Never the value: it may be a
    Secret's."""
    for p, x, key in strings(doc):
        if "${" in (x if key else PLAIN_VAR.sub("", x)):
            return p
    return None


def source_refs(kind, s):
    """The references to a source in a Flux object: (what, ref, (default
    kind, kinds that may be outside the repo...))."""
    out = []
    def add(what, r, kinds):
        if isinstance(r, dict):
            out.append((what, r, kinds))
    if kind == "Kustomization":
        add("spec.sourceRef", s.get("sourceRef"), ("GitRepository",))
    elif kind == "HelmRelease":
        chart = s.get("chart") if isinstance(s.get("chart"), dict) else {}
        cs = chart.get("spec") if isinstance(chart.get("spec"), dict) else {}
        # A chart version of a HelmRepository is exact, but its content can
        # be published again (README of the recipe, "Pinned artifacts").
        add("spec.chart.spec.sourceRef", cs.get("sourceRef"), ("HelmRepository", "HelmRepository"))
    elif kind == "HelmChart":
        add("spec.sourceRef", s.get("sourceRef"), ("HelmRepository", "HelmRepository"))
    elif kind == "GitRepository":
        for i in s.get("include") or []:
            if isinstance(i, dict):
                add("spec.include repository", i.get("repository"), ("GitRepository",))
    return out


def cmd_objects(a):
    src = ref(a.source)
    gated = {("GitRepository",) + src}
    for k in a.kustomization or []:
        gated.add(("Kustomization",) + ref(k))
    objs = objects(a.built)
    # The Flux sources of the build, by kind, namespace ("" for none) and name.
    # A suspended source keeps its old artifact when its pin changes, so it
    # does not count as pinned.
    names = {(k, ns, n) for k, ns, n, d in objs if str(d.get("apiVersion", "")).startswith("source.toolkit.fluxcd.io/") and spec(d).get("suspend", False) is False}
    problems = []
    for kind, ns, name, doc in objs:
        flux = str(doc.get("apiVersion", "")).find(FLUX) >= 0
        label = f"{kind} {ns}/{name}" if ns else f"{kind} {name}"
        md = doc.get("metadata") if isinstance(doc.get("metadata"), dict) else {}
        # Flux's postBuild substitution changes ${...} in the cluster; it
        # must not change what makes an object gated or pinned.
        if any("${" in str(x) for x in (doc.get("apiVersion"), kind, md.get("name"), md.get("namespace"))) or (flux and "${" in json.dumps(doc, default=str)):
            problems.append(f"{label} has a ${{...}} variable in its kind, name, namespace, or (a Flux object) anywhere. Flux would change it in the cluster after this check. Fix: write the value out")
            continue
        # Flux decrypts a SOPS object as a whole, after this check: only a
        # plain Secret may be encrypted.
        if "sops" in doc and not (doc.get("apiVersion") == "v1" and kind == "Secret"):
            problems.append(f"{label} is SOPS encrypted, and is not a Secret (apiVersion v1). Flux would decrypt it into any object after this check. Fix: encrypt only Secrets")
            continue
        if any("ENC[" in str(x) for x in (doc.get("apiVersion"), kind, md.get("name"), md.get("namespace"))) or (flux and "ENC[" in json.dumps(doc, default=str)):
            problems.append(f"{label} has a SOPS value (ENC[...]) in its kind, name, namespace, or (a Flux object) anywhere. Flux would change it in the cluster after this check. Fix: do not encrypt it")
            continue
        meta = json.dumps([md.get("labels"), md.get("annotations")], default=str)
        if "${" in meta or "ENC[" in meta:
            problems.append(f"{label} has a ${{...}} variable or a SOPS value (ENC[...]) in its labels or annotations. Flux would change them after this check, maybe into an apply policy. Fix: write them out, and encrypt only data and stringData")
            continue
        bad = open_var(doc)
        if bad is not None:
            problems.append(f"{label} has, at {clean(bad, 80)}, a ${{ in a key, or a ${{ that is not one closed ${{NAME}}, ${{NAME:=default}} or ${{NAME:-default}} in the same value. Flux's substitution could take in the next fields and change them after this check. Fix: close each variable in the same value")
            continue
        for part in ("labels", "annotations"):
            ann = md.get(part) if isinstance(md.get(part), dict) else {}
            for ak in ("kustomize.toolkit.fluxcd.io/ssa", "kustomize.toolkit.fluxcd.io/reconcile", "kustomize.toolkit.fluxcd.io/prune"):
                if str(ann.get(ak, "")).lower() in ("ignore", "ifnotpresent", "disabled"):
                    problems.append(f"{label} has {ak}: {clean(ann.get(ak))} (in {part}), so Flux may keep an object of the cluster that this recipe did not check. Fix: remove it")
        group = str(doc.get("apiVersion", "")).split("/")[0]
        if "fluxcd" in group and group not in FLUX_GROUPS:
            problems.append(f"{label}: the API group {clean(group)} is not one this recipe knows (it may make sources or artifacts that change with no tap, like an ArtifactGenerator, or a Flux Operator object). Fix: manage it outside the repo")
            continue
        if group in FLUX_KINDS and kind not in FLUX_KINDS[group]:
            problems.append(f"{label}: the kind {clean(kind)} of {clean(group)} is not one this recipe knows, so it cannot check that it is pinned. Fix: manage it outside the repo, or ask for it in an issue")
            continue
        if kind == "ExternalArtifact":
            problems.append(f"{label}: an ExternalArtifact can change with no tap. Fix: use a pinned GitRepository or OCIRepository")
            continue
        # An object without a namespace is applied in the namespace of the
        # Kustomization; treat it as that one too.
        if flux and ((kind, ns, name) in gated or (kind, src[0], name) in gated and ns == ""):
            problems.append(f"{label} is a gated object of this recipe. It must not be in the repo: Flux would apply it and follow the branch with no tap. Fix: remove it from the repo; make it once by hand (README of the recipe)")
            continue
        if not flux:
            continue
        s = spec(doc)
        for what, sref, kinds in source_refs(kind, s):
            t_kind = str(sref.get("kind") or kinds[0])
            t_ns, t_name = str(sref.get("namespace") or ns), str(sref.get("name") or "")
            if t_kind == "GitRepository" and t_name == src[1] and t_ns in (src[0], ""):
                problems.append(f"{label}: its {what} is the gated GitRepository {src[1]}. It would apply a part of the commit that no rule of this recipe read. Fix: use only the Kustomizations of the settings with it")
            elif t_kind not in kinds[1:] and (t_kind, t_ns, t_name) not in names:
                problems.append(f"{label}: its {what} {clean(t_kind)} {clean(t_name)} is not in the repo, so this recipe cannot check that it is pinned. Fix: put the source in the repo, pinned")
        if group == "source.toolkit.fluxcd.io" and s.get("suspend", False) is not False:
            problems.append(f"{label} is suspended, or may be (spec.suspend is not false). Flux keeps its old artifact when its pin changes, so a Kustomization could apply content that is not the pinned one. Fix: remove spec.suspend")
        r = s.get("ref") if isinstance(s.get("ref"), dict) else {}
        if kind == "GitRepository" and not SHA.match(str(r.get("commit", ""))):
            problems.append(f"{label} follows {clean(r.get('branch') or r.get('tag') or r.get('semver') or r.get('name') or 'the default branch')}, not an exact commit (spec.ref.commit). Its content would change with no tap. Fix: pin spec.ref.commit, or move it out of the repo behind its own gate")
        elif kind == "OCIRepository" and not DIGEST.match(str(r.get("digest", ""))):
            problems.append(f"{label} has no spec.ref.digest (sha256:...). A tag or semver can change with no tap. Fix: pin spec.ref.digest")
        elif kind == "Bucket":
            problems.append(f"{label}: a Bucket source cannot be pinned. Fix: use an OCIRepository with a digest")
        elif kind == "HelmChart" and not EXACT_VERSION.match(str(s.get("version", ""))):
            problems.append(f"{label} has no exact chart version (spec.version {clean(s.get('version', ''))}). Fix: set one version, like 1.2.3")
        elif kind == "HelmRelease":
            chart = s.get("chart") if isinstance(s.get("chart"), dict) else {}
            cref = s.get("chartRef") if isinstance(s.get("chartRef"), dict) else {}
            if chart:
                cs = chart.get("spec") if isinstance(chart.get("spec"), dict) else {}
                if not EXACT_VERSION.match(str(cs.get("version", ""))):
                    problems.append(f"{label} has no exact chart version (spec.chart.spec.version {clean(cs.get('version', ''))}). No *, >, <, ^, ~, x or range. Fix: set one version, like 1.2.3")
            elif cref:
                target = (str(cref.get("kind", "")), str(cref.get("namespace") or ns), str(cref.get("name", "")))
                if target not in names:
                    problems.append(f"{label}: its chartRef {clean(target[0])} {clean(target[2])} is not in the repo, so this recipe cannot check that it is pinned. Fix: put the OCIRepository or HelmChart in the repo, pinned")
            else:
                problems.append(f"{label} names no chart")
    if problems:
        for p in problems:
            print(p, file=sys.stderr)
        raise Refused(f"{len(problems)} object(s) of the build are not allowed (above)")


def exact(node):
    """A YAML node as text that keeps how each scalar is written: plain or
    quoted. PyYAML reads 1e-05 and "1e-05" as the same string, but
    Kubernetes reads the first as a number."""
    if isinstance(node, yaml.ScalarNode):
        return ("plain:" if node.style is None else "quoted:") + node.value
    if isinstance(node, yaml.SequenceNode):
        return [exact(n) for n in node.value]
    return {json.dumps(exact(k), sort_keys=True): exact(v) for k, v in node.value}


def exact_docs(path):
    """objects(path), each with its exact text (in the same order)."""
    objs = objects(path)
    with open(path, "rb") as f:
        data = f.read(MAX_FILE + 1)
    nodes = [n for n in yaml.compose_all(data, Loader=yaml.SafeLoader) if not (isinstance(n, yaml.ScalarNode) and n.tag == "tag:yaml.org,2002:null")]
    if len(nodes) != len(objs):
        raise Refused(f"{path}: the documents cannot be compared")
    return [(o, json.dumps(exact(n), sort_keys=True)) for o, n in zip(objs, nodes)]


def canon(path):
    if not path or not os.path.exists(path):
        return None
    return sorted(t for _, t in exact_docs(path))


def cmd_same(a):
    old = canon(a.old)
    if old is not None and old == canon(a.built):
        print("flux: the build output of the commit is the same as of the applied commit.")
        sys.exit(3)


WARN_KINDS = {"ClusterRole", "ClusterRoleBinding", "CustomResourceDefinition"}


def walk_keys(o, found, path=()):
    if isinstance(o, dict):
        for k, v in o.items():
            if k == "hostPath":
                found.add("hostPath")
            if k == "privileged" and v is True:
                found.add("privileged: true")
            if k == "hostNetwork" and v is True:
                found.add("hostNetwork: true")
            walk_keys(v, found, path + (k,))
    elif isinstance(o, list):
        for v in o:
            walk_keys(v, found, path)


def url_text(url, short=False):
    """A url for the question. The host is what counts, so a user or a
    password before it only leaves a mark, and never pushes it out. A short
    one has the end of a long host."""
    m = re.match(r"([A-Za-z][A-Za-z0-9+.-]{0,15}://)([^/?#]*)(.*)", str(url), re.S)
    if not m:
        return cut(url, 80)
    _, at, name = m.group(2).rpartition("@")
    if short:
        name = one_line(name)
        return ("…" + name[-29:] if len(name) > 30 else name) + cut(m.group(3), 16)
    return m.group(1) + cut(name, 80) + cut(m.group(3), max(40, 100 - len(m.group(1) + name))) + (" (with a user)" if at else "")


def flux_detail(doc):
    """Where a Flux source or Kustomization points: the owner must judge it,
    as the content behind it is not checked here."""
    s = spec(doc)
    r = s.get("ref") if isinstance(s.get("ref"), dict) else {}
    parts = []
    if s.get("url"):
        parts.append("url " + url_text(s["url"]))
    for key, val in (("commit", r.get("commit")), ("digest", r.get("digest")),
                     ("tag", r.get("tag")), ("branch", r.get("branch")), ("chart", s.get("chart") if isinstance(s.get("chart"), str) else None),
                     ("version", s.get("version")), ("path", s.get("path"))):
        if val:
            parts.append(f"{key} {clean(val, 100)}")
    sref = s.get("sourceRef") if isinstance(s.get("sourceRef"), dict) else {}
    if sref:
        parts.append(f"source {clean(sref.get('kind'), 40)} {clean(sref.get('name'), 60)}")
    chart = s.get("chart") if isinstance(s.get("chart"), dict) else {}
    cs = chart.get("spec") if isinstance(chart.get("spec"), dict) else {}
    if cs:
        parts.append(f"chart {clean(cs.get('chart'), 60)} {clean(cs.get('version'), 40)}")
    return ": " + ", ".join(parts) if parts else ""


def cmd_summary(a):
    def group(doc):
        return str(doc.get("apiVersion", "")).split("/")[0] if "/" in str(doc.get("apiVersion", "")) else ""
    new_x = {(k, ns, n, group(doc)): (doc, t) for (k, ns, n, doc), t in exact_docs(a.built)}
    old_x = {(k, ns, n, group(doc)): (doc, t) for (k, ns, n, doc), t in exact_docs(a.old)} if a.old and os.path.exists(a.old) else {}
    new = {k: v[0] for k, v in new_x.items()}
    old = {k: v[0] for k, v in old_x.items()}
    def label(key):
        k, ns, n, _ = key
        return clean(f"{k} {ns}/{n}" if ns else f"{k} {n}", 120)
    added = sorted(set(new) - set(old))
    removed = sorted(set(old) - set(new))
    changed = sorted(k for k in set(new) & set(old) if new_x[k][1] != old_x[k][1])
    warns = []

    def warn(rank, key, text, kind, detail="", url=None):
        # In a joined line only the first part of the detail (the url) fits. It
        # comes first there: a long name must not hide the host.
        first = "url " + url_text(url, short=True) if url else detail.split(", ")[0].lstrip(": ")
        warns.append((rank, label(key) + text + detail, kind, (first + " of " if first else "") + label(key)))
    for key in added + changed:
        doc = new[key]
        what = "new" if key in added else "changed"
        if key[0] in WARN_KINDS:
            # A role gives rights on the cluster; a definition only a type.
            # So definitions are joined before the Flux objects.
            warn(HOST_DIR if key[0] == "CustomResourceDefinition" else ROOT, key, f" ({what})", f"{key[0]} ({what})")
        if key[0] == "Secret" and key in changed:
            warn(OTHER_DIR, key, " changed (its values are not shown)", "changed Secrets (their values are not shown)")
        if FLUX in str(doc.get("apiVersion", "")):
            warn(STRONG, key, f" is a Flux object ({what})", f"Flux objects ({what})", flux_detail(doc), spec(doc).get("url"))
        found = set()
        walk_keys(doc, found)
        for f in sorted(found):
            warn(ROOT, key, f" uses {f}", f"objects with {f}")
    for key in removed:
        if key[0] == "Namespace":
            warn(ROOT, key, " is removed (with prune, Flux deletes all in it)", "removed Namespaces (with prune, Flux deletes all in them)")
        elif FLUX in str(old[key].get("apiVersion", "")):
            warn(HOST_DIR, key, " is a Flux object (removed)", "Flux objects (removed)")
        elif key[0] == "CustomResourceDefinition":
            warn(ROOT, key, " is removed", "removed CustomResourceDefinitions (the cluster deletes all objects of their kind)")
        elif key[0] in WARN_KINDS:
            warn(OTHER_DIR, key, " is removed", f"removed {key[0]}s")
    for w in warn_lines(warns):
        print(w)
    if not (added or removed or changed):
        print("No object changes.")
    for name, keys in (("New", added), ("Removed", removed), ("Changed", changed)):
        if keys:
            print(f"{name} ({len(keys)}):")
            for k in keys[:100]:
                print("  " + label(k))
            if len(keys) > 100:
                print(f"  ... and {len(keys) - 100} more")
    print("Flux applies this in the cluster with its own variable substitution and decryption (postBuild, SOPS), so the cluster sees more than this list.")


def get_json(path, limit=MAX_FILE):
    with open(path, "rb") as f:
        b = f.read(limit + 1)
    if len(b) > limit:
        raise Refused(f"{path} is larger than {limit} bytes")
    try:
        d = json.loads(b)
    except ValueError:
        raise Refused(f"{path} is not JSON")
    if not isinstance(d, dict):
        raise Refused(f"{path} is not a JSON object")
    return d


def at_sha(rev, sha):
    """Flux writes a revision as BRANCH@sha1:SHA, sha1:SHA, or (older)
    BRANCH/SHA. Only the full SHA at the end counts."""
    rev = str(rev or "")
    return rev == sha or rev.endswith(":" + sha) or rev.endswith("/" + sha)


def ready(obj):
    for c in (obj.get("status") or {}).get("conditions") or []:
        if isinstance(c, dict) and c.get("type") == "Ready":
            return c
    return None


def cmd_health(a):
    if not SHA.match(a.sha):
        raise Refused("the SHA is not a full SHA")
    waiting = []
    src = get_json(a.source)
    rev = (src.get("status") or {}).get("artifact", {}).get("revision") if isinstance((src.get("status") or {}).get("artifact"), dict) else None
    name = clean((src.get("metadata") or {}).get("name"))
    sc = ready(src)
    if not at_sha(rev, a.sha):
        waiting.append(f"GitRepository {name}: the artifact is at {clean(rev or 'nothing yet')}, not at the commit")
    elif not sc or sc.get("status") != "True":
        waiting.append(f"GitRepository {name}: not Ready: {clean(sc.get('reason') if sc else 'no Ready condition')}: {clean(sc.get('message') if sc else '')}")
    for path in a.kustomization or []:
        k = get_json(path)
        md, st = k.get("metadata") or {}, k.get("status") or {}
        kn = clean(md.get("name"))
        c = ready(k)
        if st.get("observedGeneration") != md.get("generation"):
            waiting.append(f"Kustomization {kn}: generation {clean(md.get('generation'))} is not observed yet ({clean(st.get('observedGeneration'))})")
        elif not at_sha(st.get("lastAppliedRevision"), a.sha):
            msg = f": {clean(c.get('message'))}" if c and c.get("status") == "False" else ""
            waiting.append(f"Kustomization {kn}: the last applied revision is {clean(st.get('lastAppliedRevision') or 'nothing yet')}, not the commit{msg}")
        elif not c or c.get("status") != "True":
            waiting.append(f"Kustomization {kn}: not Ready: {clean(c.get('reason') if c else 'no Ready condition')}: {clean(c.get('message') if c else '')}")
    if waiting:
        for w in waiting:
            print(w)
        sys.exit(10)
    print("flux: the source and every Kustomization are Ready at the commit.")


def repo_key(url):
    """A git URL as a lower case path with no scheme, user, host or .git:
    two forms of one repo give the same key. Shorter keys match more (fail
    closed)."""
    u = urllib.parse.unquote(str(url or "")).strip().lower()
    if "://" in u:
        u = u.split("://", 1)[1]
        u = u.split("/", 1)[1] if "/" in u else ""
    elif ":" in u:
        u = u.split(":", 1)[1]
    u = u.strip("/")
    if u.endswith(".git"):
        u = u[:-4]
    return u.strip("/")


def cmd_source(a):
    """The gated GitRepository, read from the cluster by root: no
    spec.ignore, which could leave files out of what Flux applies."""
    g = get_json(a.file)
    if a.built:
        # Another GitRepository of the build on this repo could pin a
        # commit that the owner never saw (also of another branch).
        keys = {repo_key(spec(g).get("url"))}
        if a.instance:
            import tomllib
            with open(a.instance, "rb") as f:
                repo = tomllib.load(f).get("repo")
            keys.add(repo_key(repo.get("url") if isinstance(repo, dict) else ""))
        keys.discard("")
        for kind, ns, name, doc in objects(a.built):
            if kind == "GitRepository" and str(doc.get("apiVersion", "")).startswith("source.toolkit.fluxcd.io/") and repo_key(spec(doc).get("url")) in keys:
                raise Refused(f"the build has the GitRepository {clean(ns)}/{clean(name)} on this same repo. It would apply a commit that the owner did not approve. Fix: use only the gated source for this repo")
    r = spec(g).get("ref") if isinstance(spec(g).get("ref"), dict) else {}
    if not SHA.match(str(r.get("commit", ""))):
        raise Refused(f"the GitRepository {clean((g.get('metadata') or {}).get('name'))} has no full spec.ref.commit, so Flux follows the branch with no tap. Fix: set spec.ref.commit to the commit that runs now (README.md of the recipe, \"Setup\")")
    if spec(g).get("ignore"):
        raise Refused(f"the GitRepository {clean((g.get('metadata') or {}).get('name'))} has spec.ignore, so Flux could apply other objects than the rules of check read. Fix: remove spec.ignore")
    for key, why in (("sparseCheckout", "keeps only some folders, so Flux could build another kustomization than check did"),
                     ("suspend", "keeps the old artifact, so the pin would not take effect")):
        if spec(g).get(key):
            raise Refused(f"the GitRepository {clean((g.get('metadata') or {}).get('name'))} has spec.{key}, which {why}. Fix: remove spec.{key}")
    if spec(g).get("include"):
        raise Refused(f"the GitRepository {clean((g.get('metadata') or {}).get('name'))} has spec.include, which adds files that the rules of check did not read. Fix: remove spec.include")


def cmd_others(a):
    """Every Kustomization and HelmChart of the cluster, read from the
    cluster by root: only the Kustomizations of the settings may read the
    gated source, else Flux applies a folder or a chart that no rule
    read. (A HelmRelease with a chart from a GitRepository reads it
    through a HelmChart.)"""
    src = ref(a.source)
    want = {ref(k) for k in a.kustomization or []}
    for path in a.file:
        items = get_json(path, MAX_LIST).get("items")
        if not isinstance(items, list):
            raise Refused(f"{path} has no list of objects")
        for k in items:
            if not isinstance(k, dict):
                raise Refused(f"{path} holds an item that is not an object")
            md = k.get("metadata") if isinstance(k.get("metadata"), dict) else {}
            kind, ns, name = str(k.get("kind") or ""), str(md.get("namespace") or ""), str(md.get("name") or "")
            if not ns or kind not in ("Kustomization", "HelmChart"):
                raise Refused(f"{path} holds an object with no namespace, or of the kind {clean(kind)}")
            sref = spec(k).get("sourceRef") if isinstance(spec(k).get("sourceRef"), dict) else {}
            # A HelmChart's sourceRef has no namespace: its own one.
            on_gated = str(sref.get("kind") or "") == "GitRepository" and str(sref.get("name") or "") == src[1] and str(sref.get("namespace") or ns) == src[0]
            if on_gated and (kind != "Kustomization" or (ns, name) not in want):
                raise Refused(f"the {kind} {clean(ns)}/{clean(name)} reads the gated GitRepository {src[1]}, but it is not a Kustomization of the settings, so no rule reads what it applies. Fix: add a Kustomization to kustomizations (with the same path), or point it to another source")


def cmd_gated(a):
    """A gated Kustomization, read from the cluster by root: it must build
    the path of the settings from the gated source, and no other folder,
    else the rules of check read the wrong folder."""
    src = ref(a.source)
    k = get_json(a.file)
    s = spec(k)
    name = clean((k.get("metadata") or {}).get("name"))
    sref = s.get("sourceRef") if isinstance(s.get("sourceRef"), dict) else {}
    if str(sref.get("kind") or "") != "GitRepository" or str(sref.get("name") or "") != src[1] or str(sref.get("namespace") or src[0]) != src[0]:
        raise Refused(f"the Kustomization {name} does not use the GitRepository {src[0]}/{src[1]} as its spec.sourceRef. Fix: set it, or remove the Kustomization from kustomizations in the settings")
    want = os.path.normpath(a.path or ".")
    got = os.path.normpath(str(s.get("path") or ".").lstrip("/") or ".")
    if got != want:
        raise Refused(f"the Kustomization {name} builds {clean(s.get('path') or './')}, but path in the settings is {clean(a.path)}. The rules of check would read another folder. Fix: use one instance of the recipe for each path")
    if s.get("suspend", False) is not False:
        raise Refused(f"the Kustomization {name} is suspended (spec.suspend). The pin would move and the other Kustomizations apply, but this one not. Fix: resume it, or remove it from kustomizations in the settings")
    for key in ("namePrefix", "nameSuffix"):
        if s.get(key):
            raise Refused(f"the Kustomization {name} has spec.{key}. Flux would rename the objects of the repo after this check, maybe onto the gated ones. Fix: put the prefix in the kustomization.yaml of the repo")
    pb = s.get("postBuild") if isinstance(s.get("postBuild"), dict) else {}
    if a.built:
        kns = str((k.get("metadata") or {}).get("namespace") or src[0])
        built = {(kd, n) for kd, ns, n, _ in objects(a.built) if ns in (kns, "")}
        for f in pb.get("substituteFrom") or []:
            if isinstance(f, dict) and (str(f.get("kind", "")), str(f.get("name", ""))) in built:
                raise Refused(f"the Kustomization {name} takes postBuild variables from {clean(f.get('kind'))} {clean(f.get('name'))}, which the repo makes. A commit could then change the structure of any object after this check. Fix: keep that object out of the repo")
    if s.get("components"):
        raise Refused(f"the Kustomization {name} has spec.components, which add objects that the rules of check did not read. Fix: put the components in the kustomization.yaml of the repo")
    for key in ("patches", "targetNamespace", "ignore", "commonMetadata", "images"):
        if s.get(key):
            raise Refused(f"the Kustomization {name} has spec.{key}. Flux would change the objects of the repo after this check (a pin, a name or a namespace). Fix: put it in the kustomization.yaml of the repo")


def cmd_instance(a):
    """The instance config of pullgate, read by root: Flux builds path from
    the top of the repo, so the tree must be the whole repo (no dir)."""
    try:
        import tomllib
    except ImportError:
        raise Refused("python3 has no tomllib (Python 3.11 or later is needed). Fix: set python3 in the settings to a newer python3")
    try:
        with open(a.file, "rb") as f:
            c = tomllib.load(f)
    except OSError as e:
        raise Refused(f"{a.file} cannot be read: {clean(e)}. Fix: set instance_config in the settings to the instance config of pullgate")
    except tomllib.TOMLDecodeError as e:
        raise Refused(f"{a.file} is not valid TOML: {clean(e)}")
    repo = c.get("repo") if isinstance(c.get("repo"), dict) else {}
    if repo.get("dir"):
        raise Refused(f"{a.file} sets [repo] dir = {clean(repo.get('dir'))}. Flux builds path from the top of the repo, so the rules of check would read another folder. Fix: remove dir, and set path in the settings of the recipe instead")


def main():
    p = argparse.ArgumentParser()
    sub = p.add_subparsers(dest="cmd", required=True)
    r = sub.add_parser("rules")
    r.add_argument("--tree", required=True)
    r.add_argument("--path", required=True)
    o = sub.add_parser("objects")
    o.add_argument("--built", required=True)
    o.add_argument("--source", required=True)
    o.add_argument("--kustomization", action="append")
    s = sub.add_parser("same")
    s.add_argument("--built", required=True)
    s.add_argument("--old", default="")
    m = sub.add_parser("summary")
    m.add_argument("--built", required=True)
    m.add_argument("--old", default="")
    h = sub.add_parser("health")
    h.add_argument("--sha", required=True)
    h.add_argument("--source", required=True)
    h.add_argument("--kustomization", action="append")
    gs = sub.add_parser("source")
    gs.add_argument("--file", required=True)
    gs.add_argument("--built", default="")
    gs.add_argument("--instance", default="")
    g = sub.add_parser("gated")
    g.add_argument("--file", required=True)
    g.add_argument("--source", required=True)
    g.add_argument("--path", required=True)
    g.add_argument("--built", default="")
    ot = sub.add_parser("others")
    ot.add_argument("--file", action="append", required=True)
    ot.add_argument("--source", required=True)
    ot.add_argument("--kustomization", action="append")
    i = sub.add_parser("instance")
    i.add_argument("--file", required=True)
    a = p.parse_args()
    try:
        {"rules": cmd_rules, "objects": cmd_objects, "same": cmd_same, "summary": cmd_summary, "health": cmd_health, "gated": cmd_gated, "source": cmd_source, "instance": cmd_instance, "others": cmd_others}[a.cmd](a)
    except Refused as e:
        print(f"flux: {e}.", file=sys.stderr)
        sys.exit(1)
    except (OSError, RecursionError, TypeError, ValueError) as e:
        print(f"flux: {clean(e)}. Fix: check the files of the commit.", file=sys.stderr)
        sys.exit(1)


if __name__ == "__main__":
    main()
