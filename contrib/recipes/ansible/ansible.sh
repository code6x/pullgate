# shellcheck shell=sh
# shellcheck disable=SC2034 # the scripts use these variables
# The shared code of the scripts of the ansible recipe. Sourced after
# lib/common.sh and pg_init.

an_load() {
	NAME=${PULLGATE_INSTANCE:-}
	case $NAME in
	'' | *[!a-z0-9-]*) pg_die "PULLGATE_INSTANCE is empty or not an instance name. Fix: run this script from pullgate." ;;
	esac
	PY=$(pg_setting python3)
	pg_program "$PY" python3
	PLAYBOOKS=$(pg_setting_list playbooks)
	[ -n "$PLAYBOOKS" ] || pg_die "playbooks in $PG_SETTINGS is empty. Fix: set playbooks = [\"site.yml\"]."
	INVENTORY=$(pg_setting inventory)
	[ -n "$INVENTORY" ] || pg_die "inventory in $PG_SETTINGS is empty. Fix: set inventory = \"localhost,\" or a path in the repo."
	LIMIT=$(pg_setting limit)
	CONNECTION=$(pg_setting connection)
	USE_TREE_CONFIG=$(pg_setting use_tree_config)
	DRY_RUN_FIRST=$(pg_setting dry_run_first)
	SHOW_VALUES=$(pg_setting show_values)
	for _v in "$INVENTORY" "$LIMIT" "$CONNECTION"; do
		case $_v in
		-*) pg_die "inventory, limit and connection in $PG_SETTINGS may not start with \"-\". Fix: correct them." ;;
		esac
	done
	AN_TMP=$(mktemp -d)
	trap 'rm -rf "$AN_TMP"' EXIT
	HOME=$AN_TMP
	export HOME
}

# an_py CMD ARGS...: ansible.py with the playbooks, inventory and limit.
an_py() {
	_c=$1
	shift
	set -f
	_ifs=$IFS
	IFS='
'
	# shellcheck disable=SC2046
	set -- "$_c" "$@" --inventory "$INVENTORY" --limit "$LIMIT" $(for _p in $PLAYBOOKS; do printf -- '--playbook\n%s\n' "$_p"; done)
	IFS=$_ifs
	set +f
	"$PY" -I -B "$RECIPE_DIR/ansible.py" "$@"
}
