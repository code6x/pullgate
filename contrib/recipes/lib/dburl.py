"""The parts of a database URL, for the recipes that pullgate ships. It
never prints the URL; a caller asks for one part at a time.

  parse(raw) -> (dict, urlsplit result)
  part(raw, name) -> str: scheme, host, port, user, password, db, path,
  nopass (the URL with no password), or pg:VAR (a libpq variable from the
  query; an unknown query key is a ValueError).
"""

import re
import urllib.parse

# The query keys of a Postgres URL that pg_dump gets as libpq variables.
PG_QUERY = {"sslmode": "PGSSLMODE", "sslrootcert": "PGSSLROOTCERT", "sslcert": "PGSSLCERT", "sslkey": "PGSSLKEY",
            "connect_timeout": "PGCONNECT_TIMEOUT", "host": "PGHOST", "port": "PGPORT", "application_name": "PGAPPNAME"}
MYSQL_TCP = re.compile(r"^(?:([^:@]*)(?::([^@]*))?@)?tcp\(([^)]*)\)$")


def parse(raw):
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


def part(raw, name):
    d, u = parse(raw)
    if name in ("scheme", "host", "port", "user", "password", "db"):
        v = d[name]
    elif name.startswith("pg:"):
        # A libpq variable from the query, or "" when it is not there.
        q = urllib.parse.parse_qs(d["query"], keep_blank_values=True)
        for k in q:
            if k not in PG_QUERY:
                raise ValueError("the query key %s" % k)
        names = {v_: k for k, v_ in PG_QUERY.items()}
        v = q.get(names.get(name[3:], ""), [""])[-1]
    elif name == "nopass":
        # The URL with no password, for a tool that takes the URL in argv.
        host = d["host"]
        netloc = "[%s]" % host if ":" in host else host
        if d["port"]:
            netloc += ":" + d["port"]
        if u.username:
            netloc = u.username + "@" + netloc
        v = urllib.parse.urlunsplit((u.scheme, netloc, u.path, u.query, u.fragment))
    elif name == "path":
        # sqlite:/abs/path or sqlite3:/abs/path (no host part).
        v = "" if d["netloc"] else urllib.parse.unquote(u.path)
        if not v.startswith("/"):
            v = ""
    else:
        raise ValueError(name)
    if any(ord(ch) < 32 or ord(ch) == 127 for ch in v):
        raise ValueError("a control character")
    return v
