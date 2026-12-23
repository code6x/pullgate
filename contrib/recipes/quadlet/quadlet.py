"""The data side of the quadlet recipe of pullgate.

It reads Quadlet files as text with a small parser of the unit file
format, and never runs anything. The shell scripts of the recipe call it;
README.md of the recipe says what each rule is for. Run it with python3 -I.

  quadlet.py rules    --tree T --allow PAT... [--name N --unit-dir U --quadlet-dir D... --system-dir S... --state-dir SD]
  quadlet.py relevant --tree T --changed LIST          (exit 3: no change)
  quadlet.py images   --tree T
  quadlet.py summary  --old T --tree T
  quadlet.py plan     --tree T --dest DIR --owned FILE  (what apply does)
  quadlet.py install  --tree T --dest DIR --owned FILE --plan PLAN
  quadlet.py complete --owned FILE --unit UNIT
  quadlet.py units    --tree T
"""

import argparse
import os
import re
import stat
import sys

sys.path.insert(0, os.path.join(os.path.dirname(os.path.realpath(__file__)), "lib"))
from warnlines import OTHER_DIR, ROOT, STRONG, TOTAL, mount_rank, warn_lines  # noqa: E402

MAX_FILE = 1 << 20
MAX_FILES = 500
KINDS = ("container", "network", "volume", "pod")
REFUSED_KINDS = ("kube", "build", "image", "artifact")
NAME = re.compile(r"^[A-Za-z0-9_.@-]+\.(container|network|volume|pod)$")
IMAGE = re.compile(r"^([a-zA-Z0-9][a-zA-Z0-9._/:-]{0,254})@sha256:([0-9a-f]{64})$")
SECTION = re.compile(r"^\[([A-Za-z0-9-]+)\]$")

# The sections of each kind, and the keys allowed in the shared sections.
# A key of [Unit], [Service] or [Install] can act on other units or on
# the podman process of root, so only these are taken.
KIND_SECTION = {"container": "Container", "network": "Network", "volume": "Volume", "pod": "Pod"}
SHARED_KEYS = {
    "Unit": {"Description", "Documentation", "After", "Before", "Wants", "Requires", "PartOf",
             "StartLimitIntervalSec", "StartLimitBurst"},
    "Service": {"Restart", "RestartSec", "TimeoutStartSec", "TimeoutStopSec",
                "ExecStartPre", "ExecStartPost", "ExecStop", "ExecStopPost", "ExecReload"},
    "Install": {"WantedBy"},
    "Quadlet": {"DefaultDependencies"},
}
# Keys that would give a unit, a container, a volume or a network the name
# of something that this instance does not own.
NAME_KEYS = {"ServiceName", "ContainerName", "VolumeName", "NetworkName", "PodName"}
# The units that [Unit] and [Install] may name, besides the units of the
# repo: a unit of the repo must never pull in or order itself with a unit
# of the host (Wants=poweroff.target would stop the host).
HOST_TARGETS = {"network-online.target", "network.target", "local-fs.target", "remote-fs.target",
                "time-sync.target", "nss-lookup.target"}
INSTALL_TARGETS = {"multi-user.target", "default.target"}
DEP_KEYS = {"Wants", "Requires", "After", "Before", "PartOf"}
# Options of PodmanArgs= and GlobalArgs= that name an image or a root
# file system another way, so the pin by digest would not hold.
BAD_ARGS = ("--infra-image", "--rootfs", "--image", "--pull", "--authfile", "--root", "--storage-driver",
            "--config", "--module", "--hooks-dir", "--runtime")
BAD_CHARS = {"\x7f", "\x85", "\u2028", "\u2029"}
KEY = re.compile(r"^[A-Za-z][A-Za-z0-9-]*$")


class Refuse(Exception):
    """A rule of the recipe refuses the commit."""


