#!/usr/bin/env bash
# Runs the whole API against a running vela, from the development machine:
# health, version, adding a magnet to Teszt/Smoke, waiting for the download,
# pause, resume, files, folders, stats, and removing it with its files.
#
#   VELA_URL=http://nas.local:8090 VELA_API_KEY=... scripts/smoke.sh
#
# Environment:
#   VELA_URL            base URL of the daemon (required)
#   VELA_API_KEY        the API key, as `vela apikey show` prints it (required)
#   VELA_SMOKE_MAGNET   the magnet to add (default: Sintel, the Blender open
#                       movie under CC BY, 129 MB, with a web seed, so it
#                       downloads without peers too)
#   VELA_SMOKE_TIMEOUT  seconds to wait for the download (default 1800)
#   VELA_SMOKE_POLL     seconds between two looks at the download (default 5)
#
# The API key goes to curl in a header file, never on a command line, and is
# never printed. A torrent already in the daemon is left alone: the script
# stops. If a step fails, the script still removes the torrent it added, with
# its files, then exits 1 and names the step. Needs curl and jq.
set -euo pipefail

: "${VELA_URL:?set VELA_URL to the address of the daemon, e.g. http://nas.local:8090}"
: "${VELA_API_KEY:?set VELA_API_KEY to the API key of the daemon (vela apikey show)}"
SINTEL='magnet:?xt=urn:btih:08ada5a7a6183aae1e09d831df6748d566095a10&dn=Sintel&tr=udp%3A%2F%2Ftracker.opentrackr.org%3A1337%2Fannounce&tr=udp%3A%2F%2Fexplodie.org%3A6969&ws=https%3A%2F%2Fwebtorrent.io%2Ftorrents%2F&xs=https%3A%2F%2Fwebtorrent.io%2Ftorrents%2Fsintel.torrent'
MAGNET="${VELA_SMOKE_MAGNET:-$SINTEL}"
TIMEOUT="${VELA_SMOKE_TIMEOUT:-1800}"
POLL="${VELA_SMOKE_POLL:-5}"
PARENT=Teszt
DIR="$PARENT/Smoke"

for tool in curl jq; do
	command -v "$tool" >/dev/null || {
		echo "smoke: $tool is needed" >&2
		exit 1
	}
done

base="${VELA_URL%/}/api/v1"
work="$(mktemp -d)"
step=start
id=""     # the torrent added, until it is removed
status="" # the status of the last response; its body is in $work/body

# The key goes into a file only the user can read; printf is a builtin, so
# the key is on no command line.
umask 077
printf 'X-API-Key: %s\n' "$VELA_API_KEY" >"$work/key"
auth=(-H "@$work/key")

# call sends a request: method, path under /api/v1, then more curl options.
# It sets $status and writes the body to $work/body. It fails only if curl
# gets no answer.
call() {
	local method=$1 path=$2
	shift 2
	rm -f "$work/body"
	status="$(curl -sS --max-time 30 -o "$work/body" -w '%{http_code}' -X "$method" ${auth[@]+"${auth[@]}"} "$@" "$base$path")"
}

# fail stops the script with what went wrong in the current step.
fail() {
	echo "smoke: step '$step' failed: $*" >&2
	if [ -s "$work/body" ]; then
		echo "smoke: the response was: $(head -c 2000 "$work/body")" >&2
	fi
	exit 1
}

# expect sends a request with call and fails unless the status is the first
# argument.
expect() {
	local want=$1
	shift
	call "$@" || fail "$1 $2: no answer from $VELA_URL"
	[ "$status" = "$want" ] || fail "$1 $2: status $status, want $want"
}

# check fails with a message unless jq finds the filter true on the body:
# message, then the options and the filter of jq.
check() {
	local msg=$1
	shift
	jq -e "$@" "$work/body" >/dev/null || fail "$msg"
}

# field prints a field of the body.
field() {
	jq -r "$1" "$work/body"
}

begin() {
	step=$1
	echo "==> $step"
}

