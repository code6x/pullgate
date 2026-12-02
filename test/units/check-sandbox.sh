#!/bin/sh
# PROBE (temporary): can systemd-run start a transient unit from inside
# pullgate-run@.service? Run as root on a throw-away machine.
set -eu
[ "$(id -u)" -eq 0 ] || { echo "run as root" >&2; exit 1; }
id pullgate-check >/dev/null 2>&1 || useradd --system --no-create-home --user-group --shell /usr/sbin/nologin pullgate-check
install -d -m 0711 /var/lib/pullgate /var/lib/pullgate/probe /var/lib/pullgate/probe/trees
install -d -m 0755 /var/lib/pullgate/probe/trees/t
echo hello >/var/lib/pullgate/probe/trees/t/file
chmod 0644 /var/lib/pullgate/probe/trees/t/file
install -d -m 0755 /etc/pullgate
echo secret >/etc/pullgate/probe.toml
chmod 0644 /etc/pullgate/probe.toml
cat >/usr/local/bin/pg-probe.sh <<'EOS'
#!/bin/sh
echo "probe: start"
systemd-run --version | head -1
run() {
	systemd-run --wait --pipe --quiet --collect \
		-p User=pullgate-check -p Group=pullgate-check \
		-p NoNewPrivileges=yes -p ProtectSystem=strict -p ProtectHome=yes -p PrivateTmp=yes -p PrivateDevices=yes \
		-p ProtectProc=invisible -p ProcSubset=pid -p PrivateIPC=yes -p PrivateNetwork=yes -p IPAddressDeny=any \
		-p RestrictAddressFamilies=AF_UNIX -p CapabilityBoundingSet= -p MemoryMax=64M -p TasksMax=16 -p RuntimeMaxSec=60 \
		-p KillMode=control-group -p SystemCallFilter=@system-service -p "SystemCallFilter=~@resources @mount" \
		-p BindReadOnlyPaths=/var/lib/pullgate/probe/trees/t:/run/pullgate-check/new \
		-p InaccessiblePaths=/etc/pullgate -p InaccessiblePaths=/var/lib/pullgate \
		-p WorkingDirectory=/run/pullgate-check/new --setenv=PULLGATE_TREE=/run/pullgate-check/new \
		/bin/sh -c 'exec "$0" "$@" 2>&1' "$@"
}
out="$(run /bin/sh -c 'id; env | sort; pwd; cat file; cat /etc/pullgate/probe.toml && echo LEAK-etc; ls /var/lib/pullgate && echo LEAK-var; echo x >file && echo LEAK-write; echo to-stderr >&2; exit 0' 2>&1)"; echo "probe: rc0=$? out=[$out]"
out="$(run /bin/sh -c 'exec 3<>/dev/tcp/127.0.0.1/22 2>&1 && echo LEAK-net; python3 -c "import socket; socket.create_connection((\"1.1.1.1\",53),2)" && echo LEAK-net2; for i in $(seq 1 40); do sleep 5 & done; echo forked; wait' 2>&1)"; echo "probe: rcnet=$? out=[$out]"
run /bin/sh -c 'exit 3'; echo "probe: rc3=$?"
run /bin/sh -c 'kill -KILL $$'; echo "probe: rckill=$?"
systemd-run --wait --pipe --quiet --collect -p User=no-such-user-x /bin/true 2>/tmp/err; echo "probe: rcbad=$? err=$(cat /tmp/err)"
systemd-run --wait --pipe --collect -p User=pullgate-check /bin/sh -c 'exit 5' 2>/tmp/err2; echo "probe: rc5-noquiet=$? err=$(cat /tmp/err2)"
systemd-run --wait --pipe --quiet --collect -p NoSuchProp=1 /bin/true 2>/tmp/err3; echo "probe: rcprop=$? err=$(cat /tmp/err3)"
echo "probe: end"
EOS
chmod 0755 /usr/local/bin/pg-probe.sh
install -d /etc/systemd/system/pullgate-run@probe.service.d
printf '[Service]\nExecStart=\nExecStart=/usr/local/bin/pg-probe.sh\n' >/etc/systemd/system/pullgate-run@probe.service.d/probe.conf
systemctl daemon-reload
systemctl start pullgate-run@probe.service || echo "PROBE: unit failed"
journalctl --sync || true
journalctl --no-pager -o cat -u pullgate-run@probe.service