def clean(name, text):
    """The text with CRLF as LF. It refuses what Podman, systemd and this
    parser could read in different ways: control characters, other line
    ends, and backslashes (escapes and lines that go on), and any form of
    "autoupdate"."""
    text = text.replace("\r\n", "\n")
    for n, line in enumerate(text.split("\n"), 1):
        for ch in line:
            if (ord(ch) < 32 and ch != "\t") or ch in BAD_CHARS:
                raise Refuse("%s line %d has a control character (%r)" % (name, n, ch))
    folded = re.sub(r"[\s\\]", "", text).lower()
    if "autoupdate" in folded:
        raise Refuse("%s: AutoUpdate= (or the label io.containers.autoupdate) is not allowed; it would pull and start a new image with no commit and no tap" % name)
    for n, line in enumerate(text.split("\n"), 1):
        if "\\" in line:
            raise Refuse("%s line %d has a backslash; this recipe reads no escapes and no lines that go on, so it reads each line as Podman does" % (name, n))
    return text


def parse(name, text):
    """The (section, key, value) lines of a unit file, after clean().
    Comments start with # or ;."""
    out = []
    section = None
    for n, line in enumerate(clean(name, text).split("\n"), 1):
        s = line.strip(" \t")
        if s == "" or s.startswith("#") or s.startswith(";"):
            continue
        m = SECTION.match(s)
        if m:
            section = m.group(1)
            continue
        if "=" not in s:
            raise Refuse("%s line %d is not Key=Value or [Section]" % (name, n))
        if section is None:
            raise Refuse("%s line %d comes before the first [Section]" % (name, n))
        k, v = s.split("=", 1)
        k, v = k.strip(" \t"), v.strip(" \t")
        if not KEY.match(k):
            raise Refuse("%s line %d: %r is not a key" % (name, n, k))
        out.append((section, k, v))
    return out


def service_name(fname):
    base, kind = fname.rsplit(".", 1)
    return base + ".service" if kind == "container" else "%s-%s.service" % (base, kind)


def read_tree(tree, allow):
    """The Quadlet files at the top of the tree: {name: text}. Every file
    in the tree must match a pattern of allow."""
    files = {}
    pats = [pattern(p) for p in allow]
    count = 0
    for dirpath, dirnames, filenames in os.walk(tree):
        rel_dir = os.path.relpath(dirpath, tree)
        for d in list(dirnames):
            p = os.path.join(dirpath, d)
            if os.path.islink(p):
                raise Refuse("%s is a symlink; the tree may hold only plain files" % os.path.relpath(p, tree))
            if d.endswith(".d") and rel_dir == "." and d[:-2].rsplit(".", 1)[-1] in KINDS:
                raise Refuse("%s/ is a drop-in folder; this recipe does not take them" % d)
        for f in filenames:
            count += 1
            if count > MAX_FILES:
                raise Refuse("the tree has more than %d files" % MAX_FILES)
            p = os.path.join(dirpath, f)
            rel = os.path.relpath(p, tree)
            st = os.lstat(p)
            if stat.S_ISLNK(st.st_mode):
                raise Refuse("%s is a symlink; the tree may hold only plain files" % rel)
            if not stat.S_ISREG(st.st_mode):
                raise Refuse("%s is not a regular file" % rel)
            kind = f.rsplit(".", 1)[-1] if "." in f else ""
            if kind in REFUSED_KINDS:
                raise Refuse("%s: .%s files are not taken by this recipe; they can name images or code in another way" % (rel, kind))
            if not any(p_.match(rel) for p_ in pats):
                raise Refuse("%s is not allowed by files in the settings" % rel)
            if kind in KINDS:
                if rel_dir != ".":
                    raise Refuse("%s: Quadlet files must be at the top of the repo" % rel)
                if not NAME.match(f):
                    raise Refuse("the file name %r is not [A-Za-z0-9_.@-] with .container, .network, .volume or .pod" % f)
                if st.st_size > MAX_FILE:
                    raise Refuse("%s is larger than 1 MiB" % f)
                with open(p, "rb") as fh:
                    data = fh.read(MAX_FILE + 1)
                try:
                    files[f] = data.decode("utf-8")
                except UnicodeDecodeError:
                    raise Refuse("%s is not UTF-8 text" % f)
    return files


