"""The data side of the compose recipe of pullgate.

It reads compose files as data only (PyYAML safe_load), and never runs a
compose tool. The shell scripts of the recipe call it; README.md of the
recipe says what each rule is for. Run it with python3 -I.

  compose.py rules    --tree T --file F... [--require-healthcheck]
  compose.py relevant --tree T --file F... --changed LIST   (exit 3: no)
  compose.py images   --tree T --file F...
  compose.py summary  --old T --tree T --file F...
  compose.py report   --old T --tree T --file F...
  compose.py health   --tree T --file F... --inspect JSON --baseline FILE
  compose.py owned    --inspect JSON --dir DIR
"""

import argparse
import json
import os
import re
import stat
import sys

import yaml

MAX_FILE = 1 << 20
MAX_NODES = 200000

TOP_KEYS = {"version", "name", "services", "networks", "volumes", "secrets", "configs", "include"}

# Keys that are refused: they run a program on the host, or bring in content
# that is not pinned by digest.
REFUSED_KEYS = {"provider": "runs a program on the host", "models": "pulls models that are not pinned by digest"}

# The only service keys whose values may use "$": compose fills them in at
# apply time from .env, and none of them names a host path, a mode or an image.
DOLLAR_KEYS = {"environment", "labels", "annotations", "command", "entrypoint", "healthcheck", "ports"}

SERVICE_KEYS = {
    "annotations", "attach", "blkio_config", "build", "cap_add", "cap_drop", "cgroup", "cgroup_parent",
    "command", "configs", "container_name", "cpu_count", "cpu_percent", "cpu_period", "cpu_quota",
    "cpu_rt_period", "cpu_rt_runtime", "cpu_shares", "cpus", "cpuset", "credential_spec", "depends_on",
    "deploy", "develop", "device_cgroup_rules", "devices", "dns", "dns_opt", "dns_search", "domainname",
    "driver_opts", "entrypoint", "env_file", "environment", "expose", "extends", "external_links",
    "extra_hosts", "gpus", "group_add", "healthcheck", "hostname", "image", "init", "ipc", "isolation",
    "labels", "label_file", "links", "logging", "mac_address", "mem_limit", "mem_reservation",
    "mem_swappiness", "memswap_limit", "network_mode", "networks", "oom_kill_disable",
    "oom_score_adj", "pid", "pids_limit", "platform", "ports", "post_start", "pre_stop", "privileged",
    "profiles", "pull_policy", "read_only", "restart", "runtime", "scale", "secrets",
    "security_opt", "shm_size", "stdin_open", "stop_grace_period", "stop_signal", "storage_opt",
    "sysctls", "tmpfs", "tty", "ulimits", "use_api_socket", "user", "userns_mode", "uts", "volumes",
    "volumes_from", "working_dir",
}

FILE_ENTRY_KEYS = {"file", "environment", "content", "external", "name", "labels", "driver", "driver_opts",
                   "template_driver"}

SERVICE_NAME = re.compile(r"^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$")
IMAGE = re.compile(r"^([a-zA-Z0-9][a-zA-Z0-9._/:-]{0,254})@sha256:([0-9a-f]{64})$")
ENV_LINE = re.compile(r"^(?:export )?([A-Za-z_][A-Za-z0-9_]*)=")



class Refuse(Exception):
    """A rule of the recipe refuses the commit."""


class Loader(yaml.SafeLoader):
    """safe_load that refuses a key twice, as compose does."""


def _mapping(loader, node, deep=False):
    # Only the keys of the mapping itself: a key that overrides a key of a
    # merge (<<: *base) is fine, as in compose.
    seen = set()
    for k, _ in node.value:
        if k.tag == "tag:yaml.org,2002:merge":
            continue
        key = loader.construct_object(k, deep=deep)
        if not isinstance(key, (str, int, float, bool)) or key is None:
            raise Refuse("line %d: a key that is not a plain value" % (k.start_mark.line + 1))
        if key in seen:
            raise Refuse("line %d: the key %r is set twice" % (k.start_mark.line + 1, key))
        seen.add(key)
    loader.flatten_mapping(node)
    return yaml.SafeLoader.construct_mapping(loader, node, deep=deep)


