> History: this runbook is from before the rename. Backpocket was then called homenet (binary `homenet`, folder `/data/homenet`, header `X-Homenet`), and the names and paths below are the ones of that time.

# Deploying homenet with per-device traffic and speed limits

How the `clients` build goes onto the router: read-only checks, dry run, deploy, checklist, rollback. It was first
run on 2026-12-23 (results at the end). Only one person or tool should work on the router at a time. Everything
before "Deploy" is read-only.

## What ships

| File | Size | sha256 |
|---|---|---|
| New `bin/homenet-linux-arm64` → `/data/homenet/homenet` | 7864504 bytes | `a2c1a7a4bec505251876771eec6200a30795c14c30e25f3d64b978878d82d370` |
| `deploy/start.sh` → `/data/homenet/start.sh` | 1845 bytes | `ad35785ce85bd2656856c8a0adf0d6ba7f1f1dcf594d571ba53165b578f94bfa`: unchanged, already on the router, do not push |
| Deployed binary now (rollback, the profiles build) | 7405752 bytes | `4317268d541f40bf37d4a55a28b3f275b946cd0a5a1e68818bc425cc6372d4b9` |

- **Only the binary changes.** `start.sh` is the same file as since 2026-12-04; the new part needs no boot hook (it
  writes nothing at boot and its rules are rebuilt by the daemon).
- Build: `GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o bin/homenet-linux-arm64
  ./cmd/homenet` with go1.25.9 at commit `42eccdd` (branch `clients`); two clean builds give the same sha256.
  `go test ./...` passes and `golangci-lint run ./...` reports 0 issues. This branch adds no module; the growth
  (+459 KB over the profiles build) is the two new packages and the page.

## New files on the router

All in `/data/homenet`, nothing elsewhere:

| File | What |
|---|---|
| `clients.json` | counters per MAC (today, this period, last reset, last seen), saved limits, the last raw station readings, the last UTC offset and clear day read from the router (so a restart while ubus is not ready never rolls the counters over on a guess); written every 10 min, on SIGTERM, and right after a reset or limit change (0600, atomic) |
| `shaper.json` | `{"accelerator_off_by_homenet": true|false}`: whether homenet switched the accelerator off, so it switches it back on after a restart |
| `CLIENTS_OFF` (the owner creates it) | at serve's start: no counting, no limits, `/api/v1/clients` answers 404 (the app hides the features) |
| `SHAPER_DRY_RUN` (the owner creates it) | at serve's start: the limits' commands are only logged (`shaper dry run: …` in `serve.log`); counting is real. Same as the `-shaper-dry-run` flag. |
| `clients.json.bad` | only if `clients.json` was unreadable at start (then counting starts empty instead of stopping serve) |

The rules themselves (qdiscs on `wlan*` and one ifb, the accelerator state) live in the kernel and in `uci`'s
non-committed state only: a reboot clears them, and serve applies the saved limits again after it.

## Read-only checks on the router first

Run them over `adb exec-out` (ADB on, as at the top of `deploy-profiles.md`), keep the output
and compare it with what the code expects. Stop and fix the code if one differs.

1. **Wi-Fi interfaces and station counters** (the counting rests on this):
   - `uci -q show wireless | grep -E '^wireless\.(main|guest)_[0-9a-z]+\.(ifname|disabled)'`: expected
     `main_2g` → `wlan0`, `main_5g` → `wlan2`, `guest_2g` → `wlan1`, `guest_5g` → `wlan3`.
   - `iw dev wlan0 station dump; iw dev wlan2 station dump` with the iPhone connected: each station starts with
     `Station xx:xx:xx:xx:xx:xx (on wlanN)` and has `rx bytes:`, `tx bytes:` and `connected time: N seconds` lines.
     The parser needs exactly those labels; `connected time` is used to tell a new association from the old one.
   - Whether the byte counters are 64-bit: on a device that has moved more than 4 GiB in one association, `tx bytes`
     must exceed 4294967295. If the driver only gives 32 bits, a wrap looks like a re-association and the month
     undercounts by up to 4 GiB per wrap; note it.
   - `iw dev wlan1 station dump` with the guest Wi-Fi off: an error (`No such device`) is expected and fine.
2. **Local time**: `date +%z` (for example `+0100`) and `cat /etc/TZ`.
3. **Monthly period**: `ubus call zwrt_data get_wwandst_clearday '{"source_module":"web","cid":1}'`: the reply has
   `enable` and `clearday` (string or number both work). Compare with the period the stock page shows.
