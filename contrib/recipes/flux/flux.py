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
"""

import argparse
import json
import os
import re
import sys

import yaml

MAX_FILE = 4 << 20
MAX_FILES = 2000
MAX_DOCS = 20000
KUSTOMIZATION_NAMES = ("kustomization.yaml", "kustomization.yml", "Kustomization")

# The keys of a kustomization.yaml that name files or folders.
LIST_PATH_KEYS = ("resources", "components", "bases", "crds", "configurations", "patchesStrategicMerge")
PLUGIN_KEYS = ("generators", "transformers", "validators")
REFUSED_KEYS = {
    "helmCharts": "needs Helm, which this recipe never enables (pin the chart in a HelmRelease instead)",
    "helmChartInflationGenerator": "needs Helm, which this recipe never enables",
    "helmGlobals": "needs Helm, which this recipe never enables",
    "openapi": "can load a schema from a URL",
}

FLUX = "toolkit.fluxcd.io/"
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
    try:
        docs = list(yaml.safe_load_all(data))
    except yaml.YAMLError as e:
        raise Refused(f"{path} is not valid YAML: {clean(e)}")
    if len(docs) > MAX_DOCS:
        raise Refused(f"{path} has more than {MAX_DOCS} documents")
    return docs


def is_url(s):
    return "://" in s or s.startswith(("git@", "github.com/", "gitlab.com/", "bitbucket.org/")) or "?ref=" in s or "//" in s.lstrip("./")


class Walker:
    def __init__(self, tree):
        self.tree = os.path.realpath(tree)
        self.seen = set()

    def inside(self, base, rel, what):
        if not isinstance(rel, str) or rel == "":
            raise Refused(f"{what}: an entry is not a path")
        if is_url(rel):
            raise Refused(f"{what}: {clean(rel)} is a URL (a remote base). Only files of the commit are allowed. Fix: copy it into the repo")
        if rel.startswith("/"):
            raise Refused(f"{what}: {clean(rel)} is an absolute path. Fix: use a path inside the repo")
        full = os.path.realpath(os.path.join(base, rel))
        if full != self.tree and not full.startswith(self.tree + os.sep):
            raise Refused(f"{what}: {clean(rel)} is outside the tree (also through a symlink). Fix: use a path inside the repo")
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
        k = docs[0]
        for key, why in REFUSED_KEYS.items():
            if key in k:
                raise Refused(f"{name}: {key} is not allowed: it {why}")
        for key in PLUGIN_KEYS:
            for e in self.items(k, key, name):
                self.plugin(d, e, f"{name} {key}")
        for key in LIST_PATH_KEYS:
            for e in self.items(k, key, name):
                full = self.inside(d, e, f"{name} {key}")
                if key in ("resources", "components", "bases") and os.path.isdir(full):
                    self.folder(full, os.path.relpath(full, self.tree))
        for p in k.get("patches") or []:
            if isinstance(p, dict) and "path" in p:
                self.inside(d, p["path"], f"{name} patches")
        for gen in ("configMapGenerator", "secretGenerator"):
            for g in k.get(gen) or []:
                if not isinstance(g, dict):
                    continue
                for key in ("files", "envs"):
                    for f in g.get(key) or []:
                        f = str(f).split("=", 1)[-1] if "=" in str(f) else f
                        self.inside(d, f, f"{name} {gen} {key}")
                if "env" in g:
                    self.inside(d, g["env"], f"{name} {gen} env")
        rep = k.get("replacements") or []
        for r in rep:
            if isinstance(r, dict) and "path" in r:
                self.inside(d, r["path"], f"{name} replacements")

    def items(self, k, key, name):
        v = k.get(key)
        if v is None:
            return []
        if not isinstance(v, list):
            raise Refused(f"{name}: {key} is not a list")
        return v

    def plugin(self, d, e, what):
        """A generator, transformer or validator: only kustomize's builtin
        ones, never a plugin (an exec or a container function)."""
        if isinstance(e, str) and "\n" not in e:
            full = self.inside(d, e, what)
            if os.path.isdir(full):
                self.folder(full, os.path.relpath(full, self.tree))
                return
            docs = load_all(full)
        else:
            docs = list(yaml.safe_load_all(e)) if isinstance(e, str) else [e]
        for doc in docs:
            if not isinstance(doc, dict):
                raise Refused(f"{what}: an entry is not a YAML mapping")
            ann = ((doc.get("metadata") or {}).get("annotations") or {})
            if doc.get("apiVersion") != "builtin" or any("function" in str(a) for a in ann):
                raise Refused(f"{what}: {clean(doc.get('kind'))} is a plugin (apiVersion {clean(doc.get('apiVersion'))}). Only kustomize's builtin ones (apiVersion: builtin) are allowed")


def cmd_rules(a):
    tree = os.path.realpath(a.tree)
    w = Walker(tree)
    start = w.inside(tree, a.path, "path in the settings") if a.path not in ("", ".") else tree
    if not os.path.isdir(start):
        raise Refused(f"the path {clean(a.path)} of the settings is not a folder of the commit")
    w.folder(start, "" if start == tree else os.path.relpath(start, tree))


def objects(path):
    out = []
    for doc in load_all(path):
        if doc is None:
            continue
        if not isinstance(doc, dict):
            raise Refused("the build output holds a document that is not an object")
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


def cmd_objects(a):
    src = ref(a.source)
    gated = {("GitRepository",) + src}
    for k in a.kustomization or []:
        gated.add(("Kustomization",) + ref(k))
    objs = objects(a.built)
    names = {(k, ns, n) for k, ns, n, _ in objs}
    problems = []
    for kind, ns, name, doc in objs:
        flux = str(doc.get("apiVersion", "")).find(FLUX) >= 0
        label = f"{kind} {ns}/{name}" if ns else f"{kind} {name}"
        # An object without a namespace is applied in the namespace of the
        # Kustomization; treat it as that one too.
        if flux and ((kind, ns, name) in gated or (kind, src[0], name) in gated and ns == ""):
            problems.append(f"{label} is a gated object of this recipe. It must not be in the repo: Flux would apply it and follow the branch with no tap. Fix: remove it from the repo; make it once by hand (README of the recipe)")
            continue
        if not flux:
            continue
        s = spec(doc)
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
                if target not in names and (target[0], "", target[2]) not in names:
                    problems.append(f"{label}: its chartRef {clean(target[0])} {clean(target[2])} is not in the repo, so this recipe cannot check that it is pinned. Fix: put the OCIRepository or HelmChart in the repo, pinned")
            else:
                problems.append(f"{label} names no chart")
    if problems:
        for p in problems:
            print(p, file=sys.stderr)
        raise Refused(f"{len(problems)} object(s) of the build are not allowed (above)")


def canon(path):
    if not path or not os.path.exists(path):
        return None
    return sorted(json.dumps(doc, sort_keys=True, default=str) for _, _, _, doc in objects(path))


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


def cmd_summary(a):
    new = {(k, ns, n): doc for k, ns, n, doc in objects(a.built)}
    old = {(k, ns, n): doc for k, ns, n, doc in objects(a.old)} if a.old and os.path.exists(a.old) else {}
    def label(key):
        k, ns, n = key
        return clean(f"{k} {ns}/{n}" if ns else f"{k} {n}", 120)
    added = sorted(set(new) - set(old))
    removed = sorted(set(old) - set(new))
    changed = sorted(k for k in set(new) & set(old) if json.dumps(new[k], sort_keys=True, default=str) != json.dumps(old[k], sort_keys=True, default=str))
    warns = []
    for key in added + changed:
        doc = new[key]
        if key[0] in WARN_KINDS:
            warns.append(f"{label(key)} ({'new' if key in added else 'changed'})")
        if key[0] == "Secret" and key in changed:
            warns.append(f"{label(key)} changed (its values are not shown)")
        if FLUX in str(doc.get("apiVersion", "")):
            warns.append(f"{label(key)} is a Flux object ({'new' if key in added else 'changed'})")
        found = set()
        walk_keys(doc, found)
        for f in sorted(found):
            warns.append(f"{label(key)} uses {f}")
    for key in removed:
        if key[0] == "Namespace":
            warns.append(f"{label(key)} is removed (with prune, Flux deletes all in it)")
        elif key[0] in WARN_KINDS:
            warns.append(f"{label(key)} is removed")
    for w in warns:
        print("WARN: " + w)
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


def get_json(path):
    with open(path, "rb") as f:
        b = f.read(MAX_FILE)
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
    if not at_sha(rev, a.sha):
        waiting.append(f"GitRepository {name}: the artifact is at {clean(rev or 'nothing yet')}, not at the commit")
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
    a = p.parse_args()
    try:
        {"rules": cmd_rules, "objects": cmd_objects, "same": cmd_same, "summary": cmd_summary, "health": cmd_health}[a.cmd](a)
    except Refused as e:
        print(f"flux: {e}.", file=sys.stderr)
        sys.exit(1)
    except (OSError, RecursionError) as e:
        print(f"flux: {clean(e)}. Fix: check the files of the commit.", file=sys.stderr)
        sys.exit(1)


if __name__ == "__main__":
    main()