Loader.add_constructor(yaml.resolver.BaseResolver.DEFAULT_MAPPING_TAG, _mapping)


def count_nodes(v, n=0):
    """Counts the values, so an alias bomb fails before anything walks it."""
    stack = [v]
    while stack:
        x = stack.pop()
        n += 1
        if n > MAX_NODES:
            raise Refuse("the file has more than %d values" % MAX_NODES)
        if isinstance(x, dict):
            stack.extend(x.values())
        elif isinstance(x, list):
            stack.extend(x)
    return n


def in_tree(tree, rel, what):
    """Checks that rel is a path in the tree that a compose tool may read:
    relative, no "..", no "$", and no symlink on the way. Returns the path."""
    if not isinstance(rel, str) or rel == "":
        raise Refuse("%s must be a path in the repo" % what)
    if "$" in rel:
        raise Refuse("%s %r holds \"$\"; paths may not use variables, so the files in the question are the files that run" % (what, rel))
    if rel.startswith("/") or rel.startswith("~"):
        raise Refuse("%s %r is outside the repo; it must be a relative path in the repo" % (what, rel))
    parts = [p for p in rel.split("/") if p not in ("", ".")]
    if ".." in parts:
        raise Refuse("%s %r holds \"..\"; it must stay in the repo" % (what, rel))
    p = tree
    for part in parts:
        p = os.path.join(p, part)
        try:
            st = os.lstat(p)
        except FileNotFoundError:
            return p
        if stat.S_ISLNK(st.st_mode):
            raise Refuse("%s %r is a symlink in the repo (%s); it must be a plain file in the repo" % (what, rel, os.path.relpath(p, tree)))
    return p


def load(tree, rel):
    path = in_tree(tree, rel, "the compose file")
    try:
        st = os.lstat(path)
    except FileNotFoundError:
        raise Refuse("the compose file %s is not in the commit. Fix: add it, or set files in the settings" % rel)
    if not stat.S_ISREG(st.st_mode):
        raise Refuse("the compose file %s is not a regular file" % rel)
    if st.st_size > MAX_FILE:
        raise Refuse("the compose file %s is larger than 1 MiB" % rel)
    with open(path, "rb") as f:
        text = f.read(MAX_FILE + 1)
    try:
        doc = yaml.load(text, Loader=Loader)  # noqa: S506 - a SafeLoader
    except Refuse as e:
        raise Refuse("%s: %s" % (rel, e))
    except yaml.YAMLError as e:
        mark = getattr(e, "problem_mark", None)
        where = " line %d" % (mark.line + 1) if mark else ""
        raise Refuse("%s%s is not valid YAML, or uses a tag (like !reset) that this recipe does not read" % (rel, where))
    if doc is None:
        doc = {}
    if not isinstance(doc, dict):
        raise Refuse("%s: the top must be a mapping" % rel)
    count_nodes(doc)
    return doc


def load_old(tree, rel):
    """A file of the old tree: one that is missing or bad there counts as
    empty, so a new file in the settings does not break the summary."""
    try:
        return load(tree, rel)
    except Refuse:
        return {}


def merged(tree, files, old=False):
    """The services of all files, a later file over an earlier one, key by
    key. Good enough for the names and keys of the summary."""
    services = {}
    for rel in files:
        doc = load_old(tree, rel) if old else load(tree, rel)
        for name, svc in (doc.get("services") or {}).items():
            if isinstance(svc, dict):
                services.setdefault(name, {}).update(svc)
    return services


def image_of(services, name, seen=None):
    seen = seen or set()
    if name in seen:
        raise Refuse("service %s: extends makes a loop" % name)
    seen.add(name)
    svc = services.get(name) or {}
    if "image" in svc:
        return svc["image"]
    ext = svc.get("extends")
    base = ext if isinstance(ext, str) else (ext or {}).get("service") if isinstance(ext, dict) else None
    if base:
        return image_of(services, base, seen)
    return None


def volume_source(v):
    """The host side of a bind mount, or None for a named volume."""
    if isinstance(v, str):
        src = v.split(":", 1)[0] if ":" in v else None
        if src is None:
            return None
        return src if src[:1] in ("/", ".", "~", "$") else None
    if isinstance(v, dict) and v.get("type") == "bind":
        return v.get("source")
    return None


