#!/bin/sh
# The README install as written, and one full loop under the real units
# (issue #27, DESIGN.md section 14).
#
# 1. It installs the binary with the README "install-test:binary" block,
#    or checks the binary that install.sh installed (--installed).
# 2. Nothing else: no user, no unit, no config, no folder (issues #49,
#    #55).
# 3. It publishes the instance as a recipe on a fake GitHub release
#    server on 127.0.0.1 (its files and the release API), with a fake gh,
#    and makes a local bare repo as
#    the remote and a fake Telegram on 127.0.0.1 that taps Apply on every
#    question. Then `pullgate bootstrap --recipe` checks and unpacks the
#    recipe, makes the users, the directories, the units and the config
#    from the template, pairs, runs the recipe's setup and doctor, and
#    enables the units.
# 4. It checks what bootstrap made.
# 5. A good commit: the run asks (as root, check and summary as the check
#    user), the fake taps Apply, the listener (user pullgate) writes the
#    approval, pullgate-apply@ applies it, and `pullgate status` shows it.
#    5b. A commit that moves the recipe to a new version: the recipe's
#    apply runs `pullgate recipe fetch` and `pullgate recipe use`.
# 6. It restarts the listener and checks that it comes back, and that
#    the binary under test runs it as channel-telegram through pullgate
#    channel-exec (DESIGN.md section 30).
# 7. A commit whose apply fails: the rollback, and its notice reaches the
#    fake Telegram.
# 8. With --update-to: /update from the installed build to a newer one,
#    through a fake GitHub (a fake curl and a fake gh): the question, the
#    tap, the install with the checks of install.sh, a changed unit put
#    back, a drop-in listed, and the report from the new listener.
#    8b2. A host check that tries to write /etc, a state.json and an
#    inbox under the real pullgate-host-check.service: each try fails,
#    its problems reach the fake Telegram once, and the run after an apply
#    runs in pullgate-host-check@NAME.service.
#    8b. A drift command that tries to write /etc, remount / and write
#    /proc/sys under the real pullgate-drift@.service: each try fails, and
#    pullgate drift still records the drift and sends its notice. It runs
#    on the binary under test: with --installed, only after /update.
#    8c. With the binary under test: the events of steps 5 to 7 reached a
#    sink-http receiver on 127.0.0.1 with good signatures, delivered by
#    pullgate-deliver@ as the user pullgate-sink, who cannot read root's
#    queue or state.
#    8e. With --update-to: a host with no /usr/bin/gh. The install.sh of
#    the binary under test (its pin of gh moved to a fake gh tarball on
#    the fake GitHub) downloads the pinned gh, checks its SHA-256 and
#    keeps it in /usr/local/lib/pullgate/gh; then pullgate recipe fetch
#    with no --gh checks a recipe with the kept gh, and doctor names it.
#    8d. pullgate-boot@.service passes systemd-analyze verify, can be
#    enabled, does nothing without a staged apply or without a reboot,
#    and runs health and ends the apply after a boot (a state with
#    another boot ID).
# 9. Every unit the README enables is enabled and active.
# 10. It runs the README "install-test:doctor" block: pullgate doctor must
#    find no problem.
# 11. /doctor from Telegram.
# 12. A manager instance (bootstrap --manager) adds an instance from a
#    commit of a host repo and a tap, and the new instance asks.
# 13. /add (DESIGN.md section 34): a request file of root, the question
#    with the checked recipe, a tap, and the new instance is enabled and
#    passes doctor. Then /add with fields from the fake chat: refused
#    while [add] telegram is off, asked with the Telegram line and added
#    when it is on. Then a request with replace = true: an instance with
#    its own apply script moves to the recipe with a tap.
# 14. Another channel than Telegram (DESIGN.md section 30): only files of
#    /etc/pullgate change (the catalog, the secret, listener.toml), and
#    fakeroom.py runs as the first channel under pullgate-listen.service.
#    The question, the choice and the report go through it; it runs as
#    the user pullgate and cannot read root's files; a choice of a
#    stranger, or without the key of the room, applies nothing; and with
#    a changed plugin file the run fails and nothing is applied.
# After each loop, every message root wrote must have been read and sent
# by the listener: the outbox is empty, and the listener logged no error
# and no warning.
#
# It changes the system: it installs /usr/local/bin/pullgate, adds users,
# and writes to /etc, /usr/local/lib, /srv and /var. Run it only as root,
# on a machine you throw away, such as a CI runner.
#
# Usage: sudo sh test/units/full-loop.sh PATH-TO-PULLGATE-BINARY [--update-to PATH-TO-NEWER-BINARY]
#        sudo sh test/units/full-loop.sh --installed X.Y.Z --start-units DIR [--update-to PATH-TO-NEWER-BINARY]
#
# DIR is contrib/systemd of the installed release; step 4 compares the
# units bootstrap made with it. It is needed with --update-to, because
# then the checkout holds the units of the newer binary.
#
# With --update-to, both binaries must have a release version (built with
# -ldflags "-X main.version=X.Y.Z"), the second one newer. Then the script
# moves /usr/bin/curl aside for a fake one, and puts it back at the end.
set -eu

if [ "$(id -u)" -ne 0 ]; then
	echo "full-loop.sh: run it as root, on a machine you throw away" >&2
	exit 1
fi
usage() {
	echo "usage: full-loop.sh {PATH-TO-PULLGATE-BINARY | --installed X.Y.Z [--start-units RELEASE-CHECKOUT/contrib/systemd]} [--update-to PATH-TO-NEWER-BINARY]" >&2
	echo "--installed with --update-to needs --start-units: the release's own contrib/systemd" >&2
	exit 64
}
installed=""
binary=""
update_to=""
case "${1:-}" in
--installed)
	[ -n "${2:-}" ] || usage
	installed="$2"
	shift 2
	;;
"") usage ;;
*)
	[ -f "$1" ] || usage
	binary="$(cd "$(dirname "$1")" && pwd)/$(basename "$1")"
	shift
	;;
esac
start_units=""
while [ $# -ne 0 ]; do
	case "$1" in
	--update-to)
		if [ -n "$update_to" ] || [ ! -f "${2:-}" ]; then usage; fi
		update_to="$(cd "$(dirname "$2")" && pwd)/$(basename "$2")"
		shift 2
		;;
	--start-units)
		if [ -z "$installed" ] || [ -n "$start_units" ] || [ ! -d "${2:-}" ]; then usage; fi
		start_units="$(cd "$2" && pwd)"
		shift 2
		;;
	*) usage ;;
	esac
done
# A published start with an update target: the checkout holds the
# target's units, so the start's own units must come from its release.
if [ -n "$installed" ] && [ -n "$update_to" ] && [ -z "$start_units" ]; then
	usage
fi

here="$(cd "$(dirname "$0")" && pwd)"
top="$(cd "$here/../.." && pwd)"
name=config-repo
port=18444
fail=0
spool="/var/spool/pullgate/$name"
lib=/usr/local/lib/pullgate-loop
out=/var/lib/pullgate-loop
src=/srv/pullgate-loop

err() {
	echo "FAIL: $*" >&2
	fail=1
}
die() {
	echo "FAIL: $*" >&2
	exit 1
}
step() {
	echo
	echo "=== $*"
}

# readme NAME: run the README block NAME as written, with NAME=config-repo.
readme() {
	cmds="$(sh "$here/readme-block.sh" "$1" "$top/README.md")" || die "README.md has no install-test:$1 block"
	printf '%s\n' "$cmds" | sed 's/^/README> /'
	printf '%s\n' "$cmds" | sed "s/NAME/$name/g" | sh -eu || die "the README block install-test:$1 failed (see the output above)"
}

# wait_text TEXT SECONDS: wait until the fake Telegram got a message with TEXT.
wait_text() {
	i=0
	while [ "$i" -lt "$2" ]; do
		if grep -q -F -- "$1" "$texts" 2>/dev/null; then
			return 0
		fi
		i=$((i + 1))
		sleep 1
	done
	return 1
}

# outbox_empty: wait until the listener took every file from the outbox.
outbox_empty() {
	i=0
	while [ "$i" -lt 30 ]; do
		if [ -z "$(ls -A "$spool/outbox")" ]; then
			return 0
		fi
		i=$((i + 1))
		sleep 1
	done
	return 1
}

# unit_quiet UNIT: the unit logged no error and no warning.
unit_quiet() {
	journalctl --sync || true
	# No log line at all would make the check below pass without checking.
	if ! journalctl --no-pager -o cat -u "$1" | grep -q 'level=INFO'; then
		err "$1: no log line found in the journal, so its errors cannot be checked"
	fi
	# 0.21.1 and older log a call that a restart cut as a warning
	# (code6x/pullgate#302), and --installed starts with such a release.
	cut='no such line'
	[ -z "$installed" ] || cut='level=WARN .*: terminated signal received"'
	if journalctl --no-pager -o cat -u "$1" | grep -E 'level=(ERROR|WARN)' | grep -v "$cut"; then
		err "$1 logged an error or a warning (above)"
	fi
}

# listener_read_all WHEN: every message root wrote was read and sent.
listener_read_all() {
	if ! outbox_empty; then
		ls -la "$spool/outbox" >&2
		err "$1: the listener did not take every message from the outbox"
	fi
	unit_quiet pullgate-listen.service
	if grep -q -F 'could not be read' "$texts"; then
		err "$1: the listener could not read a message that root wrote"
	fi
}

# listener_polls: wait until the listener is active and has polled the
# fake Telegram twice since now (so its start has ended).
listener_polls() {
	lp_before="$(grep -c -x getUpdates "$tglog" || true)"
	i=0
	while [ "$i" -lt 30 ]; do
		lp_now="$(grep -c -x getUpdates "$tglog" || true)"
		if systemctl is-active --quiet pullgate-listen.service && [ "$lp_now" -gt $((lp_before + 1)) ]; then
			return 0
		fi
		i=$((i + 1))
		sleep 1
	done
	err "the listener does not poll the fake Telegram"
}

# run_until_tip SHA: start runs until one has fetched SHA. A run that the
# timer started before the push is joined by `systemctl start` and does
# not see the new commit, so one start is not enough.
run_until_tip() {
	i=0
	while [ "$i" -lt 10 ]; do
		systemctl start "pullgate-run@$name.service" || err "pullgate-run@$name.service failed"
		if pullgate status "$name" | grep -q "^last tip: *$1\$"; then
			return 0
		fi
		i=$((i + 1))
		sleep 1
	done
	die "after 10 runs, pullgate status does not show the last tip $1"
}

# applied_sha: the applied SHA that `pullgate status` shows.
applied_sha() {
	pullgate status "$name" | sed -n 's/^applied: *//p'
}

