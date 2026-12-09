"""The conformance suite of the migration adapters of the migrate recipe of
pullgate (README.md of the recipe, "The conformance suite"). Every adapter
must pass it, shipped or not.

  python3 -I suite.py --adapter NAME|/ABSOLUTE/PATH --profile PROFILE.json [--recipe DIR]

NAME is an adapter shipped in the recipe (adapters/NAME, run with this
python3 -I); a path is an outside adapter, run as a program. The profile
holds the adapter settings, the environment, and the migration files of
each case, in the names of the tool (dbmate.json in this folder is one).
It prints one line per check: "ok", "skip" (with the reason of the
profile) or "FAIL"; the exit is 1 when a check failed.
"""

import argparse
import hashlib
import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import threading

CONTRACT = "pullgate-migrate-adapter/1"
MAX_RESULT = 4 << 20
MAX_LINE = 1000
MAX_LINES = 5000
SECRET = "conformance-canary-pw"
REQUIRED = ("numeric_order", "changed_applied", "up_approved", "behind", "lost_connection", "tool_fails")
OPTIONAL = ("up_down_one_file", "up_down_two_files", "repeatable_change", "code_migration", "missing_pair", "dirty")
STATUSES = ("clean", "pending", "running", "dirty", "failed", "unknown")


class Failed(Exception):
    pass


class Canary:
    """A TCP port on 127.0.0.1 that counts connections: inspect must
    never connect to the database."""

    def __init__(self):
        self.sock = socket.socket()
        self.sock.bind(("127.0.0.1", 0))
        self.sock.listen(8)
        self.sock.settimeout(0.2)
        self.port = self.sock.getsockname()[1]
        self.hits = 0
        self.stop = False
        self.t = threading.Thread(target=self.serve, daemon=True)
        self.t.start()

    def serve(self):
        while not self.stop:
            try:
                c, _ = self.sock.accept()
                self.hits += 1
                c.close()
            except OSError:
                pass

    def url(self):
        return "postgres://app:%s@127.0.0.1:%d/appdb" % (SECRET, self.port)


