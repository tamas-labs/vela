#!/usr/bin/env bash
# Builds the NAS binaries, copies them to the NAS over SSH, and switches the
# vela service there to the new version. If that does not start, the old
# version goes back, with its database. The files for the deploy/ directory of
# the NAS are copied too: the scripts that run there, the systemd unit and the
# example configuration. So is qbittorrent-nox, at the version pinned in
# qbt-version.sh, if the NAS does not have that one yet.
#
#   NAS_HOST=nas.local NAS_USER=admin scripts/deploy.sh
#
# Environment:
#   NAS_HOST   host name or address of the NAS (required)
#   NAS_USER   SSH user, an administrator of the NAS (required)
#   NAS_PORT   SSH port (default 22)
#   NAS_DIR    install directory (default /volume1/apps/vela); it must exist
#              and be writable by NAS_USER, see deploy/synology/README.md
#   NAS_UNITS  directory of the systemd units, for the test
#              (default /usr/local/lib/systemd/system)
#
# The switch is update.sh, which runs on the NAS with sudo and asks for the
# password of NAS_USER. Before the service is installed (install.sh), the
# script only replaces the binaries. It never touches config.yaml.
#
# Exit codes: 0 the new version is in place, 1 the old one was kept or put
# back, 2 the rollback failed too, 255 the connection was lost.
#
# It uploads through `ssh ... cat` rather than scp: the scp of current
# OpenSSH needs the SFTP service, which DSM keeps off by default.
set -euo pipefail

: "${NAS_HOST:?set NAS_HOST to the host name or address of the NAS}"
: "${NAS_USER:?set NAS_USER to an SSH user of the NAS}"
NAS_PORT="${NAS_PORT:-22}"
NAS_DIR="${NAS_DIR:-/volume1/apps/vela}"
NAS_UNITS="${NAS_UNITS:-/usr/local/lib/systemd/system}"

BINARIES=(vela vela-dev)
# Copied to $NAS_DIR/deploy under their own names.
FILES=(
	scripts/nas-check.sh
	deploy/synology/config.example.yaml
	deploy/synology/common.sh
	deploy/synology/install.sh
	deploy/synology/install-qbt.sh
	deploy/synology/update.sh
	deploy/synology/pkg-vela.service
	deploy/synology/pkg-vela-qbittorrent.conf
	deploy/synology/pkg-vela-qbt.service
)

cd "$(dirname "$0")/.."
# shellcheck source=scripts/qbt-version.sh
. scripts/qbt-version.sh

echo "==> building"
make build-arm64

# One SSH connection for every step, so a password is asked for once.
control_dir="$(mktemp -d)"
ssh_opts=(-p "$NAS_PORT" -o ControlMaster=auto -o "ControlPath=$control_dir/%C" -o ControlPersist=60)
target="$NAS_USER@$NAS_HOST"
cleanup() {
	ssh "${ssh_opts[@]}" -O exit "$target" 2>/dev/null || true
	rm -rf "$control_dir"
}
trap cleanup EXIT

# quote prints its argument in single quotes, safe for any POSIX shell.
quote() {
	printf "'%s'" "${1//\'/\'\\\'\'}"
}

# remote runs a command on the NAS. SSH hands it to the login shell as one
# string, so every argument is quoted. TTY=1 gives it a terminal, which sudo
# needs to ask for the password; its stdin is then the terminal too.
remote() {
	local cmd="" arg
	for arg in "$@"; do
		cmd+="$(quote "$arg") "
	done
	# shellcheck disable=SC2029 # expanded here on purpose: cmd is already quoted for the remote shell
	ssh "${ssh_opts[@]}" ${TTY:+-t} "$target" "$cmd"
}

echo "==> checking $NAS_DIR on $NAS_HOST"
if ! remote test -d "$NAS_DIR" -a -w "$NAS_DIR"; then
	echo "deploy: $NAS_DIR does not exist on $NAS_HOST or $NAS_USER cannot write it; see deploy/synology/README.md" >&2
	exit 1
fi

# qBittorrent first: if it cannot be downloaded or does not run on the NAS,
# nothing has changed yet.
qbt_note=
# shellcheck disable=SC2016 # $1 is for the remote sh
qbt_there="$(remote sh -c '[ ! -f "$1" ] || sha256sum <"$1"' sh "$NAS_DIR/qbittorrent-nox")"
if [ "${qbt_there%% *}" = "$QBT_SHA256_ARM64" ]; then
	echo "==> qbittorrent-nox $QBT_VERSION is already there"
