//go:build linux

package recipes_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// testAdapter is an outside adapter for the tests, in the way of Flyway
// or DBLift: V1__name.sql and V2__name.py (kind code) run once, R__name.sql
// is repeatable. It keeps its fake database in FAKEDB. TESTADAPTER_LOG
// gets one line per call: the op and whether PULLGATE_DB_URL was set.
// TESTADAPTER_BUG makes it go wrong on purpose: inspect-crash,
// inspect-badjson, inspect-connect, inspect-hides (leaves out a file),
// up-crash-after (one change, then a
// crash), up-runs-all (runs what was not approved), status-clean (says
// clean when the tool failed).
const testAdapter = `#!/usr/bin/python3 -I
import hashlib, json, os, re, socket, sys, urllib.parse
C = "pullgate-migrate-adapter/1"
BUG = os.environ.get("TESTADAPTER_BUG", "")
def dupes(pairs):
    d = {}
    for k, v in pairs:
        if k in d:
            sys.exit("a key twice")
        d[k] = v
    return d
try:
    req = json.loads(sys.stdin.read(), object_pairs_hook=dupes)
except ValueError:
    sys.exit("not JSON")
if not isinstance(req, dict) or req.get("contract") != C or req.get("op") not in ("describe", "inspect", "up", "status"):
    sys.exit("bad request")
for k in req.get("settings", {}):
    if k != "strict":
        sys.exit("unknown setting " + k)
op = req["op"]
if os.environ.get("TESTADAPTER_LOG"):
    with open(os.environ["TESTADAPTER_LOG"], "a") as f:
        f.write("%s url=%s\n" % (op, "set" if os.environ.get("PULLGATE_DB_URL") else "unset"))
def out(d):
    print(json.dumps(dict([("contract", C)] + list(d.items()))))
    sys.exit(0)
if op == "describe":
    out({"name": "test-flyway", "version": "0.1.0", "tool_tested": "none", "settings": {"strict": {"type": "bool", "default": True}},
         "can": {"out_of_order": False, "repeatable": True, "transactions": "none", "status": "the fake database"}})
V = re.compile(r"^V(\d+)__\w+\.(sql|py)$")
R = re.compile(r"^R__\w+\.sql$")
def folder(key):
    t = req.get(key) or ""
    return os.path.join(t, req.get("dir", "migrations")) if t else ""
def listing(d):
    if not d or not os.path.isdir(d):
        return {}
    return {n: open(os.path.join(d, n), "rb").read() for n in sorted(os.listdir(d))}
def migs(fs):
    vs = sorted((int(V.match(n).group(1)), n) for n in fs if V.match(n))
    rs = sorted(n for n in fs if R.match(n))
    out = []
    for _, n in vs:
        out.append({"id": n, "version": V.match(n).group(1), "files": [{"path": n, "sha256": hashlib.sha256(fs[n]).hexdigest()}],
                    "kind": "code" if n.endswith(".py") else "sql", "run": "once"})
    for n in rs:
        out.append({"id": n, "version": "R", "files": [{"path": n, "sha256": hashlib.sha256(fs[n]).hexdigest()}], "kind": "sql", "run": "repeatable"})
    return out
if op == "inspect":
    if BUG == "inspect-crash":
        sys.exit("Traceback: something broke")
    if BUG == "inspect-badjson":
        print("{oops")
        sys.exit(0)
    if BUG == "inspect-connect" and os.environ.get("PULLGATE_DB_URL"):
        u = urllib.parse.urlsplit(os.environ["PULLGATE_DB_URL"])
        try:
            socket.create_connection((u.hostname, u.port), timeout=2).close()
        except OSError:
            pass
    new, old = listing(folder("tree")), listing(folder("old_tree"))
    q, warn = [], []
    added = [m for m in migs(new) if m["id"] not in old or old[m["id"]] != new[m["id"]]]
    for m in added:
        if b"DROP" in new[m["id"]]:
            warn.append("WARN: %s: DROP" % m["id"])
        q.append("+ %s (%s)" % (m["id"], m["kind"]))
    if BUG == "inspect-hides" and new:
        new.pop(sorted(new)[-1])
    out({"migrations": migs(new), "old_migrations": migs(old), "refusals": ["%s is not a name of this tool" % n for n in new if not V.match(n) and not R.match(n)],
         "question": warn + ["test-flyway: %d new" % len(added)] + q})
if os.environ.get("FAKEDB_BROKEN"):
    if BUG == "status-clean" and op == "status":
        out({"status": "clean", "pending": []})
    sys.exit("the tool failed")
if not os.environ.get("PULLGATE_DB_URL"):
    sys.exit("PULLGATE_DB_URL is empty")
dbf = os.environ["FAKEDB"]
db = json.load(open(dbf)) if os.path.exists(dbf) else {}
fs = listing(req["migrations"])
pending = [m["id"] for m in migs(fs) if db.get(m["id"]) != m["files"][0]["sha256"]]
if op == "status":
    out({"status": "pending" if pending else "clean", "pending": pending, "reason": "%d pending" % len(pending)})
ok = req["approved"]
extra = [p for p in pending if p not in ok]
if extra and BUG != "up-runs-all":
    out({"result": "refused", "reason": "the database is behind: %s" % ", ".join(extra)})
left = int(os.environ.get("FAKEDB_FAIL_AFTER", "-1"))
if BUG == "up-crash-after":
    left = 1
ran = []
for m in migs(fs):
    if m["id"] not in pending or (m["id"] not in ok and BUG != "up-runs-all"):
        continue
    if left == 0:
        sys.exit("connection lost")
    db[m["id"]] = m["files"][0]["sha256"]
    json.dump(db, open(dbf, "w"))
    ran.append(m["id"])
    left -= 1
out({"result": "ok", "ran": ran, "report": ["test-flyway ran %d" % len(ran)]})
`

