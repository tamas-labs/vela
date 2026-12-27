#!/usr/bin/env bash
# Tests scripts/deploy.sh and deploy/synology/update.sh without a NAS: fake
# `ssh` and `make` commands on PATH run the remote commands with the local
# /bin/sh in a temporary directory and stand in for the build, and fake
# `sudo`, `systemctl`, `curl` and others stand in for the system of the NAS.
# Run: bash scripts/deploy_test.sh
set -euo pipefail

repo="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

# A copy of the repository's script in a scratch tree, so the fake build
# writes its dist/ there.
mkdir -p "$work/tree/scripts" "$work/tree/deploy" "$work/bin" "$work/nas/apps/vela with space"
cp "$repo/scripts/deploy.sh" "$repo/scripts/nas-check.sh" "$work/tree/scripts/"
# pin_qbt pins a fake qbittorrent-nox: its version, then what --version prints
# and its exit code. Fake curl downloads it from $QBT_DOWNLOAD.
export QBT_DOWNLOAD="$work/qbittorrent-nox"
pin_qbt() {
	printf '#!/bin/sh\n# %s\necho "qBittorrent v%s"\nexit %s\n' "$1" "$1" "${2:-0}" >"$QBT_DOWNLOAD"
	printf 'QBT_VERSION=%s\nQBT_RELEASE=release-%s\nQBT_SHA256_ARM64=%s\n' "$1" "$1" \
		"$(sha256sum <"$QBT_DOWNLOAD" | cut -d' ' -f1)" >"$work/tree/scripts/qbt-version.sh"
}
pin_qbt 1.0
cp -R "$repo/deploy/synology" "$work/tree/deploy/"
nas_dir="$work/nas/apps/vela with space"

# The fake vela, after a first line that sets kind and version: good; norun,
# which fails even with --version; broken, which migrates the database and
# then exits with an error; or wrong, which answers with another version.
cat >"$work/vela.sh" <<'EOF'
[ "$kind" != norun ] || { echo "Exec format error" >&2; exit 126; }
if [ "$1" = --version ]; then echo "vela $version"; exit; fi
echo "starting $version" >>"$LOG"
if [ "$kind" = broken ]; then
	echo "migrated by $version" >>"$DB"
	echo "leftover" >"$DB-wal"
	echo "exiting with an error $version" >>"$LOG"
	exit 1
fi
# Like the real one, an old version does not open a newer database.
if grep -q migrated "$DB"; then echo "schema is newer" >>"$LOG"; exit 1; fi
[ "$kind" != wrong ] || version=other
echo "$version" >"$RUNNING"
EOF
export VELA_BODY="$work/vela.sh"

# Fake make: "builds" shell scripts that stand in for the arm64 binaries.
cat >"$work/bin/make" <<'EOF'
#!/usr/bin/env bash
[ "$1" = build-arm64 ] || { echo "fake make: unexpected target $*" >&2; exit 2; }
mkdir -p dist
{
	printf '#!/bin/sh\nkind=%s version=fake-%s\n' "${BUILD_KIND:-good}" "${BUILD_ID:-1}"
	cat "$VELA_BODY"
} >dist/vela-linux-arm64
printf '#!/bin/sh\necho "vela-dev fake-%s"\n' "${BUILD_ID:-1}" >dist/vela-dev-linux-arm64
EOF

# Fake ssh: skips the options and the target, then runs the command string
# with /bin/sh, like a login shell on the NAS would. Logs each call.
cat >"$work/bin/ssh" <<'EOF'
#!/usr/bin/env bash
echo "ssh $*" >>"$SSH_LOG"
while [ $# -gt 0 ]; do
	case "$1" in
		-O) exit 0 ;; # control commands: nothing to stop
		-p | -o) shift 2 ;;
		-*) shift ;;
		*) break ;;
	esac
done
[ "$1" = "admin@nas" ] || { echo "fake ssh: unexpected target $1" >&2; exit 2; }
shift
exec /bin/sh -c "$*"
EOF

