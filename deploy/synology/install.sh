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
# Environment, for the test: those of common.sh, and
#   NAS_WAIT   seconds to wait for the API (default 60)
set -eu

here="$(dirname "$0")"
# shellcheck source=deploy/synology/common.sh
. "$here/common.sh"
wait="${NAS_WAIT:-60}"

# put installs a file under its final name only once it is complete, readable
# by everyone and writable by root only.
put() {
	cp "$1" "$2.new"
	chown root:root "$2.new"
	chmod 644 "$2.new"
	mv -f "$2.new" "$2"
}

[ "$(id -u)" = 0 ] || die "run it with sudo: sudo sh $0"
for file in "$here/$service" "$here/pkg-vela-qbittorrent.conf"; do
	[ -f "$file" ] || die "$file is missing; run scripts/deploy.sh on the development machine first"
done
[ -x "$dir/vela" ] || die "$dir/vela is missing; run scripts/deploy.sh on the development machine first"
[ -f "$config" ] || die "$config is missing; create it as in section 10 of deploy/synology/README.md"
id vela >/dev/null 2>&1 || die "there is no vela user; see section 3 of deploy/synology/README.md"

refuse_outside_vela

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

if ! wait_for_health "$wait" ""; then
	echo "install: vela does not answer after $wait seconds. systemd goes on trying to start it." >&2
	echo "install: to stop that: sudo systemctl stop pkg-vela" >&2
	systemctl status "$service" >&2 || true
	echo "install: the reason is above, in sudo journalctl -u pkg-vela -n 50, or at the end of the log file" >&2
	exit 1
fi
echo "==> done: vela runs, and starts at boot"