def pattern(p):
    """A glob where * and ? stay in one path part, as a regex."""
    out = ""
    for ch in p:
        if ch == "*":
            out += "[^/]*"
        elif ch == "?":
            out += "[^/]"
        else:
            out += re.escape(ch)
    return re.compile("^" + out + "$")


def host_side(value):
    """The host side of Volume=SRC:DST[:OPTS], or None for a plain DST."""
    if ":" not in value:
        return None
    return value.split(":", 1)[0]


# Capabilities with which a container can take over the host.
ROOT_CAPS = {"ALL", "SYS_ADMIN", "SYS_MODULE", "SYS_PTRACE", "SYS_RAWIO", "SYS_BOOT", "DAC_READ_SEARCH", "DAC_OVERRIDE",
             "MKNOD", "BPF", "PERFMON", "MAC_ADMIN", "MAC_OVERRIDE", "SETFCAP"}

# Devices that give no disk or memory of the host. All others rank as root.
SAFER_DEVICE = re.compile(r"-?/dev/(?:null|zero|full|random|urandom|fuse|kvm|rfkill|dri(?:/[A-Za-z0-9_-]+)?|snd(?:/[A-Za-z0-9_-]+)?|net/tun|tty(?:USB|ACM|AMA|S)[0-9]+|serial/by-id/[A-Za-z0-9_.-]+|video[0-9]+)(?::[^\s%\x22\x27]*)?\Z")


def mount_type(value):
    t = "volume"
    for part in value.split(","):
        k, _, v = part.partition("=")
        if k.strip().lower() == "type":
            t = v.strip()
    return t


def mount_source(value):
    opts = {}
    for part in value.split(","):
        k, _, v = part.partition("=")
        opts[k.strip().lower()] = v.strip()
    if opts.get("type", "volume") != "bind":
        return opts.get("source") or opts.get("src"), False
    return opts.get("source") or opts.get("src"), True


def relative_path(src):
    """True for a host path that is not absolute and not a named volume
    (a name with no "/", or a NAME.volume file of the repo)."""
    if src is None or src == "" or src.startswith("/"):
        return False
    if "/" not in src and not src.startswith(".") and not src.startswith("~") and "%" not in src:
        return False
    return True


def rules(tree, allow, name=None, unit_dir=None, quadlet_dirs=(), system_dirs=(), state_dir=None):
    files = read_tree(tree, allow)
    if not files:
        raise Refuse("the repo has no Quadlet file (.container, .network, .volume or .pod) at its top")
    made = {}
    for f in sorted(files):
        svc = service_name(f)
        if svc in made:
            raise Refuse("%s and %s both make the unit %s. Fix: rename one of them" % (made[svc], f, svc))
        made[svc] = f
    parsed = {}
    for f, text in sorted(files.items()):
        lines = parse(f, text)
        parsed[f] = lines
        kind = f.rsplit(".", 1)[1]
        has_image = False
        for sec, k, v in lines:
            where = "%s [%s] %s" % (f, sec, k)
            if sec in SHARED_KEYS:
                if k not in SHARED_KEYS[sec]:
                    raise Refuse("%s: [%s] %s= is not allowed; in [%s] this recipe takes only %s" % (f, sec, k, sec, ", ".join(sorted(SHARED_KEYS[sec]))))
            elif sec != KIND_SECTION[kind]:
                raise Refuse("%s: the section [%s] is not allowed in a .%s file" % (f, sec, kind))
            if sec == "Unit" and k in DEP_KEYS:
                ok = HOST_TARGETS | {service_name(x) for x in files}
                for u in v.split():
                    if u not in ok:
                        raise Refuse("%s: [Unit] %s=%s is not allowed; it may name only units of the repo and %s" % (f, k, u, ", ".join(sorted(HOST_TARGETS))))
            if sec == "Install" and k == "WantedBy":
                for u in v.split():
                    if u not in INSTALL_TARGETS:
                        raise Refuse("%s: [Install] WantedBy=%s is not allowed; use multi-user.target or default.target" % (f, u))
            if k in ("PodmanArgs", "GlobalArgs"):
                for word in v.split():
                    if word.split("=", 1)[0] in BAD_ARGS:
                        raise Refuse("%s: %s= with %s is not allowed; it can change which image or root file system runs" % (f, k, word.split("=", 1)[0]))
            if k in NAME_KEYS:
                raise Refuse("%s: %s= is not allowed; the names come from the file names, so they cannot take the name of something else" % (f, k))
            if k == "Image":
                if (kind, sec) not in (("container", "Container"), ("volume", "Volume")):
                    raise Refuse("%s: Image= in [%s] is not allowed" % (f, sec))
                if has_image:
                    raise Refuse("%s: Image= is set twice" % f)
                has_image = True
                if not IMAGE.match(v):
                    raise Refuse("%s: the image %r is not pinned by digest. Fix: use NAME@sha256:<64 hex digits> (a tag before the digest is fine)" % (where, v))
            if k == "Pull" and v not in ("missing", "never"):
                raise Refuse("%s: Pull=%s; only missing or never are allowed, so nothing else is pulled" % (f, v))
            if k == "Volume" and relative_path(host_side(v)):
                raise Refuse("%s: %r is a relative host path; the tree is not kept on the host. Fix: use an absolute path or a named volume" % (where, v))
            if k == "Mount":
                src, _ = mount_source(v)
                if relative_path(src):
                    raise Refuse("%s: the source %r is a relative host path; the tree is not kept on the host" % (where, src))
            if k == "EnvironmentFile" and not v.startswith("/"):
                raise Refuse("%s: %r is a relative path; the tree is not kept on the host. Fix: use an absolute path" % (where, v))
        if kind == "container" and not has_image:
            raise Refuse("%s has no Image=; every container needs an image pinned by digest" % f)
    if unit_dir:
        collisions(files, name, unit_dir, quadlet_dirs, system_dirs, state_dir)
    return parsed


