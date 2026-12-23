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
import html
import json
import os
import re
import stat
import sys

import yaml

MAX_FILE = 1 << 20
MAX_NODES = 200000
MAX_DEPTH = 100
MAX_JOINED = 400000  # the values of every service with those it extends
MAX_OPTIONS = 4096     # the mount options of one volume, as in the kernel
MAX_ALL_OPTIONS = 1 << 18  # of all volumes, also with aliases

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

SERVICE_NAME = re.compile(r"^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}\Z")
IMAGE = re.compile(r"^([a-zA-Z0-9][a-zA-Z0-9._/:-]{0,254})@sha256:([0-9a-f]{64})\Z")
DRIVE = re.compile(r"^[a-zA-Z]:")
ENV_LINE = re.compile(r"^(?:export )?([A-Za-z_][A-Za-z0-9_]*)=")



class Refuse(Exception):
    """A rule of the recipe refuses the commit."""


class Number(str):
    """A plain scalar that starts like a number, as the text of the file.
    YAML readers do not agree on its value (1:20 is 80 for one of them and
    a port pair for compose), so nothing here uses the value."""


class Loader(yaml.SafeLoader):
    """safe_load that refuses a key twice, as compose does, and that turns
    a plain scalar into another type only where every reader agrees: true,
    false and null. A number stays its text, and so do yes, no, on, off
    and dates."""

    yaml_implicit_resolvers = {}

    def construct_document(self, node):
        check_keys(node)
        check_merges(node)
        return super().construct_document(node)


Loader.add_implicit_resolver("tag:yaml.org,2002:bool", re.compile(r"^(?:true|True|TRUE|false|False|FALSE)$"), list("tTfF"))
Loader.add_implicit_resolver("tag:yaml.org,2002:null", re.compile(r"^(?:~|null|Null|NULL|)$"), ["~", "n", "N", ""])
Loader.add_implicit_resolver("tag:yaml.org,2002:merge", re.compile(r"^<<$"), ["<"])
Loader.add_implicit_resolver("!number", re.compile(r"^[-+]?\.?(?:[0-9]|(?:inf|Inf|INF|nan|NaN|NAN)$)"), list("-+.0123456789"))
Loader.add_constructor("!number", lambda loader, node: Number(node.value))


def check_keys(root):
    """Refuses a key that is set twice, or is not a plain value, in every
    mapping, also in one that only a merge (<<) uses. A key that overrides
    a key of a merge is fine, as in compose."""
    stack, done = [root], set()
    while stack:
        node = stack.pop()
        if id(node) in done:
            continue
        done.add(id(node))
        if isinstance(node, yaml.SequenceNode):
            stack.extend(node.value)
        elif isinstance(node, yaml.MappingNode):
            seen = set()
            for k, v in node.value:
                line = k.start_mark.line + 1
                if not isinstance(k, yaml.ScalarNode) or k.tag == "tag:yaml.org,2002:null":
                    raise Refuse("line %d: a key that is not a plain value" % line)
                if k.value in seen:
                    raise Refuse("line %d: the key %r is set twice" % (line, k.value))
                seen.add(k.value)
                stack.append(v)


def check_merges(root):
    """Counts the keys that the merges (<<) make, before anything makes
    them: a merge of merges grows as fast as an alias bomb."""
    sizes, total = {}, 0

    def size(node, merge=True):
        if not isinstance(node, (yaml.MappingNode, yaml.SequenceNode) if merge else yaml.MappingNode):
            raise Refuse("line %d: a merge (<<) takes only mappings" % (node.start_mark.line + 1))
        if id(node) not in sizes:
            sizes[id(node)] = MAX_NODES + 1  # a merge of itself
            if isinstance(node, yaml.SequenceNode):
                sizes[id(node)] = sum(size(n, False) for n in node.value)
            else:
                sizes[id(node)] = sum(size(v) if k.tag == "tag:yaml.org,2002:merge" else 1 for k, v in node.value)
        return sizes[id(node)]
    stack, done = [root], set()
    while stack:
        node = stack.pop()
        if id(node) in done or isinstance(node, yaml.ScalarNode):
            continue
        done.add(id(node))
        if isinstance(node, yaml.MappingNode):
            total += size(node)
            if total > MAX_NODES:
                raise Refuse("line %d: the merges (<<) make more than %d values" % (node.start_mark.line + 1, MAX_NODES))
            stack.extend(v for _, v in node.value)
        else:
            stack.extend(node.value)


# YAML readers do not agree that these characters end a line, so one reader
# could see a key that another takes for a comment.
LINE_ENDS = ("\x85", "\u2028", "\u2029")