# The system of the NAS. The service runs while $RUNNING exists, with the
# version that is in it.
cat >"$work/bin/sudo" <<'EOF'
#!/bin/sh
echo "sudo $*" >>"$CALLS"
if [ "$1" = -u ]; then
	[ "$2" = vela ] || { echo "fake sudo: unexpected user $2" >&2; exit 2; }
	shift 2
fi
exec "$@"
EOF
printf '#!/bin/sh\necho 0\n' >"$work/bin/id"
cat >"$work/bin/systemctl" <<'EOF'
#!/bin/sh
case "$*" in
"show -p MainPID pkg-vela.service") echo "MainPID=0" ;;
"stop pkg-vela.service")
	echo stop >>"$CALLS"
	# The connection is lost right here: a signal to every process of the
	# terminal.
	if [ -s "${FAKE_HANGUP:-}" ]; then
		env kill "-$FAKE_SIGNAL" -- "-$(cat "$FAKE_HANGUP")"
		: >"$FAKE_HANGUP"
	fi
	[ -z "${FAKE_NO_STOP:-}" ] || exit 1
	rm -f "$RUNNING"
	;;
"start pkg-vela.service")
	echo start >>"$CALLS"
	[ -n "${FAKE_NO_START:-}" ] || "$NAS_DIR/vela" --config config.yaml || true
	;;
"is-active pkg-vela.service") [ -f "$RUNNING" ] ;;
*) echo "fake systemctl: unexpected arguments $*" >&2; exit 2 ;;
esac
EOF
cat >"$work/bin/curl" <<'EOF'
#!/bin/sh
for url; do :; done
case "$url" in
https://github.com/userdocs/qbittorrent-nox-static/releases/download/*/aarch64-qbittorrent-nox)
	echo "$url" >>"$DOWNLOADS"
	while [ "$1" != -o ]; do shift; done
	exec cp "$QBT_DOWNLOAD" "$2"
	;;
esac
version="$(cat "$RUNNING" 2>/dev/null)" || exit 7
echo "{\"status\":\"ok\",\"uptimeSeconds\":1,\"version\":\"$version\"}"
EOF
printf '#!/bin/sh\necho "fake journal"\n' >"$work/bin/journalctl"
# A second goes by at every call, so that every backup has its own name.
cat >"$work/bin/date" <<'EOF'
#!/bin/sh
echo x >>"$CLOCK"
exec /bin/date -u -d "@$((1800000000 + $(wc -l <"$CLOCK")))" "$@"
EOF
printf '#!/bin/sh\nexec /bin/sleep 0.05\n' >"$work/bin/sleep"
chmod +x "$work/bin/"*

export PATH="$work/bin:$PATH" SSH_LOG="$work/ssh.log" CALLS="$work/calls" CLOCK="$work/clock" RUNNING="$work/running"
export DOWNLOADS="$work/downloads"
: >"$DOWNLOADS"
export NAS_UNITS="$work/nas/units" NAS_PROC="$work/nas/proc" NAS_WAIT=3
mkdir -p "$NAS_UNITS" "$NAS_PROC"
deploy() {
	NAS_HOST=nas NAS_USER=admin NAS_DIR="$nas_dir" "$work/tree/scripts/deploy.sh"
}

# 1. Missing variables are reported.
if out="$(env -u NAS_HOST NAS_USER=admin "$work/tree/scripts/deploy.sh" 2>&1)"; then
	fail "deploy.sh without NAS_HOST succeeded"
fi
grep -q "set NAS_HOST" <<<"$out" || fail "no NAS_HOST message: $out"

# 2. The first run installs both binaries. Without the service it needs no
# sudo, and says what is missing.
out="$(BUILD_ID=1 deploy 2>&1)" || fail "first run: $out"
for bin in vela vela-dev; do
	[ -x "$nas_dir/$bin" ] || fail "$bin is not installed or not executable"
	[ ! -e "$nas_dir/$bin.new" ] || fail "$bin.new left behind"