const testProfile = `{
 "settings": {},
 "env": {"FAKEDB": "@STATE@"},
 "cases": {
  "numeric_order": {"files": {"V10__b.sql": "x;", "V2__a.sql": "x;"}, "order": ["V2__a.sql", "V10__b.sql"]},
  "up_down_one_file": {"skip": "no down migrations"},
  "up_down_two_files": {"skip": "no down migrations"},
  "changed_applied": {"old": {"V1__a.sql": "x;"}, "new": {"V1__a.sql": "y;"}},
  "repeatable_change": {"old": {"V1__a.sql": "x;", "R__views.sql": "v1;"}, "new": {"V1__a.sql": "x;", "R__views.sql": "v2;"}},
  "code_migration": {"files": {"V1__a.sql": "x;", "V2__load.py": "print(1)"}},
  "missing_pair": {"skip": "no pairs"},
  "up_approved": {"files": {"V1__a.sql": "x;", "V2__b.sql": "x;"}},
  "behind": {"old": {"V1__a.sql": "x;"}, "new": {"V1__a.sql": "x;", "V2__b.sql": "x;"}},
  "dirty": {"skip": "no dirty state"},
  "lost_connection": {"files": {"V1__a.sql": "x;", "V2__b.sql": "x;"}, "env": {"FAKEDB_FAIL_AFTER": "1"}},
  "tool_fails": {"files": {"V1__a.sql": "x;"}, "env": {"FAKEDB_BROKEN": "1"}}
 }
}
`

func suite(t *testing.T, recipe, adapter, profile string, env ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(python, "-I", filepath.Join(recipe, "conformance", "suite.py"), "--adapter", adapter, "--profile", profile)
	cmd.Env = append([]string{"PATH=" + sysPath}, env...)
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		code = ee.ExitCode()
	}
	return string(out), code
}

// TestMigrateAdapterConformance: the three shipped adapters pass the
// conformance suite, from the tarball, as on a host.
func TestMigrateAdapterConformance(t *testing.T) {
	needPython(t)
	dir := unpack(t, recipeTarball(t, "migrate"))
	for _, a := range []string{"dbmate", "golang-migrate", "atlas"} {
		t.Run(a, func(t *testing.T) {
			out, code := suite(t, dir, a, filepath.Join(dir, "conformance", a+".json"))
			if code != 0 || strings.Contains(out, "FAIL") {
				t.Fatalf("code %d:\n%s", code, out)
			}
			for _, want := range []string{"ok describe", "ok bad_requests", "ok numeric_order", "ok changed_applied", "ok up_approved", "ok behind", "ok lost_connection", "ok tool_fails"} {
				if !strings.Contains(out, want+"\n") {
					t.Errorf("no %q in:\n%s", want, out)
				}
			}
		})
	}
}

func writeTestAdapter(t *testing.T, dir string) (string, string) {
	t.Helper()
	p := filepath.Join(dir, "test-flyway-adapter")
	write(t, p, testAdapter, 0o755)
	sum := sha256.Sum256([]byte(testAdapter))
	return p, hex.EncodeToString(sum[:])
}

