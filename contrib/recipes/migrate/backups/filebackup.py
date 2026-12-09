"""The shared code of the backup adapters that the migrate recipe of
pullgate ships, for a backup into one local file (README.md of the recipe,
"The backup contract"). Each adapter (postgres, mysql, sqlite, command)
brings its dump, what it covers, a check of a finished file, and how to
restore it."""

import os
import re
import sys
import time

sys.path.insert(0, os.path.join(os.path.dirname(os.path.dirname(os.path.realpath(__file__))), "adapters"))
import kit  # noqa: E402

kit.load_lib()
import dburl  # noqa: E402

CONTRACT = kit.BACKUP_CONTRACT
OPS = kit.BACKUP_OPS
COMMON = {"backup_dir": ("string", ""), "keep": ("int", 5), "min_free_mib": ("int", 1024)}
NAME_RX = re.compile(r"^\d{8}-\d{6}-[0-9a-f]{12}(-\d+)?$")
INSTANCE = re.compile(r"^[a-z0-9][a-z0-9-]*$")
SHA = re.compile(r"^[0-9a-f]{40}([0-9a-f]{24})?$")


def describe(scope):
    return {"backup": {"kind": "file", "scope": scope, "point": "one point in time"}}


def folder(req):
    name = req.get("instance", "")
    if not isinstance(name, str) or not INSTANCE.match(name):
        raise kit.Fail("instance is not an instance name")
    d = req["settings"]["backup_dir"] or "/var/backups/pullgate/" + name
    if not d.startswith("/"):
        raise kit.Fail("backup_dir in [backup_settings] is not an absolute path. Fix: use an absolute path")
    if "'" in d or '"' in d:
        raise kit.Fail("backup_dir in [backup_settings] holds a quote. Fix: use a path with no quote")
    return os.path.normpath(d)


def url():
    return kit.db_url()


def preview(a, req, work):
    s = req["settings"]
    return {"question": ["backup: %s, before the migration (%s; the last %d are kept in %s)" % (a.NAME, a.WHAT, max(1, s["keep"]), folder(req))]}


def create(a, req, work):
    d = folder(req)
    sha = req.get("sha", "")
    if not isinstance(sha, str) or not SHA.match(sha):
        raise kit.Fail("sha is not a commit SHA")
    if not os.path.isdir(d):
        os.makedirs(d, 0o700)
        os.chmod(d, 0o700)
    kit.safe_parents(d)
    mode = os.stat(d).st_mode & 0o777
    if mode & 0o077:
        raise kit.Fail("%s can be read by group or others (mode %o). Fix: chmod 0700 %s, and use a folder of its own for each instance" % (d, mode, d))
    st = os.statvfs(d)
    free = st.f_bavail * st.f_frsize // (1 << 20)
    need = req["settings"]["min_free_mib"]
    if free < need:
        raise kit.Fail("%s has %d MiB free, less than min_free_mib = %d. Fix: free some space, or lower min_free_mib in the backup settings" % (d, free, need))
    stamp = time.strftime("%Y%m%d-%H%M%S")
    out = os.path.join(d, "%s-%s" % (stamp, sha[:12]))
    n = 1
    while os.path.lexists(out):
        n += 1
        out = os.path.join(d, "%s-%s-%d" % (stamp, sha[:12], n))
    tmp = out + ".tmp"
    if os.path.lexists(tmp):
        os.unlink(tmp)
    old = os.umask(0o077)
    try:
        rc = a.dump(req, work, tmp)
    except BaseException:
        if os.path.lexists(tmp):
            os.unlink(tmp)
        raise
    finally:
        os.umask(old)
    if rc != 0:
        if os.path.lexists(tmp):
            os.unlink(tmp)
        raise kit.Fail("the backup (%s) failed (exit %d, see above)" % (a.NAME, rc))
    if not os.path.isfile(tmp) or os.path.islink(tmp) or os.path.getsize(tmp) == 0:
        if os.path.lexists(tmp):
            os.unlink(tmp)
        raise kit.Fail("the backup (%s) wrote no file" % a.NAME)
    os.chmod(tmp, 0o600)
    os.rename(tmp, out)
    return {"receipt": {"id": os.path.basename(out), "kind": "file", "location": out, "covers": a.covers(req),
                        "time": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(os.stat(out).st_mtime)),
                        "restore": a.restore(out)}}


def verify(a, req, work):
    r = req.get("receipt")
    since = req.get("since")
    if not isinstance(r, dict) or not isinstance(r.get("location"), str) or not isinstance(since, int):
        raise kit.Fail("verify needs a receipt with a location, and since")
    d = folder(req)
    p = r["location"]
    if os.path.dirname(p) != d or not NAME_RX.match(os.path.basename(p)):
        raise kit.Fail("the backup %s is not a backup of this instance in %s" % (p, d))
    try:
        st = os.lstat(p)
    except FileNotFoundError:
        raise kit.Fail("the backup %s does not exist: it was not finished" % p)
    import stat as st_
    if not st_.S_ISREG(st.st_mode) or st.st_size == 0:
        raise kit.Fail("the backup %s is not a finished file" % p)
    if st.st_mode & 0o077 or st.st_uid not in (0, kit.self_uid()):
        raise kit.Fail("the backup %s has the wrong owner or mode" % p)
    # A few minutes of skew: the clock of a network file system.
    if st.st_mtime < since - 300:
        raise kit.Fail("the backup %s is older than this apply" % p)
    want = a.covers(req)
    if r.get("covers") != want:
        raise kit.Fail("the backup %s covers %s, not %s" % (p, r.get("covers"), want))
    a.finished(p)
    return {"result": "ok"}


def prune(a, req, work):
    d = folder(req)
    if not os.path.isdir(d):
        return {"result": "ok", "removed": []}
    names = sorted((n for n in os.listdir(d) if NAME_RX.match(n) and os.path.isfile(os.path.join(d, n)) and not os.path.islink(os.path.join(d, n))), reverse=True)
    r = req.get("receipt")
    if not isinstance(r, dict) or not isinstance(r.get("location"), str):
        raise kit.Fail("prune needs the receipt of the new backup")
    mine = os.path.basename(r["location"]) if os.path.dirname(r["location"]) == d else ""
    gone = [n for n in names[max(1, req["settings"]["keep"]):] if n != mine]
    for n in gone:
        os.unlink(os.path.join(d, n))
    return {"result": "ok", "removed": gone}


def ops(a):
    """The ops of an adapter module a, for kit.main."""
    a.preview = lambda req, work: preview(a, req, work)
    a.create = lambda req, work: create(a, req, work)
    a.verify = lambda req, work: verify(a, req, work)
    a.prune = lambda req, work: prune(a, req, work)
    a.CONTRACT = CONTRACT
    a.OPS = OPS
