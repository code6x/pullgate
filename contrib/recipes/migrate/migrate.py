"""The data side of the migrate recipe of pullgate.

It reads migration file names and SQL text as data, and never connects to
a database. The shell scripts of the recipe call it; README.md of the
recipe says what each rule is for. Run it with python3 -I.

  migrate.py rules    --tool T --dir D --tree T [--old T] [--allow-out-of-order]
  migrate.py relevant --dir D --changed LIST                  (exit 3: no)
  migrate.py summary  --tool T --dir D --tree T [--old T] --backup KIND
  migrate.py new      --tool T --dir D --tree T [--old T]     (one name a line)
  migrate.py newest   --tool T --dir D --tree T               (the newest version)
  migrate.py url      --file F --part host|port|user|password|db|path
  migrate.py config   --file F                                (on_failure of an instance config)
"""

import argparse
import os
import re
import stat
import sys
import urllib.parse

MAX_FILE = 1 << 20
MAX_FILES = 10000
PATTERNS = {
    "dbmate": re.compile(r"^(\d{14})_[A-Za-z0-9_-]+\.sql$"),
    "golang-migrate": re.compile(r"^(\d+)_[A-Za-z0-9_-]+\.(up|down)\.sql$"),
    "atlas": re.compile(r"^(\d+)(?:_[A-Za-z0-9_-]+)?\.sql$"),
}
HINTS = {
    "dbmate": "YYYYMMDDHHMMSS_name.sql",
    "golang-migrate": "N_name.up.sql and N_name.down.sql",
    "atlas": "N_name.sql, listed in atlas.sum",
}
CONTRACT = re.compile(r"^\s*--\s*pullgate:\s*contract\s*$", re.I)


class Refuse(Exception):
    """A rule of the recipe refuses the commit."""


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


def version(tool, name):
    m = PATTERNS[tool].match(name)
    return int(m.group(1)) if m else None


def migrations(tool, files):
    """The files that run "up", by name."""
    out = []
    for n in sorted(files):
        if n == "atlas.sum":
            continue
        if tool == "golang-migrate" and n.endswith(".down.sql"):
            continue
        out.append(n)
    return out


def rules(tool, d, tree, old, allow_out_of_order):
    if tool not in PATTERNS:
        raise Refuse("tool %r is not dbmate, golang-migrate or atlas" % tool)
    if allow_out_of_order and tool != "dbmate":
        raise Refuse("allow_out_of_order = true works only with dbmate; %s would never run an older migration. Fix: set allow_out_of_order = false" % tool)
    new_f = listing(tree, d)
    old_f = listing(old, d) if old else {}
    for n, body in old_f.items():
        if n == "atlas.sum":
            continue
        if n not in new_f:
            raise Refuse("%s/%s was in the applied commit and is gone. Applied migrations are history: add a new file instead" % (d, n))
        if new_f[n] != body:
            raise Refuse("%s/%s was in the applied commit and changed. Applied migrations are history: add a new file instead" % (d, n))
    for n in new_f:
        if n == "atlas.sum" and tool == "atlas":
            continue
        if not PATTERNS[tool].match(n):
            raise Refuse("%s/%s does not match the names of %s (%s)" % (d, n, tool, HINTS[tool]))
    if tool == "golang-migrate":
        ups = {n[: -len(".up.sql")] for n in new_f if n.endswith(".up.sql")}
        downs = {n[: -len(".down.sql")] for n in new_f if n.endswith(".down.sql")}
        for n in sorted(ups ^ downs):
            raise Refuse("%s/%s has no %s file; golang-migrate needs both .up.sql and .down.sql" % (d, n, "down" if n in ups else "up"))
    if tool == "atlas" and new_f:
        if "atlas.sum" not in new_f:
            raise Refuse("%s has no atlas.sum. Fix: run atlas migrate hash" % d)
        lines = new_f["atlas.sum"].decode("utf-8", "replace").splitlines()
        listed = {ln.split()[0] for ln in lines[1:] if ln.strip()}
        files = {n for n in new_f if n != "atlas.sum"}
        if listed != files:
            raise Refuse("%s/atlas.sum and the files do not agree (%s). Fix: run atlas migrate hash" % (d, ", ".join(sorted(listed ^ files))))
    if old_f and not allow_out_of_order:
        old_v = [version(tool, n) for n in migrations(tool, old_f)]
        old_v = [v for v in old_v if v is not None]
        top = max(old_v) if old_v else -1
        for n in migrations(tool, new_f):
            if n not in old_f and version(tool, n) <= top:
                raise Refuse("%s/%s is older than the newest applied migration; it would run out of order. Fix: give it a newer version, or set allow_out_of_order = true" % (d, n))
    return new_f, old_f