# check_shipped_units DIR: every unit in DIR is the one in /etc/systemd/system.
check_shipped_units() {
	for unit_file in "$1"/*; do
		unit_name="$(basename "$unit_file")"
		cmp -s "/etc/systemd/system/$unit_name" "$unit_file" ||
			err "/etc/systemd/system/$unit_name differs from the shipped unit in $1/"
	done
}

cd "$top"

step "1. The binary"
# The channel plugin is the pullgate binary, and a plugin must be in
# folders that only root can write (DESIGN.md section 27). Some CI
# runners have /usr/local/bin with mode 0777; a host must not.
for d in /usr/local/bin /usr/local /usr; do
	chown root:root "$d"
	chmod go-w "$d"
done
if [ -n "$binary" ]; then
	bdir="$(mktemp -d)"
	cp "$binary" "$bdir/pullgate"
	(cd "$bdir" && readme binary)
	rm -rf "$bdir"
else
	got="$(/usr/local/bin/pullgate --version || true)"
	if [ "$got" != "pullgate $installed" ]; then
		die "/usr/local/bin/pullgate --version says '$got', want 'pullgate $installed'"
	fi
fi
pullgate --version

step "2. No setup by hand: bootstrap makes the users and the units"
check_user="pullgate-check-$name"
if id pullgate >/dev/null 2>&1 || id "$check_user" >/dev/null 2>&1; then
	die "the users exist before bootstrap; run this on a fresh machine"
fi
want() {
	got="$(stat -c '%U %G %a' "$1" 2>/dev/null || echo missing)"
	if [ "$got" != "$2" ]; then
		err "$1: got '$got', want '$2'"
	fi
}
want /usr/local/bin/pullgate "root root 755"

step "3. The configs, the remote and the fake Telegram"
# A local bare repo, owned by root, with one commit.
rm -rf "$src"
install -d -m 0755 -o root -g root "$src"
git init -q --bare "$src/$name.git"
git -C "$src/$name.git" symbolic-ref HEAD refs/heads/main
work="$(mktemp -d)"
git -C "$work" init -q
git -C "$work" checkout -q -b main
commit() {
	printf '%s\n' "$1" >"$work/policy.toml"
	git -C "$work" add policy.toml
	git -C "$work" -c user.name=test -c user.email=test@example.com commit -q -m "$2"
	git -C "$work" push -q "$src/$name.git" main
	git -C "$work" rev-parse HEAD
}
sha1="$(commit 'a = 1' 'a good commit')"

# The instance comes as a recipe (DESIGN.md section 20), from a fake
# GitHub release on 127.0.0.1 with a fake gh, as a project that ships a
# recipe tests it in its own CI. check and summary run as the check user;
# apply and setup as root.
install -d -m 0755 -o root -g root "$lib"
install -d -m 0755 -o root -g root "$out"
rport=18445
uport=18448 # the fake release server of /update (step 3b)
rweb="$out/releases"
rgh="$lib/recipe-gh"
cat >"$rgh" <<'EOF'
#!/bin/sh
# A fake gh for the recipe: it checks the flags as the real one would,
# and prints the signed statement with the name and SHA-256 of the file.
set -eu
if [ "$1" = --version ]; then echo "gh version 2.100.0 (2026-01-01)"; exit 0; fi
[ "$1 $2" = "attestation verify" ] || exit 9
# An older pullgate gives the file first; a newer one after "--".
f=
case $3 in
-*) shift 2 ;;
*) f=$3; shift 3 ;;
esac
self=0
id=https://github.com/example-org/example-recipe/.github/workflows/release.yml@refs/heads/main
while [ $# -gt 0 ]; do
	case $1 in
	--) f=$2; shift 2 ;;
	--repo) [ "$2" = example-org/example-recipe ] || exit 1; shift 2 ;;
	--cert-identity) [ "$2" = "$id" ] || exit 1; shift 2 ;;
	--cert-oidc-issuer) [ "$2" = https://token.actions.githubusercontent.com ] || exit 1; shift 2 ;;
	--deny-self-hosted-runners) self=1; shift ;;
	*) shift 2 ;;
	esac
done
[ "$self" = 1 ] || exit 1
[ -n "$f" ] || exit 1
printf '[{"verificationResult":{"statement":{"predicateType":"https://slsa.dev/provenance/v1","subject":[{"name":"%s","digest":{"sha256":"%s"}}]},' "$(basename "$f")" "$(sha256sum "$f" | cut -d ' ' -f 1)"
printf '"signature":{"certificate":{"issuer":"https://token.actions.githubusercontent.com","subjectAlternativeName":"%s","sourceRepositoryURI":"https://github.com/example-org/example-recipe","buildSignerURI":"%s","sourceRepositoryRef":"refs/heads/main","runnerEnvironment":"github-hosted"}}}}]' "$id" "$id"
EOF
chown root:root "$rgh"
chmod 0755 "$rgh"
# make_recipe VERSION: publish version VERSION of the recipe.
make_recipe() {
	rdir="$(mktemp -d)"
	cat >"$rdir/pullgate-recipe.toml" <<EOF
format = 1
version = "$1"

[[instance]]
name = "$name"
config = "$name.toml.in"
requires = ["install", "python3"]
setup = ["setup.sh"]
EOF
	cat >"$rdir/$name.toml.in" <<'EOF'
on_failure = "rollback"
host = "example-host"

[repo]
url = "@REPO_URL@"
branch = "@BRANCH@"

[commands]
check = ["@RECIPE_DIR@/check.sh"]
summary = ["@RECIPE_DIR@/summary.sh"]
apply = ["@RECIPE_DIR@/apply.sh"]

[watch]
paths = ["policy.toml", "recipe-version"]
EOF
	cat >"$rdir/check.sh" <<'EOF'
#!/bin/sh
# Runs as the check user: it must be able to read the tree.
set -eu
test -f "$PULLGATE_TREE/policy.toml"
test "$(id -un)" != root
EOF
	cat >"$rdir/summary.sh" <<'EOF'
#!/bin/sh
set -eu
echo "loop-summary by $(id -un)"
EOF
	cat >"$rdir/setup.sh" <<'EOF'
#!/bin/sh
# Runs once as root, at the setup, with four variables only.
set -eu
env | sort >/var/lib/pullgate-loop/setup-env
EOF
	cat >"$rdir/apply.sh" <<EOF
#!/bin/sh
# The apply fails for a policy that starts with "fail".
set -eu
if grep -q '^fail' "\$PULLGATE_TREE/policy.toml"; then
	echo "apply.sh: this policy fails on purpose" >&2
	exit 1
fi
install -m 0644 "\$PULLGATE_TREE/policy.toml" /var/lib/pullgate-loop/policy.toml
printf '%s\n' "\$PULLGATE_SHA" >/var/lib/pullgate-loop/applied-sha
printf '%s\n' "\$PULLGATE_SHA" >"/var/lib/pullgate-loop/applied-sha.\$PULLGATE_INSTANCE"
# The split form of a recipe update (DESIGN.md section 21): fetch the new
# version, then use it. It counts from the next run.
if [ -f "\$PULLGATE_TREE/recipe-version" ]; then
	v="\$(cat "\$PULLGATE_TREE/recipe-version")"
	case "\$v" in *[!0-9.]* | "") exit 1 ;; esac
	/usr/local/bin/pullgate recipe fetch "http://127.0.0.1:$rport/example-org/example-recipe/releases/download/v\$v/loop_\${v}_recipe.tar.gz" --gh "$rgh" | tail -n 1 >/var/lib/pullgate-loop/recipe-dir
	/usr/local/bin/pullgate recipe use "\$PULLGATE_INSTANCE" "\$v"
fi
EOF
	chmod 0755 "$rdir"/*.sh
	rel="$rweb/example-org/example-recipe/releases/download/v$1"
	install -d -m 0755 "$rel"
	tar -C "$rdir" --owner=0 --group=0 --numeric-owner -czf "$rel/loop_$1_recipe.tar.gz" .
	(cd "$rel" && sha256sum "loop_$1_recipe.tar.gz" >SHA256SUMS)
	printf '{}\n' >"$rel/loop_$1_recipe.sigstore.json"
	# The release API that source-github asks for the files of the
	# release (DESIGN.md section 31).
	api="$rweb/api/v3/repos/example-org/example-recipe/releases/tags"
	install -d -m 0755 "$api"
	printf '{"tag_name":"v%s","assets":[{"name":"loop_%s_recipe.tar.gz"},{"name":"SHA256SUMS"},{"name":"loop_%s_recipe.sigstore.json"}]}\n' "$1" "$1" "$1" >"$api/v$1"
	rm -rf "$rdir"
}
make_recipe 1.0.0
recipe_url="http://127.0.0.1:$rport/example-org/example-recipe/releases/download/v1.0.0/loop_1.0.0_recipe.tar.gz"

tglog="$(mktemp)"
texts="$(mktemp)"
python3 -I "$here/faketg.py" "$port" "$tglog" --tap "$texts" &
tgpid=$!
python3 -I -m http.server --bind 127.0.0.1 --directory "$rweb" "$rport" >/dev/null 2>&1 &
relpid=$!
sinkpid=""
updpid=""
cleanup() {
	kill "$tgpid" 2>/dev/null || true
	[ -z "$sinkpid" ] || kill "$sinkpid" 2>/dev/null || true
	kill "$relpid" 2>/dev/null || true
	[ -z "$updpid" ] || kill "$updpid" 2>/dev/null || true
	rm -rf "$work"
	if [ -f /usr/bin/curl.full-loop ]; then
		mv -f /usr/bin/curl.full-loop /usr/bin/curl
	fi
	if [ -f /usr/bin/gh.full-loop ]; then
		mv -f /usr/bin/gh.full-loop /usr/bin/gh
	fi
}
trap cleanup EXIT
i=0
until python3 -I -c 'import socket, sys; socket.create_connection(("127.0.0.1", int(sys.argv[1])), 1)' "$port" 2>/dev/null; do
	i=$((i + 1))
	[ "$i" -lt 20 ] || die "the fake Telegram did not start on 127.0.0.1:$port"
	sleep 0.5
done
i=0
until python3 -I -c 'import socket, sys; socket.create_connection(("127.0.0.1", int(sys.argv[1])), 1)' "$rport" 2>/dev/null; do
	i=$((i + 1))
	[ "$i" -lt 20 ] || die "the fake release server did not start on 127.0.0.1:$rport"
	sleep 0.5
done

step "3a. pullgate bootstrap --recipe: the recipe, the token, the pairing on the fake Telegram"
# The token comes on stdin, never as an argument. The owner and chat IDs
# come only from the message with the code (DESIGN.md section 17).
boot_out="$(mktemp)"
printf '123:loop-test-token-made-by-the-script\n' |
	pullgate bootstrap --token-stdin --api-url "http://127.0.0.1:$port" \
		--recipe "$recipe_url" --gh "$rgh" \
		--instance "$name" --repo "$src/$name.git" >"$boot_out" 2>&1 &
boot_pid=$!
code=""
i=0
until [ -n "$code" ]; do
	code="$(sed -n 's/^    \([0-9]\{4\}\) \([0-9]\{4\}\)$/\1\2/p' "$boot_out")"
	[ -n "$code" ] && break
	i=$((i + 1))
	[ "$i" -lt 60 ] || {
		cat "$boot_out"
		die "pullgate bootstrap printed no pairing code"
	}
	sleep 0.5
done
python3 -I -c 'import json, sys, urllib.request
urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:%s/test/say" % sys.argv[1], data=json.dumps({"text": sys.argv[2]}).encode(), method="POST"), timeout=5)' "$port" "$code"
wait "$boot_pid" || {
	cat "$boot_out"
	die "pullgate bootstrap failed"
}
cat "$boot_out"
grep -Eq '^[[:space:]]*chat_id = 4242$' /etc/pullgate/listener.toml || die "bootstrap did not take chat_id from the pairing"
if grep -q '^owner_id = 4242$' /etc/pullgate/listener.toml; then
	# The old keys: only a release before the approvers writes them
	# (DESIGN.md section 30); this pullgate reads them until the window
	# ends.
	[ -n "$installed" ] || die "bootstrap wrote the old key owner_id"
	grep -q '^\[\[approver\]\]' /etc/pullgate/listener.toml && die "bootstrap wrote the old keys and [[approver]]"
else
	grep -Eq '^[[:space:]]*id = "4242"$' /etc/pullgate/listener.toml || die "bootstrap did not take the approver id from the pairing"
	grep -q '^owner_id' /etc/pullgate/listener.toml && die "bootstrap wrote the old key owner_id"
fi
want /etc/pullgate/listener.toml "root pullgate 640"
want /etc/pullgate/bot-token "root root 600"
if grep -q loop-test-token "$boot_out"; then
	die "bootstrap printed the token"
fi
rdir0=/usr/local/lib/pullgate/recipes/example-org/example-recipe/1.0.0
want "/etc/pullgate/$name.toml" "root root 600"
want "$rdir0" "root root 755"
want "$rdir0/apply.sh" "root root 755"
grep -q '^mode = "ask"$' "/etc/pullgate/$name.toml" || err "the config from the recipe is not in ask mode"
grep -q -F "$rdir0/apply.sh" "/etc/pullgate/$name.toml" || err "the config from the recipe does not name its apply.sh"
grep -q '^version = "1.0.0"$' "/etc/pullgate/$name.recipe" || err "bootstrap wrote no recipe record"
[ "$(cut -d = -f 1 /var/lib/pullgate-loop/setup-env 2>/dev/null | tr '\n' ' ')" = "LC_ALL PATH PULLGATE_INSTANCE PULLGATE_RECIPE_DIR PWD " ] ||
	err "the setup of the recipe did not run with only its four variables: $(cat /var/lib/pullgate-loop/setup-env 2>/dev/null)"
pullgate status "$name" | grep -q '^recipe: *example-org/example-recipe v1.0.0 ' || err "pullgate status does not show the recipe"

if [ -n "$update_to" ]; then
	step "3b. A fake GitHub for /update"
	old_v="$(pullgate --version | sed 's/^pullgate //')"
	new_v="$("$update_to" --version | sed 's/^pullgate //')"
	case "$(uname -m)" in
	x86_64) arch=amd64 ;;
	aarch64) arch=arm64 ;;
	*) die "no release for $(uname -m)" ;;
	esac
	web="$out/web"
	# install.sh refuses a bin directory that group or others can write.
	# The runner image may have one; fix it, as an owner would.
	stat -c '%U %a' /usr/local/bin
	chown root:root /usr/local/bin
	chmod go-w /usr/local/bin
	# fake_release VERSION [BINARY]: the newest release on the fake GitHub.
	# With BINARY, also its files, made as the release workflow makes them.
	fake_release() {
		api="$web/api.github.com/repos/code6x/pullgate/releases"
		install -d -m 0755 "$api"
		install -d -m 0755 "$api/tags"
		printf '{"tag_name": "v%s", "body": "## v%s\\n\\n### Bug Fixes\\n\\n* a fix\\n"}\n' "$1" "$1" >"$api/latest"
		cp "$api/latest" "$api/tags/v$1"
		# The same release for source-github (DESIGN.md section 31): the
		# API under /api/v3 of the fake release server on 127.0.0.1:$uport,
		# with the names of the files.
		api3="$web/github.com/api/v3/repos/code6x/pullgate/releases"
		install -d -m 0755 "$api3/tags"
		printf '{"tag_name": "v%s", "assets": [{"name": "pullgate_%s_linux_%s.tar.gz"}, {"name": "SHA256SUMS"}, {"name": "pullgate_%s.sigstore.json"}]}\n' "$1" "$1" "$arch" "$1" >"$api3/latest"
		cp "$api3/latest" "$api3/tags/v$1"
		[ $# -eq 2 ] || return 0
		dl="$web/github.com/code6x/pullgate/releases/download/v$1"
		stage="$(mktemp -d)"
		install -d -m 0755 "$dl"
		install -m 0755 "$2" "$stage/pullgate"
		cp "$top/LICENSE" "$top/README.md" "$stage/"
		# The notes of the update question come from this file only.
		printf '# Changelog\n\n## [%s](https://example.com/c) (2026-11-26)\n\n### Features\n\n* <b>a made-up feature</b> ([#1](https://example.com/1)) ([abcdef1](https://example.com/c/abcdef1))\n' "$1" >"$stage/CHANGELOG.md"
		tar --owner=0 --group=0 --numeric-owner --mode=go-w -C "$stage" -cf - pullgate LICENSE README.md CHANGELOG.md |
			gzip -9n >"$dl/pullgate_$1_linux_$arch.tar.gz"
		rm -rf "$stage"
		(cd "$dl" && sha256sum -- *.tar.gz >SHA256SUMS)
		echo '{}' >"$dl/pullgate_$1.sigstore.json"
	}
	fake_release "$old_v"
	# The fake curl serves https://HOST/PATH from $web/HOST/PATH. install.sh
	# runs as root with PATH=/usr/sbin:/usr/bin:/sbin:/bin, so it must be
	# /usr/bin/curl. The trap puts the real one back.
	mv /usr/bin/curl /usr/bin/curl.full-loop
	cat >/usr/bin/curl <<FAKE
#!/bin/sh
out=
url=
while [ "\$#" -gt 0 ]; do
	case "\$1" in
	--output) out="\$2"; shift ;;
	esac
	url="\$1"
	shift
done
case "\$url" in
https://*) ;;
*) echo "fake curl: not HTTPS: \$url" >&2; exit 1 ;;
esac
file="$web/\${url#https://}"
[ -f "\$file" ] || { echo "curl: (22) The requested URL returned error: 404" >&2; exit 22; }
cp "\$file" "\$out"
FAKE
	chmod 0755 /usr/bin/curl
	# The fake gh: the build under test has no attestation. It writes down
	# each call. [updates] gh names it, as install.sh --gh does. With
	# --format json (verify-gh in pullgate verify-release, which a build
	# with install.sh --verify-with-installed runs), it prints what gh
	# prints for a good bundle of the release workflow: the claims of the
	# file, its last argument, with the SHA-256 of that file.
	cat >"$lib/gh" <<FAKE
#!/bin/sh
echo "\$*" >>"$out/gh-calls"
if [ "\$1" = --version ]; then
	echo "gh version 2.102.0 (2026-09-30)"
	exit 0
fi
case " \$* " in
*" --format json "*) ;;
*) exit 0 ;;
esac
for f; do :; done
sum=\$(sha256sum <"\$f") || exit 1
id=https://github.com/code6x/pullgate/.github/workflows/release.yml@refs/heads/main
printf '[{"verificationResult":{"statement":{"predicateType":"https://slsa.dev/provenance/v1","subject":[{"name":"%s","digest":{"sha256":"%s"}}]},"signature":{"certificate":{"issuer":"https://token.actions.githubusercontent.com","subjectAlternativeName":"%s","sourceRepositoryURI":"https://github.com/code6x/pullgate","sourceRepositoryIdentifier":"1453931786","buildSignerURI":"%s","sourceRepositoryRef":"refs/heads/main","runnerEnvironment":"github-hosted"}}}}]\n' "\${f##*/}" "\${sum%% *}" "\$id" "\$id"
FAKE
	chown root:root "$lib/gh"
	chmod 0755 "$lib/gh"
	printf '\n[updates]\ngh = "%s"\n' "$lib/gh" >>/etc/pullgate/listener.toml
	# The build under test gets the files of /update through source-github
	# from a fake release server; an installed release before it uses
	# install.sh and the fake curl, and does not know the key. An
	# installed release that knows the key (its binary has the text of
	# the check) gets it too.
	install -d -m 0755 "$web/github.com"
	python3 -I -m http.server --bind 127.0.0.1 --directory "$web/github.com" "$uport" >/dev/null 2>&1 &
	updpid=$!
	if [ -z "$installed" ] || grep -q -a -F 'updates.test_server' /usr/local/bin/pullgate; then
		printf 'test_server = "http://127.0.0.1:%s"\n' "$uport" >>/etc/pullgate/listener.toml
	fi
