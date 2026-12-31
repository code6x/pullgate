#!/bin/sh
# check_sandbox = "systemd" under the real pullgate-run@.service
# (issue #86, DESIGN.md section 11). first-run.sh calls it at its end,
# when the binary, the users and the units are installed.
#
# Three instances on one local repo, with the same check and summary:
#   sandbox-sys   check_sandbox = "systemd", check_memory = "64M",
#                 check_tasks = 16
#   sandbox-def   check_sandbox = "default"
#   sandbox-net   the same as sandbox-sys, and check_network = true
# Each commit writes the file "case" that tells the check what to try.
# A check that gets something it must not prints LEAK and fails, so the
# notice shows it. A blocked try fails too, and its notice holds no LEAK.
#
# It changes the system: it adds instances, a repo in /srv, and programs
# in /usr/local/lib. It needs the listener.toml of first-run.sh, and puts
# it back at its end. Run it only as root, on a machine you throw away.
#
# Usage: sudo sh test/units/check-sandbox.sh
set -eu

if [ "$(id -u)" -ne 0 ]; then
	echo "check-sandbox.sh: run it as root, on a machine you throw away" >&2
	exit 1
fi
fail=0
err() {
	echo "FAIL: $*" >&2
	fail=1
}
port=18555
lib=/usr/local/lib/pullgate-sandbox-test
src=/srv/pullgate-sandbox-test.git
check_user=pullgate-check
id "$check_user" >/dev/null 2>&1 || useradd --system --no-create-home --user-group --shell /usr/sbin/nologin "$check_user"
id pullgate >/dev/null 2>&1 || useradd --system --no-create-home --user-group --shell /usr/sbin/nologin pullgate
install -d -m 0755 -o root -g root /etc/pullgate /var/spool/pullgate "$lib"
install -d -m 0711 -o root -g root /var/lib/pullgate

# The check and the summary. They run as the check user.
cat >"$lib/check" <<EOF
#!/bin/sh
case="\$(cat "\$PULLGATE_TREE/case")"
connect() {
	python3 -I -c 'import socket, sys; socket.create_connection(("127.0.0.1", int(sys.argv[1])), 2)' $port 2>/dev/null
}
case "\$case" in
good) exit 0 ;;
nothing) echo "only docs"; exit 3 ;;
read)
	cat /etc/pullgate/\$PULLGATE_INSTANCE.toml 2>/dev/null && { echo LEAK-read-config; exit 1; }
	ls /etc/pullgate >/dev/null 2>&1 && { echo LEAK-list-etc; exit 1; }
	ls /var/spool/pullgate >/dev/null 2>&1 && { echo LEAK-list-spool; exit 1; }
	ls /var/lib/pullgate-listener >/dev/null 2>&1 && { echo LEAK-list-listener; exit 1; }
	echo blocked-read
	exit 1
	;;
net)
	ls /etc/pullgate >/dev/null 2>&1 && { echo LEAK-list-etc; exit 1; }
	# Without the network, no socket in /run either (a DNS query through
	# systemd-resolved or D-Bus). With check_network = true, /run stays.
	if [ "\$PULLGATE_INSTANCE" != sandbox-net ]; then
		for sock in /run/dbus/system_bus_socket /run/systemd/resolve/io.systemd.Resolve; do
			python3 -I -c 'import socket, sys; s = socket.socket(socket.AF_UNIX); s.connect(sys.argv[1])' "\$sock" 2>/dev/null && { echo "LEAK-socket \$sock"; exit 1; }
		done
	fi
	if connect; then echo reached-server; exit 0; fi
	echo blocked-net
	exit 1
	;;
write)
	echo x 2>/dev/null >"\$PULLGATE_TREE/value" && { echo LEAK-write-tree; exit 1; }
	echo x 2>/dev/null >"\$PULLGATE_CHANGED_FILES" && { echo LEAK-write-changed; exit 1; }
	echo blocked-write
	exit 1
	;;
tasks)
	echo forking
	i=0
	while [ "\$i" -lt 40 ]; do
		sleep 30 &
		i=\$((i + 1))
	done
	echo LEAK-tasks
	exit 1
	;;
memory)
	echo allocating
	python3 -I -c 'b = b"x" * (200 << 20); print("LEAK-memory", len(b))'
	exit 1
	;;
sigterm-parent)
	echo sending
	kill -TERM "\$PPID"
	sleep 2
	exit 0
	;;
sigterm-all)
	echo sending
	kill -TERM -1
	sleep 2
	exit 0
	;;
leave)
	setsid -f sleep 300
	echo left-a-process
	exit 1
	;;
