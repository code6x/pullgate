"""The data part of the bootc recipe of pullgate: the image file of the
repo and the JSON of "bootc status". It reads data only and runs nothing.

  bootc.py image --file PATH [--allow NAME]... [--any]
      Prints "NAME DIGEST" for the one line NAME@sha256:DIGEST of PATH,
      or the reason and exit 1. --any takes any name (only for the old
      tree in summary: the host may have changed allowed_images since).
  bootc.py status
      Reads "bootc status --json" on stdin. Prints one line for each of
      booted, staged and rollback: "KIND NAME DIGEST" ("-" for none), and
      "rollback_queued true|false".
"""
import json
import os
import re
import stat
import sys

# A registry host (with an optional port) and a path of lower-case parts,
# as in the OCI distribution spec, then the digest. No tag.
_PART = r"[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*"
NAME_RE = re.compile(r"^[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?(?::[0-9]{1,5})?(?:/" + _PART + r")+$")
REF_RE = re.compile(r"^(?P<name>[^@\s]+)@sha256:(?P<digest>[0-9a-f]{64})$")


def die(msg):
    print(msg, file=sys.stderr)
    sys.exit(1)


def image(args):
    path, allow, anyname = None, [], False
    i = 0
    while i < len(args):
        if args[i] == "--any":
            anyname = True
            i += 1
            continue
        if args[i] == "--file" and i + 1 < len(args):
            path = args[i + 1]
        elif args[i] == "--allow" and i + 1 < len(args):
            allow.append(args[i + 1])
        else:
            die("bootc.py image: bad arguments")
        i += 2
    if path is None:
        die("bootc.py image: --file is missing")
    base = os.path.basename(path)
    try:
        st = os.lstat(path)
    except FileNotFoundError:
        die("the commit has no file %s. Fix: add it, with one line NAME@sha256:DIGEST." % base)
    if stat.S_ISLNK(st.st_mode):
        die("%s is a symlink. Fix: make it a plain file with one line NAME@sha256:DIGEST." % base)
    if not stat.S_ISREG(st.st_mode):
        die("%s is not a plain file. Fix: make it a plain file with one line NAME@sha256:DIGEST." % base)
    if st.st_size > 4096:
        die("%s is longer than 4096 bytes. Fix: keep only one line NAME@sha256:DIGEST." % base)
    with open(path, "rb") as f:
        raw = f.read()
    try:
        text = raw.decode("ascii")
    except UnicodeDecodeError:
        die("%s is not plain ASCII text. Fix: keep only one line NAME@sha256:DIGEST." % base)
    if text.endswith("\n"):
        text = text[:-1]
    if "\n" in text or "\r" in text or text != text.strip() or text == "":
        die("%s must hold exactly one line, NAME@sha256:DIGEST, and nothing else. Fix: remove the other lines and spaces." % base)
    m = REF_RE.fullmatch(text)
    if not m:
        die("%s: the image %r has no digest. Fix: pin it as NAME@sha256: and 64 hex digits (a tag is not pinned)." % (base, text[:200]))
    name, digest = m.group("name"), m.group("digest")
    if not NAME_RE.fullmatch(name) or not _qualified(name):
        die("%s: the image name %r is not REGISTRY/NAME in lower case, with a registry host and no tag. Fix: use the full name as in allowed_images, then @sha256:DIGEST." % (base, name[:200]))
    if not anyname and name not in allow:
        die("%s: the image %s is not in allowed_images of the host settings. Fix: use an allowed image, or add it to allowed_images on the host (the host decides which images it boots)." % (base, name))
    print(name, digest)


def _qualified(name):
    """The first part names a registry (a dot, a port, or localhost), so
    registries.conf never picks one for a short name."""
    first = name.split("/", 1)[0]
    return "." in first or ":" in first or first == "localhost"


UNKNOWN = "? ?"


def _entry(e):
    """NAME DIGEST of a bootc deployment entry; "- -" when there is none,
    and "? ?" when there is one that this recipe cannot read (not from a
    registry, not a sha256 digest, incompatible): that never counts as the
    wanted image, nor as "nothing"."""
    if e is None:
        return "- -"
    if not isinstance(e, dict) or e.get("incompatible") is True:
        return UNKNOWN
    img = e.get("image")
    if not isinstance(img, dict):
        return UNKNOWN
    ref = img.get("image")
    if not isinstance(ref, dict) or ref.get("transport") != "registry":
        return UNKNOWN
    name = ref.get("image")
    digest = img.get("imageDigest")
    if not isinstance(name, str) or not isinstance(digest, str):
        return UNKNOWN
    if not re.fullmatch(r"sha256:[0-9a-f]{64}", digest):
        return UNKNOWN
    digest = digest[len("sha256:"):]
    # bootc keeps the reference as it was given. A reference with a digest
    # is what pullgate switched to: that digest is the one of the repo.
    # For a multi-arch image it is the digest of the index, while
    # imageDigest is the one of the platform's manifest; both name the
    # same content.
    if "@" in name:
        name, _, ref = name.partition("@")
        if not re.fullmatch(r"sha256:[0-9a-f]{64}", ref):
            return UNKNOWN
        digest = ref[len("sha256:"):]
    last = name.rsplit("/", 1)
    if len(last) == 2 and ":" in last[1]:
        name = last[0] + "/" + last[1].split(":", 1)[0]
    if not NAME_RE.fullmatch(name):
        return UNKNOWN
    return "%s %s" % (name, digest)


def status():
    try:
        doc = json.load(sys.stdin)
    except ValueError:
        die("bootc status did not print JSON. Fix: check bootc on the host (bootc status --json).")
    if not isinstance(doc, dict) or doc.get("kind") != "BootcHost":
        die("bootc status did not print a BootcHost. Fix: check the version of bootc on the host.")
    st = doc.get("status")
    if not isinstance(st, dict):
        die("bootc status has no status. Fix: check the version of bootc on the host.")
    for kind in ("booted", "staged", "rollback"):
        if kind not in st:
            die("bootc status has no %s. Fix: check the version of bootc on the host; this recipe reads the JSON of bootc 1.1." % kind)
    q = st.get("rollbackQueued")
    if not isinstance(q, bool):
        die("bootc status has no rollbackQueued. Fix: check the version of bootc on the host; this recipe reads the JSON of bootc 1.1.")
    for kind in ("booted", "staged", "rollback"):
        print(kind, _entry(st.get(kind)))
    print("rollback_queued", "true" if q else "false")


def main():
    if len(sys.argv) < 2:
        die("usage: bootc.py image|status")
    cmd, args = sys.argv[1], sys.argv[2:]
    if cmd == "image":
        image(args)
    elif cmd == "status" and not args:
        status()
    else:
        die("bootc.py: unknown command %s" % cmd)


if __name__ == "__main__":
    main()
