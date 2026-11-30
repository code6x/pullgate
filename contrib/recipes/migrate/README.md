# The migrate recipe

This recipe runs database migrations from the repo with an existing tool
(dbmate, golang-migrate or Atlas), with a backup first, and never rolls
them back. Read [docs/database-migrations.md](../../../docs/database-migrations.md)
first: it says why, and how to change a schema in steps.

It is one of the recipes that pullgate ships (README "Recipes that
pullgate ships"): `pullgate_X.Y.Z_recipe_migrate.tar.gz` in each release.

## Set it up

```sh
pullgate bootstrap --recipe https://github.com/code6x/pullgate/releases/download/vX.Y.Z/pullgate_X.Y.Z_recipe_migrate.tar.gz \
    --instance example-db --repo git@git.example.com:example-org/config-repo.git
```

`setup` writes `/etc/pullgate-recipes/NAME/settings.toml` with the
defaults if there is none, and checks the tool and the database URL file.
Put the database URL in a file of root with mode 0600 first, for example
`/etc/pullgate/example-db.database-url`, and name it in the settings.

The template sets `on_failure = "pause"`, `apply_timeout = "2h"` (time
for a backup) and `[watch] paths = ["migrations/**"]`, so each question
warns about each new migration file. If you change `migrations_dir`,
change the watch path too.

## The settings

| key | default | what it does |
|---|---|---|
| `tool` | `"dbmate"` | `"dbmate"`, `"golang-migrate"` or `"atlas"` |
| `tool_path` | `"/usr/local/bin/dbmate"` | the program of the tool: an absolute path to a file of root |
| `python3` | `"/usr/bin/python3"` | the Python that reads the files |
| `migrations_dir` | `"migrations"` | the folder in the repo |
| `database_url_file` | | a file of root, mode 0600, with the URL; only `apply` and `health` read it |
| `backup` | `"postgres"` in the default file | `"postgres"`, `"sqlite"`, `"mysql"`, `"command"`, or `"none"` (only when written out) |
| `backup_command` | | with `backup = "command"`: an argv; the first word is an absolute program. It gets `BACKUP_FILE` and `DATABASE_URL` |
| `pg_dump`, `mysqldump`, `sqlite3` | `/usr/bin/...` | the backup programs |
| `backup_dir` | `/var/backups/pullgate/NAME` | the backups, mode 0700 |
| `backup_keep` | `5` | how many backups stay |
| `min_free_mib` | `1024` | the free space that the backup folder needs |
| `allow_out_of_order` | `false` | allow a new migration with an older version than the newest applied one |
| `config_dir` | `"/etc/pullgate"` | where `apply` reads `NAME.toml` to check `on_failure` |

The database URL: `postgres://USER:PASSWORD@HOST:PORT/DB` (for the
backup, the query keys `sslmode`, `sslrootcert`, `sslcert`, `sslkey`,
`connect_timeout`, `host`, `port` and `application_name` go to `pg_dump`;
any other key stops the backup), `mysql://USER:PASSWORD@HOST:PORT/DB` or
`mysql://USER:PASSWORD@tcp(HOST:PORT)/DB`, or `sqlite:/ABSOLUTE/PATH` (as
the tool takes it). `allow_out_of_order` works only with dbmate. For
dbmate, the summary reads only the part of a file before
`-- migrate:down`.

## check (the check user, data only)

It reads only file names and file text. It never connects to the
database. It refuses the commit when:

- a migration that is in the applied commit changed or is gone (applied
  migrations are history: add a new file);
- a file does not match the names of the tool: dbmate
  `YYYYMMDDHHMMSS_name.sql`; golang-migrate `N_name.up.sql` with
  `N_name.down.sql`; Atlas `N_name.sql`, and `atlas.sum` must list
  exactly the files (as far as a text check can tell);
- a new migration has an older version than the newest applied one,
  unless `allow_out_of_order = true`;
- a file is a symlink, a folder, or larger than 1 MiB.

It exits 3 when no file in `migrations_dir` changed.

## summary (the check user, data only)

The new migrations by name, with the kinds of their statements
(`CREATE TABLE 1, ALTER TABLE 2`), never the SQL. `WARN: ` lines first,
for `DROP`, `TRUNCATE`, `RENAME`, `ALTER … TYPE`, a `DELETE` or `UPDATE`
with no `WHERE`, a contract step (a first line `-- pullgate: contract`),
`backup = "none"`, and statements that reach the host or other databases:
`ATTACH`, `VACUUM INTO`, `load_extension`, `PRAGMA`, `COPY`, functions
that read host files, `lo_import`/`lo_export`, `INTO OUTFILE`, `LOAD
DATA`, `CREATE LANGUAGE`, `ALTER SYSTEM`, roles and grants. The SQL is
read in one pass (comments, strings, dollar quotes); the risky words also
warn when they are only in a comment or a string, so a warning can be one
too many, but is hard to hide. Then the kind of backup.

## apply (root, after the tap)

1. In a rollback (`PULLGATE_ROLLBACK=1`) it fails at once: a migration is
   never rolled back by pullgate.
2. It reads `/etc/pullgate/NAME.toml`. If `on_failure` is set to anything
   but `"pause"`, or `mode` is `"auto"` (each migration needs a tap), it
   stops before any change. A form that it cannot read counts as wrong.
3. The rules of `check` again.
4. The backup: the free space, then `pg_dump`, `mysqldump`, `sqlite3` or
   your command, into `backup_dir`: a folder of this instance only, mode
   0700. A failed backup stops here: nothing is migrated. Older backups
   beyond `backup_keep` are removed (only files named
   `YYYYMMDD-HHMMSS-SHA`). The password goes to `pg_dump` by environment
   and to `mysqldump` in a private file, never in argv.
5. The migration, from a private copy of the migrations folder, in a
   private working folder (never the tree: dbmate reads `./.env`):
   - dbmate: `dbmate --migrations-dir DIR --no-dump-schema up`, with the
     URL in `DATABASE_URL`;
   - golang-migrate: `migrate -path DIR -database URL up`. golang-migrate
     takes the URL only in argv; for Postgres the recipe takes the
     password out of it and gives it by `PGPASSWORD`. For other databases
     the password is in argv;
   - Atlas: `atlas migrate apply --config file://CONFIG --env pullgate`,
     with a config of `apply` that reads the URL with `getenv`.
6. The report: the migrations that ran, and the path of the backup.

## health (root)

No pending migration and no "dirty" state: dbmate `status --exit-code`;
golang-migrate `version` (dirty, or a version older than the newest
migration, fails); Atlas `migrate status` must say `OK`.

## Not in this recipe

Down migrations (they are not used for a rollback); schema diffs from a
live database; other tools; backups to another host.