else
	qbt_file="dist/qbittorrent-nox-$QBT_RELEASE-arm64"
	qbt_ok() { echo "$QBT_SHA256_ARM64  $1" | sha256sum --check --status 2>/dev/null; }
	if ! qbt_ok "$qbt_file"; then
		echo "==> downloading qbittorrent-nox $QBT_VERSION"
		curl -fSL --proto '=https' --retry 3 -o "$qbt_file.part" \
			"https://github.com/userdocs/qbittorrent-nox-static/releases/download/$QBT_RELEASE/aarch64-qbittorrent-nox"
		if ! qbt_ok "$qbt_file.part"; then
			rm -f "$qbt_file.part"
			echo "deploy: the checksum of the downloaded qbittorrent-nox is not the one in scripts/qbt-version.sh; nothing was changed on $NAS_HOST" >&2
			exit 1
		fi
		mv -f "$qbt_file.part" "$qbt_file"
	fi
	echo "==> uploading qbittorrent-nox"
	# shellcheck disable=SC2016 # $1 is for the remote sh
	remote sh -c 'cat > "$1.new" && chmod 755 "$1.new"' sh "$NAS_DIR/qbittorrent-nox" <"$qbt_file"
	# shellcheck disable=SC2016 # the script runs in the remote sh
	if ! remote sh -c '
		"$1.new" --version && mv -f "$1.new" "$1" && exit
		rm -f "$1.new"
		exit 1
	' sh "$NAS_DIR/qbittorrent-nox"; then
		echo "deploy: the new qbittorrent-nox does not run on $NAS_HOST; nothing was changed there" >&2
		exit 1
	fi
	if remote test -e "$NAS_UNITS/pkg-vela-qbt.service"; then
		qbt_note="==> qBittorrent runs the old version until: sudo systemctl restart pkg-vela-qbt (it restarts vela too)"
	fi
fi

for bin in "${BINARIES[@]}"; do
	echo "==> uploading $bin"
	# shellcheck disable=SC2016 # $1 is for the remote sh
	remote sh -c 'cat > "$1"' sh "$NAS_DIR/$bin.new" <"dist/$bin-linux-arm64"
done

echo "==> trying the new binary"
# shellcheck disable=SC2016 # the script runs in the remote sh
if ! remote sh -c '
	cd "$1" || exit
	chmod 755 vela.new vela-dev.new
	echo "architecture: $(uname -m)"
	./vela.new --version && exit
	rm -f vela.new vela-dev.new
	exit 1
' sh "$NAS_DIR"; then
	echo "deploy: the new vela does not run on $NAS_HOST; the one there was not touched" >&2
	exit 1
fi

echo "==> copying the files of deploy/"
remote mkdir -p "$NAS_DIR/deploy"
remote chmod 755 "$NAS_DIR/deploy"
for file in "${FILES[@]}"; do
	# shellcheck disable=SC2016 # $1 is for the remote sh
	remote sh -c 'cat > "$1.new" && chmod 644 "$1.new" && mv -f "$1.new" "$1"' sh "$NAS_DIR/deploy/${file##*/}" <"$file"
done

# The service counts only if it runs the vela of this directory.
if remote grep -qsF "ExecStart=$NAS_DIR/vela " "$NAS_UNITS/pkg-vela.service"; then
	echo "==> switching the service, with sudo on the NAS"
	code=0
	TTY=1 remote sudo env NAS_DIR="$NAS_DIR" sh "$NAS_DIR/deploy/update.sh" || code=$?
	if [ "$code" = 255 ]; then
		echo "deploy: the connection was lost. An update that had started goes on; see its result on the NAS:" >&2
		echo "deploy: sudo cat $NAS_DIR/deploy/update.log" >&2
		exit "$code"
	elif [ "$code" != 0 ]; then
		echo "deploy: vela was not updated (exit code $code), see above" >&2
		exit "$code"
	fi
	# Only now: a newer vela-dev could migrate the database of the old vela.
	remote mv -f "$NAS_DIR/vela-dev.new" "$NAS_DIR/vela-dev"
else
	# A vela started by hand keeps its old binary until it is restarted.
	for bin in "${BINARIES[@]}"; do
		remote mv -f "$NAS_DIR/$bin.new" "$NAS_DIR/$bin"
	done
	echo "==> the service is not installed, so nothing was restarted; to install it, on the NAS:"
	echo "    sudo sh $NAS_DIR/deploy/install.sh"
fi

echo "==> done: ${BINARIES[*]} and deploy/ in $NAS_HOST:$NAS_DIR"
[ -z "$qbt_note" ] || echo "$qbt_note"
