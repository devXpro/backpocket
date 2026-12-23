# Deploying homenet with per-device traffic and speed limits

The procedure for putting the `clients` build on the router. Nothing here has been run yet: it needs the owner, a
time window and the router in hand, and only one agent may work on the router at a time. Everything before
"Deploy" is read-only.

## What ships

| File | Size | sha256 |
|---|---|---|
| New `bin/homenet-linux-arm64` → `/data/homenet/homenet` | **not built yet** (see below) | **record here after the build** |
| `deploy/start.sh` → `/data/homenet/start.sh` | 1845 bytes | `ad35785ce85bd2656856c8a0adf0d6ba7f1f1dcf594d571ba53165b578f94bfa`: unchanged, already on the router, do not push |
| Deployed binary now (rollback, the profiles build) | 7405752 bytes | `4317268d541f40bf37d4a55a28b3f275b946cd0a5a1e68818bc425cc6372d4b9` |

- **Only the binary changes.** `start.sh` is the same file as since 2026-12-04; the new part needs no boot hook (it
  writes nothing at boot and its rules are rebuilt by the daemon).
- **The binary could not be built on 2026-12-23**: the Mac's module cache lacks modules the repository already pinned
  before this branch (`github.com/makiuchi-d/gozxing v0.1.1`, `golang.org/x/crypto v0.31.0`, `x/net v0.33.0`,
  `x/sync v0.10.0`, `x/sys v0.28.0`, `x/text v0.21.0`), and the build was done offline (`GOPROXY=off`, no
  downloads on mobile data). This branch adds no module. On a connection that may download a few MB, run in the repo:

  ```sh
  go mod download
  go test ./... && golangci-lint run ./...
  GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o bin/homenet-linux-arm64 ./cmd/homenet
  shasum -a 256 bin/homenet-linux-arm64; rm bin/homenet-linux-arm64
  GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o bin/homenet-linux-arm64 ./cmd/homenet
  shasum -a 256 bin/homenet-linux-arm64; wc -c bin/homenet-linux-arm64
  ```

  Both sums must match (the build is reproducible); write the sum and size into the table above.
- What was checked offline instead: a scratch copy outside the repository, with the missing `x/*` modules replaced by
  newer cached versions and the QR decoder stubbed, passes `go test ./...` (the QR tests skipped) and cross-compiles
  for linux/arm64 reproducibly. In the repository itself, `internal/clients` and `internal/shaper` pass their tests
  and `golangci-lint` with 0 issues.

## New files on the router

All in `/data/homenet`, nothing elsewhere:

| File | What |
|---|---|
| `clients.json` | counters per MAC (today, this period, last reset, last seen), saved limits, the last raw station readings; written every 10 min, on SIGTERM, and right after a reset or limit change (0600, atomic) |
| `shaper.json` | `{"accelerator_off_by_homenet": true|false}`: whether homenet switched the accelerator off, so it switches it back on after a restart |
| `CLIENTS_OFF` (the owner creates it) | at serve's start: no counting, no limits, `/api/v1/clients` answers 404 (the app hides the features) |
| `SHAPER_DRY_RUN` (the owner creates it) | at serve's start: the limits' commands are only logged (`shaper dry run: …` in `serve.log`); counting is real. Same as the `-shaper-dry-run` flag. |
| `clients.json.bad` | only if `clients.json` was unreadable at start (then counting starts empty instead of stopping serve) |

The rules themselves (qdiscs on `wlan*` and one ifb, the accelerator state) live in the kernel and in `uci`'s
non-committed state only: a reboot clears them, and serve applies the saved limits again after it.

## Read-only checks on the router first

Run them over `adb exec-out` (ADB on with `tools/enable_adb.py`, as in `DEPLOY-PROFILES.md`), save the output to a new
device log, and compare with what the code expects. Stop and fix the code if one differs.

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
5. **Qdiscs**: `tc qdisc show`. Expected: `qdisc mq 0: dev wlan0 root` and the same for `wlan2`, no `ingress` on any
   `wlan*`, and **`qdisc noop 0: dev ifb0 root` and `… dev ifb1 root` listed**. The shaper takes an ifb only when
   `tc qdisc show` lists it with a `noop` root; if ifbs are not listed at all, upload limits fail with
   `apply_failed` (safe) and the code needs a fallback. Also note what sits on `br-lan` and the WAN device (should be
   nothing of ours, ever).
