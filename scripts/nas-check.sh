#!/bin/sh
# Checks on the NAS that everything vela needs is in place: the system, the
# vela user, the permissions and the ports. deploy.sh copies it there.
#
#   sudo sh /volume1/apps/vela/deploy/nas-check.sh
#
# Every line starts with ok, warn or FAIL; with a FAIL the exit code is 1. It
# changes nothing: the files it creates to try writing are removed at once.
# Runs in any POSIX shell, with the commands DSM has.
#
# Environment:
#   NAS_DIR        install directory (default /volume1/apps/vela)
#   NAS_DOWNLOADS  download root (default /volume1/downloads)
#   NAS_UNITS      directory of the systemd units
#                  (default /usr/local/lib/systemd/system)
#   NAS_ETC        directory of passwd and group (default /etc), for the test
set -u

dir="${NAS_DIR:-/volume1/apps/vela}"
downloads="${NAS_DOWNLOADS:-/volume1/downloads}"
units="${NAS_UNITS:-/usr/local/lib/systemd/system}"
etc="${NAS_ETC:-/etc}"
user=vela
api_port=8090
peer_port=51413
qbt_port=8081
failures=0

ok() { echo "ok    $*"; }
warn() { echo "warn  $*"; }
fail() {
	echo "FAIL  $*"
	failures=$((failures + 1))
}

if [ "$(id -u)" != 0 ]; then
	echo "nas-check: run it with sudo: sudo sh $0" >&2
	exit 2
fi

# as_user runs a shell script as the vela user: the script, then its arguments.
as_user() {
	script=$1
	shift
	sudo -u "$user" sh -c "$script" sh "$@"
}

# writable checks that vela can create and remove a file in a directory.
writable() {
	if [ ! -d "$1" ]; then
		fail "$1 is missing"
		return
	fi
	# shellcheck disable=SC2016 # expanded by the shell of the vela user
	if as_user 'f="$(mktemp "$1/.vela-check-XXXXXX")" && rm "$f"' "$1" 2>/dev/null; then
		ok "$user can write $1"
	else
		fail "$user cannot write $1"
	fi
}

# protected checks that vela can neither write a path nor, as its owner, give
# itself the right to.
protected() {
	# shellcheck disable=SC2016 # expanded by the shell of the vela user
	if [ "$(stat -c %U "$1")" = "$user" ]; then
		fail "$1 belongs to $user; chown it to your administrator"
	elif as_user 'test -w "$1"' "$1"; then
		fail "$user can write $1"
	else
		ok "$user cannot write $1"
	fi
}

# others_in_group prints the users of a group other than vela: its members,
# and the users whose primary group it is.
others_in_group() {
	awk -F: -v group="$1" -v user="$user" '
		NR == FNR {
			if ($1 == group) {
				gid = $3
				n = split($4, members, ",")
				for (i = 1; i <= n; i++) if (members[i] != user) print members[i]
			}
			next
		}
		gid != "" && $4 == gid && $1 != user { print $1 }
	' "$etc/group" "$etc/passwd" | sort -u | tr '\n' ' '
}

# secret checks that vela can read a file and no other user can, except its
# owner: the file may hold passwords.
secret() {
	mode="$(stat -c %a "$1")"
	group="$(stat -c %G "$1")"
	# shellcheck disable=SC2016 # expanded by the shell of the vela user
	if as_user 'test -r "$1"' "$1"; then
		ok "$user can read $1"
	else
		fail "$user cannot read $1; its group must be $user, its mode 640"
	fi
	case "$mode" in
	*0) ;;
	*)
		fail "every user can read or write $1 (mode $mode); chmod 640 it"
		return
		;;
	esac
	others="$(others_in_group "$group")"
	if [ -n "$others" ]; then
		fail "the group $group of $1 has other users too: $others"
	else
		ok "no other user can read $1"
	fi
}

# port checks that a port is free, or held by vela or qBittorrent: tcp or
# udp, then the port.
port() {
	holders="$(printf '%s\n' "$sockets" | awk -v proto="$1" -v port="$2" '
		index($1, proto) == 1 && $4 ~ (":" port "$") {
			name = "an unknown program"
			for (i = 5; i <= NF; i++) if ($i ~ /^[0-9]+\//) { name = $i; sub(/^[0-9]+\//, "", name) }
			print name
		}' | sort -u)"
	if [ -z "$holders" ]; then
		ok "port $2/$1 is free"
		return
	fi
	# netstat cuts long names, so qbittorrent-nox may end early.
	foreign="$(printf '%s\n' "$holders" | grep -v -E '^(vela|qbittorrent.*)$' | tr '\n' ' ')"
	if [ -n "$foreign" ]; then
		fail "port $2/$1 is held by $foreign"
	else
		ok "port $2/$1 is held by $(printf '%s\n' "$holders" | tr '\n' ' ')"
	fi
}

echo "== system"
arch="$(uname -m)"
if [ "$arch" = aarch64 ]; then ok "architecture $arch"; else fail "architecture $arch, want aarch64"; fi
dsm="$(sed -n 's/^productversion="\(.*\)"$/\1/p' "$etc.defaults/VERSION" 2>/dev/null)"
if [ -n "$dsm" ]; then ok "DSM $dsm"; else warn "DSM version not found"; fi
systemd="$(systemctl --version 2>/dev/null | head -n 1)"
if [ -n "$systemd" ]; then ok "$systemd"; else warn "systemd version not found"; fi
watches="$(cat /proc/sys/fs/inotify/max_user_watches 2>/dev/null)"
if [ -n "$watches" ]; then
	ok "the watch folder can watch at most $watches folders (inotify)"
else
	warn "inotify limit not found"
fi

echo "== user"
if ! id "$user" >/dev/null 2>&1; then
	fail "no $user user; the other checks need it, see deploy/synology/README.md"
	exit 1
fi
ok "the $user user exists"
case " $(id -Gn "$user") " in
*" administrators "*) fail "$user is in the administrators group" ;;
*) ok "$user is not an administrator" ;;
esac

echo "== permissions"
writable "$downloads"
writable "$dir/data"
writable "$dir/logs"
for path in "$dir" "$dir/vela" "$dir/deploy" "$dir/config.yaml"; do
	if [ -e "$path" ]; then protected "$path"; else fail "$path is missing"; fi
done
for path in "$dir/vela.prev" "$dir/vela-dev" "$dir/qbittorrent-nox" "$dir"/deploy/* \
	"$units/pkg-vela.service" "$units/pkg-vela-qbt.service"; do
	if [ -e "$path" ]; then protected "$path"; fi
done
if [ -e "$dir/config.yaml" ]; then secret "$dir/config.yaml"; fi

echo "== ports"
if sockets="$(netstat -tulpn 2>/dev/null)"; then
	port tcp "$api_port"
	port tcp "$peer_port"
	port udp "$peer_port"
	port tcp "$qbt_port"
	if printf '%s\n' "$sockets" | awk -v port="$qbt_port" '
		index($1, "tcp") == 1 && $4 ~ (":" port "$") && $4 != "127.0.0.1:" port { found = 1 }
		END { exit !found }'; then
		fail "port $qbt_port/tcp is open to the network; the WebUI of qBittorrent must listen on 127.0.0.1 only"
	fi
else
	warn "netstat does not work, the ports are not checked"
fi

if [ "$failures" -gt 0 ]; then
	echo "nas-check: $failures failed"
	exit 1
fi
echo "nas-check: all good"
