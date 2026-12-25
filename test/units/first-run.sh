#!/bin/sh
# A fresh install with the units of contrib/systemd/, and the first run.
#
# It runs `pullgate run` under the real pullgate-run@.service and the
# channel (`pullgate channel-exec`) under the real
# pullgate-listen.service, with no
# drop-in. Then it checks the owners and modes of DESIGN.md section 4, and
# that the listener read the outbox and sent the question. So a unit
# setting that breaks a run fails here (issue #19). At the end it enables
# the units as the README says, and checks that each is enabled (#20).
#
# It changes the system: it installs /usr/local/bin/pullgate, adds users,
# and writes to /etc and /var. Run it only as root, on a machine you throw
# away, such as a CI runner.
#
# Usage: sudo sh test/units/first-run.sh PATH-TO-PULLGATE-BINARY
set -eu

if [ "$(id -u)" -ne 0 ]; then
	echo "first-run.sh: run it as root, on a machine you throw away" >&2
	exit 1
fi
if [ $# -ne 1 ] || [ ! -f "$1" ]; then
	echo "usage: first-run.sh PATH-TO-PULLGATE-BINARY" >&2
	exit 64
fi

here="$(cd "$(dirname "$0")" && pwd)"
top="$(cd "$here/../.." && pwd)"
name=config-repo
port=18443
fail=0

err() {
	echo "FAIL: $*" >&2
	fail=1
}

# The channel plugin is the pullgate binary, and a plugin must be in
# folders that only root can write (DESIGN.md section 27). Some CI
# runners have /usr/local/bin with mode 0777; a host must not.
for d in /usr/local/bin /usr/local /usr; do
	chown root:root "$d"
	chmod go-w "$d"
done
# The binary, the users and the directories, as in the README.
install -m 0755 -o root -g root "$1" /usr/local/bin/pullgate
id pullgate >/dev/null 2>&1 || useradd --system --no-create-home --user-group --shell /usr/sbin/nologin pullgate
id pullgate-check >/dev/null 2>&1 || useradd --system --no-create-home --user-group --shell /usr/sbin/nologin pullgate-check
install -d -m 0755 -o root -g root /etc/pullgate /var/spool/pullgate
install -d -m 0711 -o root -g root /var/lib/pullgate
install -m 0644 -o root -g root "$top"/contrib/systemd/* /etc/systemd/system/

# A local repo with one commit, owned by root.
src=/srv/pullgate-units-test
rm -rf "$src"
install -d -m 0755 -o root -g root "$src"
git init -q --bare "$src/$name.git"
git -C "$src/$name.git" symbolic-ref HEAD refs/heads/main
work="$(mktemp -d)"
printf 'a = 1\n' >"$work/policy.toml"
git -C "$work" init -q
git -C "$work" checkout -q -b main
git -C "$work" add policy.toml
git -C "$work" -c user.name=test -c user.email=test@example.com commit -q -m "first commit"
git -C "$work" push -q "$src/$name.git" main
rm -rf "$work"

cat >"/etc/pullgate/$name.toml" <<EOF
mode = "ask"
host = "example-host"

[repo]
url = "$src/$name.git"
branch = "main"

[commands]
apply = ["/usr/bin/true"]
check_user = "pullgate-check"

[watch]
paths = ["policy.toml"]

[listener]
user = "pullgate"
EOF
chown root:root "/etc/pullgate/$name.toml"
chmod 0600 "/etc/pullgate/$name.toml"

# listener.toml, in the old form (DESIGN.md section 30): root reads who
# may approve from it, so a run needs it before it asks.
cat >/etc/pullgate/listener.toml <<EOF
owner_id = 4242
chat_id = 4242
instances = ["$name"]
api_url = "http://127.0.0.1:$port"
EOF
chown root:pullgate /etc/pullgate/listener.toml
chmod 0640 /etc/pullgate/listener.toml

# The first run, under the real unit. A oneshot unit: start waits for it.
systemctl daemon-reload
if ! systemctl start "pullgate-run@$name.service"; then
	err "the first run failed under pullgate-run@.service"
fi
# The machine is fresh, so the unit's journal holds only this run.
journalctl --sync || true
runlog="$(journalctl --no-pager -o cat -u "pullgate-run@$name.service" || true)"
echo "$runlog"
if echo "$runlog" | grep -q -E 'level=(ERROR|WARN)'; then
	err "the first run logged an error or a warning"
fi
# No listener runs yet, so no receipt comes: the run says "sent", never
# "asked" (DESIGN.md section 8).
if ! echo "$runlog" | grep -q 'msg="sent: '; then
	err "the first run did not log 'sent': it did not write the question"
fi
if echo "$runlog" | grep -q 'msg=asked '; then
	err "the first run logged 'asked' with no listener running"
fi

# The owners and modes of DESIGN.md section 4.
want() {
	got="$(stat -c '%U %G %a' "$1" 2>/dev/null || echo missing)"
	if [ "$got" != "$2" ]; then
		err "$1: got '$got', want '$2'"
	fi
}
spool="/var/spool/pullgate/$name"
want /var/lib/pullgate "root root 711"
want "/var/lib/pullgate/$name" "root root 711"
want "/var/lib/pullgate/$name/repo.git" "root root 700"
want "/var/lib/pullgate/$name/state.json" "root root 600"
want /var/spool/pullgate "root root 755"
want "$spool" "root root 755"
want "$spool/outbox" "root pullgate 770"
want "$spool/inbox" "pullgate pullgate 700"
want "$spool/check" "pullgate pullgate 700"
want "$spool/receipts" "pullgate pullgate 700"
n=0
for f in "$spool"/outbox/*.json; do
	[ -e "$f" ] || continue
	n=$((n + 1))
	want "$f" "root pullgate 640"
done
if [ "$n" -ne 1 ]; then
	err "the outbox holds $n messages after the first run, want 1 (the question)"
fi

# The listener, under the real unit, against a fake Telegram on 127.0.0.1.
printf '123:units-test-token-made-by-the-script\n' >/etc/pullgate/bot-token
chown root:root /etc/pullgate/bot-token
chmod 0600 /etc/pullgate/bot-token
tglog="$(mktemp)"
python3 -I "$here/faketg.py" "$port" "$tglog" &
tgpid=$!
trap 'kill "$tgpid" 2>/dev/null || true' EXIT
# Wait until the fake Telegram takes connections.
i=0
until python3 -I -c 'import socket, sys; socket.create_connection(("127.0.0.1", int(sys.argv[1])), 1)' "$port" 2>/dev/null; do
	i=$((i + 1))
	if [ "$i" -ge 20 ]; then
		echo "FAIL: the fake Telegram did not start on 127.0.0.1:$port" >&2
		exit 1
	fi
	sleep 0.5
done
# A folder of another channel in the spool, before the channel starts:
# the channel must not see it (DESIGN.md section 30).
install -d -m 0755 -o root -g root /var/spool/pullgate/other-channel
printf 'secret of another channel\n' >/var/spool/pullgate/other-channel/inbox-file
chmod 0644 /var/spool/pullgate/other-channel/inbox-file
if ! systemctl start pullgate-listen.service; then
	err "the listener did not start under pullgate-listen.service"
fi

# The listener sends the question, then removes the file from the outbox.
i=0
while [ "$i" -lt 30 ]; do
	if grep -qx sendMessage "$tglog" && [ -z "$(ls -A "$spool/outbox")" ]; then
		break
	fi
	i=$((i + 1))
	sleep 1
done
journalctl --sync || true
journalctl --no-pager -o cat -u pullgate-listen.service || true
if ! grep -qx sendMessage "$tglog"; then
	err "the listener sent no message"
fi
if [ -n "$(ls -A "$spool/outbox")" ]; then
	err "the listener did not remove the message from the outbox"
fi
if journalctl --no-pager -o cat -u pullgate-listen.service | grep -q -E 'level=(ERROR|WARN)'; then
	err "the listener logged an error or a warning"
fi
if ! systemctl is-active --quiet pullgate-listen.service; then
	err "the listener is not running"
fi
journalctl --no-pager -o cat -u pullgate-listen.service | grep -q 'msg="the channel passed its checks"' ||
	err "pullgate channel-exec did not log its checks of the channel"

# The channel's process (DESIGN.md section 30): channel-exec dropped to
# the user pullgate with no other groups, no new privileges and no
# capabilities, and in its own mount namespace the channel cannot read
# root's config (also an instance config of mode 0644), root's state, or
# another channel's folder of the spool; / is read-only; its own spool
# folders are there.
pid="$(systemctl show -p MainPID --value pullgate-listen.service)"
puid="$(id -u pullgate)"
pgid="$(id -g pullgate)"
st="/proc/$pid/status"
grep -Eq "^Uid:[[:space:]]+${puid}[[:space:]]+${puid}[[:space:]]+${puid}[[:space:]]+$puid\$" "$st" || err "the channel does not run as the user pullgate: $(grep ^Uid: "$st")"
grep -Eq "^Gid:[[:space:]]+${pgid}[[:space:]]+${pgid}[[:space:]]+${pgid}[[:space:]]+$pgid\$" "$st" || err "the channel does not run as the group pullgate: $(grep ^Gid: "$st")"
grep -Eq "^Groups:[[:space:]]*(${pgid}[[:space:]]*)?\$" "$st" || err "the channel has other groups: $(grep ^Groups: "$st")"
grep -Eq '^NoNewPrivs:[[:space:]]+1$' "$st" || err "the channel can get new privileges"
grep -Eq '^CapBnd:[[:space:]]+0+$' "$st" || err "the channel has a capability in its bounding set: $(grep ^CapBnd: "$st")"
grep -Eq '^CapEff:[[:space:]]+0+$' "$st" || err "the channel has an effective capability"
[ "$(readlink "/proc/$pid/ns/mnt")" != "$(readlink /proc/1/ns/mnt)" ] || err "the channel runs in the mount namespace of the host"
chmod 0644 "/etc/pullgate/$name.toml"
as_channel() { nsenter -t "$pid" -m -S "$puid" -G "$pgid" -- "$@"; }
for f in "/etc/pullgate/$name.toml" /etc/pullgate/listener.toml "/var/lib/pullgate/$name/state.json" /var/spool/pullgate/other-channel/inbox-file; do
	if as_channel cat "$f" >/dev/null 2>&1; then
		err "the channel can read $f"
	fi
done
for d in /etc/pullgate /var/lib/pullgate; do
	[ -z "$(nsenter -t "$pid" -m -- ls -A "$d")" ] || err "the channel's namespace shows the files of $d"
done
[ "$(nsenter -t "$pid" -m -- ls -A /var/spool/pullgate | sort | tr '\n' ' ')" = "_add _reboot _update $name " ] ||
	err "the channel's spool is not only its own folders: $(nsenter -t "$pid" -m -- ls -A /var/spool/pullgate | tr '\n' ' ')"
as_channel ls "/var/spool/pullgate/$name/inbox" >/dev/null || err "the channel cannot read its own inbox"
# Read-only, also for root in that namespace: / and the hidden folders.
for f in /var/lib/pullgate-channel-test /var/spool/pullgate/new-file /etc/pullgate/new-file; do
	if nsenter -t "$pid" -m -- touch "$f" 2>/dev/null; then
		err "the channel's namespace can write $f"
	fi
done
chmod 0600 "/etc/pullgate/$name.toml"
rm -rf /var/spool/pullgate/other-channel

# The listener wrote a receipt: the next run takes it and logs "asked".
if ! systemctl start "pullgate-run@$name.service"; then
	err "the second run failed under pullgate-run@.service"
fi
journalctl --sync || true
if ! journalctl --no-pager -o cat -u "pullgate-run@$name.service" | grep -q 'msg=asked '; then
	err "the second run did not log 'asked' after the receipt of the listener"
fi
if [ -n "$(ls -A "$spool/receipts")" ]; then
	err "the second run did not take the receipt"
fi
systemctl stop pullgate-listen.service

# A state folder that is reached through a symlink could be another name
# of a hidden folder: channel-exec refuses it, and the channel does not
# run (DESIGN.md section 30).
saved_listener="$(mktemp)"
cp -p /etc/pullgate/listener.toml "$saved_listener"
install -d -m 0700 -o pullgate -g pullgate /var/lib/pullgate-listener/sub
ln -s /var/lib/pullgate-listener /var/lib/pullgate-listener-link
printf 'state_file = "/var/lib/pullgate-listener-link/sub/state.json"\n' >>/etc/pullgate/listener.toml
since="$(date '+%Y-%m-%d %H:%M:%S')"
systemctl start pullgate-listen.service || true
sleep 3
journalctl --sync || true
journalctl --no-pager -o cat -u pullgate-listen.service --since "$since" | grep -q 'is reached through a symlink' ||
	err "channel-exec did not refuse a state folder reached through a symlink"
journalctl --no-pager -o cat -u pullgate-listen.service --since "$since" | grep -q 'the channel passed its checks' &&
	journalctl --no-pager -o cat -u pullgate-listen.service --since "$since" | grep -q 'msg=listening' &&
	err "the channel ran with a state folder reached through a symlink"
systemctl stop pullgate-listen.service
cp -p "$saved_listener" /etc/pullgate/listener.toml
rm -f "$saved_listener" /var/lib/pullgate-listener-link
rmdir /var/lib/pullgate-listener/sub

# A host updated from 0.1.0 with its workaround for issue #20, as the
# README says ("Update from 0.1.0"): the old unit (no [Install]) and
# add-wants, then the new unit, daemon-reload and reenable.
sed '/^\[Install\]/,$d' "$top/contrib/systemd/pullgate-listen.service" >/etc/systemd/system/pullgate-listen.service
systemctl daemon-reload
systemctl add-wants multi-user.target pullgate-listen.service || err "systemctl add-wants failed"
install -m 0644 -o root -g root "$top/contrib/systemd/pullgate-listen.service" /etc/systemd/system/
systemctl daemon-reload
systemctl reenable pullgate-listen.service || err "systemctl reenable pullgate-listen.service failed"
if [ ! -L /etc/systemd/system/multi-user.target.wants/pullgate-listen.service ]; then
	err "after reenable, multi-user.target does not want pullgate-listen.service"
fi
state="$(systemctl is-enabled pullgate-listen.service 2>/dev/null || true)"
if [ "$state" != enabled ]; then
	err "after reenable, systemctl is-enabled says '$state', want 'enabled'"
fi
systemctl disable pullgate-listen.service || err "systemctl disable pullgate-listen.service failed"

# Enable the units as the README says (no --now here). Each must then be
# "enabled", not "static": a unit with no [Install] section does not start
# after a reboot (issue #20).
for u in pullgate-listen.service "pullgate-apply@$name.path" "pullgate-run@$name.timer" "pullgate-check@$name.path" pullgate-update.timer pullgate-update.path; do
	systemctl enable "$u" || err "systemctl enable $u failed"
	state="$(systemctl is-enabled "$u" 2>/dev/null || true)"
	if [ "$state" != enabled ]; then
		err "$u: systemctl is-enabled says '$state' after enable, want 'enabled'"
	fi
done

sh "$here/check-sandbox.sh" || err "check-sandbox.sh failed"

if [ "$fail" -ne 0 ]; then
	exit 1
fi
echo "ok: the first run and the listener work under the units of contrib/systemd/"
