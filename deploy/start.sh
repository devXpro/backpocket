#!/bin/sh
# Backpocket launcher, version 2. /etc/rc.local starts it in the background at the end of boot:
#   [ -x /data/backpocket/start.sh ] && ( /data/backpocket/start.sh >/dev/null 2>&1 & ) # backpocket
#
# It runs "backpocket serve" and starts it again when it exits, with guards, so that a broken Backpocket leaves a
# working stock router behind. Backpocket never reboots the router. The launcher is never updated over the air:
# Backpocket Setup places it. Its files are named in internal/layout:
#
# - DISABLE or STOP in the folder: do nothing. DISABLE is the off switch (the owner's, or the boot guard's with its
#   reason inside); STOP is written by uninstall. "backpocket hook install" (Install, Repair) clears both.
# - The daemon leaves two markers in /tmp for this boot: backpocket-applied once it applied the saved state (the
#   tunnel), backpocket-healthy once it serves its page and finished its start-up.
# - A boot counts as failed (failed-boots) when the daemon ran and exited with an error without ever getting healthy
#   in it; a healthy start clears the count. A power cut never counts.
# - Boot guard: at 3 failed boots in a row, a pending update is rolled back to its .prev build and the launcher goes
#   on; with nothing to roll back to, DISABLE is created and the router runs as stock.
# - If the owner left the tunnel on, the kill switch is armed at once (IPv4 and IPv6), before the daemon is ready.
# - After the firmware's boot marker the daemon runs. After an exit the launcher waits 5 s, doubling up to 60 s; a
#   run of 10 minutes or more starts again from 5 s.
# - An update the updater swapped in (pending-update, until the new build has run healthy for 5 minutes) gets 5 failed
#   starts, counted across boots in pending-fails; then it is rolled back to the .prev build (rolled-back says why)
#   and the launcher goes on.
# - Crash guard: 5 failed exits within 2 minutes, or 5 in this boot without the daemon ever getting healthy, and the
#   launcher gives up until the next boot (stopped says why). Giving up also removes the kill switch armed early,
#   unless the daemon applied the tunnel in this boot: a broken Backpocket must not hold the LAN with nothing left
#   to release it.
DIR=${BACKPOCKET_DIR:-/data/backpocket} # the overrides are for tests
UPTIME=${BACKPOCKET_UPTIME:-/proc/uptime}
BOOT_DONE=${BACKPOCKET_BOOT_DONE:-/tmp/zte_boot_done}
APPLIED=${BACKPOCKET_APPLIED:-/tmp/backpocket-applied}
HEALTHY=${BACKPOCKET_HEALTHY:-/tmp/backpocket-healthy}
BIN=$DIR/backpocket
LOG=$DIR/serve.log

[ -e "$DIR/DISABLE" ] && exit 0
[ -e "$DIR/STOP" ] && exit 0

now() { cut -d. -f1 "$UPTIME"; }
log() { echo "start.sh: $(date '+%Y/%m/%d %H:%M:%S') uptime=$(cut -d' ' -f1 "$UPTIME") $*" >>"$LOG"; }
count() { # a counter file's number, 0 when it is missing or garbled
	c=$(cat "$DIR/$1" 2>/dev/null)
	case "$c" in '' | *[!0-9]*) c=0 ;; esac
	echo "$c"
}

# rollback NOTE: put the previous build back, when an update is pending and its .prev is there.
rollback() {
	[ -e "$DIR/pending-update" ] && [ -e "$BIN.prev" ] || return 1
	update=$(cat "$DIR/pending-update")
	mv -f "$BIN.prev" "$BIN" || return 1
	echo "$update at=$(date +%s) $1" >"$DIR/rolled-back"
	rm -f "$DIR/pending-update" "$DIR/pending-fails" "$DIR/failed-boots" "$HEALTHY"
	log "the update ($update) did not start ($1): rolled back to the previous build"
}

