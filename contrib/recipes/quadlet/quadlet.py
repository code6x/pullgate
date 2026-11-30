"""The data side of the quadlet recipe of pullgate.

It reads Quadlet files as text with a small parser of the unit file
format, and never runs anything. The shell scripts of the recipe call it;
README.md of the recipe says what each rule is for. Run it with python3 -I.

  quadlet.py rules    --tree T --allow PAT... [--name N --unit-dir U --quadlet-dir D... --system-dir S... --state-dir SD]
  quadlet.py relevant --tree T --changed LIST          (exit 3: no change)
  quadlet.py images   --tree T
  quadlet.py summary  --old T --tree T
  quadlet.py plan     --tree T --dest DIR --owned FILE  (what apply does)
  quadlet.py install  --tree T --dest DIR --owned FILE
  quadlet.py units    --tree T
"""

import argparse
import os
import re
import stat
import sys

MAX_FILE = 1 << 20
MAX_FILES = 500
KINDS = ("container", "network", "volume", "pod")
REFUSED_KINDS = ("kube", "build", "image", "artifact")
NAME = re.compile(r"^[A-Za-z0-9_.@-]+\.(container|network|volume|pod)$")
IMAGE = re.compile(r"^([a-zA-Z0-9][a-zA-Z0-9._/:-]{0,254})@sha256:([0-9a-f]{64})$")
SECTION = re.compile(r"^\[([A-Za-z0-9-]+)\]$")
KEY = re.compile(r"^[A-Za-z][A-Za-z0-9-]*$")


class Refuse(Exception):
    """A rule of the recipe refuses the commit."""


def parse(name, text):
    """The (section, key, value) lines of a unit file. A line that ends in
    a backslash goes on in the next line; comments start with # or ;."""
    out = []
    section = None
    buf = None
    for n, raw in enumerate(text.split("\n"), 1):
        line = raw.rstrip("\r")
        s = line.strip()
        if buf is not None:
            if s.startswith("#") or s.startswith(";"):
                continue
            if s.endswith("\\"):
                buf += " " + s[:-1]
                continue
            s = buf + " " + s
            buf = None
        elif s == "" or s.startswith("#") or s.startswith(";"):
            continue
        elif s.endswith("\\"):
            buf = s[:-1]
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
        k, v = k.strip(), v.strip()
        if not KEY.match(k):
            raise Refuse("%s line %d: %r is not a key" % (name, n, k))
        out.append((section, k, v))
    if buf is not None:
        out.append(("", "", buf))
        raise Refuse("%s ends in a line that goes on (a backslash at the end)" % name)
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
    parsed = {}
    for f, text in sorted(files.items()):
        lines = parse(f, text)
        parsed[f] = lines
        kind = f.rsplit(".", 1)[1]
        has_image = False
        for sec, k, v in lines:
            where = "%s [%s] %s" % (f, sec, k)
            if k.lower() == "autoupdate":
                raise Refuse("%s: AutoUpdate= is not allowed; it would pull and start a new image with no commit and no tap" % f)
            if k == "Label" and "io.containers.autoupdate" in v:
                raise Refuse("%s: the label io.containers.autoupdate is not allowed; it would pull and start a new image with no commit and no tap" % f)
            if k in ("PodmanArgs", "GlobalArgs") and "autoupdate" in v.lower():
                raise Refuse("%s: auto update is not allowed" % where)
            if k == "ServiceName":
                raise Refuse("%s: ServiceName= is not allowed; the unit names come from the file names, so they cannot take the name of another unit" % f)
            if sec == "Install" and k == "Alias":
                raise Refuse("%s: Alias= is not allowed; a unit may not take the name of another unit" % f)
            if k == "Image":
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


def collisions(files, name, unit_dir, quadlet_dirs, system_dirs, state_dir):
    """No file and no unit name of this instance may be used by another
    instance, another Quadlet file, or a unit of the host."""
    own = os.path.join(unit_dir, "pullgate-" + name) if name else None
    names = set(files)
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
    for f in sorted(names):
        svc = service_name(f)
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


