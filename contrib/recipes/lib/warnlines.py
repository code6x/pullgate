"""The WARN: lines of the summaries of the recipes that pullgate ships.

The question shows at most SHOWN of these lines, in the order of the
summary, and counts the rest (DESIGN.md section 12). So a commit with many
harmless warnings must not push out the one that matters: the worst come
first, and when there are too many, those of one kind are joined.
"""

import html
import os
import re

# Root shows this many WARN: lines and counts the rest.
SHOWN = 10

# How dangerous a warning is. ROOT: it gives root on the host or in the
# cluster, or it deletes data. STRONG: it can, or it opens a way to it.
ROOT, STRONG, HOST_DIR, OTHER_DIR, LABEL = range(5)

# Folders of the host in which a container can take over the host.
HOST_DIRS = ("bin", "boot", "dev", "etc", "home", "lib", "lib64", "proc", "root", "run", "sbin", "sys", "usr", "var/run", "var/spool")

# Whole folders, and the sockets of the runtimes, that are as good as "/".
AS_ROOT = re.compile(r"^(?:|dev|etc|home|lib|proc|proc/(?:self|thread-self|[0-9]+)(?:/.*)?|root|run|sys|usr|var|var/lib|var/run|(?:etc|var/lib|var/spool)/pullgate[^/]*(?:/.*)?|var/lib/(?:docker|containerd|containers)(?:/.*)?|(?:.*/)?(?:docker|containerd|podman|crio)[^/]*\.sock)$")


# The mounts that keep a line of their own when others are joined.
TOTAL = {"/"} | {d + s for d in ("/run", "/var/run") for s in ("/docker.sock", "/podman/podman.sock", "/containerd/containerd.sock")}


def host_path(p):
    return os.path.normpath("/" + p.lstrip("/"))


def mount_rank(path):
    """How dangerous a mount of a host path is."""
    p = host_path(str(path)).strip("/")
    if AS_ROOT.match(p):
        return ROOT
    if "/" not in p or any(p == d or p.startswith(d + "/") for d in HOST_DIRS):
        return HOST_DIR
    return OTHER_DIR


def one_line(v):
    """v with no character that ends a line or cannot be seen."""
    return "".join(c if c.isprintable() else "?" for c in str(v))


def size(s):
    """The length of s as root counts it: UTF-16 units, after the escape
    for HTML."""
    return len(html.escape(s).encode("utf-16-le", "replace")) // 2


def start(s, most):
    """The first characters of s that fit in most."""
    n = 0
    for i, c in enumerate(s):
        n += size(c)
        if n > most:
            return s[:i]
    return s


def cut(v, most=60):
    """A name or path of the commit for one line of the question: a long one
    must not push the rest of the line out, or start a line of its own."""
    v = one_line(v)
    if size(v) <= most:
        return v
    return "%s…%s (%d characters)" % (start(v, most // 2), start(v[::-1], most // 2)[::-1], len(v))


def names_line(names, most):
    """The names that fit in one line, and how many do not. The caller cuts
    each name, so that the count at the end is not lost."""
    out = []
    for n in names:
        if out and size(", ".join(out + [n])) > most:
            return "%s and %d more" % (", ".join(out), len(names) - len(out))
        out.append(n)
    return ", ".join(out)


def warn_lines(warn, most=SHOWN):
    """The WARN: lines of warn, the worst first. A warning is (rank, line,
    kind, item): line is its whole text; kind and item say the same in two
    parts. When there are more than most, the warnings with one kind and
    rank become one line, "KIND: ITEM, ITEM and N more": the least bad
    kinds first, and only as many as needed."""
    kinds = {}
    for rank, line, kind, item in sorted(dict.fromkeys(warn), key=lambda w: w[0]):
        kinds.setdefault((rank, kind), {})[line] = item
    out = {k: list(lines) for k, lines in kinds.items()}
    total = sum(len(v) for v in out.values())
    for k in reversed(list(kinds)):
        if total <= most:
            break
        items = list(dict.fromkeys(kinds[k].values()))
        if len(out[k]) > 1:
            # Root cuts a line at 200 characters: keep room for the count.
            room = max(60, 170 - size(k[1]))
            total -= len(out[k]) - 1
            out[k] = ["%s: %s" % (k[1], names_line([cut(i, min(80, room - 20)) for i in items], room))]
    # pullgate keeps only the first 64 KiB of a summary: a very long value
    # must not push the lines after it out.
    return ["WARN: " + one_line(line[:1000]) for lines in out.values() for line in lines]
