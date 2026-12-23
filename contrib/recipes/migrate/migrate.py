"""The data side of the migrate recipe of pullgate.

It calls the migration adapter (README.md of the recipe, "The adapter
contract") and keeps the rules that are the same for every adapter: an
applied migration never changes or goes, the order, the fixed lines of the
question. It knows no migration tool and no SQL. The shell scripts of the
recipe call it. Run it with python3 -I.

  migrate.py prepare  [--kind backup] --adapter A [--sha256 S] --settings-json F --out PLAN
                      [--old-tool-path P] [--old-json F]
                      (prints the programs of the settings, one a line)
  migrate.py rules    --plan PLAN --dir D --tree T [--old T] [--allow-out-of-order] [--allow-repeatable-changes]
  migrate.py summary  --plan PLAN --dir D --tree T [--old T] --backup KIND [...]
  migrate.py approved --plan PLAN --dir D --tree T [--old T] [...]     (the IDs to run, as JSON)
  migrate.py up       --plan PLAN --approved F --migrations M --url-file U [--first-apply]
                      (exit 4: refused, 5: uncertain)
  migrate.py status   --plan PLAN --migrations M --url-file U             (exit 1: not clean)
  migrate.py backup   --backup-plan P --url-file U --instance N --sha S --since T --state DIR [--location-file F]
                      (create, verify, the receipt, prune; prints the report lines)
  migrate.py relevant --dir D --changed LIST                               (exit 3: no)
  migrate.py url      --file F --part host|port|user|password|db|path|nopass|pg:VAR
  migrate.py config   --file F                         (on_failure and mode of an instance config)
"""

import argparse
import hashlib
import json
import os
import re
import stat
import subprocess
import sys
import urllib.parse

sys.path.insert(0, os.path.join(os.path.dirname(os.path.realpath(__file__)), "lib"))
import dburl  # noqa: E402
import sqlwarn  # noqa: E402
from warnlines import ROOT, warn_lines  # noqa: E402

CONTRACT = "pullgate-migrate-adapter/1"
BACKUP_CONTRACT = "pullgate-migrate-backup/1"
# The old form of the backup settings (top-level keys) and their names in
# [backup_settings].
OLD_BACKUP_KEYS = {"backup_dir": "backup_dir", "backup_keep": "keep", "min_free_mib": "min_free_mib", "pg_dump": "pg_dump",
                   "mysqldump": "mysqldump", "sqlite3": "sqlite3", "backup_command": "command"}
MAX_FILE = 1 << 20
MAX_FILES = 10000
MAX_RESULT = 4 << 20
MAX_LINE = 1000
MAX_LINES = 5000
# The ranks of the fixed WARN: lines: before each rank of lib/warnlines.py.
FIXED = -3
CALL_TIMEOUT = 300
TYPES = {"string": str, "program": str, "bool": bool, "int": int, "list": list, "argv": list}
HEX64 = re.compile(r"^[0-9a-f]{64}$")
SHIPPED = re.compile(r"^[a-z0-9][a-z0-9-]*$")


class Refuse(Exception):
    """A rule of the recipe refuses the commit."""


LAST_ERR = [""]  # the last line that the adapter wrote to stderr


class AdapterError(Exception):
    """The adapter crashed, timed out, or gave a result that is not valid."""