done
grep -q "vela fake-1" <<<"$out" || fail "first run did not print the version: $out"
grep -q "architecture: " <<<"$out" || fail "first run did not print the architecture: $out"
grep -q "deploy/install.sh" <<<"$out" || fail "first run does not mention install.sh: $out"
[ ! -e "$CALLS" ] || fail "first run without the service used sudo: $(cat "$CALLS")"
[ "$("$nas_dir/vela-dev")" = "vela-dev fake-1" ] || fail "vela-dev has the wrong content"

# The files of deploy/ are copied too, not writable by other users.
for file in scripts/nas-check.sh \
	deploy/synology/{config.example.yaml,common.sh,install.sh,install-qbt.sh,update.sh,pkg-vela.service,pkg-vela-qbittorrent.conf,pkg-vela-qbt.service}; do
	copy="$nas_dir/deploy/${file##*/}"
	cmp -s "$repo/$file" "$copy" || fail "$file is not copied to deploy/"
	mode="$(stat -c %a "$copy")"
	[ "$mode" = 644 ] || fail "$copy has mode $mode, want 644"
done
[ "$(stat -c %a "$nas_dir/deploy")" = 755 ] || fail "deploy/ does not have mode 755"
[ -z "$(find "$nas_dir" -name '*.new')" ] || fail "a .new file left behind"
[ ! -e "$nas_dir/config.yaml" ] || fail "deploy.sh created config.yaml"

# 3. A second run replaces them, also while the old binary is open.
exec 3<"$nas_dir/vela"
out="$(BUILD_ID=2 deploy 2>&1)" || fail "second run: $out"
exec 3<&-
[ "$("$nas_dir/vela" --version)" = "vela fake-2" ] || fail "second run did not replace vela"
[ "$("$nas_dir/vela-dev")" = "vela-dev fake-2" ] || fail "second run did not replace vela-dev"
mode="$(stat -c %a "$nas_dir/vela")"
[ "$mode" = 755 ] || fail "vela has mode $mode, want 755"

# From here the service is installed and runs version 2.
sed "s|/volume1/apps/vela|$nas_dir|g" "$repo/deploy/synology/pkg-vela.service" >"$NAS_UNITS/pkg-vela.service"
data="$nas_dir/my data"
mkdir "$data" "$nas_dir/logs"
export DB="$data/vela.db" LOG="$nas_dir/logs/vela.log"
cat >"$nas_dir/config.yaml" <<EOF
DataDir: "$data"  # not the default
LogFile: $LOG
EOF
cp "$nas_dir/config.yaml" "$work/config.yaml"
echo "torrents" >"$DB"
chmod 640 "$DB"
echo "line before the update" >"$LOG"
echo fake-2 >"$RUNNING"

# runs checks which version runs, with an untouched database: the case, then
# the version.
runs() {
	[ "$(cat "$RUNNING" 2>/dev/null)" = "$2" ] || fail "$1: '$(cat "$RUNNING" 2>/dev/null)' runs, want $2"
	[ "$("$nas_dir/vela" --version)" = "vela $2" ] || fail "$1: the binary is not $2"
	[ "$(cat "$DB")" = torrents ] || fail "$1: the database is not the old one: $(cat "$DB")"
	[ "$(stat -c %a "$DB")" = 640 ] || fail "$1: the database has mode $(stat -c %a "$DB"), want 640"
	[ ! -e "$DB-wal" ] || fail "$1: a -wal file of the other version is left"
	cmp -s "$work/config.yaml" "$nas_dir/config.yaml" || fail "$1: config.yaml changed"
	[ ! -e "$nas_dir/deploy/update.pid" ] || fail "$1: update.pid left behind"
}
# failed_deploy checks that a deploy fails with an exit code: the case, then
# the code. It leaves the output in out.
failed_deploy() {
	: >"$CALLS"
	local code=0
	out="$(deploy 2>&1)" || code=$?
	[ "$code" = "$2" ] || fail "$1: exit code $code, want $2: $out"
}
# backups lists the backups, the oldest first.
backups() { find "$data/backup" -name 'vela-*.db' -printf '%f\n' | sort -t- -k4; }