def unit_names(svc):
    """The unit and, for an instance of a template, the template."""
    out = [svc]
    base = svc[: -len(".service")]
    if "@" in base and not base.endswith("@"):
        out.append(base.split("@", 1)[0] + "@.service")
    return out


def collisions(files, name, unit_dir, quadlet_dirs, system_dirs, state_dir):
    """No file and no unit name of this instance may be used by another
    instance, another Quadlet file, or a unit of the host."""
    own = os.path.join(unit_dir, "pullgate-" + name) if name else None
    names = set(files)
    svcs = {service_name(f): f for f in names}
    for top in [unit_dir] + list(quadlet_dirs):
        if not os.path.isdir(top):
            continue
        for dirpath, dirnames, filenames in os.walk(top, onerror=lambda e: None):
            if own and os.path.normpath(dirpath) == os.path.normpath(own):
                dirnames[:] = []
                continue
            for f in filenames:
                if f in names:
                    raise Refuse("%s is used by another file: %s. Fix: rename the file in the repo" % (f, os.path.join(dirpath, f)))
                if NAME.match(f) and service_name(f) in svcs:
                    raise Refuse("%s makes the unit %s, as %s does. Fix: rename the file in the repo" % (svcs[service_name(f)], service_name(f), os.path.join(dirpath, f)))
    for f in sorted(names):
        for svc in unit_names(service_name(f)):
            for d in system_dirs:
                if os.path.lexists(os.path.join(d, svc)):
                    raise Refuse("%s would make the unit %s, which the host has already (%s). Fix: rename the file in the repo" % (f, svc, d))
    if state_dir and os.path.isdir(state_dir):
        try:
            others = sorted(os.listdir(state_dir))
        except OSError:
            others = []
        for other in others:
            if other == name:
                continue
            for f in read_owned(os.path.join(state_dir, other, "owned")):
                if f in names:
                    raise Refuse("%s belongs to the instance %s. Fix: rename the file in the repo" % (f, other))
                if NAME.match(f) and service_name(f) in svcs:
                    raise Refuse("%s makes the unit %s, as %s of the instance %s does. Fix: rename the file in the repo" % (svcs[service_name(f)], service_name(f), f, other))


def read_owned(path):
    try:
        with open(path) as fh:
            return [x for x in fh.read().split("\n") if x]
    except OSError:
        return []


