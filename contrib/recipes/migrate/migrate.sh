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
	case $BACKUP in
	postgres | sqlite | mysql | command | none) ;;
	'') pg_die "backup in $PG_SETTINGS is not set. Fix: set backup = \"postgres\", \"sqlite\", \"mysql\" or \"command\" (or \"none\", written out)." ;;
	*) pg_die "backup in $PG_SETTINGS is \"$BACKUP\". Fix: set backup = \"postgres\", \"sqlite\", \"mysql\", \"command\" or \"none\"." ;;
	esac
	ALLOW_OOO=$(pg_setting allow_out_of_order)
	ALLOW_REP=$(pg_setting allow_repeatable_changes)
	MG_TMP=$(mktemp -d)
	trap 'rm -rf "$MG_TMP"' EXIT
	HOME=$MG_TMP
	export HOME
	mg_adapter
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