4. **Names**: `ubus call zwrt_router.api router_get_modified_lan_hostname '{}'` (`devices[]` with `mac`,
   `hostname`), `ubus call zwrt_router.api router_wireless_access_list '{"start_id":1,"end_id":64}'`
   (`wireless_access_list_info[]` with `mac_address`, `hostname`), `ubus call zwrt_router.api router_lan_access_list '{}'`
   (`lan_access_list_info[]`). Field names must match.
5. **Qdiscs**: `tc qdisc show`. Expected: `qdisc mq 0: dev wlan0 root` and the same for `wlan1`-`wlan3`, no
   `ingress` on any `wlan*`, and **no line for `ifb0`/`ifb1`**: the kernel never dumps a device's built-in `noop`
   root (seen on the router 2026-12-23; the first build looked for a `noop` line and would have failed every upload
   limit). Also note what sits on `br-lan` and the WAN device (should be nothing of ours, ever).
6. **ifbs**: `ip -d link show ifb0; ip -d link show ifb1`: both `DOWN`, `qdisc noop`. The shaper takes an ifb that
   `tc qdisc show` does not list and whose `ip -o link show` says `qdisc noop`.
7. **Firmware QoS and the accelerator**: `for k in zwrt_router.qos.total_limit_switch zwrt_router.qos.st_total_limit_switch zwrt_zte_mc.power.power_saver_mode zwrt_router.tmp_router.close_ipa_acce zwrt_router.other.platform zwrt_router.other.ipa_disable zwrt_router.other.sfe_enable zwrt_smart_mng.smart_qos.enable; do echo "$k=$(uci -q get $k)"; done`.
   Expected: the three QoS flags empty or `0`, `close_ipa_acce=0`, `platform=X75`, `sfe_enable` not `1`.
   `smart_qos.enable=1` would mean the stock Smart QoS shapes `br-lan` and the WAN; it does not touch the Wi-Fi
   interfaces, but note it.
8. **The accelerator switch**: `grep -n accelate_modem_proc -A20 /sbin/router_common.sh | head -40` and
   `cat /sbin/ipacm_switch.sh`: X75 → `ipacm_switch.sh on|off`, which sets `close_ipa_acce` and signals ipacm. On B02
   the sha256 of the firmware scripts involved are `router_common.sh` `78f92b75…`, `ipacm_switch.sh` `8947eee9…`,
   `sfe_switch.sh` `bba3cc6c…`, `speedlimit.sh` `1b869f27…`; other values mean another firmware: read them first.
9. **Own-device check**: `cat /proc/net/arp` (columns `IP address … HW address … Device`) and `ip -6 neigh show`
   (`… lladdr xx:xx:… …`).
10. **The internet check**: `nslookup one.one.one.one 1.1.1.1` answers within 2 s (the watchdog's probe is one such
    query from the router itself).
11. **tc-tiny**: `tc qdisc add help 2>&1 | head -3; tc filter add dev lo parent ffff: u32 help 2>&1 | head -3;
    tc actions help 2>&1 | head` only print usage (nothing is changed by `help`). The binary's strings already show
    `htb`, `ingress`, `u32`, `skbedit` and `mirred` (checked offline).

## Deploy

1. Build (or take the built binary) and check its sha256 is `a2c1a7a4…d82d370`. Copy the binary as in `deploy-profiles.md` steps 3-5 (only the binary:
   `homenet.new`, sha256 check, `chmod 755`, `cp -p homenet homenet.prev` and check it is `4317268d…`, then `mv`).
2. **Dry run first**: `adb exec-out touch /data/homenet/SHAPER_DRY_RUN`, then stop serve by its pid as in
   `deploy-profiles.md` step 6; the launcher starts the new binary within 5 s.
3. `tail -n 40 /data/homenet/serve.log`: `serving http://192.168.0.1:9191`, `shaper: dry run, …`, no `error:` and
   no `panic` line. The tunnel state is as before (page, `ip rule show`).
4. On the page (`http://192.168.0.1:9191` from the iPhone): the title is Backpocket, the VPN section works as before,
   the Devices section lists the iPhone with a live speed while something downloads. In the app, Devices shows the
   same numbers.
