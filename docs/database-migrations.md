# Database migrations

A config repo often carries database migrations next to the app
(`migrations/20261101120000_add_email.sql`). This page says how to change
a database through pullgate safely. The `migrate` recipe
([contrib/recipes/migrate/](../contrib/recipes/migrate/README.md)) does
the steps for you with dbmate, golang-migrate or Atlas.

## pullgate never rolls back data

pullgate's rollback runs `apply` again with the last good tree
([DESIGN.md section 10](../DESIGN.md#10-the-apply)). That brings back old
**files and images**. It never brings back old **data**:

- A migration that dropped a column cannot be undone by an older commit.
  The column and its data are gone.
- An older app may break on the newer schema, or write data that the
  newer app does not expect.
- Running the older migrations folder against the newer database does
  nothing useful, or makes it worse.

So a migration follows other rules than a config file:

- a **backup before** each migration, so that the owner can go back by
  hand;
- **no automatic rollback**: a failed migration is held, and the owner
  fixes it forward with a new commit;
- a warning in the question for each new migration, and for destructive
  SQL;
- the **expand/contract** way of changing a schema, so that the old and
  the new app both work during the change.

## on_failure = "pause"

The recipe's template sets `on_failure = "pause"`
([DESIGN.md section 10](../DESIGN.md#10-the-apply)): a failed apply holds
the commit, and a newer commit is still asked. The recipe makes sure:

1. In a rollback (`PULLGATE_ROLLBACK=1`), its `apply` fails at once with
   "a migration is never rolled back by pullgate". If the owner changed
   `on_failure` to `rollback`, pullgate then marks the instance broken,
   which asks only for a fix forward: the safe outcome.
2. Before any change, `apply` reads `/etc/pullgate/NAME.toml` as root. If
   it sets `on_failure` to anything but `"pause"`, it stops with the fix.
   A missing key is fine: the default is `"pause"`. It also stops in
   `auto` mode: each migration needs a tap.

## Expand and contract

Change a schema in steps, so that the app that runs works at every step.
Each step is its own commit, its own question and its own tap.

1. **Expand.** Add the new column or table. Remove nothing. The old app
   still works, because it does not know the new column.

   ```sql
   -- migrations/20261101120000_add_email.sql
   -- migrate:up
   ALTER TABLE users ADD COLUMN email text;
   ```

2. **Move.** Deploy the app that writes both the old and the new column,
   then reads the new one (often another instance, for example with the
   `compose` recipe). Fill the new column for the old rows (a backfill),
   in a migration or a job of the app.

3. **Contract.** Drop the old column, only when no running app uses it.
   Mark the file as a contract step on its first line, so the question
   warns about it:

   ```sql
   -- pullgate: contract
   -- migrate:up
   ALTER TABLE users DROP COLUMN old_email;
   ```

   (`-- migrate:up` is for dbmate, the default tool. The contract marker
   must be the first line.)

## A database and an app, in order

Use two instances on one repo, each with its own folder (`[repo] dir`,
README "Config"): one with the `migrate` recipe for `db/`, one for the app
in `app/`. Each step is asked and tapped on its own. Tap the expand step
of the database first, then the app, then the contract step.

## The question

The summary of the `migrate` recipe lists the new migrations by name, and
for each one the kinds of statements in it (`CREATE TABLE 1, ALTER TABLE
2`), never the full SQL. `WARN: ` lines come first for `DROP`, `TRUNCATE`,
`RENAME`, `ALTER … TYPE`, a `DELETE` or `UPDATE` with no `WHERE`, a
contract step, and `backup = "none"`. These are text matches on the SQL
with comments and strings removed: they can miss a case (for example SQL
built in a function). Read the migration itself in the commit.

`check` also refuses a change to a migration that was applied (applied
migrations are history: add a new file), a file name that the tool does
not take, and a migration that would run out of order.

The first lines of the question are fixed, and no adapter can remove
them: "no backup before this migration" (with `backup = "none"`), "N code
migrations: pullgate does not check what they do" (for migrations in
JavaScript, Java, Python, Go …), and a line for each changed repeatable
migration (only with `allow_repeatable_changes = true`). The template
sets `summary_required = true`: when the summary fails, no question is
sent.

## Tools are adapters

The recipe knows no migration tool. Each tool is an **adapter**: a small
program with four operations, each one JSON request on stdin and one JSON
result on stdout (contract `pullgate-migrate-adapter/1`):

- `describe`: its name, version, settings and what it can do (out of
  order, repeatable migrations, transactions, what `status` proves);
- `inspect` (the check user, before the question, no database URL, no
  network, never runs code from the tree): the ordered migrations with an
  ID, the SHA-256 of each file, a kind (`sql`, `data` or `code`) and
  `once` or `repeatable`; refusals; and the text of the question;
- `up` (root, after the tap): runs only the approved IDs, with the URL in
  `PULLGATE_DB_URL`; refuses before any change when the database is behind;
- `status` (root): `clean`, `pending`, `running`, `dirty`, `failed` or
  `unknown`, never `clean` when the tool cannot tell.

dbmate, golang-migrate and Atlas are adapters shipped in the recipe
(`adapter = "dbmate"`). An outside adapter is an absolute path with its
SHA-256 (`adapter_sha256`), checked before each call. Every adapter passes
the conformance suite (`conformance/suite.py`). The full contract, the
settings and how to run the suite are in
[the recipe's README](../contrib/recipes/migrate/README.md#the-adapter-contract).

When `up` ends in a way that is not a clean success (a crash, a timeout,
bad output), the database may have changed already. The SHA is held and
the report says so: run the status of the migration tool and look at the
database before `pullgate status NAME --resume`.

## When a migration fails

- The SHA is held. The question for the next commit says that the last
  apply failed.
- **Fix it forward:** add a new migration that repairs what the failed one
  left, in a new commit. That is the usual way.
- **Or restore the backup by hand** (below), then run
  `pullgate status NAME --resume` as root.
- golang-migrate marks a failed migration as "dirty" and stays so until a
  person fixes it. Look at the database first. Then run `migrate -path
  DIR -database URL force VERSION` with the last version that is fully
  applied, and fix forward.

## Backups

Backups are adapters too (contract `pullgate-migrate-backup/1`, in
[the recipe's README](../contrib/recipes/migrate/README.md#the-backup-contract)):
`preview` writes the line of the question, `create` makes the backup and
returns a receipt only when it is finished, `verify` checks that it is
complete and covers the database, and `prune` removes old backups. Before
each migration `apply` runs `create`, then `verify`. If either fails,
nothing is migrated. The receipt (where the backup is, what it covers,
how to restore it) goes into the report of the apply and into the
recipe's state (`state_dir/receipts.jsonl`). A receipt that holds the
database URL, its password or a token is refused before it reaches the
report.

The shipped file adapters check the free space (`min_free_mib`) and write
a backup to `backup_dir` (default `/var/backups/pullgate/NAME`, mode
0700), named `YYYYMMDD-HHMMSS-SHA`, mode 0600. They keep the last `keep`
backups (default 5). An outside backup adapter is an absolute path with
its SHA-256 in `backup_sha256`; it can make a remote backup, as long as
`create` returns only when it is finished.

| `backup` | how | restore |
|---|---|---|
| `postgres` | `pg_dump --format=custom` | `pg_restore --clean --if-exists -d DATABASE FILE` |
| `mysql` | `mysqldump --single-transaction` | `mysql --protocol=tcp --host=HOST --port=PORT DATABASE < FILE` |
| `sqlite` | `sqlite3 DB ".backup FILE"` | stop the app, then copy `FILE` over the database file |
| `command` | your program, with `BACKUP_FILE` and `DATABASE_URL` | as your program says |
| `none` | no backup; every question has a `WARN: ` line | none |

For MySQL, use a TCP host in the URL. The default port is 3306.
Socket URLs and protocol options are refused. For restore, replace HOST,
PORT and DATABASE with the values in the receipt. Keep `--protocol=tcp`
even for `localhost`, or the client may use a socket and ignore the port.

Stop the app before a restore, and check the restored database before you
start it again. The backups stay on the host: copy them away with your
usual backup.

## Test migrations first

- Run the migrations in the config repo's own CI against a scratch
  database, before the commit reaches a host.
- Apply them on another host first, for example a staging host that
  follows the same repo, and promote the commit after it worked there
  ([#85](https://github.com/code6x/pullgate/issues/85)).

## The database URL

The URL holds a password. It is in a file of root with mode 0600
(`database_url_file`). Only `apply` and `health` read it, never the check
user. The recipe gives it to the tool by environment where the tool
allows it (dbmate reads `DATABASE_URL`; Atlas reads it through a config
file of `apply` with `getenv`). **golang-migrate takes it only in argv**
(`-database URL`), where other users can see it in `ps` while it runs.
For Postgres the recipe takes the password out of the URL and gives it by
`PGPASSWORD`; for other databases, use a database user with only the
rights that the migrations need, or dbmate or Atlas.

**SQLite runs as root.** With SQLite there is no database server: the
tool runs the SQL in its own process, as root, on a file. `ATTACH` or
`VACUUM INTO` can then write any file of the host. The summary warns
about them; read such a migration with care.