# 4. An update: stopped, saved, switched and started, in one sudo step.
: >"$CALLS"
out="$(BUILD_ID=3 deploy 2>&1)" || fail "update: $out"
runs update fake-3
[ "$("$nas_dir/vela.prev" --version)" = "vela fake-2" ] || fail "vela.prev is not the old version"
[ "$("$nas_dir/vela-dev")" = "vela-dev fake-3" ] || fail "the update did not replace vela-dev"
[ -z "$(find "$nas_dir" -name '*.new')" ] || fail "update: a .new file left behind"
[ "$(grep -E '^(stop|start)$' "$CALLS" | tr '\n' ' ')" = "stop start " ] || fail "update: calls: $(cat "$CALLS")"
[ "$(grep -c '^sudo env' "$CALLS")" = 1 ] || fail "update: not one sudo step: $(cat "$CALLS")"
[[ "$(backups)" =~ ^vela-fake-2-[0-9]{8}-[0-9]{6}\.db$ ]] || fail "update: backups: $(backups)"
[ "$(cat "$data/backup/"*.db)" = torrents ] || fail "the backup is not the database"
grep -q '"version":"fake-3"' <<<"$out" || fail "the health is not printed: $out"
grep -qE "^ssh .* -t admin@nas .*update\.sh" "$SSH_LOG" || fail "update.sh got no terminal"

# 5. A version that does not even print its version: the service is not touched.
BUILD_ID=4 BUILD_KIND=norun failed_deploy "norun" 1
runs norun fake-3
[ ! -s "$CALLS" ] || fail "norun: it used sudo: $(cat "$CALLS")"
[ ! -e "$nas_dir/vela.new" ] || fail "norun: vela.new left behind"

# 6. A version that migrates the database, then does not start: the old one
# goes back with its database, and the log of the failure is shown. vela-dev
# stays, as it could migrate the database too.
BUILD_ID=5 BUILD_KIND=broken failed_deploy "broken" 1
runs broken fake-3
grep -q "exiting with an error fake-5" <<<"$out" || fail "broken: the log is not shown: $out"
grep -q "fake journal" <<<"$out" || fail "broken: the journal is not shown: $out"
if grep -q "line before the update" <<<"$out"; then fail "broken: older log lines are shown: $out"; fi
grep -q "fake-3 runs again" <<<"$out" || fail "broken: no message of the rollback: $out"
[ "$("$nas_dir/vela-dev")" = "vela-dev fake-3" ] || fail "broken: vela-dev was replaced"

BUILD_ID=5 BUILD_KIND=wrong failed_deploy "another version answers" 1
runs "another version answers" fake-3

# 7. After a crash the -wal file is a part of the backup, and comes back.
echo "from the crash" >"$DB-wal"
BUILD_ID=6 BUILD_KIND=broken failed_deploy "broken after a crash" 1
[ "$(cat "$DB-wal")" = "from the crash" ] || fail "the -wal file did not come back"
rm "$DB-wal"
runs "broken after a crash" fake-3

# 8. If the old version does not start either, that is said, with the backup.
BUILD_ID=7 FAKE_NO_START=1 failed_deploy "no start" 2
grep -q "THE ROLLBACK FAILED TOO" <<<"$out" || fail "no start: $out"
grep -qF "saved database: $data/backup/$(backups | tail -n 1)" <<<"$out" || fail "no start: no path of the backup: $out"
[ "$("$nas_dir/vela" --version)" = "vela fake-3" ] || fail "no start: the binary is not the old one"

