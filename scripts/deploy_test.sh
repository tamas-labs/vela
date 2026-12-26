#!/usr/bin/env bash
# Tests scripts/deploy.sh without a NAS: fake `ssh` and `make` commands on
# PATH run the remote commands with the local /bin/sh in a temporary
# directory and stand in for the build. Run: bash scripts/deploy_test.sh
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
cp "$repo/config.example.yaml" "$work/tree/"
cp -R "$repo/deploy/synology" "$work/tree/deploy/"
nas_dir="$work/nas/apps/vela with space"

# Fake make: "builds" shell scripts that stand in for the arm64 binaries.
cat >"$work/bin/make" <<'EOF'
#!/usr/bin/env bash
[ "$1" = build-arm64 ] || { echo "fake make: unexpected target $*" >&2; exit 2; }
mkdir -p dist
printf '#!/bin/sh\necho "vela fake-%s"\n' "${BUILD_ID:-1}" >dist/vela-linux-arm64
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
chmod +x "$work/bin/make" "$work/bin/ssh"

export PATH="$work/bin:$PATH" SSH_LOG="$work/ssh.log"
deploy() {
	NAS_HOST=nas NAS_USER=admin NAS_DIR="$nas_dir" "$work/tree/scripts/deploy.sh"
}

# 1. Missing variables are reported.
if out="$(env -u NAS_HOST NAS_USER=admin "$work/tree/scripts/deploy.sh" 2>&1)"; then
	fail "deploy.sh without NAS_HOST succeeded"
fi
grep -q "set NAS_HOST" <<<"$out" || fail "no NAS_HOST message: $out"

# 2. First run installs both binaries.
out="$(BUILD_ID=1 deploy 2>&1)" || fail "first run: $out"
for bin in vela vela-dev; do
	[ -x "$nas_dir/$bin" ] || fail "$bin is not installed or not executable"
	[ ! -e "$nas_dir/$bin.new" ] || fail "$bin.new left behind"
done
grep -q "vela fake-1" <<<"$out" || fail "first run did not print the version: $out"
grep -q "architecture: " <<<"$out" || fail "first run did not print the architecture: $out"
[ "$("$nas_dir/vela-dev")" = "vela-dev fake-1" ] || fail "vela-dev has the wrong content"

# The files of deploy/ are copied too, not writable by other users.
for file in scripts/nas-check.sh config.example.yaml \
	deploy/synology/{install.sh,pkg-vela.service,pkg-vela-qbittorrent.conf}; do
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
[ "$("$nas_dir/vela")" = "vela fake-2" ] || fail "second run did not replace vela"
[ "$("$nas_dir/vela-dev")" = "vela-dev fake-2" ] || fail "second run did not replace vela-dev"
mode="$(stat -c %a "$nas_dir/vela")"
[ "$mode" = 755 ] || fail "vela has mode $mode, want 755"

# 4. One SSH connection is shared: every call uses the control socket.
# A logged command can span lines; each call starts with "ssh ".
if grep '^ssh ' "$SSH_LOG" | grep -vq "ControlPath="; then
	fail "an ssh call without the shared connection: $(cat "$SSH_LOG")"
fi

# 5. A missing install directory stops the deploy with a pointer to the README.
if out="$(NAS_HOST=nas NAS_USER=admin NAS_DIR="$work/nas/missing" "$work/tree/scripts/deploy.sh" 2>&1)"; then
	fail "deploy to a missing directory succeeded"
fi
grep -q "deploy/synology/README.md" <<<"$out" || fail "no README pointer: $out"
[ ! -e "$work/nas/missing" ] || fail "the missing directory was created"

echo "PASS: deploy.sh"
