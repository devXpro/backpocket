> History: this runbook is from before the rename. Backpocket was then called homenet (binary `homenet`, folder `/data/homenet`, header `X-Homenet`), and the names and paths below are the ones of that time.

# Deploying homenet with profiles

How the profiles build went onto the router (2026-12-04): what ships, the deploy, the rollback and the after-deploy
leak checklist. Only one person or tool should work on the router at a time. ADB comes from the stock firmware itself:
sign in to the web admin's ubus API (`zwrt_web web_login`) and call `zwrt_bsp.usb set {"mode": "debug"}`; the port
goes back to normal at the next reboot.

## What ships

| File | Size | sha256 |
|---|---|---|
| New `homenet/bin/homenet-linux-arm64` → `/data/homenet/homenet` | 7405752 bytes | `4317268d541f40bf37d4a55a28b3f275b946cd0a5a1e68818bc425cc6372d4b9` |
| New `homenet/deploy/start.sh` → `/data/homenet/start.sh` | 1845 bytes | `ad35785ce85bd2656856c8a0adf0d6ba7f1f1dcf594d571ba53165b578f94bfa` |
| Deployed binary now (rollback) | 6029496 bytes | `41413b72d3ac940cf77a3a6dd3ce06a3c59439520d9705489e9fb99a704029dd` |
| Deployed `start.sh` now (rollback) | 1450 bytes | `52382fdf90f1a6159fc960fc6d0d913272bb7e06da101d456f511882ed159e73` |

- **Both files must be replaced.** The binary and `start.sh` belong together: `start.sh` now arms the IPv6 twin of the
  kill switch at boot (see "Current deployed binary: known leak"), and only the new binary knows that rule (it adopts
  it at start and removes it when switched off).
- Build: `GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o bin/homenet-linux-arm64
  ./cmd/homenet` with go1.25.9. The build is reproducible: the rollback binary rebuilt from its sources gave the same
  sha256, and two clean builds of the new one match.
- The growth (+1.3 MB) is almost all the QR decoder: `github.com/makiuchi-d/gozxing` v0.1.1, MIT (an MIT port of the
  Apache-2.0 ZXing), plus `golang.org/x/text` and `image/jpeg`, `image/png`.
- `start.sh` still runs `homenet serve -profile /data/homenet/profile.conf`, and its grep for `"enabled": *true` still
  matches the new `state.json`. Its only other change is `DIR=${HOMENET_DIR:-/data/homenet}` (the override is for the
  test; nothing on the router sets it).
- Rollback point for everything: the tag `homenet-deployed-2026-12-04` (sources; the binary rebuilds from it with the same sha256).

## Before you start

1. Locally, in `homenet/`: `go test ./...` passes (the boot-script test runs the real `start.sh` under dash, the
   nearest to busybox ash, against the fake router), `golangci-lint run ./...` reports 0 issues, the build and
   `shasum -a 256 deploy/start.sh` give the sha256 values above.
2. Read the current state from the page (or `GET /api/v1/status` with the app): on or off, handshake age. Leave it as
   it is: while serve restarts, the kernel keeps the tunnel and the kill switch.
3. Order the steps so the API stays reachable: in ADB (debug) mode the USB network disappears, so
   use the page from the iPhone on the router's Wi-Fi while ADB is on.

## Deploy steps

Since the autostart, `start.sh` restarts `homenet serve` 5 s after it exits, with whatever binary is
at `/data/homenet/homenet`. So the binary is replaced first and the running serve is stopped afterwards; the launcher
brings up the new one. `start.sh` is replaced with `mv` too: the running launcher keeps reading its old copy (a shell
reads its script as it goes, so never overwrite the file in place), and the new one runs from the next boot.

1. ADB on (see the top of this file); keep the admin password out of shell history and logs. Use `adb exec-out` for
   every command below (clean output, exit codes).
2. Check that the launcher loop runs (the new serve depends on it):
   `adb exec-out sh -c 'for p in /proc/[0-9]*; do c=$(tr "\0" " " <$p/cmdline 2>/dev/null); case "$c" in *start.sh*) echo "${p#/proc/} $c";; esac; done'`
   If nothing is printed, step 7 must start it: `adb exec-out sh -c 'nohup /data/homenet/start.sh >/dev/null 2>&1 &'`.
3. Push both files and verify:
   - `adb push bin/homenet-linux-arm64 /data/homenet/homenet.new` and `adb push deploy/start.sh /data/homenet/start.sh.new`
   - `adb exec-out sha256sum /data/homenet/homenet.new /data/homenet/start.sh.new`: `4317268d…72d4b9` and `ad35785c…f94bfa`
   - `adb exec-out chmod 755 /data/homenet/homenet.new /data/homenet/start.sh.new`
   - `adb exec-out sh -n /data/homenet/start.sh.new` (busybox syntax check; no output)