def has_dollar(v):
    stack = [v]
    while stack:
        x = stack.pop()
        if isinstance(x, str) and "$" in x:
            return True
        if isinstance(x, dict):
            stack.extend(x.keys())
            stack.extend(x.values())
        elif isinstance(x, list):
            stack.extend(x)
    return False


def check_paths(tree, where, value, what):
    items = value if isinstance(value, list) else [value]
    for item in items:
        if isinstance(item, dict):
            item = item.get("path")
        in_tree(tree, item, "%s: %s" % (where, what))


def rules(tree, files, require_healthcheck=False):
    """Every rule of check. It raises Refuse with the reason."""
    if not files:
        raise Refuse("no compose file; set files in the settings")
    all_services = {}
    for rel in files:
        doc = load(tree, rel)
        for k in doc:
            if not isinstance(k, str) or not (k in TOP_KEYS or k.startswith("x-")):
                raise Refuse("%s: the top key %r is not a key of the compose file format" % (rel, k))
        if "include" in doc:
            raise Refuse("%s: include is not allowed; the files in the question must be the whole project" % rel)
        for k in doc:
            if str(k).startswith("x-podman"):
                raise Refuse("%s: %s is not allowed; podman-compose reads it to change how a service runs" % (rel, k))
        for top in ("volumes", "networks", "secrets", "configs"):
            if doc.get(top) is not None and not isinstance(doc.get(top), dict):
                raise Refuse("%s: %s must be a mapping" % (rel, top))
            if has_dollar(doc.get(top)):
                raise Refuse("%s: %s uses \"$\"; only the values of environment, labels, annotations, command, entrypoint, healthcheck and ports may use variables" % (rel, top))
        for top in ("secrets", "configs"):
            entries = doc.get(top) or {}
            if not isinstance(entries, dict):
                raise Refuse("%s: %s must be a mapping" % (rel, top))
            for n, e in entries.items():
                if not isinstance(e, dict):
                    raise Refuse("%s: %s.%s must be a mapping" % (rel, top, n))
                for k in e:
                    if not (k in FILE_ENTRY_KEYS or str(k).startswith("x-")):
                        raise Refuse("%s: %s.%s: the key %r is not a key of the compose file format" % (rel, top, n, k))
                if "file" in e:
                    in_tree(tree, e["file"], "%s: %s.%s.file" % (rel, top, n))
        services = doc.get("services") or {}
        if not isinstance(services, dict):
            raise Refuse("%s: services must be a mapping" % rel)
        for name, svc in services.items():
            if not isinstance(name, str) or not SERVICE_NAME.match(name):
                raise Refuse("%s: the service name %r is not a plain name ([a-zA-Z0-9_.-])" % (rel, name))
            if not isinstance(svc, dict):
                raise Refuse("%s: service %s must be a mapping" % (rel, name))
            where = "%s: service %s" % (rel, name)
            for k in svc:
                if isinstance(k, str) and k in REFUSED_KEYS:
                    raise Refuse("%s has %s:, which %s" % (where, k, REFUSED_KEYS[k]))
                if not isinstance(k, str) or not (k in SERVICE_KEYS or k.startswith("x-")):
                    raise Refuse("%s: the key %r is not a key of the compose file format" % (where, k))
                if k.startswith("x-podman"):
                    raise Refuse("%s: %s is not allowed; podman-compose reads it to change how a service runs" % (where, k))
                if k not in DOLLAR_KEYS and not k.startswith("x-") and has_dollar(svc[k]):
                    raise Refuse("%s: %s uses \"$\"; only the values of environment, labels, annotations, command, entrypoint, healthcheck and ports may use variables, so the question shows what runs" % (where, k))
            if "build" in svc:
                raise Refuse("%s has build:; this recipe never builds on the host. Fix: build in CI and pin the image by digest" % where)
            if svc.get("pull_policy") == "build":
                raise Refuse("%s has pull_policy: build; this recipe never builds on the host" % where)
            ext = svc.get("extends")
            if ext is not None:
                if isinstance(ext, dict):
                    if "file" in ext:
                        raise Refuse("%s uses extends with file:; the files in the question must be the whole project" % where)
                    if set(ext) - {"service"}:
                        raise Refuse("%s: extends may hold only service" % where)
                elif not isinstance(ext, str):
                    raise Refuse("%s: extends must name a service" % where)
            if "env_file" in svc:
                check_paths(tree, where, svc["env_file"], "env_file")
            if "label_file" in svc:
                check_paths(tree, where, svc["label_file"], "label_file")
            for v in svc.get("volumes") or []:
                if isinstance(v, dict) and v.get("type", "volume") not in ("bind", "volume", "tmpfs"):
                    raise Refuse("%s: a volume of type %r; only bind, volume and tmpfs are allowed (an image volume is not pinned by digest)" % (where, v.get("type")))
                src = volume_source(v)
                if src is None:
                    continue
                if not isinstance(src, str) or "$" in src:
                    raise Refuse("%s: a bind mount source uses \"$\"; paths may not use variables" % where)
                if not src.startswith("/"):
                    in_tree(tree, src, "%s: the bind mount" % where)
                    # A container must never write the files that compose
                    # reads: the compose files and .env.
                    s = os.path.normpath(src)
                    for f in list(files) + [".env"]:
                        f = os.path.normpath(f)
                        if s == "." or f == s or f.startswith(s + "/"):
                            raise Refuse("%s: the bind mount %r holds %s; a container could change the files that compose reads. Fix: mount a folder that holds no compose file" % (where, src, f))
            if require_healthcheck:
                hc = svc.get("healthcheck")
                if not isinstance(hc, dict) or hc.get("disable") is True or not hc.get("test"):
                    raise Refuse("%s has no healthcheck, and the settings say require_healthcheck = true" % where)
            all_services.setdefault(name, {}).update(svc)
    for name in all_services:
        img = image_of(all_services, name)
        if img is None:
            raise Refuse("service %s has no image:; every service needs an image pinned by digest" % name)
        if not isinstance(img, str):
            raise Refuse("service %s: image must be a string" % name)
        if "$" in img:
            raise Refuse("service %s: the image %r holds \"$\"; no variables in image names, so the image in the question is the image that runs" % (name, img))
        if not IMAGE.match(img):
            raise Refuse("service %s: the image %r is not pinned by digest. Fix: use NAME@sha256:<64 hex digits> (a tag before the digest is fine)" % (name, img))
    env = os.path.join(tree, ".env")
    if os.path.lexists(env):
        if os.path.islink(env) or not os.path.isfile(env):
            raise Refuse(".env is a symlink or not a regular file; it must be a plain file in the repo")
        with open(env, "rb") as f:
            data = f.read(MAX_FILE + 1)
        if len(data) > MAX_FILE:
            raise Refuse(".env is larger than 1 MiB")
        for n, line in enumerate(data.decode("utf-8", "replace").split("\n"), 1):
            line = line.rstrip("\r")
            if line.strip() == "" or line.lstrip().startswith("#"):
                continue
            m = ENV_LINE.match(line)
            if not m:
                raise Refuse(".env line %d is not KEY=value (a name of letters, digits and _, then =, at the start of the line)" % n)
            if m.group(1).upper().startswith("COMPOSE_") or m.group(1).upper().startswith("DOCKER_"):
                raise Refuse(".env sets %s; a COMPOSE_ or DOCKER_ variable changes how compose runs, so the host settings decide it" % m.group(1))
    return all_services