# 9. A failure before the switch starts the old version again.
echo fake-3 >"$RUNNING"
BUILD_ID=8 FAKE_NO_STOP=1 failed_deploy "no stop" 1
runs "no stop" fake-3
mv "$data/backup" "$work/backup"
echo "in the way" >"$data/backup"
BUILD_ID=8 failed_deploy "no backup" 1
grep -q "cannot be saved" <<<"$out" || fail "no backup: $out"
runs "no backup" fake-3
rm "$data/backup"
mv "$work/backup" "$data/backup"

# 10. A vela outside the service, or another update, stops it before that.
mkdir "$NAS_PROC/4321"
echo vela >"$NAS_PROC/4321/comm"
BUILD_ID=8 failed_deploy "vela by hand" 1
grep -q "kill -INT 4321" <<<"$out" || fail "vela by hand: $out"
if grep -qx stop "$CALLS"; then fail "vela by hand: the service was stopped"; fi
rm -r "$NAS_PROC/4321"
echo $$ >"$nas_dir/deploy/update.pid"
BUILD_ID=8 failed_deploy "two updates" 1
grep -q "another update is running" <<<"$out" || fail "two updates: $out"
if grep -qx stop "$CALLS"; then fail "two updates: the service was stopped"; fi
rm "$nas_dir/deploy/update.pid"

# 11. The last five backups stay, whatever version they are of, with the
# newest among them.
for id in 9 10 11 12; do
	out="$(BUILD_ID=$id deploy 2>&1)" || fail "update to $id: $out"
	[ "$(backups | wc -l)" -le 5 ] || fail "update to $id: more than 5 backups: $(backups)"
done
runs "many updates" fake-12
[ "$(backups | wc -l)" = 5 ] || fail "not 5 backups: $(backups)"
[[ "$(backups | tail -n 1)" == vela-fake-11-* ]] || fail "the newest backup is not the last: $(backups)"
[ -z "$(find "$data/backup" -name '*-wal')" ] || fail "the -wal file of a deleted backup is left"

# 12. A lost connection as the service stops: the part of update.sh that
# shows the output dies with everything of its session, by the SIGHUP of the
# terminal or, as sudo may do, a SIGKILL. The update goes on to its end.
cat >"$work/bin/update-until-hangup" <<'EOF'
#!/bin/sh
echo $$ >"$FAKE_HANGUP"
exec sh "$NAS_DIR/deploy/update.sh"
EOF
chmod +x "$work/bin/update-until-hangup"
export FAKE_HANGUP="$work/front.pid" FAKE_SIGNAL
while read -r kind FAKE_SIGNAL want; do
	{
		printf '#!/bin/sh\nkind=%s version=fake-13-%s\n' "$kind" "$kind"
		cat "$VELA_BODY"
	} >"$nas_dir/vela.new"
	chmod +x "$nas_dir/vela.new"
	code=0
	NAS_DIR="$nas_dir" bash -c 'setsid update-until-hangup; exit $?' >/dev/null 2>&1 </dev/null || code=$?
	[ "$code" = "$want" ] || fail "hangup, $kind: exit code $code, want $want"
	for _ in $(seq 200); do
		[ -e "$nas_dir/deploy/update.pid" ] || break
		/bin/sleep 0.05
	done
	runs "hangup, $kind" fake-13-good
done <<'EOS'
good HUP 129
broken KILL 137
EOS
unset FAKE_HANGUP
grep -q "fake-13-good runs again" "$nas_dir/deploy/update.log" || fail "hangup: $(cat "$nas_dir/deploy/update.log")"

# 13. One SSH connection is shared: every call uses the control socket.
# A logged command can span lines; each call starts with "ssh ".
if grep '^ssh ' "$SSH_LOG" | grep -vq "ControlPath="; then
	fail "an ssh call without the shared connection: $(cat "$SSH_LOG")"
fi

# 14. A missing install directory stops the deploy with a pointer to the README.
if out="$(NAS_HOST=nas NAS_USER=admin NAS_DIR="$work/nas/missing" "$work/tree/scripts/deploy.sh" 2>&1)"; then
	fail "deploy to a missing directory succeeded"
