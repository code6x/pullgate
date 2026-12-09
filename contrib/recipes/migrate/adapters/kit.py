"""The shared code of the migration and backup adapters that the migrate
recipe of pullgate ships (README.md of the recipe, "The adapter contract"
and "The backup contract").

An adapter is a program: one JSON request on stdin, one JSON result on
stdout, and on failure a short reason on stderr and a non-zero exit. This
file reads and checks the request, reads the migrations folder as data,
runs the tool in a private folder, and writes the result. It knows no tool;
each adapter (dbmate, golang-migrate, atlas) brings its own rules.
"""

import hashlib
import json
import os
import shutil
import stat
import subprocess
import sys
import tempfile

CONTRACT = "pullgate-migrate-adapter/1"
OPS = ("describe", "inspect", "up", "status")
BACKUP_CONTRACT = "pullgate-migrate-backup/1"
BACKUP_OPS = ("describe", "preview", "create", "verify", "prune")
MAX_REQUEST = 1 << 20
MAX_FILE = 1 << 20
MAX_FILES = 10000
TYPES = {"string": str, "program": str, "bool": bool, "int": int, "list": list, "argv": list}
# The contract of this call: set by main from the adapter.
_contract = [CONTRACT, OPS]


class Fail(Exception):
    """The call fails: the reason goes to stderr, the exit is 1."""


def _no_dupes(pairs):
    d = {}
    for k, v in pairs:
        if k in d:
            raise Fail("the request has the key %r twice" % k)
        d[k] = v
    return d


def read_request(settings_spec):
    raw = sys.stdin.buffer.read(MAX_REQUEST + 1)
    if len(raw) > MAX_REQUEST:
        raise Fail("the request is larger than 1 MiB")
    try:
        req = json.loads(raw.decode("utf-8"), object_pairs_hook=_no_dupes,
                         parse_constant=lambda c: (_ for _ in ()).throw(Fail("the request holds %s" % c)))
    except (ValueError, UnicodeDecodeError):
        raise Fail("the request is not valid JSON")
    if not isinstance(req, dict):
        raise Fail("the request is not a JSON object")
    contract, ops = _contract
    if req.get("contract") != contract:
        raise Fail("the request is not contract %s" % contract)
    if req.get("op") not in ops:
        raise Fail("unknown op %r; the ops are %s" % (req.get("op"), ", ".join(ops)))
    given = req.get("settings", {})
    if not isinstance(given, dict):
        raise Fail("settings is not a JSON object")
    settings = {}
    for k, v in given.items():
        if k not in settings_spec:
            raise Fail("unknown setting %r in [adapter_settings]; this adapter takes %s" % (k, ", ".join(sorted(settings_spec)) or "none"))
        t = settings_spec[k][0]
        if not isinstance(v, TYPES[t]) or (t == "int" and isinstance(v, bool)):
            raise Fail("the setting %r must be of type %s" % (k, t))
        if t == "program" and not v.startswith("/"):
            raise Fail("the setting %r must be an absolute path" % k)
        if t in ("list", "argv") and not all(isinstance(x, str) for x in v):
            raise Fail("the setting %r must be a list of strings" % k)
        if t == "argv" and v and not v[0].startswith("/"):
            raise Fail("the first word of the setting %r must be an absolute path" % k)
        settings[k] = v
    for k, (t, default) in settings_spec.items():
        settings.setdefault(k, default)
    req["settings"] = settings
    return req


def out(result):
    """Write the result: the contract first."""
    doc = {"contract": _contract[0]}
    doc.update(result)
    sys.stdout.write(json.dumps(doc) + "\n")
    sys.stdout.flush()


def path_in(req, key, need=True):
    p = req.get(key, "")
    if not isinstance(p, str) or (p and not p.startswith("/")) or (need and not p):
        raise Fail("%s must be an absolute path" % key)
    return p


def migrations_folder(req, key="tree"):
    """The migrations folder of a tree of the request, or "" when the tree
    is "" (no old tree)."""
    tree = path_in(req, key, need=(key == "tree"))
    if not tree:
        return ""
    d = req.get("dir", "")
    if not isinstance(d, str):
        raise Fail("dir must be a string")
    parts = [p for p in d.split("/") if p not in ("", ".")]
    if not parts or ".." in parts or d.startswith("/"):
        raise Fail("dir %r must be a relative folder in the repo" % d)
    return os.path.join(tree, *parts)


def listing(folder):
    """{name: bytes} of a migrations folder; {} when it does not exist.
    Only plain files; the recipe checked the folder before, this is the
    same check again."""
    if not folder or not os.path.isdir(folder) or os.path.islink(folder):
        return {}
    names = sorted(os.listdir(folder))
    if len(names) > MAX_FILES:
        raise Fail("the migrations folder has more than %d files" % MAX_FILES)
    files = {}
    for n in names:
        f = os.path.join(folder, n)
        st = os.lstat(f)
        if not stat.S_ISREG(st.st_mode) or st.st_size > MAX_FILE:
            raise Fail("%s is not a plain file of at most 1 MiB" % n)
        with open(f, "rb") as fh:
            files[n] = fh.read(MAX_FILE + 1)
    return files


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def migration(mid, version, files, names, kind="sql", run="once"):
    return {"id": mid, "version": str(version), "files": [{"path": n, "sha256": sha256(files[n])} for n in names],
            "kind": kind, "run": run}