def watched(tree, files):
    """The paths in the repo that the project reads: prefixes."""
    paths = set(files) | {".env"}
    for rel in files:
        doc = load(tree, rel)
        for top in ("secrets", "configs"):
            for e in (doc.get(top) or {}).values():
                if isinstance(e, dict) and isinstance(e.get("file"), str):
                    paths.add(e["file"])
        for svc in (doc.get("services") or {}).values():
            if not isinstance(svc, dict):
                continue
            for key in ("env_file", "label_file"):
                v = svc.get(key)
                for item in (v if isinstance(v, list) else [v]):
                    if isinstance(item, dict):
                        item = item.get("path")
                    if isinstance(item, str):
                        paths.add(item)
            for v in svc.get("volumes") or []:
                src = volume_source(v)
                if isinstance(src, str) and not src.startswith("/"):
                    paths.add(src)
    return {os.path.normpath(p) for p in paths}


def relevant(tree, files, changed):
    with open(changed, "rb") as f:
        names = [n.decode("utf-8", "surrogateescape") for n in f.read().split(b"\0") if n]
    watch = watched(tree, files)
    for n in names:
        n = os.path.normpath(n)
        for w in watch:
            if w == "." or n == w or n.startswith(w + "/"):
                return True
    return False


def parse_image(img):
    m = IMAGE.match(img or "")
    if not m:
        return (img or "?", "?")
    return (m.group(1), m.group(2))


