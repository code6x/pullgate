# shellcheck shell=sh
# shellcheck disable=SC2034 # the scripts use these variables
# The shared code of the scripts of the bootc recipe. Sourced after
# lib/common.sh and pg_init.

bc_load() {
	NAME=${PULLGATE_INSTANCE:-}
	case $NAME in
	'' | *[!a-z0-9-]*) pg_die "PULLGATE_INSTANCE is empty or not an instance name. Fix: run this script from pullgate." ;;
	esac
	PY=$(pg_setting python3)
	pg_program "$PY" python3
	BOOTC=$(pg_setting bootc)
	SYSTEMCTL=$(pg_setting systemctl)
	FILE=$(pg_setting file)
	case $FILE in
	'' | /* | *..* | */* | .*) pg_die "file in $PG_SETTINGS is \"$FILE\". Fix: give the name of a file at the top of the repo, like \"bootc-image\"." ;;
	esac
	ALLOW=$(pg_setting_list allowed_images)
	[ -n "$ALLOW" ] || pg_die "allowed_images in $PG_SETTINGS is empty. Fix: list the images that this host may boot, like allowed_images = [\"registry.example.com/example-org/example-os\"]."
	SIGPOLICY=$(pg_setting sigpolicy)
	UNITS=$(pg_setting_list post_boot_units)
	BC_TMP=$(mktemp -d)
	trap 'rm -rf "$BC_TMP"' EXIT
	HOME=$BC_TMP
	export HOME
}

# bc_no_auto_update: bootc's own update timer runs "bootc upgrade
# --apply", which boots a new image with no tap. Root only.
bc_no_auto_update() {
	# Only known "off" states pass; anything else, also no answer, fails.
	_s=$("$SYSTEMCTL" is-enabled bootc-fetch-apply-updates.timer 2>/dev/null || true)
	case $_s in
	masked | masked-runtime | disabled | not-found) ;;
	*) pg_die "bootc-fetch-apply-updates.timer is ${_s:-in an unknown state}: it could update and reboot the host with no tap. Fix: systemctl mask --now bootc-fetch-apply-updates.timer" ;;
	esac
	# Disabled but still running until the next boot: the same.
	_s=$("$SYSTEMCTL" is-active bootc-fetch-apply-updates.timer 2>/dev/null || true)
	case $_s in
	inactive | failed | unknown) ;;
	*) pg_die "bootc-fetch-apply-updates.timer is ${_s:-in an unknown state} (is-active): it could update and reboot the host with no tap. Fix: systemctl mask --now bootc-fetch-apply-updates.timer" ;;
	esac
}

bc_py() {
	"$PY" -I -B "$RECIPE_DIR/bootc.py" "$@"
}

# bc_image TREE: "NAME DIGEST" of the image file of TREE, after every rule
# of check, or the reason and exit 1.
bc_image() {
	set -f
	_ifs=$IFS
	IFS='
'
	# shellcheck disable=SC2046
	set -- image --file "$1/$FILE" $(for _a in $ALLOW; do printf -- '--allow\n%s\n' "$_a"; done)
	IFS=$_ifs
	set +f
	bc_py "$@"
}

# bc_status: reads "bootc status" into BOOTED, STAGED, ROLLBACK (each
# "NAME DIGEST", or "- -") and QUEUED (true or false). Root only.
bc_status() {
	"$BOOTC" status --json >"$BC_TMP/status.json" 2>"$BC_TMP/status.err" || {
		tail -n 5 "$BC_TMP/status.err" >&2
		pg_die "bootc status failed (above). Fix: check bootc on the host."
	}
	bc_py status <"$BC_TMP/status.json" >"$BC_TMP/status.txt" || pg_die "could not read bootc status (above). Fix: check bootc status --json on the host; this recipe reads the JSON of bootc 1.1."
	BOOTED=$(sed -n 's/^booted //p' "$BC_TMP/status.txt")
	STAGED=$(sed -n 's/^staged //p' "$BC_TMP/status.txt")
	ROLLBACK=$(sed -n 's/^rollback //p' "$BC_TMP/status.txt")
	QUEUED=$(sed -n 's/^rollback_queued //p' "$BC_TMP/status.txt")
}
