//go:build linux

package recipes_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// testBackup is an outside backup adapter for the tests: a "remote"
// snapshot, kept as a file in the folder of its setting dir.
// TESTBACKUP_BUG makes it go wrong on purpose: create-fail, verify-fail,
// receipt-password (the password of the URL in the receipt), receipt-token
// (a signed URL in the receipt), create-noeol (more than 64 KiB on stderr,
// with no newline at the end), preview-warn (a warning in the preview).
const testBackup = `#!/usr/bin/python3 -I
import json, os, sys, time, urllib.parse
C = "pullgate-migrate-backup/1"
BUG = os.environ.get("TESTBACKUP_BUG", "")
try:
    req = json.loads(sys.stdin.read())
except ValueError:
    sys.exit("not JSON")
if not isinstance(req, dict) or req.get("contract") != C or req.get("op") not in ("describe", "preview", "create", "verify", "prune"):
    sys.exit("bad request")
for k in req.get("settings", {}):
    if k != "dir":
        sys.exit("unknown setting " + k)
def out(d):
    print(json.dumps(dict([("contract", C)] + list(d.items()))))
    sys.exit(0)
op = req["op"]
if op == "describe":
    out({"name": "test-remote", "version": "0.1.0", "tool_tested": "none", "settings": {"dir": {"type": "string", "default": ""}},
         "backup": {"kind": "remote", "scope": "the test database", "point": "one point in time"}})
if op == "preview":
    out({"question": ["backup: a test-remote snapshot, before the migration"] + (["WARN: the backup leaves out one schema"] if BUG == "preview-warn" else [])})
d = req["settings"]["dir"]
u = urllib.parse.urlsplit(os.environ["PULLGATE_DB_URL"])
covers = "database %s" % u.path.lstrip("/")
if op == "create":
    if BUG == "create-fail":
        sys.exit("the snapshot service said no")
    if BUG == "create-noeol":
        sys.stderr.write("x" * 70000 + "\nthe snapshot service said no")
        sys.exit(1)
    sid = "snap-%d" % len(os.listdir(d))
    open(os.path.join(d, sid), "w").write(covers)
    loc = "snapshot " + sid
    if BUG == "receipt-password":
        loc += " (made with password %s)" % u.password
    if BUG == "receipt-token":
        loc = "https://store.example.com/" + sid + "?X-Amz-Signature=0123abcd"
    out({"receipt": {"id": sid, "kind": "remote", "location": loc, "covers": covers, "time": time.strftime("%Y-%m-%dT%H:%M:%SZ"),
                     "restore": ["restore the snapshot %s with the test tool" % sid]}})
if op == "verify":
    r = req["receipt"]
    if BUG == "verify-fail" or not os.path.exists(os.path.join(d, r["id"])) or r["covers"] != covers:
        sys.exit("the snapshot is not complete")
    out({"result": "ok"})
out({"result": "ok"})
`

// backupHost is a migrate host with the test backup adapter at an
// absolute path, pinned by its SHA-256, and the new form of the settings.
func backupHost(t *testing.T) (*mhost, string) {
	t.Helper()
	h := newMigrateHost(t, "")
	p := filepath.Join(h.bin, "test-backup")
	write(t, p, testBackup, 0o755)
	sum := sha256.Sum256([]byte(testBackup))
	snaps := filepath.Join(h.base, "snapshots")
	if err := os.MkdirAll(snaps, 0o700); err != nil {
		t.Fatal(err)
	}
	var keep []string
	for _, l := range strings.Split(string(must(os.ReadFile(h.settings))), "\n") {
		k, _, _ := strings.Cut(l, " ")
		if k != "backup" && k != "backup_dir" && k != "pg_dump" && k != "min_free_mib" && l != "" {
			keep = append(keep, l)
		}
	}
	s := strings.Join(keep, "\n") + "\nbackup = \"" + p + "\"\nbackup_sha256 = \"" + hex.EncodeToString(sum[:]) + "\"\nstate_dir = \"" +
		filepath.Join(h.base, "state") + "\"\n[backup_settings]\ndir = \"" + snaps + "\"\n"
	write(t, h.settings, s, 0o644)
	return h, snaps
}

