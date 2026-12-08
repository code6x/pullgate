# shellcheck shell=sh
# shellcheck disable=SC2034 # the scripts use PG_SETTINGS_DIR
# The shared code of the recipes that pullgate ships. Each script of a
# recipe sources this file from its own folder (lib/common.sh). The build
# copies it into each recipe tarball.
#
# A script sets RECIPE_DIR and calls pg_init "$@" first. It then reads its
# settings with pg_setting and pg_setting_list. The settings file is data:
# lib/settings.awk parses it, nothing sources or evaluates it.
#
# Base tools (awk, cp, mv, rm, stat, ...) come from the fixed PATH that
# pullgate gives to each command (DESIGN.md section 11). The tools that
# do the work (python3, docker, podman, cosign) are absolute paths in the
# settings, and each is checked with pg_program before it runs.

# pg_die prints the reason and exits 1. The reason is the last line, so
# the question and the report show it (DESIGN.md section 11).
pg_die() {
	printf '%s\n' "$*" >&2
	exit 1
}

# pg_report writes one line for the owner to PULLGATE_REPORT_FILE. pullgate
# sets that file only for apply, and not in a rollback (DESIGN.md section
# 11). With no file it does nothing, so a rollback never fails on it.
pg_report() {
	if [ -n "${PULLGATE_REPORT_FILE:-}" ]; then
		printf '%s\n' "$*" >>"$PULLGATE_REPORT_FILE"
	fi
}

# The uid that may own a file besides root: the user that runs the script.
# As root, that is root only. When not root, PULLGATE_RECIPE_TEST_UID
# changes it, for the tests of a file that is "not root's"; pullgate never
# passes it
# (DESIGN.md section 11 lists the whole environment of a command).
pg_self_uid() {
	_u=$(id -u)
	if [ "$_u" != 0 ] && [ -n "${PULLGATE_RECIPE_TEST_UID:-}" ]; then
		_u=$PULLGATE_RECIPE_TEST_UID
	fi
	printf '%s\n' "$_u"
}

pg_owner_ok() {
	[ "$1" = 0 ] || [ "$1" = "$(pg_self_uid)" ]
}

