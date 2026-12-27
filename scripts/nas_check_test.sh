#!/usr/bin/env bash
# Tests scripts/nas-check.sh without a NAS: fake `id`, `sudo`, `uname`,
# `systemctl` and `netstat` commands on PATH, and a copy of the NAS layout in
# a temporary directory. The fake sudo runs the commands as the current user,
# so what vela must not write is made read-only for its owner here. Needs a
# user other than root. Run: bash scripts/nas_check_test.sh
set -euo pipefail

repo="$(cd "$(dirname "$0")/.." && pwd)"
[ "$(id -u)" != 0 ] || {
	echo "nas_check_test: root can write everything, run it as another user" >&2
	exit 1
}
# The group of the files created here; the fake group file gives it to vela.
group="$(id -gn)"
work="$(mktemp -d)"
trap 'chmod -R u+w "$work"; rm -rf "$work"' EXIT

mkdir -p "$work/bin"
cat >"$work/bin/id" <<'EOS'
#!/bin/sh
case "$*" in
-u) echo "${FAKE_UID:-0}" ;;
vela) [ -z "${FAKE_NO_USER:-}" ] ;;
"-Gn vela") echo "${FAKE_GROUPS:-users vela}" ;;
*) echo "fake id: unexpected arguments $*" >&2; exit 2 ;;
esac
EOS
cat >"$work/bin/sudo" <<'EOS'
#!/bin/sh
[ "$1 $2" = "-u vela" ] || { echo "fake sudo: unexpected arguments $*" >&2; exit 2; }
shift 2
exec "$@"
EOS
cat >"$work/bin/uname" <<'EOS'
#!/bin/sh
echo "${FAKE_ARCH:-aarch64}"
EOS
cat >"$work/bin/systemctl" <<'EOS'
#!/bin/sh
echo "systemd 1 (fake)"
echo "+FAKE"
EOS
cat >"$work/bin/netstat" <<'EOS'
#!/bin/sh
echo "Proto Recv-Q Send-Q Local Address           Foreign Address         State       PID/Program name"
echo "tcp        0      0 0.0.0.0:22              0.0.0.0:*               LISTEN      99/sshd: /usr/bin"
[ -z "${FAKE_SOCKETS:-}" ] || printf '%s\n' "$FAKE_SOCKETS"
EOS
chmod +x "$work/bin/"*

# fresh builds a layout where every check passes.
fresh() {
	if [ -e "$work/nas" ]; then
		chmod -R u+w "$work/nas"
		rm -rf "$work/nas"
	fi
	nas="$work/nas"
	app="$nas/apps/vela with space"
	mkdir -p "$app/data" "$app/logs" "$app/deploy" "$nas/downloads" "$nas/units" "$nas/etc" "$nas/etc.defaults"
	printf 'majorversion="7"\nproductversion="7.4.1"\n' >"$nas/etc.defaults/VERSION"
	printf 'users:x:100:\nmine:x:1000:vela\n' | sed "s/^mine/$group/" >"$nas/etc/group"
	printf 'root:x:0:0::/root:/bin/sh\nvela:x:1030:100::/:/bin/false\n' >"$nas/etc/passwd"
	touch "$app/vela" "$app/vela-dev" "$app/vela.prev" "$app/config.yaml" "$app/deploy/nas-check.sh"
	chmod 555 "$app/vela" "$app/vela-dev" "$app/vela.prev"
	chmod 440 "$app/config.yaml"
	chmod 444 "$app/deploy/nas-check.sh"
	chmod 555 "$app/deploy" "$app"
}

# check runs nas-check.sh, with more environment in its arguments; it sets
# $out and $code.
check() {
	code=0
	out="$(env PATH="$work/bin:$PATH" NAS_DIR="$app" NAS_DOWNLOADS="$nas/downloads" NAS_UNITS="$nas/units" \
		NAS_ETC="$nas/etc" "$@" sh "$repo/scripts/nas-check.sh" 2>&1)" || code=$?
}

die() {
	echo "FAIL: $*" >&2
	exit 1
}

