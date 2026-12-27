#!/usr/bin/env bash
# Tests deploy/synology/install-qbt.sh without a NAS and without qBittorrent:
# fake `id`, `sudo`, `chown`, `systemctl`, `journalctl`, `curl` and `sleep`
# commands on PATH, and a copy of the NAS layout in a temporary directory.
# Run: bash scripts/install_qbt_test.sh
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
cat >"$work/bin/sudo" <<'EOS'
#!/bin/sh
[ "$1 $2" = "-u vela" ] || { echo "fake sudo: unexpected arguments $*" >&2; exit 2; }
shift 2
exec "$@"
EOS
cat >"$work/bin/chown" <<'EOS'
#!/bin/sh
echo "chown $*" >>"$CALLS"
EOS
# qBittorrent: its password is in $QBT/password once it has one; without it,
# every start makes up a temporary one and writes it to the journal.
cat >"$work/bin/systemctl" <<'EOS'
#!/bin/sh
echo "systemctl $*" >>"$CALLS"
case "$*" in
daemon-reload | "enable pkg-vela-qbt.service") ;;
"restart pkg-vela-qbt.service")
	cp "$CONF" "$QBT/conf at start"
	rm -f "$QBT/temporary"
	if [ ! -f "$QBT/password" ]; then
		echo x >>"$QBT/starts"
		echo "Temp$(wc -l <"$QBT/starts")" >"$QBT/temporary"
		echo "The WebUI administrator password was not set. A temporary password is provided for this session: $(cat "$QBT/temporary")" >>"$QBT/journal"
	fi
	;;
"is-active pkg-vela-qbt.service") [ -z "${FAKE_INACTIVE:-}" ] ;;
"status pkg-vela-qbt.service") echo "fake status"; exit 3 ;;
*) echo "fake systemctl: unexpected arguments $*" >&2; exit 2 ;;
esac
EOS
cat >"$work/bin/journalctl" <<'EOS'
#!/bin/sh
[ "$1 $2 $3" = "-u pkg-vela-qbt.service --since" ] || { echo "fake journalctl: unexpected arguments $*" >&2; exit 2; }
cat "$QBT/journal"
EOS
cat >"$work/bin/curl" <<'EOS'
#!/bin/sh
echo "curl $*" >>"$CALLS"
for url; do :; done
jar=
while [ $# -gt 0 ]; do
	case "$1" in -b | -c) jar=$2 ;; esac
	shift
done
case "$url" in
http://127.0.0.1:8081) [ -z "${FAKE_DOWN:-}" ] || exit 7 ;;
*/api/v2/auth/login)
	given="$(cat)"
	want="$(cat "$QBT/password" "$QBT/temporary" 2>/dev/null)"
	[ -n "$given" ] && [ "$given" = "$want" ] || { echo x >>"$QBT/refused"; exit 22; }
	echo session >"$jar"
	;;
*/api/v2/app/version) [ "$(cat "$jar")" = session ] || exit 22; echo v5.9.9 ;;
*/api/v2/app/setPreferences)
	[ "$(cat "$jar")" = session ] || exit 22
	json="$(cat)"
	[ -z "${FAKE_NO_SET:-}" ] || exit 22
	printf '%s\n' "$json" | sed -n 's/^{"web_ui_password":"\(.*\)"}$/\1/p' >"$QBT/password"
	rm -f "$QBT/temporary"
	;;
*) echo "fake curl: unexpected address $url" >&2; exit 2 ;;
esac
EOS
printf '#!/bin/sh\n' >"$work/bin/sleep"
chmod +x "$work/bin/"*

export PATH="$work/bin:$PATH" CALLS="$work/calls" QBT="$work/qbt" CONF NAS_WAIT=3
unit=pkg-vela-qbt.service

# new_nas makes a fresh NAS where install-qbt.sh succeeds.
new_nas() {
	nas="$work/nas"
	rm -rf "$nas" "$QBT"
	dir="$nas/vela dir"
	mkdir -p "$dir/deploy" "$dir/data" "$nas/units" "$QBT"
	cp "$repo"/deploy/synology/{common.sh,install-qbt.sh,"$unit"} "$dir/deploy/"
	printf '#!/bin/sh\n' >"$dir/qbittorrent-nox"
	chmod +x "$dir/qbittorrent-nox"
	CONF="$dir/data/qbittorrent/qBittorrent/config/qBittorrent.conf"
	password_file="$dir/qbittorrent.password"
	touch "$QBT/journal" "$QBT/refused"
}
install() {
	: >"$CALLS"
	NAS_DIR="$dir" NAS_UNITS="$nas/units" sh "$dir/deploy/install-qbt.sh" 2>&1
}
# refused checks that the script stops with a message and changes nothing: the
# case, then the text in the message.
refused() {
	if out="$(install)"; then fail "$1: install-qbt.sh succeeded: $out"; fi
	grep -qF -- "$2" <<<"$out" || fail "$1: no '$2' in: $out"
	[ -z "$(ls -A "$nas/units")" ] || fail "$1: it installed something"
	[ ! -s "$CALLS" ] || fail "$1: it changed something: $(cat "$CALLS")"
}
# installed checks a successful run: the password in the file is the one of
# qBittorrent, for its owner only, and shows neither in the output nor in an
# argument.
installed() {
	local password
	password="$(cat "$password_file")"
	[[ "$password" =~ ^[A-Za-z0-9]{40}$ ]] || fail "$1: the password is not 40 letters and digits"
	[ "$(cat "$QBT/password")" = "$password" ] || fail "$1: the password was not set"
	[ "$(stat -c %a "$password_file")" = 600 ] || fail "$1: the password file has mode $(stat -c %a "$password_file"), want 600"
	if grep -qF "$password" <<<"$out"; then fail "$1: the password is printed"; fi
	if grep -qE "$password|Temp[0-9]" "$CALLS"; then fail "$1: a password is in an argument: $(cat "$CALLS")"; fi
	grep -q "qBittorrent v5.9.9 runs" <<<"$out" || fail "$1: no version: $out"
	[ -z "$(find "$nas" -name '*.new')" ] || fail "$1: a .new file left behind"
}

