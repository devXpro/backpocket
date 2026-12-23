#!/bin/sh
# Backpocket launcher. /etc/rc.local starts it in the background at the end of boot:
#   [ -x /data/backpocket/start.sh ] && ( /data/backpocket/start.sh >/dev/null 2>&1 & ) # backpocket
#
# - /data/backpocket/DISABLE present: do nothing (autostart off).
# - If the owner left the tunnel on, arm the kill switch at once, before the
#   daemon is ready, so LAN clients cannot leave through the cellular side
#   while the firmware finishes booting: IPv4 and IPv6 alike.
# - Wait for the firmware's boot marker, then run backpocket serve and restart
#   it whenever it exits. The daemon applies the saved on/off state itself.
DIR=${BACKPOCKET_DIR:-/data/backpocket} # the override is for tests
LOG=$DIR/serve.log

[ -e "$DIR/DISABLE" ] && exit 0

log() { echo "start.sh: $(date '+%Y/%m/%d %H:%M:%S') uptime=$(cut -d' ' -f1 /proc/uptime) $*" >>"$LOG"; }

if [ -f "$LOG" ] && [ "$(wc -c <"$LOG")" -gt 524288 ]; then
	tail -n 200 "$LOG" >"$LOG.tmp" && mv "$LOG.tmp" "$LOG"
fi

log "boot hook"
if grep -q '"enabled": *true' "$DIR/state.json" 2>/dev/null; then
	# The same rules the daemon keeps (tunnel.armKill), which adopts them as they
	# are: LAN IPv4 unreachable, and LAN IPv6 too (the operator gives LAN clients
	# global IPv6, and none of it may be forwarded while the tunnel is on).
	ip rule show | grep -q '^91:' || ip rule add iif br-lan unreachable pref 91
	ip -6 rule show | grep -q '^91:' || ip -6 rule add iif br-lan unreachable pref 91
	log "tunnel was on: kill switch armed early (IPv4 and IPv6)"
fi

i=0
while [ "$(cat /tmp/zte_boot_done 2>/dev/null)" != "1" ] && [ "$i" -lt 150 ]; do
	sleep 2
	i=$((i + 1))
done
log "firmware boot done (waited $((i * 2)) s)"

while [ ! -e "$DIR/DISABLE" ]; do
	"$DIR/backpocket" serve -profile "$DIR/profile.conf" >>"$LOG" 2>&1
	log "backpocket exited with $?, restarting in 5 s"
	sleep 5
done
log "DISABLE found, launcher stops"
