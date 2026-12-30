//go:build linux

package recipes_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/recipe/recipetest"
	"github.com/code6x/pullgate/internal/testgit"
)

// The fake migration tool writes its arguments, and whether it got the
// database URL by environment, to FAKE_LOG. With FAKE_SQLITE it runs the
// .sql files of the migrations folder that are not in the database yet,
// with Python's sqlite3, as dbmate would.
const fakeTool = `#!/bin/sh
echo "tool $* url_env=${DATABASE_URL:+set} pgpassword=${PGPASSWORD:+set} cwd=$(pwd)" >>"$FAKE_LOG"
dir=
while [ $# -gt 0 ]; do
	case $1 in
	--migrations-dir|-path) dir=$2; shift 2 ;;
	up) [ -z "$FAKE_UP_FAIL" ] || { echo "migration failed" >&2; exit 1; }
		[ -z "$FAKE_SQLITE" ] || /usr/bin/python3 -I -c '
import os, sqlite3, sys
db = sys.argv[1].split(":", 1)[1]
c = sqlite3.connect(db)
c.execute("create table if not exists schema_migrations (version text primary key)")
done = {r[0] for r in c.execute("select version from schema_migrations")}
for f in sorted(os.listdir(sys.argv[2])):
    v = f.split("_", 1)[0]
    if v not in done:
        c.executescript(open(os.path.join(sys.argv[2], f)).read())
        c.execute("insert into schema_migrations values (?)", (v,))
c.commit()
' "$DATABASE_URL" "$dir"
		exit 0 ;;
	status) exit "${FAKE_STATUS:-0}" ;;
	version) echo "${FAKE_VERSION:-0}"; exit 0 ;;
	*) shift ;;
	esac
done
`

const fakePgDump = `#!/bin/sh
echo "pg_dump $* host=$PGHOST user=$PGUSER db=$PGDATABASE password=${PGPASSWORD:+set} sslmode=$PGSSLMODE" >>"$FAKE_LOG"
[ -z "$FAKE_BACKUP_FAIL" ] || { echo "connection refused" >&2; exit 1; }
for a; do case $a in --file=*) echo dump >"${a#--file=}" ;; esac; done
`

// A stand-in for the sqlite3 program, only where the host has none: it
// does ".backup FILE" with Python's sqlite3. CI uses the real sqlite3.
const sqliteShim = `#!/usr/bin/python3 -I
import sqlite3, sys
args = [a for a in sys.argv[1:] if a != "-bail"]
db, cmd = args[0], args[1]
assert cmd.startswith(".backup '") and cmd.endswith("'"), cmd
dst = sqlite3.connect(cmd[len(".backup '"):-1])
sqlite3.connect(db).backup(dst)
dst.close()
`

const migURL = "postgres://app:pa55word@db.example.com:5432/appdb"

type mhost struct {
	*host
	cfgDir  string
	backups string
	urlFile string
	bin     string
}

func newMigrateHost(t *testing.T, extra string) *mhost {
	t.Helper()
	needPython(t)
	h := &host{t: t, recipe: unpack(t, recipeTarball(t, "migrate")), base: testgit.PrivateDir(t), env: map[string]string{}}
	m := &mhost{host: h, bin: filepath.Join(h.base, "bin")}
	tool := filepath.Join(m.bin, "dbmate")
	write(t, tool, fakeTool, 0o755)
	write(t, filepath.Join(m.bin, "pg_dump"), fakePgDump, 0o755)
	h.docker = tool
	h.log = filepath.Join(h.base, "calls.log")
	h.cosign = filepath.Join(h.base, "unused.log")
	m.cfgDir = filepath.Join(h.base, "etc-pullgate")
	m.backups = filepath.Join(h.base, "backups")
	m.urlFile = filepath.Join(m.cfgDir, "example.database-url")
	write(t, m.urlFile, migURL+"\n", 0o600)
	write(t, filepath.Join(m.cfgDir, "example.toml"), "on_failure = \"pause\"\n[repo]\nurl = \"x\"\n", 0o600)
	h.settings = filepath.Join(h.base, "etc", "example", "settings.toml")
	var b strings.Builder
	for _, l := range []string{`tool_path = "` + tool + `"`, `python3 = "` + python + `"`, `database_url_file = "` + m.urlFile + `"`,
		`backup = "postgres"`, `pg_dump = "` + filepath.Join(m.bin, "pg_dump") + `"`, `backup_dir = "` + m.backups + `"`,
		`min_free_mib = 1`, `config_dir = "` + m.cfgDir + `"`} {
		key, _, _ := strings.Cut(l, " ")
		if !strings.HasPrefix(extra, key+" ") && !strings.Contains(extra, "\n"+key+" ") {
			b.WriteString(l + "\n")
		}
	}
	write(t, h.settings, b.String()+extra, 0o644)
	return m
}

