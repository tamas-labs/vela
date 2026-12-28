#!/usr/bin/env bash
# Runs a command against a real qBittorrent: starts the pinned
# qbittorrent-nox (qbt-version.sh) on 127.0.0.1 with a new, empty profile and
# a known password, runs the command, then stops it and deletes the profile.
#
#   scripts/qbt-test.sh make test-qbt    # the contract test of the engine
#   scripts/qbt-test.sh                  # until Ctrl+C, for a try by hand
#
# The command gets the address and the login of the WebUI in VELA_QBT_URL,
# VELA_QBT_USERNAME and VELA_QBT_PASSWORD. The binary is downloaded once, to
# dist/, and checked against its pinned checksum.
#
# Environment:
#   QBT_PORT      port of the WebUI (default 18081; 8081 is that of the NAS)
#   QBT_VERBOSE   if not empty, prints the log of qBittorrent at the end
set -euo pipefail

repo="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=scripts/qbt-version.sh
. "$repo/scripts/qbt-version.sh"
port="${QBT_PORT:-18081}"

die() {
	echo "qbt-test: $*" >&2
	exit 1
}

case "$(uname -m)" in
x86_64) arch=x86_64 sha="$QBT_SHA256_AMD64" ;;
aarch64) arch=aarch64 sha="$QBT_SHA256_ARM64" ;;
*) die "no pinned qbittorrent-nox for $(uname -m)" ;;
esac

file="$repo/dist/qbittorrent-nox-$QBT_RELEASE-$arch"
matches() { echo "$sha  $1" | sha256sum --check --status 2>/dev/null; }
if ! matches "$file"; then
	echo "==> downloading qbittorrent-nox $QBT_VERSION" >&2
	mkdir -p "$repo/dist"
	curl -fsSL --proto '=https' --retry 3 -o "$file.part" \
		"https://github.com/userdocs/qbittorrent-nox-static/releases/download/$QBT_RELEASE/$arch-qbittorrent-nox"
	matches "$file.part" || {
		rm -f "$file.part"
		die "the checksum of the downloaded file is not the one in scripts/qbt-version.sh"
	}
	mv -f "$file.part" "$file"
fi
chmod +x "$file"

if curl -s -m 2 -o /dev/null "http://127.0.0.1:$port/"; then
	die "something already answers on port $port; set QBT_PORT"
fi

profile="$(mktemp -d)"
pid=
cleanup() {
	if [ -n "$pid" ]; then
		kill "$pid" 2>/dev/null || true
		wait "$pid" 2>/dev/null || true
	fi
	[ -z "${QBT_VERBOSE:-}" ] || cat "$profile/out.log" >&2
	rm -rf "$profile"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# The tests move no data between machines: no DHT, no peer exchange, no
# search on the local network, and no port opened on the router. TCP only:
# the peer of the tests has no uTP, which qBittorrent would try first, and
# then wait up to a minute before it tries TCP. Only the loopback interface:
# from another one the tracker of the tests cannot be reached, and
# qBittorrent reports a tracker only once it has tried every interface.
mkdir -p "$profile/qBittorrent/config"
cat >"$profile/qBittorrent/config/qBittorrent.conf" <<'EOC'
[BitTorrent]
Session\BTProtocol=TCP
Session\DHTEnabled=false
Session\Interface=lo
Session\InterfaceName=lo
Session\LSDEnabled=false
Session\PeXEnabled=false

[Network]
PortForwardingEnabled=false

[Preferences]
Connection\ResolvePeerCountries=false
WebUI\Address=127.0.0.1
EOC
"$file" --profile="$profile" --webui-port="$port" --confirm-legal-notice >"$profile/out.log" 2>&1 </dev/null &
pid=$!

temporary=
for _ in $(seq 150); do
	kill -0 "$pid" 2>/dev/null || die "qBittorrent stopped: $(cat "$profile/out.log")"
	temporary="$(sed -n 's/.*temporary password is provided for this session: *//p' "$profile/out.log")"
	[ -z "$temporary" ] || break
	sleep 0.2
done
[ -n "$temporary" ] || die "qBittorrent did not start in 30 seconds: $(cat "$profile/out.log")"

export VELA_QBT_URL="http://127.0.0.1:$port" VELA_QBT_USERNAME=admin VELA_QBT_PASSWORD=vela-test-password
curl -fsS -c "$profile/cookies" -o /dev/null --data-urlencode username=admin \
	--data-urlencode "password=$temporary" "$VELA_QBT_URL/api/v2/auth/login"
curl -fsS -b "$profile/cookies" -o /dev/null \
	--data-urlencode "json={\"web_ui_password\":\"$VELA_QBT_PASSWORD\"}" "$VELA_QBT_URL/api/v2/app/setPreferences"
echo "==> qBittorrent $QBT_VERSION runs at $VELA_QBT_URL" >&2

if [ $# -gt 0 ]; then
	"$@"
else
	echo "export VELA_QBT_URL=$VELA_QBT_URL VELA_QBT_USERNAME=$VELA_QBT_USERNAME VELA_QBT_PASSWORD=$VELA_QBT_PASSWORD"
	wait "$pid"
fi