def relevant(d, changed):
    d = os.path.normpath(d)
    with open(changed, "rb") as f:
        names = [os.path.normpath(n.decode("utf-8", "surrogateescape")) for n in f.read().split(b"\0") if n]
    return any(n == d or n.startswith(d + "/") for n in names)


TOKEN = re.compile(r"""
    (?P<line>--[^\n]*)
  | (?P<exec>/\*!)                       # a MySQL comment that runs: keep it
  | (?P<block>/\*.*?\*/)
  | (?P<str>STRPAT)
  | (?P<dollar>\$(?P<tag>[A-Za-z_][A-Za-z0-9_]*)?\$.*?\$(?P=tag)?\$)
  | (?P<ident>"(?:[^"]|"")*")
  | (?P<other>.)
""", re.S | re.X)


# Postgres takes a backslash as an escape only in E'...' strings; MySQL in
# every string. The summary reads the SQL both ways and warns for both.
TOKENS = {
    False: re.compile(TOKEN.pattern.replace("STRPAT", r"[Ee]'(?:[^'\\]|''|\\.)*'|[BbXxNn]?'(?:[^']|'')*'"), re.S | re.X),
    True: re.compile(TOKEN.pattern.replace("STRPAT", r"[EeBbXxNn]?'(?:[^'\\]|''|\\.)*'"), re.S | re.X),
}


def up_part(tool, sql):
    """The part of a file that runs up: dbmate keeps up and down in one
    file, and the recipe never runs down."""
    if tool == "dbmate":
        # The same pattern as dbmate itself: at the start of a line, in
        # lower case.
        m = re.search(r"^--\s*migrate:down(?:[ \t]*$|\s+\S+)", sql, re.M)
        if m:
            return sql[: m.start()]
    return sql


def statements(sql, backslash=False):
    """The SQL statements of a file, with comments and strings removed, in
    one pass, so a "--" in a string does not hide what follows."""
    out = []
    for m in TOKENS[backslash].finditer(sql):
        if m.group("line") or m.group("block"):
            out.append(" ")
        elif m.group("exec"):
            out.append(" ")
        elif m.group("str") or m.group("dollar"):
            out.append("''")
        else:
            out.append(m.group(0))
    text = "".join(out)
    return [s.strip() for s in text.split(";") if s.strip()]


# Statements that reach the host or other databases, not only the schema.
HOST_RISKS = [
    (r"\bATTACH\b", "ATTACH (another database file)"),
    (r"\bVACUUM\s+INTO\b", "VACUUM INTO (writes a file)"),
    (r"\bLOAD_EXTENSION\b", "load_extension"),
    (r"\bPRAGMA\b", "PRAGMA"),
    (r"\bCOPY\b", "COPY (files or programs)"),
    (r"\bPG_READ_(?:BINARY_)?FILE\b|\bPG_LS_DIR\b", "a function that reads host files"),
    (r"\bLO_(?:IMPORT|EXPORT)\b", "lo_import or lo_export"),
    (r"\bINTO\s+(?:OUT|DUMP)FILE\b", "INTO OUTFILE"),
    (r"\bLOAD\s+DATA\b", "LOAD DATA"),
    (r"\bCREATE\s+(?:OR\s+REPLACE\s+)?(?:TRUSTED\s+)?(?:PROCEDURAL\s+)?LANGUAGE\b", "CREATE LANGUAGE"),
    (r"\bALTER\s+SYSTEM\b", "ALTER SYSTEM"),
    (r"\b(?:CREATE|ALTER)\s+(?:ROLE|USER)\b|\bGRANT\b", "roles or grants"),
]
TEXT_RISKS = [(r"\bDROP\b", "DROP"), (r"\bTRUNCATE\b", "TRUNCATE"), (r"\bRENAME\b", "RENAME")] + HOST_RISKS