# passes and fails run the check on the current layout: fails wants exit code
# 1 and exactly one FAIL line, with the text of its first argument.
passes() {
	local what=$1
	shift
	check "$@"
	[ "$code" = 0 ] || die "$what: exit code $code: $out"
	! grep -q '^FAIL' <<<"$out" || die "$what: a FAIL line: $out"
}
fails() {
	local want=$1
	shift
	check "$@"
	[ "$code" = 1 ] || die "'$want': exit code $code, want 1: $out"
	[ "$(grep -c '^FAIL' <<<"$out")" = 1 ] || die "'$want': want one FAIL line: $out"
	grep '^FAIL' <<<"$out" | grep -qF -- "$want" || die "no FAIL line with '$want': $out"
}

# 1. A good layout passes, and nothing is left behind.
fresh
before="$(find "$nas" | sort)"
passes "good layout"
grep -q '^ok    DSM 7.4.1$' <<<"$out" || die "no DSM version: $out"
grep -q '^ok    systemd 1 (fake)$' <<<"$out" || die "no systemd version: $out"
[ "$(find "$nas" | sort)" = "$before" ] || die "the check changed the files"

# 2. Not root: a hint, and no check.
check FAKE_UID=1000
[ "$code" = 2 ] || die "without root: exit code $code, want 2"
grep -q sudo <<<"$out" || die "no sudo hint: $out"

# 3. The system and the user.
fails "architecture x86_64" FAKE_ARCH=x86_64
fails "no vela user" FAKE_NO_USER=1
fails "administrators group" FAKE_GROUPS="users administrators"

# 4. The permissions.
fresh; chmod 555 "$nas/downloads"; fails "cannot write $nas/downloads"
fresh; chmod u+w "$app"; rmdir "$app/logs"; chmod u-w "$app"; fails "$app/logs is missing"
fresh; chmod u+w "$app"; fails "can write $app"
fresh; chmod u+w "$app/vela"; fails "can write $app/vela"
fresh; chmod u+w "$app/deploy/nas-check.sh"; fails "can write $app/deploy/nas-check.sh"
fresh; touch "$nas/units/pkg-vela.service"; fails "can write $nas/units/pkg-vela.service"
fresh; chmod u+w "$app/config.yaml"; fails "can write $app/config.yaml"
fresh; chmod 444 "$app/config.yaml"; fails "every user can read or write $app/config.yaml"
fresh; chmod 000 "$app/config.yaml"; fails "cannot read $app/config.yaml"
fresh; sed -i 's/:vela$/:vela,guest/' "$nas/etc/group"; fails "has other users too: guest"
fresh; echo 'bob:x:1031:1000::/:/bin/sh' >>"$nas/etc/passwd"; fails "has other users too: bob"

# 5. The ports: held by our programs, also with a name cut by netstat, or by
# another one.
fresh
passes "our programs hold the ports" FAKE_SOCKETS="\
tcp6       0      0 :::8090                 :::*                    LISTEN      12/vela
tcp        0      0 0.0.0.0:51413           0.0.0.0:*               LISTEN      12345/qbittorrent-n
udp        0      0 0.0.0.0:51413           0.0.0.0:*                           12345/qbittorrent-n
tcp        0      0 127.0.0.1:8081          0.0.0.0:*               LISTEN      12345/qbittorrent-n"
grep -q '^ok    port 8090/tcp is held by vela' <<<"$out" || die "vela not named: $out"
fails "port 51413/udp is held by transmissiond" \
	FAKE_SOCKETS="udp        0      0 0.0.0.0:51413           0.0.0.0:*                           77/transmissiond"
fails "port 8081/tcp is open to the network" \
	FAKE_SOCKETS="tcp        0      0 0.0.0.0:8081            0.0.0.0:*               LISTEN      12345/qbittorrent-n"
fails "port 8081/tcp is open to the network" \
	FAKE_SOCKETS="tcp6       0      0 :::8081                 :::*                    LISTEN      12345/qbittorrent-n"
fails "port 8081/tcp is held by nginx" \
	FAKE_SOCKETS="tcp        0      0 127.0.0.1:8081          0.0.0.0:*               LISTEN      5/nginx"
passes "a port that only ends the same" \
	FAKE_SOCKETS="tcp        0      0 0.0.0.0:18090           0.0.0.0:*               LISTEN      5/other"

echo "PASS: nas-check.sh"
