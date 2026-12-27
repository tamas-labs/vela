#!/usr/bin/env bash
# Tests deploy/synology/install.sh without a NAS: fake `id`, `chown`,
# `systemctl`, `curl` and `sleep` commands on PATH, and a copy of the NAS
# layout in a temporary directory. Run: bash scripts/install_test.sh
set -euo pipefail

repo="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

mkdir -p "$work/bin"
cat >"$work/bin/id" <<'EOS'
#!/bin/sh
case "$*" in
-u) echo "${FAKE_UID:-0}" ;;
vela) [ -z "${FAKE_NO_USER:-}" ] ;;
*) echo "fake id: unexpected arguments $*" >&2; exit 2 ;;
esac
EOS
cat >"$work/bin/chown" <<'EOS'
#!/bin/sh
echo "chown $*" >>"$CALLS"
EOS
cat >"$work/bin/systemctl" <<'EOS'
#!/bin/sh
[ "$1" = show ] || echo "systemctl $*" >>"$CALLS"
case "$*" in
"show -p MainPID pkg-vela.service") echo "MainPID=${FAKE_MAIN_PID:-0}" ;;
daemon-reload | "enable pkg-vela.service" | "restart pkg-vela.service") ;;
"is-active pkg-vela.service") [ -z "${FAKE_INACTIVE:-}" ] ;;
"status pkg-vela.service") echo "fake status"; exit 3 ;;
*) echo "fake systemctl: unexpected arguments $*" >&2; exit 2 ;;
esac
EOS
# Fake curl: answers from the FAKE_ANSWERS_AT-th call on.
cat >"$work/bin/curl" <<'EOS'
#!/bin/sh
for url; do :; done
echo "curl $url" >>"$CALLS"
[ "$(grep -c '^curl ' "$CALLS")" -ge "${FAKE_ANSWERS_AT:-1}" ] || exit 7
echo '{"status":"ok"}'
EOS
printf '#!/bin/sh\n' >"$work/bin/sleep"
chmod +x "$work/bin/"*

export PATH="$work/bin:$PATH" CALLS="$work/calls" NAS_WAIT=3
unit=pkg-vela.service

# new_nas makes a fresh NAS where install.sh succeeds.
new_nas() {
	nas="$work/nas"
	rm -rf "$nas"
	mkdir -p "$nas/vela dir/deploy" "$nas/units" "$nas/proc/1" "$nas/proc/self"
	dir="$nas/vela dir"
	cp "$repo"/deploy/synology/{common.sh,install.sh,pkg-vela.service,pkg-vela-qbittorrent.conf} "$dir/deploy/"
	printf '#!/bin/sh\n' >"$dir/vela"
	chmod +x "$dir/vela"
	cp "$repo/deploy/synology/config.example.yaml" "$dir/config.yaml"
	echo systemd >"$nas/proc/1/comm"
	: >"$CALLS"
}
install() {
	: >"$CALLS"
	NAS_DIR="$dir" NAS_UNITS="$nas/units" NAS_PROC="$nas/proc" sh "$dir/deploy/install.sh" 2>&1
}
# refused checks that install.sh stops with a message and changes nothing:
# the case, then the text in the message.
refused() {
	if out="$(install)"; then fail "$1: install.sh succeeded: $out"; fi
	grep -qF -- "$2" <<<"$out" || fail "$1: no '$2' in: $out"
	[ -z "$(ls -A "$nas/units")" ] || fail "$1: it installed something"
	[ ! -s "$CALLS" ] || fail "$1: it changed something: $(cat "$CALLS")"
}

# 1. Whatever is missing or in the way stops it before the first change.
new_nas
FAKE_UID=1000 refused "not root" "sudo sh"
FAKE_NO_USER=1 refused "no user" "no vela user"
rm "$dir/config.yaml"
refused "no config" "config.yaml is missing"
new_nas
rm "$dir/vela"
refused "no binary" "scripts/deploy.sh"
new_nas
rm "$dir/deploy/$unit"
refused "no unit" "scripts/deploy.sh"
for name in vela vela-dev; do
	new_nas
	mkdir "$nas/proc/4321"
	echo "$name" >"$nas/proc/4321/comm"
	refused "$name by hand" "sudo kill -INT 4321"
	FAKE_MAIN_PID=99 refused "$name next to the service" "sudo kill -INT 4321"
done

# 2. The first install: the unit, then systemd in order, then the API.
new_nas
out="$(FAKE_ANSWERS_AT=3 install)" || fail "first install: $out"
cmp -s "$repo/deploy/synology/$unit" "$nas/units/$unit" || fail "the unit is not installed"
[ "$(stat -c %a "$nas/units/$unit")" = 644 ] || fail "the unit does not have mode 644"
[ "$(ls -A "$nas/units")" = "$unit" ] || fail "other files in the units directory: $(ls -A "$nas/units")"
grep -q '"status":"ok"' <<<"$out" || fail "the health is not printed: $out"
url=http://127.0.0.1:8090/api/v1/health
want="chown root:root $nas/units/$unit.new
systemctl daemon-reload
systemctl enable $unit
systemctl restart $unit
curl $url
curl $url
curl $url
systemctl is-active $unit"
[ "$(cat "$CALLS")" = "$want" ] || fail "calls of the first install: $(cat "$CALLS")"

# 3. Again, while the service runs, with qBittorrent installed since: the
# drop-in is added. Once qBittorrent is gone, it is removed.
mkdir "$nas/proc/4321"
echo vela >"$nas/proc/4321/comm"
touch "$nas/units/pkg-vela-qbt.service"
out="$(FAKE_MAIN_PID=4321 install)" || fail "second install: $out"
dropin="$nas/units/$unit.d/qbittorrent.conf"
cmp -s "$repo/deploy/synology/pkg-vela-qbittorrent.conf" "$dropin" || fail "the drop-in is not installed"
rm "$nas/units/pkg-vela-qbt.service"
out="$(FAKE_MAIN_PID=4321 install)" || fail "third install: $out"
[ ! -e "$dropin" ] || fail "the drop-in stayed without qBittorrent"

# 4. The address of the health check comes from config.yaml.
while read -r host line; do
	new_nas
	printf '# ListenAddr: ":1"\n%s\n' "$line" >"$dir/config.yaml"
	out="$(install)" || fail "$line: $out"
	grep -qxF "curl http://$host/api/v1/health" "$CALLS" || fail "$line: $(grep curl "$CALLS")"
done <<'EOS'
127.0.0.1:8090 LogLevel: info
127.0.0.1:9000 ListenAddr: ":9000"  # the API
127.0.0.1:9001 ListenAddr: '0.0.0.0:9001'
127.0.0.1:9002 ListenAddr: "[::]:9002"
192.0.2.7:9003 ListenAddr: 192.0.2.7:9003
EOS

# 5. A vela that does not start is reported with its status, also if
# something else answers on its port.
new_nas
for failure in FAKE_ANSWERS_AT=100 FAKE_INACTIVE=1; do
	export "${failure?}"
	if out="$(install)"; then fail "$failure: install.sh succeeded: $out"; fi
	unset "${failure%=*}"
	grep -q "fake status" <<<"$out" || fail "$failure: no status: $out"
	grep -q "journalctl -u pkg-vela" <<<"$out" || fail "$failure: no pointer to the journal: $out"
done

echo "PASS: install.sh"