fi
grep -q "deploy/synology/README.md" <<<"$out" || fail "no README pointer: $out"
[ ! -e "$work/nas/missing" ] || fail "the missing directory was created"

# 15. qbittorrent-nox: the first run above downloaded and installed the pinned
# version, and the later ones left it alone.
qbt="$nas_dir/qbittorrent-nox"
downloads() { wc -l <"$DOWNLOADS"; }
[ "$(cat "$DOWNLOADS")" = https://github.com/userdocs/qbittorrent-nox-static/releases/download/release-1.0/aarch64-qbittorrent-nox ] ||
	fail "qbittorrent-nox was not downloaded exactly once: $(cat "$DOWNLOADS")"
[ "$("$qbt")" = "qBittorrent v1.0" ] || fail "qbittorrent-nox is not installed"
[ "$(stat -c %a "$qbt")" = 755 ] || fail "qbittorrent-nox has mode $(stat -c %a "$qbt"), want 755"

# Missing on the NAS only, it is uploaded without another download.
rm "$qbt"
out="$(BUILD_ID=20 deploy 2>&1)" || fail "qbittorrent-nox missing: $out"
[ -x "$qbt" ] || fail "a missing qbittorrent-nox was not uploaded"
[ "$(downloads)" = 1 ] || fail "qbittorrent-nox was downloaded again"
if grep -q "pkg-vela-qbt" <<<"$out"; then fail "a restart of a service that is not there: $out"; fi

# A new pinned version replaces it; a running service must be restarted.
touch "$NAS_UNITS/pkg-vela-qbt.service"
pin_qbt 1.1
out="$(BUILD_ID=21 deploy 2>&1)" || fail "new qbittorrent-nox: $out"
[ "$("$qbt")" = "qBittorrent v1.1" ] || fail "the new qbittorrent-nox is not installed"
grep -q "restart pkg-vela-qbt" <<<"$out" || fail "no word of the restart: $out"
runs "new qbittorrent-nox" fake-21

# A download with another checksum, or a binary that does not run on the NAS,
# stops the deploy before it changes anything.
pin_qbt 1.2
echo "# not what was pinned" >>"$QBT_DOWNLOAD"
BUILD_ID=22 failed_deploy "wrong checksum" 1
grep -q "checksum" <<<"$out" || fail "wrong checksum: $out"
[ -z "$(find "$work/tree/dist" -name '*1.2*')" ] || fail "wrong checksum: the file was kept"
pin_qbt 1.3 126
BUILD_ID=22 failed_deploy "qbittorrent-nox does not run" 1
grep -q "qbittorrent-nox does not run" <<<"$out" || fail "qbittorrent-nox does not run: $out"
[ "$("$qbt")" = "qBittorrent v1.1" ] || fail "the old qbittorrent-nox was not kept"
[ -z "$(find "$nas_dir" -name '*.new')" ] || fail "qbittorrent-nox: a .new file left behind"
runs "bad qbittorrent-nox" fake-21

# The real pin is complete.
(
	. "$repo/scripts/qbt-version.sh"
	[[ "$QBT_VERSION" =~ ^5\.[0-9]+\.[0-9]+$ ]] || fail "QBT_VERSION $QBT_VERSION is not a stable version"
	[[ "$QBT_RELEASE" == "release-${QBT_VERSION}_v"* ]] || fail "QBT_RELEASE $QBT_RELEASE is not of $QBT_VERSION"
	[[ "$QBT_SHA256_ARM64" =~ ^[0-9a-f]{64}$ ]] || fail "QBT_SHA256_ARM64 is not a checksum"
	[[ "$QBT_SHA256_AMD64" =~ ^[0-9a-f]{64}$ ]] || fail "QBT_SHA256_AMD64 is not a checksum"
)

echo "PASS: deploy.sh and update.sh"
