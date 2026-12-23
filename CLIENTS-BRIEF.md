# Brief: per-device traffic, live speed and speed limits (homenet)

Owner's goal: see which family device eats the most traffic, see each device's speed live, and cap one device's speed.
Pocket Router shows it (Devices list: live speed; device page: usage counter with reset, speed limit). This branch
(`clients`) adds the router side to homenet. The iOS side is built in parallel against the contract below.

## Constraints

- The owner is travelling on battery and paid data. Keep the Mac cool: run `go test` for the packages you touch while
  working, then `go test ./...` and `golangci-lint run ./...` once at the end (0 issues). No new module downloads: use
  `github.com/mdlayher/genetlink` / `netlink` (already in `go.sum` and the module cache) for nl80211, or exec `iw`.
- Never touch the router (no adb, no network to 192.168.0.1). The deploy happens later with the owner.
- Commit on branch `clients` with plain messages, no attribution trailers. No push, no merge.
- Not bricking the router is the top requirement: no writes outside `/data/homenet`, nothing that survives a reboot
  except files in `/data/homenet`, never fight the firmware's own QoS.

## Facts (firmware BD_STDPLMU5250V1.0.0B02, checked offline in u60-stack)

- Truthful per-client counters exist only in the Wi-Fi driver: nl80211 station stats (`iw dev wlanX station dump`:
  rx/tx bytes, 64-bit). Proven 2026-12-03 (`u60-stack/device-logs/2026-12-03-05-iphone-data-usage.txt`): they match
  the modem counter. Netdev counters, conntrack and iptables see ~7% (IPA hardware offload); never use them.
- Station counters restart when a client re-associates or hops band (it moves to another wlan interface).
- Wi-Fi interfaces: `uci get wireless.<section>.ifname` for sections `main_2g`, `main_5g`, `guest_2g`, `guest_5g`
  (seen: wlan0 = 2.4 GHz main, wlan2 = 5 GHz main; guest ones exist only while guest Wi-Fi is on). A Wi-Fi restart
  (guest on/off, name, password …: ~20 s) recreates the interfaces, so tc rules on them vanish.
- Router local time: busybox `date` honours `/etc/TZ`; Go's `time.Local` may be UTC on the router. Get the offset with
  `date +%z` (re-read hourly) for "today".
- Monthly period: `ubus call zwrt_data get_wwandst_clearday '{"source_module":"web","cid":1}'` → `enable` ("1" on),
  `clearday` (day of month). Off → the 1st of the month.
- Firmware QoS owns other places: `/sbin/speedlimit.sh` (stock total limit, power saving; also run on every WAN
  connect/disconnect) puts htb on `br-lan` root and the WAN root and toggles the accelerator with
  `accelate_modem_proc on|off` from `/sbin/router_common.sh` (X75: `ipacm_switch.sh` = SIGUSR1/SIGUSR2 to ipacm, no
  reboot; `sfe_switch.sh` is a no-op unless `zwrt_router.other.sfe_enable=1`). Firmware QoS is active when any of
  `zwrt_router.qos.total_limit_switch`, `zwrt_router.qos.st_total_limit_switch`, `zwrt_zte_mc.power.power_saver_mode`
  is `1` (`uci -q get`). Accelerator state: `zwrt_router.tmp_router.close_ipa_acce` (1 = software path).
- Kernel tc (built in, kmod-sched-core): sch_htb, sch_ingress, sch_hfsc, sch_tbf, cls_u32, cls_fw, cls_basic,
  cls_flow, cls_matchall, cls_route, em_u32, act_mirred, act_gact, act_skbedit. ifb0 and ifb1 exist. No act_police,
  no cls_flower. `/sbin/tc` → `/usr/libexec/tc-tiny`. wlan root qdisc is `mq` by default.
- mwan3 runs and uses fwmarks: do not set skb marks.
- With homenet's tunnel on, LAN traffic already goes through the CPU (wg0), so shaping works without touching the
  accelerator; with it off, the accelerator must be off for tc to see the traffic (that is what the stock limit does).

## Design (decided)

1. `internal/clients`: poll every 2 s. Keep the last raw counters per (interface, MAC); delta = now − last, or now
   when it went down (new association). Per MAC: `today`, `month`, speeds (bytes/s over the last poll). Persist to
   `/data/homenet/clients.json` with `atomicfile` every 10 min, on SIGTERM, and right after a reset or limit change;
   load at start. Drop entries not seen for 62 days. Never let a failure here touch the tunnel code.