def listing(tree, d):
    """{name: bytes} of the migration folder of a tree. Symlinks, folders
    and large files are refused."""
    if not tree:
        return {}
    parts = [p for p in d.split("/") if p not in ("", ".")]
    if not parts or ".." in parts or d.startswith("/"):
        raise Refuse("migrations_dir %r must be a relative folder in the repo" % d)
    p = tree
    for part in parts:
        p = os.path.join(p, part)
        if os.path.islink(p):
            raise Refuse("%s is a symlink in the repo" % d)
    if not os.path.isdir(p):
        return {}
    out = {}
    names = sorted(os.listdir(p))
    if len(names) > MAX_FILES:
        raise Refuse("%s has more than %d files" % (d, MAX_FILES))
    for n in names:
        f = os.path.join(p, n)
        st = os.lstat(f)
        if stat.S_ISLNK(st.st_mode):
            raise Refuse("%s/%s is a symlink; migrations must be plain files" % (d, n))
        if stat.S_ISDIR(st.st_mode):
            raise Refuse("%s/%s is a folder; the migrations folder holds only files" % (d, n))
        if not stat.S_ISREG(st.st_mode):
            raise Refuse("%s/%s is not a regular file" % (d, n))
        if st.st_size > MAX_FILE:
            raise Refuse("%s/%s is larger than 1 MiB" % (d, n))
        with open(f, "rb") as fh:
            out[n] = fh.read(MAX_FILE + 1)
    return out


def _no_dupes(pairs):
    d = {}
    for k, v in pairs:
        if k in d:
            raise ValueError("a key twice")
        d[k] = v
    return d


def _bad_constant(c):
    raise ValueError("NaN or Infinity")


def strict_json(raw, what):
    try:
        doc = json.loads(raw.decode("utf-8"), object_pairs_hook=_no_dupes, parse_constant=_bad_constant)
    except (ValueError, UnicodeDecodeError):
        raise AdapterError("%s is not valid JSON" % what)
    if not isinstance(doc, dict):
        raise AdapterError("%s is not a JSON object" % what)
    return doc


def clean(s):
    """One line of text: control characters become "?", and it is cut."""
    s = "".join("?" if ord(ch) < 32 or ord(ch) == 127 else ch for ch in s)
    return s[:MAX_LINE]


def sha256_file(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 16), b""):
            h.update(chunk)
    return h.hexdigest()