# 1. Whatever is missing stops it before the first change.
new_nas
FAKE_UID=1000 refused "not root" "sudo sh"
FAKE_NO_USER=1 refused "no user" "no vela user"
rm "$dir/qbittorrent-nox"
refused "no binary" "scripts/deploy.sh"
new_nas
rm "$dir/deploy/$unit"
refused "no unit" "scripts/deploy.sh"
new_nas
rmdir "$dir/data"
refused "no data directory" "data is missing"

# 2. The first install. The configuration that keeps the WebUI off the network
# is there before the start.
new_nas
out="$(install)" || fail "first install: $out"
installed "first install"
grep -qxF 'WebUI\Address=127.0.0.1' "$QBT/conf at start" || fail "the WebUI is not on 127.0.0.1: $(cat "$QBT/conf at start")"
grep -qx 'PortForwardingEnabled=false' "$QBT/conf at start" || fail "UPnP is not off: $(cat "$QBT/conf at start")"
[ "$(stat -c %a "$CONF")" = 600 ] || fail "the configuration has mode $(stat -c %a "$CONF"), want 600"
cmp -s "$repo/deploy/synology/$unit" "$nas/units/$unit" || fail "the unit is not installed"
[ "$(stat -c %a "$nas/units/$unit")" = 644 ] || fail "the unit does not have mode 644"
[ "$(grep -E '^systemctl (daemon|enable|restart)' "$CALLS" | tr '\n' ';')" = \
	"systemctl daemon-reload;systemctl enable $unit;systemctl restart $unit;" ] || fail "calls: $(cat "$CALLS")"
if grep -q "install.sh" <<<"$out"; then fail "a hint to install.sh without the vela service: $out"; fi
[ ! -s "$QBT/refused" ] || fail "first install: a wrong password was tried"

# 3. Again: the password and the configuration of qBittorrent stay. With the
# vela service there, it says how to order the two.
cp "$password_file" "$work/password"
echo "changed by qBittorrent" >>"$CONF"
touch "$nas/units/pkg-vela.service"
out="$(install)" || fail "second install: $out"
installed "second install"
cmp -s "$work/password" "$password_file" || fail "second install: another password"
grep -q "changed by qBittorrent" "$CONF" || fail "second install: the configuration was overwritten"
grep -q "deploy/install.sh" <<<"$out" || fail "second install: no hint to install.sh: $out"
mkdir "$nas/units/pkg-vela.service.d"
touch "$nas/units/pkg-vela.service.d/qbittorrent.conf"
out="$(install)" || fail "third install: $out"
if grep -q "deploy/install.sh" <<<"$out"; then fail "third install: a hint that is not needed: $out"; fi

# 4. A password that could not be set, or that was taken out of the
# configuration of qBittorrent: the next run sets a new one, from the newest
# temporary one.
new_nas
if out="$(FAKE_NO_SET=1 install)"; then fail "no set: it succeeded: $out"; fi
grep -q "cannot be set" <<<"$out" || fail "no set: $out"
out="$(install)" || fail "after no set: $out"
installed "after no set"
cp "$password_file" "$work/password"
rm "$QBT/password"
out="$(install)" || fail "after a reset: $out"
installed "after a reset"
if cmp -s "$work/password" "$password_file"; then fail "after a reset: the old password"; fi

# 5. A password set elsewhere is not known: said, after one try only.
echo "set in the WebUI" >"$QBT/password"
: >"$QBT/journal"
: >"$QBT/refused"
if out="$(install)"; then fail "unknown password: it succeeded: $out"; fi
grep -q "section 15" <<<"$out" || fail "unknown password: $out"
[ "$(wc -l <"$QBT/refused")" = 1 ] || fail "unknown password: $(wc -l <"$QBT/refused") logins, want 1"

# 6. A qBittorrent that does not start is reported with its status, also if
# something else answers on its port.
for failure in FAKE_DOWN=1 FAKE_INACTIVE=1; do
	new_nas
	export "${failure?}"
	if out="$(install)"; then fail "$failure: it succeeded: $out"; fi
	unset "${failure%=*}"
	grep -q "fake status" <<<"$out" || fail "$failure: no status: $out"
	[ ! -e "$password_file" ] || fail "$failure: a password file"
done

echo "PASS: install-qbt.sh"