cleanup() {
	local code=$?
	if [ -n "$id" ]; then
		echo "==> cleanup: removing $id with its files" >&2
		if ! call DELETE "/torrents/$id?deleteFiles=true" || [ "$status" != 204 ]; then
			echo "smoke: could not remove $id (status ${status:-none}); remove it by hand" >&2
		fi
	fi
	rm -rf "$work"
	exit "$code"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

begin health
saved=("${auth[@]}")
auth=() # /health needs no key
expect 200 GET /health
check "status is not ok" '.status == "ok"'

begin version
expect 401 GET /version
check "no unauthorized error without the key" '.error.code == "unauthorized"'
auth=("${saved[@]}")
expect 200 GET /version
check "no version" '(.version | type) == "string" and (.apiVersion | type) == "string"'
version="$(field .version)"
echo "    vela $version, API $(field .apiVersion)"

begin add
body="$(jq -n --arg m "$MAGNET" --arg p "$DIR" '{magnet: $m, path: $p}')"
call POST /torrents -H 'Content-Type: application/json' --data-binary "$body" || fail "POST /torrents: no answer from $VELA_URL"
if [ "$status" = 409 ]; then
	fail "the torrent is already in the daemon; remove it, or set VELA_SMOKE_MAGNET to another one"
fi
[ "$status" = 201 ] || fail "POST /torrents: status $status, want 201"
check "not a torrent with a 40-digit id" '.id | test("^[0-9a-f]{40}$")'
id="$(field .id)"
# shellcheck disable=SC2016 # $p is a jq variable
check "the path is not $DIR" --arg p "$DIR" '.path == $p'
echo "    added $id to $DIR"

begin "wait for the download"
deadline=$((SECONDS + TIMEOUT))
while :; do
	expect 200 GET "/torrents/$id"
	state="$(field .state)"
	case "$state" in
	seeding) break ;;
	error) fail "the torrent failed: $(field .error)" ;;
	esac
	percent="$(field '.progress * 100 | floor')"
	if [ "$SECONDS" -ge "$deadline" ]; then
		fail "not downloaded in ${TIMEOUT}s: $state, $percent%"
	fi
	echo "    $state $percent%, $(field '.downRate / 1024 | floor') KiB/s, $(field .peers) peers"
	sleep "$POLL"
done
check "seeding, but not every byte is there" '.sizeBytes > 0 and .doneBytes == .sizeBytes'
echo "    downloaded $(field .sizeBytes) bytes"

begin pause
expect 200 POST "/torrents/$id/pause"
check "not paused" '.paused and .state == "paused"'
expect 200 GET "/torrents/$id"
check "not paused when read again" '.paused and .state == "paused"'

begin resume
expect 200 POST "/torrents/$id/resume"
check "still paused" '(.paused | not) and .state != "paused"'

begin files
expect 200 GET "/torrents/$id/files"
check "no files, or one not complete" 'length > 0 and all(.[]; .doneBytes == .sizeBytes)'
echo "    $(field length) files"

begin folders
expect 200 GET "/folders?path=$PARENT"
# shellcheck disable=SC2016 # $p is a jq variable
check "$DIR is not listed under $PARENT" --arg p "$DIR" 'any(.[]; .path == $p)'

begin stats
expect 200 GET /stats
# shellcheck disable=SC2016 # $v is a jq variable
check "the version differs from /version" --arg v "$version" '.version == $v'
check "no torrent counted" '[.torrents[]] | add >= 1'
check "no free space: statfs gave nothing" '(.freeBytes | type) == "number" and (.totalBytes | type) == "number"'
echo "    $(field '.freeBytes / 1073741824 | floor') GiB free of $(field '.totalBytes / 1073741824 | floor') GiB"

begin remove
expect 204 DELETE "/torrents/$id?deleteFiles=true"
removed=$id
id=""
expect 404 GET "/torrents/$removed"
check "no not_found error" '.error.code == "not_found"'

echo "PASS: smoke against $VELA_URL"
