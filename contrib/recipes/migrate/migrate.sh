# shellcheck shell=sh
# shellcheck disable=SC2034 # the scripts use these variables
# The shared code of the scripts of the migrate recipe. Sourced after
# lib/common.sh and pg_init. The recipe knows no migration tool: it calls
# the adapter (README.md, "The adapter contract") through migrate.py.

mg_load() {
	NAME=${PULLGATE_INSTANCE:-}
	case $NAME in
	'' | *[!a-z0-9-]*) pg_die "PULLGATE_INSTANCE is empty or not an instance name. Fix: run this script from pullgate." ;;
	esac
	PY=$(pg_setting python3)
	pg_program "$PY" python3
	DIR=$(pg_setting migrations_dir)
	BACKUP=$(pg_setting backup)
	[ -n "$BACKUP" ] || pg_die "backup in $PG_SETTINGS is not set. Fix: set backup to a shipped backup adapter (postgres, mysql, sqlite, command), the absolute path of an outside one, or \"none\", written out."
	ALLOW_OOO=$(pg_setting allow_out_of_order)
	ALLOW_REP=$(pg_setting allow_repeatable_changes)
	MG_TMP=$(mktemp -d)
	trap 'rm -rf "$MG_TMP"' EXIT
	HOME=$MG_TMP
	export HOME
	mg_adapter
	mg_backup
}

