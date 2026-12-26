#!/bin/sh
# Installs vela on the NAS as a systemd service that starts at boot, and
# starts it. deploy.sh copies this script and the unit to the NAS.
#
#   sudo sh /volume1/apps/vela/deploy/install.sh
#
# It can be run again any time, for example after a DSM update, or after a
# new unit was deployed: it restarts vela. If something is missing, or a vela
# started by hand is running, it stops before it changes anything.
#
# Environment, for the test; the unit has the default paths in it:
#   NAS_DIR    install directory (default /volume1/apps/vela)
#   NAS_UNITS  directory of the systemd units
#              (default /usr/local/lib/systemd/system)
#   NAS_PROC   the proc file system (default /proc)
#   NAS_WAIT   seconds to wait for the API (default 60)
set -eu

dir="${NAS_DIR:-/volume1/apps/vela}"
units="${NAS_UNITS:-/usr/local/lib/systemd/system}"
proc="${NAS_PROC:-/proc}"
wait="${NAS_WAIT:-60}"
service=pkg-vela.service
config="$dir/config.yaml"
here="$(dirname "$0")"

die() {
	echo "install: $*" >&2
	exit 1
}

# put installs a file under its final name only once it is complete, readable
# by everyone and writable by root only.
put() {
	cp "$1" "$2.new"
	chown root:root "$2.new"
	chmod 644 "$2.new"
	mv -f "$2.new" "$2"
}

# health_url prints the address of the health check, from the ListenAddr of
# config.yaml: a host and a port, where the host may be empty.
health_url() {
	addr="$(sed -n 's/^ListenAddr:[[:space:]]*//p' "$config" | sed "s/[[:space:]]#.*//; s/[\"'[:space:]]//g" | head -n 1)"
	addr="${addr:-:8090}"
	host="${addr%:*}"
	case "$host" in
	"" | 0.0.0.0 | "[::]") host=127.0.0.1 ;;
	esac
	echo "http://$host:${addr##*:}/api/v1/health"
}

[ "$(id -u)" = 0 ] || die "run it with sudo: sudo sh $0"
for file in "$here/$service" "$here/pkg-vela-qbittorrent.conf"; do
	[ -f "$file" ] || die "$file is missing; run scripts/deploy.sh on the development machine first"
done
[ -x "$dir/vela" ] || die "$dir/vela is missing; run scripts/deploy.sh on the development machine first"
[ -f "$config" ] || die "$config is missing; create it as in section 10 of deploy/synology/README.md"
id vela >/dev/null 2>&1 || die "there is no vela user; see section 3 of deploy/synology/README.md"

# A vela outside the service holds the database and the ports.
main_pid="$(systemctl show -p MainPID "$service" 2>/dev/null | sed -n 's/^MainPID=//p')"
for comm in "$proc"/[0-9]*/comm; do
	name="$(cat "$comm" 2>/dev/null)" || continue # it has just exited
	pid="${comm%/comm}"
	pid="${pid##*/}"
	case "$name" in
	vela | vela-dev)
		[ "$pid" = "$main_pid" ] || die "$name is running outside the service (PID $pid); stop it with: sudo kill -INT $pid"
		;;
	esac
done

echo "==> installing $units/$service"
mkdir -p "$units"
put "$here/$service" "$units/$service"
if [ -f "$units/pkg-vela-qbt.service" ]; then
	echo "==> it starts after pkg-vela-qbt.service"
	mkdir -p "$units/$service.d"
	put "$here/pkg-vela-qbittorrent.conf" "$units/$service.d/qbittorrent.conf"
else
	# Without qBittorrent, requiring it would keep vela from starting.
	rm -f "$units/$service.d/qbittorrent.conf"
fi

echo "==> starting"
systemctl daemon-reload
systemctl enable "$service"
systemctl restart "$service"

url="$(health_url)"
echo "==> waiting for $url"
waited=0
until health="$(curl -fsS -m 2 "$url" 2>/dev/null)" && systemctl is-active "$service" >/dev/null; do
	if [ "$waited" -ge "$wait" ]; then
		echo "install: vela does not answer after $wait seconds. systemd goes on trying to start it." >&2
		echo "install: to stop that: sudo systemctl stop pkg-vela" >&2
		systemctl status "$service" >&2 || true
		echo "install: the reason is above, in sudo journalctl -u pkg-vela -n 50, or at the end of the log file" >&2
		exit 1
	fi
	sleep 1
	waited=$((waited + 1))
done
echo "$health"
echo "==> done: vela runs, and starts at boot"
