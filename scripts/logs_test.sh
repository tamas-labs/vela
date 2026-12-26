#!/usr/bin/env bash
# Tests scripts/logs.sh without a NAS: a fake `ssh` on PATH runs the remote
# command with the local /bin/sh. Run: bash scripts/logs_test.sh
set -euo pipefail

repo="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
pid=""
cleanup() {
	[ -z "$pid" ] || kill "$pid" 2>/dev/null || true
	rm -rf "$work"
}
trap cleanup EXIT

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

mkdir -p "$work/bin" "$work/it's vela/logs"
cat >"$work/bin/ssh" <<'EOS'
#!/usr/bin/env bash
[ "$1 $2 $3" = "-p 2222 admin@nas" ] || { echo "fake ssh: unexpected arguments $*" >&2; exit 2; }
exec /bin/sh -c "exec $4"
EOS
chmod +x "$work/bin/ssh"
export PATH="$work/bin:$PATH" NAS_USER=admin NAS_PORT=2222 NAS_DIR="$work/it's vela"
log="$NAS_DIR/logs/vela.log"

# 1. Missing or wrong arguments are reported.
if out="$(env -u NAS_HOST "$repo/scripts/logs.sh" 2>&1)"; then fail "logs.sh without NAS_HOST succeeded"; fi
grep -q "set NAS_HOST" <<<"$out" || fail "no NAS_HOST message: $out"
export NAS_HOST=nas
if out="$("$repo/scripts/logs.sh" "1; id" 2>&1)"; then fail "a wrong number of lines was accepted"; fi
grep -q "want a number" <<<"$out" || fail "no message for a wrong number: $out"

# wait_for waits up to 10 seconds for a line in the output.
wait_for() {
	for _ in $(seq 100); do
		if grep -qx "$1" "$work/out"; then return; fi
		sleep 0.1
	done
	fail "no '$1' in the output: $(cat "$work/out")"
}

# 2. It prints the last lines, follows the log, and goes on after a rotation.
printf 'one\ntwo\nthree\n' >"$log"
"$repo/scripts/logs.sh" 2 >"$work/out" 2>/dev/null &
pid=$!
wait_for three
if grep -qx one "$work/out"; then fail "more than 2 lines printed"; fi
echo four >>"$log"
wait_for four
mv "$log" "$log.1"
echo five >"$log"
wait_for five

echo "PASS: logs.sh"