fi

step "4. What bootstrap made: users, directories, units"
want /etc/pullgate "root root 755"
want /var/spool/pullgate "root root 755"
want /var/lib/pullgate "root root 711"
id pullgate >/dev/null || die "bootstrap made no user pullgate"
id "$check_user" >/dev/null || die "bootstrap made no user $check_user"
grep -q '^Enabled and started: ' "$boot_out" || die "bootstrap did not enable the units"
# With a published starting version, its units come from its release
# (--start-units); the checkout's units are compared after /update.
if [ -n "$start_units" ]; then
	check_shipped_units "$start_units"
elif [ -z "$installed" ] || [ -z "$update_to" ]; then
	check_shipped_units "$top/contrib/systemd"
fi

# A sink for the events (DESIGN.md section 28): sink-http to a fake
# receiver on 127.0.0.1, as its own user. Only with the binary under test:
# a published release may not know [[sink]].
sinklog=""
if [ -z "$installed" ]; then
	step "4b. A sink: sink-http to a fake receiver, as the user pullgate-sink"
	id pullgate-sink >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin pullgate-sink
	sport=18447
	sinklog="$(mktemp)"
	chmod 0644 "$sinklog"
	secret_file="/etc/pullgate/$name.hooks-secret"
	head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' >"$secret_file"
	chown pullgate-sink "$secret_file"
	chmod 0600 "$secret_file"
	python3 -I "$here/fakesink.py" "$sport" "$secret_file" "$sinklog" &
	sinkpid=$!
	i=0
	until python3 -I -c 'import socket, sys; socket.create_connection(("127.0.0.1", int(sys.argv[1])), 1)' "$sport" 2>/dev/null; do
		i=$((i + 1))
		[ "$i" -lt 20 ] || die "the fake receiver did not start on 127.0.0.1:$sport"
		sleep 0.5
	done
	cat >>"/etc/pullgate/$name.toml" <<SINK

[[sink]]
name = "hooks"
plugin = "code6x.pullgate/sink-http"
secret_file = "$secret_file"
[sink.settings]
url = "http://127.0.0.1:$sport/pullgate"
SINK
	pullgate doctor "$name" | grep -F "sink hooks" || err "pullgate doctor shows no line for the sink"
fi

step "5. A good commit: ask, tap, apply"
# The timer may have started a run already; start waits for it.
run_until_tip "$sha1"
if ! wait_text "✅ Applied" 90; then
	journalctl --no-pager -o cat -u "pullgate-run@$name.service" -u pullgate-listen.service -u "pullgate-apply@$name.service" || true
	die "no 'Applied' message reached the fake Telegram"
fi
grep -q -F "loop-summary by $check_user" "$texts" || err "the question has no summary from the check user $check_user"
journalctl --sync || true
journalctl --no-pager -o cat -u "pullgate-run@$name.service" | grep -q 'msg=asked ' || err "the run did not log 'asked'"
journalctl --no-pager -o cat -u "pullgate-apply@$name.service" | grep -q 'msg=applied ' || err "pullgate-apply@$name.service did not log 'applied'"
[ "$(cat "$out/applied-sha" 2>/dev/null)" = "$sha1" ] || err "apply.sh did not apply $sha1"
[ "$(applied_sha)" = "$sha1" ] || err "pullgate status shows applied '$(applied_sha)', want $sha1"
pullgate status "$name"
want "$spool/outbox" "root pullgate 770"
want "$spool/inbox" "pullgate pullgate 700"
listener_read_all "after the good commit"

step "5b. The recipe's apply runs recipe fetch and recipe use"
make_recipe 1.0.1
printf '1.0.1\n' >"$work/recipe-version"
git -C "$work" add recipe-version
sha3="$(commit 'a = 1' 'move the recipe to 1.0.1')"
run_until_tip "$sha3"
i=0
# pullgate status shows it applied only after the whole apply returned:
# after recipe fetch and recipe use.
until [ "$(applied_sha)" = "$sha3" ]; do
	i=$((i + 1))
	[ "$i" -lt 90 ] || {
		journalctl --no-pager -o cat -u "pullgate-apply@$name.service" || true
		die "apply.sh did not apply $sha3"
	}
	sleep 1
done
rdir1=/usr/local/lib/pullgate/recipes/example-org/example-recipe/1.0.1
[ "$(cat "$out/recipe-dir")" = "$rdir1" ] || err "recipe fetch did not print the folder $rdir1"
pullgate status "$name" | grep -q '^recipe: *example-org/example-recipe v1.0.1 ' || err "after recipe use, pullgate status does not show 1.0.1"
grep -q -F "$rdir1/apply.sh" "/etc/pullgate/$name.toml" || err "recipe use did not switch the config to 1.0.1"
[ -d "$rdir0" ] || err "recipe use removed the folder of the version before"
pullgate status "$name"
# The last good commit is now this one.
sha1="$sha3"
listener_read_all "after the recipe update"

step "6. Restart the listener"
before="$(grep -c -x getUpdates "$tglog" || true)"
systemctl restart pullgate-listen.service || err "systemctl restart pullgate-listen.service failed"
i=0
while [ "$i" -lt 30 ]; do
	now="$(grep -c -x getUpdates "$tglog" || true)"
	if systemctl is-active --quiet pullgate-listen.service && [ "$now" -gt $((before + 1)) ]; then
		break
	fi
	i=$((i + 1))
	sleep 1
done
systemctl is-active --quiet pullgate-listen.service || err "the listener is not active after a restart"
[ "$now" -gt $((before + 1)) ] || err "the listener does not poll Telegram after a restart"
# The binary under test runs the channel through pullgate channel-exec
# (DESIGN.md section 30): the question, the tap and the apply of step 5
# went through channel-telegram under the real unit.
if [ -z "$installed" ]; then
	journalctl --sync || true
	journalctl --no-pager -o cat -u pullgate-listen.service | grep -q -E 'msg="the channel passed its checks".* plugin=code6x.pullgate/channel-telegram user=pullgate' ||
		err "pullgate-listen.service did not run channel-telegram through pullgate channel-exec"
	[ "$(stat -c %U "/proc/$(systemctl show -p MainPID --value pullgate-listen.service)")" = pullgate ] ||
		err "the channel does not run as the user pullgate"
fi
# The menu: set at the first start, not again after a restart (the same).
[ "$(grep -c -x setMyCommands "$tglog" || true)" = 1 ] || err "the listener must set the command menu once, at its first start"
[ "$(grep -c -x getMyCommands "$tglog" || true)" -ge 2 ] || err "the listener must read the command menu at each start"