func TestMigrateCheck(t *testing.T) {
	t.Parallel()
	m1 := "migrations/20261101120000_create_users.sql"
	m2 := "migrations/20261102120000_add_email.sql"
	cases := []struct {
		name     string
		extra    string
		old, new map[string]string
		code     int
		want     string
	}{
		{"good dbmate", "", map[string]string{m1: "CREATE TABLE users (id int);"}, map[string]string{m1: "CREATE TABLE users (id int);", m2: "ALTER TABLE users ADD email text;"}, 0, "pass the checks"},
		{"a changed applied migration", "", map[string]string{m1: "CREATE TABLE users (id int);"}, map[string]string{m1: "CREATE TABLE users (id bigint);"}, 1, "was in the applied commit and changed"},
		{"a removed applied migration", "", map[string]string{m1: "x;", m2: "y;"}, map[string]string{m2: "y;"}, 1, "was in the applied commit and is gone"},
		{"a bad dbmate name", "", nil, map[string]string{"migrations/1_create.sql": "x;"}, 1, "does not match the names of dbmate (YYYYMMDDHHMMSS_name.sql)"},
		{"out of order", "", map[string]string{m2: "y;"}, map[string]string{m2: "y;", m1: "x;"}, 1, "would run out of order"},
		{"out of order, allowed", "allow_out_of_order = true\n", map[string]string{m2: "y;"}, map[string]string{m2: "y;", m1: "x;"}, 0, "pass the checks"},
		{"a symlink", "", nil, map[string]string{m1: "->/etc/passwd"}, 1, "is a symlink"},
		{"a large file", "", nil, map[string]string{m1: strings.Repeat("x", 1<<20+1)}, 1, "is larger than 1 MiB"},
		{"a folder", "", nil, map[string]string{"migrations/sub/x.sql": "x;"}, 1, "is a folder"},
		{"good golang-migrate", "tool = \"golang-migrate\"\n", nil, map[string]string{"migrations/1_init.up.sql": "x;", "migrations/1_init.down.sql": "y;"}, 0, "pass the checks"},
		{"golang-migrate with no down", "tool = \"golang-migrate\"\n", nil, map[string]string{"migrations/1_init.up.sql": "x;"}, 1, "has no down file"},
		{"a bad golang-migrate name", "tool = \"golang-migrate\"\n", nil, map[string]string{"migrations/1_init.sql": "x;"}, 1, "does not match the names of golang-migrate"},
		{"good atlas", "tool = \"atlas\"\n", nil, map[string]string{"migrations/20261101_init.sql": "x;", "migrations/atlas.sum": "h1:abc=\n20261101_init.sql h1:def=\n"}, 0, "pass the checks"},
		{"atlas.sum does not agree", "tool = \"atlas\"\n", nil, map[string]string{"migrations/20261101_init.sql": "x;", "migrations/20261102_more.sql": "y;", "migrations/atlas.sum": "h1:abc=\n20261101_init.sql h1:def=\n"}, 1, "atlas.sum and the files do not agree (20261102_more.sql)"},
		{"a bad atlas name", "tool = \"atlas\"\n", nil, map[string]string{"migrations/init.sql": "x;", "migrations/atlas.sum": "h1:a=\ninit.sql h1:b=\n"}, 1, "does not match the names of atlas"},
		{"allow_out_of_order with golang-migrate", "tool = \"golang-migrate\"\nallow_out_of_order = true\n", nil, map[string]string{"migrations/1_init.up.sql": "x;", "migrations/1_init.down.sql": "y;"}, 1, "works only with dbmate"},
		{"atlas with no atlas.sum", "tool = \"atlas\"\n", nil, map[string]string{"migrations/20261101_init.sql": "x;"}, 1, "has no atlas.sum"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newMigrateHost(t, c.extra)
			env := map[string]string{"PULLGATE_TREE": h.tree(c.new)}
			if c.old != nil {
				env["PULLGATE_OLD_TREE"] = h.tree(c.old)
			}
			out, code := h.run("check", env)
			if code != c.code || !strings.Contains(out, c.want) {
				t.Fatalf("code %d, want %d and %q:\n%s", code, c.code, c.want, out)
			}
			if h.dockerLog() != "" {
				t.Fatalf("a tool ran in check:\n%s", h.dockerLog())
			}
		})
	}
	t.Run("exit 3 when no migration changed", func(t *testing.T) {
		h := newMigrateHost(t, "")
		files := map[string]string{m1: "x;", "app/config.yml": "a: 1\n"}
		old, tr := h.tree(files), h.tree(files)
		for _, c := range []struct {
			changed []string
			want    int
		}{{[]string{"app/config.yml"}, 3}, {[]string{"migrations/20261102120000_x.sql"}, 0}, {[]string{"migrationsx/a"}, 3}} {
			out, code := h.run("check", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_OLD_TREE": old, "PULLGATE_CHANGED_FILES": h.changed(c.changed...)})
			if code != c.want {
				t.Fatalf("%v: code %d, want %d:\n%s", c.changed, code, c.want, out)
			}
		}
	})
}