2. `internal/shaper`, from the saved limits:
   - Download: on each up Wi-Fi interface `tc qdisc replace dev X root handle 1: htb` with no default class (unmatched
     traffic goes direct, unshaped), a class per limited device, a `u32` filter on the destination MAC (negative
     offsets) into it.
   - Upload: `ingress` on each Wi-Fi interface, `u32` on the source MAC with `action skbedit priority 1:N pipe action
     mirred egress redirect dev ifbN`; on that ifb an htb root whose classes the priority selects. Use an ifb whose
     root qdisc is `noop` (unused) and bring it up; leave it down and clean when no upload limit exists.
   - Accelerator off while at least one limit is applied and homenet's tunnel is off (use `accelate_modem_proc` via
     `sh -c '. /sbin/router_common.sh; accelate_modem_proc off'`); back on when none is left, unless firmware QoS is
     active (then it is the firmware's).
   - Reconcile every 10 s (cheap: `tc qdisc show`, the uci flag) and re-apply when rules are missing (Wi-Fi restart,
     WAN reconnect). Firmware QoS active → remove our rules, leave the accelerator alone, state `paused`.
   - Watchdog: right before applying a change check connectivity (one UDP DNS query to 1.1.1.1:53, 2 s timeout); after
     applying, re-check up to 3 times over 30 s. OK before and failing after → tear everything down, accelerator back
     (unless firmware QoS owns it), state `paused` with reason `apply_failed`, limits stay saved. No traffic otherwise.
   - Limits: 256 … 1 000 000 kbit/s per direction, 0 = unlimited. Refuse a limit on the requester's own device
     (remote IP → MAC via `/proc/net/arp` and `ip -6 neigh`).
   - All commands through a runner interface (fakes in tests) and a `-shaper-dry-run` flag that only logs commands
     (the first deploy step uses it).
3. API: the contract below, documented in `API.md` (additive, same rules: Host check, session, `X-Homenet`).
4. `DEPLOY-CLIENTS.md`, modelled on `DEPLOY-PROFILES.md`: read-only checks on the router first (station dump per
   interface, `tc qdisc show`, the ifbs, the uci values), dry run, then real; checklist: counters vs the modem
   counter (`zwrt_data get_wwandst`), live speed, a limit on a spare device both ways and its removal
   (`close_ipa_acce` back to 0), top speed with the accelerator off, and the stock DPI numbers
   (`zwrt_smart_mng.api smart_mng_used_appinfo_by_mac_get {"mac"}` → `app_type_stat`) vs the driver for one device.
   Rollback with `.prev` copies. Record the binary's sha256 (reproducible build, as in README).
5. Tests: deltas (re-association, band hop, counter going down), day and month rollovers, manual reset, persistence
   round trip, API (auth, CSRF, Host, errors), shaper command lists, pause and watchdog with fakes.
6. The page (`internal/daemon/index.html`, `GET /`) becomes the one place for everything Backpocket adds (owner's
   wish): title "Backpocket", a "VPN" section (today's content and behaviour, unchanged) and a "Devices" section:
   every client sorted by this month's usage, with its name, live ↓/↑ speed (poll `GET /api/v1/clients` every
   `interval_s` only while the page is visible), today and this month, a reset button (with `confirm()`), and the
   speed limit (download and upload selects: No limit, 1, 2, 5, 10, 20, 50 Mbit/s), plus a line when limits are
   paused and why. Vanilla JS in the existing style, no external resources, works on an iPhone screen. Same strings
   in English as the app. Future Backpocket components add their own section here.
7. Names for the page: read them on the router with ubus as root (`zwrt_router.api router_get_modified_lan_hostname`
   first, then the `hostname` of `router_wireless_access_list` / `router_lan_access_list`), refreshed every minute,
   and return them as the optional `name` field (the app keeps its own names).

## Contract (`/api/v1`, session cookie required; POSTs need `X-Homenet: 1`)

`GET /api/v1/clients` → 200

```json
{
  "interval_s": 2,
  "limits": { "state": "active", "accelerator": false },
  "clients": [
    { "mac": "AA:BB:CC:DD:EE:FF", "online": true, "iface": "wlan2", "band": "5g", "guest": false,
      "down_bytes_per_s": 1250000, "up_bytes_per_s": 31000,
      "today": { "down": 1073741824, "up": 52428800 },
      "month": { "down": 21474836480, "up": 1073741824 },
      "counting_since": "2026-12-23T18:00:00Z",
      "limit": { "down_kbps": 5000, "up_kbps": 0 } }
  ]
}
```

- `down` = router → device (station tx), `up` = device → router (station rx), bytes. MAC upper case.
- `limits.state`: `off` (no limit saved), `active`, `paused` with `reason`: `stock_limit`, `power_saving` or
  `apply_failed` (absent otherwise). `accelerator`: the hardware path is on.
- `band`: `2.4g`, `5g`, `6g` or `""`. Offline entries (seen this month): `online: false`, `iface: ""`, speeds 0.
- `month` counts from the later of the period start and the last manual reset; `today` from the later of local
  midnight and the last reset. `counting_since` (RFC 3339, UTC) is where `month` starts.
- `limit` absent = none; a direction at 0 = unlimited.
- `name` (optional): the router's name for the device (user-set, else DHCP hostname); absent when unknown.

`POST /api/v1/clients/reset` `{"mac": "aa:bb:…"}` (any case) → 200 the client, counters zeroed. 400 `bad_request`,
404 `not_found` (never seen).

`POST /api/v1/clients/limit` `{"mac": "…", "down_kbps": 5000, "up_kbps": 0}` → 200 the client. Both 0 removes the
limit. A MAC not seen yet is allowed (applies when it shows up). 400 `bad_request`; 400 `limit_out_of_range` with
`min_kbps`, `max_kbps`; 409 `own_device`; 500 `internal` (nothing changed).

An older homenet answers 404 `not_found` on `/api/v1/clients`: the app hides the features.