def own_list(path):
    """The files of this instance, for plan and install. One that cannot be
    read is not an empty one: its files would stay on the host for ever."""
    try:
        with open(path) as fh:
            return [x for x in fh.read().split("\n") if x]
    except FileNotFoundError:
        return []
    except (OSError, UnicodeDecodeError) as e:
        raise Refuse("cannot read %s (%s). Fix: check its permissions; if it is damaged, write the names of the files of the "
                     "instance into it, one per line, then apply again" % (path, e.__class__.__name__))


def relevant(tree, changed):
    with open(changed, "rb") as f:
        names = [n.decode("utf-8", "surrogateescape") for n in f.read().split(b"\0") if n]
    for n in names:
        if "/" not in n and n.rsplit(".", 1)[-1] in KINDS:
            return True
    return False


def images_of(files_lines):
    """The one Image= of [Container] or [Volume] of each file."""
    out = {}
    for f, lines in files_lines.items():
        for sec, k, v in lines:
            if k == "Image" and sec in ("Container", "Volume"):
                out[f] = v
    return out


def ref(img):
    m = IMAGE.match(img)
    name = m.group(1)
    last = name.rsplit("/", 1)[-1]
    if ":" in last:
        name = name[: len(name) - len(last)] + last.split(":", 1)[0]
    return "%s@sha256:%s" % (name, m.group(2))


def label(img):
    m = IMAGE.match(img or "")
    return m.group(1) if m else (img or "?")


def short(img):
    m = IMAGE.match(img or "")
    return m.group(2)[:12] if m else "?"


