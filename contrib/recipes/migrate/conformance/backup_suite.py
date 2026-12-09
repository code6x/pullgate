"""The conformance suite of the backup adapters of the migrate recipe of
pullgate (README.md of the recipe, "The conformance suite"). Every backup
adapter must pass it, shipped or not.

  python3 -I backup_suite.py --adapter NAME|/ABSOLUTE/PATH --profile PROFILE.json [--recipe DIR]

NAME is a backup adapter shipped in the recipe (backups/NAME); a path is
an outside one, run as a program. The profile holds the settings, the
environment, the database URL and the URL of another database
("url", "other_url"), files to make first ("make_files"), and the cases.
@WORK@ is a new folder for the run, @FAKE@ the fake backup program of the
suite (fake-dump), @PROFILE_DIR@ the folder of the profile. It prints "ok",
"skip" or "FAIL" for each check; the exit is 1 when a check failed.
"""

import argparse
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time

sys.path.insert(0, os.path.dirname(os.path.realpath(__file__)))
from suite import Canary, Failed, SECRET  # noqa: E402

CONTRACT = "pullgate-migrate-backup/1"
SHA = "a" * 40
REQUIRED = ("preview", "create_verify", "not_finished", "old_file", "other_target", "prune")
OPTIONAL = ("partial", "create_fails")


