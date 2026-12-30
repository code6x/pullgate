"""The SQL warnings of the recipes that pullgate ships (the SQL adapters of
the migrate recipe use it). It reads SQL text as data, in one pass, and
never connects to a database. It knows no migration tool.

  lines(name, sql) -> (warn, summary): the WARN: lines for one migration,
  and its one summary line ("+ NAME: KIND N, ...").
  warning(line) -> (rank, line, kind, item): a WARN: line of an adapter, for
  warn_lines of lib/warnlines.py.
"""

import re

from warnlines import ROOT, STRONG

CONTRACT = re.compile(r"^\s*--\s*pullgate:\s*contract\s*$", re.I)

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
# every string. The warnings read the SQL both ways and warn for both.
TOKENS = {
    False: re.compile(TOKEN.pattern.replace("STRPAT", r"[Ee]'(?:[^'\\]|''|\\.)*'|[BbXxNn]?'(?:[^']|'')*'"), re.S | re.X),
    True: re.compile(TOKEN.pattern.replace("STRPAT", r"[EeBbXxNn]?'(?:[^'\\]|''|\\.)*'"), re.S | re.X),
}


def statements(sql, backslash=False):
    """The SQL statements of a text, with comments and strings removed, in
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


def lines(name, sql):
    """The WARN: lines and the summary line of one migration: the kinds of
    its statements, never the SQL itself."""
    warn = []
    first = sql.split("\n", 1)[0]
    if CONTRACT.match(first):
        warn.append("WARN: %s is a contract step: it removes what the old app may still use" % name)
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
        warn.append("WARN: %s: %s" % (name, r))
    summary = "+ %s: %s" % (name, ", ".join("%s %d" % (k, counts[k]) for k in sorted(counts)) or "no statements")
    return warn, summary


CONTRACT_LINE = re.compile(r"(.*) is a contract step: it removes what the old app may still use\Z", re.S)
KNOWN = sorted({name for _, name in TEXT_RISKS} | {"DROP", "TRUNCATE", "RENAME", "ALTER ... TYPE", "DELETE with no WHERE", "UPDATE with no WHERE"})
LESS_BAD = {"RENAME": STRONG, "ALTER ... TYPE": STRONG, "PRAGMA": STRONG}


def warning(line):
    """The rank and the kind of a line "NAME: TEXT" of an adapter (without
    "WARN: "). What deletes data or reaches the host comes first, and so
    does a text that is not one of ours: nothing here can judge it."""
    m = CONTRACT_LINE.match(line)
    if m:
        return (STRONG, line, "contract steps, which remove what the old app may still use", m.group(1))
    # A name can hold ": ", so look for our texts at the end.
    for text in KNOWN:
        if line.endswith(": " + text):
            return (LESS_BAD.get(text, ROOT), line, text, line[: -len(text) - 2])
    return (ROOT, line, "other warnings of the adapter", line)