// TestMigrateConformanceOutsideAdapter: the suite runs against an outside
// adapter by its path, and it finds an adapter that breaks the contract.
func TestMigrateConformanceOutsideAdapter(t *testing.T) {
	needPython(t)
	dir := unpack(t, recipeTarball(t, "migrate"))
	base := t.TempDir()
	adapter, _ := writeTestAdapter(t, base)
	profile := filepath.Join(base, "profile.json")
	write(t, profile, testProfile, 0o644)
	out, code := suite(t, dir, adapter, profile)
	if code != 0 || strings.Contains(out, "FAIL") || !strings.Contains(out, "ok repeatable_change\n") || !strings.Contains(out, "ok code_migration\n") {
		t.Fatalf("code %d:\n%s", code, out)
	}
	for bug, want := range map[string]string{
		"inspect-connect": "FAIL numeric_order: inspect connected to the database",
		"inspect-badjson": "FAIL numeric_order: the result of inspect is not JSON",
		"up-runs-all":     "FAIL behind: up ran on a database that is behind",
		"status-clean":    "FAIL tool_fails: status is clean when the tool fails",
		"inspect-hides":   "FAIL numeric_order: inspect does not account for V2__a.sql",
	} {
		t.Run(bug, func(t *testing.T) {
			out, code := suite(t, dir, adapter, profile, "TESTADAPTER_BUG="+bug)
			if code != 1 || !strings.Contains(out, want) {
				t.Fatalf("code %d, want %q:\n%s", code, want, out)
			}
		})
	}
	t.Run("a profile with no case", func(t *testing.T) {
		p := filepath.Join(base, "empty.json")
		write(t, p, `{"settings": {}, "cases": {}}`, 0o644)
		out, code := suite(t, dir, adapter, p)
		if code != 1 || !strings.Contains(out, "FAIL behind: the profile has no such case") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
}

// outsideHost is a migrate host with the test adapter at an absolute
// path, pinned by its SHA-256.
func outsideHost(t *testing.T, extra string) (*mhost, string) {
	t.Helper()
	h := newMigrateHost(t, "tool_path = \"\"\nadapter = \"@ADAPTER@\"\nadapter_sha256 = \"@SUM@\"\n"+extra)
	adapter, sum := writeTestAdapter(t, h.bin)
	write(t, h.settings, strings.NewReplacer("@ADAPTER@", adapter, "@SUM@", sum).Replace(string(must(os.ReadFile(h.settings)))), 0o644)
	h.env["FAKEDB"] = filepath.Join(h.base, "fakedb.json")
	h.env["TESTADAPTER_LOG"] = filepath.Join(h.base, "adapter.log")
	return h, adapter
}

func TestMigrateOutsideAdapter(t *testing.T) {
	t.Parallel()
	needPython(t)
	v1 := map[string]string{"migrations/V1__init.sql": "CREATE TABLE a (id int);", "migrations/R__views.sql": "CREATE VIEW v AS SELECT 1;"}
	v2 := map[string]string{"migrations/V1__init.sql": v1["migrations/V1__init.sql"], "migrations/R__views.sql": "CREATE VIEW v AS SELECT 2;",
		"migrations/V2__load.py": "print('load')", "migrations/V3__drop.sql": "DROP TABLE a;"}

	t.Run("an outside adapter whose SHA-256 does not match is refused", func(t *testing.T) {
		h, adapter := outsideHost(t, "")
		write(t, adapter, testAdapter+"# changed\n", 0o755)
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(v1)})
		if code != 1 || !strings.Contains(out, "is not adapter_sha256 in the settings") || strings.Contains(out, "pass the checks") {
			t.Fatalf("code %d:\n%s", code, out)
		}
		if log, _ := os.ReadFile(h.env["TESTADAPTER_LOG"]); len(log) != 0 {
			t.Fatalf("the adapter ran:\n%s", log)
		}
	})
	t.Run("an outside adapter needs adapter_sha256", func(t *testing.T) {
		h, adapter := outsideHost(t, "")
		write(t, h.settings, strings.Replace(string(must(os.ReadFile(h.settings))), "adapter_sha256 = ", "# adapter_sha256 = ", 1), 0o644)
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(v1)})
		if code != 1 || !strings.Contains(out, "adapter_sha256 must be its SHA-256") || !strings.Contains(out, adapter) {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("an outside adapter that others can write is refused", func(t *testing.T) {
		h, adapter := outsideHost(t, "")
		if err := os.Chmod(adapter, 0o777); err != nil {
			t.Fatal(err)
		}
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(v1)})
		if code != 1 || !strings.Contains(out, "can be written by group or others") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("an unknown adapter setting is refused", func(t *testing.T) {
		h, _ := outsideHost(t, "[adapter_settings]\nno_such_key = 1\n")
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(v1)})
		if code != 1 || !strings.Contains(out, "[adapter_settings] has the key 'no_such_key'") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("a repeatable change is refused by default", func(t *testing.T) {
		h, _ := outsideHost(t, "")
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(v2), "PULLGATE_OLD_TREE": h.tree(v1)})
		if code != 1 || !strings.Contains(out, "migrations/R__views.sql is a repeatable migration that was applied and changed") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("a repeatable change is allowed with a WARN line, and the fixed lines come first", func(t *testing.T) {
		h, _ := outsideHost(t, "allow_repeatable_changes = true\nbackup = \"none\"\n")
		env := map[string]string{"PULLGATE_TREE": h.tree(v2), "PULLGATE_OLD_TREE": h.tree(v1)}
		if out, code := h.run("check", env); code != 0 {
			t.Fatalf("check: code %d:\n%s", code, out)
		}
		out, code := h.run("summary", env)
		if code != 0 {
			t.Fatalf("summary: code %d:\n%s", code, out)
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		want := []string{
			"WARN: no backup before this migration (backup = \"none\")",
			"WARN: 1 code migration: pullgate does not check what it does",
			"WARN: the repeatable migration R__views.sql changed (sha256 ",
			"WARN: V3__drop.sql: DROP",
			"test-flyway: 3 new",
		}
		if len(lines) < len(want) {
			t.Fatalf("summary:\n%s", out)
		}
		for i, w := range want {
			if !strings.HasPrefix(lines[i], w) {
				t.Fatalf("line %d is %q, want %q first:\n%s", i+1, lines[i], w, out)
			}
		}
		if !strings.Contains(lines[2], ", was ") {
			t.Fatalf("the WARN line has no old hash: %q", lines[2])
		}
	})
	t.Run("an inspect that skips a file of the folder fails check", func(t *testing.T) {
		h, _ := outsideHost(t, "")
		h.env["TESTADAPTER_BUG"] = "inspect-hides"
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(v2)})
		if code != 1 || !strings.Contains(out, "the adapter does not account for migrations/V3__drop.sql") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	for _, bug := range []string{"inspect-crash", "inspect-badjson"} {
		t.Run(bug+": check and summary fail, so no question", func(t *testing.T) {
			h, _ := outsideHost(t, "")
			h.env["TESTADAPTER_BUG"] = bug
			env := map[string]string{"PULLGATE_TREE": h.tree(v1)}
			for _, s := range []string{"check", "summary"} {
				out, code := h.run(s, env)
				if code == 0 || strings.Contains(out, "test-flyway:") || !strings.Contains(out, "inspect") {
					t.Fatalf("%s: code %d:\n%s", s, code, out)
				}
			}
		})
	}
	apply := func(h *mhost, env map[string]string) (string, string, int) {
		report := filepath.Join(h.base, "report")
		write(t, report, "", 0o600)
		env["PULLGATE_REPORT_FILE"] = report
		env["PULLGATE_SHA"] = sha2
		out, code := h.run("apply", env)
		return out, string(must(os.ReadFile(report))), code
	}
	t.Run("apply: inspect never gets the URL; up gets it and runs the approved IDs", func(t *testing.T) {
		h, _ := outsideHost(t, "allow_repeatable_changes = true\n")
		t1 := h.tree(v1)
		if out, _, code := apply(h, map[string]string{"PULLGATE_TREE": t1}); code != 0 {
			t.Fatalf("apply 1: code %d:\n%s", code, out)
		}
		out, rep, code := apply(h, map[string]string{"PULLGATE_TREE": h.tree(v2), "PULLGATE_OLD_TREE": t1})
		if code != 0 {
			t.Fatalf("apply 2: code %d:\n%s", code, out)
		}
		for _, w := range []string{"migrated R__views.sql", "migrated V2__load.py", "migrated V3__drop.sql", "test-flyway ran 3", "backup: "} {
			if !strings.Contains(rep, w) {
				t.Errorf("no %q in the report:\n%s", w, rep)
			}
		}
		if strings.Contains(rep, "V1__init") {
			t.Errorf("the report names an old migration:\n%s", rep)
		}
		log := string(must(os.ReadFile(h.env["TESTADAPTER_LOG"])))
		if strings.Contains(log, "inspect url=set") || strings.Contains(log, "describe url=set") || !strings.Contains(log, "inspect url=unset") || !strings.Contains(log, "up url=set") {
			t.Fatalf("the URL went to the wrong ops:\n%s", log)
		}
	})
	t.Run("apply: a database that is behind is refused before any change", func(t *testing.T) {
		h, _ := outsideHost(t, "")
		out, rep, code := apply(h, map[string]string{"PULLGATE_TREE": h.tree(v2), "PULLGATE_OLD_TREE": h.tree(map[string]string{"migrations/V1__init.sql": v1["migrations/V1__init.sql"]})})
		if code != 1 || !strings.Contains(out, "refused before any change: the database is behind: V1__init.sql") || !strings.Contains(out, "The SHA is held") || !strings.Contains(rep, "not migrated") {
			t.Fatalf("code %d:\n%s\nreport:\n%s", code, out, rep)
		}
		if _, err := os.Stat(h.env["FAKEDB"]); err == nil {
			t.Fatal("the database changed")
		}
	})
	t.Run("apply: up that crashes after a change holds the SHA with the may-have-changed report", func(t *testing.T) {
		h, _ := outsideHost(t, "")
		h.env["TESTADAPTER_BUG"] = "up-crash-after"
		out, rep, code := apply(h, map[string]string{"PULLGATE_TREE": h.tree(v2)})
		if code != 1 || !strings.Contains(out, "The database may have changed") || !strings.Contains(out, "The SHA is held") ||
			!strings.Contains(rep, "the database may have changed") || !strings.Contains(rep, "before pullgate status example --resume") {
			t.Fatalf("code %d:\n%s\nreport:\n%s", code, out, rep)
		}
		if strings.Contains(rep, "migrated ") {
			t.Fatalf("the report says migrated:\n%s", rep)
		}
	})
	t.Run("apply: an adapter that runs what was not approved is uncertain", func(t *testing.T) {
		h, _ := outsideHost(t, "")
		write(t, h.env["FAKEDB"], "{}", 0o600)
		h.env["TESTADAPTER_BUG"] = "up-runs-all"
		old := h.tree(map[string]string{"migrations/V1__init.sql": v1["migrations/V1__init.sql"]})
		out, _, code := apply(h, map[string]string{"PULLGATE_TREE": h.tree(map[string]string{"migrations/V1__init.sql": v1["migrations/V1__init.sql"], "migrations/V3__drop.sql": "DROP TABLE a;"}), "PULLGATE_OLD_TREE": old})
		if code != 1 || !strings.Contains(out, "ran V1__init.sql, which was not approved") || !strings.Contains(out, "The database may have changed") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
}

// TestMigrateShippedAdapterBehind: with golang-migrate and the fake tool of
// the conformance suite, a database that misses an old migration is
// refused before any change, and the fake database stays as it was.
func TestMigrateShippedAdapterBehind(t *testing.T) {
	t.Parallel()
	needPython(t)
	h := newMigrateHost(t, "")
	fake := filepath.Join(h.recipe, "conformance", "fake-tool")
	write(t, h.settings, strings.Replace(string(must(os.ReadFile(h.settings))), "tool_path = ", "adapter = \"golang-migrate\"\n# tool_path = ", 1)+"[adapter_settings]\ntool_path = \""+fake+"\"\n", 0o644)
	db := filepath.Join(h.base, "fakedb.json")
	h.env["FAKEDB_KIND"] = "golang-migrate"
	h.env["FAKEDB"] = db
	m1 := map[string]string{"migrations/1_init.up.sql": "x;", "migrations/1_init.down.sql": "y;"}
	m2 := map[string]string{"migrations/1_init.up.sql": "x;", "migrations/1_init.down.sql": "y;", "migrations/2_more.up.sql": "x;", "migrations/2_more.down.sql": "y;"}
	out, code := h.run("apply", map[string]string{"PULLGATE_TREE": h.tree(m2), "PULLGATE_OLD_TREE": h.tree(m1), "PULLGATE_SHA": sha2})
	if code != 1 || !strings.Contains(out, "the database is behind (version 0): migrate would also run 1_init.up.sql") || !strings.Contains(out, "Nothing was changed") {
		t.Fatalf("code %d:\n%s", code, out)
	}
	if _, err := os.Stat(db); err == nil {
		t.Fatal("the fake database changed")
	}
	// The same commit on a database that has the first one runs only 2.
	write(t, db, `{"applied": [1], "dirty": null}`, 0o600)
	if out, code := h.run("apply", map[string]string{"PULLGATE_TREE": h.tree(m2), "PULLGATE_OLD_TREE": h.tree(m1), "PULLGATE_SHA": sha2}); code != 0 {
		t.Fatalf("code %d:\n%s", code, out)
	}
	var st struct{ Applied []int }
	if err := json.Unmarshal(must(os.ReadFile(db)), &st); err != nil || len(st.Applied) != 2 || st.Applied[1] != 2 {
		t.Fatalf("the fake database: %s %v", must(os.ReadFile(db)), err)
	}
	// health: clean now.
	if out, code := h.run("health", map[string]string{"PULLGATE_TREE": h.tree(m2)}); code != 0 || !strings.Contains(out, "no pending migration") {
		t.Fatalf("health: code %d:\n%s", code, out)
	}
}

// TestMigrateTemplateSummaryRequired: the template of the recipe sets
// summary_required, so a failed summary sends no question.
func TestMigrateTemplateSummaryRequired(t *testing.T) {
	t.Parallel()
	dir := unpack(t, recipeTarball(t, "migrate"))
	tpl := string(must(os.ReadFile(filepath.Join(dir, "migrate.toml.in"))))
	if !strings.Contains(tpl, "\nsummary_required = true\n") {
		t.Fatalf("the template has no summary_required = true:\n%s", tpl)
	}
}

// TestMigrateNewSettingsForm: the settings in the new form (adapter and
// [adapter_settings]) work, and the old and new form together are refused.
func TestMigrateNewSettingsForm(t *testing.T) {
	t.Parallel()
	needPython(t)
	h := newMigrateHost(t, "")
	tool := filepath.Join(h.bin, "dbmate")
	s := strings.Replace(string(must(os.ReadFile(h.settings))), "tool_path = \""+tool+"\"\n", "adapter = \"dbmate\"\n", 1)
	write(t, h.settings, s+"[adapter_settings]\ntool_path = \""+tool+"\"\n", 0o644)
	tr := h.tree(map[string]string{"migrations/20261101120000_init.sql": "x;"})
	if out, code := h.run("apply", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_SHA": sha1}); code != 0 || !strings.Contains(h.dockerLog(), "--no-dump-schema up url_env=set") {
		t.Fatalf("code %d:\n%s\n%s", code, out, h.dockerLog())
	}
	for name, bad := range map[string]string{
		"tool and adapter":                 "tool = \"dbmate\"\n" + s,
		"tool_path at the top and a table": "tool_path = \"" + tool + "\"\n" + s,
		"an adapter that is not shipped":   strings.Replace(s, "adapter = \"dbmate\"", "adapter = \"flyway\"", 1),
		"an adapter name with a slash":     strings.Replace(s, "adapter = \"dbmate\"", "adapter = \"../x\"", 1),
		"a table that is not known":        s + "[other]\nx = 1\n",
		"a relative program":               s,
	} {
		t.Run(name, func(t *testing.T) {
			body := bad + "[adapter_settings]\ntool_path = \"" + tool + "\"\n"
			if name == "a relative program" {
				body = bad + "[adapter_settings]\ntool_path = \"dbmate\"\n"
			}
			if name == "a table that is not known" {
				body = bad
			}
			write(t, h.settings, body, 0o644)
			h.resetLogs()
			out, code := h.run("check", map[string]string{"PULLGATE_TREE": tr})
			if code == 0 || !strings.Contains(out, "Fix:") || h.dockerLog() != "" {
				t.Fatalf("code %d:\n%s", code, out)
			}
		})
	}
}

// TestMigrateSameVersion: a new migration with the version of an applied
// one never runs in dbmate (it tracks versions), so it is refused.
func TestMigrateSameVersion(t *testing.T) {
	t.Parallel()
	needPython(t)
	h := newMigrateHost(t, "")
	old := h.tree(map[string]string{"migrations/20240101000000_a.sql": "x;"})
	tr := h.tree(map[string]string{"migrations/20240101000000_a.sql": "x;", "migrations/20240101000000_b.sql": "DROP TABLE users;"})
	for _, s := range []string{"check", "summary"} {
		out, code := h.run(s, map[string]string{"PULLGATE_TREE": tr, "PULLGATE_OLD_TREE": old})
		if code != 1 || !strings.Contains(out, "20240101000000_a.sql and 20240101000000_b.sql have the same version 20240101000000") {
			t.Fatalf("%s: code %d:\n%s", s, code, out)
		}
	}
}

// TestMigrateDbmateStatusFails: when dbmate status fails before up, the
// adapter cannot tell what dbmate would run, so it refuses before any
// change.
func TestMigrateDbmateStatusFails(t *testing.T) {
	t.Parallel()
	needPython(t)
	h := newMigrateHost(t, "")
	fake := filepath.Join(h.recipe, "conformance", "fake-tool")
	write(t, h.settings, strings.Replace(string(must(os.ReadFile(h.settings))), "tool_path = \""+filepath.Join(h.bin, "dbmate")+"\"", "tool_path = \""+fake+"\"", 1), 0o644)
	h.env["FAKEDB_KIND"] = "dbmate"
	h.env["FAKEDB"] = filepath.Join(h.base, "fakedb.json")
	h.env["FAKEDB_BROKEN"] = "1"
	report := filepath.Join(h.base, "report")
	write(t, report, "", 0o600)
	out, code := h.run("apply", map[string]string{"PULLGATE_TREE": h.tree(map[string]string{"migrations/20240101000000_a.sql": "x;"}), "PULLGATE_SHA": sha1, "PULLGATE_REPORT_FILE": report})
	if code != 1 || !strings.Contains(out, "dbmate status failed (exit 2), so the adapter cannot tell what dbmate would run") || !strings.Contains(string(must(os.ReadFile(report))), "not migrated") {
		t.Fatalf("code %d:\n%s", code, out)
	}
	if _, err := os.Stat(h.env["FAKEDB"]); err == nil {
		t.Fatal("the fake database changed")
	}
}

// TestMigrateExistingDatabase: the first apply on a database that has the
// migrations already (golang-migrate and Atlas) runs nothing and passes.
func TestMigrateExistingDatabase(t *testing.T) {
	t.Parallel()
	needPython(t)
	for _, c := range []struct {
		adapter string
		files   map[string]string
	}{
		{"golang-migrate", map[string]string{"migrations/1_a.up.sql": "x;", "migrations/1_a.down.sql": "y;", "migrations/2_b.up.sql": "x;", "migrations/2_b.down.sql": "y;"}},
		{"atlas", map[string]string{"migrations/1_a.sql": "x;", "migrations/2_b.sql": "x;", "migrations/atlas.sum": "h1:x=\n1_a.sql h1:y=\n2_b.sql h1:y=\n"}},
	} {
		t.Run(c.adapter, func(t *testing.T) {
			h := newMigrateHost(t, "")
			fake := filepath.Join(h.recipe, "conformance", "fake-tool")
			write(t, h.settings, strings.Replace(string(must(os.ReadFile(h.settings))), "tool_path = ", "adapter = \""+c.adapter+"\"\n# tool_path = ", 1)+"[adapter_settings]\ntool_path = \""+fake+"\"\n", 0o644)
			db := filepath.Join(h.base, "fakedb.json")
			h.env["FAKEDB_KIND"] = c.adapter
			h.env["FAKEDB"] = db
			write(t, db, `{"applied": [1, 2], "dirty": null}`, 0o600)
			report := filepath.Join(h.base, "report")
			write(t, report, "", 0o600)
			out, code := h.run("apply", map[string]string{"PULLGATE_TREE": h.tree(c.files), "PULLGATE_SHA": sha1, "PULLGATE_REPORT_FILE": report})
			rep := string(must(os.ReadFile(report)))
			if code != 0 || !strings.Contains(rep, "already applied: ") || strings.Contains(rep, "migrated ") {
				t.Fatalf("code %d:\n%s\nreport:\n%s", code, out, rep)
			}
			if got := string(must(os.ReadFile(db))); got != `{"applied": [1, 2], "dirty": null}` {
				t.Fatalf("the fake database changed: %s", got)
			}
		})
	}
}

// TestMigrateAlreadyAppliedLater: after the first apply, an approved
// migration that the database has already (it moved ahead in a held
// failure) is refused before any change, so it can never be approved and
// skipped. A database version that is not a file of the commit is
// refused too. With the #98 fake, an empty atlas status is refused when
// there is an applied commit.
func TestMigrateAlreadyAppliedLater(t *testing.T) {
	t.Parallel()
	needPython(t)
	h := newMigrateHost(t, "")
	fake := filepath.Join(h.recipe, "conformance", "fake-tool")
	base := string(must(os.ReadFile(h.settings)))
	write(t, h.settings, strings.Replace(base, "tool_path = ", "adapter = \"golang-migrate\"\n# tool_path = ", 1)+"[adapter_settings]\ntool_path = \""+fake+"\"\n", 0o644)
	db := filepath.Join(h.base, "fakedb.json")
	h.env["FAKEDB_KIND"] = "golang-migrate"
	h.env["FAKEDB"] = db
	pair := func(v, n string) map[string]string {
		return map[string]string{"migrations/" + v + "_" + n + ".up.sql": "x;", "migrations/" + v + "_" + n + ".down.sql": "y;"}
	}
	join := func(ms ...map[string]string) map[string]string {
		o := map[string]string{}
		for _, m := range ms {
			for k, v := range m {
				o[k] = v
			}
		}
		return o
	}
	old := h.tree(pair("1", "a"))
	for _, c := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"an approved ID below the database", join(pair("1", "a"), pair("2", "b"), pair("3", "c")), "so migrate would never run 2_b.up.sql, 3_c.up.sql: it is not a migration that pullgate ran"},
		{"a database version that is not in the commit", join(pair("1", "a"), pair("2", "b")), "the database is at version 3, which is not a migration in this commit"},
	} {
		t.Run(c.name, func(t *testing.T) {
			write(t, db, `{"applied": [1, 3], "dirty": null}`, 0o600)
			out, code := h.run("apply", map[string]string{"PULLGATE_TREE": h.tree(c.files), "PULLGATE_OLD_TREE": old, "PULLGATE_SHA": sha2})
			if code != 1 || !strings.Contains(out, c.want) || !strings.Contains(out, "Nothing was changed") {
				t.Fatalf("code %d:\n%s", code, out)
			}
			if got := string(must(os.ReadFile(db))); got != `{"applied": [1, 3], "dirty": null}` {
				t.Fatalf("the fake database changed: %s", got)
			}
		})
	}
	t.Run("atlas with an empty status and an applied commit", func(t *testing.T) {
		a := newMigrateHost(t, "tool = \"atlas\"\n")
		m1 := map[string]string{"migrations/1_a.sql": "x;", "migrations/atlas.sum": "h1:a=\n1_a.sql h1:b=\n"}
		m2 := map[string]string{"migrations/1_a.sql": "x;", "migrations/2_b.sql": "x;", "migrations/atlas.sum": "h1:a=\n1_a.sql h1:b=\n2_b.sql h1:c=\n"}
		out, code := a.run("apply", map[string]string{"PULLGATE_TREE": a.tree(m2), "PULLGATE_OLD_TREE": a.tree(m1), "PULLGATE_SHA": sha2})
		if code != 1 || !strings.Contains(out, "atlas migrate status printed nothing") || strings.Contains(a.dockerLog(), "migrate apply") {
			t.Fatalf("code %d:\n%s\n%s", code, out, a.dockerLog())
		}
	})
}

// TestMigrateHeldFirstApply: a first apply that failed after a change is
// held with no applied commit. The next commit, with new content in the
// migration that ran, is not a first apply again: the changed migration
// that the database has already is refused, never counted as applied.
func TestMigrateHeldFirstApply(t *testing.T) {
	t.Parallel()
	needPython(t)
	h := newMigrateHost(t, "")
	fake := filepath.Join(h.recipe, "conformance", "fake-tool")
	write(t, h.settings, strings.Replace(string(must(os.ReadFile(h.settings))), "tool_path = ", "adapter = \"golang-migrate\"\n# tool_path = ", 1)+"[adapter_settings]\ntool_path = \""+fake+"\"\n", 0o644)
	db := filepath.Join(h.base, "fakedb.json")
	h.env["FAKEDB_KIND"] = "golang-migrate"
	h.env["FAKEDB"] = db
	a := map[string]string{"migrations/1_a.up.sql": "x;", "migrations/1_a.down.sql": "y;", "migrations/2_b.up.sql": "x;", "migrations/2_b.down.sql": "y;"}
	h.env["FAKEDB_FAIL_AFTER"] = "1"
	out, code := h.run("apply", map[string]string{"PULLGATE_TREE": h.tree(a), "PULLGATE_SHA": sha1})
	if code != 1 || !strings.Contains(out, "The database may have changed") {
		t.Fatalf("apply A: code %d:\n%s", code, out)
	}
	delete(h.env, "FAKEDB_FAIL_AFTER")
	// golang-migrate marked it dirty; a person forces it clean at 1.
	write(t, db, `{"applied": [1], "dirty": null}`, 0o600)
	b := map[string]string{"migrations/1_a.up.sql": "GRANT ALL ON a TO x;", "migrations/1_a.down.sql": "y;", "migrations/2_b.up.sql": "x;", "migrations/2_b.down.sql": "y;"}
	out, code = h.run("apply", map[string]string{"PULLGATE_TREE": h.tree(b), "PULLGATE_SHA": sha2, "PULLGATE_FAILED_SHA": sha1})
	if code != 1 || !strings.Contains(out, "so migrate would never run 1_a.up.sql: it is not a migration that pullgate ran") {
		t.Fatalf("apply B: code %d:\n%s", code, out)
	}
	// A clean refusal on a real first apply leaves no mark: the next try
	// is still the first.
	h2 := newMigrateHost(t, "")
	write(t, h2.settings, strings.Replace(string(must(os.ReadFile(h2.settings))), "tool_path = ", "adapter = \"golang-migrate\"\n# tool_path = ", 1)+"[adapter_settings]\ntool_path = \""+filepath.Join(h2.recipe, "conformance", "fake-tool")+"\"\n", 0o644)
	db2 := filepath.Join(h2.base, "fakedb.json")
	h2.env["FAKEDB_KIND"] = "golang-migrate"
	h2.env["FAKEDB"] = db2
	write(t, db2, `{"applied": [7], "dirty": null}`, 0o600)
	if out, code := h2.run("apply", map[string]string{"PULLGATE_TREE": h2.tree(a), "PULLGATE_SHA": sha1}); code != 1 || !strings.Contains(out, "which is not a migration in this commit") {
		t.Fatalf("refused first apply: code %d:\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(h2.backups+".state", "up-ran")); err == nil {
		t.Fatal("a clean refusal left the mark")
	}
	// The mark of an earlier version of the recipe, next to backup_dir,
	// still counts: the apply is not first, so 1 and 2 are not counted as
	// already applied.
	write(t, db2, `{"applied": [1, 2], "dirty": null}`, 0o600)
	write(t, h2.backups+".up-ran", "", 0o600)
	if out, code := h2.run("apply", map[string]string{"PULLGATE_TREE": h2.tree(a), "PULLGATE_SHA": sha1}); code != 1 {
		t.Fatalf("an old mark: code %d:\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(h2.backups+".state", "up-ran")); err != nil {
		t.Fatalf("the old mark was not carried over: %v", err)
	}
	if err := os.Remove(h2.backups + ".up-ran"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(h2.backups+".state", "up-ran")); err != nil {
		t.Fatal(err)
	}
	write(t, db2, `{"applied": [1, 2], "dirty": null}`, 0o600)
	if out, code := h2.run("apply", map[string]string{"PULLGATE_TREE": h2.tree(a), "PULLGATE_SHA": sha1}); code != 0 || strings.Contains(out, "refused") {
		t.Fatalf("first apply on an existing database: code %d:\n%s", code, out)
	}
}
