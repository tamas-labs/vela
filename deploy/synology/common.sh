# Shared by install.sh, install-qbt.sh and update.sh, which read it from their
# own directory. deploy.sh copies them all to the NAS.
#
# Environment, for the tests; the unit has the default paths in it:
#   NAS_DIR    install directory (default /volume1/apps/vela)
#   NAS_UNITS  directory of the systemd units
#              (default /usr/local/lib/systemd/system)
#   NAS_PROC   the proc file system (default /proc)
# shellcheck shell=sh disable=SC2034 # the scripts use the variables

dir="${NAS_DIR:-/volume1/apps/vela}"
units="${NAS_UNITS:-/usr/local/lib/systemd/system}"
proc="${NAS_PROC:-/proc}"
service=pkg-vela.service
config="$dir/config.yaml"

die() {
	echo "$(basename "$0" .sh): $*" >&2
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

# config_value prints a top-level value of config.yaml, or the default if it
# is not set: the key, then the default.
config_value() {
	value="$(sed -n "s/^$1:[[:space:]]*//p" "$config" | sed "s/[[:space:]]#.*//; s/^#.*//; s/[[:space:]]*\$//; s/^[\"']//; s/[\"']\$//" | head -n 1)"
	echo "${value:-$2}"
}

# health_url prints the address of the health check, from the ListenAddr of
# config.yaml: a host and a port, where the host may be empty.
health_url() {
	addr="$(config_value ListenAddr :8090)"
	host="${addr%:*}"
	case "$host" in
	"" | 0.0.0.0 | "[::]") host=127.0.0.1 ;;
	esac
	echo "http://$host:${addr##*:}/api/v1/health"
}

# wait_for_health waits until the service runs and its API answers, and
# prints the answer: the seconds to wait, then the version that must answer,
# or nothing for any version.
wait_for_health() {
	url="$(health_url)"
	echo "==> waiting for $url"
	waited=0
	while :; do
		if health="$(curl -fsS -m 2 "$url" 2>/dev/null)" && systemctl is-active "$service" >/dev/null; then
			case "$health" in
			*"\"version\":\"$2\""*) break ;;
			esac
			[ -n "$2" ] || break
		fi
		[ "$waited" -lt "$1" ] || return 1
		sleep 1
		waited=$((waited + 1))
	done
	echo "$health"
}

# refuse_outside_vela stops the script if a vela runs outside the service: it
# holds the database and the ports.
refuse_outside_vela() {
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
}