step "7. A commit whose apply fails: rollback"
sha2="$(commit 'fail = true' 'a commit whose apply fails')"
run_until_tip "$sha2"
if ! wait_text "Rolled back to" 90; then
	journalctl --no-pager -o cat -u "pullgate-run@$name.service" -u pullgate-listen.service -u "pullgate-apply@$name.service" || true
	die "no 'Rolled back' notice reached the fake Telegram"
fi
[ "$(cat "$out/policy.toml" 2>/dev/null)" = "a = 1" ] || err "the rollback did not put back the policy of $sha1"
[ "$(applied_sha)" = "$sha1" ] || err "after the rollback, pullgate status shows applied '$(applied_sha)', want $sha1"
pullgate status "$name" | grep -q "^tip mark: *failed" || err "pullgate status does not show the tip $sha2 as failed"
pullgate status "$name"
listener_read_all "after the rollback"
unit_quiet "pullgate-run@$name.service"

if [ -n "$update_to" ]; then
	step "8. /update from $old_v to $new_v, with its units"
	# The timer has a random delay of up to an hour. One run now makes the
	# directories of the updates, so the listener can write /update.
	systemctl start pullgate-update.service || err "pullgate-update.service failed before the new release"
	fake_release "$new_v" "$update_to"
	sum="$(cut -d ' ' -f 1 "$web/github.com/code6x/pullgate/releases/download/v$new_v/SHA256SUMS")"
	# A unit that differs from the shipped one, and a drop-in.
	printf '# changed by full-loop.sh\n' >>/etc/systemd/system/pullgate-run@.timer
	install -d -m 0755 /etc/systemd/system/pullgate-listen.service.d
	printf '[Service]\nEnvironment=PULLGATE_LOOP=1\n' >/etc/systemd/system/pullgate-listen.service.d/loop.conf
	systemctl daemon-reload
	python3 -I -c 'import json, sys, urllib.request
urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:%s/test/say" % sys.argv[1], data=json.dumps({"text": sys.argv[2]}).encode(), method="POST"), timeout=5)' "$port" /update
	if ! wait_text "pullgate is updated" 300; then
		journalctl --no-pager -o cat -u pullgate-update.service -u pullgate-listen.service || true
		die "no 'pullgate is updated' report reached the fake Telegram"
	fi
	grep -F "Update pullgate to" "$texts" | grep -q -F "$sum" || err "the update question does not show the SHA-256 $sum"
	question="$(grep -F "Update pullgate to" "$texts")"
	printf '%s\n' "$question" | grep -q -F 'What changed' || err "the update question shows no notes from CHANGELOG.md"
	printf '%s\n' "$question" | grep -q -F '&lt;b&gt;a made-up feature&lt;/b&gt; (#1)' || err "the notes in the update question are not escaped and short"
	if printf '%s\n' "$question" | grep -q -F 'abcdef1'; then
		err "the notes in the update question show a commit id"
	fi
	got="$(/usr/local/bin/pullgate --version || true)"
	[ "$got" = "pullgate $new_v" ] || err "after /update, pullgate --version says '$got', want 'pullgate $new_v'"
	cmp -s "$update_to" /usr/local/bin/pullgate ||
		err "/update did not install the build under test"
	check_shipped_units "$top/contrib/systemd"
	grep -q -F 'pullgate-run@.timer' "$texts" || err "the report does not list the unit it installed"
	grep -q -F 'pullgate-listen.service.d/loop.conf' "$texts" || err "the report does not list the drop-in"
	[ -f /etc/systemd/system/pullgate-listen.service.d/loop.conf ] || err "/update removed a drop-in"
	[ "$(grep -c '^attestation verify' "$out/gh-calls" || true)" -ge 2 ] ||
		err "gh attestation verify must run before the question and again on Apply"
	# A build under test has pullgate verify-release, so its install.sh
	# lets the installed pullgate check the new one (verify-gh asks gh
	# for JSON). A published start may be older than that.
	if [ -z "$installed" ]; then
		[ "$(grep -c -e '--format json' "$out/gh-calls" || true)" -ge 2 ] ||
			err "the installed pullgate (pullgate verify-release) must check the release before the question and again on Apply"
	fi
	[ ! -e /usr/local/bin/.pullgate.prev ] || err "the old binary is still kept after a good update"
	i=0
	while [ "$i" -lt 30 ] && [ -n "$(ls -A /var/spool/pullgate/_update/outbox)" ]; do
		i=$((i + 1))
		sleep 1
	done
	[ -z "$(ls -A /var/spool/pullgate/_update/outbox)" ] || err "the listener did not take every update message from the outbox"
	journalctl --sync || true
	if journalctl --no-pager -o cat -u pullgate-update.service | grep -E 'level=ERROR'; then
		err "pullgate-update.service logged an error (above)"
	fi
	journalctl --no-pager -o cat -u pullgate-update.service | grep -q 'msg=updated ' || err "pullgate-update.service did not log 'updated'"
	systemctl is-active --quiet pullgate-listen.service || err "the listener is not active after /update"
	# The new units run the channel through pullgate channel-exec.
	journalctl --no-pager -o cat -u pullgate-listen.service | grep -q -E 'msg="the channel passed its checks".* plugin=code6x.pullgate/channel-telegram' ||
		err "after /update, pullgate-listen.service did not run channel-telegram through pullgate channel-exec"
	listener_read_all "after /update"
fi

if [ -n "$update_to" ]; then
	step "8e. No /usr/bin/gh: install.sh keeps the pinned gh, and recipe fetch uses it"
	if [ -e /usr/bin/gh ] || [ -L /usr/bin/gh ]; then
		mv -f /usr/bin/gh /usr/bin/gh.full-loop
	fi
	ghv="$(sed -n 's/^gh_version=//p' "$top/install.sh")"
	[ -n "$ghv" ] || die "install.sh pins no gh_version"
	# The pinned gh in its tarball, as the cli/cli release has it: a fake
	# that checks the recipe as recipe-gh does, and a release of pullgate
	# as the gh of /update does.
	ghstage="$(mktemp -d)"
	install -d -m 0755 "$ghstage/gh_${ghv}_linux_$arch/bin"
	cat >"$ghstage/gh_${ghv}_linux_$arch/bin/gh" <<FAKE
#!/bin/sh
case " \$* " in
*" --repo example-org/example-recipe "*)
	echo "pinned \$0 \$*" >>"$out/gh-calls"
	exec "$rgh" "\$@"
	;;
esac
exec "$lib/gh" "\$@"
FAKE
	chmod 0755 "$ghstage/gh_${ghv}_linux_$arch/bin/gh"
	ghdl="$web/github.com/cli/cli/releases/download/v$ghv"
	install -d -m 0755 "$ghdl"
	tar --owner=0 --group=0 --numeric-owner -C "$ghstage" -czf "$ghdl/gh_${ghv}_linux_$arch.tar.gz" "gh_${ghv}_linux_$arch"
	rm -rf "$ghstage"
	ghsum="$(sha256sum <"$ghdl/gh_${ghv}_linux_$arch.tar.gz")"
	ghsum="${ghsum%% *}"
	# The install.sh of the binary under test, with only its pin of gh
	# moved to the fake tarball. It installs pullgate (the same build
	# again, so the running units are not changed) as root, on a host
	# with no /usr/bin/gh, checked by the installed pullgate.
	sed "s/^gh_sha256_$arch=.*/gh_sha256_$arch=$ghsum/" "$top/install.sh" >"$work/install-fake-gh.sh"
	env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin sh "$work/install-fake-gh.sh" --reinstall --version "$new_v" --verify-with-installed >"$out/install-keep.log" 2>&1 ||
		{ cat "$out/install-keep.log"; die "install.sh failed on a host with no /usr/bin/gh"; }
	cmp -s "$update_to" /usr/local/bin/pullgate || err "install.sh did not install the build under test again"
	kept="/usr/local/lib/pullgate/gh/$ghv/gh"
	if [ ! -f "$kept" ] || [ -L "$kept" ]; then
		cat "$out/install-keep.log"
		die "install.sh did not keep the pinned gh at $kept"
	fi
	[ "$(stat -c '%U %a' "$kept")" = "root 755" ] || err "the kept gh is $(stat -c '%U %a' "$kept"), want root 755"
	[ "$(cat "/usr/local/lib/pullgate/gh/$ghv/gh.sha256")" = "$(sha256sum <"$kept" | cut -d ' ' -f 1)" ] || err "gh.sha256 is not the SHA-256 of the kept gh"
	# A check, as /update runs it, uses the kept copy, and downloads no gh.
	env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin sh "$work/install-fake-gh.sh" --check-only --reinstall --version "$new_v" --verify-with-installed >"$out/install-keep2.log" 2>&1 ||
		{ cat "$out/install-keep2.log"; die "the second install.sh --check-only failed"; }
	grep -q -F "Using the kept pinned gh" "$out/install-keep2.log" || { cat "$out/install-keep2.log"; err "the second check did not use the kept gh"; }
	if grep -q -F "Downloading gh" "$out/install-keep2.log"; then
		err "the second check downloaded gh again"
	fi
	# recipe fetch with no --gh: the kept gh checks the recipe.
	install -d -m 0700 /root/pullgate-nogh-recipes
	pullgate recipe fetch "$recipe_url" --dir /root/pullgate-nogh-recipes >"$out/fetch-nogh.log" 2>&1 ||
		{ cat "$out/fetch-nogh.log"; die "pullgate recipe fetch with no --gh failed on a host with no /usr/bin/gh"; }
	grep -q -F "Checking with the pinned gh $ghv that install.sh keeps at $kept" "$out/fetch-nogh.log" ||
		{ cat "$out/fetch-nogh.log"; err "recipe fetch did not say that it uses the kept gh"; }
	grep -q -F "pinned $kept attestation verify" "$out/gh-calls" || err "the kept gh did not check the recipe"
	pullgate doctor >"$out/doctor-nogh.log" 2>&1 || true
	grep -q -F "with the pinned gh $ghv that install.sh keeps at $kept" "$out/doctor-nogh.log" ||
		{ cat "$out/doctor-nogh.log"; err "doctor does not name the kept gh"; }
	if [ -f /usr/bin/gh.full-loop ]; then
		mv -f /usr/bin/gh.full-loop /usr/bin/gh
	fi
fi

# The drift report needs the binary under test and its units: a published
# release may be older than pullgate drift. So it runs after /update.
if [ -n "$installed" ] && [ -z "$update_to" ]; then
	step "8b. The drift report: skipped, pullgate $installed may not have pullgate drift. Use --update-to"
else
	step "8b. The drift report under the real pullgate-drift@.service"
	# A drift command that tries to change the host. Each try must fail under
	# the read-only unit (DESIGN.md section 25), and pullgate drift must still
	# record the result and send its notice.
	install -d -m 0755 "$lib"
	cat >"$lib/drift.sh" <<'EOF'