def label(img):
    name, _ = parse_image(img)
    return name


def short(img):
    return parse_image(img)[1][:12]


def effective(services, name, seen=None):
    """The service with the keys it gets through extends."""
    seen = seen or set()
    svc = services.get(name) or {}
    if name in seen:
        return dict(svc)
    seen.add(name)
    ext = svc.get("extends")
    base = ext if isinstance(ext, str) else ext.get("service") if isinstance(ext, dict) else None
    out = dict(effective(services, base, seen)) if base else {}
    out.update(svc)
    return out


def host_path(p):
    return os.path.normpath("/" + p.lstrip("/"))


def named_volume(v):
    """The name of the named volume of a service volume, or None."""
    if isinstance(v, str):
        src = v.split(":", 1)[0] if ":" in v else None
        return src if src and src[:1] not in ("/", ".", "~", "$") else None
    if isinstance(v, dict) and v.get("type", "volume") == "volume":
        return v.get("source")
    return None


def warnings(name, svc, top_volumes=None):
    out = []

    def risky(v):
        return isinstance(v, str) and (v == "host" or v.startswith("container:") or "$" in v)
    p = svc.get("privileged")
    if p not in (None, False, "false"):
        out.append("privileged: true")
    if svc.get("cap_add"):
        out.append("cap_add")
    for k in ("network_mode", "pid", "ipc", "userns_mode", "uts", "cgroup"):
        v = svc.get(k)
        if risky(v):
            out.append("%s: %s" % (k, "another container's" if v.startswith("container:") else "host"))
    for k in ("devices", "device_cgroup_rules", "volumes_from"):
        if svc.get(k):
            out.append(k)
    for s in svc.get("security_opt") or []:
        if isinstance(s, str) and ("unconfined" in s or "disable" in s):
            out.append("security_opt: %s" % ("unconfined" if "unconfined" in s else "label disabled"))
            break
    if svc.get("use_api_socket"):
        out.append("use_api_socket")
    for v in svc.get("volumes") or []:
        src = volume_source(v)
        if isinstance(src, str) and src.startswith("/"):
            out.append("a bind mount of %s" % host_path(src))
        nv = named_volume(v)
        top = (top_volumes or {}).get(nv) if isinstance(nv, str) else None
        opts = top.get("driver_opts") if isinstance(top, dict) else None
        if isinstance(opts, dict) and opts.get("device"):
            out.append("the volume %s binds the host path %s" % (nv, opts.get("device")))
    return ["WARN: service %s: %s" % (name, w) for w in out]


def top_warnings(docs):
    """Named volumes that bind a host path, and networks that are the host's."""
    out = []
    for doc in docs:
        for n, v in sorted((doc.get("volumes") or {}).items()):
            opts = (v or {}).get("driver_opts") if isinstance(v, dict) else None
            if isinstance(opts, dict) and opts.get("device"):
                out.append("WARN: volume %s: it binds the host path %s" % (n, opts.get("device")))
        for n, v in sorted((doc.get("networks") or {}).items()):
            if isinstance(v, dict) and v.get("name") == "host":
                out.append("WARN: network %s: the host network" % n)
    return out


def same(a, b):
    return json.dumps(a, sort_keys=True, default=str) == json.dumps(b, sort_keys=True, default=str)