def raw_risks(sql):
    """Risky words anywhere in the text, also in comments and strings:
    fail closed, at the cost of a warning too many."""
    u = sql.upper()
    return [name for rx, name in TEXT_RISKS if re.search(rx, u)]


KIND_SECOND = {"TABLE", "INDEX", "VIEW", "SEQUENCE", "TYPE", "SCHEMA", "FUNCTION", "TRIGGER", "EXTENSION",
               "MATERIALIZED", "UNIQUE", "DATABASE", "COLUMN", "CONSTRAINT"}


def kind(stmt):
    words = re.findall(r"[A-Za-z_]+", stmt.upper())
    if not words:
        return "?"
    if len(words) > 1 and words[1] in KIND_SECOND:
        return "%s %s" % (words[0], words[1])
    return words[0]


def risks(stmt):
    u = " ".join(re.findall(r"[A-Za-z_]+|\S", stmt.upper()))
    out = []
    if re.search(r"\bDROP\b", u):
        out.append("DROP")
    if re.search(r"\bTRUNCATE\b", u):
        out.append("TRUNCATE")
    if re.search(r"\bRENAME\b", u):
        out.append("RENAME")
    if re.search(r"\bALTER\b.*\bTYPE\b", u):
        out.append("ALTER ... TYPE")
    first = u.split()[0] if u.split() else ""
    if first in ("DELETE", "UPDATE") and not re.search(r"\bWHERE\b", u):
        out.append("%s with no WHERE" % first)
    return out


def summary(tool, d, tree, old, backup):
    new_f = listing(tree, d)
    old_f = listing(old, d) if old else {}
    added = [n for n in migrations(tool, new_f) if n not in old_f]
    warn, lines = [], []
    if backup == "none":
        warn.append("WARN: no backup before this migration (backup = \"none\")")
    for n in added:
        sql = up_part(tool, new_f[n].decode("utf-8", "replace"))
        first = sql.split("\n", 1)[0]
        if CONTRACT.match(first):
            warn.append("WARN: %s is a contract step: it removes what the old app may still use" % n)
        counts, found = {}, []
        for s in statements(sql):
            k = kind(s)
            counts[k] = counts.get(k, 0) + 1
            for r in risks(s):
                if r not in found:
                    found.append(r)
        for s in statements(sql, backslash=True):
            for r in risks(s):
                if r not in found:
                    found.append(r)
        for r in raw_risks(sql):
            if r not in found:
                found.append(r)
        for r in found:
            warn.append("WARN: %s: %s" % (n, r))
        lines.append("+ %s: %s" % (n, ", ".join("%s %d" % (k, counts[k]) for k in sorted(counts)) or "no statements"))
    for w in warn:
        print(w)
    print("migrations: %d new in %s (%s)" % (len(added), d, tool))
    for line in lines:
        print(line)
    if backup != "none":
        print("backup: %s, before the migration" % backup)
    print("A failed migration is held, never rolled back: fix it forward, or restore the backup by hand.")


def new(tool, d, tree, old):
    new_f = listing(tree, d)
    old_f = listing(old, d) if old else {}
    for n in migrations(tool, new_f):
        if n not in old_f:
            print(n)


def newest(tool, d, tree):
    vs = [version(tool, n) for n in migrations(tool, listing(tree, d))]
    vs = [v for v in vs if v is not None]
    print(max(vs) if vs else 0)


# The query keys of a Postgres URL that pg_dump gets as libpq variables.
PG_QUERY = {"sslmode": "PGSSLMODE", "sslrootcert": "PGSSLROOTCERT", "sslcert": "PGSSLCERT", "sslkey": "PGSSLKEY",
            "connect_timeout": "PGCONNECT_TIMEOUT", "host": "PGHOST", "port": "PGPORT", "application_name": "PGAPPNAME"}