def plain_yaml(text):
    """Refuses a tag (!reset, !!binary, ...): it changes how a value is read,
    so the question could show less than what runs. Only !!str is fine. And
    refuses the line ends that YAML readers read in different ways."""
    for e in yaml.parse(text, Loader=yaml.SafeLoader):
        tag = getattr(e, "tag", None)
        if tag is not None and not (isinstance(e, yaml.ScalarEvent) and tag == "tag:yaml.org,2002:str"):
            raise Refuse("line %d: the YAML tag %s is not allowed" % (e.start_mark.line + 1, tag))
        if isinstance(e, yaml.ScalarEvent) and tag is not None and e.value == "<<":
            raise Refuse("line %d: a tag on '<<' is not allowed" % (e.start_mark.line + 1))


def count_nodes(v, n=0):
    """Counts the values, a long text as more than one, so an alias bomb
    fails before anything walks it, and refuses values that are nested deeper than any real file."""
    stack = [(v, 0)]
    while stack:
        x, depth = stack.pop()
        n += 1 + (len(x) // 100 if isinstance(x, str) else 0)
        if depth > MAX_DEPTH:
            raise Refuse("the values are nested too deep")
        if n > MAX_NODES:
            raise Refuse("the file has more than %d values" % MAX_NODES)
        if isinstance(x, dict):
            stack.extend((y, depth + 1) for y in x.values())
        elif isinstance(x, list):
            stack.extend((y, depth + 1) for y in x)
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
        text = text.decode("utf-8")
    except UnicodeDecodeError:
        raise Refuse("the compose file %s is not UTF-8 text" % rel)
    for n, line in enumerate(text.split("\n"), 1):
        if any(c in line for c in LINE_ENDS):
            raise Refuse("%s: line %d holds a line end that not every YAML reader knows (U+0085, U+2028 or U+2029). Fix: remove it, or write it as an escape in double quotes" % (rel, n))
    try:
        plain_yaml(text)
        doc = yaml.load(text, Loader=Loader)  # noqa: S506 - a SafeLoader
    except Refuse as e:
        raise Refuse("%s: %s" % (rel, e))
    except RecursionError:
        raise Refuse("%s: the values are nested too deep" % rel)
    except yaml.YAMLError as e:
        mark = getattr(e, "problem_mark", None)
        where = " line %d" % (mark.line + 1) if mark else ""
        raise Refuse("%s%s is not valid YAML, or uses a tag (like !reset) that this recipe does not read" % (rel, where))
    if doc is None:
        doc = {}
    if not isinstance(doc, dict):
        raise Refuse("%s: the top must be a mapping" % rel)
    try:
        count_nodes(doc)
    except Refuse as e:
        raise Refuse("%s: %s" % (rel, e))
    return doc


def load_old(tree, rel):
    """A file of the old tree. One that is not there counts as empty, so a
    new file in the settings does not break the summary."""
    if not os.path.lexists(os.path.join(tree, rel)):
        return {}
    return load(tree, rel)


def base_of(svc):
    """The service that svc extends, or None."""
    ext = svc.get("extends") if isinstance(svc, dict) else None
    base = ext.get("service") if isinstance(ext, dict) else ext
    return base if isinstance(base, str) else None


class Project:
    """The compose files, each on its own. Compose follows extends inside
    each file first, and joins the files after that: a list (volumes,
    cap_add, ...) gets the entries of every file and every base, a single
    value comes from the last one. So nothing here joins two files or a
    base key by key: a warning and a changed key look at each part."""

    def __init__(self, tree, files, old=False):
        self.docs = []
        # Filled by volume_devices, volume_groups and host_networks.
        self.devices = self.groups = self.host_nets = None
        for rel in files:
            doc = load_old(tree, rel) if old else load(tree, rel)
            services = doc.get("services")
            self.docs.append((rel, doc, services if isinstance(services, dict) else {}))

    @classmethod
    def applied(cls, tree, files):
        """The project of the applied commit, and why it cannot be read
        ("" when it can). Then it is empty, so every service counts as new
        and gets its warnings: the commit that repairs it can still be
        asked."""
        if not tree:
            return cls("", []), ""
        try:
            p = cls(tree, files, old=True)
            for name in p.names():
                p.parts(name)  # finds loops
            p.tops()
            return p, ""
        except Refuse as e:
            return cls("", []), str(e)
        except (TypeError, AttributeError, KeyError, ValueError, OSError) as e:
            return cls("", []), e.__class__.__name__

    def names(self):
        return sorted({n for _, _, services in self.docs for n, svc in services.items() if isinstance(svc, dict)})

    def chain(self, i, name):
        """The service in file i, then its bases, the nearest first."""
        services = self.docs[i][2]
        out, seen = [], set()
        while isinstance(services.get(name), dict):
            if name in seen:
                raise Refuse("service %s: extends makes a loop" % name)
            seen.add(name)
            out.append(services[name])
            name = base_of(services[name])
        return out

    def parts(self, name):
        """Every part of the service: (file, mapping), in the order in
        which compose joins them (the last one wins for a single value)."""
        return [(rel, svc) for i, (rel, _, _) in enumerate(self.docs) for svc in reversed(self.chain(i, name))]

    def image(self, name):
        """The image that compose runs for the service."""
        img = None
        for _, svc in self.parts(name):
            if "image" in svc:
                img = svc["image"]
        return img

    def values(self, name):
        """{key: [(file, value), ...]} of the service, over its parts."""
        out = {}
        for rel, svc in self.parts(name):
            for k, v in svc.items():
                out.setdefault(k, []).append((rel, v))
        return out

    def tops(self):
        """{table: [(file, value), ...]} of the top-level tables."""
        out = {}
        for rel, doc, _ in self.docs:
            for k in ("volumes", "networks", "secrets", "configs"):
                if doc.get(k):
                    out.setdefault(k, []).append((rel, doc[k]))
        return out

    def top_entries(self, table):
        """(name, entry) of a top-level table, of every file."""
        return [(n, v) for _, t in self.tops().get(table, []) if isinstance(t, dict) for n, v in sorted(t.items(), key=lambda x: str(x[0]))]


def volume_source(v):
    """The host side of a bind mount, or None for a named volume."""
    if isinstance(v, str):
        src = v.split(":", 1)[0] if ":" in v else None
        if src is None:
            return None
        return src if src[:1] in ("/", ".", "~", "$") else None
    if isinstance(v, dict):
        src = v.get("source")
        # A path is a host path whatever the type of this part says.
        if v.get("type") == "bind" or (isinstance(src, str) and ("/" in src or src[:1] in (".", "~", "$"))):
            return src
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


def check_image(where, img):
    """An image is pinned by digest in every place that names one, also
    where another file or service replaces it."""
    if not isinstance(img, str):
        raise Refuse("%s: image must be a string" % where)
    if not IMAGE.match(img):
        raise Refuse("%s: the image %r is not pinned by digest. Fix: use NAME@sha256:<64 hex digits> (a tag before the digest is fine)" % (where, img))


def check_volume_options(project):
    """The options of the volumes, joined over the files."""
    parts, total = {}, 0
    for n, v in project.top_entries("volumes"):
        opts = v.get("driver_opts") if isinstance(v, dict) else None
        if opts is None:
            continue
        if not isinstance(opts, dict):
            raise Refuse("volume %s: driver_opts must be a mapping" % cut(n))
        o = str(opts.get("o") or "")
        total += len(o)
        if len(o) > MAX_OPTIONS or total > MAX_ALL_OPTIONS:
            raise Refuse("volume %s: driver_opts.o is longer than %d characters, or those of all volumes than %d" % (cut(n), MAX_OPTIONS, MAX_ALL_OPTIONS))
        parts.setdefault(n, []).append(opts)
    for n, all_opts in parts.items():
        # Compose makes a relative or empty device of a bind a path in the
        # project, where a symlink of the commit could lead anywhere. Look
        # at each file alone, and at the files joined in their order.
        joined = {}
        for opts in all_opts:
            joined.update((k, v) for k, v in opts.items() if v is not None)
        for opts in all_opts + [joined]:
            if "device" in opts and volume_flags([opts]) & {"bind", "rbind"}:
                d = str(opts["device"] or "")
                if not d.startswith("/"):
                    raise Refuse("volume %s: the device %r of a bind is not an absolute path. Fix: use an absolute path, or a relative bind mount in the service" % (cut(n), cut(d)))


def check_size(project):
    """Refuses a small file that makes so much work through extends and
    volumes that the summary, and its warnings, would not come in time."""
    of, items = volume_groups(project)
    cost, size, total = {n: sum(len(items.get(g, [])) for g in gs) for n, gs in of.items()}, {}, 0
    for name in project.names():
        for _, svc in project.parts(name):
            if id(svc) not in size:
                used = [named_volume(v) for v in as_list(svc.get("volumes"))]
                size[id(svc)] = count_nodes(svc) + 4 * sum(cost.get(n, 0) for n in used if n)
            total += size[id(svc)]
            if total > MAX_JOINED:
                raise Refuse("the services, with those they extend and their volumes, hold more than %d values" % MAX_JOINED)


def rules(tree, files, require_healthcheck=False):
    """Every rule of check. It raises Refuse with the reason."""
    if not files:
        raise Refuse("no compose file; set files in the settings")
    project = Project(tree, files)
    for rel, doc, _ in project.docs:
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
            for n in doc.get(top) or {}:
                if not isinstance(n, str):
                    raise Refuse("%s: %s: the name %s is not text for every YAML reader. Fix: put it in quotes" % (rel, top, str(n).lower()))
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
                if base_of(svc) is None:
                    raise Refuse("%s: extends must name a service" % where)
                if not isinstance(services.get(base_of(svc)), dict):
                    raise Refuse("%s extends %s, which is not a service of the same file; compose follows extends inside one file" % (where, base_of(svc)))
            if "image" in svc:
                check_image(where, svc["image"])
            if "env_file" in svc:
                check_paths(tree, where, svc["env_file"], "env_file")
            if "label_file" in svc:
                check_paths(tree, where, svc["label_file"], "label_file")
            if not isinstance(svc.get("volumes") or [], list):
                raise Refuse("%s: volumes has the wrong type; it must be a list" % where)
            for v in svc.get("volumes") or []:
                if isinstance(v, dict) and v.get("type", "volume") not in ("bind", "volume", "tmpfs"):
                    raise Refuse("%s: a volume of type %r; only bind, volume and tmpfs are allowed (an image volume is not pinned by digest)" % (where, v.get("type")))
                raw = v.get("source") if isinstance(v, dict) else v
                side = raw.split(":", 1)[0] if isinstance(v, str) and ":" in v else raw if isinstance(v, dict) else ""
                if isinstance(raw, str) and (DRIVE.match(raw) or "\\" in side and side[:1] not in ("/", ".")):
                    raise Refuse("%s: the volume %r is a Windows path for compose, also with a one-letter volume name. Fix: use a longer volume name, or a path with /" % (where, raw))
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
                if not isinstance(hc, dict) or truthy(hc.get("disable")) or not hc.get("test"):
                    raise Refuse("%s has no healthcheck, and the settings say require_healthcheck = true" % where)
    check_volume_options(project)
    check_size(project)
    for name in project.names():
        # The parts have only checked images; this finds loops too.
        if project.image(name) is None:
            raise Refuse("service %s has no image:; every service needs an image pinned by digest" % name)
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


def host_path(p):
    return os.path.normpath("/" + p.lstrip("/"))


def named_volume(v):
    """The name of the named volume of a service volume, or None."""
    if isinstance(v, str):
        src = v.split(":", 1)[0] if ":" in v else None
        return src if src and src[:1] not in ("/", ".", "~", "$") else None
    if isinstance(v, dict) and isinstance(v.get("source"), str) and "/" not in v["source"]:
        return v["source"]
    return None


def as_list(v):
    return v if isinstance(v, list) else [] if v is None else [v]


def truthy(v):
    """A boolean key that is on, or that is not plainly off."""
    return v not in (None, False) and str(v).lower() not in ("false", "no", "off", "n")


def zero(v):
    """0 in each form that YAML has for a number: 0, 0.0, 0x0, 0e1. In a
    hex number an e is a digit: 0x0e1 is not 0."""
    return re.match(r"[-+]?(?:0[xX][0_]+|(?:0[oObB]?|\.0)[0_.]*(?:[eE][-+]?[0-9]+)?)\Z", str(v)) is not None


def turned_off(project, name):
    """True only when compose starts no container for the service. Compose
    adds up the profiles of every file and base, and an empty one ("") is
    always on. scale and deploy.replicas each come from the last part that
    sets them; compose refuses two that differ. An unclear case is False:
    then health waits."""
    profiles, counts = [], {}
    for _, svc in project.parts(name):
        if isinstance(svc.get("profiles"), list) and all(isinstance(p, str) for p in svc["profiles"]):
            profiles += svc["profiles"]
        deploy = svc.get("deploy")
        for k, v in (("scale", svc.get("scale")), ("replicas", deploy.get("replicas") if isinstance(deploy, dict) else None)):
            if v is not None:
                counts[k] = v
    if profiles and "" not in profiles:
        return True  # not started without --profile
    return bool(counts) and all(zero(v) for v in counts.values())


def restart_of(project, name):
    """The restart policy that compose gives the containers: the condition
    of deploy.restart_policy, else restart. Each comes from the last part
    that sets it."""
    restart, condition = "no", None
    for _, svc in project.parts(name):
        if svc.get("restart") is not None:
            restart = svc["restart"]
        policy = svc["deploy"].get("restart_policy") if isinstance(svc.get("deploy"), dict) else None
        if isinstance(policy, dict) and policy.get("condition") is not None:
            condition = policy["condition"]
    if condition is None:
        return str(restart or "no").split(":")[0]
    return {"none": "no", "any": "always"}.get(str(condition), str(condition))


def cut(v, most=60):
    """A name or path of the commit for one line of the question: a long one
    must not push the rest of the line out, or start a line of its own."""
    v = "".join(c if c.isprintable() else "?" for c in str(v))
    return v if len(v) <= most else "%s…%s (%d characters)" % (v[: most // 2], v[-(most // 2):], len(v))


def host_networks(project):
    """The names of the top-level networks that are the host's network."""
    if project.host_nets is not None:
        return project.host_nets
    out = {}
    for n, v in project.top_entries("networks"):
        if not isinstance(v, dict):
            continue
        ext = v.get("external")
        # An external network with no name has the name of its key.
        name = v.get("name") or (ext.get("name") if isinstance(ext, dict) else None) or (n if truthy(ext) else None)
        if name == "host":
            out[n] = True
    project.host_nets = list(out)
    return project.host_nets


# How dangerous a warning is: the question shows only the first ones, so
# the worst come first, over all services.
ROOT, STRONG, HOST_DIR, OTHER_DIR, LABEL = range(5)

# Root shows this many WARN: lines and counts the rest (DESIGN.md section 12).
SHOWN = 10

# Folders of the host in which a container can take over the host.
HOST_DIRS = ("bin", "boot", "dev", "etc", "home", "lib", "lib64", "proc", "root", "run", "sbin", "sys", "usr", "var/run", "var/spool")

# Whole folders, and the sockets of the runtimes, that are as good as "/".
AS_ROOT = re.compile(r"^(?:|dev|etc|home|lib|proc|proc/(?:self|thread-self|[0-9]+)(?:/.*)?|root|run|sys|usr|var|var/lib|var/run|(?:etc|var/lib|var/spool)/pullgate[^/]*(?:/.*)?|var/lib/(?:docker|containerd|containers)(?:/.*)?|(?:.*/)?(?:docker|containerd|podman|crio)[^/]*\.sock)$")


# The mounts that keep a line of their own when others are joined.
TOTAL = {"/"} | {d + s for d in ("/run", "/var/run") for s in ("/docker.sock", "/podman/podman.sock", "/containerd/containerd.sock")}


def mount_rank(path):
    p = host_path(str(path)).strip("/")
    if AS_ROOT.match(p):
        return ROOT
    if "/" not in p or any(p == d or p.startswith(d + "/") for d in HOST_DIRS):
        return HOST_DIR
    return OTHER_DIR


# File systems whose source is a disk, a server or nothing. For any other
# type (proc, sysfs, devtmpfs, ...) device is only a label, and the mount
# can show the kernel, the processes or the devices of the host.
PLAIN_TYPES = {"", "none", "bind", "overlay", "tmpfs", "ramfs", "nfs", "nfs4", "cifs", "smb3", "ceph", "9p", "ext2", "ext3",
               "ext4", "xfs", "btrfs", "f2fs", "zfs", "vfat", "exfat", "ntfs3", "iso9660", "squashfs", "erofs"}

# The options of a mount that name a path or a disk of the host.
FOLDER_OPTION = re.compile(r"\s*(?:lower|upper|work|data)dir\+?\s*=(.*)", re.S)
DISK_OPTION = re.compile(r"\s*(?:device|logdev|rtdev|journal_path)\s*=(.*)", re.S)


def volume_flags(parts):
    """The words of the option o, over all parts of a volume."""
    return {x.strip() for opts in parts for x in str(opts.get("o") or "").split(",")}


def device_path(p):
    """(text, rank, host path) of a path that Docker hands to the kernel.
    The kernel follows links before "..", so nothing here can say where a
    path with ".." ends: it counts as the worst."""
    if ".." in p.split("/"):
        return ("binds the host path %s (with \"..\")" % cut(p, 90), ROOT, "(with \"..\") " + p)
    path = host_path(p)
    rank = ROOT if path.startswith("/dev/") else mount_rank(p)  # a whole disk
    if not p.startswith("/") and path not in TOTAL:
        path = os.path.normpath(p)  # perhaps only a label, such as tmpfs
    return ("binds the host path %s" % cut(os.path.normpath(p), 90), rank, path)


def volume_devices(project):
    """[(name, text, rank, host path or "")] of the named volumes that bring
    in more than their own folder. Compose joins the options of a volume
    over the files key by key, so look at the joined ones too. Every option
    counts on its own: none takes the place of another. A text with no host
    path is a fixed one, so many volumes cannot fill the question."""
    if project.devices is not None:
        return project.devices
    seen, out = {}, []
    for n, v in project.top_entries("volumes"):
        n = str(n)
        if not isinstance(v, dict):
            continue
        if v.get("driver") not in (None, "", "local"):
            out.append((n, "uses another volume driver", STRONG, ""))
        if isinstance(v.get("driver_opts"), dict):
            seen.setdefault(n, []).append(v["driver_opts"])
    for n, parts in seen.items():
        joined = {}
        for opts in parts:
            joined.update(opts)
        # Only a real overlay takes its folders from o alone, and its device
        # is then the plain word "overlay". With bind the type does not count.
        bind = volume_flags(parts) & {"bind", "rbind"}
        types = {str(opts["type"]) for opts in parts if opts.get("type") is not None}
        overlay = types == {"overlay"} and not bind
        # In memory: device is a label, and must not go before a real path.
        memory = types and types <= {"tmpfs", "ramfs"} and not bind
        for opts in parts + [joined]:
            if str(opts.get("type") or "") not in PLAIN_TYPES:
                out.append((n, "mounts a special file system of the host (driver_opts.type)", ROOT, ""))
            d = str(opts.get("device") or "")
            paths = [d] if d and not (overlay and d == "overlay") else []
            # Never show the rest of o: it may hold a password.
            o = str(opts.get("o") or "")
            for x in o.split(","):
                m = FOLDER_OPTION.match(x)
                paths += re.split(r"(?<!\\):", m.group(1)) if m else []
                m = DISK_OPTION.match(x)
                paths += [m.group(1)] if m else []
            if "\\" in o and re.search(r"(?:lower|upper|work|data)dir", o):
                # An overlay reads "\," as a part of a path.
                out.append((n, "has overlay folders with \"\\\" (driver_opts.o)", ROOT, ""))
            found = [device_path(p) for p in paths if p]
            out += [(n, text, LABEL if memory else rank, path) for text, rank, path in found]
    project.devices = list(dict.fromkeys(out))
    return project.devices


def volume_groups(project):
    """({name: its groups}, {group: [(text, rank, host path)]}). Two names of
    the files can be one volume of Docker: with the same name:, or with a
    name: that is PROJECT_KEY of the other. The options of either may win,
    so a service that uses one gets the warnings of both."""
    if project.groups is not None:
        return project.groups
    entries = project.top_entries("volumes")
    of = {str(n): set() for n, _ in entries}

    def named(name):
        # The recipe does not know the project here, so any PROJECT_KEY counts.
        return {("name", name)} | {("key", name[i + 1:]) for i, c in enumerate(name) if c == "_" and name[i + 1:] in of}
    tables = {}
    for n, v in entries:
        n, v = str(n), v if isinstance(v, dict) else {}
        tables.setdefault(n, []).append(v)
        ext = v.get("external")
        name = v.get("name") or (ext.get("name") if isinstance(ext, dict) else None)
        # A longer name cannot be a folder, so it is no local volume.
        if not isinstance(name, str) or not name or len(name) > 255:
            continue
        of[n] |= named(name)
    for n in of:
        # With no name: it is PROJECT_KEY, or KEY for an external one.
        if not any(g[0] == "name" for g in of[n]) or any("name" in v and not v["name"] for v in tables.get(n, [])):
            of[n].add(("key", n))
            if len(n) <= 255 and any(truthy(v.get("external")) for v in tables.get(n, [])):
                of[n] |= named(n)
    items = {}
    for n, text, rank, path in volume_devices(project):
        item = (text, rank, path)
        for g in of[n]:
            items.setdefault(g, []).append(item)
    project.groups = of, items
    return project.groups


def warnings(name, project):
    """The warnings of a service: those of each of its parts, once, as
    (rank, service, text, host path of a mount or "")."""
    groups = volume_groups(project)
    out, nets, parts, done = [], [], project.parts(name), set()
    for _, svc in parts:
        out += part_warnings(svc, groups, done)
        v = svc.get("networks")
        nets += list(v) if isinstance(v, (dict, list)) else []
    if not nets and not any(svc.get("network_mode") for _, svc in parts):
        nets = ["default"]
    used = {n for n in nets if isinstance(n, str)}
    hosts = [cut(n) for n in host_networks(project) if n in used] if used else []
    if hosts:
        out.append((ROOT, "the network %s is the host network" % names_line(hosts, 80), ""))
    return [(rank, name, text, path) for rank, text, path in dict.fromkeys(out)]


def part_warnings(svc, groups, done):
    """The warnings of one part. done: the volumes that an earlier part of
    the service has shown."""
    out = []

    def risky(v):
        return isinstance(v, str) and (v == "host" or v.startswith(("container:", "service:", "ns:")) or "$" in v)

    def warn(rank, text, path=""):
        out.append((rank, text, path))
    if truthy(svc.get("privileged")):
        warn(ROOT, "privileged: true")
    for k in ("post_start", "pre_stop"):
        if any(isinstance(h, dict) and truthy(h.get("privileged")) for h in as_list(svc.get(k))):
            warn(ROOT, "privileged: true in %s" % k)
    if svc.get("cap_add"):
        warn(STRONG, "cap_add")
    for k in ("network_mode", "pid", "ipc", "userns_mode", "uts", "cgroup"):
        v = svc.get(k)
        if risky(v):
            other = v.startswith(("container:", "service:"))
            warn(STRONG if other else ROOT, "%s: %s" % (k, "another container's" if other else "host"))
    for k in ("devices", "device_cgroup_rules", "volumes_from"):
        if svc.get(k):
            warn(STRONG, k)
    # The same devices as with devices:, by another key.
    v = svc
    for k in ("deploy", "resources", "reservations", "devices"):
        v = v.get(k) if isinstance(v, dict) else None
    if v:
        warn(STRONG, "devices in deploy")
    for k in ("gpus", "runtime"):  # a runtime can bring in devices too
        if svc.get(k):
            warn(STRONG, k)
    # The runtime acts on annotations: with org.systemd.property. runc sets
    # any property of the systemd unit, on the host.
    v = svc.get("annotations")
    if any(not str(k).startswith("org.opencontainers.image.") for k in (v if isinstance(v, (dict, list)) else [])):
        warn(STRONG, "annotations (the container runtime acts on them)")
    for s in as_list(svc.get("security_opt")):
        if not isinstance(s, str):
            continue
        # A profile or a label of the commit can allow as much as none.
        if "unconfined" in s:
            warn(STRONG, "security_opt: unconfined")
        elif "disable" in s:
            warn(STRONG, "security_opt: label disabled")
        elif re.match(r"seccomp[:=](?!builtin\Z)", s):
            warn(STRONG, "security_opt: another seccomp profile")
        elif re.match(r"label[:=]", s):
            warn(STRONG, "security_opt: another label")
        elif not re.match(r"(?:no-new-privileges(?:[:=]true)?|seccomp[:=]builtin|apparmor[:=]docker-default)\Z", s):
            warn(STRONG, "security_opt: another setting")
    if svc.get("use_api_socket"):
        warn(ROOT, "use_api_socket")
    for v in as_list(svc.get("volumes")):
        src = volume_source(v)
        if isinstance(src, str) and src.startswith("/"):
            p = host_path(src)
            warn(mount_rank(p), "a bind mount of %s" % cut(p, 120), p)
        nv = named_volume(v)
        for g in sorted(groups[0].get(nv, set()) - done):
            done.add(g)
            for text, rank, path in groups[1].get(g, []):
                warn(rank, "%s %s" % ("the volume " + cut(nv, 40) if path else "a volume", text), path)
    return out


def top_warnings(project):
    """Named volumes that bind a host path, and networks that are the
    host's. A service that did not change has no warning of its own, so
    these have the same rank as a mount."""
    out = [(rank, None, "volume %s: it %s" % (cut(n, 40), text), path) for n, text, rank, path in volume_devices(project)]
    out += [(ROOT, None, "network %s: the host network" % cut(n), "") for n in host_networks(project)]
    return list(dict.fromkeys(out))


def names_line(names, most):
    """The names that fit in one line, and how many do not. Root cuts a
    line after the escape for HTML, so count that length."""
    out = []
    for n in names:
        if out and len(html.escape(", ".join(out + [n]))) > most:
            return "%s and %d more" % (", ".join(out), len(names) - len(out))
        out.append(n)
    return ", ".join(out)


def warn_lines(warn, most):
    """The WARN: lines, the worst first. More than fit in the question are
    joined: one line for each kind, and one for the mounts of a service and
    for the top-level volumes."""
    warn = sorted(warn, key=lambda w: (w[0], w[3] not in TOTAL and w[3] != "", w[3].count("/"), w[1] is None))
    lines = ["WARN: %s" % t if name is None else "WARN: service %s: %s" % (name, t) for _, name, t, _ in warn]
    if len(lines) <= most:
        return lines
    kinds, mounts = {}, {}
    for rank, name, text, path in warn:
        if path not in TOTAL and path != "":
            items = mounts.setdefault((rank, name), {})
        elif name is None:
            what, text = text.split(": ", 1)
            items, path = kinds.setdefault((rank, text), {}), what
        else:
            if text.endswith(" is the host network"):
                text = "the host network"
            items, path = kinds.setdefault((rank, text), {}), "service " + name
        items[path] = True
    out = [(rank, "WARN: %s: %s" % (text, names_line(n, 80))) for (rank, text), n in kinds.items()]
    out += [(rank, "WARN: %s: mounts of the host: %s" % ("top-level volumes" if name is None else "service " + name, names_line([cut(x, 50) for x in p], 100))) for (rank, name), p in mounts.items()]
    return [line for _, line in sorted(out, key=lambda x: x[0])]


def plain(v):
    """v as text in which two values are equal only when compose reads the
    same: 5 and "5", true and "true" differ. The order of keys is left out."""
    if isinstance(v, dict):
        return "{%s}" % ",".join(sorted("%s:%s" % (plain(k), plain(x)) for k, x in v.items()))
    if isinstance(v, (list, tuple)):
        return "[%s]" % ",".join(plain(x) for x in v)
    return "%s %s" % (type(v).__name__, json.dumps(v))


def same(a, b):
    return plain(a) == plain(b)


def image_change(what, old, new):
    """The lines for a change of image. The digests always fit in the first
    line; a name that is too long for it gets lines of its own."""
    names = [label(new)] if old is None or label(old) == label(new) else [label(old), label(new)]
    digests = [short(i) for i in (old, new) if i is not None]
    if len(names) == 2:
        line = "%s %s %s -> %s %s" % (what, names[0], digests[0], names[1], digests[1])
    else:
        line = "%s %s %s" % (what, names[0], " -> ".join(digests))
    if len(line) <= 180:
        return [line]
    out = ["%s %s, with a long name:" % (what, " -> ".join(digests))]
    for word, n in zip(("from", "to") if len(names) == 2 else ("name",), names):
        out += ["    %s %s" % (word if k == 0 else "...", n[k:k + 120]) for k in range(0, len(n), 120)]
    return out


def key_lines(what, keys):
    """The changed keys, in as many lines as they need."""
    out, line = [], ""
    for k in keys:
        k = cut(k)
        if line and len(line) + len(k) > 90:
            out.append(line)
            line = ""
        line += (", " if line else "") + k
    return ["%s %s (values not shown)" % (what, x) for x in out + [line]]


def diff(old, new):
    """(warnings, lines) of the change from the old project to the new."""
    warn, lines = [], []
    olds, news = set(old.names()), set(new.names())
    for name in sorted(olds | news):
        if name not in olds:
            lines += image_change("+ new service %s:" % name, None, new.image(name))
            warn += warnings(name, new)
            continue
        if name not in news:
            lines.append("- removed service %s" % name)
            continue
        oi, ni = old.image(name), new.image(name)
        changed = False
        if oi != ni:
            changed = True
            lines += image_change("~ %s: image" % name, oi, ni)
        # Each key with its values in every file and every base: a change
        # counts also where a later file sets the same key.
        ov, nv = old.values(name), new.values(name)
        keys = sorted(k for k in set(ov) | set(nv) if not same(ov.get(k), nv.get(k)) and not (k == "image" and oi != ni))
        if keys:
            changed = True
            lines += key_lines("~ %s: changed" % name, keys)
        if changed:
            warn += warnings(name, new)
    return warn, lines


def read_env(tree):
    p = os.path.join(tree, ".env")
    if not os.path.isfile(p) or os.path.islink(p):
        return None
    with open(p, "rb") as f:
        return f.read(MAX_FILE)


def summary(old, tree, files):
    new_p = Project(tree, files)
    old_p, unread = Project.applied(old, files)
    warn, lines = diff(old_p, new_p)
    new_t, old_t = new_p.tops(), old_p.tops()
    changed_tops = sorted(k for k in set(new_t) | set(old_t) if not same(new_t.get(k), old_t.get(k)))
    if changed_tops:
        lines.append("~ changed top-level %s (values not shown)" % ", ".join(changed_tops))
        warn = top_warnings(new_p) + warn
    if old and read_env(old) != read_env(tree):
        lines.append(".env changed (values not shown)")
    if not old and read_env(tree) is not None:
        lines.append(".env is new (values not shown)")
    warn = warn_lines(warn, SHOWN - bool(unread))
    if unread:
        warn.insert(0, "WARN: the applied compose files cannot be compared: every service is shown as new, and a removed one is not shown")
        lines.insert(0, "the applied files: %s" % cut(unread, 160))
    for w in warn:
        print(w)
    print("compose: %d services" % len(new_p.names()))
    for line in lines or ["no change to the services"]:
        print(line)


def report(old, tree, files):
    new_p = Project(tree, files)
    old_p, _ = Project.applied(old, files)
    for name in sorted(set(old_p.names()) | set(new_p.names())):
        oi, ni = old_p.image(name), new_p.image(name)
        if oi == ni:
            continue
        if ni is None:
            print("removed %s" % name)
        else:
            for line in image_change("new %s:" % name if oi is None else "%s:" % name, oi, ni):
                print(line)


def images(tree, files):
    project = Project(tree, files)
    seen = set()
    for name in project.names():
        name_, digest = parse_image(project.image(name))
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
    project = Project(tree, files)
    want = {}
    for name in project.names():
        if turned_off(project, name):
            continue
        want[name] = restart_of(project, name)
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