#!/bin/sh
# Each try prints NAME-denied only when the kernel refused it: a read-only
# file system or no permission, never a missing program or path.
st="/var/lib/pullgate/$PULLGATE_INSTANCE"
sp="/var/spool/pullgate/$PULLGATE_INSTANCE"
try() {
	what="$1"
	shift
	if msg="$("$@" 2>&1)"; then
		echo "$what-written"
	elif printf '%s' "$msg" | grep -q -i -E 'read-only file system|operation not permitted|permission denied|must be superuser'; then
		echo "$what-denied"
	else
		echo "$what-unclear: $msg"
	fi
}
command -v python3 >/dev/null && echo python-found
try etc touch /etc/pullgate-drift-probe
# mount(2) itself, with MS_REMOUNT (32) and no MS_RDONLY: read-write. The
# mount program would first look for / in fstab.
try remount python3 -I -c 'import ctypes, os, sys
l = ctypes.CDLL(None, use_errno=True)
r = l.mount(b"none", b"/", None, ctypes.c_ulong(32), None)
sys.exit(0 if r == 0 else os.strerror(ctypes.get_errno()))'
v="$(cat /proc/sys/kernel/sysrq)"
try proc sh -c "echo $v >/proc/sys/kernel/sysrq"
try state touch "$st/state.json"
try auto sh -c "echo x >$st/auto-approval"
try refs sh -c "echo x >$st/repo.git/refs/pullgate/probe"
try inbox sh -c "echo x >$sp/inbox/probe.json"
[ "$PULLGATE_DRIFT" = 1 ] && [ -f "$PULLGATE_TREE/policy.toml" ] && echo tree-ok
exit 1
EOF
	chmod 0755 "$lib/drift.sh"
	cp -p "/etc/pullgate/$name.toml" "$out/config-before-drift"
	sed -i "s|^\[commands\]\$|[commands]\ndrift = [\"$lib/drift.sh\"]|" "/etc/pullgate/$name.toml"
	grep -q -F "drift = [\"$lib/drift.sh\"]" "/etc/pullgate/$name.toml" || die "could not add drift to /etc/pullgate/$name.toml"
	# One run of the binary under test makes the drift folder: with
	# --installed, the older release made the other folders.
	systemctl start "pullgate-run@$name.service" || err "pullgate-run@$name.service failed before the drift run"
	state_before="$(sha256sum "/var/lib/pullgate/$name/state.json")"
	rec="/var/lib/pullgate/$name/drift/last.json"
	# A run that the timer started holds the lock: then pullgate drift logs
	# "busy" and records nothing, so start it again.
	i=0
	while [ "$i" -lt 10 ]; do
		systemctl start "pullgate-drift@$name.service" || err "pullgate-drift@$name.service failed"
		if grep -q '"result"' "$rec" 2>/dev/null; then
			break
		fi
		i=$((i + 1))
		sleep 2
	done
	[ ! -e /etc/pullgate-drift-probe ] || err "the drift command could write to /etc"
	for p in "/var/lib/pullgate/$name/auto-approval" "/var/lib/pullgate/$name/repo.git/refs/pullgate/probe" "$spool/inbox/probe.json"; do
		[ ! -e "$p" ] || err "the drift command could write $p"
	done
	[ -f "$rec" ] || err "pullgate drift wrote no drift record $rec"
	want "$rec" "root root 600"
	cat "$rec" || true
	grep -q '"result": "drift"' "$rec" || err "the drift record does not say drift"
	for w in python-found etc-denied remount-denied proc-denied state-denied auto-denied refs-denied inbox-denied tree-ok; do
		grep -q -F "$w" "$rec" || err "the drift record has no $w: the drift command could change the host, or did not get its tree"
	done
	[ "$(sha256sum "/var/lib/pullgate/$name/state.json")" = "$state_before" ] || err "a drift run changed state.json"
	pullgate status "$name" | grep -q '^drift: *found ' || err "pullgate status does not show the drift"
	wait_text "Drift: the host differs from the applied commit" 60 || err "no drift notice reached the fake Telegram"
	journalctl --sync || true
	if journalctl --no-pager -o cat -u "pullgate-drift@$name.service" | grep -E 'level=ERROR'; then
		err "pullgate-drift@$name.service logged an error (above)"
	fi
	journalctl --no-pager -o cat -u "pullgate-drift@$name.service" | grep -q 'result=drift' || err "pullgate-drift@$name.service did not log result=drift"
	pullgate status "$name"
	cp -p "$out/config-before-drift" "/etc/pullgate/$name.toml"
	listener_read_all "after the drift report"
fi

# The host check needs the binary under test and its units, as the drift
# report.
if [ -n "$installed" ] && [ -z "$update_to" ]; then
	step "8b2. The host check: skipped, pullgate $installed may not have pullgate host-check. Use --update-to"
else
	step "8b2. The host check under the real pullgate-host-check.service"
	# A check that tries to change the host. Each try must fail under the
	# read-only unit (DESIGN.md section 32), and its problems must reach the
	# owner once.
	install -d -m 0755 "$lib"
	cat >"$lib/host-check.sh" <<'EOF'
#!/bin/sh
try() {
	what="$1"
	shift
	if msg="$("$@" 2>&1)"; then
		echo "$what-written"
	elif printf '%s' "$msg" | grep -q -i -E 'read-only file system|operation not permitted|permission denied'; then
		echo "$what-denied"
	else
		echo "$what-unclear: $msg"
	fi
}
try etc touch /etc/pullgate-host-check-probe
try state sh -c 'for f in /var/lib/pullgate/*/state.json; do touch "$f" || exit 1; done'
try inbox sh -c 'for d in /var/spool/pullgate/*/inbox; do echo x >"$d/host-probe.json" || exit 1; done'
[ "$PULLGATE_HOST_CHECK" = 1 ] && echo env-ok
exit 1
EOF
	chmod 0755 "$lib/host-check.sh"
	cp -p /etc/pullgate/listener.toml "$out/listener-before-host-check"
	printf '\n[host_check]\ncommand = ["%s"]\ninterval = "1h"\n' "$lib/host-check.sh" >>/etc/pullgate/listener.toml
	# The listener reads the outbox of the host check only with [host_check].
	systemctl restart pullgate-listen.service || err "the listener did not restart with [host_check]"
	systemctl is-enabled --quiet pullgate-host-check.timer || err "pullgate-host-check.timer is not enabled"
	state_before="$(sha256sum "/var/lib/pullgate/$name/state.json")"
	hrec=/var/lib/pullgate/_host/host-check.json
	# A run of an instance holds its lock: then the timer run logs "busy",
	# so start it again.
	i=0
	while [ "$i" -lt 10 ]; do
		systemctl start pullgate-host-check.service || err "pullgate-host-check.service failed"
		if grep -q '"result": "problems"' "$hrec" 2>/dev/null; then
			break
		fi
		i=$((i + 1))
		sleep 2
	done
	[ -f "$hrec" ] || err "pullgate host-check wrote no record $hrec"
	want "$hrec" "root root 600"
	cat "$hrec" || true
	[ ! -e /etc/pullgate-host-check-probe ] || err "the host check could write to /etc"
	[ ! -e "$spool/inbox/host-probe.json" ] || err "the host check could write an inbox"
	for w in etc-denied state-denied inbox-denied env-ok; do
		grep -q -F "$w" "$hrec" || err "the host check record has no $w: the check could change the host"
	done
	[ "$(sha256sum "/var/lib/pullgate/$name/state.json")" = "$state_before" ] || err "a host check run changed state.json"
	wait_text "host check: PROBLEMS (4)" 60 || err "no host check notice reached the fake Telegram"
	pullgate status --host | grep -q '^host check: PROBLEMS (4)' || err "pullgate status --host does not show the problems"
	# The run after an apply of the instance: its own unit, the same
	# sandbox, no notice (the message of the apply shows it).
	systemctl start "pullgate-host-check@$name.service" || err "pullgate-host-check@$name.service failed"
	grep -q "\"trigger\": \"apply $name\"" "$hrec" || err "the run after an apply did not write its record"
	journalctl --sync || true
	if journalctl --no-pager -o cat -u pullgate-host-check.service -u "pullgate-host-check@$name.service" | grep -E 'level=ERROR'; then
		err "the host check logged an error (above)"
	fi
	pullgate status --host
	# /host from Telegram: the path unit starts the answer (section 32).
	systemctl is-active --quiet pullgate-host-status.path || err "pullgate-host-status.path is not active"
	python3 -I -c 'import json, sys, urllib.request
urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:%s/test/say" % sys.argv[1], data=json.dumps({"text": sys.argv[2]}).encode(), method="POST"), timeout=5)' "$port" /host
	if ! wait_text "timer: every 1h" 60; then
		journalctl --no-pager -o cat -u pullgate-host-status.service -u pullgate-listen.service | tail -n 40 || true
		err "no answer to /host reached the fake Telegram"
	fi
	want /var/lib/pullgate/_host/answered-at "root root 600"
	cp -p "$out/listener-before-host-check" /etc/pullgate/listener.toml
	systemctl restart pullgate-listen.service || err "the listener did not restart"
	listener_read_all "after the host check"
fi

# /reboot needs the binary under test and its units, as the host check.
if [ -n "$installed" ] && [ -z "$update_to" ]; then
	step "8b3. /reboot: skipped, pullgate $installed may not have pullgate reboot. Use --update-to"
else
	step "8b3. /reboot under the real pullgate-reboot units, with a fake reboot command"
	# The fake reboot: it records its run, then stops the unit as a
	# shutdown would (DESIGN.md section 33). Nothing reboots.
	install -d -m 0755 "$lib"
	cat >"$lib/fake-reboot.sh" <<EOF
#!/bin/sh
date +%s >"$out/rebooted"
systemctl --no-block stop pullgate-reboot.service
EOF
	chmod 0755 "$lib/fake-reboot.sh"
	rm -f "$out/rebooted"
	cp -p /etc/pullgate/listener.toml "$out/listener-before-reboot"
	printf '\n[reboot]\ncommand = ["%s"]\n' "$lib/fake-reboot.sh" >>/etc/pullgate/listener.toml
	# A bootstrap of a release before /reboot wrote the owner without
	# reboot = true: allow it, as an owner would.
	if grep -q '^ *update = true$' /etc/pullgate/listener.toml && ! grep -q '^ *reboot = true$' /etc/pullgate/listener.toml; then
		sed -i 's/^\( *\)update = true$/\1update = true\n\1reboot = true/' /etc/pullgate/listener.toml
	fi
	# The listener reads the approvers at its start. A restart while the
	# last one still starts would stop its channel-exec: wait until it
	# polls Telegram first, and again after the restart.
	listener_polls
	systemctl restart pullgate-listen.service || err "the listener did not restart with [reboot]"
	listener_polls
	systemctl is-enabled --quiet pullgate-reboot.path || err "pullgate-reboot.path is not enabled"
	systemctl is-enabled --quiet pullgate-reboot.timer || err "pullgate-reboot.timer is not enabled"
	# The units of /add (DESIGN.md section 34) are new units too. With no
	# request in /etc/pullgate/add, a run asks nothing and ends well.
	systemctl is-enabled --quiet pullgate-add.path || err "pullgate-add.path is not enabled"
	systemctl is-enabled --quiet pullgate-add.timer || err "pullgate-add.timer is not enabled"
	systemctl start pullgate-add.service || err "pullgate-add.service failed with no request"
	[ -d /var/lib/pullgate/_add ] || err "pullgate add made no state folder"
	# One run makes the folders of /reboot, as the timer does after a boot.
	systemctl start pullgate-reboot.service || err "pullgate-reboot.service failed before /reboot"
	python3 -I -c 'import json, sys, urllib.request
urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:%s/test/say" % sys.argv[1], data=json.dumps({"text": sys.argv[2]}).encode(), method="POST"), timeout=5)' "$port" /reboot
	# The fake Telegram taps "Reboot now" of the question.
	if ! wait_text "Rebooting now" 90; then
		journalctl --no-pager -o cat -u pullgate-reboot.service -u pullgate-listen.service | tail -n 40 || true
		die "no 'Rebooting now' reached the fake Telegram"
	fi
	grep -q -F "Reboot this host?" "$texts" || err "no reboot question reached the fake Telegram"
	i=0
	while [ "$i" -lt 30 ] && [ ! -f "$out/rebooted" ]; do
		i=$((i + 1))
		sleep 1
	done
	[ -f "$out/rebooted" ] || err "the reboot command of [reboot] did not run"
	rstate=/var/lib/pullgate/_reboot/state.json
	want "$rstate" "root root 600"
	grep -q '"boot_id": "'"$(cat /proc/sys/kernel/random/boot_id)"'"' "$rstate" || err "the marker does not hold the boot ID"
	pullgate status --reboot | grep -q 'Up again" not sent yet' || err "pullgate status --reboot does not show the reboot"
	# A fake boot: the marker gets another boot ID, as after a real boot.
	sed -i 's/"boot_id": "[^"]*"/"boot_id": "00000000-0000-4000-8000-000000000000"/' "$rstate"
	systemctl start pullgate-reboot.service || err "pullgate-reboot.service failed after the fake boot"
	wait_text "Up again" 60 || err "no 'Up again' reached the fake Telegram"
	grep -F "Up again" "$texts" | grep -q -F "Instances: " || err "'Up again' does not show the instances"
	pullgate status --reboot | grep -q '^last reboot: ' || err "pullgate status --reboot does not show the last reboot"
	journalctl --sync || true
	if journalctl --no-pager -o cat -u pullgate-reboot.service | grep -E 'level=ERROR'; then
		err "pullgate-reboot.service logged an error (above)"
	fi
	cp -p "$out/listener-before-reboot" /etc/pullgate/listener.toml
	systemctl restart pullgate-listen.service || err "the listener did not restart"
	listener_polls
	listener_read_all "after /reboot"
fi