MYSQL_TCP = re.compile(r"^(?:([^:@]*)(?::([^@]*))?@)?tcp\(([^)]*)\)$")


def parse_url(raw):
    u = urllib.parse.urlsplit(raw)
    d = {"scheme": u.scheme, "query": u.query, "path": u.path, "netloc": u.netloc}
    m = MYSQL_TCP.match(u.netloc)
    if m:
        # golang-migrate's mysql://user:pass@tcp(host:port)/db
        hp = m.group(3)
        host, _, port = hp.rpartition(":") if ":" in hp else (hp, "", "")
        d.update(user=urllib.parse.unquote(m.group(1) or ""), password=urllib.parse.unquote(m.group(2) or ""),
                 host=host, port=port)
    else:
        d.update(user=urllib.parse.unquote(u.username or ""), password=urllib.parse.unquote(u.password or ""),
                 host=u.hostname or "", port=str(u.port or ""))
    d["db"] = urllib.parse.unquote(u.path.lstrip("/"))
    return d, u


def url_part(path, part):
    with open(path, "r") as f:
        raw = f.read(4096).strip()
    d, u = parse_url(raw)
    if part in ("scheme", "host", "port", "user", "password", "db"):
        v = d[part]
    elif part.startswith("pg:"):
        # A libpq variable from the query, or "" when it is not there.
        q = urllib.parse.parse_qs(d["query"], keep_blank_values=True)
        for k in q:
            if k not in PG_QUERY:
                raise ValueError("the query key %s" % k)
        names = {v_: k for k, v_ in PG_QUERY.items()}
        v = q.get(names.get(part[3:], ""), [""])[-1]
    elif part == "nopass":
        # The URL with no password, for a tool that takes the URL in argv.
        host = d["host"]
        netloc = "[%s]" % host if ":" in host else host
        if d["port"]:
            netloc += ":" + d["port"]
        if u.username:
            netloc = u.username + "@" + netloc
        v = urllib.parse.urlunsplit((u.scheme, netloc, u.path, u.query, u.fragment))
    elif part == "path":
        # sqlite:/abs/path or sqlite3:/abs/path (no host part).
        v = "" if d["netloc"] else urllib.parse.unquote(u.path)
        if not v.startswith("/"):
            v = ""
    else:
        raise ValueError(part)
    if any(ord(ch) < 32 or ord(ch) == 127 for ch in v):
        raise ValueError("a control character")
    print(v)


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
    ap.add_argument("--tool", default="dbmate")
    ap.add_argument("--dir", default="migrations")
    ap.add_argument("--tree")
    ap.add_argument("--old", default="")
    ap.add_argument("--changed")
    ap.add_argument("--backup", default="")
    ap.add_argument("--file")
    ap.add_argument("--part")
    ap.add_argument("--allow-out-of-order", action="store_true")
    a = ap.parse_args(argv)
    try:
        if a.cmd == "rules":
            rules(a.tool, a.dir, a.tree, a.old, a.allow_out_of_order)
        elif a.cmd == "relevant":
            return 0 if relevant(a.dir, a.changed) else 3
        elif a.cmd == "summary":
            summary(a.tool, a.dir, a.tree, a.old, a.backup)
        elif a.cmd == "new":
            new(a.tool, a.dir, a.tree, a.old)
        elif a.cmd == "newest":
            newest(a.tool, a.dir, a.tree)
        elif a.cmd == "url":
            url_part(a.file, a.part)
        elif a.cmd == "config":
            instance_config(a.file)
        else:
            print("migrate.py: unknown command %s" % a.cmd, file=sys.stderr)
            return 2
    except Refuse as e:
        print("refused: %s" % e, file=sys.stderr)
        return 1
    except (OSError, ValueError, TypeError, AttributeError) as e:
        print("migrate.py %s failed: %s" % (a.cmd, e.__class__.__name__), file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