4. Keep the current files: `adb exec-out cp -p /data/homenet/homenet /data/homenet/homenet.prev` and
   `adb exec-out cp -p /data/homenet/start.sh /data/homenet/start.sh.prev`; check their sha256 (`41413b72…4029dd`,
   `52382fdf…159e73`).
5. Swap atomically (same filesystem; running processes keep their old files open):
   `adb exec-out mv /data/homenet/start.sh.new /data/homenet/start.sh` and
   `adb exec-out mv /data/homenet/homenet.new /data/homenet/homenet`
6. Stop the running serve by its pid, after checking it really is serve (a `ps | grep` also matches the adb shell's
   own command line):
   - `adb exec-out cat /data/homenet/serve.pid`
   - `adb exec-out sh -c 'tr "\0" " " </proc/PID/cmdline'` shows `/data/homenet/homenet serve -profile /data/homenet/profile.conf`
   - `adb exec-out kill PID` (SIGTERM: serve exits and leaves the tunnel as it is)
7. Within about 5 s the launcher starts the new binary. Check `adb exec-out tail -n 30 /data/homenet/serve.log`:
   - `imported /data/homenet/profile.conf as profile <id> (Home), now active; the file stays for older binaries`
   - `serving http://192.168.0.1:9191`, a `flushed LAN connections [...]` line, and no `error:` line.
8. Check the files (never print a `.conf`: the profile never leaves the router):
   - `adb exec-out ls -la /data/homenet /data/homenet/profiles`: `profiles` is `drwx------`, `<id>.conf` and
     `profiles.json` are `-rw-------`, `profile.conf` is still there;
   - `adb exec-out cat /data/homenet/state.json`: `{"enabled":true,"profile":"<id>"}` (or false), no keys;
   - `adb exec-out cat /data/homenet/profiles.json`: ids, names and dates only;
   - with the tunnel on: `adb exec-out ip -6 rule show` lists `91: from all iif br-lan unreachable` (the daemon added
     the IPv6 twin at its start).
9. Then run the checklist below. Its last step is a reboot, which also starts the new `start.sh` and puts the USB port
   back into `user` mode.

## What the first start does

- `profiles.json` does not exist yet, so serve imports the legacy `-profile` file (`/data/homenet/profile.conf`) as a
  profile named "Home" and makes it the active one. It writes `state.json` first (`{"enabled": <as before>,
  "profile": "<id>"}`), then `profiles/<id>.conf` (a byte-for-byte copy, 0600, directory 0700), then `profiles.json`.
  A crash in between repeats the import at the next start instead of leaving the tunnel without a profile.
- `profile.conf` is not touched: it stays the rollback path for the old binary.
- The import happens once. Later starts see `profiles.json` and skip it, even after every profile has been deleted, so
  a deleted "Home" never comes back by itself.
- If `profile.conf` cannot be parsed it is not imported (the log says why), and with the tunnel on, LAN traffic is held
  until the owner adds and picks a profile.
- Then serve applies the saved state in full, as every start does: with the tunnel on, LAN traffic is held for a
  moment (both kill switch rules, the guard chains), wg0 is reconfigured with "Home" (the same keys as before), and
  the LAN connections are flushed. Clients reconnect within seconds.

## Rollback

The old binary (`41413b72…`) reads `state.json` fine (it ignores the `"profile"` key; tested) and uses
`/data/homenet/profile.conf`, which the migration left in place. It ignores `profiles.json` and `profiles/`; leave
them, a later redeploy picks them up again. Roll back both files together, with the tunnel off:

1. Turn the tunnel off from the page or the app. The new binary then removes both kill switch rules and all its
   chains. Two reasons: the old binary does not know the IPv6 rule, so it would never remove it (LAN IPv6 would stay
   blocked while the tunnel is off, until a reboot with it off); and it has the stale-rule bug described below and
   keeps another profile's address on wg0, so starting it while another profile is active breaks DNS and the tunnel
   (no leak) until an off/on toggle.
2. `adb exec-out cp -p /data/homenet/homenet.prev /data/homenet/homenet.new` and
   `adb exec-out cp -p /data/homenet/start.sh.prev /data/homenet/start.sh.new`, check the sha256 (`41413b72…`,
   `52382fdf…`), then `mv` each over its live name as in deploy step 5. If the `.prev` copies are gone, take both from
   the snapshot tarball (`homenet/bin/homenet-linux-arm64`, `homenet/deploy/start.sh`).
3. Stop serve by its pid as in deploy step 6; the launcher starts the old binary.
4. Turn the tunnel on again. If the rollback had to happen with the tunnel on, run `ip -6 rule del pref 91` once the
   tunnel is off again, or reboot with it off.

