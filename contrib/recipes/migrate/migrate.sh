# shellcheck shell=sh
# shellcheck disable=SC2034 # the scripts use these variables
# The shared code of the scripts of the migrate recipe. Sourced after
# lib/common.sh and pg_init.

mg_load() {
	NAME=${PULLGATE_INSTANCE:-}
	case $NAME in
	'' | *[!a-z0-9-]*) pg_die "PULLGATE_INSTANCE is empty or not an instance name. Fix: run this script from pullgate." ;;
	esac
	PY=$(pg_setting python3)
	pg_program "$PY" python3
	TOOL=$(pg_setting tool)
	case $TOOL in
	dbmate | golang-migrate | atlas) ;;
	*) pg_die "tool in $PG_SETTINGS is \"$TOOL\". Fix: set tool = \"dbmate\", \"golang-migrate\" or \"atlas\"." ;;
	esac
	TOOL_PATH=$(pg_setting tool_path)
	DIR=$(pg_setting migrations_dir)
	BACKUP=$(pg_setting backup)
	case $BACKUP in
	postgres | sqlite | mysql | command | none) ;;
	'') pg_die "backup in $PG_SETTINGS is not set. Fix: set backup = \"postgres\", \"sqlite\", \"mysql\" or \"command\" (or \"none\", written out)." ;;
	*) pg_die "backup in $PG_SETTINGS is \"$BACKUP\". Fix: set backup = \"postgres\", \"sqlite\", \"mysql\", \"command\" or \"none\"." ;;
	esac
	ALLOW_OOO=$(pg_setting allow_out_of_order)
	MG_TMP=$(mktemp -d)
	trap 'rm -rf "$MG_TMP"' EXIT
	HOME=$MG_TMP
	export HOME
}

mg_py() {
	"$PY" -I -B "$RECIPE_DIR/migrate.py" "$@"
}

# mg_rules TREE OLD: every rule of check.
mg_rules() {
	if [ "$ALLOW_OOO" = true ]; then
		mg_py rules --tool "$TOOL" --dir "$DIR" --tree "$1" --old "$2" --allow-out-of-order
	else
		mg_py rules --tool "$TOOL" --dir "$DIR" --tree "$1" --old "$2"
	fi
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

# mg_tool ARGS...: the migration tool, with the URL by environment where
# the tool reads it (dbmate, atlas), else in argv (golang-migrate).
mg_tool() {
	pg_program "$TOOL_PATH" tool_path
	# Never in the tree: dbmate reads ./.env, and other tools may read
	# files of the working folder too.
	cd -- "$MG_TMP" || pg_die "cannot enter $MG_TMP."
	case $TOOL in
	dbmate) DATABASE_URL=$MG_URL "$TOOL_PATH" --migrations-dir "$MG_DIR" --no-dump-schema "$@" ;;
	golang-migrate)
		# golang-migrate takes the URL only in argv. For Postgres, the
		# password goes by PGPASSWORD instead, so ps does not show it.
		case $MG_URL in
		postgres://* | postgresql://*)
			PGPASSWORD=$(mg_py url --file "$MG_URL_FILE" --part password)
			_u=$(mg_py url --file "$MG_URL_FILE" --part nopass)
			PGPASSWORD=$PGPASSWORD "$TOOL_PATH" -path "$MG_DIR" -database "$_u" "$@"
			;;
		*) "$TOOL_PATH" -path "$MG_DIR" -database "$MG_URL" "$@" ;;
		esac
		;;
	atlas)
		[ "${1:-}" != up ] || { shift; set -- migrate apply "$@"; }
		printf 'env "pullgate" {\n  url = getenv("DATABASE_URL")\n  migration {\n    dir = "file://%s"\n  }\n}\n' "$MG_DIR" >"$MG_TMP/atlas.hcl"
		DATABASE_URL=$MG_URL "$TOOL_PATH" "$@" --config "file://$MG_TMP/atlas.hcl" --env pullgate
		;;
	esac
}