class Suite:
    def __init__(self, a):
        self.here = os.path.dirname(os.path.realpath(__file__))
        recipe = a.recipe or os.path.dirname(self.here)
        self.argv = [a.adapter] if a.adapter.startswith("/") else [sys.executable, "-I", "-B", os.path.join(recipe, "backups", a.adapter)]
        self.profile_dir = os.path.dirname(os.path.realpath(a.profile))
        with open(a.profile) as f:
            self.profile = json.load(f)
        self.work = tempfile.mkdtemp(prefix="pullgate-backup-conformance-")
        os.chmod(self.work, 0o700)
        self.canary = Canary()
        self.failed = 0
        self.kind = ""
        for p in self.profile.get("make_files", []):
            with open(self.fill(p), "w") as f:
                f.write("")

    def fill(self, v):
        if isinstance(v, str):
            return (v.replace("@FAKE@", os.path.join(self.here, "fake-dump")).replace("@PROFILE_DIR@", self.profile_dir)
                    .replace("@WORK@", self.work).replace("@SECRET@", SECRET))
        if isinstance(v, list):
            return [self.fill(x) for x in v]
        if isinstance(v, dict):
            return {k: self.fill(x) for k, x in v.items()}
        return v

    def call(self, op, payload, case=None, url=None, settings=None):
        e = {k: v for k, v in os.environ.items() if k != "PULLGATE_DB_URL"}
        e.update(self.fill(dict(self.profile.get("env", {}), **(case or {}).get("env", {}))))
        if url:
            e["PULLGATE_DB_URL"] = url
        req = {"contract": CONTRACT, "op": op, "settings": self.fill(settings if settings is not None else self.profile.get("settings", {})),
               "instance": "example"}
        req.update(payload)
        p = subprocess.run(self.argv, input=json.dumps(req).encode(), stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=e, timeout=300)
        if SECRET.encode() in p.stdout:
            raise Failed("%s printed the database password in its result" % op)
        doc = None
        if p.stdout.strip():
            try:
                doc = json.loads(p.stdout)
            except ValueError:
                raise Failed("the result of %s is not JSON" % op)
            if not isinstance(doc, dict) or list(doc)[:1] != ["contract"] or doc["contract"] != CONTRACT:
                raise Failed("the result of %s does not start with \"contract\": %s" % (op, json.dumps(CONTRACT)))
        return p.returncode, doc, p.stderr.decode("utf-8", "replace")

    def url(self):
        return self.fill(self.profile["url"])

    def create(self, case=None, settings=None):
        since = int(time.time())
        rc, doc, err = self.call("create", {"sha": SHA}, case, url=self.url(), settings=settings)
        if rc != 0 or doc is None:
            return None, since, err
        r = doc.get("receipt")
        if not isinstance(r, dict) or not all(isinstance(r.get(k), str) and r[k] for k in ("id", "kind", "location", "covers", "time")) or not isinstance(r.get("restore"), list):
            raise Failed("create: the receipt needs id, kind, location, covers, time and restore")
        if SECRET in json.dumps(r):
            raise Failed("create: the receipt holds the database password")
        return r, since, err

    def verify(self, r, since, url=None, case=None, settings=None):
        rc, doc, _ = self.call("verify", {"sha": SHA, "receipt": r, "since": since}, case, url=url or self.url(), settings=settings)
        return rc == 0 and doc is not None and doc.get("result") == "ok"

    def check(self, name, fn):
        case = self.profile.get("cases", {}).get(name, {}) if name in REQUIRED + OPTIONAL else {}
        if name in OPTIONAL and name not in self.profile.get("cases", {}):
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

    def describe(self, _):
        rc, d, err = self.call("describe", {})
        if rc != 0 or d is None:
            raise Failed("describe failed (exit %d): %s" % (rc, err.strip()[-300:]))
        for k in ("name", "version", "tool_tested"):
            if not isinstance(d.get(k), str) or not d[k]:
                raise Failed("describe has no %s" % k)
        b = d.get("backup")
        if not isinstance(b, dict) or b.get("kind") not in ("file", "remote") or not isinstance(b.get("scope"), str) or not isinstance(b.get("point"), str):
            raise Failed("describe: backup needs kind (file or remote), scope and point")
        self.kind = b["kind"]

    def bad_requests(self, _):
        good = {"contract": CONTRACT, "op": "describe", "settings": self.fill(self.profile.get("settings", {}))}
        for what, data in [("not JSON", b"{x"), ("not an object", b"[]"),
                           ("another contract", json.dumps(dict(good, contract="pullgate-migrate-backup/999")).encode()),
                           ("an unknown op", json.dumps(dict(good, op="restore-everything")).encode()),
                           ("an unknown setting", json.dumps(dict(good, settings={"no_such_setting_x": "1"})).encode())]:
            p = subprocess.run(self.argv, input=data, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=60)
            if p.returncode == 0:
                raise Failed("a request with %s gave exit 0" % what)

    def preview(self, c):
        hits = self.canary.hits
        rc, doc, err = self.call("preview", {}, c, url=self.canary.url())
        if self.canary.hits != hits:
            raise Failed("preview connected to the database")
        q = (doc or {}).get("question")
        if rc != 0 or not isinstance(q, list) or not q or not all(isinstance(x, str) and "\n" not in x for x in q):
            raise Failed("preview gives no question lines (exit %d): %s" % (rc, err.strip()[-300:]))

    def create_verify(self, c):
        r, since, err = self.create(c)
        if r is None:
            raise Failed("create failed: %s" % err.strip()[-300:])
        if not self.verify(r, since, case=c):
            raise Failed("verify of a fresh backup failed")

    def not_finished(self, c):
        r, since, err = self.create(c)
        if r is None:
            raise Failed("create failed: %s" % err.strip()[-300:])
        if self.kind == "file":
            # A backup that was started but not finished: an empty file.
            with open(r["location"], "w"):
                pass
            if self.verify(r, since, case=c):
                raise Failed("verify passed an empty backup file")
        r2 = dict(r, location=r["location"] + "-not-there", id=r["id"] + "-not-there")
        if self.verify(r2, since, case=c):
            raise Failed("verify passed a backup that does not exist")

    def partial(self, c):
        r, since, _ = self.create(c)
        if r is not None and self.verify(r, since, case=c):
            raise Failed("create and verify both passed a partial backup")

    def create_fails(self, c):
        r, since, _ = self.create(c)
        if r is not None:
            raise Failed("create gave a receipt when the backup program failed")

    def old_file(self, c):
        r, since, err = self.create(c)
        if r is None:
            raise Failed("create failed: %s" % err.strip()[-300:])
        if self.verify(r, since + 3600, case=c):
            raise Failed("verify passed a backup that is older than this apply")

    def other_target(self, c):
        r, since, err = self.create(c)
        if r is None:
            raise Failed("create failed: %s" % err.strip()[-300:])
        if self.verify(r, since, url=self.fill(self.profile["other_url"]), case=c):
            raise Failed("verify passed a backup of another database")

    def prune(self, c):
        settings = dict(self.profile.get("settings", {}), **c.get("settings", {}))
        keep = c.get("keep", 2)
        keep_me = self.fill(c["keep_me"]) if "keep_me" in c else ""
        if keep_me:
            with open(keep_me, "w") as f:
                f.write("not a backup")
        rs = []
        for _ in range(keep + 2):
            r, since, err = self.create(c, settings=settings)
            if r is None:
                raise Failed("create failed: %s" % err.strip()[-300:])
            rs.append((r, since))
        # The receipt of the oldest: prune never removes the backup it names,
        # even when its name sorts first (a clock that went back).
        rc, doc, err = self.call("prune", {"sha": SHA, "receipt": rs[0][0]}, c, settings=settings)
        if rc != 0 or (doc or {}).get("result") != "ok":
            raise Failed("prune failed (exit %d): %s" % (rc, err.strip()[-300:]))
        alive = [r for r, s in rs if self.verify(r, s, case=c, settings=settings)]
        if alive != [rs[0][0]] + [r for r, _ in rs[-keep:]]:
            raise Failed("after prune, %d backups verify, want the %d newest and the one of the receipt" % (len(alive), keep))
        if keep_me and not os.path.exists(keep_me):
            raise Failed("prune removed a file that is not a backup")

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