def diff(old, new, top_volumes=None):
    """(warnings, lines) of the change from old services to new."""
    warn, lines = [], []
    for name in sorted(set(old) | set(new)):
        o, n = old.get(name), new.get(name)
        if o is None:
            img = image_of(new, name)
            lines.append("+ new service %s: %s %s" % (name, label(img), short(img)))
            warn += warnings(name, effective(new, name), top_volumes)
            continue
        if n is None:
            lines.append("- removed service %s" % name)
            continue
        oi, ni = image_of(old, name), image_of(new, name)
        changed = False
        if oi != ni:
            changed = True
            if label(oi) == label(ni):
                lines.append("~ %s: image %s %s -> %s" % (name, label(ni), short(oi), short(ni)))
            else:
                lines.append("~ %s: image %s %s -> %s %s" % (name, label(oi), short(oi), label(ni), short(ni)))
        keys = sorted(k for k in set(o) | set(n) if k != "image" and not same(o.get(k), n.get(k)))
        if keys:
            changed = True
            lines.append("~ %s: changed %s (values not shown)" % (name, ", ".join(keys)))
        if changed:
            warn += warnings(name, effective(new, name), top_volumes)
    return warn, lines


def read_env(tree):
    p = os.path.join(tree, ".env")
    if not os.path.isfile(p) or os.path.islink(p):
        return None
    with open(p, "rb") as f:
        return f.read(MAX_FILE)


def tops(tree, files, old=False):
    out = {}
    for rel in files:
        doc = load_old(tree, rel) if old else load(tree, rel)
        for k in ("volumes", "networks", "secrets", "configs"):
            if doc.get(k):
                out.setdefault(k, {}).update(doc[k])
    return out


def summary(old, tree, files):
    new_s = merged(tree, files)
    old_s = merged(old, files, old=True) if old else {}
    new_t = tops(tree, files)
    old_t = tops(old, files, old=True) if old else {}
    warn, lines = diff(old_s, new_s, new_t.get("volumes"))
    changed_tops = sorted(k for k in set(new_t) | set(old_t) if not same(new_t.get(k), old_t.get(k)))
    if changed_tops:
        lines.append("~ changed top-level %s (values not shown)" % ", ".join(changed_tops))
        warn = top_warnings([new_t]) + warn
    if old and read_env(old) != read_env(tree):
        lines.append(".env changed (values not shown)")
    if not old and read_env(tree) is not None:
        lines.append(".env is new (values not shown)")
    for w in warn:
        print(w)
    print("compose: %d services" % len(new_s))
    for line in lines or ["no change to the services"]:
        print(line)


def report(old, tree, files):
    new_s = merged(tree, files)
    old_s = merged(old, files, old=True) if old else {}
    for name in sorted(set(old_s) | set(new_s)):
        oi = image_of(old_s, name) if name in old_s else None
        ni = image_of(new_s, name) if name in new_s else None
        if oi == ni:
            continue
        if ni is None:
            print("removed %s" % name)
        elif oi is None:
            print("new %s: %s %s" % (name, label(ni), short(ni)))
        else:
            print("%s: %s %s -> %s" % (name, label(ni), short(oi), short(ni)))


def images(tree, files):
    services = merged(tree, files)
    seen = set()
    for name in sorted(services):
        name_, digest = parse_image(image_of(services, name))
        repo = name_
        # The tag is a label only: verify NAME@sha256:digest.
        last = repo.rsplit("/", 1)[-1]
        if ":" in last:
            repo = repo[: len(repo) - len(last)] + last.split(":", 1)[0]
        ref = "%s@sha256:%s" % (repo, digest)
        if ref not in seen:
            seen.add(ref)
            print(ref)


def load_inspect(path):
    with open(path, "rb") as f:
        data = f.read(16 << 20)
    data = data.strip()
    if not data:
        return []
    v = json.loads(data)
    return v if isinstance(v, list) else [v]