Emergency stop of the whole thing, as before: `touch /data/homenet/DISABLE` (no autostart at the next boot), or
remove the rc.local hook.

## After-deploy checklist

Repeat the earlier deploy checks (the tunnel, the kill switch, DNS through the tunnel, the autostart), plus the switch
and the early IPv6 block, and write the results down.

1. **Page and app.** `http://192.168.0.1:9191` from the iPhone: the login works, the status card shows "Profile:
   Home" and "Kill switch: armed", the profile list shows "Home" ticked. The app's Home Route card still works
   (status, on/off).
2. **Leak tests** (tunnel on, iPhone on the U60 Wi-Fi), as in log 04:
   - ifconfig.me shows the home IP;
   - an extended DNS leak test (dnsleaktest.com or ipleak.net) shows only the home side's resolvers;
   - test-ipv6.com shows no IPv6 (LAN IPv6 is unreachable);
   - on the router: `ip rule show` and `ip -6 rule show` both list `91: from all iif br-lan unreachable`, and the
     counters move: `iptables -t nat -L HOMENET_PRE -v -n` (DNAT to 10.5.5.1).
3. **Kill switch**, as in log 04: `ip link del dev wg0`, then
   `ip route get 1.1.1.1 from 192.168.0.100 iif br-lan` answers "Network unreachable" and the iPhone loads nothing;
   `ip -6 route get 2001:4860:4860::8888 from <the iPhone's IPv6> iif br-lan` is unreachable too. The watchdog
   rebuilds wg0 within 30 s (no manual `homenet up` needed now) and the home IP is back.
4. **Switch the profile while on.** Add a second profile from the page: once with pasted text, once with a `.conf`
   file and once with a photo of the QR code taken with the iPhone camera (note how long the router takes to read the
   photo); check the preview (address, endpoint, DNS, full tunnel). A second Deco client works for a real switch.
   - In an adb shell, start a watcher first:
     `while :; do echo $(ip rule show | grep -c '^91:') $(ip -6 rule show | grep -c '^91:'); sleep 0.2; done`.
     It must print `1 1` the whole time.
   - Tap the second profile on the page (it asks first), then check: `iptables -t nat -S HOMENET_PRE` holds only the
     new profile's DNS, `ip -4 addr show dev wg0` only the new address, the page shows the new profile, and
     ifconfig.me shows its exit. Switch back to "Home" the same way.
   - Failure case: add a copy of a profile with `Endpoint = nonexistent.invalid:51820`, switch to it while on. The
     page answers with an error and "No link to home yet", the iPhone loads nothing (held: both rules 91 present,
     rule 90 absent, test-ipv6 shows no IPv6). Switch back to "Home": it works. Delete the test profile (deleting the
     active one is refused while on).
5. **Mobile-data drop**, as in log 07: log every 3 s the WAN state, `ip rule show | grep -c '^9[01]:'`,
   `ip -6 rule show | grep -c '^91:'`, and the first rule of `iptables -S FORWARD` and of `ip6tables -S FORWARD`,
   while running `ubus call zwrt_data set_wwaniface '{"source_module":"web","cid":1,"enable":0}'` and, about 40 s
   later, the same with `"enable":1`. Expect both kill switch rules and steering on throughout and test-ipv6 empty on
   the iPhone right after the WAN returns, even while QCMAP has pushed our FORWARD jumps down (the watchdog moves them
   back within 30 s); a fresh handshake soon after the WAN returns. Note whether the ip6tables jump moves: that is the
   third condition of the known leak below.
6. **IPv6 blocked from the first second after boot**, as in log 08: with the tunnel on, reboot with
   `ubus call zwrt_mc.device.manager device_reboot '{"moduleName":"web"}'`. Then:
   - `serve.log` has `start.sh: … uptime=<t> tunnel was on: kill switch armed early (IPv4 and IPv6)`, and `<t>` is
     earlier than the uptime of the first `homenet:` line after it and earlier than Wi-Fi (hostapd) in log 08 (36 s);
   - `ip -6 rule show` lists `91: from all iif br-lan unreachable` exactly once (start.sh's rule, adopted by the
     daemon, not duplicated);
   - the iPhone, as soon as it rejoins the Wi-Fi and before the page turns green, gets nothing over IPv6
     (test-ipv6.com, or an IPv6-only site);
   - `serve.log` shows no new import, and the page shows "Home" connected.
   Repeat once with the tunnel off: it stays off, `ip rule show` and `ip -6 rule show` have no rule 91, and IPv6 works
   on the iPhone. The USB port is back in `user` mode.

## Current deployed binary: known leak

The binary on the router before this build (`41413b72…`, with its `start.sh`) can let LAN traffic out with the
tunnel on, under these exact conditions:

1. **The tunnel is switched on while the home endpoint does not resolve** (DNS through the operator fails, the WAN is
   down, or the DDNS name does not resolve): the deployed binary resolves the endpoint before it changes anything, so
   nothing is applied, **no kill switch at all**. IPv4 and IPv6 leave through the operator while the page says "No link
   to home yet / Internet is blocked until the tunnel is up (kill switch)". It lasts until a 30 s repair resolves the
   endpoint and completes the Up.
2. **After a boot with the tunnel on, IPv6 stays open until the first successful Up.** `start.sh` arms only the IPv4
   rule 91. LAN clients get global IPv6 from the operator, and the only IPv6 block (the `HOMENET6_FWD` chain) comes
   with the daemon's first successful Up. When the endpoint resolves at the daemon's start (as in log 08, tunnel up at
   36-37 s) the window is about a second; when the cellular data is not up yet at that moment, it lasts until the
   repair after the endpoint resolves (up to 30 s more).
3. **Probably also after WAN events** (inferred, not measured): QCMAP rebuilds FORWARD when the mobile data reconnects
   and pushed our IPv4 jump down for 13-28 s in log 07. For IPv4 that is harmless (rule 91 works at the routing
   level), but if it does the same in ip6tables, LAN IPv6 passes fw3's `zone_lan_forward` for that time. Checklist
   step 5 measures it.

Until the deploy: check that the page turns green after switching the tunnel on, and avoid switching it on while the
mobile data is down. The new build closes all three: every switch holds first (both rules 91, the guard chains) and
only then resolves; `start.sh` arms the IPv6 rule 91 at boot next to the IPv4 one; and IPv6 is blocked by a routing
rule that firewall rebuilds cannot move.

## Findings that matter for the live router (the deployed binary `41413b72…`)

### 1. `firewall.Ensure` never removed stale rules

- **What.** `Ensure` only added missing rules (`-C`, then `-A`). Rules the plan no longer had stayed. When a profile's
  DNS server changes, the new DNAT rules land below the old ones, and the old ones match first: LAN DNS keeps going to
  the old server. A profile without DNS keeps the old redirect and its guard. Confirmed with a test against the old
  code (`TestEnsureReplacesStaleDNSTarget`, `TestSyncTearsDownChainsThePlanLacks` fail on it).
- **Can it bite today, with one profile? No.** With one unchanged `/data/homenet/profile.conf` the plan is the same
  on every repair, so nothing can go stale. Daemon restarts re-check the same rules, and QCMAP's FORWARD rebuilds
  (log 07) move only our jumps, never the contents of the HOMENET_* chains. It could only happen if `profile.conf`
  were edited by hand (DNS changed or removed) while the tunnel is on and serve keeps running. Even then the effect is
  broken DNS, not a leak: the stale redirect still points into the tunnel and the guard still rejects LAN DNS to
  dnsmasq. Switching the tunnel off clears it, because `Down` tears down every HOMENET chain.
- **Why it matters now.** With profiles, changing the DNS target is routine (every switch between profiles with
  different DNS servers). The new `Ensure` keeps each chain exactly at plan: it appends the planned rules first and
  then deletes the old ones from the top, so the redirect never lapses for a moment. The new `Sync` also tears down
  chains the plan lacks. Rollback note: the old binary still has the bug (see Rollback, step 1).

### 2. The kill switch had holes for IPv6 and for a failing switch-on

See "Current deployed binary: known leak" for the conditions. What the new build does:

- every switch (the owner's toggle, a profile change, the daemon's start) holds first: IPv4 rule 91, its IPv6 twin,
  the guard chains (LAN IPv6 forwarding, LAN DNS to the router), then the steering rule is removed; only then is the
  endpoint resolved. A failing switch answers `502` and keeps LAN traffic held;
- the IPv6 twin (`ip -6 rule add iif br-lan unreachable pref 91`) blocks forwarded LAN IPv6 at the routing level, like
  the IPv4 rule; the `HOMENET6_FWD` chain stays as a second layer;
- `start.sh` adds the same IPv6 rule at boot next to the IPv4 one, with the same identity the daemon checks, so the
  daemon adopts both (tested: the real script under dash against the fake router, then the daemon on that state; no
  duplicate, nothing left after switching off, and nothing at all when the tunnel was off);
- the watchdog's repair rebuilds through the same hold when wg0 is missing, so the guard chains are kept on top even
  while the endpoint does not resolve;
- the LAN connections are flushed after every switch, also a failed one, so a flow that Qualcomm IPA offloaded earlier
  cannot keep running in hardware past the kill switch.

### 3. Parse errors could quote a key

The old parser put the offending value into its errors (a key pasted into `Endpoint` came back verbatim), and
`last_error` is served by `/api/v1/status`. With the one hand-placed, valid profile this never happened. The new
parser names only the line and the field.