def warnings(f, lines, repo_files=()):
    """The warnings of a file: (rank, line, kind, item) for warn_lines."""
    out = []
    types = [v.lower() for sec, k, v in lines if sec == "Volume" and k == "Type"]
    options = " ".join(v.lower() for sec, k, v in lines if sec == "Volume" and k == "Options")

    def warn(rank, text, kind=None, detail=""):
        out.append((rank, "%s: %s" % (f, text), kind or text, "%s (%s)" % (f, detail) if detail else f))

    def mount(src, folder=None):
        p = os.path.normpath("/" + src.lstrip("/"))
        # The kernel follows links before "..", and systemd fills in %S or
        # %h: nobody can say here where it ends.
        warn(ROOT if ".." in src.split("/") or "%" in src else mount_rank(folder or p), "a bind mount of %s" % p, "a bind mount of %s" % p if p in TOTAL else "bind mounts of the host", p)
    for sec, k, v in lines:
        if k in ("Network", "UserNS", "Pod") and v not in repo_files and v not in ("none", "private", "host") and not v.startswith("container:"):
            # host:OPTIONS is the host's too, and ns:PATH can be.
            warn(ROOT if v.startswith(("host", "ns:")) or "%" in v else OTHER_DIR, "%s=%s (not a file of the repo)" % (k, v), "%s= that is not a file of the repo" % k, v)
        if k == "Volume":
            src = host_side(v)
            if src and not src.startswith("/") and src not in repo_files:
                warn(OTHER_DIR, "Volume=%s:... (a named volume that is not a file of the repo)" % src, "named volumes that are not a file of the repo", src)
        if k in ("Unmask", "SeccompProfile", "SecurityLabelType", "SecurityLabelLevel", "SecurityLabelFileType", "SecurityLabelNested", "Mask", "Sysctl"):
            warn(STRONG, "%s=" % k)
        if k == "NoNewPrivileges" and v.lower() in ("false", "no", "0", "off"):
            warn(STRONG, "NoNewPrivileges=false")
        if k == "Mount":
            src, bind = mount_source(v)
            names = [p.partition("=")[0].strip().lower() for p in v.split(",")]
            twice = sum(n in ("source", "src") for n in names) > 1 or names.count("type") > 1
            if '"' in v or "'" in v or twice or bind and not (src or "").startswith("/"):
                warn(ROOT, "Mount= that pullgate cannot read for sure (quotes, or no single absolute source)")
            elif not bind:
                t = mount_type(v)
                if t == "glob" and src and src.startswith("/"):
                    # A bind mount of each path that fits.
                    mount(src, re.split(r"[*?\[{\\]", src)[0].rsplit("/", 1)[0] or "/")
                elif t in ("volume", "tmpfs", "image", "devpts", "ramfs"):
                    warn(OTHER_DIR, "Mount= of type %s" % t)
                else:
                    warn(ROOT, "Mount= of type %s" % t, "Mount= of a type that pullgate does not know", t)
        if k in ("PodmanArgs", "GlobalArgs", "ContainersConfModule"):
            warn(ROOT, "%s= (it can pass any flag to podman)" % k)
        elif k == "AddCapability":
            strong = any(re.sub("^CAP_", "", c.upper()) in ROOT_CAPS or re.search(r"[^A-Za-z_]", c) for c in re.split(r"[\s,]+", v))
            warn(ROOT if strong else STRONG, "%s=%s" % (k, v), "%s=" % k, v)
        elif k == "AddDevice":
            warn(STRONG if all(SAFER_DEVICE.match(d) for d in v.split()) else ROOT, "%s=%s" % (k, v), "%s=" % k, v)
        elif k == "SecurityLabelDisable" and v.lower() in ("true", "yes", "1", "on"):
            warn(STRONG, "SecurityLabelDisable=true")
        elif k in ("Network", "UserNS", "Pod") and v == "host":
            warn(ROOT, "%s=host" % k)
        elif k in ("Network",) and v.startswith("container:"):
            warn(STRONG, "Network=%s (another container's network)" % v.split(":", 1)[0])
        elif sec == "Service" and k.startswith("Exec"):
            warn(ROOT, "[Service] %s= (it runs on the host as root)" % k)
        elif k == "Volume":
            src = host_side(v)
            if src and src.startswith("/"):
                mount(src)
        elif k == "Mount":
            src, bind = mount_source(v)
            if bind and src and src.startswith("/"):
                mount(src)
        elif k == "EnvironmentFile":
            warn(OTHER_DIR, "EnvironmentFile=%s (a host file)" % v, "EnvironmentFile= of the host", v)
        elif sec == "Volume" and k == "Device":
            # A disk, a folder of the host (with Options=bind), or a server.
            if v.startswith("/") and not v.startswith("//"):
                p = os.path.normpath(v)
                bad = ".." in v.split("/") or p.startswith("/dev/") or mount_rank(p) == ROOT or any(t not in ("none", "bind") for t in types)
            else:
                # Another type, such as proc or overlay, can show the host,
                # and with bind the type does not count.
                bad = not types or any(t not in ("nfs", "nfs4", "cifs", "tmpfs") for t in types) or "bind" in options
            bad = bad or re.search(r"[%\"']", v + options)
            # Another form (USER:PASSWORD@HOST) can hold a secret.
            plain = v.startswith("/") and not v.startswith("//") or re.fullmatch(r"(?://)?[A-Za-z0-9._-]+(?::?/[^@=%]*)?", v)
            shown = v if plain else "(value not shown)"
            warn(ROOT if bad else STRONG, "Device=%s (the volume is a host device or path)" % shown, "volumes that are a host device or path", shown)
    return out


def keys(lines):
    d = {}
    for sec, k, v in lines:
        d.setdefault("%s.%s" % (sec, k), []).append(v)
    return d


def summary(old, tree):
    new_f = {f: parse(f, t) for f, t in read_tree_loose(tree).items()}
    old_f = {f: parse_loose(f, t) for f, t in read_tree_loose(old).items()} if old else {}
    new_i, old_i = images_of(new_f), images_of(old_f)
    warn, lines = [], []
    for f in sorted(set(new_f) | set(old_f)):
        if f not in old_f:
            lines.append("+ new %s%s" % (f, (": %s %s" % (label(new_i[f]), short(new_i[f]))) if f in new_i else ""))
            warn += warnings(f, new_f[f], new_f)
            continue
        if f not in new_f:
            lines.append("- removed %s" % f)
            continue
        changed = False
        if old_i.get(f) != new_i.get(f):
            changed = True
            lines.append("~ %s: image %s %s -> %s" % (f, label(new_i.get(f)), short(old_i.get(f)), short(new_i.get(f))))
        ok, nk = keys(old_f[f]), keys(new_f[f])
        diff = sorted(k for k in set(ok) | set(nk) if k != "Container.Image" and ok.get(k) != nk.get(k))
        if diff:
            changed = True
            lines.append("~ %s: changed %s (values not shown)" % (f, ", ".join(diff)))
        if changed:
            warn += warnings(f, new_f[f], new_f)
            if f.endswith(".network") or f.endswith(".volume"):
                lines.append("  note: Podman keeps a %s that exists already as it is; the change counts only after you remove it on the host" % f.rsplit(".", 1)[1])
    for w in warn_lines(warn):
        print(w)
    print("quadlet: %d files" % len(new_f))
    for line in lines or ["no change to the Quadlet files"]:
        print(line)