if [ -n "$sinklog" ]; then
	step "8c. The events reached the sink, outside the lock, as its own user"
	i=0
	until grep -q 'ok dev.pullgate.rolled_back ' "$sinklog"; do
		i=$((i + 1))
		if [ "$i" -ge 90 ]; then
			cat "$sinklog"
			journalctl --no-pager -o cat -u "pullgate-deliver@$name.service" | tail -40 || true
			die "the event rolled_back did not reach the fake receiver"
		fi
		systemctl start "pullgate-deliver@$name.service" || true
		sleep 2
	done
	cat "$sinklog"
	for ev in question_sent approved apply_started applied failed rollback_started rolled_back; do
		grep -q "^ok dev.pullgate.$ev " "$sinklog" || err "the receiver got no $ev event"
	done
	if grep -q '^bad' "$sinklog"; then
		err "the receiver got an event with a bad signature or content type"
	fi
	want "/var/lib/pullgate/$name/events" "root root 700"
	want "/var/lib/pullgate/$name/events/hooks" "root root 700"
	# The sink's user cannot read root's queue or state.
	for f in "/var/lib/pullgate/$name/events/hooks/status.json" "/var/lib/pullgate/$name/events/seq" "/var/lib/pullgate/$name/state.json"; do
		[ -f "$f" ] || err "$f is not there, so the read test of the sink's user means nothing"
		if runuser -u pullgate-sink -- cat "$f" >/dev/null 2>&1; then
			err "the sink's user can read $f"
		fi
	done
	journalctl --sync || true
	journalctl --no-pager -o cat -u "pullgate-deliver@$name.service" | grep -q 'msg="deliver: accepted"' || err "pullgate-deliver@$name.service logged no accepted event"
	# The receiver logs before it answers: wait until the deliverer has
	# removed the last event too.
	i=0
	until pullgate status "$name" | grep -E '^sink: +sink hooks: 0 waiting'; do
		i=$((i + 1))
		if [ "$i" -ge 30 ]; then
			err "pullgate status does not show the sink with nothing waiting"
			break
		fi
		systemctl start "pullgate-deliver@$name.service" || true
		sleep 1
	done
fi

# The boot unit of an apply that ends with a reboot (DESIGN.md section
# 10). It needs the binary under test, as 8b does. CI cannot reboot, so a
# reboot is a state.json in phase boot with a boot ID that is not this
# boot's: the same as a power loss after the staging.
if [ -n "$installed" ] && [ -z "$update_to" ]; then
	step "8d. pullgate-boot@.service: skipped, pullgate $installed may not have it. Use --update-to"
else
	step "8d. pullgate-boot@.service: verify, enable, and health after a boot"
	unit=/etc/systemd/system/pullgate-boot@.service
	[ -f "$unit" ] || err "$unit was not installed"
	want "$unit" "root root 644"
	vout="$(systemd-analyze verify --man=no "$unit" 2>&1)" || err "systemd-analyze verify $unit failed: $vout"
	# Only messages about our own unit count, as in the CI job of the
	# example units.
	if printf '%s\n' "$vout" | grep -F 'pullgate-boot@'; then
		err "systemd-analyze verify $unit printed a message about it (above)"
	fi
	systemctl enable "pullgate-boot@$name.service" || err "systemctl enable pullgate-boot@$name.service failed"
	[ "$(systemctl is-enabled "pullgate-boot@$name.service" 2>/dev/null || true)" = enabled ] || err "pullgate-boot@$name.service is not enabled"
	stf="/var/lib/pullgate/$name/state.json"
	# boot_unit RESULT: start the unit, wait for its end, and check that
	# it logged result=RESULT.
	boot_unit() {
		since="$(date '+%Y-%m-%d %H:%M:%S')"
		sleep 1
		systemctl start "pullgate-boot@$name.service" || err "pullgate-boot@$name.service did not start"
		i=0
		while [ "$i" -lt 60 ] && systemctl is-active --quiet "pullgate-boot@$name.service"; do
			i=$((i + 1))
			sleep 1
		done
		journalctl --sync || true
		journalctl --no-pager -o cat -u "pullgate-boot@$name.service" --since "$since" | grep -q "result=$1" ||
			err "pullgate-boot@$name.service did not log result=$1: $(journalctl --no-pager -o cat -u "pullgate-boot@$name.service" --since "$since" | tail -n 5)"
	}
	# stage BOOT_ID: the phase boot of the applied commit, as apply
	# writes it after exit 10. It takes the lock of the instance, as every
	# pullgate command does: a run of the timer at the same time would
	# write its own state over this one.
	stage() {
		timeout 120 python3 -I -c 'import fcntl, json, os, sys
p, boot = sys.argv[1], sys.argv[2]
lock = open(os.path.join(os.path.dirname(p), "lock"), "r+")
fcntl.flock(lock, fcntl.LOCK_EX)
with open(p) as f:
    st = json.load(f)
st["in_progress"] = {"phase": "boot", "sha": st["applied"], "old_sha": "", "started": "2026-01-01T00:00:00Z", "boot_id": boot, "staged": "2026-01-01T00:00:00Z"}
with open(p, "w") as f:
    json.dump(st, f, indent=2)' "$stf" "$1" || err "could not write the phase boot to $stf"
	}
	# 1. No phase boot: it does nothing.
	boot_unit nothing
	# 2. The same boot ID: not rebooted yet; the phase stays.
	stage "$(cat /proc/sys/kernel/random/boot_id)"
	boot_unit waiting-for-reboot
	grep -q '"phase": "boot"' "$stf" || err "the phase boot is gone without a reboot"
	pullgate status "$name" | grep -q '^in progress: *boot: waiting for the reboot since ' || err "pullgate status does not show the wait for the reboot"
	# 3. Another boot ID (a reboot): health runs and ends the apply.
	stage 00000000-0000-4000-8000-000000000000
	boot_unit applied
	if grep -q in_progress "$stf"; then
		err "health after the boot did not end the phase boot"
	fi
	want "$stf" "root root 600"
	wait_text "Health after the boot passed." 60 || err "no report after the boot reached the fake Telegram"
	systemctl disable "pullgate-boot@$name.service" || err "systemctl disable pullgate-boot@$name.service failed"
	if journalctl --no-pager -o cat -u "pullgate-boot@$name.service" | grep -E 'level=ERROR'; then
		err "pullgate-boot@$name.service logged an error (above)"
	fi
	listener_read_all "after the boot unit"
fi

step "9. Every unit that bootstrap enables"
units="$(pullgate units | python3 -I -c 'import json, sys; print("\n".join(sorted(json.load(sys.stdin)["enable"])))' | sed "s/NAME/$name/g")"
n=0
for u in $units; do
	n=$((n + 1))
	state="$(systemctl is-enabled "$u" 2>/dev/null || true)"
	[ "$state" = enabled ] || err "$u: systemctl is-enabled says '$state', want 'enabled'"
	state="$(systemctl is-active "$u" 2>/dev/null || true)"
	[ "$state" = active ] || err "$u: systemctl is-active says '$state', want 'active'"
	echo "$u: enabled, active"
done
[ "$n" -ge 4 ] || err "found $n units in the README start block, want at least 4"

step "10. The README doctor: every check ok"
# The run unit's last run made every directory, so no "not made yet" note.
doctor_cmds="$(sh "$here/readme-block.sh" doctor "$top/README.md")" || die "README.md has no install-test:doctor block"
doctor_out="$(printf '%s\n' "$doctor_cmds" | sh -eu 2>&1)" || {
	printf '%s\n' "$doctor_out"
	die "pullgate doctor found a problem (above)"
}
printf '%s\n' "$doctor_out"
printf '%s\n' "$doctor_out" | grep -q '^All checks passed\.$' || err "pullgate doctor did not say: All checks passed."
if printf '%s\n' "$doctor_out" | grep -q '^PROBLEM'; then
	err "pullgate doctor printed a PROBLEM line"
fi
# A note is no problem, but here every check must be ok: only the note
# that Telegram was not checked (no --telegram), and the note that check
# and summary use the default sandbox (check_sandbox, issue #86), and
# the note of [updates] test_server (the fake release server of this
# test), are expected. A published release before the approvers wrote
# the old keys of listener.toml: then the notes that print the new form
# are expected too (DESIGN.md section 30).
legacy_note='^note *telegram: not checked'
if [ -n "$installed" ] && grep -q '^owner_id = ' /etc/pullgate/listener.toml; then
	printf '%s\n' "$doctor_out" | grep -q '^note *listener config: .*owner_id, chat_id, api_url and token_file are the old form' ||
		err "pullgate doctor did not name the old keys of listener.toml"
	# Only the note of the old form and the lines of the new form.
	legacy_note='^note *listener config: \(.*owner_id, chat_id, api_url and token_file are the old form\|  \)'
fi
if printf '%s\n' "$doctor_out" | grep '^note' | grep -v -e '^note *telegram: not checked' -e '^note *check sandbox: default ' -e '^note *updates: \[updates\] test_server is set' -e "$legacy_note"; then
	err "pullgate doctor printed a note (above); on this host every check must be ok"
fi

step "11. /doctor from Telegram: root runs the checks in the run unit"
python3 -I -c 'import json, sys, urllib.request
urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:%s/test/say" % sys.argv[1], data=json.dumps({"text": sys.argv[2]}).encode(), method="POST"), timeout=5)' "$port" "/doctor $name"
if ! wait_text "Doctor of $name" 90; then
	journalctl --no-pager -o cat -u "pullgate-run@$name.service" -u pullgate-listen.service | tail -n 40 || true
	die "no /doctor answer reached the fake Telegram"
fi
doctor_tg="$(grep -F "Doctor of $name" "$texts")"
printf '%s\n' "$doctor_tg"
printf '%s\n' "$doctor_tg" | grep -q -F 'All checks passed.' || err "/doctor did not say: All checks passed (the checks fail in the run unit)"
printf '%s\n' "$doctor_tg" | grep -q -F 'PROBLEM' && err "/doctor printed a PROBLEM line"
printf '%s\n' "$doctor_tg" | grep -q -F 'check sandbox: default' || err "/doctor shows no line for the sandbox of check and summary (issue #86)"
h="$(hostname)"
if [ -n "$h" ] && printf '%s\n' "$doctor_tg" | grep -q -i -F -- "$h"; then
	err "the /doctor answer holds the host name"
fi
if printf '%s\n' "$doctor_tg" | grep -q -E '127\.0\.0\.1|loop-test-token|/home/|/tmp/'; then
	err "the /doctor answer holds an address, the token or a path outside pullgate"
fi

step "12. A manager adds an instance from git: a commit, a tap, and the new instance asks"
# The host repo: the folder of the manager with instances.toml, and one
# folder per instance with its data (DESIGN.md section 23).
mgr=manager
app=example-app
host_repo="$src/host.git"
git init -q --bare "$host_repo"
git -C "$host_repo" symbolic-ref HEAD refs/heads/main
hwork="$(mktemp -d)"
git -C "$hwork" init -q
git -C "$hwork" checkout -q -b main
# hcommit MESSAGE: commit all of $hwork, push it, and print the SHA.
hcommit() {
	git -C "$hwork" add -A
	git -C "$hwork" -c user.name=test -c user.email=test@example.com commit -q -m "$1"
	git -C "$hwork" push -q "$host_repo" main
	git -C "$hwork" rev-parse HEAD
}
install -d "$hwork/$mgr" "$hwork/$app"
printf '# The instances that the manager adds.\n' >"$hwork/$mgr/instances.toml"
hcommit 'the folder of the manager' >/dev/null
mgr_out="$(mktemp)"
pullgate bootstrap --manager --add --instance "$mgr" --repo "$host_repo" --gh "$rgh" \
	--allow example-org/example-recipe --allow-test-server >"$mgr_out" 2>&1 || {
	cat "$mgr_out"
	die "pullgate bootstrap --manager failed"
}
cat "$mgr_out"
want "/etc/pullgate/$mgr.toml" "root root 600"
grep -q '^mode = "ask"$' "/etc/pullgate/$mgr.toml" || err "the manager is not in ask mode"
grep -q '^on_failure = "pause"$' "/etc/pullgate/$mgr.toml" || err "the manager does not use on_failure = pause"
grep -q '^ *apply_timeout = "60m"$' "/etc/pullgate/$mgr.toml" || err "the manager has not the longer apply_timeout"
# One commit: the entry, pinned to the SHA-256 of the release file, and
# the data of the new instance.
rsum="$(cut -d ' ' -f 1 "$rweb/example-org/example-recipe/releases/download/v1.0.0/SHA256SUMS")"
cat >>"$hwork/$mgr/instances.toml" <<EOF
[[instance]]
name = "$app"
recipe = "$recipe_url"
sha256 = "$rsum"
recipe_instance = "$name"
EOF
printf 'a = 1\n' >"$hwork/$app/policy.toml"
hsha="$(hcommit "add $app")"
# The manager asks; the fake owner taps Apply; root adds the instance.
i=0
until grep -q -F "add $app: example-org/example-recipe v1.0.0 (its setup and apply run as root)" "$texts"; do
	systemctl start "pullgate-run@$mgr.service" || err "pullgate-run@$mgr.service failed"
	i=$((i + 1))
	[ "$i" -lt 30 ] || {
		journalctl --no-pager -o cat -u "pullgate-run@$mgr.service" | tail -n 40 || true
		pullgate status "$mgr" || true
		die "the manager did not ask about the add of $app ($hsha)"
	}
	sleep 1