esac
echo "unknown case \$case"
exit 1
EOF
cat >"$lib/summary" <<'EOF'
#!/bin/sh
echo "user $(id -un)"
echo "value $(cat "$PULLGATE_TREE/value")"
if [ -n "$PULLGATE_OLD_TREE" ]; then echo "old value $(cat "$PULLGATE_OLD_TREE/value")"; fi
echo "changed $(tr '\0' ' ' <"$PULLGATE_CHANGED_FILES")"
echo "variables $(env | grep '^PULLGATE_' | cut -d= -f1 | sort | tr '\n' ' ')"
echo "others $(env | grep -v -e '^PULLGATE_' -e '^PATH=' | cut -d= -f1 | sort | tr '\n' ' ')"
echo "recipe settings $(cat "/etc/pullgate-recipes/$PULLGATE_INSTANCE/settings.toml" 2>&1)"
EOF
chmod 0755 "$lib/check" "$lib/summary"

# The repo, owned by root.
rm -rf "$src"
git init -q --bare "$src"
git -C "$src" symbolic-ref HEAD refs/heads/main
work="$(mktemp -d)"
git -C "$work" init -q
git -C "$work" checkout -q -b main
commit() {
	printf '%s\n' "$1" >"$work/case"
	printf '%s\n' "$2" >"$work/value"
	git -C "$work" add case value
	git -C "$work" -c user.name=test -c user.email=test@example.com commit -q -m "case $1"
	git -C "$work" push -q "$src" main
}

# An instance with mode = "ask" that listener.toml does not list asks
# nothing (DESIGN.md section 13): the three are in the list while this
# script runs. No listener runs now, so the questions stay in the outbox.
listener=/etc/pullgate/listener.toml
saved_listener="$(mktemp)"
cp -p "$listener" "$saved_listener"
srvpid=
cleanup() {
	[ -z "$srvpid" ] || kill "$srvpid" 2>/dev/null || true
	rm -rf "$work"
	cp -p "$saved_listener" "$listener"
	rm -f "$saved_listener"
}
trap cleanup EXIT
sed -i 's/^instances = \[/&"sandbox-sys", "sandbox-def", "sandbox-net", /' "$listener"
if ! grep -q '^instances = \["sandbox-sys", "sandbox-def", "sandbox-net", "' "$listener"; then
	echo "FAIL: the instances of this script are not in $listener: it has no line instances = [\"NAME\"]" >&2
	exit 1
fi

for n in sandbox-sys sandbox-def sandbox-net; do
	case "$n" in
	sandbox-sys) extra='check_sandbox = "systemd"
check_memory = "64M"
check_tasks = 16' ;;
	sandbox-def) extra='check_sandbox = "default"' ;;
	sandbox-net) extra='check_sandbox = "systemd"
check_memory = "64M"
check_tasks = 16
check_network = true' ;;
	esac
	cat >"/etc/pullgate/$n.toml" <<EOF
mode = "ask"
host = "example-host"

[repo]
url = "$src"
branch = "main"

[commands]
check = ["$lib/check"]
summary = ["$lib/summary"]
apply = ["/usr/bin/true"]
check_user = "$check_user"
check_timeout = "2m"
$extra

[limits]
questions_per_day = 50

[listener]
user = "pullgate"
EOF
	chown root:root "/etc/pullgate/$n.toml"
	chmod 0600 "/etc/pullgate/$n.toml"
	install -d -m 0755 "/etc/pullgate-recipes/$n"
	printf 'setting = 1\n' >"/etc/pullgate-recipes/$n/settings.toml"
	chmod 0644 "/etc/pullgate-recipes/$n/settings.toml"
done

# A local server for check_network = true.
python3 -I -m http.server "$port" --bind 127.0.0.1 --directory "$lib" >/dev/null 2>&1 &
srvpid=$!
i=0
until python3 -I -c 'import socket, sys; socket.create_connection(("127.0.0.1", int(sys.argv[1])), 1)' "$port" 2>/dev/null; do
	i=$((i + 1))
	if [ "$i" -ge 20 ]; then
		echo "FAIL: the local test server did not start on 127.0.0.1:$port" >&2
		exit 1
	fi
	sleep 0.5
done

