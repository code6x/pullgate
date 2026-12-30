# The migrate recipe

This recipe runs database migrations from the repo with an existing tool,
with a backup first, and never rolls them back. Read
[docs/database-migrations.md](../../../docs/database-migrations.md)
first: it says why, and how to change a schema in steps.

The recipe knows no migration tool. Each tool is an **adapter**: a small
program behind a fixed contract (below). The recipe ships three:
`adapters/dbmate`, `adapters/golang-migrate` and `adapters/atlas`. An
outside adapter plugs in the same way, by its absolute path and its
SHA-256. The recipe keeps the rules that are the same for every tool.

It is one of the recipes that pullgate ships (README "Recipes that
pullgate ships"): `pullgate_X.Y.Z_recipe_migrate.tar.gz` in each release.

## Set it up

```sh
pullgate bootstrap --recipe https://github.com/code6x/pullgate/releases/download/vX.Y.Z/pullgate_X.Y.Z_recipe_migrate.tar.gz \
    --instance example-db --repo git@git.example.com:example-org/config-repo.git
```

`setup` writes `/etc/pullgate-recipes/NAME/settings.toml` with the
defaults if there is none, and checks the adapter, its settings, its
programs and the database URL file.
Put the database URL in a file of root with mode 0600 first, for example
`/etc/pullgate/example-db.database-url`, and name it in the settings.
Create the database before the first apply: the backup needs it, and the
adapters check the status of the database before `up` (dbmate no longer
creates it on its own here).

You can start on a database that already has the migrations of the repo:
on the first apply (no applied commit yet, and no earlier `up` of this
instance: `apply` keeps the mark `up-ran` in `state_dir`), `up` counts a migration that
the database has already as "already applied", and runs nothing for it.
If you point an instance at a new, empty database, remove that mark.
On a later apply, an approved migration that the database has already is
refused before any change: pullgate did not run it, so it might never run.

The template sets `on_failure = "pause"`, `apply_timeout = "2h"` (time
for a backup), `summary_required = true` (a failed summary sends no
question, so the owner never approves without the fixed lines below) and
`[watch] paths = ["migrations/**"]`, so each question warns about each
new migration file. If you change `migrations_dir`,
change the watch path too.

## The settings

| key | default | what it does |
|---|---|---|
| `adapter` | `"dbmate"` | a shipped adapter (`"dbmate"`, `"golang-migrate"`, `"atlas"`: a lookup of `adapters/NAME` in the recipe), or the absolute path of an outside adapter |
| `adapter_sha256` | | the SHA-256 of the adapter file; required with a path, optional with a name |
| `[adapter_settings]` | | a table at the end of the file, passed to the adapter as JSON. Its `describe` lists the keys it takes; an unknown key is an error. The shipped adapters take `tool_path`, the program of the tool (default `/usr/local/bin/dbmate`, `/usr/local/bin/migrate`, `/usr/local/bin/atlas`). Each setting of type `program` is checked like any other program: an absolute path to a file of root |
| `python3` | `"/usr/bin/python3"` | the Python that reads the files |
| `migrations_dir` | `"migrations"` | the folder in the repo |
| `database_url_file` | | a file of root, mode 0600, with the URL; only `apply` and `health` read it |
| `backup` | `"postgres"` in the default file | a shipped backup adapter (`"postgres"`, `"sqlite"`, `"mysql"`, `"command"`: a lookup of `backups/NAME`), the absolute path of an outside one, or `"none"` (only when written out) |
| `backup_sha256` | | the SHA-256 of the backup adapter file; required with a path |
| `[backup_settings]` | | a table at the end of the file, passed to the backup adapter as JSON; its `describe` lists the keys. The file adapters take `backup_dir` (default `/var/backups/pullgate/NAME`, mode 0700, a folder of this instance only), `keep` (`5`: how many backups stay) and `min_free_mib` (`1024`: the free space the folder needs), and their program `pg_dump`, `mysqldump` or `sqlite3` (`/usr/bin/...`). `command` takes `command`: an argv, the first word an absolute program; it gets `BACKUP_FILE` and `DATABASE_URL` |
| `state_dir` | `/var/lib/pullgate-migrate/NAME` | the recipe's own state (root, 0700): the receipts of the backups (`receipts.jsonl`) and the mark that `up` ran once (`up-ran`). With the old top-level `backup_dir`, the default is `BACKUP_DIR.state` |
| `allow_out_of_order` | `false` | allow a new migration with an older version than the newest applied one; only when the adapter's `describe` says it can (dbmate can) |
| `allow_repeatable_changes` | `false` | allow a change to an applied repeatable migration; the question gets a `WARN: ` line with the old and the new hash |
| `config_dir` | `"/etc/pullgate"` | where `apply` reads `NAME.toml` to check `on_failure` |

The database URL: `postgres://USER:PASSWORD@HOST:PORT/DB` (for the
backup, the query keys `sslmode`, `sslrootcert`, `sslcert`, `sslkey`,
`connect_timeout`, `host`, `port` and `application_name` go to `pg_dump`;
any other key stops the backup), `mysql://USER:PASSWORD@HOST:PORT/DB` or
`mysql://USER:PASSWORD@tcp(HOST:PORT)/DB`, or `sqlite:/ABSOLUTE/PATH` (as
the tool takes it). For dbmate, the summary reads only the part of a file
before `-- migrate:down`.

The old form of the settings still works: `tool = "dbmate"` (now
`adapter`) and `tool_path` at the top (now in `[adapter_settings]`, used
only when there is no such table). `setup` says when a file uses it. Both
forms in one file are an error.

An example in the new form:

```toml
adapter = "golang-migrate"
python3 = "/usr/bin/python3"
database_url_file = "/etc/pullgate/example-db.database-url"
backup = "postgres"

[adapter_settings]
tool_path = "/usr/local/bin/migrate"
```

The old form of the backup settings still works too: `backup_dir`,
`backup_keep`, `min_free_mib`, `pg_dump`, `mysqldump`, `sqlite3` and
`backup_command` at the top go to the backup adapter when there is no
`[backup_settings]` table (`backup_keep` is `keep` there, `backup_command`
is `command`).

An outside adapter:

```toml
adapter = "/usr/local/lib/pullgate-adapters/example-adapter"
adapter_sha256 = "PUT-THE-SHA256SUM-OF-THE-FILE-HERE"

[adapter_settings]
tool_path = "/usr/local/bin/example-tool"
```

## check (the check user, data only)

The adapter's `inspect` reads the migrations of the new and the old tree
as data. It never connects to the database. The recipe refuses the
commit when:

- the adapter refuses: a file does not match the names of the tool
  (dbmate `YYYYMMDDHHMMSS_name.sql`; golang-migrate `N_name.up.sql` with
  `N_name.down.sql`; Atlas `N_name.sql`, and `atlas.sum` must list exactly
  the files), a missing pair, an order the adapter cannot tell;
- a migration that is in the applied commit changed or is gone (the
  recipe compares the IDs and the SHA-256 of each file; applied
  migrations are history: add a new file). A repeatable migration may
  change only with `allow_repeatable_changes = true`;
- a new migration comes before an applied one in the adapter's order,
  unless `allow_out_of_order = true` and the adapter can run it;
- a file is a symlink, a folder, or larger than 1 MiB;
- the adapter crashes, takes more than 300 seconds, or prints a result
  that is not valid (bad JSON, a file that is not in the folder, a wrong
  SHA-256). Then no question is sent.

It exits 3 when no file in `migrations_dir` changed.

## summary (the check user, data only)

First the fixed lines of the recipe, which no adapter can remove, in this
order (after pullgate's own head lines):

1. `WARN: no backup before this migration (backup = "none")`, with
   `backup = "none"`;
2. `WARN: N code migrations: pullgate does not check what they do`, when
   a new migration is of kind `code`;
3. `WARN: the repeatable migration ID changed (sha256 NEW, was OLD)`, for
   each allowed repeatable change (a joined line has only the IDs).

Then the adapter's text: its `WARN: ` lines first, then the list of new
migrations and what they do. The recipe sorts these `WARN: ` lines: a text
that the recipe does not know, and what deletes data or reaches the host,
come before `RENAME`, `ALTER … TYPE`, `PRAGMA` and a contract step. With
more than 10 `WARN: ` lines, those of one kind are joined in one line. Last the backup adapter's line (its
`preview`), for example `backup: postgres, before the migration (pg_dump
--format=custom of the database; the last 5 are kept in DIR)`.

The shipped SQL adapters use the shared helper `lib/sqlwarn.py`: the new
migrations by name, with the kinds of their statements
(`CREATE TABLE 1, ALTER TABLE 2`), never the SQL. `WARN: ` lines for
`DROP`, `TRUNCATE`, `RENAME`, `ALTER … TYPE`, a `DELETE` or `UPDATE`
with no `WHERE`, a contract step (a first line `-- pullgate: contract`),
and statements that reach the host or other databases: `ATTACH`,
`VACUUM INTO`, `load_extension`, `PRAGMA`, `COPY`, functions that read
host files, `lo_import`/`lo_export`, `INTO OUTFILE`, `LOAD DATA`,
`CREATE LANGUAGE`, `ALTER SYSTEM`, roles and grants. The SQL is read in
one pass (comments, strings, dollar quotes); the risky words also warn
when they are only in a comment or a string, so a warning can be one too
many, but is hard to hide.

A failed summary fails the run: `summary_required = true` in the
template.

## apply (root, after the tap)

1. In a rollback (`PULLGATE_ROLLBACK=1`) it fails at once: a migration is
   never rolled back by pullgate.
2. It reads `/etc/pullgate/NAME.toml`. If `on_failure` is set to anything
   but `"pause"`, or `mode` is `"auto"` (each migration needs a tap), it
   stops before any change. A form that it cannot read counts as wrong.
3. The rules of `check` again, as root, and the list of approved IDs:
   the new migrations (and the allowed repeatable changes).
4. The backup, by the backup adapter: `create` makes it and returns only
   when it is finished, with a receipt; `verify` checks that it is
   complete and covers the database; only then the migration. If either
   fails, nothing is migrated. The receipt goes into the report and into
   `state_dir/receipts.jsonl`; a receipt that holds the database URL, its
   password or something like a token is refused before it reaches the
   report. Then `prune` keeps the last `keep` backups of this instance.
   The shipped adapters write one file into `backup_dir` (after a check
   of the free space and the folder), named `YYYYMMDD-HHMMSS-SHA`, mode
   0600; `prune` removes only files of that exact name. The password goes
   to `pg_dump` by environment and to `mysqldump` in a private file,
   never in argv.
5. The adapter's `up`, with the approved IDs, a private copy of the
   migrations folder, and the URL in `PULLGATE_DB_URL` (never in argv).
   The adapter runs the tool in a private working folder (never the tree:
   dbmate reads `./.env`), and runs only the approved IDs: if the
   database is behind and the tool would also run another ID, it refuses
   before any change. The shipped adapters:
   - dbmate: `dbmate status` first, then `dbmate --migrations-dir DIR
     --no-dump-schema up` on a folder with only the approved files, with
     the URL in `DATABASE_URL`;
   - golang-migrate: `migrate version` first (dirty or behind: refused),
     then `migrate -path DIR -database URL up`. golang-migrate takes the
     URL only in argv; for Postgres the adapter takes the password out of
     it and gives it by `PGPASSWORD`. For other databases the password is
     in argv;
   - Atlas: `atlas migrate status` first, then `atlas migrate apply
     --config file://CONFIG N --env pullgate` (N: the number of approved
     files), with a config that reads the URL with `getenv`.

   A clean refusal holds the SHA with "not migrated". Any other result
   that is not a clean success (a crash, bad JSON, an ID that was not
   approved) is **uncertain**: the tool may have changed the database
   already. The SHA is held (`on_failure = "pause"`), and the report says
   that the database may have changed: run the status of the migration
   tool and look at the database before `pullgate status NAME --resume`.
6. The report: the migrations that ran, the adapter's report lines, and
   the receipt of the backup: where it is, what it covers, and how to
   restore it.

## health (root)

The adapter's `status` must be `clean`. It is never `clean` when the tool
cannot tell. The shipped adapters: dbmate `status --exit-code`;
golang-migrate `version` (dirty, or a version older than the newest
migration, fails); Atlas `migrate status` must say `OK`.

## The adapter contract

An adapter is a program. Each call is one operation: one JSON request on
stdin, one JSON result on stdout, and on failure a short reason on stderr
and a non-zero exit. The first field of every request and every result is
`"contract": "pullgate-migrate-adapter/1"`. A request has `op` and
`settings` (the `[adapter_settings]`, with the defaults of `describe`).
An adapter refuses a request that is not valid JSON, has another
contract, an unknown op or an unknown setting.

- **`describe`**: `name`, `version`, `tool_tested` (the tool version it
  was tested with), `settings` (`{"KEY": {"type": "string|program|bool|int|list", "default": ...}}`),
  and `can`: `out_of_order` and `repeatable` (booleans), `transactions`
  and `status` (text: what `status` can prove).
- **`inspect`** (the check user, before the question; data only): gets
  `tree`, `old_tree` (`""` for the first apply), `dir` (the migrations
  folder in the tree) and `allow_out_of_order`. **No database URL, no
  network, and it never imports or runs code from the tree.** Returns
  `migrations` and `old_migrations` (each in the adapter's order: `id`,
  an opaque ID; `version`, for display; `files`, each `path` in the folder
  with its `sha256`; `kind`: `sql`, `data` for declarative non-SQL, or
  `code` for JavaScript, Java, Python, Go …; `run`: `once` or
  `repeatable`), `other_files` (the files of the folder that are not
  migrations, like `atlas.sum`; with no refusal, every file of the folder
  must be in a migration or here), `refusals` (reasons, as text) and
  `question` (the text for
  the question, `WARN: ` lines first; at most 5000 lines of at most 1000
  characters).
- **`up`** (root, after the tap): gets `migrations` (a private copy of the
  folder), `approved` (the IDs), `first_apply` (true when there is no
  applied commit yet: then every migration of the folder is approved),
  and the URL in `PULLGATE_DB_URL`. Runs only those IDs; refuses before
  any change when the tool would run another one, and, unless
  `first_apply`, when the database has an approved ID already. Returns `"result": "ok"` with `ran` (the IDs that ran) and
  `report` (short lines), or `"result": "refused"` with `reason` when it
  changed nothing.
- **`status`** (root): gets `migrations` and the URL. Returns `status`:
  `clean`, `pending` (with `pending`, the IDs), `running`, `dirty`,
  `failed` or `unknown`, and a `reason`. Never `clean` when the tool
  cannot tell.

The recipe gives each call the environment of the recipe without
`PULLGATE_DB_URL`, adds it only for `up` and `status`, waits at most 300
seconds for `describe`, `inspect` and `status`, and reads at most 4 MiB of
a result. `up` has no limit of its own; `apply_timeout` holds.

## The backup contract

A backup adapter is a program like a migration adapter: one operation per
call, JSON on stdin and stdout, `"contract": "pullgate-migrate-backup/1"`
first. Each request has `op`, `settings` (the `[backup_settings]`, with
the defaults of `describe`) and `instance` (the instance name).

- **`describe`**: `name`, `version`, `tool_tested`, `settings`, and
  `backup`: `kind` (`file`: a local file, or `remote`: an ID somewhere
  else), `scope` (one database, a set of tables, a cluster …) and `point`
  (one point in time, or a range).
- **`preview`** (the check user, before the question; no database):
  `question`, 1 to 20 lines for the question.
- **`create`** (root, after the tap, before `up`): gets `sha` and the URL
  in `PULLGATE_DB_URL`, never in argv. Makes the backup and returns only
  when it is finished: `receipt` with `id`, `kind`, `location`, `covers`
  (what the backup covers), `time` (or a time range) and `restore` (the
  steps, as lines). It checks its own preconditions (for a file: the free
  space). **A receipt holds no secret**: it goes to the owner's chat.
- **`verify`** (root): gets the `receipt` and `since` (the time the apply
  began, in Unix seconds). `"result": "ok"` only when that backup is
  complete and covers the database of the URL. A backup that was started
  but not finished, a partial one, an old one or one of another database
  fails.
- **`prune`** (root, with the `receipt` of the new backup and no URL):
  never removes the backup of that receipt, keeps the last `keep` backups
  of this instance besides it, and
  touches nothing else.

The shipped ones and how to restore:

| `backup` | how | restore |
|---|---|---|
| `postgres` | `pg_dump --format=custom` | `pg_restore --clean --if-exists -d DATABASE FILE` |
| `mysql` | `mysqldump --single-transaction --comments` (a dump with no `-- Dump completed` line fails `verify`) | `mysql --protocol=tcp --host=HOST --port=PORT DATABASE < FILE` |
| `sqlite` | `sqlite3 DB ".backup FILE"` (a file with no SQLite header fails `verify`) | stop the app, then copy `FILE` over the database file |
| `command` | your program, with `BACKUP_FILE` and `DATABASE_URL` | as your program says |

For MySQL, use a TCP host in the URL. The default port is 3306.
Socket URLs and protocol options are refused. For restore, replace HOST,
PORT and DATABASE with the values in the receipt. Keep `--protocol=tcp`
even for `localhost`, or the client may use a socket and ignore the port.

## The conformance suite

`conformance/suite.py` (in the tarball) checks an adapter against the
contract. Every adapter must pass it; CI runs it on the three shipped
ones. It needs only Python 3:

```sh
python3 -I conformance/suite.py --adapter dbmate --profile conformance/dbmate.json
python3 -I conformance/suite.py --adapter /usr/local/lib/pullgate-adapters/example-adapter --profile example-profile.json
```

A name is a shipped adapter; an absolute path is an outside adapter, run
as a program. The **profile** is a JSON file with the adapter `settings`,
the `env` of each call, and the migration files of each case, in the
names of the tool. `@STATE@` is a new file for each case (a fake
database), `@FAKE@` the fake tool of the suite (`conformance/fake-tool`:
dbmate, golang-migrate or Atlas on a fake database), and `@PROFILE_DIR@`
the folder of the profile. `conformance/dbmate.json` is an example.

The checks: `describe` is valid; bad requests (not JSON, another contract,
an unknown op or setting, a key twice) fail; `inspect` never connects to
the database (it gets a canary URL on a local port that counts
connections, and must not print its password), never changes the tree,
accounts for every file of the folder, gives `WARN: ` lines first, and
stays in the output limits. The cases:

| case | required | what it checks |
|---|---|---|
| `numeric_order` | yes | `order`: the IDs in the order of the tool (`2` before `10`) |
| `changed_applied` | yes | `old` and `new`: a changed applied file shows a new SHA-256 |
| `up_approved` | yes | `status` is `pending`, `up` runs the IDs, then `status` is `clean` |
| `behind` | yes | `old` and `new` on an empty database: `up` of only the new IDs is refused, and `status` stays as it was |
| `lost_connection` | yes | `env` that loses the connection in `up`: never `ok`, never `refused`, and `status` is not `clean` |
| `tool_fails` | yes | `env` that makes the tool fail: `status` is not `clean` |
| `up_down_one_file` | no | one migration; `not_in_question` words of the down part are not in the question |
| `up_down_two_files` | no | one migration with two files |
| `repeatable_change` | no | a changed repeatable migration shows a new SHA-256 (`describe` must say `repeatable`) |
| `code_migration` | no | a migration of kind `code` |
| `missing_pair` | no | a refusal |
| `dirty` | no | `env` with a dirty database: `status` is `dirty` or `failed`, and `up` is not `ok` |

A case that does not fit the tool says `"skip": "the reason"`; a required
case cannot be skipped.

The backup adapters have their own suite, `conformance/backup_suite.py`,
with the same use (`--adapter NAME|/PATH --profile FILE`;
`conformance/backup-postgres.json` is an example, and `fake-dump` is its
fake `pg_dump`, `mysqldump`, `sqlite3` or command). The profile has
`url` and `other_url` (another database), and `make_files`. Its checks:
`describe`, bad requests, `preview` never connects; `create_verify`;
`not_finished` (an empty file, or a receipt of a backup that is not there,
fails `verify`); `old_file` (`verify` with a later `since` fails);
`other_target` (`verify` with the URL of another database fails); `prune`
(`keep_me`: a file that is not a backup stays, and only the newest `keep`
backups are left); and, optional, `partial` and `create_fails` (with an
`env` that makes the backup program fail). CI runs it on the four shipped
adapters.

## Outside adapters

An outside adapter may live in its own repo. It passes the conformance
suite with its own profile and its own fake tool. Known outside adapters:

- [DBLift (PostgreSQL)](https://github.com/dblift/pullgate-adapter).
  Adapter v0.1.6 passed the Pullgate 0.13.0 migrate recipe and conformance
  tests with DBLift 5.3.0 and PostgreSQL 16. The conformance profile skips
  `up_down_one_file` because DBLift uses a separate file for undo. Use one
  migration writer per database.
  Install the root-owned Python virtual environment at `/opt/dblift` on
  the host. The adapter runs `/opt/dblift/bin/python`.
  Versioned Python migrations are reported as `code`, and `R__` files
  are `repeatable`. The adapter uses strict migration ordering.

## Not in this recipe

Down migrations (they are not used for a rollback); schema diffs from a
live database; backup adapters for non-SQL databases (the contract allows
remote backups and time ranges); backups to another host.
