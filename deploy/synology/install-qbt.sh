#!/bin/sh
# Installs qBittorrent on the NAS as a systemd service that starts at boot,
# starts it, and gives its WebUI a random password. deploy.sh copies this
# script, the unit and the binary to the NAS.
#
#   sudo sh /volume1/apps/vela/deploy/install-qbt.sh
#
# The password goes to the file qbittorrent.password in the install directory,
# readable by its owner only, and is never printed. The script can be run
# again any time: it restarts qBittorrent, and keeps a password that works.
#
# Environment, for the test: those of common.sh, and
#   NAS_WAIT   seconds to wait for the WebUI (default 60)
set -eu

here="$(dirname "$0")"
# shellcheck source=deploy/synology/common.sh
. "$here/common.sh"
wait="${NAS_WAIT:-60}"
qbt=pkg-vela-qbt.service
webui=http://127.0.0.1:8081 # as in the unit
api="$webui/api/v2"
profile="$dir/data/qbittorrent"
password_file="$dir/qbittorrent.password"

[ "$(id -u)" = 0 ] || die "run it with sudo: sudo sh $0"
[ -f "$here/$qbt" ] || die "$here/$qbt is missing; run scripts/deploy.sh on the development machine first"
[ -x "$dir/qbittorrent-nox" ] || die "$dir/qbittorrent-nox is missing; run scripts/deploy.sh on the development machine first"
id vela >/dev/null 2>&1 || die "there is no vela user; see section 3 of deploy/synology/README.md"
[ -d "$dir/data" ] || die "$dir/data is missing; see section 4 of deploy/synology/README.md"

cookies="$(mktemp)"
trap 'rm -f "$cookies"' EXIT

# logs_in checks that a password works, and leaves the session in $cookies. The
# password goes through a pipe: the list of processes shows arguments.
logs_in() {
	: >"$cookies"
	printf %s "$1" | curl -fsS -m 10 -o /dev/null -c "$cookies" \
		--data-urlencode username=admin --data-urlencode password@- "$api/auth/login" 2>/dev/null || return 1
	version="$(curl -fsS -m 10 -b "$cookies" "$api/app/version" 2>/dev/null)"
}

# temporary_password prints the password that qBittorrent makes up at every
# start until it has one of its own.
temporary_password() {
	journalctl -u "$qbt" --since "$started" -o cat --no-pager |
		sed -n 's/.*temporary password is provided for this session: *//p' | tail -n 1
}

# The configuration of the first start. The WebUI must not be reachable from
# the network for a moment either, and no port may be opened on the router.
# Without the countries of the peers it needs no database of them in memory.
# As the vela user: it owns the directory.
# shellcheck disable=SC2016 # expanded by the shell of the vela user
sudo -u vela sh -c '
	set -e
	umask 077
	mkdir -p "$1/qBittorrent/config"
	conf="$1/qBittorrent/config/qBittorrent.conf"
	[ -e "$conf" ] || { cat >"$conf.new" && mv "$conf.new" "$conf"; }
' sh "$profile" <<'EOC'
[Network]
PortForwardingEnabled=false

[Preferences]
Connection\ResolvePeerCountries=false
WebUI\Address=127.0.0.1
EOC

echo "==> installing $units/$qbt"
mkdir -p "$units"
put "$here/$qbt" "$units/$qbt"

echo "==> starting"
started="$(date '+%Y-%m-%d %H:%M:%S')"
systemctl daemon-reload
systemctl enable "$qbt"
systemctl restart "$qbt"

echo "==> waiting for $webui"
waited=0
until curl -s -m 2 -o /dev/null "$webui" && systemctl is-active "$qbt" >/dev/null; do
	if [ "$waited" -ge "$wait" ]; then
		echo "install-qbt: qBittorrent does not answer after $wait seconds. systemd goes on trying to start it." >&2
		echo "install-qbt: to stop that: sudo systemctl stop pkg-vela-qbt" >&2
		systemctl status "$qbt" >&2 || true
		exit 1
	fi
	sleep 1
	waited=$((waited + 1))
done

# Each password is tried once: qBittorrent bans an address after five wrong
# ones.
if [ -f "$password_file" ] && logs_in "$(cat "$password_file")"; then
	echo "==> the password in $password_file works"
else
	temporary=
	for _ in 1 2 3 4 5 6 7 8 9 10; do
		temporary="$(temporary_password)"
		[ -z "$temporary" ] || break
		sleep 1
	done
	[ -n "$temporary" ] || die "qBittorrent has a password that is not in $password_file; to give it a new one, see section 15 of deploy/synology/README.md"
	logs_in "$temporary" || die "the temporary password of qBittorrent does not work; run this script again"
	echo "==> setting a random password"
	password="$(LC_ALL=C tr -dc 'A-Za-z0-9' </dev/urandom | head -c 40)"
	# Saved before it is set, so that it cannot be lost.
	(umask 077 && printf '%s\n' "$password" >"$password_file.new")
	chown "$(stat -c %u "$dir")" "$password_file.new"
	mv -f "$password_file.new" "$password_file"
	printf '{"web_ui_password":"%s"}' "$password" |
		curl -fsS -m 10 -o /dev/null -b "$cookies" --data-urlencode json@- "$api/app/setPreferences" ||
		die "the password cannot be set; run this script again"
	logs_in "$password" || die "the new password does not work; run this script again"
	echo "==> it is in $password_file; do not share it"
fi

echo "==> done: qBittorrent $version runs, and starts at boot"
if [ -f "$units/$service" ] && [ ! -f "$units/$service.d/qbittorrent.conf" ]; then
	echo "==> to make vela start after it, run: sudo sh $here/install.sh"
fi