func TestMigrateSummary(t *testing.T) {
	t.Parallel()
	h := newMigrateHost(t, "")
	old := h.tree(map[string]string{"migrations/20261101120000_init.sql": "CREATE TABLE users (id int);"})
	files := map[string]string{
		"migrations/20261101120000_init.sql":      "CREATE TABLE users (id int);",
		"migrations/20261107120000_updown.sql":    "-- migrate:up\nCREATE TABLE b (id int);\n-- migrate:down\nDROP TABLE b;\n",
		"migrations/20261109120000_indented.sql":  "-- migrate:up\nCREATE TABLE c (id int);\n  -- migrate:down\nDROP TABLE users;\n",
		"migrations/20261108120000_backslash.sql": "SET p = 'C:\\'; DELETE FROM users; SELECT '';\n",
		"migrations/20261102120000_more.sql": "-- a comment\nCREATE TABLE a (id int);\nCREATE INDEX i ON a (id);\nALTER TABLE users ADD email text;\nALTER TABLE users ADD x text;\n" +
			"INSERT INTO a VALUES ('DELETE FROM a');\n",
		"migrations/20261103120000_risky.sql":    "DROP TABLE old;\nTRUNCATE logs;\nALTER TABLE users RENAME COLUMN a TO b;\nALTER TABLE users ALTER COLUMN id TYPE bigint;\nDELETE FROM sessions;\nUPDATE users SET x = 1;\nDELETE FROM a WHERE id = 1;\n",
		"migrations/20261104120000_contract.sql": "-- pullgate: contract\nALTER TABLE users DROP COLUMN legacy;\n",
		"migrations/20261105120000_hidden.sql":   "INSERT INTO t VALUES ('--'); TRUNCATE t2;\n/*! DELETE FROM x */;\n",
		"migrations/20261106120000_host.sql":     "ATTACH DATABASE '/root/x' AS k;\nVACUUM INTO '/tmp/y';\nCOPY t TO PROGRAM 'id';\n",
	}
	tr := h.tree(files)
	out, code := h.run("summary", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_OLD_TREE": old})
	if code != 0 {
		t.Fatalf("code %d:\n%s", code, out)
	}
	// More than 10 warnings are joined, so read those of each file alone.
	for n, sql := range files {
		if strings.Contains(n, "_init") {
			continue
		}
		one, code := h.run("summary", map[string]string{"PULLGATE_TREE": h.tree(map[string]string{"migrations/20261101120000_init.sql": files["migrations/20261101120000_init.sql"], n: sql}), "PULLGATE_OLD_TREE": old})
		if code != 0 {
			t.Fatalf("%s: code %d:\n%s", n, code, one)
		}
		out += one
	}
	for _, want := range []string{
		"migrations: 8 new in migrations (dbmate)",
		"WARN: 20261109120000_indented.sql: DROP",
		"+ 20261107120000_updown.sql: CREATE TABLE 1\n",
		"WARN: 20261108120000_backslash.sql: DELETE with no WHERE",
		"+ 20261102120000_more.sql: ALTER TABLE 2, CREATE INDEX 1, CREATE TABLE 1, INSERT 1",
		"+ 20261103120000_risky.sql:",
		"WARN: 20261103120000_risky.sql: DROP",
		"WARN: 20261103120000_risky.sql: TRUNCATE",
		"WARN: 20261103120000_risky.sql: RENAME",
		"WARN: 20261103120000_risky.sql: ALTER ... TYPE",
		"WARN: 20261103120000_risky.sql: DELETE with no WHERE",
		"WARN: 20261103120000_risky.sql: UPDATE with no WHERE",
		"WARN: 20261104120000_contract.sql is a contract step",
		"WARN: 20261105120000_hidden.sql: TRUNCATE",
		"WARN: 20261105120000_hidden.sql: DELETE with no WHERE",
		"WARN: 20261106120000_host.sql: ATTACH (another database file)",
		"WARN: 20261106120000_host.sql: VACUUM INTO (writes a file)",
		"WARN: 20261106120000_host.sql: COPY (files or programs)",
		"backup: postgres, before the migration",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "20261107120000_updown.sql: DROP") || strings.Contains(out, "20261102120000_more.sql: DROP") || strings.Contains(out, "20261102120000_more.sql: DELETE") {
		t.Errorf("a comment or a string gave a warning:\n%s", out)
	}
	if strings.Contains(out, "users") || strings.Contains(out, "sessions") {
		t.Errorf("the summary shows SQL text:\n%s", out)
	}
	h2 := newMigrateHost(t, "backup = \"none\"\n")
	out, _ = h2.run("summary", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_OLD_TREE": old})
	if !strings.HasPrefix(out, "WARN: no backup before this migration") {
		t.Fatalf("no backup warning first:\n%s", out)
	}
}

func TestMigrateApply(t *testing.T) {
	t.Parallel()
	h := newMigrateHost(t, "backup_keep = 2\n")
	old := h.tree(map[string]string{"migrations/20261101120000_init.sql": "x;"})
	tr := h.tree(map[string]string{"migrations/20261101120000_init.sql": "x;", "migrations/20261102120000_more.sql": "y;"})
	report := filepath.Join(h.base, "report")
	apply := func(extra map[string]string) (string, int) {
		write(t, report, "", 0o600)
		env := map[string]string{"PULLGATE_TREE": tr, "PULLGATE_OLD_TREE": old, "PULLGATE_SHA": sha2, "PULLGATE_REPORT_FILE": report}
		for k, v := range extra {
			env[k] = v
		}
		h.resetLogs()
		return h.run("apply", env)
	}
	backups := func() []string {
		ents, _ := os.ReadDir(h.backups)
		var n []string
		for _, e := range ents {
			n = append(n, e.Name())
		}
		return n
	}

	t.Run("a rollback is refused", func(t *testing.T) {
		out, code := apply(map[string]string{"PULLGATE_ROLLBACK": "1", "PULLGATE_REPORT_FILE": ""})
		if code != 1 || !strings.Contains(out, "a migration is never rolled back") || h.dockerLog() != "" {
			t.Fatalf("code %d:\n%s\n%s", code, out, h.dockerLog())
		}
	})
	t.Run("on_failure = rollback is refused before any change", func(t *testing.T) {
		cfg := filepath.Join(h.cfgDir, "example.toml")
		write(t, cfg, "on_failure = \"rollback\"\n[repo]\nurl = \"x\"\n", 0o600)
		defer write(t, cfg, "[repo]\nurl = \"x\"\n", 0o600) // a missing key: the default, pause
		out, code := apply(nil)
		if code != 1 || !strings.Contains(out, "sets on_failure to \"rollback\"") || h.dockerLog() != "" || len(backups()) != 0 {
			t.Fatalf("code %d:\n%s\n%s", code, out, h.dockerLog())
		}
		for _, form := range []string{"\"on_failure\" = \"rollback\"\n", "on_failure = \"\"\"rollback\"\"\"\n", "on_failure = '''rollback'''\n", "mode = \"auto\"\n"} {
			write(t, cfg, form+"[repo]\nurl = \"x\"\n", 0o600)
			out, code := apply(nil)
			if code != 1 || !strings.Contains(out, "Nothing was changed") || h.dockerLog() != "" {
				t.Fatalf("%q: code %d:\n%s\n%s", form, code, out, h.dockerLog())
			}
		}
	})
	t.Run("a .env of the tree is never read: the tool runs in a private folder", func(t *testing.T) {
		tr2 := h.tree(map[string]string{"migrations/20261101120000_init.sql": "x;", "migrations/20261102120000_more.sql": "y;", ".env": "DBMATE_MIGRATIONS_TABLE=x\n"})
		write(t, report, "", 0o600)
		h.resetLogs()
		if out, code := h.run("apply", map[string]string{"PULLGATE_TREE": tr2, "PULLGATE_OLD_TREE": old, "PULLGATE_SHA": sha2}); code != 0 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		if strings.Contains(h.dockerLog(), "cwd="+tr2) || !strings.Contains(h.dockerLog(), "cwd=/tmp/") {
			t.Fatalf("the tool ran in the tree:\n%s", h.dockerLog())
		}
	})
	t.Run("a failed backup migrates nothing", func(t *testing.T) {
		before := len(backups())
		out, code := apply(map[string]string{"FAKE_BACKUP_FAIL": "1"})
		if code != 1 || !strings.Contains(out, "Nothing was migrated") || strings.Contains(h.dockerLog(), "tool ") {
			t.Fatalf("code %d:\n%s\n%s", code, out, h.dockerLog())
		}
		if len(backups()) != before {
			t.Fatalf("a failed backup left %v", backups())
		}
	})
	t.Run("too little free space migrates nothing", func(t *testing.T) {
		h2 := newMigrateHost(t, "min_free_mib = 999999999\n")
		write(t, filepath.Join(h2.cfgDir, "example.toml"), "[repo]\nurl = \"x\"\n", 0o600)
		out, code := h2.run("apply", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_OLD_TREE": old, "PULLGATE_SHA": sha2})
		if code != 1 || !strings.Contains(out, "less than min_free_mib") || h2.dockerLog() != "" {
			t.Fatalf("code %d:\n%s\n%s", code, out, h2.dockerLog())
		}
	})
	t.Run("the backup, the migration, the report, and no URL in argv", func(t *testing.T) {
		out, code := apply(nil)
		if code != 0 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		log := h.dockerLog()
		if strings.Contains(log, "pa55word") && !strings.Contains(log, "password=set") {
			t.Fatalf("the password is in the log:\n%s", log)
		}
		if strings.Contains(log, migURL) || strings.Contains(log, "pa55word") {
			t.Fatalf("the URL or the password is in argv:\n%s", log)
		}
		pg := strings.Index(log, "pg_dump --format=custom --no-password --file="+h.backups+"/")
		up := strings.Index(log, "--no-dump-schema up url_env=set")
		if pg < 0 || up < 0 || pg > up || !strings.Contains(log, "host=db.example.com user=app db=appdb password=set") {
			t.Fatalf("want the backup, then dbmate up with the URL by environment:\n%s", log)
		}
		rep := string(must(os.ReadFile(report)))
		if !strings.Contains(rep, "migrated 20261102120000_more.sql") || !strings.Contains(rep, "backup: "+h.backups+"/") || strings.Contains(rep, "20261101120000_init") {
			t.Fatalf("report:\n%s", rep)
		}
		fi, err := os.Stat(filepath.Join(h.backups, backups()[0]))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("backup mode: %v %v", fi, err)
		}
	})
	t.Run("old backups beyond backup_keep go", func(t *testing.T) {
		for _, n := range []string{"20260101-000000-aaaaaaaaaaaa", "20260102-000000-bbbbbbbbbbbb"} {
			write(t, filepath.Join(h.backups, n), "old", 0o600)
		}
		write(t, filepath.Join(h.backups, "keep-me.txt"), "x", 0o600)
		if out, code := apply(nil); code != 0 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		got := backups()
		if len(got) != 3 || got[2] != "keep-me.txt" || strings.HasPrefix(got[0], "202601") || strings.HasPrefix(got[1], "202601") {
			t.Fatalf("backups %v: want the 2 newest and the file that is not a backup", got)
		}
	})
	t.Run("a failed migration says how to go on", func(t *testing.T) {
		out, code := apply(map[string]string{"FAKE_UP_FAIL": "1"})
		if code != 1 || !strings.Contains(out, "The SHA is held. Fix it forward with a new migration, or restore the backup") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
}

func TestMigrateAtlasAndGolangMigrate(t *testing.T) {
	t.Parallel()
	h := newMigrateHost(t, "tool = \"atlas\"\n")
	tr := h.tree(map[string]string{"migrations/20261101_init.sql": "x;", "migrations/atlas.sum": "h1:a=\n20261101_init.sql h1:b=\n"})
	if out, code := h.run("apply", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_SHA": sha1}); code != 0 {
		t.Fatalf("atlas: code %d:\n%s", code, out)
	}
	if !strings.Contains(h.dockerLog(), "tool migrate apply --config file://") || !strings.Contains(h.dockerLog(), "--env pullgate url_env=set") || strings.Contains(h.dockerLog(), "pa55word") {
		t.Fatalf("atlas calls:\n%s", h.dockerLog())
	}
	g := newMigrateHost(t, "tool = \"golang-migrate\"\n")
	tg := g.tree(map[string]string{"migrations/1_init.up.sql": "x;", "migrations/1_init.down.sql": "y;"})
	if out, code := g.run("apply", map[string]string{"PULLGATE_TREE": tg, "PULLGATE_SHA": sha1}); code != 0 {
		t.Fatalf("golang-migrate: code %d:\n%s", code, out)
	}
	// golang-migrate takes the URL only in argv (docs/database-migrations.md).
	if !strings.Contains(g.dockerLog(), "-database postgres://app@db.example.com:5432/appdb up url_env= pgpassword=set") || strings.Contains(g.dockerLog(), "pa55word") {
		t.Fatalf("golang-migrate calls:\n%s", g.dockerLog())
	}
}

// TestMigrateSQLite runs the whole path with SQLite: a database with the
// first migration, a commit with a second one, the backup, the migration,
// and a restore of the backup that brings back the database before it.
func TestMigrateSQLite(t *testing.T) {
	t.Parallel()
	h := newMigrateHost(t, "backup = \"sqlite\"\n")
	sqlite := "/usr/bin/sqlite3"
	if _, err := os.Stat(sqlite); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("%s is needed in CI: %v", sqlite, err)
		}
		sqlite = filepath.Join(h.bin, "sqlite3")
		write(t, sqlite, sqliteShim, 0o755)
	}
	if err := os.WriteFile(h.settings, append(must(os.ReadFile(h.settings)), []byte("sqlite3 = \""+sqlite+"\"\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(h.base, "data", "app.db")
	if err := os.MkdirAll(filepath.Dir(db), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, h.urlFile, "sqlite:"+db+"\n", 0o600)
	h.env["FAKE_SQLITE"] = "1"
	m1 := map[string]string{"migrations/20261101120000_init.sql": "CREATE TABLE users (id int);\nINSERT INTO users VALUES (1);\n"}
	t1 := h.tree(m1)
	m2 := map[string]string{"migrations/20261101120000_init.sql": m1["migrations/20261101120000_init.sql"],
		"migrations/20261102120000_drop.sql": "-- pullgate: contract\nDROP TABLE users;\nCREATE TABLE accounts (id int);\n"}
	t2 := h.tree(m2)
	// The first apply: an empty database file, then the first migration.
	write(t, db, "", 0o600)
	if out, code := h.run("apply", map[string]string{"PULLGATE_TREE": t1, "PULLGATE_SHA": sha1}); code != 0 {
		t.Fatalf("apply 1: code %d:\n%s", code, out)
	}
	tables := func(path string) string {
		out, err := exec.Command(python, "-I", "-c", "import sqlite3,sys; print(' '.join(sorted(r[0] for r in sqlite3.connect(sys.argv[1]).execute(\"select name from sqlite_master where type='table'\"))))", path).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if got := tables(db); got != "schema_migrations users" {
		t.Fatalf("after apply 1: %q", got)
	}
	out, code := h.run("apply", map[string]string{"PULLGATE_TREE": t2, "PULLGATE_OLD_TREE": t1, "PULLGATE_SHA": sha2})
	if code != 0 {
		t.Fatalf("apply 2: code %d:\n%s", code, out)
	}
	if got := tables(db); got != "accounts schema_migrations" {
		t.Fatalf("after apply 2: %q", got)
	}
	ents, _ := os.ReadDir(h.backups)
	if len(ents) != 2 {
		t.Fatalf("backups: %v", ents)
	}
	last := filepath.Join(h.backups, ents[1].Name())
	if !strings.HasSuffix(last, sha2[:12]) {
		t.Fatalf("the newest backup is %s", last)
	}
	// Restore by hand, as the docs say: the backup is the database before
	// the second migration.
	if err := os.WriteFile(db, must(os.ReadFile(last)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := tables(db); got != "schema_migrations users" {
		t.Fatalf("after the restore: %q", got)
	}
	if out, err := exec.Command(python, "-I", "-c", "import sqlite3,sys; print(sqlite3.connect(sys.argv[1]).execute('select count(*) from users').fetchone()[0])", db).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "1" {
		t.Fatalf("the rows after the restore: %s %v", out, err)
	}
}

func TestMigrateHealth(t *testing.T) {
	t.Parallel()
	tr := map[string]string{"migrations/1_init.up.sql": "x;", "migrations/1_init.down.sql": "y;", "migrations/2_more.up.sql": "x;", "migrations/2_more.down.sql": "y;"}
	cases := []struct {
		name, extra string
		env         map[string]string
		code        int
		want        string
	}{
		{"dbmate: no pending", "", map[string]string{"FAKE_STATUS": "0"}, 0, "no pending migration"},
		{"dbmate: pending", "", map[string]string{"FAKE_STATUS": "1"}, 1, "shows a pending migration"},
		{"golang-migrate: no pending", "tool = \"golang-migrate\"\n", map[string]string{"FAKE_VERSION": "2"}, 0, "no pending migration"},
		{"golang-migrate: pending", "tool = \"golang-migrate\"\n", map[string]string{"FAKE_VERSION": "1"}, 1, "a migration is pending"},
		{"golang-migrate: dirty", "tool = \"golang-migrate\"\n", map[string]string{"FAKE_VERSION": "2 (dirty)"}, 1, "the database is dirty at 2 (dirty)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newMigrateHost(t, c.extra)
			env := map[string]string{"PULLGATE_TREE": h.tree(tr)}
			for k, v := range c.env {
				env[k] = v
			}
			out, code := h.run("health", env)
			if code != c.code || !strings.Contains(out, c.want) {
				t.Fatalf("code %d, want %d and %q:\n%s", code, c.code, c.want, out)
			}
		})
	}
}

func TestMigrateFetch(t *testing.T) {
	t.Parallel()
	b := recipeTarball(t, "migrate")
	rel := recipetest.New(t)
	u := rel.Publish(version, "pullgate_"+version+"_recipe_migrate.tar.gz", b)
	var out bytes.Buffer
	f := &recipe.Fetcher{Dir: filepath.Join(testgit.PrivateDir(t), "recipes"), UID: uint32(os.Geteuid()), GH: rel.GH, Out: &out,
		Look: func(n string) (string, error) { return "/usr/bin/" + n, nil }}
	res, err := f.Fetch(context.Background(), u)
	if err != nil {
		t.Fatalf("fetch: %v\n%s", err, out.String())
	}
	tpl := must(os.ReadFile(filepath.Join(res.Dir, "migrate.toml.in")))
	filled := strings.NewReplacer("@NAME@", "example-db", "@HOST@", "example-host", "@REPO_URL@", "ssh://git@git.example.com/config-repo.git",
		"@BRANCH@", "main", "@RECIPE_DIR@", res.Dir).Replace(string(tpl))
	filled = "mode = \"ask\"\n" + strings.Replace(filled, "[repo]\n", "[repo]\ndeploy_key = \"/etc/pullgate/k\"\nknown_hosts = \"/etc/pullgate/h\"\n", 1)
	c, err := config.Parse("example-db.toml", "example-db", []byte(filled))
	if err != nil {
		t.Fatalf("the template is not a valid config: %v", err)
	}
	if c.OnFailure != "pause" || len(c.Watch.Paths) != 1 || c.Watch.Paths[0] != "migrations/**" {
		t.Fatalf("config %+v", c)
	}
}

func TestMigrateURL(t *testing.T) {
	t.Parallel()
	needPython(t)
	dir := unpack(t, recipeTarball(t, "migrate"))
	f := filepath.Join(testgit.PrivateDir(t), "url")
	part := func(url, p string) (string, error) {
		write(t, f, url+"\n", 0o600)
		out, err := exec.Command(python, "-I", filepath.Join(dir, "migrate.py"), "url", "--file", f, "--part", p).Output()
		return strings.TrimSpace(string(out)), err
	}
	for _, c := range []struct{ url, part, want string }{
		{"sqlite:/var/lib/app.db", "path", "/var/lib/app.db"},
		{"sqlite3://data/app.db", "path", ""},
		{"mysql://u:p%40ss@tcp(db.example.com:3306)/app", "host", "db.example.com"},
		{"mysql://u:p%40ss@tcp(db.example.com:3306)/app", "port", "3306"},
		{"mysql://u:p%40ss@tcp(db.example.com:3306)/app", "password", "p@ss"},
		{"mysql://u:p%40ss@tcp(db.example.com:3306)/app", "db", "app"},
		{"postgres://u:p@[::1]:5432/d", "nopass", "postgres://u@[::1]:5432/d"},
		{"postgres://u:p@h/d?sslmode=verify-full", "pg:PGSSLMODE", "verify-full"},
	} {
		got, err := part(c.url, c.part)
		if err != nil || got != c.want {
			t.Errorf("%s %s: %q %v, want %q", c.url, c.part, got, err, c.want)
		}
	}
	if _, err := part("postgres://u:p@h/d?search_path=x", "pg:PGSSLMODE"); err == nil {
		t.Error("an unknown query key must fail")
	}
}

func TestMigratePgQuery(t *testing.T) {
	t.Parallel()
	h := newMigrateHost(t, "")
	tr := h.tree(map[string]string{"migrations/20261101120000_init.sql": "x;"})
	write(t, h.urlFile, "postgres://app:pa55word@db.example.com/appdb?sslmode=verify-full\n", 0o600)
	if out, code := h.run("apply", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_SHA": sha1}); code != 0 || !strings.Contains(h.dockerLog(), "sslmode=verify-full") {
		t.Fatalf("sslmode: code %d:\n%s\n%s", code, out, h.dockerLog())
	}
	h.resetLogs()
	write(t, h.urlFile, "postgres://app:pa55word@db.example.com/appdb?search_path=x\n", 0o600)
	out, code := h.run("apply", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_SHA": sha1})
	if code != 1 || !strings.Contains(out, "Nothing was migrated") || strings.Contains(h.dockerLog(), "tool ") {
		t.Fatalf("an unknown query key: code %d:\n%s\n%s", code, out, h.dockerLog())
	}
}