def read_tree_loose(tree):
    """The Quadlet files at the top of a tree, with no rules: for the old
    tree, and for the summary after check passed."""
    out = {}
    if not tree:
        return out
    for f in sorted(os.listdir(tree)):
        p = os.path.join(tree, f)
        if NAME.match(f) and os.path.isfile(p) and not os.path.islink(p):
            with open(p, "rb") as fh:
                out[f] = fh.read(MAX_FILE).decode("utf-8", "replace")
    return out


def parse_loose(f, text):
    try:
        return parse(f, text)
    except Refuse:
        return []


def uses(lines):
    """The Quadlet files of the repo that a unit refers to."""
    out = set()
    for sec, k, v in lines:
        for word in re.split(r"[\s:,=]+", v):
            if word and NAME.match(word):
                out.add(word)
    return out


def read_pending(path):
    try:
        with open(path) as fh:
            pending = {}
            for line in fh:
                verb, _, unit = line.rstrip("\n").partition(" ")
                if verb not in ("start", "restart") or not re.fullmatch(r"[A-Za-z0-9_.@-]+\.service", unit) or unit in pending:
                    raise Refuse("%s has a line that is not 'start UNIT.service' or 'restart UNIT.service', or a unit twice. "
                                 "Fix: remove the file, apply again, then restart the units of the instance by hand" % path)
                pending[unit] = verb
            return pending
    except FileNotFoundError:
        return {}
    except (OSError, UnicodeDecodeError) as e:
        raise Refuse("cannot read %s (%s). Fix: check its permissions; if it is damaged, remove it, apply again, "
                     "then restart the units of the instance by hand" % (path, e.__class__.__name__))


