#!/usr/bin/env bash
# Tests scripts/smoke.sh without a NAS: a fake `curl` on PATH answers like
# the daemon, keeping the state of one torrent in a temporary directory.
# Needs jq, as smoke.sh does. Run: bash scripts/smoke_test.sh
set -euo pipefail

repo="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

mkdir -p "$work/bin"

# Fake curl: takes the options smoke.sh uses, logs its command line, and
# answers from the state in $FAKE_DIR. FAKE_FAIL names a route (the step of
# smoke.sh that calls it) that answers 500; FAKE_NEVER_DONE keeps the download going; FAKE_EXISTS makes the add a
# 409.
cat >"$work/bin/curl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
echo "curl $*" >>"$FAKE_DIR/curl.log"
method=GET out="" headers="" data="" url=""
while [ $# -gt 0 ]; do
	case "$1" in
	-sS) shift ;;
	--max-time) shift 2 ;;
	-o) out=$2; shift 2 ;;
	-w) shift 2 ;;
	-X) method=$2; shift 2 ;;
	-H)
		case "$2" in
		@*) headers+="$(cat "${2#@}")"$'\n' ;;
		*) headers+="$2"$'\n' ;;
		esac
		shift 2 ;;
	--data-binary) data=$2; shift 2 ;;
	http*) url=$1; shift ;;
	*) echo "fake curl: unexpected option $1" >&2; exit 2 ;;
	esac
done
path="${url#http://nas.test:8090/api/v1}"
state="$(cat "$FAKE_DIR/state" 2>/dev/null || echo none)"
id=08ada5a7a6183aae1e09d831df6748d566095a10

answer() { # status, body
	printf '%s' "$2" >"$out"
	printf '%s' "$1"
	exit 0
}
error() { # status, code
	answer "$1" "{\"error\":{\"code\":\"$2\",\"message\":\"fake $2\"}}"
}
torrent() { # status
	local done=50 progress=0.5 paused=false
	case "$state" in
	seeding | paused) done=100 progress=1 ;;
	esac
	[ "$state" = paused ] && paused=true
	answer "$1" "{\"id\":\"$id\",\"name\":\"Sintel\",\"state\":\"$state\",\"path\":\"Teszt/Smoke\",\"sizeBytes\":100,\"doneBytes\":$done,\"progress\":$progress,\"downRate\":2048,\"upRate\":0,\"peers\":3,\"paused\":$paused,\"error\":null}"
}

route="$method $path"
case "$route" in
"GET /health") answer 200 '{"status":"ok","version":"v-test","uptimeSeconds":5}' ;;
esac
grep -qx "X-API-Key: $FAKE_KEY" <<<"$headers" || error 401 unauthorized
case "$route" in
"GET /version") name=version ;;
"POST /torrents") name=add ;;
"GET /torrents/$id") name=get ;;
"POST /torrents/$id/pause") name=pause ;;
"POST /torrents/$id/resume") name=resume ;;
"GET /torrents/$id/files") name=files ;;
"GET /folders?path=Teszt") name=folders ;;
"GET /stats") name=stats ;;
"DELETE /torrents/$id?deleteFiles=true") name=delete ;;
*) error 404 not_found ;;
esac
[ "${FAKE_FAIL:-}" = "$name" ] && error 500 internal
case "$name" in
version) answer 200 '{"version":"v-test","apiVersion":"1.0.0"}' ;;
add)
	[ -n "${FAKE_EXISTS:-}" ] && error 409 already_exists
	jq -e '.magnet | startswith("magnet:?xt=urn:btih:")' <<<"$data" >/dev/null || error 400 invalid_input
	jq -e '.path == "Teszt/Smoke"' <<<"$data" >/dev/null || error 400 invalid_path
	state=metadata
	echo "$state" >"$FAKE_DIR/state"
	torrent 201 ;;
delete)
	[ "$state" = none ] && error 404 not_found
	echo none >"$FAKE_DIR/state"
	echo delete >>"$FAKE_DIR/deletes"
	answer 204 "" ;;
esac
[ "$state" = none ] && error 404 not_found
case "$name" in
get)
	# The download ends at the third look, unless FAKE_NEVER_DONE.
	looks=$(($(cat "$FAKE_DIR/looks" 2>/dev/null || echo 0) + 1))
	echo "$looks" >"$FAKE_DIR/looks"
	if [ "$state" = metadata ] || [ "$state" = downloading ]; then
		state=downloading
		[ "$looks" -ge 3 ] && [ -z "${FAKE_NEVER_DONE:-}" ] && state=seeding
		echo "$state" >"$FAKE_DIR/state"
	fi
	torrent 200 ;;