done
i=0
until grep -q "^instances = .*\"$app\"" /etc/pullgate/listener.toml && [ -f "/etc/pullgate/$app.recipe" ]; do
	i=$((i + 1))
	[ "$i" -lt 180 ] || {
		journalctl --no-pager -o cat -u "pullgate-apply@$mgr.service" | tail -n 60 || true
		die "the manager did not add $app"
	}
	sleep 1
done
grep -q "^ *dir = \"$app\"$" "/etc/pullgate/$app.toml" || err "the added instance has not its folder of the host repo"
grep -q "^managed_by = \"$mgr\"$" "/etc/pullgate/$app.recipe" || err "the record of $app does not name the manager"
pullgate status "$app" | grep -q "^added by: *the manager instance $mgr" || err "pullgate status $app does not say who added it"
# Health of the manager passed: the add is applied.
i=0
until pullgate status "$mgr" | grep -q "^applied: *$hsha"; do
	i=$((i + 1))
	[ "$i" -lt 90 ] || {
		journalctl --no-pager -o cat -u "pullgate-apply@$mgr.service" | tail -n 60 || true
		# The units of the new instance, when its health failed on one.
		journalctl --no-pager -u "pullgate-apply@$app.path" -u "pullgate-apply@$app.service" | tail -n 40 || true
		systemctl status --no-pager "pullgate-apply@$app.path" || true
		die "pullgate status $mgr does not show the add as applied"
	}
	sleep 1
done
systemctl is-enabled --quiet "pullgate-run@$app.timer" || err "the units of $app are not enabled"
# The new instance asks about its folder.
i=0
until grep -q -F "instance <b>$app</b>" "$texts"; do
	systemctl start "pullgate-run@$app.service" || err "pullgate-run@$app.service failed"
	i=$((i + 1))
	[ "$i" -lt 60 ] || {
		journalctl --no-pager -o cat -u "pullgate-run@$app.service" | tail -n 60 || true
		die "the added instance $app sent no question"
	}
	sleep 1
done
pullgate status "$mgr"
pullgate status "$app"
rm -rf "$hwork"

# /add needs the binary under test and its units, and the kept pinned gh
# of 8e: pullgate add checks a recipe with the gh of the host, and the
# fake recipe passes only the fake gh.
if [ -z "$update_to" ]; then
	step "13. /add: skipped, it needs the kept gh of step 8e. Use --update-to"
else
	step "13. /add: a request of root, a tap, and the new instance; then /add with fields (the opt-in)"
	# As in 8e: no /usr/bin/gh, so the kept pinned gh (the fake) checks.
	if [ -e /usr/bin/gh ] || [ -L /usr/bin/gh ]; then
		mv -f /usr/bin/gh /usr/bin/gh.full-loop
	fi
	gh_before="$(grep -c -F 'attestation verify' "$out/gh-calls" || true)"
	# say TEXT: the fake owner sends TEXT.
	say() {
		python3 -I -c 'import json, sys, urllib.request
urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:%s/test/say" % sys.argv[1], data=json.dumps({"text": sys.argv[2]}).encode(), method="POST"), timeout=5)' "$port" "$1"
	}
	# added APP: wait until /add added APP, then check its units and
	# that its doctor passes.
	added() {
		if ! wait_text "<b>$1</b> is added" 240; then
			journalctl --no-pager -o cat -u pullgate-add.service | tail -n 60 || true
			pullgate status --add || true
			die "/add did not add $1"
		fi
		grep -q "^instances = .*\"$1\"" /etc/pullgate/listener.toml || err "listener.toml does not list $1"
		[ -f "/etc/pullgate/$1.recipe" ] || err "$1 has no recipe record"
		systemctl is-enabled --quiet "pullgate-run@$1.timer" || err "the units of $1 are not enabled"
		pullgate doctor "$1" >"$out/doctor-$1" 2>&1 || {
			cat "$out/doctor-$1"
			err "pullgate doctor $1 failed after /add"
		}
	}
	rsum="$(cut -d ' ' -f 1 "$rweb/example-org/example-recipe/releases/download/v1.0.0/SHA256SUMS")"
	add_repo="$src/add.git"
	git init -q --bare "$add_repo"
	git -C "$add_repo" symbolic-ref HEAD refs/heads/main
	awork="$(mktemp -d)"
	git -C "$awork" init -q
	git -C "$awork" checkout -q -b main
	printf 'a = 1\n' >"$awork/policy.toml"
	git -C "$awork" add -A
	git -C "$awork" -c user.name=test -c user.email=test@example.com commit -q -m 'the data of the added instances'
	git -C "$awork" push -q "$add_repo" main
	# The second add needs a repo of its own: a repo and folder that
	# another instance uses is taken.
	add_repo2="$src/add2.git"
	git init -q --bare "$add_repo2"
	git -C "$add_repo2" symbolic-ref HEAD refs/heads/main
	git -C "$awork" push -q "$add_repo2" main
	rm -rf "$awork"
	cp -p /etc/pullgate/listener.toml "$out/listener-before-add"
	# The recipe is on the fake release server on 127.0.0.1: only
	# test_server allows that.
	printf '\n[add]\ntest_server = true\n' >>/etc/pullgate/listener.toml
	# 13a. A request file of root. The path unit starts pullgate add; the
	# fake owner taps Apply on the question.
	install -d -m 0700 /etc/pullgate/add
	# First a request that is not root's: it is not used.
	printf 'name = "example-other"\nrecipe = "%s"\nsha256 = "%s"\nrepo = "%s"\n' "$recipe_url" "$rsum" "$add_repo" >"$out/example-other.toml"
	install -o nobody -m 0600 "$out/example-other.toml" /etc/pullgate/add/example-other.toml
	systemctl start pullgate-add.service || err "pullgate-add.service failed on a request that is not root's"
	journalctl --sync || true
	journalctl --no-pager -o cat -u pullgate-add.service | grep -F "example-other.toml" | grep -q -F "is owned by uid" || err "a request that is not root's was not refused"
	if pullgate status --add | grep -q -F "example-other"; then
		err "a request that is not root's was looked at"
	fi
	rm -f /etc/pullgate/add/example-other.toml
	cat >/etc/pullgate/add/example-file.toml.new <<EOF
name = "example-file"
recipe = "$recipe_url"
sha256 = "$rsum"
recipe_instance = "$name"
repo = "$add_repo"
EOF
	chmod 0600 /etc/pullgate/add/example-file.toml.new
	mv /etc/pullgate/add/example-file.toml.new /etc/pullgate/add/example-file.toml
	if ! wait_text "add <b>example-file</b>: example-org/example-recipe v1.0.0 (its setup and apply run as root)" 120; then
		journalctl --no-pager -o cat -u pullgate-add.path -u pullgate-add.service | tail -n 40 || true
		die "no add question reached the fake Telegram"
	fi
	q="$(grep -F "add <b>example-file</b>" "$texts")"
	printf '%s\n' "$q" | grep -q -F "$rsum" || err "the add question does not show the SHA-256"
	printf '%s\n' "$q" | grep -q -F "verify-gh passed" || err "the add question does not show the verifier result"
	[ "$(grep -c -F 'attestation verify' "$out/gh-calls" || true)" -gt "$gh_before" ] || err "the kept gh did not check the recipe of the add"
	printf '%s\n' "$q" | grep -q -F "A local repo: no deploy key." || err "the add question does not say what key it uses"
	if printf '%s\n' "$q" | grep -q -F "asked from the chat"; then
		err "a request of root is shown as from the chat"
	fi
	added example-file
	[ -f /etc/pullgate/add/example-file.toml.done ] || err "the done request was not marked done"
	pullgate status --add | grep -q "example-file" || err "pullgate status --add does not show the add"
	# 13b. The opt-in: /add with fields. Off first: refused with the
	# fixed line, and nothing is asked.
	listener_polls
	systemctl restart pullgate-listen.service || err "the listener did not restart with [add]"
	listener_polls
	fields="$(printf '/add\nname = "example-chat"\nrecipe = "%s"\nsha256 = "%s"\nrecipe_instance = "%s"\nrepo = "%s"' "$recipe_url" "$rsum" "$name" "$add_repo2")"
	say "$fields"
	wait_text "telegram</code> is off" 60 || err "/add with fields was not refused with the opt-in off"
	if [ -e /etc/pullgate/example-chat.toml ]; then
		err "/add with fields added an instance with the opt-in off"
	fi
	# The add wrote listener.toml again, with [add] before other tables:
	# the lines go into [add], not at the end.
	sed -i '/^\[add\]$/a telegram = true' /etc/pullgate/listener.toml
	sed -i '/^\[add\]$/a telegram_allow = [{ repo = "example-org/example-recipe" }]' /etc/pullgate/listener.toml
	grep -q '^telegram = true$' /etc/pullgate/listener.toml || die "the opt-in is not in listener.toml"
	listener_polls
	systemctl restart pullgate-listen.service || err "the listener did not restart with [add] telegram"
	listener_polls
	say "$fields"
	if ! wait_text "add <b>example-chat</b>: example-org/example-recipe v1.0.0" 120; then
		journalctl --no-pager -o cat -u pullgate-add.service -u pullgate-listen.service | tail -n 40 || true
		die "no add question for /add with fields reached the fake Telegram"
	fi
	grep -F "add <b>example-chat</b>" "$texts" | grep -q -F "⚠ asked from the chat" || err "the question of /add with fields has no chat line"
	added example-chat
	# 13c. replace = true: an instance with its own apply script moves to
	# the recipe. First the instance, set up by hand, with one applied
	# commit.
	# hand_applied SHA: wait until example-hand has applied SHA.
	hand_applied() {
		i=0
		until pullgate status example-hand | grep -q "^applied: *$1"; do
			systemctl start pullgate-run@example-hand.service || err "pullgate-run@example-hand.service failed"
			i=$((i + 1))
			[ "$i" -lt 60 ] || {
				journalctl --no-pager -o cat -u pullgate-run@example-hand.service -u pullgate-apply@example-hand.service | tail -n 60 || true
				pullgate status example-hand || true
				die "example-hand did not apply $1"
			}
			sleep 2
		done
	}
	add_repo3="$src/add3.git"
	git init -q --bare "$add_repo3"
	git -C "$add_repo3" symbolic-ref HEAD refs/heads/main
	awork="$(mktemp -d)"
	git clone -q "$add_repo" "$awork"
	git -C "$awork" push -q "$add_repo3" main
	cat >"$lib/hand-apply.sh" <<'EOF'
#!/bin/sh
set -eu
printf '%s\n' "$PULLGATE_SHA" >/var/lib/pullgate-loop/hand-applied
EOF
	chmod 0755 "$lib/hand-apply.sh"
	pullgate bootstrap --add --instance example-hand --repo "$add_repo3" --apply "$lib/hand-apply.sh" || die "bootstrap --add of example-hand failed"
	hand1="$(git -C "$awork" rev-parse HEAD)"
	hand_applied "$hand1"
	[ "$(cat /var/lib/pullgate-loop/hand-applied)" = "$hand1" ] || err "the script of example-hand did not run"
	cp -p /etc/pullgate/example-hand.toml "$out/example-hand.toml"
	cat >/etc/pullgate/add/example-hand.toml.new <<EOF