# mg_backup: the backup adapter of the settings, its describe, and the
# checks of its settings, into $MG_TMP/backup.json. Nothing with
# backup = "none". The old form (the backup keys at the top) still works.
mg_backup() {
	mkdir -m 0700 -- "$MG_TMP/old"
	_set=
	for _k in backup_dir backup_keep min_free_mib pg_dump mysqldump sqlite3 backup_command; do
		pg_setting "$_k" >"$MG_TMP/old/$_k"
		[ ! -s "$MG_TMP/old/$_k" ] || _set="$_set $_k"
	done
	pg_setting backup_settings >"$MG_TMP/backup-settings.json"
	[ "$BACKUP" != none ] || return 0
	if [ -n "$_set" ] && [ "$(cat "$MG_TMP/backup-settings.json")" != "{}" ]; then
		pg_die "$PG_SETTINGS sets the old backup keys ($_set ) at the top and has [backup_settings]. Fix: move them into [backup_settings] (backup_keep is keep there, backup_command is command)."
	fi
	case $BACKUP in
	/*) pg_program "$BACKUP" backup ;;
	esac
	mg_py prepare --kind backup --adapter "$BACKUP" --sha256 "$(pg_setting backup_sha256)" --settings-json "$MG_TMP/backup-settings.json" \
		--old-json "$MG_TMP/old" --out "$MG_TMP/backup.json" >"$MG_TMP/backup-programs" ||
		pg_die "the backup adapter $BACKUP or its settings in $PG_SETTINGS are not valid (see above). Nothing was changed."
	while read -r _k _p; do
		pg_program "$_p" "backup_settings $_k"
	done <"$MG_TMP/backup-programs"
}

# mg_state: the folder of the recipe's own state for this instance (root,
# 0700): the mark that up ran once, and the receipts of the backups. The
# default is /var/lib/pullgate-migrate/NAME; with the old top-level
# backup_dir, BACKUP_DIR.state.
mg_state() {
	MG_STATE=$(pg_setting state_dir)
	_b=$(pg_setting backup_dir)
	# The mark of an earlier version of the recipe, next to the backup
	# folder: the old top-level backup_dir, also when it moved into
	# [backup_settings].
	_ob=$_b
	[ -n "$_ob" ] || _ob=$("$PY" -I -B -c 'import json, sys
v = json.load(open(sys.argv[1])).get("backup_dir", "")
print(v if isinstance(v, str) else "")' "$MG_TMP/backup-settings.json") ||
		pg_die "cannot read [backup_settings] of $PG_SETTINGS. Nothing was changed."
	MG_OLD_MARK=${_ob:-/var/backups/pullgate/$NAME}.up-ran
	if [ -z "$MG_STATE" ]; then
		if [ -n "$_b" ]; then
			MG_STATE=$_b.state
		else
			MG_STATE=/var/lib/pullgate-migrate/$NAME
		fi
	fi
	case $MG_STATE in
	/*) ;;
	*) pg_die "state_dir in $PG_SETTINGS is not an absolute path. Fix: use an absolute path." ;;
	esac
	if [ ! -d "$MG_STATE" ]; then
		mkdir -p -- "$MG_STATE"
		chmod 0700 -- "$MG_STATE"
	fi
	pg_safe_parents "$MG_STATE"
	_m=$(stat -c '%a' -- "$MG_STATE")
	[ $((0$_m & 077)) -eq 0 ] || pg_die "$MG_STATE can be read by group or others (mode $_m). Fix: chmod 0700 $MG_STATE. Nothing was changed."
}

mg_py() {
	"$PY" -I -B "$RECIPE_DIR/migrate.py" "$@"
}

# mg_adapter: the adapter of the settings, its describe, and the checks of
# its settings, into the plan file $MG_TMP/plan.json. The old form (tool
# and tool_path at the top) still works.
mg_adapter() {
	ADAPTER=$(pg_setting adapter)
	_tool=$(pg_setting tool)
	_old=$(pg_setting tool_path)
	if [ -n "$_tool" ]; then
		[ -z "$ADAPTER" ] || pg_die "$PG_SETTINGS sets both adapter and tool (the old name of adapter). Fix: remove tool."
		ADAPTER=$_tool
	fi
	[ -n "$ADAPTER" ] || ADAPTER=dbmate
	pg_setting adapter_settings >"$MG_TMP/settings.json"
	if [ -n "$_old" ] && [ "$(cat "$MG_TMP/settings.json")" != "{}" ]; then
		pg_die "$PG_SETTINGS sets tool_path at the top and has [adapter_settings]. Fix: move tool_path into [adapter_settings]."
	fi
	case $ADAPTER in
	/*) pg_program "$ADAPTER" adapter ;;
	esac
	mg_py prepare --adapter "$ADAPTER" --sha256 "$(pg_setting adapter_sha256)" --settings-json "$MG_TMP/settings.json" \
		--old-tool-path "$_old" --out "$MG_TMP/plan.json" >"$MG_TMP/programs" ||
		pg_die "the adapter $ADAPTER or its settings in $PG_SETTINGS are not valid (see above). Nothing was changed."
	# Each program of the adapter settings is checked like any other.
	while read -r _k _p; do
		pg_program "$_p" "adapter_settings $_k"
	done <"$MG_TMP/programs"
}

# mg_rules CMD TREE OLD [ARGS...]: a command of migrate.py that runs every
# rule of check.
# More arguments go to the command.
mg_rules() {
	_c=$1 _t=$2 _o=$3
	shift 3
	set -- "$_c" --plan "$MG_TMP/plan.json" --dir "$DIR" --tree "$_t" --old "$_o" "$@"
	[ "$ALLOW_OOO" != true ] || set -- "$@" --allow-out-of-order
	[ "$ALLOW_REP" != true ] || set -- "$@" --allow-repeatable-changes
	mg_py "$@"
}

# mg_url: the database URL file (root, 0600) into MG_URL_FILE and MG_URL.
mg_url() {
	MG_URL_FILE=$(pg_setting database_url_file)
	[ -n "$MG_URL_FILE" ] || pg_die "database_url_file in $PG_SETTINGS is not set. Fix: put the database URL in a file of root with mode 0600, and name it there."
	pg_secret_file "$MG_URL_FILE"
	MG_URL=$(cat -- "$MG_URL_FILE")
	[ -n "$MG_URL" ] || pg_die "$MG_URL_FILE is empty. Fix: put the database URL in it."
}

# mg_copy: the migrations of the tree, in a private folder.
mg_copy() {
	MG_DIR=$MG_TMP/migrations
	mkdir -m 0700 -- "$MG_DIR"
	if [ -d "$PULLGATE_TREE/$DIR" ]; then
		cp -R -P -- "$PULLGATE_TREE/$DIR/." "$MG_DIR/"
	fi
}