pause) state=paused; echo "$state" >"$FAKE_DIR/state"; torrent 200 ;;
resume) state=seeding; echo "$state" >"$FAKE_DIR/state"; torrent 200 ;;
files) answer 200 '[{"path":"Sintel/Sintel.mp4","sizeBytes":100,"doneBytes":100,"progress":1}]' ;;
folders) answer 200 '[{"name":"Smoke","path":"Teszt/Smoke","hasChildren":false}]' ;;
stats) answer 200 '{"downRate":0,"upRate":0,"torrents":{"metadata":0,"queued":0,"downloading":0,"seeding":1,"paused":0,"error":0},"freeBytes":2147483648,"totalBytes":4294967296,"version":"v-test","uptimeSeconds":5}' ;;
esac
EOF
chmod +x "$work/bin/curl"

key="secret-key-$RANDOM$RANDOM"
export PATH="$work/bin:$PATH" FAKE_KEY="$key"

# smoke runs smoke.sh against a fresh fake daemon, with the extra variables
# given; the output goes to $work/out.
smoke() {
	rm -rf "$work/fake"
	mkdir -p "$work/fake"
	env FAKE_DIR="$work/fake" VELA_URL=http://nas.test:8090/ VELA_API_KEY="$key" VELA_SMOKE_POLL=0 "$@" \
		"$repo/scripts/smoke.sh" >"$work/out" 2>&1
}

# deletes prints how many times the torrent was removed.
deletes() {
	if [ -f "$work/fake/deletes" ]; then wc -l <"$work/fake/deletes" | tr -d ' '; else echo 0; fi
}

# 1. Missing variables are reported.
if env -u VELA_URL VELA_API_KEY=x "$repo/scripts/smoke.sh" >"$work/out" 2>&1; then
	fail "smoke.sh without VELA_URL succeeded"
fi
grep -q "set VELA_URL" "$work/out" || fail "no VELA_URL message: $(cat "$work/out")"

# 2. The whole run passes, removes the torrent once, and the key is on no
# command line and in no output.
smoke || fail "the run failed: $(cat "$work/out")"
grep -q "^PASS: smoke against" "$work/out" || fail "no PASS line: $(cat "$work/out")"
[ "$(deletes)" = 1 ] || fail "the torrent was removed $(deletes) times, want 1"
if grep -q "$key" "$work/fake/curl.log" "$work/out"; then
	fail "the API key appears on a command line or in the output"
fi
grep -q "GiB free" "$work/out" || fail "no space line: $(cat "$work/out")"

# 3. A failing step is named, and the torrent is still removed.
for step in pause files folders stats; do
	if smoke FAKE_FAIL="$step"; then
		fail "the run with a failing $step succeeded"
	fi
	grep -q "step '$step' failed" "$work/out" || fail "a failing $step is not named: $(cat "$work/out")"
	[ "$(deletes)" = 1 ] || fail "after a failing $step the torrent was removed $(deletes) times, want 1"
done

# 4. A download that does not end in time fails, and is removed.
if smoke FAKE_NEVER_DONE=1 VELA_SMOKE_TIMEOUT=0; then
	fail "a download that never ends passed"
fi
grep -q "step 'wait for the download' failed: not downloaded in 0s" "$work/out" || fail "no timeout message: $(cat "$work/out")"
[ "$(deletes)" = 1 ] || fail "after the timeout the torrent was removed $(deletes) times, want 1"

# 5. A torrent already in the daemon is left alone.
if smoke FAKE_EXISTS=1; then
	fail "adding a torrent already there passed"
fi
grep -q "already in the daemon" "$work/out" || fail "no message for a torrent already there: $(cat "$work/out")"
[ "$(deletes)" = 0 ] || fail "a torrent already there was removed"

# 6. A wrong key fails at the version, before anything is added.
if smoke VELA_API_KEY=wrong; then
	fail "a wrong key passed"
fi
grep -q "step 'version' failed: GET /version: status 401, want 200" "$work/out" || fail "no message for a wrong key: $(cat "$work/out")"
if grep -q "POST /torrents" "$work/fake/curl.log"; then
	fail "a torrent was added with a wrong key"
fi

echo "PASS: smoke.sh"
