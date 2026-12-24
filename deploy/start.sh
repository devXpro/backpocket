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
# - One launcher at a time: a second one ends at once (flock on /tmp/backpocket/lock, where flock exists).
# - The daemon leaves markers for this boot in /tmp/backpocket, a folder of mode 0700 that it owns: applied once it
#   applied the saved state, healthy once it serves its page and finished its start-up. A marker counts only when the
#   folder and the file belong to the launcher's own user (root) and neither is a symlink.
# - A boot counts as failed when the daemon did not get healthy in it and either exited with an error (the launcher
#   leaves boot-failed) or ran 90 s and hung until a reboot (the daemon's slow-start note, which the launcher removes
#   whenever it sees a start end). The next boot adds it to failed-boots; a healthy start clears all three. A power
#   cut alone never counts.
# - Boot guard: at 3 failed boots in a row, or a pending update's fifth failed start (the last one hung until a
#   reboot), the update is rolled back to its .prev build and the launcher goes on; with nothing to roll back to,
#   DISABLE is created and the router runs as stock.
# - If the owner left the tunnel on, the kill switch is armed at once (IPv4 and IPv6), before the daemon is ready.
# - After the firmware's boot marker the daemon runs. After an exit the launcher waits 5 s, doubling up to 60 s; a
#   run of 10 minutes or more starts again from 5 s. While an update is pending it always waits 5 s, so a broken
#   update is rolled back in about half a minute.
# - An update the updater swapped in (pending-update, until the new build has run healthy for 5 minutes) gets 5 failed
#   starts, counted across boots in pending-fails; then it is rolled back to the .prev build (rolled-back says why)
#   and the launcher goes on. A rollback that fails is a reason to give up.
# - Crash guard: 5 failed exits within 2 minutes, or 5 in this boot without the daemon ever getting healthy, and the
#   launcher gives up until the next boot (stopped says why). Giving up takes the tunnel down unless it steers LAN
#   traffic: a dead Backpocket leaves a working stock router, DNS included.
DIR=${BACKPOCKET_DIR:-/data/backpocket} # the overrides are for tests
UPTIME=${BACKPOCKET_UPTIME:-/proc/uptime}
BOOT_DONE=${BACKPOCKET_BOOT_DONE:-/tmp/zte_boot_done}
MARKS=${BACKPOCKET_MARKS:-/tmp/backpocket}
DOWN_LIMIT=${BACKPOCKET_DOWN_LIMIT:-20} # seconds "backpocket down" may take when the launcher gives up
BIN=$DIR/backpocket
LOG=$DIR/serve.log
# Backpocket's rules in "ip rule show", told apart by their selector: the firmware's scripts add rules without a
# preference, and the kernel puts such a rule just below the first one after "local", at 90 while only the kill switch
# is there. The preference alone never says a rule is Backpocket's.
STEER='^90:[[:space:]]+from all iif br-lan lookup 100([[:space:]]|$)'
KILL='^91:[[:space:]]+from all iif br-lan unreachable([[:space:]]|$)'

[ -e "$DIR/DISABLE" ] && exit 0
[ -e "$DIR/STOP" ] && exit 0