def call(plan, op, payload, url=None, timeout=CALL_TIMEOUT):
    """One call of the adapter: (exit code, result or None). The SHA-256 of
    the adapter file is checked before each call. The database URL goes
    only to up and status, in PULLGATE_DB_URL, never in argv."""
    if plan.get("sha256") and sha256_file(plan["file"]) != plan["sha256"]:
        k = plan.get("sha_key", "adapter_sha256")
        raise AdapterError("the SHA-256 of the adapter %s is not %s in the settings. Fix: check the file; if it is the version you want, set %s to its sha256sum" % (plan["file"], k, k))
    contract = plan.get("contract", CONTRACT)
    req = {"contract": contract, "op": op, "settings": plan.get("settings", {})}
    req.update(payload)
    env = {k: v for k, v in os.environ.items() if k != "PULLGATE_DB_URL"}
    if url is not None:
        env["PULLGATE_DB_URL"] = url
    try:
        p = subprocess.Popen(plan["argv"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env)
    except OSError as e:
        raise AdapterError("the adapter %s did not start (%s)" % (plan["file"], e.__class__.__name__))
    try:
        stdout, stderr = p.communicate(json.dumps(req).encode(), timeout=timeout)
    except subprocess.TimeoutExpired:
        p.kill()
        p.communicate()
        raise AdapterError("the adapter did not finish %s in %d seconds" % (op, timeout))
    # The adapter's own lines go on to stderr (the log of the apply); the
    # last one is kept as the reason of a failure.
    # The end is kept, where the reason is; it always ends with a newline,
    # so the next line of migrate.py is a line of its own.
    text = stderr[-65536:].decode("utf-8", "replace")
    if text and not text.endswith("\n"):
        text += "\n"
    sys.stderr.write(text)
    sys.stderr.flush()
    lines = [x for x in text.splitlines() if x.strip()]
    LAST_ERR[0] = lines[-1].strip() if lines else ""
    if len(stdout) > MAX_RESULT:
        raise AdapterError("the result of %s is larger than 4 MiB" % op)
    try:
        doc = strict_json(stdout, "the result of %s" % op)
    except AdapterError:
        if p.returncode != 0:
            return p.returncode, None
        raise
    keys = list(doc)
    if not keys or keys[0] != "contract" or doc["contract"] != contract:
        raise AdapterError("the result of %s does not start with \"contract\": %s" % (op, json.dumps(contract)))
    return p.returncode, doc


def need(cond, what):
    if not cond:
        raise AdapterError("the result is not valid: %s" % what)


def check_list(doc, key, kind=str):
    v = doc.get(key, [])
    need(isinstance(v, list) and all(isinstance(x, kind) for x in v), "%s must be a list" % key)
    return v


def prepare(a):
    """Find the adapter (a migration adapter, or with --kind backup a backup
    adapter), ask its describe, and check the settings."""
    backup = a.kind == "backup"
    key, folder, table = ("backup", "backups", "[backup_settings]") if backup else ("adapter", "adapters", "[adapter_settings]")
    if a.adapter.startswith("/"):
        if not HEX64.match(a.sha256 or ""):
            raise Refuse("%s is a path (%s), so %s_sha256 must be its SHA-256 (64 hex digits). Fix: set %s_sha256 to the first field of sha256sum %s" % (key, a.adapter, key, key, a.adapter))
        plan = {"file": a.adapter, "argv": [a.adapter], "sha256": a.sha256}
    elif SHIPPED.match(a.adapter):
        f = os.path.join(a.recipe, folder, a.adapter)
        if not os.path.isfile(f) or os.path.islink(f):
            shipped = sorted(n for n in os.listdir(os.path.join(a.recipe, folder)) if SHIPPED.match(n))
            raise Refuse("%s %r is not shipped in the recipe (%s). Fix: set %s to one of them, or to the absolute path of an outside adapter" % (key, a.adapter, ", ".join(shipped), key))
        if a.sha256 and not HEX64.match(a.sha256):
            raise Refuse("%s_sha256 is not 64 hex digits. Fix: set it to the first field of sha256sum %s, or remove it" % (key, f))
        plan = {"file": f, "argv": [a.python, "-I", "-B", f], "sha256": a.sha256 or ""}
    else:
        raise Refuse("%s %r is not a name of a shipped adapter or an absolute path. Fix: set %s to a shipped one, or to the absolute path of an outside adapter" % (key, a.adapter, key))
    plan["contract"] = BACKUP_CONTRACT if backup else CONTRACT
    plan["sha_key"] = key + "_sha256"
    rc, d = call(plan, "describe", {})
    if rc != 0 or d is None:
        raise AdapterError("describe of the adapter %s failed (exit %d, see above)" % (plan["file"], rc))
    need(isinstance(d.get("name"), str) and isinstance(d.get("version"), str), "describe needs name and version")
    spec = d.get("settings", {})
    need(isinstance(spec, dict) and all(isinstance(v, dict) and v.get("type") in TYPES for v in spec.values()), "describe settings")
    if backup:
        what = d.get("backup", {})
        need(isinstance(what, dict) and what.get("kind") in ("file", "remote") and isinstance(what.get("scope"), str), "describe backup")
        plan["backup"] = what
    else:
        can = d.get("can", {})
        need(isinstance(can, dict) and isinstance(can.get("out_of_order"), bool) and isinstance(can.get("repeatable"), bool), "describe can")
        plan["can"] = can
    with open(a.settings_json, "rb") as f:
        given = json.loads(f.read().decode("utf-8"))
    if a.old_tool_path and not given:
        # The old form of the settings: tool_path at the top.
        if "tool_path" in spec:
            given = {"tool_path": a.old_tool_path}
    if a.old_json and not given:
        # The old form of the backup settings: keys at the top, one file
        # each in the folder --old-json.
        for k, new in OLD_BACKUP_KEYS.items():
            p = os.path.join(a.old_json, k)
            if new not in spec or not os.path.isfile(p):
                continue
            with open(p) as f:
                v = f.read().rstrip("\n")
            if v == "":
                continue
            given[new] = int(v) if k in ("backup_keep", "min_free_mib") else (v.split("\n") if k == "backup_command" else v)
    settings = {}
    for k, v in given.items():
        if k not in spec:
            raise Refuse("%s has the key %r, which the adapter %s does not take (it takes: %s). Fix: remove it" % (table, k, d["name"], ", ".join(sorted(spec)) or "none"))
        t = spec[k]["type"]
        if not isinstance(v, TYPES[t]) or (t == "int" and isinstance(v, bool)):
            raise Refuse("%s %s must be of type %s. Fix: correct it" % (table, k, t))
        settings[k] = v
    for k, s in spec.items():
        if k not in settings and "default" in s:
            settings[k] = s["default"]
    plan.update(settings=settings, name=clean(d["name"]), version=clean(d["version"]))
    with open(a.out, "w") as f:
        json.dump(plan, f)
    for k in sorted(settings):
        t, v = spec[k]["type"], settings[k]
        if t == "argv":
            if not v:
                continue
            v = v[0]
        if t in ("program", "argv"):
            if not isinstance(v, str) or not v.startswith("/") or "\n" in v:
                raise Refuse("%s %s must be an absolute path (for a list: its first word). Fix: set the full path" % (table, k))
            print("%s %s" % (k, v))


def load_plan(path):
    with open(path) as f:
        return json.load(f)


def check_migrations(doc, key, files, d):
    """The migrations of an inspect result, checked: the files are files
    of the folder, with their real SHA-256."""
    ms = doc.get(key, [])
    need(isinstance(ms, list), key)
    ids = set()
    for m in ms:
        need(isinstance(m, dict), "a migration is an object")
        mid = m.get("id")
        need(isinstance(mid, str) and mid and len(mid) <= 200 and clean(mid) == mid and mid not in ids, "an id is empty, too long or twice")
        ids.add(mid)
        need(isinstance(m.get("version"), str), "version of %s" % mid)
        need(m.get("kind") in ("sql", "data", "code"), "kind of %s" % mid)
        need(m.get("run") in ("once", "repeatable"), "run of %s" % mid)
        fs = m.get("files")
        need(isinstance(fs, list) and fs, "files of %s" % mid)
        for f in fs:
            need(isinstance(f, dict) and isinstance(f.get("path"), str) and isinstance(f.get("sha256"), str), "a file of %s" % mid)
            if f["path"] not in files:
                raise AdapterError("the adapter names %s/%s, which is not a file of the folder" % (d, clean(f["path"])))
            if hashlib.sha256(files[f["path"]]).hexdigest() != f["sha256"]:
                raise AdapterError("the adapter gives a wrong SHA-256 for %s/%s" % (d, f["path"]))
    return ms


def digest(m):
    return hashlib.sha256("\n".join("%s %s" % (f["path"], f["sha256"]) for f in sorted(m["files"], key=lambda f: f["path"])).encode()).hexdigest()


def rules(plan, a):
    """Every rule of check: (the approved migrations, the recipe's
    warnings for warn_lines, the adapter's question lines)."""
    d = a.dir
    new_files = listing(a.tree, d)
    old_files = listing(a.old, d) if a.old else {}
    rc, doc = call(plan, "inspect", {"tree": a.tree, "old_tree": a.old or "", "dir": d, "allow_out_of_order": a.allow_out_of_order})
    if rc != 0 or doc is None:
        raise AdapterError("inspect of the adapter %s failed (exit %d, see above)" % (plan["name"], rc))
    new = check_migrations(doc, "migrations", new_files, d)
    old = check_migrations(doc, "old_migrations", old_files, d) if a.old else []
    refusals = check_list(doc, "refusals")
    question = check_list(doc, "question")
    other = check_list(doc, "other_files")
    if not refusals:
        # Every file of the folder is a file of a migration, or one that
        # the adapter names as not a migration (like atlas.sum): a file
        # that the adapter skips could still run in the tool.
        covered = set(other) | {f["path"] for m in new for f in m["files"]}
        left = sorted(set(new_files) - covered)
        if left:
            raise AdapterError("the adapter does not account for %s/%s (not a migration file, and not in other_files)" % (d, clean(left[0])))
    need(len(question) <= MAX_LINES and len(refusals) <= MAX_LINES, "too many lines")
    if refusals:
        raise Refuse("\n".join(clean(r) for r in refusals))
    seen = {}
    for m in new:
        if m["run"] == "once":
            if m["version"] in seen:
                raise Refuse("%s/%s and %s have the same version %s; give each migration its own version" % (d, seen[m["version"]], m["files"][0]["path"], clean(m["version"])))
            seen[m["version"]] = m["files"][0]["path"]
    can = plan["can"]
    if a.allow_out_of_order and not can["out_of_order"]:
        raise Refuse("allow_out_of_order = true, but the adapter %s cannot run an older migration (its describe says out_of_order = false). Fix: set allow_out_of_order = false" % plan["name"])
    by_id = {m["id"]: (i, m) for i, m in enumerate(new)}
    warn, changed, top = [], [], -1
    for m in old:
        first = m["files"][0]["path"]
        if m["id"] not in by_id:
            raise Refuse("%s/%s was in the applied commit and is gone. Applied migrations are history: add a new file instead" % (d, first))
        i, n = by_id[m["id"]]
        if m["run"] == "once":
            top = max(top, i)
        was = {f["path"]: f["sha256"] for f in m["files"]}
        now = {f["path"]: f["sha256"] for f in n["files"]}
        if was == now:
            continue
        if m["run"] == "repeatable" and n["run"] == "repeatable":
            if not a.allow_repeatable_changes:
                raise Refuse("%s/%s is a repeatable migration that was applied and changed. Fix: set allow_repeatable_changes = true in the settings to allow it, or add a new file instead" % (d, first))
            warn.append((FIXED + 2, "the repeatable migration %s changed (sha256 %s, was %s): it runs again" % (n["id"], digest(n)[:16], digest(m)[:16]),
                         "changed repeatable migrations, which run again", n["id"]))
            changed.append(n["id"])
            continue
        for p in sorted(was):
            if p not in now:
                raise Refuse("%s/%s was in the applied commit and is gone. Applied migrations are history: add a new file instead" % (d, p))
        p = next((p for p in sorted(now) if was.get(p) != now[p]), first)
        raise Refuse("%s/%s was in the applied commit and changed. Applied migrations are history: add a new file instead" % (d, p))
    old_ids = {m["id"] for m in old}
    approved = []
    for i, m in enumerate(new):
        if m["id"] in changed:
            approved.append(m)
            continue
        if m["id"] in old_ids:
            continue
        if m["run"] == "once" and i < top and not (a.allow_out_of_order and can["out_of_order"]):
            raise Refuse("%s/%s is older than the newest applied migration; it would run out of order. Fix: give it a newer version, or set allow_out_of_order = true" % (d, m["files"][0]["path"]))
        approved.append(m)
    return approved, warn, [clean(q) for q in question]


def summary(plan, a):
    approved, warn, question = rules(plan, a)
    # The fixed lines first, in this order; no adapter can remove them.
    first = []
    if a.backup == "none":
        w = "no backup before this migration (backup = \"none\")"
        first.append((FIXED, w, w, ""))
    code = sum(1 for m in approved if m["kind"] == "code")
    if code:
        w = "%d code migration%s: pullgate does not check what %s" % (code, "" if code == 1 else "s", "it does" if code == 1 else "they do")
        first.append((FIXED + 1, w, w, ""))
    text = preview(a) if a.backup != "none" else []
    backup = [q[len("WARN: "):] for q in text if q.startswith("WARN: ")]
    # Then those of the adapters, the worst first.
    out = warn_lines(first + warn + [(ROOT, q, "warnings of the backup", q) for q in backup] + [sqlwarn.warning(q[len("WARN: "):]) for q in question if q.startswith("WARN: ")])
    out += [q for q in question if not q.startswith("WARN: ")]
    out += [q for q in text if not q.startswith("WARN: ")]
    out.append("A failed migration is held, never rolled back: fix it forward, or restore the backup by hand.")
    for line in out:
        print(line)


def preview(a):
    """The backup adapter's text for the question (no database)."""
    bplan = load_plan(a.backup_plan)
    rc, doc = call(bplan, "preview", {"instance": a.instance})
    if rc != 0 or doc is None:
        raise AdapterError("preview of the backup adapter %s failed (exit %d, see above)" % (bplan["name"], rc))
    q = check_list(doc, "question")
    need(0 < len(q) <= 20, "preview needs 1 to 20 lines")
    return [clean(x) for x in q]


SECRET_RX = re.compile(r"://[^/@\s:]*:[^/@\s]*@|(?i:bearer\s)|(?i:(token|signature|sig|x-amz-[a-z-]+|password|passwd|secret|api_?key|access_?key)\s*[=:])")


def secret_in(doc, url, public=()):
    """True when a receipt holds the database URL, its password, or what
    looks like a token: the receipt goes to the owner's chat."""
    try:
        pw = dburl.part(url, "password")
    except ValueError:
        pw = ""
    try:
        raw = urllib.parse.urlsplit(url).password or ""
    except ValueError:
        raw = ""
    text = json.dumps(doc, ensure_ascii=False)
    plain = []

    def walk(x):
        if isinstance(x, str):
            plain.append(x)
        elif isinstance(x, list):
            for y in x:
                walk(y)
        elif isinstance(x, dict):
            for k, y in x.items():
                plain.append(k)
                walk(y)
    walk(doc)
    for s in plain + [text]:
        if url and url in s:
            return True
        if any(len(p) >= 3 and p not in public and p in s for p in (pw, raw)):
            return True
        if SECRET_RX.search(s):
            return True
    return False


def reason(url, plan, instance):
    """The last line of the adapter, for the error of the apply: only when
    the whole line holds no secret."""
    x = LAST_ERR[0]
    if not x:
        return "see the log of the apply"
    if secret_in(x, url, public(url, plan, instance)):
        return "see the log of the apply (the last line of the adapter is not shown: it may hold a secret)"
    return clean(x)


def public(url, plan, instance):
    """Words that a receipt may hold even when the password is one of them:
    the parts of the URL besides the password, the names, and the folders
    of the settings. A weak password like "postgres" is not told apart
    from them."""
    out = {instance or "", plan.get("name", ""), "pullgate", "backups", "var", "lib"}
    for k in ("user", "host", "port", "db"):
        try:
            out.add(dburl.part(url, k) or "")
        except ValueError:
            pass
    out.add(url.split(":", 1)[0])
    for v in plan.get("settings", {}).values():
        if isinstance(v, str) and v.startswith("/"):
            out.update(v.split("/"))
    out.discard("")
    return out


def backup(a):
    """create, then verify, before any migration; the receipt goes into the
    report and the state of the recipe; then prune. Prints the report lines;
    the location of a file backup goes to --location-file."""
    bplan = load_plan(a.backup_plan)
    url = read_url(a.url_file)
    since = int(a.since)
    base = {"instance": a.instance, "sha": a.sha}
    rc, doc = call(bplan, "create", base, url=url, timeout=None)
    if rc != 0 or doc is None:
        raise AdapterError("create of the backup adapter %s failed (exit %d): %s" % (bplan["name"], rc, reason(url, bplan, a.instance)))
    r = doc.get("receipt")
    need(isinstance(r, dict) and all(isinstance(r.get(k), str) and r.get(k) for k in ("id", "kind", "location", "covers", "time")), "the receipt needs id, kind, location, covers and time")
    need(r["kind"] in ("file", "remote") and isinstance(r.get("restore"), list) and all(isinstance(x, str) for x in r["restore"]), "the receipt kind or restore")
    if secret_in(r, url, public(url, bplan, a.instance)):
        raise AdapterError("the receipt of the backup holds a secret (the database URL, its password, or a token), so it is not written to the report. Fix: the backup adapter must leave secrets out of its receipt")
    rc, v = call(bplan, "verify", dict(base, receipt=r, since=since), url=url)
    if rc != 0 or v is None or v.get("result") != "ok":
        raise AdapterError("verify of the backup %s failed (exit %d): the backup is not complete or does not cover the database: %s" % (clean(r["location"]), rc, reason(url, bplan, a.instance)))
    with open(os.path.join(a.state, "receipts.jsonl"), "a") as f:
        f.write(json.dumps(dict(r, sha=a.sha)) + "\n")
    if a.location_file:
        with open(a.location_file, "w") as f:
            f.write(clean(r["location"]))
    print("backup: %s" % clean(r["location"]))
    print("backup covers: %s (%s)" % (clean(r["covers"]), clean(r["time"])))
    for x in r["restore"][:5]:
        print("restore: %s" % clean(x))
    try:
        rc, p = call(bplan, "prune", dict(base, receipt=r))
        if rc != 0 or p is None or p.get("result") != "ok":
            print("WARN: prune of the old backups failed (exit %d); the backup above is fine" % rc)
    except AdapterError as e:
        print("WARN: prune of the old backups failed: %s" % clean(str(e)))


def approved_ids(plan, a):
    approved, _, _ = rules(plan, a)
    print(json.dumps([m["id"] for m in approved]))


def read_url(path):
    with open(path, "r") as f:
        return f.read(4096).strip()


def up(plan, a):
    """0: done; 4: refused before any change; 5: uncertain (the database
    may have changed). The last line of stderr is the reason."""
    with open(a.approved) as f:
        ids = json.load(f)
    try:
        rc, doc = call(plan, "up", {"migrations": a.migrations, "approved": ids, "first_apply": a.first_apply}, url=read_url(a.url_file), timeout=None)
    except AdapterError as e:
        print("%s" % e, file=sys.stderr)
        return 5
    if doc is not None and doc.get("result") == "refused" and isinstance(doc.get("reason"), str):
        print("the adapter %s refused before any change: %s" % (plan["name"], clean(doc["reason"])), file=sys.stderr)
        return 4
    if rc != 0 or doc is None or doc.get("result") != "ok":
        print("the adapter %s failed in up (exit %d)" % (plan["name"], rc), file=sys.stderr)
        return 5
    ran = doc.get("ran", [])
    report = doc.get("report", [])
    if not isinstance(ran, list) or not isinstance(report, list) or not all(isinstance(x, str) for x in ran + report):
        print("the adapter %s gave a result of up that is not valid" % plan["name"], file=sys.stderr)
        return 5
    stray = [x for x in ran if x not in ids]
    if stray:
        print("the adapter %s ran %s, which was not approved" % (plan["name"], clean(", ".join(stray))), file=sys.stderr)
        return 5
    for x in ids:
        print("migrated %s" % x if x in ran else "already applied: %s" % x)
    for line in report[:50]:
        print(clean(line))
    return 0


def status(plan, a):
    try:
        rc, doc = call(plan, "status", {"migrations": a.migrations}, url=read_url(a.url_file))
    except AdapterError as e:
        print("%s" % e, file=sys.stderr)
        return 1
    st = doc.get("status") if doc else None
    reason = doc.get("reason", "") if doc else ""
    if rc != 0 or st not in ("clean", "pending", "running", "dirty", "failed", "unknown") or not isinstance(reason, str):
        print("the status of the adapter %s is not valid (exit %d)" % (plan["name"], rc), file=sys.stderr)
        return 1
    if st != "clean":
        print("%s (status: %s)" % (clean(reason) or "the database is not clean", st), file=sys.stderr)
        return 1
    return 0


def relevant(d, changed):
    d = os.path.normpath(d)
    with open(changed, "rb") as f:
        names = [os.path.normpath(n.decode("utf-8", "surrogateescape")) for n in f.read().split(b"\0") if n]
    return any(n == d or n.startswith(d + "/") for n in names)


def instance_config(path):
    """"ON_FAILURE MODE" of an instance config ("-" for a key that is not
    set). With no tomllib (Python before 3.11), a key written in any other
    form than key = "value" gives "?": apply refuses it."""
    with open(path, "rb") as f:
        data = f.read(1 << 20)
    try:
        import tomllib
    except ImportError:
        tomllib = None
    if tomllib:
        try:
            doc = tomllib.loads(data.decode("utf-8"))
        except (tomllib.TOMLDecodeError, UnicodeDecodeError):
            print("? ?")
            return
        vals = [doc.get("on_failure", "-"), doc.get("mode", "-")]
        print(" ".join(v if isinstance(v, str) and re.match(r"^[a-z-]+$", v) else "?" for v in vals))
        return
    vals = {"on_failure": "-", "mode": "-"}
    for line in data.decode("utf-8", "replace").splitlines():
        s = line.strip()
        if s.startswith("["):
            break
        for k in vals:
            if k in s:
                m = re.match(r'^%s\s*=\s*"([a-z-]+)"\s*(#.*)?$' % k, s)
                vals[k] = m.group(1) if m else "?"
    print("%s %s" % (vals["on_failure"], vals["mode"]))


def main(argv):
    ap = argparse.ArgumentParser()
    ap.add_argument("cmd")
    ap.add_argument("--dir", default="migrations")
    ap.add_argument("--tree")
    ap.add_argument("--old", default="")
    ap.add_argument("--changed")
    ap.add_argument("--backup", default="")
    ap.add_argument("--file")
    ap.add_argument("--part")
    ap.add_argument("--allow-out-of-order", action="store_true")
    ap.add_argument("--allow-repeatable-changes", action="store_true")
    ap.add_argument("--first-apply", action="store_true")
    ap.add_argument("--kind", default="migration")
    ap.add_argument("--old-json", default="")
    ap.add_argument("--backup-plan", default="")
    ap.add_argument("--instance", default="")
    ap.add_argument("--sha", default="")
    ap.add_argument("--since", default="0")
    ap.add_argument("--state", default="")
    ap.add_argument("--location-file", default="")
    ap.add_argument("--adapter", default="")
    ap.add_argument("--sha256", default="")
    ap.add_argument("--settings-json")
    ap.add_argument("--old-tool-path", default="")
    ap.add_argument("--out")
    ap.add_argument("--plan")
    ap.add_argument("--approved")
    ap.add_argument("--migrations")
    ap.add_argument("--url-file")
    a = ap.parse_args(argv)
    a.recipe = os.path.dirname(os.path.realpath(__file__))
    a.python = sys.executable
    try:
        if a.cmd == "prepare":
            prepare(a)
        elif a.cmd == "rules":
            rules(load_plan(a.plan), a)
        elif a.cmd == "summary":
            summary(load_plan(a.plan), a)
        elif a.cmd == "backup":
            backup(a)
        elif a.cmd == "approved":
            approved_ids(load_plan(a.plan), a)
        elif a.cmd == "up":
            return up(load_plan(a.plan), a)
        elif a.cmd == "status":
            return status(load_plan(a.plan), a)
        elif a.cmd == "relevant":
            return 0 if relevant(a.dir, a.changed) else 3
        elif a.cmd == "url":
            print(dburl.part(read_url(a.file), a.part))
        elif a.cmd == "config":
            instance_config(a.file)
        else:
            print("migrate.py: unknown command %s" % a.cmd, file=sys.stderr)
            return 2
    except Refuse as e:
        for line in str(e).splitlines():
            print("refused: %s" % line, file=sys.stderr)
        return 1
    except AdapterError as e:
        print("migrate.py %s: %s. Nothing was changed." % (a.cmd, e), file=sys.stderr)
        return 1
    except (OSError, ValueError, TypeError, AttributeError, KeyError) as e:
        print("migrate.py %s failed: %s" % (a.cmd, e.__class__.__name__), file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