def sync_dir(path):
    fd = os.open(path, os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def save_lines(path, lines):
    """Writes the file in one step that also a crash of the host keeps."""
    tmp = path + ".tmp"
    with open(tmp, "w") as fh:
        fh.write("".join("%s\n" % x for x in lines))
        fh.flush()
        os.fsync(fh.fileno())
    os.replace(tmp, path)
    sync_dir(os.path.dirname(path))


def save_pending(path, pending):
    save_lines(path, ["%s %s" % (verb, unit) for unit, verb in pending.items()])


def plan(tree, dest, owned_file):
    new = read_tree_loose(tree)
    owned = own_list(owned_file)
    changed = set()
    for f, text in new.items():
        p = os.path.join(dest, f)
        try:
            with open(p, "rb") as fh:
                cur = fh.read(MAX_FILE + 1).decode("utf-8", "replace")
        except OSError:
            cur = None
        if cur != text:
            changed.add(f)
    removed = sorted(f for f in owned if f not in new)
    for f in removed:
        if "@." not in f:
            print("stop %s %s" % (service_name(f), f))
    # A unit restarts when its file changed, or a file it uses changed.
    pending = read_pending(os.path.join(os.path.dirname(owned_file), "pending"))
    for f in sorted(new):
        if "@." in f:
            continue
        unit = service_name(f)
        if f in changed or uses(parse_loose(f, new[f])) & changed:
            # A pending unit may run already, also when the owned list
            # does not name it.
            verb = "restart" if f in owned or unit in pending else "start"
        elif unit in pending:
            verb = pending[unit]
        else:
            continue
        print("%s %s" % (verb, unit))
    for f in removed:
        print("removed %s" % f)
    for f in sorted(changed & set(owned)):
        if f.endswith(".network") or f.endswith(".volume"):
            print("note %s" % f)


def install(tree, dest, owned_file):
    new = read_tree_loose(tree)
    owned = own_list(owned_file)
    os.makedirs(dest, mode=0o755, exist_ok=True)
    # The old and the new names first: when this stops half way, the next
    # apply or rollback still knows each file that it may have to remove.
    save_lines(owned_file, sorted(set(owned) | set(new)))
    for f, text in sorted(new.items()):
        tmp = os.path.join(dest, ".%s.tmp" % f)
        with open(tmp, "w") as fh:
            fh.write(text)
        os.chmod(tmp, 0o644)
        os.replace(tmp, os.path.join(dest, f))
    for f in owned:
        if f not in new and NAME.match(f):
            for p in (f, ".%s.tmp" % f):
                try:
                    os.remove(os.path.join(dest, p))
                except FileNotFoundError:
                    pass
    sync_dir(dest)
    save_lines(owned_file, sorted(new))


def units(tree):
    """One line per unit to watch: SERVICE CONTAINER HEALTH (yes or no)."""
    for f, text in sorted(read_tree_loose(tree).items()):
        if "@." in f:
            continue
        lines = parse_loose(f, text)
        cname, health = "-", "no"
        if f.endswith(".container"):
            cname = "systemd-" + f[: -len(".container")]
            for sec, k, v in lines:
                if k == "HealthCmd" and v.lower() != "none":
                    health = "yes"
        print("%s %s %s" % (service_name(f), cname, health))


def names(tree):
    """One line per unit name that a file makes: UNIT FILE."""
    for f in sorted(read_tree_loose(tree)):
        for svc in unit_names(service_name(f)):
            print("%s %s" % (svc, f))


def main(argv):
    ap = argparse.ArgumentParser()
    ap.add_argument("cmd")
    ap.add_argument("--tree")
    ap.add_argument("--old", default="")
    ap.add_argument("--allow", action="append", default=[])
    ap.add_argument("--name")
    ap.add_argument("--unit-dir")
    ap.add_argument("--quadlet-dir", action="append", default=[])
    ap.add_argument("--system-dir", action="append", default=[])
    ap.add_argument("--state-dir")
    ap.add_argument("--changed")
    ap.add_argument("--dest")
    ap.add_argument("--owned")
    ap.add_argument("--plan")
    ap.add_argument("--unit")
    a = ap.parse_args(argv)
    try:
        if a.cmd == "rules":
            rules(a.tree, a.allow, a.name, a.unit_dir, a.quadlet_dir, a.system_dir, a.state_dir)
        elif a.cmd == "relevant":
            return 0 if relevant(a.tree, a.changed) else 3
        elif a.cmd == "images":
            for img in sorted(set(images_of({f: parse(f, t) for f, t in read_tree_loose(a.tree).items()}).values())):
                print(ref(img))
        elif a.cmd == "summary":
            summary(a.old, a.tree)
        elif a.cmd == "plan":
            plan(a.tree, a.dest, a.owned)
        elif a.cmd == "install":
            with open(a.plan) as fh:
                actions = (line.split() for line in fh)
                pending = {words[1]: words[0] for words in actions if words[0] in ("start", "restart")}
            save_pending(os.path.join(os.path.dirname(a.owned), "pending"), pending)
            install(a.tree, a.dest, a.owned)
        elif a.cmd == "complete":
            path = os.path.join(os.path.dirname(a.owned), "pending")
            pending = read_pending(path)
            pending.pop(a.unit, None)
            save_pending(path, pending)
        elif a.cmd == "units":
            units(a.tree)
        elif a.cmd == "names":
            names(a.tree)
        else:
            print("quadlet.py: unknown command %s" % a.cmd, file=sys.stderr)
            return 2
    except Refuse as e:
        print("refused: %s" % e, file=sys.stderr)
        return 1
    except (OSError, ValueError, TypeError, AttributeError) as e:
        print("quadlet.py %s failed: %s" % (a.cmd, e.__class__.__name__), file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