now() { cut -d. -f1 "$UPTIME"; }
log() { echo "start.sh: $(date '+%Y/%m/%d %H:%M:%S') uptime=$(cut -d' ' -f1 "$UPTIME") $*" >>"$LOG"; }
count() { # a counter file's number, 0 when it is missing or garbled
	c=$(cat "$DIR/$1" 2>/dev/null)
	case "$c" in '' | *[!0-9]*) c=0 ;; esac
	echo "$c"
}
# marked NAME: the daemon left the marker NAME in this boot. Nobody else can fake one: the folder and the file must
# be this user's, and neither a symlink.
marked() {
	# shellcheck disable=SC3067 # test -O: busybox ash and dash have it
	[ ! -h "$MARKS" ] && [ -d "$MARKS" ] && [ -O "$MARKS" ] && [ ! -h "$MARKS/$1" ] && [ -f "$MARKS/$1" ] && [ -O "$MARKS/$1" ]
}
# down: "backpocket down", killed after DOWN_LIMIT seconds by a watchdog (the router has no timeout command). The
# watchdog waits with /bin/sleep, real time whatever else is on PATH, and keeps neither the log nor the lock open.
down() {
	"$BIN" down >>"$LOG" 2>&1 &
	p=$!
	(/bin/sleep "$DOWN_LIMIT" && kill -9 "$p") >/dev/null 2>&1 9>&- &
	w=$!
	wait "$p"
	r=$?
	kill "$w" 2>/dev/null
	return "$r"
}
# drain CMD...: a delete, repeated until it fails (at most 8 times).
drain() {
	n=0
	while [ "$n" -lt 8 ] && "$@" >/dev/null 2>&1; do
		n=$((n + 1))
	done
}

# rollback NOTE: put the previous build back when an update is pending and its .prev is there. Fails when there is
# nothing to roll back to or the build cannot be moved back.
rollback() {
	[ -e "$DIR/pending-update" ] && [ -e "$BIN.prev" ] || return 1
	rb_what=$(cat "$DIR/pending-update")
	if ! mv -f "$BIN.prev" "$BIN"; then
		log "the update ($rb_what) did not start ($1), and the previous build cannot be put back"
		return 1
	fi
	echo "$rb_what at=$(date +%s) $1" >"$DIR/rolled-back"
	rm -f "$DIR/pending-update" "$DIR/pending-fails" "$DIR/failed-boots" "$DIR/boot-failed"
	marked healthy && rm -f "$MARKS/healthy" # the previous build has to get healthy on its own
	log "the update ($rb_what) did not start ($1): rolled back to the previous build"
}

# release: the launcher gives up, and a dead Backpocket must leave a working stock router, DNS included. With the
# tunnel off, now and at boot, the daemon left nothing of it. While the tunnel steers LAN traffic (our rule 90) it
# stays, as the owner chose: wg0 runs without the daemon. Otherwise what holds the LAN goes first, by hand: the kill
# switch rules (by their selector) and the jumps into the guard chains (LAN DNS to the router, the DNS redirect,
# IPv6). Then "backpocket down", bounded, takes the rest (rule 90, table 100, the chains, wg0).
release() {
	[ "$armed" = 1 ] || grep -q '"enabled": *true' "$DIR/state.json" 2>/dev/null || return 0
	if ip rule show | grep -qE "$STEER"; then
		log "the tunnel steers LAN traffic: it stays, as the owner chose"
		return 0
	fi
	drain ip rule del iif br-lan unreachable pref 91
	drain ip -6 rule del iif br-lan unreachable pref 91
	drain iptables -w 2 -t filter -D INPUT -j HOMENET_IN
	drain iptables -w 2 -t nat -D PREROUTING -j HOMENET_PRE
	drain ip6tables -w 2 -t filter -D INPUT -j HOMENET6_IN
	drain ip6tables -w 2 -t filter -D FORWARD -j HOMENET6_FWD
	log "the kill switch and the LAN guards are removed: LAN traffic goes the stock way, DNS included"
	[ -x "$BIN" ] || return 0
	if down; then
		log "backpocket down removed the rest of the tunnel"
	else
		log "backpocket down failed or was stopped after $DOWN_LIMIT s: the rest of the tunnel stays, holding nothing"
	fi
}