5. Set a download and an upload limit on a **spare** device (not the iPhone used for the page: that answers "This
   device can't be limited from here"). In `serve.log`: `shaper: applying limits …`, then `shaper dry run: tc …`
   lines for `ifb0`/`ifb1`, `wlan0`, `wlan2` and `shaper dry run: sh -c . /sbin/router_common.sh; accelate_modem_proc off`
   (with the tunnel off). Check the commands against "Commands" below. On the router nothing changed:
   `tc qdisc show` as in check 5, `uci -q get zwrt_router.tmp_router.close_ipa_acce` still `0`.
6. Remove the limit (both No Limit) and check the log says `no limits left`.
7. **Real**: `adb exec-out rm /data/homenet/SHAPER_DRY_RUN`, stop serve by its pid again. Then run the checklist.

## Commands (one device `AA:BB:CC:00:00:01`, 5 Mbit/s down, 1 Mbit/s up, the tunnel off)

```
tc qdisc replace dev ifb0 root handle 2: htb
tc class add dev ifb0 parent 2: classid 2:1 htb rate 1000kbit ceil 1000kbit burst 15000b cburst 15000b
tc qdisc add dev ifb0 parent 2:1 handle 101: pfifo limit 30
ip link set dev ifb0 up
tc qdisc replace dev wlan0 root handle 1: htb
tc class add dev wlan0 parent 1: classid 1:1 htb rate 5000kbit ceil 5000kbit burst 15000b cburst 15000b
tc qdisc add dev wlan0 parent 1:1 handle 101: pfifo limit 41
tc filter add dev wlan0 parent 1: protocol all prio 10 u32 match u16 0xaabb 0xffff at -14 match u32 0xcc000001 0xffffffff at -12 flowid 1:1
tc qdisc add dev wlan0 handle ffff: ingress
tc filter add dev wlan0 parent ffff: protocol all prio 10 u32 match u32 0xaabbcc00 0xffffffff at -8 match u16 0x0001 0xffff at -4 action skbedit priority 2:1 pipe action mirred egress redirect dev ifb0
(the same five for wlan2)
sh -c . /sbin/router_common.sh; accelate_modem_proc off
```

The htb on a Wi-Fi interface has no default class: traffic of other devices goes direct, unshaped. The ifb's htb has
handle `2:` (the Wi-Fi ones `1:`) so a priority set for upload can never pick a download class on a Wi-Fi interface.
Removal: `tc qdisc del dev wlanN ingress`, `tc qdisc del dev wlanN root` (back to `mq`), `ip link set dev ifbN down`,
`tc qdisc del dev ifbN root` (back to `noop`), and `accelate_modem_proc on` if homenet switched it off.

## After-deploy checklist

Write the results down.

1. **Counters vs the modem.** Note `ubus call zwrt_data get_wwandst '{"source_module":"web","cid":1,"type":4}'`
   (`real_rx`/`real_tx` or the day totals) and the page's Today for every device; download a known amount (say a
   500 MB file) on the iPhone; read both again. The sum of the devices' deltas should match the modem's within a few
   percent (the router's own traffic and the tunnel overhead count on the modem only).
2. **Live speed.** While the iPhone runs a speed test, the page shows a down speed close to the test's (Mbit/s), and
   it falls to nothing within a few seconds after.
3. **Band hop and re-association.** Walk away until the iPhone hops between 2.4 and 5 GHz (or toggle its Wi-Fi):
   `iface`/band change, Today does not jump back or double.
4. **Restart.** Stop serve by its pid (SIGTERM): `clients.json` is written (`ls -la --time-style=full-iso`); after the
   restart the counters continue where they were.
5. **A limit on a spare device, both ways**, the tunnel **off**: set 5 Mbit/s down and 1 Mbit/s up from the app.
   - `tc qdisc show` lists `htb 1:` on `wlan0` and `wlan2`, `ingress` on both, `htb 2:` on one ifb (UP);
     `uci -q get zwrt_router.tmp_router.close_ipa_acce` is `1`; the page says nothing about a pause.
   - A speed test on the spare device shows about 5 Mbit/s down and 1 Mbit/s up; the iPhone at the same time gets
     its full speed.
   - `tc -s class show dev wlan2` and `tc -s class show dev ifb0` show bytes in class 1:1 / 2:1.
6. **The same with the tunnel on**: the limits hold, `close_ipa_acce` goes back to `0` within 10 s (homenet switched
   it back on, LAN traffic goes through wg0 anyway). Speed test on the spare device again.
7. **Removal**: set both to No Limit: within a second `tc qdisc show` is back to check 5's baseline (`mq` roots, no
   ingress, both ifbs `noop` and DOWN) and `close_ipa_acce` is `0`.
8. **Top speed with the accelerator off**: with a limit set on the spare device and the tunnel off, a speed test on
   the iPhone (not limited). Compare with the modem's `real_max_rx_speed` before (about 166 Mbit/s measured on
   2026-12-03) and with the tunnel's throughput: this is what every device gets while any limit is active and the
   tunnel is off. Note the CPU load (`top -n 1 | head -15`).