class Suite:
    def __init__(self, a):
        self.here = os.path.dirname(os.path.realpath(__file__))
        recipe = a.recipe or os.path.dirname(self.here)
        if a.adapter.startswith("/"):
            self.argv = [a.adapter]
        else:
            self.argv = [sys.executable, "-I", "-B", os.path.join(recipe, "adapters", a.adapter)]
        self.profile_dir = os.path.dirname(os.path.realpath(a.profile))
        with open(a.profile) as f:
            self.profile = json.load(f)
        self.work = tempfile.mkdtemp(prefix="pullgate-conformance-")
        self.canary = Canary()
        self.failed = 0
        self.can = {}

    def fill(self, v, state):
        if isinstance(v, str):
            return v.replace("@FAKE@", os.path.join(self.here, "fake-tool")).replace("@PROFILE_DIR@", self.profile_dir).replace("@STATE@", state)
        if isinstance(v, list):
            return [self.fill(x, state) for x in v]
        if isinstance(v, dict):
            return {k: self.fill(x, state) for k, x in v.items()}
        return v

    def raw(self, data, env, url=None):
        e = {k: v for k, v in os.environ.items() if k != "PULLGATE_DB_URL"}
        e.update(env)
        if url:
            e["PULLGATE_DB_URL"] = url
        p = subprocess.run(self.argv, input=data, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=e, timeout=300)
        return p.returncode, p.stdout, p.stderr

    def call(self, op, payload, case=None, url=None, state=""):
        case = case or {}
        env = self.fill(dict(self.profile.get("env", {}), **case.get("env", {})), state)
        req = {"contract": CONTRACT, "op": op, "settings": self.fill(self.profile.get("settings", {}), state)}
        req.update(payload)
        rc, out, err = self.raw(json.dumps(req).encode(), env, url)
        if len(out) > MAX_RESULT:
            raise Failed("the result of %s is larger than 4 MiB" % op)
        if SECRET.encode() in out or SECRET.encode() in err:
            raise Failed("%s printed the database password" % op)
        doc = None
        if out.strip():
            try:
                doc = json.loads(out)
            except ValueError:
                raise Failed("the result of %s is not JSON: %r" % (op, out[:200]))
            if not isinstance(doc, dict) or list(doc)[:1] != ["contract"] or doc["contract"] != CONTRACT:
                raise Failed("the result of %s does not start with \"contract\": %s" % (op, json.dumps(CONTRACT)))
        return rc, doc, err.decode("utf-8", "replace")

    def check(self, name, fn):
        case = self.profile.get("cases", {}).get(name) if name in REQUIRED + OPTIONAL else {}
        if case is None:
            if name in REQUIRED:
                self.failed += 1
                print("FAIL %s: the profile has no such case" % name)
            else:
                self.failed += 1
                print("FAIL %s: the profile has no such case; give it, or \"skip\" with a reason" % name)
            return
        if "skip" in case:
            if name in REQUIRED:
                self.failed += 1
                print("FAIL %s: a required case cannot be skipped" % name)
            else:
                print("skip %s: %s" % (name, case["skip"]))
            return
        try:
            fn(case)
            print("ok %s" % name)
        except Failed as e:
            self.failed += 1
            print("FAIL %s: %s" % (name, e))
        except (OSError, ValueError, KeyError, TypeError, subprocess.TimeoutExpired) as e:
            self.failed += 1
            print("FAIL %s: %s %s" % (name, e.__class__.__name__, e))

    def tree(self, files):
        t = tempfile.mkdtemp(dir=self.work)
        d = os.path.join(t, "migrations")
        os.mkdir(d)
        for n, body in files.items():
            with open(os.path.join(d, n), "w") as f:
                f.write(body)
        return t

    def tree_sum(self, t):
        h = hashlib.sha256()
        for root, dirs, fs in sorted(os.walk(t)):
            for n in sorted(fs + dirs):
                p = os.path.join(root, n)
                h.update(p.encode())
                if os.path.isfile(p):
                    with open(p, "rb") as f:
                        h.update(f.read())
        return h.hexdigest()

    def inspect(self, new, old=None, case=None):
        """inspect, with a canary URL in the environment: it must not read
        it, connect, or change the tree."""
        t = self.tree(new)
        o = self.tree(old) if old is not None else ""
        before = self.tree_sum(t), (self.tree_sum(o) if o else "")
        hits = self.canary.hits
        rc, doc, err = self.call("inspect", {"tree": t, "old_tree": o, "dir": "migrations", "allow_out_of_order": False}, case, url=self.canary.url())
        if self.canary.hits != hits:
            raise Failed("inspect connected to the database")
        if (self.tree_sum(t), (self.tree_sum(o) if o else "")) != before:
            raise Failed("inspect changed the tree")
        if rc != 0 or doc is None:
            raise Failed("inspect failed (exit %d): %s" % (rc, err.strip()[-300:]))
        for k in ("migrations", "old_migrations", "other_files", "refusals", "question"):
            if not isinstance(doc.get(k, []), list):
                raise Failed("inspect: %s is not a list" % k)
        q = doc.get("question", [])
        if len(q) > MAX_LINES or any(not isinstance(x, str) or len(x) > MAX_LINE or "\n" in x for x in q):
            raise Failed("inspect: the question has more than %d lines, or a line longer than %d" % (MAX_LINES, MAX_LINE))
        warn_done = False
        for x in q:
            if not x.startswith("WARN: "):
                warn_done = True
            elif warn_done:
                raise Failed("inspect: a WARN: line after other lines: %r" % x)
        for m in doc.get("migrations", []) + doc.get("old_migrations", []):
            if not isinstance(m, dict) or not isinstance(m.get("id"), str) or m.get("kind") not in ("sql", "data", "code") or m.get("run") not in ("once", "repeatable"):
                raise Failed("inspect: a migration is not valid: %r" % (m,))
        if not doc.get("refusals"):
            covered = set(doc.get("other_files", [])) | {f.get("path") for m in doc.get("migrations", []) for f in m.get("files", [])}
            left = sorted(set(new) - covered)
            if left:
                raise Failed("inspect does not account for %s: each file is a file of a migration, or in other_files" % left[0])
        for m in doc.get("migrations", []):
            for f in m.get("files", []):
                body = new.get(f.get("path"))
                if body is None or hashlib.sha256(body.encode()).hexdigest() != f.get("sha256"):
                    raise Failed("inspect: %r is not a file of the tree with its sha256" % (f,))
        return doc, t

    def ids(self, doc, key="migrations"):
        return [m["id"] for m in doc.get(key, [])]

    def state(self):
        return os.path.join(tempfile.mkdtemp(dir=self.work), "db.json")

    def status(self, folder, case, state):
        rc, doc, err = self.call("status", {"migrations": folder}, case, url=self.canary.url(), state=state)
        if doc is None or doc.get("status") not in STATUSES:
            return rc, "?", doc
        return rc, doc["status"], doc

    def up(self, folder, ids, case, state):
        return self.call("up", {"migrations": folder, "approved": ids}, case, url=self.canary.url(), state=state)

    def private(self, t):
        d = tempfile.mkdtemp(dir=self.work)
        p = os.path.join(d, "migrations")
        shutil.copytree(os.path.join(t, "migrations"), p)
        return p

    # The checks.

    def describe(self, _):
        rc, d, err = self.call("describe", {})
        if rc != 0 or d is None:
            raise Failed("describe failed (exit %d): %s" % (rc, err.strip()[-300:]))
        for k in ("name", "version", "tool_tested"):
            if not isinstance(d.get(k), str) or not d[k]:
                raise Failed("describe has no %s" % k)
        if not isinstance(d.get("settings"), dict) or not all(isinstance(v, dict) and v.get("type") in ("string", "program", "bool", "int", "list") for v in d["settings"].values()):
            raise Failed("describe: settings must map each key to {\"type\": ..., \"default\": ...}")
        can = d.get("can")
        if not isinstance(can, dict) or not isinstance(can.get("out_of_order"), bool) or not isinstance(can.get("repeatable"), bool) or not isinstance(can.get("status"), str) or not isinstance(can.get("transactions"), str):
            raise Failed("describe: can needs out_of_order, repeatable (booleans), transactions and status (text)")
        self.can = can

    def bad_requests(self, _):
        good = {"contract": CONTRACT, "op": "describe", "settings": self.profile.get("settings", {})}
        for what, data in [
            ("not JSON", b"{not json"),
            ("not an object", b"[]"),
            ("another contract", json.dumps(dict(good, contract="pullgate-migrate-adapter/999")).encode()),
            ("an unknown op", json.dumps(dict(good, op="drop-everything")).encode()),
            ("an unknown setting", json.dumps(dict(good, settings={"no_such_setting_x": "1"})).encode()),
            ("a key twice", b'{"contract": "%s", "op": "describe", "op": "up"}' % CONTRACT.encode()),
        ]:
            rc, out, _ = self.raw(data, {})
            if rc == 0:
                raise Failed("a request with %s gave exit 0" % what)

    def numeric_order(self, c):
        doc, _ = self.inspect(c["files"], case=c)
        if doc.get("refusals"):
            raise Failed("refused: %s" % doc["refusals"])
        if self.ids(doc) != c["order"]:
            raise Failed("the order is %s, want %s" % (self.ids(doc), c["order"]))

    def up_down_one_file(self, c):
        doc, _ = self.inspect(c["files"], case=c)
        if doc.get("refusals") or len(doc["migrations"]) != 1:
            raise Failed("want one migration and no refusal: %s" % doc)
        q = "\n".join(doc.get("question", []))
        for w in c.get("not_in_question", []):
            if w in q:
                raise Failed("the question shows %r from the down part:\n%s" % (w, q))

    def up_down_two_files(self, c):
        doc, _ = self.inspect(c["files"], case=c)
        if doc.get("refusals") or len(doc["migrations"]) != 1 or len(doc["migrations"][0]["files"]) != 2:
            raise Failed("want one migration with two files: %s" % doc)

    def changed(self, c, run):
        doc, _ = self.inspect(c["new"], c["old"], case=c)
        old = {m["id"]: m for m in doc.get("old_migrations", [])}
        hit = [m for m in doc["migrations"] if m["id"] in old and m["files"] != old[m["id"]]["files"]]
        if not hit:
            raise Failed("no migration of the old tree shows a new sha256: the recipe could not see the change")
        if run and not all(m["run"] == run and old[m["id"]]["run"] == run for m in hit):
            raise Failed("the changed migration is not %s" % run)

    def changed_applied(self, c):
        self.changed(c, "")

    def repeatable_change(self, c):
        if not self.can.get("repeatable"):
            raise Failed("describe says repeatable = false; skip this case in the profile")
        self.changed(c, "repeatable")

    def code_migration(self, c):
        doc, _ = self.inspect(c["files"], case=c)
        if not any(m["kind"] == "code" for m in doc["migrations"]):
            raise Failed("no migration of kind code")

    def missing_pair(self, c):
        doc, _ = self.inspect(c["files"], case=c)
        if not doc.get("refusals"):
            raise Failed("no refusal for a missing pair")

    def up_approved(self, c):
        doc, t = self.inspect(c["files"], case=c)
        ids, folder, st = self.ids(doc), self.private(t), self.state()
        rc, s, _ = self.status(folder, c, st)
        if s != "pending":
            raise Failed("status before up is %s, want pending" % s)
        rc, res, err = self.up(folder, ids, c, st)
        if rc != 0 or res is None or res.get("result") != "ok":
            raise Failed("up failed (exit %d): %s" % (rc, err.strip()[-300:]))
        if not set(res.get("ran", [])) <= set(ids):
            raise Failed("up ran %s, not approved" % res.get("ran"))
        rc, s, _ = self.status(folder, c, st)
        if s != "clean" or rc != 0:
            raise Failed("status after up is %s, want clean" % s)

    def behind(self, c):
        doc, t = self.inspect(c["new"], c["old"], case=c)
        new_ids = [i for i in self.ids(doc) if i not in self.ids(doc, "old_migrations")]
        folder, st = self.private(t), self.state()
        before = self.status(folder, c, st)
        rc, res, _ = self.up(folder, new_ids, c, st)
        if rc == 0 and res is not None and res.get("result") == "ok":
            raise Failed("up ran on a database that is behind (it misses the old migrations)")
        after = self.status(folder, c, st)
        if (before[1], (before[2] or {}).get("pending")) != (after[1], (after[2] or {}).get("pending")):
            raise Failed("up changed the database before it refused: %s, then %s" % (before[2], after[2]))

    def dirty(self, c):
        doc, t = self.inspect(c["files"], case=c)
        folder, st = self.private(t), self.state()
        rc, s, _ = self.status(folder, c, st)
        if s not in ("dirty", "failed"):
            raise Failed("status is %s, want dirty or failed" % s)
        rc, res, _ = self.up(folder, self.ids(doc), c, st)
        if rc == 0 and res is not None and res.get("result") == "ok":
            raise Failed("up ran on a dirty database")

    def lost_connection(self, c):
        doc, t = self.inspect(c["files"], case=c)
        folder, st = self.private(t), self.state()
        rc, res, _ = self.up(folder, self.ids(doc), c, st)
        if rc == 0 and res is not None and res.get("result") == "ok":
            raise Failed("up says ok after the connection was lost")
        if res is not None and res.get("result") == "refused":
            raise Failed("up says refused (nothing changed) after it changed the database")
        rc, s, _ = self.status(folder, c, st)
        if s == "clean":
            raise Failed("status is clean after a lost connection")

    def tool_fails(self, c):
        doc, t = self.inspect(c["files"], case=c)
        rc, s, _ = self.status(self.private(t), c, self.state())
        if s == "clean" or (rc == 0 and s == "?"):
            raise Failed("status is %s when the tool fails; it must never be clean when it cannot tell" % s)

    def run(self):
        self.check("describe", self.describe)
        self.check("bad_requests", self.bad_requests)
        for name in REQUIRED + OPTIONAL:
            self.check(name, getattr(self, name))
        self.canary.stop = True
        shutil.rmtree(self.work, ignore_errors=True)
        return 1 if self.failed else 0


def main(argv):
    ap = argparse.ArgumentParser()
    ap.add_argument("--adapter", required=True)
    ap.add_argument("--profile", required=True)
    ap.add_argument("--recipe", default="")
    return Suite(ap.parse_args(argv)).run()


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