# One launcher at a time: a second one in the same boot would count the notes again, crash-loop on the busy port, give
# up and take away what protects the daemon that runs. The lock is on a file in the markers' folder and lasts while
# this launcher, or the daemon it started (which inherits it), lives. Without flock, or without a folder of its own,
# the launcher goes on unguarded: the guard never keeps Backpocket from starting.
mkdir -m 700 "$MARKS" 2>/dev/null
# shellcheck disable=SC3067 # test -O: busybox ash and dash have it
if command -v flock >/dev/null 2>&1 && [ ! -h "$MARKS" ] && [ -d "$MARKS" ] && [ -O "$MARKS" ] && [ ! -h "$MARKS/lock" ] &&
	(: >>"$MARKS/lock") 2>/dev/null; then
	exec 9>>"$MARKS/lock"
	if ! flock -n 9; then
		log "another launcher runs in this boot: this one ends"
		exit 0
	fi
fi

if [ -f "$LOG" ] && [ "$(wc -c <"$LOG")" -gt 524288 ]; then
	tail -n 200 "$LOG" >"$LOG.tmp" && mv "$LOG.tmp" "$LOG"
fi

log "boot hook"
# The last boot, counted once. A start that hung until the reboot also costs a pending update one of its tries.
[ -e "$DIR/boot-failed" ] && log "the last boot failed: the daemon exited before it got healthy"
[ -e "$DIR/slow-start" ] && log "the last boot failed: a start hung until the reboot ($(cat "$DIR/slow-start"))"
if [ -e "$DIR/slow-start" ] && [ -e "$DIR/pending-update" ] && [ -e "$BIN.prev" ]; then
	echo $(($(count pending-fails) + 1)) >"$DIR/pending-fails"
fi
if [ -e "$DIR/boot-failed" ] || [ -e "$DIR/slow-start" ]; then
	echo $(($(count failed-boots) + 1)) >"$DIR/failed-boots"
fi
rm -f "$DIR/boot-failed" "$DIR/slow-start"
tries=$(count pending-fails)
if [ "$tries" -ge 5 ] && [ -e "$DIR/pending-update" ] && [ -e "$BIN.prev" ] && ! rollback "tries=$tries"; then
	echo "pending-fails=$tries at=$(date +%s)" >"$DIR/DISABLE"
	log "boot guard: the update failed $tries starts and cannot be rolled back; DISABLE created, the router runs as stock"
	exit 0
fi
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
	ip rule show | grep -qE "$KILL" || ip rule add iif br-lan unreachable pref 91
	ip -6 rule show | grep -qE "$KILL" || ip -6 rule add iif br-lan unreachable pref 91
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
fails="" # uptimes of the last failed exits, at most 5
failed=0 # failed exits in this boot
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
	rm -f "$DIR/slow-start" # this start ended where the launcher sees it: it counts here, not at the next boot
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
		marked healthy || : >"$DIR/boot-failed" # it ran and never got healthy: this boot failed
		tried=0 # a pending update still had tries left, or was just rolled back: no crash guard
		stuck=0 # its rollback failed: give up
		if [ -e "$DIR/pending-update" ] && [ -e "$BIN.prev" ]; then
			tries=$(($(count pending-fails) + 1))
			echo "$tries" >"$DIR/pending-fails"
			if [ "$tries" -lt 5 ]; then
				tried=1 # an update gets its 5 tries, also across reboots
			elif rollback "code=$code"; then
				tried=1 fails="" failed=0 delay=5
			else
				stuck=1
			fi
		fi
		if [ "$stuck" = 1 ] || { [ "$tried" = 0 ] && { { [ $# -eq 5 ] && [ $((end - $1)) -le 120 ]; } || { [ "$failed" -ge 5 ] && ! marked healthy; }; }; }; then
			echo "at=$(date +%s) code=$code" >"$DIR/stopped"
			log "crash guard: backpocket keeps failing (last exit $code); no restarts until the next boot"
			release
			break
		fi
	fi
	if [ -e "$DIR/pending-update" ]; then
		pause=5 # an update on trial gets its tries quickly: the page is down until it runs or is rolled back
	else
		pause=$delay
		delay=$((delay * 2))
		[ "$delay" -gt 60 ] && delay=60
	fi
	log "backpocket exited with $code after $((end - start)) s, starting again in $pause s"
	sleep "$pause"
done
