#!/usr/bin/env bash
# Builds the NAS binaries and copies them to the NAS over SSH, with the files
# for its deploy/ directory: nas-check.sh, the example configuration, and
# install.sh with the systemd unit.
#
#   NAS_HOST=nas.local NAS_USER=admin scripts/deploy.sh
#
# Environment:
#   NAS_HOST  host name or address of the NAS (required)
#   NAS_USER  SSH user, an administrator of the NAS (required)
#   NAS_PORT  SSH port (default 22)
#   NAS_DIR   install directory (default /volume1/apps/vela); it must exist
#             and be writable by NAS_USER, see deploy/synology/README.md
#
# The binaries are uploaded under a temporary name and then renamed, so a
# running vela keeps its old binary until it restarts, and the script can be
# run again any time. It uploads through `ssh ... cat` rather than scp: the
# scp of current OpenSSH needs the SFTP service, which DSM keeps off by
# default.
set -euo pipefail

: "${NAS_HOST:?set NAS_HOST to the host name or address of the NAS}"
: "${NAS_USER:?set NAS_USER to an SSH user of the NAS}"
NAS_PORT="${NAS_PORT:-22}"
NAS_DIR="${NAS_DIR:-/volume1/apps/vela}"

BINARIES=(vela vela-dev)
# Copied to $NAS_DIR/deploy under their own names.
FILES=(
	scripts/nas-check.sh
	config.example.yaml
	deploy/synology/install.sh
	deploy/synology/pkg-vela.service
	deploy/synology/pkg-vela-qbittorrent.conf
)

cd "$(dirname "$0")/.."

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
# string, so every argument is quoted.
remote() {
	local cmd="" arg
	for arg in "$@"; do
		cmd+="$(quote "$arg") "
	done
	# shellcheck disable=SC2029 # expanded here on purpose: cmd is already quoted for the remote shell
	ssh "${ssh_opts[@]}" "$target" "$cmd"
}

echo "==> checking $NAS_DIR on $NAS_HOST"
if ! remote test -d "$NAS_DIR" -a -w "$NAS_DIR"; then
	echo "deploy: $NAS_DIR does not exist on $NAS_HOST or $NAS_USER cannot write it; see deploy/synology/README.md" >&2
	exit 1
fi

for bin in "${BINARIES[@]}"; do
	echo "==> uploading $bin"
	# shellcheck disable=SC2016 # $1 is for the remote sh
	remote sh -c 'cat > "$1"' sh "$NAS_DIR/$bin.new" <"dist/$bin-linux-arm64"
done

echo "==> installing"
# shellcheck disable=SC2016 # the script runs in the remote sh
remote sh -c '
	set -e
	cd "$1"
	shift
	for bin in "$@"; do
		chmod 755 "$bin.new"
		mv -f "$bin.new" "$bin"
	done
	echo "architecture: $(uname -m)"
	./vela --version
' sh "$NAS_DIR" "${BINARIES[@]}"

echo "==> copying the files of deploy/"
remote mkdir -p "$NAS_DIR/deploy"
remote chmod 755 "$NAS_DIR/deploy"
for file in "${FILES[@]}"; do
	# shellcheck disable=SC2016 # $1 is for the remote sh
	remote sh -c 'cat > "$1.new" && chmod 644 "$1.new" && mv -f "$1.new" "$1"' sh "$NAS_DIR/deploy/${file##*/}" <"$file"
done

echo "==> done: ${BINARIES[*]} and deploy/ in $NAS_HOST:$NAS_DIR"