6. **ifbs**: `ip -d link show ifb0; ip -d link show ifb1`: both `DOWN`, `qdisc noop`.
7. **Firmware QoS and the accelerator**: `for k in zwrt_router.qos.total_limit_switch zwrt_router.qos.st_total_limit_switch zwrt_zte_mc.power.power_saver_mode zwrt_router.tmp_router.close_ipa_acce zwrt_router.other.platform zwrt_router.other.ipa_disable zwrt_router.other.sfe_enable zwrt_smart_mng.smart_qos.enable; do echo "$k=$(uci -q get $k)"; done`.
   Expected: the three QoS flags empty or `0`, `close_ipa_acce=0`, `platform=X75`, `sfe_enable` not `1`.
   `smart_qos.enable=1` would mean the stock Smart QoS shapes `br-lan` and the WAN; it does not touch the Wi-Fi
   interfaces, but note it.
8. **The accelerator switch**: `grep -n accelate_modem_proc -A20 /sbin/router_common.sh | head -40` and
   `cat /sbin/ipacm_switch.sh`: the same as in `u60-stack/research/rootfs-b02` (X75 → `ipacm_switch.sh on|off`, which
   sets `close_ipa_acce` and signals ipacm).
9. **Own-device check**: `cat /proc/net/arp` (columns `IP address … HW address … Device`) and `ip -6 neigh show`
   (`… lladdr xx:xx:… …`).
10. **The internet check**: `nslookup one.one.one.one 1.1.1.1` answers within 2 s (the watchdog's probe is one such
    query from the router itself).
11. **tc-tiny**: `tc qdisc add help 2>&1 | head -3; tc filter add dev lo parent ffff: u32 help 2>&1 | head -3;
    tc actions help 2>&1 | head` only print usage (nothing is changed by `help`). The binary's strings already show
    `htb`, `ingress`, `u32`, `skbedit` and `mirred` (checked offline).

## Deploy

1. Build and record the sha256 as above. Copy the binary as in `DEPLOY-PROFILES.md` steps 3-5 (only the binary:
   `homenet.new`, sha256 check, `chmod 755`, `cp -p homenet homenet.prev` and check it is `4317268d…`, then `mv`).
2. **Dry run first**: `adb exec-out touch /data/homenet/SHAPER_DRY_RUN`, then stop serve by its pid as in
   `DEPLOY-PROFILES.md` step 6; the launcher starts the new binary within 5 s.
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
tc class add dev ifb0 parent 2: classid 2:1 htb rate 1000kbit ceil 1000kbit
ip link set dev ifb0 up
tc qdisc replace dev wlan0 root handle 1: htb
tc class add dev wlan0 parent 1: classid 1:1 htb rate 5000kbit ceil 5000kbit
tc filter add dev wlan0 parent 1: protocol all prio 10 u32 match u16 0xaabb 0xffff at -14 match u32 0xcc000001 0xffffffff at -12 flowid 1:1
tc qdisc add dev wlan0 handle ffff: ingress
tc filter add dev wlan0 parent ffff: protocol all prio 10 u32 match u32 0xaabbcc00 0xffffffff at -8 match u16 0x0001 0xffff at -4 action skbedit priority 2:1 pipe action mirred egress redirect dev ifb0
(the same four for wlan2)
sh -c . /sbin/router_common.sh; accelate_modem_proc off
```

The htb on a Wi-Fi interface has no default class: traffic of other devices goes direct, unshaped. The ifb's htb has
handle `2:` (the Wi-Fi ones `1:`) so a priority set for upload can never pick a download class on a Wi-Fi interface.
Removal: `tc qdisc del dev wlanN ingress`, `tc qdisc del dev wlanN root` (back to `mq`), `ip link set dev ifbN down`,
`tc qdisc del dev ifbN root` (back to `noop`), and `accelate_modem_proc on` if homenet switched it off.

## After-deploy checklist

Write the results to a new device log.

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
11. **WAN reconnect**: with a limit set and the tunnel off, mobile data off and on (as in `DEPLOY-PROFILES.md`
    checklist step 5). `speedlimit.sh` may switch the accelerator on again; within 10 s homenet switches it off again
    (`serve.log`: `accelerator off`) without rebuilding the rules.
12. **Stock DPI numbers vs the driver**, for one device:
    `ubus call zwrt_smart_mng.api smart_mng_used_appinfo_by_mac_get '{"mac":"<MAC>"}'` → `app_type_stat`; compare
    the sum with the device's Today on the page. Note how far off the stock numbers are (expected: far, because of the
    offload).
13. **Reboot** with a limit set: after it, `serve.log` shows the limit applied again (`applying limits …`), counters
    continue, the tunnel behaves as in `DEPLOY-PROFILES.md` step 6.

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