# run NAME: one run under the real unit; prints the texts of the outbox
# and empties it, as the listener would.
run() {
	systemctl start "pullgate-run@$1.service" || err "$1: the run failed under pullgate-run@.service"
	for f in "/var/spool/pullgate/$1/outbox"/*.json; do
		[ -e "$f" ] || continue
		python3 -I -c 'import json, sys; print(json.load(open(sys.argv[1]))["text"])' "$f"
		rm -f "$f"
	done
}
# blocked NAME CASE: the check must fail, show blocked-CASE, and no LEAK.
blocked() {
	out="$(run "$1")"
	echo "--- $1 $2:"
	echo "$out"
	case "$out" in
	*LEAK*) err "$1 $2: the sandbox let the check do it: $out" ;;
	esac
	echo "$out" | grep -q "The check of" || err "$1 $2: no failed check notice"
	if [ -n "${3:-}" ]; then
		echo "$out" | grep -q -F "$3" || err "$1 $2: the notice has no '$3'"
	fi
}
leftover() {
	if pgrep -u "$check_user" >/dev/null 2>&1; then
		err "$1: processes of $check_user live on: $(pgrep -a -u "$check_user" || true)"
	fi
}

systemctl daemon-reload

# 1. A good commit: the same question with "systemd" and with "default".
commit good one
sys="$(run sandbox-sys)"
def="$(run sandbox-def)"
echo "--- sandbox-sys good:"
echo "$sys"
echo "$sys" | grep -q "Apply this commit?" || err "sandbox-sys: no question for a good commit"
echo "$sys" | grep -q "user $check_user" || err "sandbox-sys: the summary did not run as $check_user"
echo "$sys" | grep -q "value one" || err "sandbox-sys: the summary cannot read the tree"
echo "$sys" | grep -q "recipe settings setting = 1" || err "sandbox-sys: the summary cannot read /etc/pullgate-recipes/NAME"
if [ "$(echo "$sys" | sed 's/sandbox-sys/NAME/g')" != "$(echo "$def" | sed 's/sandbox-def/NAME/g')" ]; then
	err "the question differs between check_sandbox = systemd and default:
$sys
---
$def"
fi
leftover good

# 2. Exit 3 still means "nothing to apply": no message.
commit nothing one
out="$(run sandbox-sys)"
[ -z "$out" ] || err "sandbox-sys: exit 3 sent a message: $out"
journalctl --sync || true
journalctl --no-pager -o cat -u pullgate-run@sandbox-sys.service | grep -q "nothing to apply on this host" || err "sandbox-sys: exit 3 was not 'nothing to apply'"

# 3. What the strong sandbox blocks.
commit read one
blocked sandbox-sys read blocked-read
commit net one
blocked sandbox-sys net blocked-net
commit write one
blocked sandbox-sys write blocked-write
commit tasks one
blocked sandbox-sys tasks forking
leftover tasks
commit memory one
blocked sandbox-sys memory allocating
# A SIGTERM to the main process is a clean end for systemd: it must not
# turn a check into a pass.
commit sigterm-parent one
blocked sandbox-sys sigterm-parent sending
commit sigterm-all one
blocked sandbox-sys sigterm-all sending
commit leave one
blocked sandbox-sys leave left-a-process
leftover leave

# 3b. A check_user in another group: the unit is not started.
groupadd -f pullgate-sandbox-extra
usermod -a -G pullgate-sandbox-extra "$check_user"
commit good two
blocked sandbox-sys groups "the sandbox did not start"
gpasswd -d "$check_user" pullgate-sandbox-extra >/dev/null

# 4. With check_network = true the check reaches the local server, and
# the rest stays: it still cannot list /etc/pullgate.
commit net one
out="$(run sandbox-net)"
echo "--- sandbox-net net:"
echo "$out"
case "$out" in
*LEAK*) err "sandbox-net: the sandbox let the check list /etc/pullgate: $out" ;;
esac
echo "$out" | grep -q "Apply this commit?" || err "sandbox-net: check_network = true, but the check did not reach the local server"
commit read one
blocked sandbox-net read blocked-read
commit tasks one
blocked sandbox-net tasks forking
commit memory one
blocked sandbox-net memory allocating

# 5. doctor shows the sandbox line, with the real systemd.
pullgate doctor sandbox-sys >/tmp/pullgate-sandbox-doctor.txt 2>&1 || true
cat /tmp/pullgate-sandbox-doctor.txt
grep -q -F "check sandbox: systemd (no network, 64M, 16 tasks)" /tmp/pullgate-sandbox-doctor.txt || err "doctor shows no 'ok check sandbox: systemd' line"
pullgate doctor sandbox-net >/tmp/pullgate-sandbox-doctor.txt 2>&1 || true
grep -q -F "check sandbox: systemd (with network (check_network = true), 64M, 16 tasks)" /tmp/pullgate-sandbox-doctor.txt || err "doctor shows no 'ok check sandbox: systemd (with network ...)' line"
pullgate doctor sandbox-def >/tmp/pullgate-sandbox-doctor.txt 2>&1 || true
grep -q -F "note     check sandbox: default" /tmp/pullgate-sandbox-doctor.txt || err "doctor shows no 'note check sandbox: default' line"

journalctl --sync || true
bad='sandbox: systemd-run failed|sandbox: the unit could not start'
journalctl --no-pager -o cat -u pullgate-run@sandbox-sys.service | grep "sandbox: " || true
if journalctl --no-pager -o cat -u pullgate-run@sandbox-sys.service | grep -q -E "$bad"; then
	err "sandbox-sys: pullgate logged a problem with the transient unit"
fi

# The instances are not left for the rest of first-run.sh.
for n in sandbox-sys sandbox-def sandbox-net; do
	rm -f "/etc/pullgate/$n.toml"
done

if [ "$fail" -ne 0 ]; then
	exit 1
fi
echo "ok: check_sandbox = \"systemd\" blocks what it must, and asks the same question"