9. **Wi-Fi restart**: with a limit set, change something that restarts Wi-Fi (guest Wi-Fi on). Within 10 s after the
   interfaces are back, `serve.log` says `rules missing … applying them again` and the rules are on every Wi-Fi
   interface, the guest ones included.
10. **The router's own limit wins**: switch on the stock speed limit in the stock admin. Within 10 s the page says
    limits are paused (the router's own speed limit), our rules are gone, `close_ipa_acce` is whatever
    `speedlimit.sh` left. Switch the stock limit off: ours come back. Same with Power Saving.
11. **WAN reconnect**: with a limit set and the tunnel off, mobile data off and on (as in `deploy-profiles.md`
    checklist step 5). `speedlimit.sh` may switch the accelerator on again; within 10 s homenet switches it off again
    (`serve.log`: `accelerator off`) without rebuilding the rules.
12. **Stock DPI numbers vs the driver**, for one device:
    `ubus call zwrt_smart_mng.api smart_mng_used_appinfo_by_mac_get '{"mac":"<MAC>"}'` → `app_type_stat`; compare
    the sum with the device's Today on the page. Note how far off the stock numbers are (expected: far, because of the
    offload).
13. **Reboot** with a limit set: after it, `serve.log` shows the limit applied again (`applying limits …`), counters
    continue, the tunnel behaves as in `deploy-profiles.md` step 6.

## Rollback

The profiles build (`4317268d…`) ignores `clients.json`, `shaper.json` and the marker files.

1. Remove every limit first (No Limit everywhere; `CLIENTS_OFF` alone is not enough, it stops the shaper without
   removing its rules). Check `tc qdisc show` is back to the baseline and `close_ipa_acce` is `0`.
2. `adb exec-out cp -p /data/homenet/homenet.prev /data/homenet/homenet.new`, check the sha256 is `4317268d…`, `mv`
   it over `/data/homenet/homenet`, stop serve by its pid; the launcher starts the old binary.
3. If rules were left (a crash, a rollback with a limit set): run the removal commands above, or reboot: nothing of
   this build survives a reboot.

Quick off switch without a rollback: `touch /data/homenet/CLIENTS_OFF` after removing the limits, then restart serve.

## Safety notes

- The counting and the limits run in their own goroutines, never take the tunnel's lock and recover from a panic; a
  stuck command times out after 10 s. A failure there can cost counts or limits, never the tunnel or the kill switch.
- The shaper touches only the Wi-Fi interfaces' root and ingress qdiscs, an ifb whose root was `noop`, and the
  accelerator through the firmware's own function. It never touches `br-lan`, the WAN device or skb marks (mwan3).
- The firmware's QoS (stock limit, Power Saving) wins: homenet removes its rules and leaves the accelerator alone
  while it is on.
- The watchdog: one DNS query to 1.1.1.1 right before a change; if that worked and three more over the next 30 s all
  fail, everything is undone and the accelerator switched back on (`apply_failed`). No other traffic.

## First deploy (2026-12-23, U60 Pro B02, the tunnel on)

- Read-only checks matched the code except one: `tc qdisc show` never lists an ifb at all (the kernel does not dump a
  built-in `noop` root), so the first build would have failed every upload limit. Fixed before going live: the shaper
  now finds an unused ifb through `ip -o link show` (commit `c4c534a`).
- Dry run: the logged commands matched "Commands" above; the u32 filters matched the test device's MAC.
- Counters against the modem over 90 s with 8 Wi-Fi devices: download 30.47 MB on the devices, 30.08 MB on the modem
  (0.987). Upload counts more on the devices because traffic between LAN devices never reaches the modem.
- A 5/2 Mbit/s limit on a laptop: with tc's defaults it gave 3.3/1.4 Mbit/s (burst 1600 bytes; the leaf queue took
  the interface's 3000-packet txqueuelen). With a 10 ms burst and a ~100 ms pfifo per class (commit `8ae3750`):
  4.0/1.6 Mbit/s on short transfers, about 170 ms ping under load. Unlimited it did 12.3/8.0 at the same time.
- A restart of serve re-applied the saved limits within 5 s; removing the last limit restored `mq` roots, the ifb
  `noop` and down, `close_ipa_acce` 0.
- The stock DPI counters (`smart_mng_used_appinfo_by_mac_get`, `app_type_stat`) showed 0 for a device that moved
  84 MB in the same time: the hardware offload hides forwarded traffic from the kernel.
- Not tested yet: a Wi-Fi restart with a limit set, the stock limit and Power Saving pause, a WAN reconnect, a reboot,
  limits with the tunnel off (the accelerator path) and the top speed without the accelerator.