# pg_safe_parents DIR: DIR and every folder above it are real folders,
# owned by root (or the user that runs the script), and not writable by
# group or others. A folder above DIR may be writable by all only with the
# sticky bit and owned by root, like /tmp. These are the checks of DESIGN.md
# section 4.
pg_safe_parents() {
	_p=$1
	case $_p in
	/*) ;;
	*) pg_die "$_p is not an absolute path. Fix: use an absolute path." ;;
	esac
	_leaf=1
	while :; do
		[ -e "$_p" ] || [ -L "$_p" ] || pg_die "$_p does not exist. Fix: create it as root with mode 0755."
		[ ! -L "$_p" ] || pg_die "$_p is a symlink. Fix: use a path with no symlink."
		[ -d "$_p" ] || pg_die "$_p is not a folder. Fix: make it a folder of root with mode 0755."
		# shellcheck disable=SC2046
		set -- $(stat -c '%u %a' -- "$_p")
		pg_owner_ok "$1" || pg_die "$_p is owned by uid $1, not by root. Fix: chown root:root $_p"
		if [ $((0$2 & 022)) -ne 0 ]; then
			if [ "$_leaf" = 1 ] || [ $((0$2 & 01000)) -eq 0 ] || [ "$1" != 0 ]; then
				pg_die "$_p can be written by group or others (mode $2). Fix: chmod go-w $_p"
			fi
		fi
		[ "$_p" != / ] || return 0
		_p=$(dirname -- "$_p")
		_leaf=0
	done
}

# pg_safe_file FILE: a regular file, not a symlink, owned by root (or the
# user that runs the script), not writable by group or others, in safe
# folders.
pg_safe_file() {
	[ ! -L "$1" ] || pg_die "$1 is a symlink. Fix: put the file itself there, owned by root, mode 0644."
	[ -f "$1" ] || pg_die "$1 is not a regular file. Fix: put the file there, owned by root, mode 0644."
	# shellcheck disable=SC2046
	set -- "$1" $(stat -c '%u %a' -- "$1")
	pg_owner_ok "$2" || pg_die "$1 is owned by uid $2, not by root. Fix: chown root:root $1"
	[ $((0$3 & 022)) -eq 0 ] || pg_die "$1 can be written by group or others (mode $3). Fix: chmod go-w $1"
	pg_safe_parents "$(dirname -- "$1")"
}

# pg_secret_file FILE: as pg_safe_file, and only its owner may read it
# (mode 0600 or 0400). Only apply and health read a secret.
pg_secret_file() {
	pg_safe_file "$1"
	_m=$(stat -c '%a' -- "$1")
	[ $((0$_m & 077)) -eq 0 ] || pg_die "$1 holds a secret, but group or others can read it (mode $_m). Fix: chmod 0600 $1"
}

# pg_program PATH: a program for the settings key KEY ($2): an absolute
# path to an executable regular file of root that no one else can change.
# A symlink on the way (like /usr/bin/python3 -> python3.12) must be
# owned by root, and the file it ends at is checked.
pg_program() {
	case $1 in
	/*) ;;
	*) pg_die "the program \"$1\" of $2 in $PG_SETTINGS is not an absolute path. Fix: set $2 to the full path." ;;
	esac
	[ -e "$1" ] || pg_die "the program $1 of $2 in $PG_SETTINGS does not exist. Fix: install it, or set $2 to its full path."
	_q=$1
	while [ "$_q" != / ]; do
		if [ -L "$_q" ]; then
			# shellcheck disable=SC2046
			set -- "$1" "$2" $(stat -c '%u' -- "$_q")
			pg_owner_ok "$3" || pg_die "$_q (on the way to the program of $2) is a symlink of uid $3, not of root. Fix: chown -h root:root $_q"
		fi
		_q=$(dirname -- "$_q")
	done
	_r=$(readlink -f -- "$1") || pg_die "cannot resolve $1. Fix: set $2 to a program that exists."
	pg_safe_file "$_r"
	[ -x "$_r" ] || pg_die "$_r ($2) is not executable. Fix: chmod 0755 $_r"
}

# pg_init [--settings FILE] [ARGS...]: find and check the settings file of
# the instance. The default is /etc/pullgate-recipes/NAME/settings.toml,
# with NAME the instance (PULLGATE_INSTANCE). The rest of the arguments
# stay in PG_ARGS.
pg_init() {
	PG_SETTINGS=
	if [ "${1:-}" = --settings ]; then
		[ $# -ge 2 ] || pg_die "--settings needs a file. Fix: give the path of the settings file."
		PG_SETTINGS=$2
		shift 2
	fi
	if [ -z "$PG_SETTINGS" ]; then
		case ${PULLGATE_INSTANCE:-} in
		'' | *[!a-z0-9-]*) pg_die "PULLGATE_INSTANCE is empty or not an instance name. Fix: run this script from pullgate, or give --settings FILE." ;;
		esac
		PG_SETTINGS=/etc/pullgate-recipes/$PULLGATE_INSTANCE/settings.toml
	fi
	case $PG_SETTINGS in
	/*) ;;
	*) pg_die "the settings path \"$PG_SETTINGS\" is not absolute. Fix: give --settings an absolute path." ;;
	esac
	PG_SETTINGS_DIR=$(dirname -- "$PG_SETTINGS")
	pg_safe_file "$PG_SETTINGS"
	# Parse the whole file once now, so a bad file fails here.
	pg_setting __check >/dev/null
}

# pg_setting KEY: the value of KEY, or its default from the schema.
pg_setting() {
	if [ "$1" = __check ]; then
		awk -f "$RECIPE_DIR/lib/settings.awk" -v want="$(awk '!/^[ \t]*(#|$)/ { print $1; exit }' "$RECIPE_DIR/settings.schema")" -v file="$PG_SETTINGS" \
			"$RECIPE_DIR/settings.schema" "$PG_SETTINGS" || pg_die "the settings file $PG_SETTINGS is not valid (see above)."
		return 0
	fi
	awk -f "$RECIPE_DIR/lib/settings.awk" -v want="$1" -v file="$PG_SETTINGS" \
		"$RECIPE_DIR/settings.schema" "$PG_SETTINGS" || pg_die "the settings file $PG_SETTINGS is not valid (see above)."
}

# pg_setting_list KEY: the items of the list KEY, one on each line.
pg_setting_list() {
	pg_setting "$1"
}

# pg_cosign_verify MODE TMPDIR REFS: cosign verify of each image reference
# of REFS (one per line, NAME@sha256:DIGEST), with the policy of the
# settings: MODE is "key" (verify_key, a file in the settings folder) or
# "keyless" (verify_identity and verify_issuer). The policy is host
# config, never the repo.
pg_cosign_verify() {
	_mode=$1
	_tmp=$2
	_refs=$3
	COSIGN=$(pg_setting cosign)
	pg_program "$COSIGN" cosign
	if [ "$_mode" = key ]; then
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
	set -f
	_ifs=$IFS
	IFS='
'
	for _r in $_refs; do
		if [ "$_mode" = key ]; then
			"$COSIGN" verify --key "$_k" -- "$_r" >/dev/null 2>"$_tmp/cosign.err" && _ok=1 || _ok=0
		else
			"$COSIGN" verify --certificate-identity "$_id" --certificate-oidc-issuer "$_iss" -- "$_r" >/dev/null 2>"$_tmp/cosign.err" && _ok=1 || _ok=0
		fi
		if [ "$_ok" = 0 ]; then
			tail -n 5 "$_tmp/cosign.err" >&2
			pg_die "cosign verify failed for $_r. Fix: sign the image for the policy in $PG_SETTINGS, or pin another image."
		fi
	done
	IFS=$_ifs
	set +f
}