# release: the launcher gives up. The kill switch it armed early would hold the LAN with nothing left to release it,
# so it goes, unless the daemon applied the tunnel in this boot (then the rules are the daemon's, as the owner chose).
release() {
	[ "$armed" = 1 ] || return 0
	if [ -e "$APPLIED" ]; then
		log "the daemon applied the tunnel in this boot: its kill switch stays"
		return 0
	fi
	i=0
	while [ "$i" -lt 8 ] && ip rule show | grep -q '^91:'; do
		ip rule del pref 91
		i=$((i + 1))
	done
	i=0
	while [ "$i" -lt 8 ] && ip -6 rule show | grep -q '^91:'; do
		ip -6 rule del pref 91
		i=$((i + 1))
	done
	log "the daemon never applied the tunnel in this boot: the kill switch armed early is removed, LAN traffic goes the stock way"
}

if [ -f "$LOG" ] && [ "$(wc -c <"$LOG")" -gt 524288 ]; then
	tail -n 200 "$LOG" >"$LOG.tmp" && mv "$LOG.tmp" "$LOG"
fi

log "boot hook"
boots=$(count failed-boots)
if [ "$boots" -ge 3 ]; then
	if rollback "boots=$boots"; then
		log "boot guard: $boots boots in a row without a healthy start; the update was rolled back"
	else
		echo "failed-boots=$boots at=$(date +%s)" >"$DIR/DISABLE"
		log "boot guard: Backpocket never got healthy in the last $boots boots; DISABLE created, the router runs as stock"
		exit 0
	fi
fi

armed=0
if grep -q '"enabled": *true' "$DIR/state.json" 2>/dev/null; then
	# The same rules the daemon keeps (tunnel.armKill), which adopts them as they
	# are: LAN IPv4 unreachable, and LAN IPv6 too (the operator gives LAN clients
	# global IPv6, and none of it may be forwarded while the tunnel is on).
	ip rule show | grep -q '^91:' || ip rule add iif br-lan unreachable pref 91
	ip -6 rule show | grep -q '^91:' || ip -6 rule add iif br-lan unreachable pref 91
	armed=1
	log "tunnel was on: kill switch armed early (IPv4 and IPv6)"
fi

i=0
while [ "$(cat "$BOOT_DONE" 2>/dev/null)" != "1" ] && [ "$i" -lt 150 ]; do
	sleep 2
	i=$((i + 1))
done
log "firmware boot done (waited $((i * 2)) s)"

delay=5
fails=""  # uptimes of the last failed exits, at most 5
failed=0  # failed exits in this boot
counted=0 # this boot is counted in failed-boots
while :; do
	if [ -e "$DIR/DISABLE" ] || [ -e "$DIR/STOP" ]; then
		log "DISABLE or STOP found, launcher stops"
		break
	fi
	if [ ! -x "$BIN" ]; then
		log "no $BIN, launcher stops"
		release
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
		failed=$((failed + 1))
		if [ ! -e "$HEALTHY" ] && [ "$counted" = 0 ]; then
			echo $(($(count failed-boots) + 1)) >"$DIR/failed-boots" # it ran and never got healthy: this boot failed
			counted=1
		fi
		update=0
		if [ -e "$DIR/pending-update" ] && [ -e "$BIN.prev" ]; then
			tries=$(($(count pending-fails) + 1))
			echo "$tries" >"$DIR/pending-fails"
			if [ "$tries" -lt 5 ]; then
				update=1 # an update gets its 5 tries, also across reboots
			elif rollback "code=$code"; then
				update=1 fails="" failed=0 counted=0 delay=5
			fi
		fi
		if [ "$update" = 0 ] && { { [ $# -eq 5 ] && [ $((end - $1)) -le 120 ]; } || { [ "$failed" -ge 5 ] && [ ! -e "$HEALTHY" ]; }; }; then
			echo "at=$(date +%s) code=$code" >"$DIR/stopped"
			log "crash guard: backpocket keeps failing (last exit $code); no restarts until the next boot"
			release
			break
		fi
	fi
	log "backpocket exited with $code after $((end - start)) s, starting again in $delay s"
	sleep "$delay"
	delay=$((delay * 2))
	[ "$delay" -gt 60 ] && delay=60
done
