# shellcheck shell=sh
# shellcheck disable=SC2034 # the scripts use these variables
# The shared code of the scripts of the quadlet recipe. Sourced after
# lib/common.sh and pg_init.

ql_load() {
	NAME=${PULLGATE_INSTANCE:-}
	case $NAME in
	'' | *[!a-z0-9-]*) pg_die "PULLGATE_INSTANCE is empty or not an instance name. Fix: run this script from pullgate." ;;
	esac
	PY=$(pg_setting python3)
	pg_program "$PY" python3
	PODMAN=$(pg_setting podman)
	SYSTEMCTL=$(pg_setting systemctl)
	QUADLET=$(pg_setting quadlet)
	ALLOW=$(pg_setting_list files)
	VERIFY=$(pg_setting verify)
	VERIFY_IN=$(pg_setting verify_in)
	case $VERIFY in
	off | key | keyless) ;;
	*) pg_die "verify in $PG_SETTINGS is \"$VERIFY\". Fix: set verify = \"off\", \"key\" or \"keyless\"." ;;
	esac
	case $VERIFY_IN in
	check | apply) ;;
	*) pg_die "verify_in in $PG_SETTINGS is \"$VERIFY_IN\". Fix: set verify_in = \"check\" or \"apply\"." ;;
	esac
	UNIT_DIR=$(pg_setting unit_dir)
	STATE_DIR=$(pg_setting state_dir)
	for _d in "$UNIT_DIR" "$STATE_DIR"; do
		case $_d in
		/*) ;;
		*) pg_die "unit_dir and state_dir in $PG_SETTINGS must be absolute paths. Fix: use the defaults." ;;
		esac
	done
	# As systemd shows it in SourcePath: no double slash, none at the end.
	UNIT_DIR=$(printf '%s\n' "$UNIT_DIR" | sed -e 's://*:/:g' -e 's:\(.\)/$:\1:')
	QUADLET_DIRS=$(pg_setting_list quadlet_dirs)
	SYSTEM_DIRS=$(pg_setting_list system_unit_dirs)
	DEST=$UNIT_DIR/pullgate-$NAME
	OWNED=$STATE_DIR/$NAME/owned
	QL_TMP=$(mktemp -d)
	trap 'rm -rf "$QL_TMP"' EXIT
	HOME=$QL_TMP
	export HOME
}

# ql_py CMD ARGS...: quadlet.py.
ql_py() {
	"$PY" -I -B "$RECIPE_DIR/quadlet.py" "$@"
}

# ql_unknown UNIT: systemd does not know the unit, or refuses its file, and
# it does not run: "systemctl stop" fails for it, and there is nothing to
# stop. An apply that stopped before the daemon-reload leaves such a unit.
# Each other answer, also no answer, is a no.
ql_unknown() {
	case $("$SYSTEMCTL" show -p LoadState --value -- "$1" 2>/dev/null || true) in
	not-found | bad-setting | error) ;;
	*) return 1 ;;
	esac
	[ "$("$SYSTEMCTL" show -p ActiveState --value -- "$1" 2>/dev/null || true)" = inactive ]
}

# ql_foreign UNIT FILE: systemd loaded the unit from another source than
# the file FILE of this instance. The owned list can name a file that an
# apply did not come to write, and the host may have such a unit since.
ql_foreign() {
	[ "$("$SYSTEMCTL" show -p LoadState --value -- "$1" 2>/dev/null || true)" = loaded ] || return 1
	_s=$("$SYSTEMCTL" show -p SourcePath --value -- "$1" 2>/dev/null) || return 1
	[ "$_s" != "$DEST/$2" ]
}

# ql_rules TREE: every rule of check on TREE, with the names that others
# use on this host.
ql_rules() {
	set -f
	_ifs=$IFS
	IFS='
'
	# shellcheck disable=SC2046
	set -- rules --tree "$1" --name "$NAME" --unit-dir "$UNIT_DIR" --state-dir "$STATE_DIR" \
		$(for _a in $ALLOW; do printf -- '--allow\n%s\n' "$_a"; done) \
		$(for _a in $QUADLET_DIRS; do printf -- '--quadlet-dir\n%s\n' "$_a"; done) \
		$(for _a in $SYSTEM_DIRS; do printf -- '--system-dir\n%s\n' "$_a"; done)
	IFS=$_ifs
	set +f
	ql_py "$@"
}

ql_verify() {
	_refs=$(ql_py images --tree "$1")
	pg_cosign_verify "$VERIFY" "$QL_TMP" "$_refs"
}

# ql_auth: the registry login for apply: a folder of root with auth.json
# (mode 0600). Only apply reads it.
ql_auth() {
	_a=$(pg_setting registry_auth)
	[ -n "$_a" ] || return 0
	pg_safe_parents "$_a"
	pg_secret_file "$_a/auth.json"
	REGISTRY_AUTH_FILE=$_a/auth.json
	DOCKER_CONFIG=$_a
	export REGISTRY_AUTH_FILE DOCKER_CONFIG
}
