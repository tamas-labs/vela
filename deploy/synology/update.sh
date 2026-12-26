#!/bin/sh
# Switches the vela service to the binary that deploy.sh uploaded as
# vela.new, and back if the new version does not start. deploy.sh runs it:
#
#   sudo sh /volume1/apps/vela/deploy/update.sh
#
# It stops the service, saves the database in data/backup, puts vela.new in
# place, keeps the old binary as vela.prev, and waits for the new version to
# answer. If it does not, the old binary and the saved database go back,
# because an old vela does not open a database that a newer one migrated.
#
# The work runs detached from the terminal and writes to deploy/update.log;
# this script only shows that. So a lost connection or a Ctrl+C cannot leave
# the update halfway.
#
# Exit codes: 0 the new version runs, 1 the old one was kept or put back,
# 2 neither runs.
#
# Environment, for the test: those of common.sh, and
#   NAS_WAIT   seconds to wait for a version to answer (default 30)
set -eu

here="$(dirname "$0")"
# shellcheck source=deploy/synology/common.sh
. "$here/common.sh"
wait="${NAS_WAIT:-30}"
keep=5 # backups
log="$dir/deploy/update.log"
pidfile="$dir/deploy/update.pid"
umask 077 # the log of a failed start is for administrators only

if [ "${1:-}" != detached ]; then
	[ "$(id -u)" = 0 ] || die "run it with sudo: sudo sh $0"
	if running="$(cat "$pidfile" 2>/dev/null)" && kill -0 "$running" 2>/dev/null; then
		die "another update is running (PID $running); it writes to $log"
	fi
	trap '' INT
	: >"$log"
	# A session of its own, so that nothing that ends this one reaches it.
	# Without setsid it still ignores the signals of a lost terminal.
	detach="$(command -v setsid || true)"
	$detach sh "$0" detached >"$log" 2>&1 </dev/null &
	worker=$!
	shown=0
	show() {
		lines="$(wc -l <"$log")"
		[ "$lines" -le "$shown" ] || sed -n "$((shown + 1)),${lines}p" "$log"
		shown="$lines"
	}
	while kill -0 "$worker" 2>/dev/null; do
		show
		sleep 1
	done
	code=0
	wait "$worker" || code=$?
	show
	exit "$code"
fi

trap '' HUP INT TERM
trap 'rm -f "$pidfile"' EXIT
echo $$ >"$pidfile"
cd "$dir"

# as_vela runs a command as the vela user. It owns the database, and what
# root does in its directory could be led elsewhere with a symbolic link.
as_vela() {
	sudo -u vela "$@"
}

version_of() {
	as_vela "$dir/$1" --version | sed -n 's/^vela //p'
}

# give_up starts the old version again, for a failure before the switch.
give_up() {
	systemctl start "$service" || true
	die "$*; vela $old was started again"
}

# save_database copies the database to the backup $1. After a clean stop
# vela.db is complete on its own; after a crash its -wal file belongs to it.
save_database() {
	# shellcheck disable=SC2016 # expanded by the shell of the vela user
	as_vela sh -c '
		set -e
		mkdir -p "${2%/*}"
		[ ! -f "$1-wal" ] || cp -p "$1-wal" "$2-wal"
		cp -p "$1" "$2.tmp"
		mv -f "$2.tmp" "$2"
	' sh "$db" "$1"
}

# restore_database puts the backup $1 back. Without one there was no
# database before the update, so the one of the new version goes.
restore_database() {
	# shellcheck disable=SC2016 # expanded by the shell of the vela user
	as_vela sh -c '
		set -e
		if [ -z "$2" ]; then
			rm -f "$1" "$1-wal" "$1-shm"
			exit
		fi
		cp -p "$2" "$1.restore"
		rm -f "$1-wal" "$1-shm"
		[ ! -f "$2-wal" ] || cp -p "$2-wal" "$1-wal"
		mv -f "$1.restore" "$1"
	' sh "$db" "$1"
}

# prune_backups deletes the oldest backups, by the time in their names; the
# backup $1, just made, always stays.
prune_backups() {
	# shellcheck disable=SC2016 # expanded by the shell of the vela user
	as_vela sh -c '
		cd "${1%/*}" || exit
		ls | sed -n "s/^vela-.*-\([0-9]\{8\}-[0-9]\{6\}\)\.db\$/\1 &/p" | sort -r | cut -d " " -f 2 |
			grep -vxF "${1##*/}" | tail -n "+$2" |
			while read -r old; do rm -f "$old" "$old-wal"; done
	' sh "$1" "$keep"
}

log_size() {
	if [ -f "$daemon_log" ]; then wc -c <"$daemon_log"; else echo 0; fi
}

# show_start prints what the new version logged since it was started.
show_start() {
	if [ -f "$daemon_log" ]; then
		[ "$(log_size)" -ge "$log_start" ] || log_start=0 # rotated since
		echo "--- the end of $daemon_log:"
		tail -c "+$((log_start + 1))" "$daemon_log" | tail -n 20
	fi
	echo "--- the journal of $service:"
	journalctl -u "$service" --since "$started" -n 20 --no-pager || true
	echo "---"
}

roll_back() {
	systemctl stop "$service" || true
	mv -f vela.prev vela || return
	restore_database "$backup" || return
	systemctl start "$service" || true
	wait_for_health "$wait" "$old"
}

[ -f "$config" ] || die "$config is missing"
[ -f vela.new ] || die "$dir/vela.new is missing; run scripts/deploy.sh on the development machine"
new="$(version_of vela.new)"
[ -n "$new" ] || die "vela.new does not run; vela was not touched"
old="$(version_of vela)"
refuse_outside_vela
data="$(config_value DataDir "$dir/data")"
db="$data/vela.db"
daemon_log="$(config_value LogFile "")"

echo "==> stopping vela ${old:-of an unknown version}"
systemctl stop "$service" || give_up "the service does not stop"

backup=
if [ -f "$db" ]; then
	name="$(printf %s "${old:-unknown}" | tr -c 'A-Za-z0-9._-' _)"
	backup="$data/backup/vela-$name-$(date +%Y%m%d-%H%M%S).db"
	echo "==> saving the database to $backup"
	save_database "$backup" || give_up "the database cannot be saved"
	prune_backups "$backup" || echo "update: the old backups cannot be deleted" >&2
fi

echo "==> starting vela $new"
log_start="$(log_size)"
started="$(date '+%Y-%m-%d %H:%M:%S')"
# A link, not a rename: there is a vela at every moment, also if the power
# goes out.
{ rm -f vela.prev && ln vela vela.prev && mv -f vela.new vela; } || give_up "the binary cannot be replaced"
systemctl start "$service" || true
if wait_for_health "$wait" "$new"; then
	echo "==> done: vela $new runs; the old binary is vela.prev"
	exit 0
fi

echo "update: vela $new does not answer after $wait seconds; its log:" >&2
show_start
echo "==> rolling back to vela ${old:-of an unknown version}"
if roll_back; then
	echo "update: vela $new did not start; ${old:-the old version} runs again, with its database" >&2
	exit 1
fi
echo "update: THE ROLLBACK FAILED TOO, vela does not run." >&2
echo "update: the saved database: ${backup:-none, there was no database}" >&2
echo "update: see sudo journalctl -u pkg-vela -n 50, and the rollback by hand in deploy/synology/README.md" >&2
exit 2
