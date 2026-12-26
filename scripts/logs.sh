#!/usr/bin/env bash
# Follows the log file of vela on the NAS over SSH, until Ctrl+C.
#
#   NAS_HOST=nas.local NAS_USER=admin scripts/logs.sh [lines]
#
# It first prints the last lines, 50 by default. After a rotation it goes on
# with the new file. The user needs no sudo: the administrators group can read
# logs/, see deploy/synology/README.md.
#
# Environment:
#   NAS_HOST  host name or address of the NAS (required)
#   NAS_USER  SSH user, an administrator of the NAS (required)
#   NAS_PORT  SSH port (default 22)
#   NAS_DIR   install directory (default /volume1/apps/vela); the log is
#             logs/vela.log in it
set -euo pipefail

: "${NAS_HOST:?set NAS_HOST to the host name or address of the NAS}"
: "${NAS_USER:?set NAS_USER to an SSH user of the NAS}"
log="${NAS_DIR:-/volume1/apps/vela}/logs/vela.log"
lines="${1:-50}"
if ! [[ "$lines" =~ ^[0-9]+$ ]]; then
	echo "logs: the number of lines is '$lines', want a number" >&2
	exit 2
fi

opts=(-p "${NAS_PORT:-22}")
# With a terminal, Ctrl+C ends the tail on the NAS too. Not in a pipe: a
# terminal would add a carriage return to every line.
if [ -t 1 ]; then
	opts+=(-t)
fi

# In single quotes for the login shell of the NAS.
quoted="'${log//\'/\'\\\'\'}'"
# shellcheck disable=SC2029 # expanded here on purpose: the path is quoted for the remote shell
exec ssh "${opts[@]}" "$NAS_USER@$NAS_HOST" "tail -n $lines -F $quoted"
