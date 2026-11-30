# shellcheck shell=sh
# shellcheck disable=SC2034 # the scripts use these variables
# The shared code of the scripts of the compose recipe. Sourced after
# lib/common.sh and pg_init.

# cr_load reads and checks the settings that every script needs.
cr_load() {
	NAME=${PULLGATE_INSTANCE:-}
	case $NAME in
	'' | *[!a-z0-9-]*) pg_die "PULLGATE_INSTANCE is empty or not an instance name. Fix: run this script from pullgate." ;;
	esac
	RUNTIME=$(pg_setting runtime)
	case $RUNTIME in
	docker | podman) ;;
	*) pg_die "runtime in $PG_SETTINGS is \"$RUNTIME\". Fix: set runtime = \"docker\" or runtime = \"podman\"." ;;
	esac
	RT=$(pg_setting "$RUNTIME")
	PY=$(pg_setting python3)
	pg_program "$PY" python3
	FILES=$(pg_setting_list files)
	[ -n "$FILES" ] || pg_die "files in $PG_SETTINGS is empty. Fix: set files = [\"compose.yaml\"]."
	REQUIRE_HC=$(pg_setting require_healthcheck)
	MODEL_CHECK=$(pg_setting model_check)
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
	STATE_DIR=$(pg_setting state_dir)
	case $STATE_DIR in
	/*) ;;
	*) pg_die "state_dir in $PG_SETTINGS is not an absolute path. Fix: set state_dir = \"/var/lib/pullgate-compose\"." ;;
	esac
	# A private home for the tools: no login, no cache of another user.
	CR_TMP=$(mktemp -d)
	trap 'rm -rf "$CR_TMP"' EXIT
	HOME=$CR_TMP
	DOCKER_CONFIG=$CR_TMP/docker
	export HOME DOCKER_CONFIG
}

# cr_py CMD ARGS...: compose.py with the compose files of the settings.
cr_py() {
	_c=$1
	shift
	set -f
	_ifs=$IFS
	IFS='
'
	# shellcheck disable=SC2046
	set -- "$_c" "$@" $(for _f in $FILES; do printf -- '--file\n%s\n' "$_f"; done)
	IFS=$_ifs
	set +f
	"$PY" -I -B "$RECIPE_DIR/compose.py" "$@"
}

# cr_rules TREE: every rule of check, on TREE.
cr_rules() {
	if [ "$REQUIRE_HC" = true ]; then
		cr_py rules --tree "$1" --require-healthcheck
	else
		cr_py rules --tree "$1"
	fi
}

# cr_compose DIR ARGS...: the compose tool on the project in DIR, with the
# instance name as the project name.
cr_compose() {
	_d=$1
	shift
	pg_program "$RT" "$RUNTIME"
	set -f
	_ifs=$IFS
	IFS='
'
	# shellcheck disable=SC2046
	set -- $(for _f in $FILES; do printf -- '-f\n%s\n' "$_d/$_f"; done) "$@"
	IFS=$_ifs
	set +f
	"$RT" compose -p "$NAME" --project-directory "$_d" "$@"
}

# cr_verify TREE: cosign verify of each image digest of TREE, with the
# policy of the settings (never of the repo).
cr_verify() {
	COSIGN=$(pg_setting cosign)
	pg_program "$COSIGN" cosign
	if [ "$VERIFY" = key ]; then
		_k=$(pg_setting verify_key)
		case $_k in
		'' | */* | .*) pg_die "verify_key in $PG_SETTINGS must be the name of a file in $PG_SETTINGS_DIR. Fix: put the public key there and set verify_key = \"cosign.pub\"." ;;
		esac
		_k=$PG_SETTINGS_DIR/$_k
		pg_safe_file "$_k"
	else
		_id=$(pg_setting verify_identity)
		_iss=$(pg_setting verify_issuer)
		if [ -z "$_id" ] || [ -z "$_iss" ]; then
			pg_die "verify = \"keyless\" needs verify_identity and verify_issuer in $PG_SETTINGS. Fix: set both."
		fi
	fi
	_refs=$(cr_py images --tree "$1")
	set -f
	_ifs=$IFS
	IFS='
'
	for _r in $_refs; do
		if [ "$VERIFY" = key ]; then
			"$COSIGN" verify --key "$_k" -- "$_r" >/dev/null 2>"$CR_TMP/cosign.err" && _ok=1 || _ok=0
		else
			"$COSIGN" verify --certificate-identity "$_id" --certificate-oidc-issuer "$_iss" -- "$_r" >/dev/null 2>"$CR_TMP/cosign.err" && _ok=1 || _ok=0
		fi
		if [ "$_ok" = 0 ]; then
			tail -n 5 "$CR_TMP/cosign.err" >&2
			pg_die "cosign verify failed for $_r. Fix: sign the image for the policy in $PG_SETTINGS, or pin another image."
		fi
	done
	IFS=$_ifs
	set +f
}

# cr_auth: the registry login for apply, from the settings. It is a
# folder of root with config.json (mode 0600); only apply reads it.
cr_auth() {
	_a=$(pg_setting registry_auth)
	[ -n "$_a" ] || return 0
	pg_safe_parents "$_a"
	pg_secret_file "$_a/config.json"
	DOCKER_CONFIG=$_a
	REGISTRY_AUTH_FILE=$_a/config.json
	export DOCKER_CONFIG REGISTRY_AUTH_FILE
}

# cr_inspect FILE: the containers of the project, as JSON in FILE.
cr_inspect() {
	pg_program "$RT" "$RUNTIME"
	# Not the one-off containers of "compose run".
	_ids=$("$RT" ps -a -q --filter "label=com.docker.compose.project=$NAME" --filter "label=com.docker.compose.oneoff=False")
	if [ -z "$_ids" ]; then
		echo '[]' >"$1"
		return 0
	fi
	# shellcheck disable=SC2086
	"$RT" inspect $_ids >"$1"
}