def health(tree, files, inspect, baseline):
    services = merged(tree, files)
    want = {}
    for name, svc in services.items():
        if svc.get("profiles"):
            continue  # not started without --profile
        if svc.get("scale") == 0 or ((svc.get("deploy") or {}).get("replicas") == 0):
            continue
        want[name] = str(svc.get("restart", "no")).split(":")[0]
    containers = load_inspect(inspect)
    base = {}
    first = not os.path.exists(baseline)
    if not first:
        with open(baseline) as f:
            base = json.load(f)
    else:
        with open(baseline, "w") as f:
            json.dump({c.get("Id", ""): c.get("RestartCount", 0) for c in containers}, f)
    by = {}
    for c in containers:
        labels = (c.get("Config") or {}).get("Labels") or {}
        by.setdefault(labels.get("com.docker.compose.service", ""), []).append(c)
    bad, wait = [], []
    for name in sorted(want):
        cs = by.get(name, [])
        if not cs:
            wait.append("service %s: no container yet" % name)
            continue
        for c in cs:
            st = c.get("State") or {}
            status = st.get("Status", "")
            hs = (st.get("Health") or st.get("Healthcheck") or {}).get("Status", "")
            restarts = c.get("RestartCount", 0) or 0
            if status == "restarting" or restarts > base.get(c.get("Id", ""), restarts):
                bad.append("service %s: it restarts (a restart loop)" % name)
            elif status == "exited":
                code = st.get("ExitCode", -1)
                if code == 0 and want[name] in ("no", "on-failure"):
                    continue  # a one-shot service that is done
                bad.append("service %s: exited with code %s" % (name, code))
            elif status == "running":
                if hs == "unhealthy":
                    bad.append("service %s: unhealthy" % name)
                elif hs and hs != "healthy":
                    wait.append("service %s: health is %s" % (name, hs))
            elif status in ("dead", "removing", "stopped"):
                bad.append("service %s: %s" % (name, status))
            else:
                wait.append("service %s: %s" % (name, status or "no state"))
    for line in bad + wait:
        print(line)
    if bad:
        return 1
    if wait:
        return 10
    if first:
        # Well on the first look is not enough: a container that crashes
        # a moment after up looks well here. Look once more.
        print("first look: every service is well; looking again")
        return 10
    return 0


def owned(inspect, d):
    d = os.path.normpath(d) + "/"
    for c in load_inspect(inspect):
        labels = (c.get("Config") or {}).get("Labels") or {}
        wd = labels.get("com.docker.compose.project.working_dir", "")
        if not (os.path.normpath(wd) + "/").startswith(d):
            print("container %s runs from %s, not from %s" % ((c.get("Name") or c.get("Id", "?"))[:64], wd or "an unknown folder", d))
            return 1
    return 0


def main(argv):
    ap = argparse.ArgumentParser()
    ap.add_argument("cmd")
    ap.add_argument("--tree")
    ap.add_argument("--old", default="")
    ap.add_argument("--file", action="append", default=[])
    ap.add_argument("--changed")
    ap.add_argument("--inspect")
    ap.add_argument("--baseline")
    ap.add_argument("--dir")
    ap.add_argument("--require-healthcheck", action="store_true")
    a = ap.parse_args(argv)
    try:
        if a.cmd == "rules":
            rules(a.tree, a.file, a.require_healthcheck)
        elif a.cmd == "relevant":
            return 0 if relevant(a.tree, a.file, a.changed) else 3
        elif a.cmd == "images":
            images(a.tree, a.file)
        elif a.cmd == "summary":
            summary(a.old, a.tree, a.file)
        elif a.cmd == "report":
            report(a.old, a.tree, a.file)
        elif a.cmd == "health":
            return health(a.tree, a.file, a.inspect, a.baseline)
        elif a.cmd == "owned":
            return owned(a.inspect, a.dir)
        else:
            print("compose.py: unknown command %s" % a.cmd, file=sys.stderr)
            return 2
    except Refuse as e:
        print("refused: %s" % e, file=sys.stderr)
        return 1
    except (TypeError, AttributeError, KeyError) as e:
        # A value of the wrong type somewhere in the files.
        print("refused: a value in the compose files has the wrong type for this recipe (%s). Fix: check the files with the compose file format" % e.__class__.__name__, file=sys.stderr)
        return 1
    except (OSError, ValueError) as e:
        print("compose.py %s failed: %s" % (a.cmd, e.__class__.__name__), file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
