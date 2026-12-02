#!/bin/sh
# Runs as root on a fresh tree of the applied commit, in the read-only
# pullgate-drift@.service (README, "Drift report"). It only reads, and it
# prints only names and short facts, never the content of a host file:
# the output goes to Telegram.
# Exit 0: the host matches. Exit 1: drift; the output says what, as stable
# text (no times). Anything else: the check could not run.
set -u
src="$PULLGATE_TREE/policy.toml"
dst=/etc/example-broker/policy.toml
[ -f "$src" ] || { echo "policy.toml is missing in the applied commit"; exit 2; }
status=0
if [ ! -f "$dst" ]; then
	echo "$dst is missing"
	status=1
else
	cmp -s "$src" "$dst"
	c=$?
	case "$c" in
	0) ;;
	1)
		echo "$dst differs from the applied commit"
		status=1
		;;
	*)
		echo "cmp could not compare $dst (exit $c)"
		exit 2
		;;
	esac
fi
a="$(systemctl is-active example-broker.service)"
case "$a" in
active) ;;
inactive | failed | activating | deactivating)
	echo "example-broker.service is $a"
	status=1
	;;
*)
	echo "systemctl could not tell the state of example-broker.service"
	exit 2
	;;
esac
exit "$status"