def read_owned(path):
    try:
        with open(path) as fh:
            return [x for x in fh.read().split("\n") if x]
    except OSError:
        return []


def relevant(tree, changed):
    with open(changed, "rb") as f:
        names = [n.decode("utf-8", "surrogateescape") for n in f.read().split(b"\0") if n]
    for n in names:
        if "/" not in n and n.rsplit(".", 1)[-1] in KINDS:
            return True
    return False


def images_of(files_lines):
    out = {}
    for f, lines in files_lines.items():
        for sec, k, v in lines:
            if k == "Image":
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


def warnings(f, lines):
    out = []
    for sec, k, v in lines:
        if k in ("PodmanArgs", "GlobalArgs", "ContainersConfModule"):
            out.append("%s= (it can pass any flag to podman)" % k)
        elif k in ("AddCapability", "AddDevice"):
            out.append("%s=%s" % (k, v))
        elif k == "SecurityLabelDisable" and v.lower() in ("true", "yes", "1", "on"):
            out.append("SecurityLabelDisable=true")
        elif k in ("Network", "UserNS", "Pod") and v == "host":
            out.append("%s=host" % k)
        elif k in ("Network",) and v.startswith("container:"):
            out.append("Network=%s (another container's network)" % v.split(":", 1)[0])
        elif sec == "Service" and k.startswith("Exec"):
            out.append("[Service] %s= (it runs on the host as root)" % k)
        elif k == "Volume":
            src = host_side(v)
            if src and src.startswith("/"):
                out.append("a bind mount of %s" % os.path.normpath("/" + src.lstrip("/")))
        elif k == "Mount":
            src, bind = mount_source(v)
            if bind and src and src.startswith("/"):
                out.append("a bind mount of %s" % os.path.normpath("/" + src.lstrip("/")))
        elif k == "EnvironmentFile":
            out.append("EnvironmentFile=%s (a host file)" % v)
        elif sec == "Volume" and k == "Device":
            out.append("Device= (the volume is a host device or path)")
    return ["WARN: %s: %s" % (f, w) for w in out]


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
            warn += warnings(f, new_f[f])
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
            warn += warnings(f, new_f[f])
    for w in warn:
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


def plan(tree, dest, owned_file):
    new = read_tree_loose(tree)
    owned = read_owned(owned_file)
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
            print("stop %s" % service_name(f))
    # A unit restarts when its file changed, or a file it uses changed.
    restart = set()
    for f in new:
        if f in changed or uses(parse_loose(f, new[f])) & changed:
            restart.add(f)
    for f in sorted(restart):
        if "@." in f:
            continue
        verb = "restart" if f in owned else "start"
        print("%s %s" % (verb, service_name(f)))
    for f in removed:
        print("removed %s" % f)


def install(tree, dest, owned_file):
    new = read_tree_loose(tree)
    owned = read_owned(owned_file)
    os.makedirs(dest, mode=0o755, exist_ok=True)
    for f, text in sorted(new.items()):
        tmp = os.path.join(dest, ".%s.tmp" % f)
        with open(tmp, "w") as fh:
            fh.write(text)
        os.chmod(tmp, 0o644)
        os.replace(tmp, os.path.join(dest, f))
    for f in owned:
        if f not in new and NAME.match(f):
            try:
                os.remove(os.path.join(dest, f))
            except FileNotFoundError:
                pass
    tmp = owned_file + ".tmp"
    with open(tmp, "w") as fh:
        fh.write("".join("%s\n" % f for f in sorted(new)))
    os.replace(tmp, owned_file)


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
                if k == "ContainerName":
                    cname = v
                if k == "HealthCmd" and v.lower() != "none":
                    health = "yes"
        print("%s %s %s" % (service_name(f), cname, health))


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
            install(a.tree, a.dest, a.owned)
        elif a.cmd == "units":
            units(a.tree)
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