name = "example-hand"
recipe = "$recipe_url"
sha256 = "$rsum"
recipe_instance = "$name"
repo = "$add_repo3"
replace = true
EOF
	chmod 0600 /etc/pullgate/add/example-hand.toml.new
	mv /etc/pullgate/add/example-hand.toml.new /etc/pullgate/add/example-hand.toml
	if ! wait_text "<b>example-hand</b> is replaced" 300; then
		journalctl --no-pager -o cat -u pullgate-add.path -u pullgate-add.service | tail -n 60 || true
		pullgate status --add || true
		die "/add did not replace example-hand"
	fi
	q="$(grep -F "replace <b>example-hand</b>: example-org/example-recipe v1.0.0 (its setup and apply run as root)" "$texts")" || err "the question of the replace is not there"
	printf '%s\n' "$q" | grep -q -F "$lib/hand-apply.sh" || err "the question of the replace does not show the old apply"
	grep -q "^ *apply = .*/example-org/example-recipe/1.0.0/apply.sh" /etc/pullgate/example-hand.toml || err "example-hand does not run the apply of the recipe"
	[ -f /etc/pullgate/example-hand.recipe ] || err "example-hand has no recipe record"
	cat /etc/pullgate/example-hand.toml.bak-* | cmp - "$out/example-hand.toml" || err "the copy of the old config is not the old config"
	grep -q '^PULLGATE_INSTANCE=example-hand$' /var/lib/pullgate-loop/setup-env || err "the setup of the recipe did not run for example-hand"
	[ -f /etc/pullgate/add/example-hand.toml.done ] || err "the request of the replace was not marked done"
	pullgate status example-hand | grep -q "^applied: *$hand1" || err "the replace lost what example-hand had applied"
	pullgate doctor example-hand >"$out/doctor-hand" 2>&1 || {
		cat "$out/doctor-hand"
		err "pullgate doctor example-hand failed after the replace"
	}
	# The next commit goes through the recipe, and not the old script.
	printf 'b = 2\n' >"$awork/policy.toml"
	git -C "$awork" -c user.name=test -c user.email=test@example.com commit -q -a -m 'a commit after the replace'
	git -C "$awork" push -q "$add_repo3" HEAD:main
	hand2="$(git -C "$awork" rev-parse HEAD)"
	hand_applied "$hand2"
	[ "$(cat /var/lib/pullgate-loop/applied-sha.example-hand)" = "$hand2" ] || err "the apply of the recipe did not run for example-hand"
	[ "$(cat /var/lib/pullgate-loop/hand-applied)" = "$hand1" ] || err "the old script ran after the replace"
	rm -rf "$awork"
	journalctl --sync || true
	if journalctl --no-pager -o cat -u pullgate-add.service | grep -E 'level=ERROR'; then
		err "pullgate-add.service logged an error (above)"
	fi
	listener_read_all "after /add"
	if [ -f /usr/bin/gh.full-loop ]; then
		mv -f /usr/bin/gh.full-loop /usr/bin/gh
	fi
fi

if [ -n "$installed" ] && [ -z "$update_to" ]; then
	step "14. Another channel: skipped, it needs the binary under test"
else
	step "14. Another channel than Telegram, from the host config alone"
	room=/var/lib/pullgate-listener/room
	who=@owner:chat.example.com
	key="room-key-made-by-the-test"
	# room_question TEXT SECONDS: the number of the open question with TEXT.
	room_question() {
		i=0
		while [ "$i" -lt "$2" ]; do
			for post in "$room"/posts/*.txt; do
				if grep -q -x 'choices: apply skip' "$post" 2>/dev/null && grep -q -F -- "$1" "$post"; then
					basename "$post" .txt
					return 0
				fi
			done
			i=$((i + 1))
			sleep 1
		done
		return 1
	}
	# room_says KEY FROM NUMBER CHOICE: one line of a person; it waits
	# until the channel took it.
	room_says() {
		printf '%s|%s|%s|%s\n' "$1" "$2" "$3" "$4" >"$room/say.new"
		chmod 0644 "$room/say.new"
		mv "$room/say.new" "$room/say"
		i=0
		while [ -e "$room/say" ] && [ "$i" -lt 30 ]; do
			i=$((i + 1))
			sleep 1
		done
		[ ! -e "$room/say" ] || err "the room did not take the choice of $2"
	}
	systemctl stop pullgate-listen.service
	install -m 0755 -o root -g root "$here/fakeroom.py" "$lib/channel-room"
	cat >>/etc/pullgate/plugins.toml <<EOF

[[plugin]]
id = "example.chat/channel-room"
type = "channel"
path = "$lib/channel-room"
version = "1.0.0"
sha256 = "$(sha256sum "$lib/channel-room" | cut -d ' ' -f 1)"
user = "pullgate"
EOF
	chmod 0644 /etc/pullgate/plugins.toml
	printf '%s\n' "$key" >/etc/pullgate/bot-token
	# The same instances; the owner is a person of the room now.
	instances="$(python3 -I -c 'import json, tomllib
print(json.dumps(tomllib.load(open("/etc/pullgate/listener.toml", "rb"))["instances"]))')" || die "listener.toml cannot be read"
	cat >/etc/pullgate/listener.toml <<EOF
instances = $instances

[[channel]]
name = "room"
plugin = "example.chat/channel-room"
[channel.settings]
folder = "$room"

[[approver]]
name = "owner"
channel = "room"
id = "$who"
update = true

[updates]
check = false
EOF
	since="$(date '+%Y-%m-%d %H:%M:%S')"
	before="$(grep -c -x sendMessage "$tglog" || true)"
	systemctl start pullgate-listen.service || err "pullgate-listen.service did not start with another channel"
	sha4="$(commit 'a = 4' 'a commit through another channel')"
	run_until_tip "$sha4"
	n="$(room_question "$sha4" 60)" || {
		journalctl --no-pager -o cat -u "pullgate-run@$name.service" -u pullgate-listen.service --since "$since" || true
		die "the question did not reach the room"
	}
	# The channel's process, as in first-run.sh for channel-telegram.
	journalctl --sync || true
	journalctl --no-pager -o cat -u pullgate-listen.service --since "$since" | grep -q -E 'msg="the channel passed its checks".* plugin=example.chat/channel-room user=pullgate' ||
		err "pullgate-listen.service did not run channel-room through pullgate channel-exec"
	pid="$(systemctl show -p MainPID --value pullgate-listen.service)"
	[ "$(stat -c %U "/proc/$pid")" = pullgate ] || err "channel-room does not run as the user pullgate"
	chmod 0644 "/etc/pullgate/$name.toml"
	for f in "/etc/pullgate/$name.toml" /etc/pullgate/listener.toml "/var/lib/pullgate/$name/state.json"; do
		if nsenter -t "$pid" -m -S "$(id -u pullgate)" -G "$(id -g pullgate)" -- cat "$f" >/dev/null 2>&1; then
			err "channel-room can read $f"
		fi
	done
	chmod 0600 "/etc/pullgate/$name.toml"
	room_says "$key" @stranger:chat.example.com "$n" apply
	room_says "another key" "$who" "$n" apply
	# The room logs each refused choice after it looked at it.
	i=0
	until [ "$(journalctl --no-pager -o cat -u pullgate-listen.service --since "$since" | grep -c -x 'refused a choice')" = 2 ]; do
		i=$((i + 1))
		[ "$i" -lt 30 ] || {
			err "the room did not refuse both choices"
			break
		}
		sleep 1
	done
	[ -z "$(ls -A "$spool/inbox")" ] || err "the room passed on a choice that it must refuse"
	[ "$(applied_sha)" != "$sha4" ] || err "a refused choice was applied"
	room_says "$key" "$who" "$n" apply
	i=0
	while [ "$i" -lt 60 ] && [ "$(applied_sha)" != "$sha4" ]; do
		i=$((i + 1))
		sleep 1
	done
	[ "$(applied_sha)" = "$sha4" ] || {
		journalctl --no-pager -o cat -u "pullgate-apply@$name.service" -u pullgate-listen.service --since "$since" || true
		die "the choice in the room did not apply $sha4"
	}
	[ "$(cat "$out/policy.toml")" = "a = 4" ] || err "the policy of $sha4 is not there"
	i=0
	until grep -q -r -F "Applied <code>$(printf %.12s "$sha4")" "$room/posts"; do
		i=$((i + 1))
		[ "$i" -lt 30 ] || {
			err "the report did not reach the room"
			break
		}
		sleep 1
	done
	[ "$(grep -c -x sendMessage "$tglog" || true)" = "$before" ] || err "the fake Telegram got a message after the change to another channel"
	# As the README says: listener accept (it needs a terminal), then
	# doctor finds no problem. The secret of the room is not the token
	# that bootstrap recorded.
	python3 -I -c 'import os, pty, sys
def say(fd):
    data = os.read(fd, 4096)
    if b"Type yes" in data:
        os.write(fd, b"yes\n")
    return data
sys.exit(os.waitstatus_to_exitcode(pty.spawn(["/usr/local/bin/pullgate", "listener", "accept"], say)))' >"$out/accept-room" 2>&1 </dev/null || {
		cat "$out/accept-room"
		err "pullgate listener accept failed for another channel"
	}
	pullgate doctor "$name" >"$out/doctor-room" 2>&1 || {
		cat "$out/doctor-room"
		err "pullgate doctor found a problem after the change to another channel"
	}
	for l in "channel room: plugin example.chat/channel-room, " "secret of the channel room: /etc/pullgate/bot-token"; do
		grep -q "^ok *$l" "$out/doctor-room" || {
			cat "$out/doctor-room"
			err "pullgate doctor has no ok line: $l"
		}
	done
	if grep -q -F "$key" "$out/doctor-room"; then
		err "pullgate doctor printed the key of the room"
	fi
	# Another file than the catalog pins: root asks nothing and applies
	# nothing, also not the choice on a question from before, and the
	# channel does not start again.
	sha5="$(commit 'a = 5' 'a commit before the plugin is changed')"
	run_until_tip "$sha5"
	n="$(room_question "$sha5" 60)" || die "the question for $sha5 did not reach the room"
	cp -p "$lib/channel-room" "$out/channel-room.good"
	printf '# changed\n' >>"$lib/channel-room"
	room_says "$key" "$who" "$n" apply
	i=0
	while [ -n "$(ls -A "$spool/inbox")" ] && [ "$i" -lt 30 ]; do
		i=$((i + 1))
		sleep 1
	done
	[ -z "$(ls -A "$spool/inbox")" ] || err "the choice of a refused channel stays in the inbox"
	[ "$(systemctl is-active "pullgate-apply@$name.path")" = active ] || err "the choice of a refused channel stopped pullgate-apply@$name.path"
	if systemctl start "pullgate-run@$name.service" 2>/dev/null; then
		err "pullgate run went on with a changed channel plugin"
	fi
	journalctl --sync || true
	journalctl --no-pager -o cat -u "pullgate-run@$name.service" --since "$since" | grep -q 'SHA-256' || err "pullgate run did not name the changed plugin"
	[ "$(applied_sha)" = "$sha4" ] || err "$sha5 was applied with a changed channel plugin"
	since2="$(date '+%Y-%m-%d %H:%M:%S')"
	systemctl restart pullgate-listen.service || true
	i=0
	until journalctl --no-pager -o cat -u pullgate-listen.service --since "$since2" | grep -q 'SHA-256'; do
		i=$((i + 1))
		[ "$i" -lt 30 ] || {
			err "pullgate channel-exec did not refuse the changed plugin"
			break
		}
		sleep 1
	done
	systemctl stop pullgate-listen.service
	# The good plugin again: the old choice never counts, and the commit
	# is asked again.
	cp -p "$out/channel-room.good" "$lib/channel-room"
	systemctl reset-failed pullgate-listen.service "pullgate-run@$name.service" "pullgate-apply@$name.service" 2>/dev/null || true
	systemctl start pullgate-listen.service || err "pullgate-listen.service did not start with the good plugin again"
	systemctl start "pullgate-run@$name.service" || err "pullgate run failed with the good plugin again"
	n2="$(room_question "$sha5" 60)" || die "the commit was not asked again after the plugin was good again"
	[ "$n2" != "$n" ] || err "the old question is still open in the room"
	[ "$(applied_sha)" = "$sha4" ] || err "$sha5 was applied with no new choice"
	room_says "$key" "$who" "$n2" apply
	i=0
	while [ "$i" -lt 60 ] && [ "$(applied_sha)" != "$sha5" ]; do
		i=$((i + 1))
		sleep 1
	done
	[ "$(applied_sha)" = "$sha5" ] || err "the choice in the room did not apply $sha5 after the plugin was good again"
	systemctl stop pullgate-listen.service
fi

if [ "$fail" -ne 0 ]; then
	exit 1
fi
echo
echo "ok: the README install and a full loop work under the units of contrib/systemd/"
