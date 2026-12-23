#!/bin/sh
# Backpocket launcher, version 2. /etc/rc.local starts it in the background at the end of boot:
#   [ -x /data/backpocket/start.sh ] && ( /data/backpocket/start.sh >/dev/null 2>&1 & ) # backpocket
#
# It runs "backpocket serve" and starts it again when it exits, with guards, so that a broken Backpocket leaves a
# working stock router behind. Backpocket never reboots the router. Files in the folder (internal/layout):
#
# - DISABLE or STOP present: do nothing. DISABLE is the off switch (the owner's, or the boot guard's with its reason
#   inside); STOP is written by uninstall. "backpocket hook install" (Install, Repair) clears both.
# - Boot guard: failed-boots counts the boots in a row in which Backpocket never got healthy (the daemon clears it
#   once it serves its page and finished its start-up). At 3, this boot creates DISABLE and runs nothing.
# - If the owner left the tunnel on, the kill switch is armed at once (IPv4 and IPv6), before the daemon is ready.
# - After the firmware's boot marker the daemon runs. After an exit the launcher waits 5 s, doubling up to 60 s; a
#   run of 10 minutes or more starts again from 5 s.
# - Crash guard: 5 failed exits (non-zero) within 2 minutes. An update the updater swapped in (pending-update, until
#   the new build gets healthy) gets 5 failed starts in any time, then it is rolled back to the .prev build
#   (rolled-back says why) and the launcher goes on. Otherwise the launcher stops until the next boot (stopped says
#   why) and this boot counts as failed.
DIR=${BACKPOCKET_DIR:-/data/backpocket}       # the overrides are for tests
UPTIME=${BACKPOCKET_UPTIME:-/proc/uptime}
BOOT_DONE=${BACKPOCKET_BOOT_DONE:-/tmp/zte_boot_done}
BIN=$DIR/backpocket
LOG=$DIR/serve.log

[ -e "$DIR/DISABLE" ] && exit 0
[ -e "$DIR/STOP" ] && exit 0

now() { cut -d. -f1 "$UPTIME"; }
log() { echo "start.sh: $(date '+%Y/%m/%d %H:%M:%S') uptime=$(cut -d' ' -f1 "$UPTIME") $*" >>"$LOG"; }

if [ -f "$LOG" ] && [ "$(wc -c <"$LOG")" -gt 524288 ]; then
	tail -n 200 "$LOG" >"$LOG.tmp" && mv "$LOG.tmp" "$LOG"
fi

log "boot hook"
boots=$(cat "$DIR/failed-boots" 2>/dev/null)
case "$boots" in '' | *[!0-9]*) boots=0 ;; esac
if [ "$boots" -ge 3 ]; then
	echo "failed-boots=$boots at=$(date +%s)" >"$DIR/DISABLE"
	log "boot guard: Backpocket never got healthy in the last $boots boots; DISABLE created, the router runs as stock"
	exit 0
fi

if grep -q '"enabled": *true' "$DIR/state.json" 2>/dev/null; then
	# The same rules the daemon keeps (tunnel.armKill), which adopts them as they
	# are: LAN IPv4 unreachable, and LAN IPv6 too (the operator gives LAN clients
	# global IPv6, and none of it may be forwarded while the tunnel is on).
	ip rule show | grep -q '^91:' || ip rule add iif br-lan unreachable pref 91
	ip -6 rule show | grep -q '^91:' || ip -6 rule add iif br-lan unreachable pref 91
	log "tunnel was on: kill switch armed early (IPv4 and IPv6)"
fi

i=0
while [ "$(cat "$BOOT_DONE" 2>/dev/null)" != "1" ] && [ "$i" -lt 150 ]; do
	sleep 2
	i=$((i + 1))
done
log "firmware boot done (waited $((i * 2)) s)"

# This boot counts as failed until the daemon gets healthy and clears it.
echo $((boots + 1)) >"$DIR/failed-boots"

delay=5
fails=""  # uptimes of the last failed exits, at most 5
pending=0 # failed starts of a pending update
while :; do
	if [ -e "$DIR/DISABLE" ] || [ -e "$DIR/STOP" ]; then
		log "DISABLE or STOP found, launcher stops"
		break
	fi
	if [ ! -x "$BIN" ]; then
		log "no $BIN, launcher stops"
		break
	fi
	start=$(now)
	"$BIN" serve -dir "$DIR" >>"$LOG" 2>&1
	code=$?
	end=$(now)
	if [ -e "$DIR/STOP" ]; then
		log "backpocket exited with $code, STOP found, launcher stops"
		break
	fi
	[ $((end - start)) -ge 600 ] && delay=5
	if [ "$code" -ne 0 ]; then
		# shellcheck disable=SC2086 # the list is meant to split into words
		set -- $fails "$end"
		[ $# -gt 5 ] && shift $(($# - 5))
		fails="$*"
		update=""
		if [ -e "$DIR/pending-update" ] && [ -e "$BIN.prev" ]; then
			update=$(cat "$DIR/pending-update")
			pending=$((pending + 1))
		fi
		if [ -n "$update" ] && [ "$pending" -ge 5 ]; then
			if mv -f "$BIN.prev" "$BIN"; then
				[ -e "$DIR/start.sh.prev" ] && mv -f "$DIR/start.sh.prev" "$DIR/start.sh"
				echo "$update at=$(date +%s) code=$code" >"$DIR/rolled-back"
				rm -f "$DIR/pending-update"
				log "the update ($update) failed to start 5 times (last exit $code): rolled back to the previous build"
				fails="" pending=0 delay=5
			fi
		elif [ -z "$update" ] && [ $# -eq 5 ] && [ $((end - $1)) -le 120 ]; then
			echo "at=$(date +%s) code=$code" >"$DIR/stopped"
			echo $((boots + 1)) >"$DIR/failed-boots"
			log "crash guard: backpocket exited 5 times within 2 minutes (last exit $code); no restarts until the next boot"
			break
		fi
	fi
	log "backpocket exited with $code after $((end - start)) s, starting again in $delay s"
	sleep "$delay"
	delay=$((delay * 2))
	[ "$delay" -gt 60 ] && delay=60
done