func TestMigrateBackupAdapterConformance(t *testing.T) {
	needPython(t)
	dir := unpack(t, recipeTarball(t, "migrate"))
	for _, a := range []string{"postgres", "mysql", "sqlite", "command"} {
		t.Run(a, func(t *testing.T) {
			cmdOut, code := backupSuite(t, dir, a, filepath.Join(dir, "conformance", "backup-"+a+".json"))
			if code != 0 || strings.Contains(cmdOut, "FAIL") {
				t.Fatalf("code %d:\n%s", code, cmdOut)
			}
			for _, want := range []string{"ok describe", "ok bad_requests", "ok preview", "ok create_verify", "ok not_finished", "ok old_file", "ok other_target", "ok prune", "ok create_fails"} {
				if !strings.Contains(cmdOut, want+"\n") {
					t.Errorf("no %q in:\n%s", want, cmdOut)
				}
			}
		})
	}
}

func backupSuite(t *testing.T, recipe, adapter, profile string) (string, int) {
	t.Helper()
	cmd := []string{python, "-I", filepath.Join(recipe, "conformance", "backup_suite.py"), "--adapter", adapter, "--profile", profile}
	return runCmd(t, cmd)
}

func TestMigrateOutsideBackupAdapter(t *testing.T) {
	t.Parallel()
	needPython(t)
	files := map[string]string{"migrations/20261101120000_init.sql": "CREATE TABLE a (id int);"}
	apply := func(t *testing.T, h *mhost, bug string) (string, string, int) {
		t.Helper()
		report := filepath.Join(h.base, "report")
		write(t, report, "", 0o600)
		h.env["TESTBACKUP_BUG"] = bug
		h.resetLogs()
		out, code := h.run("apply", map[string]string{"PULLGATE_TREE": h.tree(files), "PULLGATE_SHA": sha1, "PULLGATE_REPORT_FILE": report})
		return out, string(must(os.ReadFile(report))), code
	}
	t.Run("the receipt is in the report and in the state", func(t *testing.T) {
		h, _ := backupHost(t)
		out, rep, code := apply(t, h, "")
		if code != 0 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		for _, w := range []string{"migrated 20261101120000_init.sql", "backup: snapshot snap-0", "backup covers: database appdb", "restore: restore the snapshot snap-0 with the test tool"} {
			if !strings.Contains(rep, w) {
				t.Errorf("no %q in the report:\n%s", w, rep)
			}
		}
		st := string(must(os.ReadFile(filepath.Join(h.base, "state", "receipts.jsonl"))))
		if !strings.Contains(st, `"id": "snap-0"`) || !strings.Contains(st, `"sha": "`+sha1+`"`) {
			t.Fatalf("receipts: %s", st)
		}
		idx := strings.Index(h.dockerLog(), "--no-dump-schema up")
		if idx < 0 {
			t.Fatalf("no up:\n%s", h.dockerLog())
		}
	})
	t.Run("a failed up still has the restore lines in the report", func(t *testing.T) {
		h, _ := backupHost(t)
		h.env["FAKE_UP_FAIL"] = "1"
		out, rep, code := apply(t, h, "")
		if code != 1 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		for _, w := range []string{"the database may have changed", "backup: snapshot snap-0", "restore: restore the snapshot snap-0 with the test tool"} {
			if !strings.Contains(rep, w) {
				t.Errorf("no %q in the report:\n%s", w, rep)
			}
		}
	})
	for i, c := range []struct{ bug, want, secret, url string }{
		{"create-fail", "Nothing was migrated: migrate.py backup: create of the backup adapter test-remote failed (exit 1): the snapshot service said no", "", ""},
		{"create-noeol", "Nothing was migrated: migrate.py backup: create of the backup adapter test-remote failed (exit 1): the snapshot service said no", "", ""},
		{"verify-fail", "the backup is not complete or does not cover the database", "", ""},
		{"receipt-password", "the receipt of the backup holds a secret", "pa55word", ""},
		{"receipt-password", "the receipt of the backup holds a secret", "pa%40ss", "postgres://app:pa%40ss@db.example.com:5432/appdb"},
		{"receipt-token", "the receipt of the backup holds a secret", "X-Amz-Signature", ""},
	} {
		t.Run(fmt.Sprintf("%s %d migrates nothing", c.bug, i), func(t *testing.T) {
			h, _ := backupHost(t)
			if c.url != "" {
				write(t, h.urlFile, c.url+"\n", 0o600)
			}
			out, rep, code := apply(t, h, c.bug)
			if code != 1 || !strings.Contains(out, c.want) || !strings.Contains(out, "Nothing was migrated") {
				t.Fatalf("code %d:\n%s", code, out)
			}
			if strings.Contains(h.dockerLog(), " up ") {
				t.Fatalf("the migration ran:\n%s", h.dockerLog())
			}
			if c.secret != "" && (strings.Contains(rep, c.secret) || strings.Contains(out, c.secret)) {
				t.Fatalf("the secret reached the report or the output:\nreport: %s\nout: %s", rep, out)
			}
			if _, err := os.Stat(filepath.Join(h.base, "state", "receipts.jsonl")); err == nil {
				t.Fatal("a receipt was kept")
			}
		})
	}
	t.Run("a weak password that is also a name in the receipt is no secret", func(t *testing.T) {
		h, _ := backupHost(t)
		write(t, h.urlFile, "postgres://app:appdb@db.example.com:5432/appdb\n", 0o600)
		out, rep, code := apply(t, h, "")
		if code != 0 || !strings.Contains(rep, "backup covers: database appdb") {
			t.Fatalf("code %d:\n%s\nreport: %s", code, out, rep)
		}
	})
	t.Run("the summary has the adapter's line and no warning", func(t *testing.T) {
		h, _ := backupHost(t)
		out, code := h.run("summary", map[string]string{"PULLGATE_TREE": h.tree(files)})
		if code != 0 || !strings.Contains(out, "backup: a test-remote snapshot, before the migration") || strings.Contains(out, "WARN: no backup") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("a backup adapter whose SHA-256 does not match is refused", func(t *testing.T) {
		h, _ := backupHost(t)
		write(t, filepath.Join(h.bin, "test-backup"), testBackup+"# changed\n", 0o755)
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(files)})
		if code != 1 || !strings.Contains(out, "is not backup_sha256 in the settings") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("the old backup keys and [backup_settings] together are refused", func(t *testing.T) {
		h, _ := backupHost(t)
		s := string(must(os.ReadFile(h.settings)))
		write(t, h.settings, strings.Replace(s, "state_dir = ", "backup_keep = 3\nstate_dir = ", 1), 0o644)
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(files)})
		if code != 1 || !strings.Contains(out, "Fix: move them into [backup_settings]") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
}

func runCmd(t *testing.T, argv []string) (string, int) {
	t.Helper()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = []string{"PATH=" + sysPath}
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

func TestMySQLBackupTCP(t *testing.T) {
	t.Parallel()
	needPython(t)
	dir := unpack(t, recipeTarball(t, "migrate"))
	base := filepath.Dir(dir)
	fake := filepath.Join(base, "mysqldump")
	write(t, fake, `#!/bin/sh
set -eu
touch "$0.called"
for arg do
 case "$arg" in
 --defaults-extra-file=*)
 file=${arg#*=}
 grep -Fxq '[client]' "$file"
 grep -Fxq 'protocol=tcp' "$file"
 grep -Fxq 'host="localhost"' "$file"
 grep -Fxq "port=$WANT_PORT" "$file" ;;
 --result-file=*) echo '-- Dump completed' > "${arg#*=}" ;;
 esac
done
`, 0o755)
	req := fmt.Sprintf(`{"contract":"pullgate-migrate-backup/1","op":"create","instance":"example","sha":%q,"settings":{"mysqldump":%q,"backup_dir":%q,"min_free_mib":1}}`, sha1, fake, filepath.Join(base, "bk"))
	for _, c := range []struct{ target, port string }{ // no port: refused
		{"localhost:3307/appdb", "3307"},
		{"tcp(localhost:3307)/appdb", "3307"},
		{"localhost/appdb", "3306"},
		{"/appdb", ""},
		{"unix(/tmp/mysql.sock)/appdb", ""},
		{"localhost/appdb?socket=/tmp/mysql.sock", ""},
		{"localhost/appdb?protocol=socket", ""},
		{"%2Ftmp%2Fmysql.sock/appdb", ""},
	} {
		target := c.target
		cmd := exec.Command(python, "-I", "-B", filepath.Join(dir, "backups", "mysql"))
		cmd.Env = []string{"PATH=" + sysPath, "PULLGATE_DB_URL=mysql://app@" + target, "WANT_PORT=" + c.port}
		cmd.Stdin = strings.NewReader(req)
		out, err := cmd.CombinedOutput()
		if c.port != "" {
			if err != nil || !strings.Contains(string(out), "mysql --protocol=tcp --host=HOST --port=PORT DATABASE") {
				t.Errorf("%s: expected TCP dump and restore guidance", target)
			}
			if err := os.Remove(fake + ".called"); err != nil {
				t.Fatal(err)
			}
		} else {
			if err == nil || !strings.Contains(string(out), "Fix: use a TCP host") {
				t.Errorf("%s: expected TCP host error", target)
			}
			if _, err := os.Stat(fake + ".called"); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s: dump was called", target)
			}
		}
	}
}