def approved(req):
    a = req.get("approved")
    if not isinstance(a, list) or not all(isinstance(x, str) and x for x in a) or len(set(a)) != len(a):
        raise Fail("approved must be a list of distinct IDs")
    return a


def first_apply(req):
    """True on the first apply (no old tree): every migration of the folder
    is approved, and one that the database has already counts as applied.
    Else an approved ID that the database has already is refused: it was
    not run by pullgate, so it may never run."""
    return req.get("first_apply") is True


def db_url():
    u = os.environ.get("PULLGATE_DB_URL", "")
    if not u:
        raise Fail("PULLGATE_DB_URL is empty")
    return u


class Work:
    """A private folder (mode 0700) for the tool: its working folder and
    HOME, never the tree."""

    def __init__(self):
        self.dir = tempfile.mkdtemp(prefix="pullgate-adapter-")

    def close(self):
        shutil.rmtree(self.dir, ignore_errors=True)

    def env(self, extra=None):
        e = {k: v for k, v in os.environ.items() if k != "PULLGATE_DB_URL"}
        e["HOME"] = self.dir
        e.update(extra or {})
        return e

    def run(self, argv, extra=None, capture=False, timeout=None):
        """Run the tool. With capture, its stdout and stderr come back as
        text; else they go to stderr, so stdout stays the result."""
        if capture:
            p = subprocess.run(argv, cwd=self.dir, env=self.env(extra), stdin=subprocess.DEVNULL,
                               stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=timeout)
            return p.returncode, p.stdout.decode("utf-8", "replace")
        p = subprocess.run(argv, cwd=self.dir, env=self.env(extra), stdin=subprocess.DEVNULL,
                           stdout=sys.stderr.fileno(), stderr=sys.stderr.fileno(), timeout=timeout)
        return p.returncode, ""

    def copy_only(self, folder, names):
        """A folder in the work folder with only these files of folder."""
        d = tempfile.mkdtemp(prefix="up-", dir=self.dir)
        for n in names:
            shutil.copyfile(os.path.join(folder, n), os.path.join(d, n))
        return d


def main(adapter):
    """Run one call of an adapter. adapter has NAME, VERSION, TOOL_TESTED,
    SETTINGS ({key: (type, default)}), CAN, and inspect, up and status
    functions of (req, work)."""
    work = None
    _contract[:] = [getattr(adapter, "CONTRACT", CONTRACT), getattr(adapter, "OPS", OPS)]
    try:
        req = read_request(adapter.SETTINGS)
        op = req["op"]
        if op == "describe":
            d = {"name": adapter.NAME, "version": adapter.VERSION, "tool_tested": adapter.TOOL_TESTED,
                 "settings": {k: {"type": t, "default": v} for k, (t, v) in adapter.SETTINGS.items()}}
            d.update(adapter.DESCRIBE if hasattr(adapter, "DESCRIBE") else {"can": adapter.CAN})
            out(d)
            return 0
        work = Work()
        out(getattr(adapter, op)(req, work))
        return 0
    except Fail as e:
        print("%s adapter: %s" % (adapter.NAME, e), file=sys.stderr)
        return 1
    except subprocess.TimeoutExpired:
        print("%s adapter: the tool did not finish in time" % adapter.NAME, file=sys.stderr)
        return 1
    except (OSError, ValueError, TypeError, KeyError, AttributeError) as e:
        print("%s adapter failed: %s" % (adapter.NAME, e.__class__.__name__), file=sys.stderr)
        return 2
    finally:
        if work:
            work.close()


def self_uid():
    """The uid that may own a file besides root: the user that runs the
    adapter. In tests (not as root), PULLGATE_RECIPE_TEST_UID changes it,
    as in lib/common.sh."""
    u = os.getuid()
    if u != 0 and os.environ.get("PULLGATE_RECIPE_TEST_UID", "").isdigit():
        u = int(os.environ["PULLGATE_RECIPE_TEST_UID"])
    return u


def safe_parents(path):
    """path and every folder above it: real folders of root (or the user
    that runs this), not writable by group or others; above the leaf, a
    folder writable by all only with the sticky bit and of root (like
    /tmp). The checks of DESIGN.md section 4, as pg_safe_parents."""
    if not path.startswith("/"):
        raise Fail("%s is not an absolute path. Fix: use an absolute path" % path)
    p, leaf = path, True
    while True:
        st = os.lstat(p)
        if stat.S_ISLNK(st.st_mode):
            raise Fail("%s is a symlink. Fix: use a path with no symlink" % p)
        if not stat.S_ISDIR(st.st_mode):
            raise Fail("%s is not a folder. Fix: make it a folder of root with mode 0755" % p)
        if st.st_uid not in (0, self_uid()):
            raise Fail("%s is owned by uid %d, not by root. Fix: chown root:root %s" % (p, st.st_uid, p))
        if st.st_mode & 0o022 and (leaf or not st.st_mode & 0o1000 or st.st_uid != 0):
            raise Fail("%s can be written by group or others (mode %o). Fix: chmod go-w %s" % (p, st.st_mode & 0o7777, p))
        if p == "/":
            return
        p, leaf = os.path.dirname(p), False


def load_lib():
    """Put the shared lib/ of the recipe on the path (the build copies it
    next to adapters/)."""
    here = os.path.dirname(os.path.realpath(__file__))
    sys.path.insert(0, os.path.join(os.path.dirname(here), "lib"))
