# Backpocket HTTP API (v1)

The contract between Backpocket (the daemon on the router) and its clients: the Pocket Router iOS app, Backpocket's own
page and Backpocket Setup. Base URL `http://192.168.0.1:9191` (the address `backpocket serve` listens on). Every response is
JSON except the page (`GET /`) and `204 No Content`.

Changes to this API are additive. The section "Deviations and additions" at the end lists every place where this
document goes beyond or differs from the original specification of the VPN profiles build.

## Rules for every request

- **Host check (DNS rebinding guard).** The `Host` header must be exactly the address the page listens on: the
  router's LAN address and port 9191, `192.168.0.1:9191` on a stock LAN (it follows the LAN when the owner changes it).
  Anything else gets `421 {"error": "unknown host", "code": "unknown_host"}`, before any other check.
- **Session.** Every endpoint except the page, login and logout needs the session cookie `backpocket_session` (set by
  login, HttpOnly, SameSite=Strict, 30 days). Without it: `401 {"error": "login required", "code": "login_required"}`.
  The `error` text `login required` is fixed: the app detects Backpocket by it.
- **CSRF.** Every state change (POST, PATCH, PUT, DELETE, including login and logout) needs the header
  `X-Backpocket: 1`. Without it: `403 {"error": "missing X-Backpocket header", "code": "missing_header"}`. This check
  comes before the session check.
- **Old names (deprecated).** Backpocket was called homenet before, and Pocket Router up to 1.0.6 still uses the old
  names, so both stay accepted: the header `X-Homenet: 1` works wherever `X-Backpocket: 1` does, and the cookie
  `homenet_session` wherever `backpocket_session` does. Login sets both cookies with the same session, the old one
  first (1.0.6 reads the first `homenet_session` in the joined `Set-Cookie`); logout clears both. New clients should
  send only the new names.
- **Errors** are `{"error": "<English text>", "code": "<stable code>"}`. Clients show their own text per `code`; the
  `error` text is for logs and may change. Unknown paths answer `404 {"error": "not found", "code": "not_found"}`.
- **Secrets.** No response, log line or error ever contains a private key or a preshared key. Parse errors name the
  line and the field, never the text that was sent.

## Objects

### Summary

The redacted view of a WireGuard client config (`wgconf.Summary`). The peer key is public.

| Field | Type | Notes |
|---|---|---|
| `address` | string | first IPv4 address of `[Interface]`, e.g. `10.5.5.7/32` |
| `dns` | string | first IPv4 DNS server; absent when the config has none (LAN DNS then goes through the operator) |
| `mtu` | int | absent when the config sets none |
| `peer_public_key` | string | base64 |
| `has_preshared_key` | bool | |
| `endpoint` | string | `host:port` as written; the host is the home's public name or address: do not log it |
| `allowed_ips` | [string] | as written; Backpocket always routes everything (0.0.0.0/0) through the tunnel anyway |
| `persistent_keepalive_s` | int | absent when not set |
| `full_tunnel` | bool | `allowed_ips` covers `0.0.0.0/0` |

### Profile

```json
{
  "id": "k3j5h2ab",
  "name": "Home",
  "active": true,
  "created_at": "2026-12-04T10:00:00Z",
  "summary": { "address": "10.5.5.7/32", "dns": "10.5.5.1", "peer_public_key": "…", "has_preshared_key": false,
               "endpoint": "home.example.net:51820", "allowed_ips": ["0.0.0.0/0"], "persistent_keepalive_s": 25,
               "full_tunnel": true }
}
```

- `id`: opaque short string (today 8 characters of `a-z2-7`; treat it as opaque), stable across renames. Empty only
  in a dry run.
- `active`: this is the profile the tunnel uses (or will use when switched on). At most one profile is active. It does
  not say whether the tunnel is on; see `GET /api/v1/status`.
- `created_at`: RFC 3339, UTC, whole seconds.
- `summary`: `null` only if the profile's file on the router cannot be read (should never happen).

### Status

`GET /api/v1/status` and `POST /api/v1/tunnel` return the same object:

```json
{
  "enabled": true,
  "state": "connected",
  "tunnel": { "link": true, "kill_switch": true, "kill_switch_ipv6": true, "steering": true, "endpoint": "203.0.113.7:51820",
              "last_handshake": "2026-12-04T10:00:00Z", "handshake_age_s": 12, "rx_bytes": 1048576, "tx_bytes": 524288 },
  "profile": { "address": "10.5.5.7/32", "…": "the active profile's Summary" },
  "active_profile": { "id": "k3j5h2ab", "name": "Home" },
  "last_error": "resolve endpoint: lookup home.example.net: no such host",
  "changed_at": "2026-12-04T09:58:00Z"
}
```

| Field | Notes |
|---|---|
| `enabled` | the owner's switch |
| `state` | `off`; `connected` (link up and a handshake younger than 3 minutes); `connecting` (switched on, LAN traffic held by the kill switch until the tunnel works) |
| `tunnel` | live kernel state: `link` (wg0 has a peer), `kill_switch` (the IPv4 ip rule `iif br-lan unreachable` at 91), `kill_switch_ipv6` (**new**, its IPv6 twin: forwarded LAN IPv6 unreachable), `steering` (the ip rule `iif br-lan lookup 100` at 90; rules are known by these selectors, not by the preference alone), `endpoint`, `last_handshake`, `handshake_age_s` (the last three absent before the first handshake), `rx_bytes`, `tx_bytes` |
| `profile` | Summary of the active profile; absent when none is active |
| `active_profile` | **new**, `{"id", "name"}` of the active profile; absent when none is active |
| `last_error` | why the last apply failed; absent when it worked |
| `changed_at` | when the owner last changed the switch or picked another profile with `POST /api/v1/tunnel` (since the daemon started) |

### Client

One device's traffic and speed limit (`GET /api/v1/clients` lists them; reset and limit return one).

```json
{ "mac": "AA:BB:CC:DD:EE:FF", "name": "Kid's iPad", "online": true, "iface": "wlan2", "band": "5g", "guest": false,
  "down_bytes_per_s": 1250000, "up_bytes_per_s": 31000,
  "today": { "down": 1073741824, "up": 52428800 },
  "month": { "down": 21474836480, "up": 1073741824 },
  "counting_since": "2026-11-30T23:00:00Z",
  "limit": { "down_kbps": 5000, "up_kbps": 0 } }
```

| Field | Notes |
|---|---|
| `mac` | upper case with colons |
| `name` | optional: the router's name for the device (the name set in the stock admin, else its DHCP host name); absent when unknown. Pocket Router keeps its own names. |
| `online` | associated to the router's Wi-Fi at the last poll |
| `iface`, `band`, `guest` | the Wi-Fi interface (`wlan2`), its band (`2.4g`, `5g`, `6g`) and whether it is a guest network; `""`, `""`, `false` when offline |
| `down_bytes_per_s`, `up_bytes_per_s` | speed over the last poll (2 s); 0 offline and on the first reading of a new association |
| `today`, `month` | bytes; `down` = router → device (the station's tx counter), `up` = device → router (rx) |
| `counting_since` | RFC 3339, UTC: where `month` starts, the later of the monthly period start (local midnight of the router's "clear day", `zwrt_data get_wwandst_clearday`; the 1st when that is off) and the last manual reset. `today` starts at the later of local midnight and the last reset. |
| `limit` | absent = none; a direction at 0 = unlimited |
| `self` | **new**, only in `GET /api/v1/clients`: `true` on the device that sent the request (its IP → MAC through the router's ARP and IPv6 neighbour tables, as for the 500 kbit/s floor of `POST /api/v1/clients/limit`); absent on every other device, and absent in the answers of reset and limit |

Counters come from the Wi-Fi driver (`iw dev wlanX station dump`), the only per-device numbers on this router that see
traffic the IPA hardware offload forwards. They cover Wi-Fi clients only (USB and cable clients are not listed).
Station counters restart when a device re-associates or changes band; Backpocket counts across that. Records of devices
not seen for 62 days are dropped.

## Endpoints

### `GET /`

The page (HTML). No session needed; it shows the login form when the API answers 401.

### `POST /api/v1/login`

Body `{"password": "<router admin password>"}`. Backpocket checks it with the router's own login and never stores it.

| Result | Body |
|---|---|
| `200` | `{"ok": true}` and the session cookie, twice: `homenet_session` (deprecated) and `backpocket_session` |
| `400` | `{"error": "password required", "code": "password_required"}` |
| `401` | `{"error": "wrong password", "code": "wrong_password"}` (answered after a 1 s delay) |
| `429` | `{"error": "locked", "code": "locked", "retry_after_s": 300}`: the router's own lockout after 5 failures |
| `502` | `{"error": "router login check failed", "code": "login_check_failed"}` |
| `500` | `{"error": "cannot create session", "code": "internal"}` |

### `POST /api/v1/logout`

Body ignored. `200 {"ok": true}`, both cookies are cleared. Needs `X-Backpocket` but no session.

### `GET /api/v1/status`

`200` with the Status object.

### `POST /api/v1/tunnel`

Body `{"enabled": true|false, "profile": "<id>"}`. `profile` is optional; without it (or with `""`) the call
behaves as before: it switches the tunnel with the active profile. With it, the profile also becomes the active one.

| Case | Result |
|---|---|
| applied | `200` with the Status |
| saved, but applying failed (DNS, netlink, …) | `502` with the Status; `last_error` says why, LAN traffic stays held by the kill switch, and Backpocket retries every 30 s. Same as before. |
| `enabled: true` and no profile active (none given, none chosen) | `409 {"code": "no_profile"}`; nothing changes |
| `profile` unknown | `404 {"code": "not_found"}`; nothing changes |
| body is not `{"enabled": bool, …}` | `400 {"code": "bad_request"}` |
| state file cannot be written | `500 {"code": "internal"}`; nothing changes |

Switching the active profile while the tunnel is on never lets LAN traffic out: the kill switch stays armed, LAN
traffic is held while wg0 is reconfigured in place, the DNS redirect follows the new profile, and the LAN connections
are flushed afterwards (clients reconnect within seconds). If the new profile fails, traffic stays held, the call
answers `502`, and the owner can switch back. `{"enabled": false, "profile": "<id>"}` chooses a profile while the
tunnel stays off (nothing changes on the router).

```
POST /api/v1/tunnel
Cookie: backpocket_session=…
X-Backpocket: 1
Content-Type: application/json

{"enabled": true, "profile": "q7rn2mxa"}

200 OK
{"enabled": true, "state": "connecting", "tunnel": {…}, "profile": {…}, "active_profile": {"id": "q7rn2mxa", "name": "Office"}}
```

### `GET /api/v1/profiles`

`200 {"profiles": [Profile, …]}` in the owner's order (oldest first; new profiles go to the end). An empty store
answers `{"profiles": []}`.

### `POST /api/v1/profiles`

Adds a profile. Two body forms:

- JSON: `Content-Type: application/json`, `{"name": "Office", "config": "[Interface]\n…"}`.
- Multipart: `Content-Type: multipart/form-data` with a text field `name` plus exactly one source:
  - `config`: the config as a text field;
  - `file`: a `.conf` file (any file name; the content is what counts);
  - `qr`: a JPEG or PNG photo or screenshot of the QR code; the router decodes it (pure Go, no browser feature
    needed).

  Empty parts (a file input left empty) are ignored, unknown fields are ignored, and two or more non-empty sources are
  a `bad_request`. With no source at all the config is empty, which answers `missing_field`.

`?dry_run=1` runs every check and returns the Profile **without saving it** (the preview): `id` is `""`, `active` is
`false`, `created_at` is the current time. In a dry run the name may be left out (preview first, name later); a given
name is checked like a real save. Any other value of `dry_run` saves.

| Result | Body |
|---|---|
| saved | `201` with the Profile (`active: false`; choose it with `POST /api/v1/tunnel`) |
| dry run passed | `201` with the preview Profile (nothing saved) |
| an error | see the codes below |

The checks run in this order, so the cheap answers come before an image is decoded: the request itself
(`bad_request`, `too_large` for the body or a part), the profile limit, the name, then the QR decode, the config size
and the config itself.

```
POST /api/v1/profiles?dry_run=1
Cookie: backpocket_session=…
X-Backpocket: 1
Content-Type: multipart/form-data; boundary=x

--x
Content-Disposition: form-data; name="name"

Parents
--x
Content-Disposition: form-data; name="qr"; filename="IMG_0412.JPG"
Content-Type: image/jpeg

<JPEG bytes>
--x--

201 Created
{"id": "", "name": "Parents", "active": false, "created_at": "2026-12-04T10:00:00Z",
 "summary": {"address": "10.7.7.2/32", "dns": "10.7.7.1", "peer_public_key": "…", "has_preshared_key": false,
             "endpoint": "parents.example.net:51820", "allowed_ips": ["0.0.0.0/0"], "full_tunnel": true}}
```

### `PATCH /api/v1/profiles/{id}`

Body `{"name": "<new name>"}`. `200` with the Profile; the id stays. Renaming a profile to its own name in another
case is allowed. Errors: `not_found`, `name_required` (also for a body without `name`), `name_too_long`,
`name_taken`, `bad_request` (not JSON), `too_large` (body over 4 KiB).

### `DELETE /api/v1/profiles/{id}`

`204` with no body. The profile's file is removed from the router.

- The active profile while the tunnel is on: `409 {"code": "active_profile"}`. Switch to another profile or turn the
  tunnel off first.
- The active profile while the tunnel is off: allowed; afterwards no profile is active, and switching the tunnel on
  without naming a profile answers `409 no_profile`.
- Unknown id: `404 not_found`.

### `GET /api/v1/clients`

```json
{ "interval_s": 2,
  "limits": { "state": "paused", "reason": "stock_limit", "accelerator": false },
  "clients": [Client, …] }
```

- `interval_s`: how often the counters are read; poll no faster while showing live speed.
- `clients`: devices online now, devices seen since the start of the monthly period, and devices with a saved limit
  (also one never seen yet), by this period's usage (down + up, largest first).
- `limits.state`: `off` (no limit saved), `active`, `paused` with `reason`:
  - `stock_limit`: the router's own speed limit is on (`zwrt_router.qos.total_limit_switch` or
    `st_total_limit_switch`); Backpocket removes its rules and leaves the router's QoS alone while it lasts;
  - `power_saving`: Power Saving is on (`zwrt_zte_mc.power.power_saver_mode`), same;
  - `apply_failed`: applying the limits failed, or the router's own internet check (one DNS query to 1.1.1.1) worked
    before the change and failed three times in the 30 s after it; everything was undone. The limits stay saved and
    are tried again after the next `POST /api/v1/clients/limit` (any value) or a restart of Backpocket.
- `limits.accelerator`: the hardware path (IPA) is on. Backpocket switches it off while a limit is applied and the tunnel
  is off (without that, tc never sees the traffic), and back on when it is no longer needed, unless the router's own
  QoS owns it. Read every 10 s.
- `reason` is absent unless `state` is `paused`.

An older build answers `404 not_found` here: the app hides the features. So does this one when the file
`/data/backpocket/CLIENTS_OFF` existed at its start (the owner's off switch for this part).

### `POST /api/v1/clients/reset`

Body `{"mac": "aa:bb:cc:dd:ee:ff"}` (any case, `:` or `-`). Zeroes `today` and `month` and moves `counting_since` to
now; saved at once.

| Result | Body |
|---|---|
| `200` | the Client |
| `400 bad_request` | not JSON, or `mac` is not an Ethernet MAC |
| `404 not_found` | Backpocket has no record of the MAC |
| `500 internal` | the file could not be written; nothing changed |

### `POST /api/v1/clients/limit`

Body `{"mac": "…", "down_kbps": 5000, "up_kbps": 0}`. Both fields are required; 0 is unlimited, both 0 removes the
limit. A MAC not seen yet is allowed: the limit applies when it shows up. Saved at once; the rules follow within a
second (the call does not wait for them or for the 30 s internet check: read `limits` afterwards).

| Result | Body |
|---|---|
| `200` | the Client, with its new `limit` (absent when removed) |
| `400 bad_request` | not JSON, a bad MAC, a missing or non-integer `down_kbps` / `up_kbps` |
| `400 limit_out_of_range` | a direction outside 100 … 1 000 000 kbit/s (and not 0): `{"error", "code", "min_kbps": 100, "max_kbps": 1000000}`; on the device sending the request (its IP → MAC through the router's ARP and IPv6 neighbour tables) the floor is 500: `"min_kbps": 500` |
| `409 own_device` | only from builds before 2026-12-23 evening, which refused any limit on the requester's own device |
| `500 internal` | the file could not be written; nothing changed |

How limits work on the router: download with an htb root on each Wi-Fi interface (a class per limited device, a u32
filter on the destination MAC; other traffic is not shaped), upload with an ingress qdisc on each Wi-Fi interface whose
u32 filter on the source MAC redirects into an unused ifb with an htb root. Rules are checked every 10 s and rebuilt
after a Wi-Fi restart. Nothing survives a reboot except the saved limits, which Backpocket applies again at start.

### `GET /api/v1/system`

Backpocket's version, its updates and the router it runs on. Needs a session like the other reads. Builds before 1.0
answer `404 not_found` here; with no session a 1.0 build answers `401 login_required`, so a client can tell the two
apart before signing in.

```json
{ "version": "1.0.0", "commit": "abc1234", "channel": "stable", "auto_install": false,
  "model": "MU5250", "firmware": "BD_STDPLMU5250V1.0.0B02", "uptime_s": 5400, "router_uptime_s": 86400,
  "hook": "installed",
  "update": { "state": "available", "checked_at": "2026-12-24T10:00:00Z",
              "available": { "version": "1.0.1", "size": 8655841, "notes_url": "https://github.com/devXpro/backpocket/releases/tag/v1.0.1",
                             "date": "2026-12-24T09:00:00Z", "prerelease": false },
              "last": { "kind": "installed", "version": "1.0.0", "from": "1.0.0-beta.3", "at": "2026-12-23T18:00:00Z" } } }
```

| Field | Notes |
|---|---|
| `version`, `commit` | this build (`dev` and the git commit for a local build) |
| `channel` | `stable` (the newest release that is not a pre-release) or `beta` (the newest of all) |
| `auto_install` | install updates without asking; off by default (the router is often on paid data) |
| `model`, `firmware` | from the router's own `uci get zwrt_common_info common_config`, as the stock web page reads them; `""` until ubus answers |
| `uptime_s`, `router_uptime_s` | seconds since Backpocket started, and since the router booted |
| `hook` | the autostart line in `/etc/rc.local`: `installed` or `absent` (a firmware update removes it: Backpocket Setup's Repair puts it back) |
| `update.state` | `idle` (nothing newer, or not checked yet), `checking`, `available`, `downloading` (`downloaded` of `available.size` bytes), `installing` (the checks and the swap; then Backpocket restarts into the new build and stays `installing` until that build has run healthy for 5 minutes, when the update is confirmed), `failed` (`reason` says why, e.g. no connection or a file that does not match), `rolled_back` (`rolled_back_from`: the new build did not start and the launcher went back; shown until the next check), `needs_setup` (the update on offer changes the launcher, which only Backpocket Setup installs; `reason` says so) |
| `update.checked_at` | the last finished check; absent before the first |
| `update.available` | the update on offer: `version`, `size` (the bytes Install downloads: the binary), `notes_url`, `date`, `prerelease`, `needs_setup` (`true` when only Backpocket Setup can install it; absent otherwise); absent when none. Never this build's own version or an older one, nor a version rolled back on this router |
| `update.last` | the last event, kept across restarts: `kind` is `installed` (`version`, `from`), `failed` (`version`, `reason`), `rolled_back` (`version` that failed, `from` the build running now, `reason`) or `stopped` (the launcher gave up on a Backpocket that kept failing, until the router restarted); `at` is RFC 3339 UTC |

Checks run once a day and on demand and download only the release's manifest and signature (a few KB); only Install,
or auto-install, downloads the build. The stable channel reads the latest release through GitHub's download links,
never its API; the beta channel lists releases through the API (60 requests an hour per address, shared behind a
carrier's NAT) and, when that limit is reached, checks the latest stable release instead for that time.

### `POST /api/v1/system/update/check`

Starts a check in the background. Body ignored. `202` with the System object (`update.state` is `checking`); poll
`GET /api/v1/system` until it settles. During an install, and until an update is confirmed: `409 busy`. During a
check it only answers.

### `POST /api/v1/system/update/install`

Downloads and installs the update on offer, in the background. Body `{"version": "1.0.1"}` (optional): the version the
owner saw. `202` with the System object (`downloading`). Only the binary is downloaded and swapped. When it is in
place Backpocket restarts into it: the API is gone for a few seconds, then `version` is the new one, the state stays
`installing` for 5 minutes of healthy uptime, and then `update.last` says `installed`. A new build that keeps failing
before that is rolled back by the launcher (`rolled_back`), also across reboots.

| Result | Body |
|---|---|
| `202` | the System object |
| `409 no_update` | nothing on offer: check first |
| `409 version_changed` | the update on offer is another version now |
| `409 needs_setup` | the update changes the launcher: only Backpocket Setup installs it |
| `409 busy` | a check or an install is running, or the last update is not confirmed yet |
| `400 bad_request` | the body is not JSON |

### `PUT /api/v1/system/settings`

Body `{"channel": "stable"|"beta", "auto_install": true|false}`, either or both. `200` with the System object. Another
channel drops the update on offer (check again). `400 bad_request` for an unknown channel, a wrong type or neither
field.

### `POST /api/v1/system/uninstall`

Removes Backpocket. Body `{"password": "<router admin password>"}`: the admin password again, checked with the router's
own login like `POST /api/v1/login` (same answers: `400 password_required`, `401 wrong_password` after 1 s, `429
locked`, `502 login_check_failed`). Then Backpocket writes STOP and removes its `/etc/rc.local` line, and only then
answers `202 {"ok": true}`: from that moment nothing starts it again. After the answer it stops: it undoes the
tunnel, the speed limits and the accelerator, removes its folder (and an old `/data/homenet`), and exits. The router
works as before; restart it to finish. An `/etc/rc.local` of a shape Backpocket does not edit keeps its line, which
does nothing once the folder is gone; the answer then is `202 {"ok": true, "hook_left": true}`. If the first part
fails, nothing is answered as done and nothing stays changed (the STOP written is deleted again, so Backpocket goes
on as before): `500` with `stop_failed`, `rclocal_unreadable` or `rclocal_write_failed`.

## Limits

| What | Limit | Code |
|---|---|---|
| config text (JSON `config`, multipart `config` or `file`, decoded QR text) | 16 KiB | `too_large` |
| JSON request body of `POST /api/v1/profiles` | 64 KiB | `too_large` |
| QR image (`qr` part) | 10 MiB | `too_large` |
| QR image dimensions | 50 megapixels, and a decoded size of at most 200 MB | `too_large` |
| multipart request body | 11 MiB | `too_large` |
| profiles | 20 | `limit_reached` |
| name | 1-40 characters after trimming, unique without regard to case | `name_required`, `name_too_long`, `name_taken` |

Names are normalized before the checks: invalid UTF-8 becomes U+FFFD, control characters (tabs, line breaks) become
spaces, and the result is trimmed. Characters are counted as Unicode code points.

A config must have exactly one `[Interface]` with `PrivateKey` and an IPv4 `Address`, and exactly one `[Peer]` with
`PublicKey` and `Endpoint`. `DNS`, `MTU` (1280-1500), `PresharedKey`, `AllowedIPs` and `PersistentKeepalive` are
optional. wg-quick extras (`PostUp`, `Table`, …) are ignored and never run. Windows line endings and a byte order
mark are fine.

## Error codes

| Code | HTTP | Where | Meaning |
|---|---|---|---|
| `invalid_config` | 400 | create | not a WireGuard client config (syntax, a bad key or value, an unknown section, two `[Interface]`) |
| `too_many_peers` | 400 | create | more than one `[Peer]` |
| `missing_field` | 400 | create | a required section or field is missing (also an empty config) |
| `name_required` | 400 | create, rename | the name is empty after trimming (a dry run may omit it) |
| `name_too_long` | 400 | create, rename | the name is longer than 40 characters after trimming |
| `name_taken` | 409 | create, rename | another profile has this name (case does not matter) |
| `not_found` | 404 | rename, delete, tunnel, clients, any unknown path | no such profile, client (or route) |
| `active_profile` | 409 | delete | the profile is active and the tunnel is on |
| `limit_reached` | 409 | create | there are already 20 profiles |
| `too_large` | 413 | create, rename | a size limit above |
| `qr_not_found` | 400 | create | no readable QR code in the image |
| `qr_not_wireguard` | 400 | create | the QR code holds something else (no `[Interface]`) |
| `unsupported_image` | 415 | create | not a readable JPEG or PNG (HEIC, GIF, a damaged file, …) |
| `no_profile` | 409 | tunnel | switching on while no profile is active |
| `bad_request` | 400 | create, rename, tunnel, clients, system | malformed request: not JSON, a wrong `Content-Type`, two sources in one form, a bad MAC, a missing limit field or an unknown channel |
| `limit_out_of_range` | 400 | clients/limit | a limit outside 100 … 1 000 000 kbit/s; the body adds `min_kbps` and `max_kbps` |
| `own_device` | 409 | clients/limit | older builds only: the requester's own device could not be limited (now it can, from 500 kbit/s) |
| `login_required` | 401 | every endpoint with a session | no or expired session |
| `missing_header` | 403 | every state change | no `X-Backpocket: 1` (nor the old `X-Homenet: 1`) |
| `unknown_host` | 421 | everything | wrong `Host` header |
| `password_required` | 400 | login, uninstall | no password in the body |
| `wrong_password` | 401 | login, uninstall | |
| `locked` | 429 | login, uninstall | the router's login is locked; `retry_after_s` says for how long |
| `login_check_failed` | 502 | login, uninstall | the router's own login could not be run |
| `busy` | 409 | system/update | a check or an install is running, or the last update is not confirmed yet |
| `no_update` | 409 | system/update/install | nothing on offer |
| `version_changed` | 409 | system/update/install | the update on offer is another version than the one asked for |
| `needs_setup` | 409 | system/update/install | the update changes the launcher: only Backpocket Setup installs it |
| `stop_failed`, `rclocal_unreadable`, `rclocal_write_failed` | 500 | system/uninstall | STOP or the removal of the rc.local line failed; nothing was removed |
| `internal` | 500 | anywhere | the router failed (a full disk, say); the text says what |

## Deviations and additions (relative to the brief's contract)

1. **Codes beyond the brief's list.** `no_profile` (409) and `name_too_long` (400) were added by the coordinator on
   2026-12-04 and are implemented as given. The brief asked for a code on every error, so the errors that existed
   before profiles got codes too: `login_required`, `missing_header`, `unknown_host`, `password_required`,
   `wrong_password`, `locked`, `login_check_failed`, `internal`, plus `bad_request` for malformed requests. Their
   `error` texts and HTTP statuses are unchanged (`login required` included); only `code` was added.
2. **`421` and unknown paths now answer JSON** (`unknown_host`, `not_found`). They answered plain text before.
3. **Dry run status.** The brief gives one result for `POST /api/v1/profiles` ("201 with the Profile"), so a dry run
   also answers `201`, with `id: ""` and nothing saved. Clients should accept any 2xx as success.
4. **A dry run may omit the name** (the preview before the owner names the profile). A given name is fully checked.
5. **HTTP statuses of the new codes** were not in the brief except `409 active_profile`; they are as listed in the
   table above (`name_taken`, `limit_reached` and `no_profile` are `409`, `too_large` is `413`, `unsupported_image`
   is `415`, `not_found` is `404`, the other validation errors are `400`).
6. **Names are normalized** (control characters to spaces, invalid UTF-8 to U+FFFD) instead of being refused, so no
   name code beyond `name_required`, `name_too_long` and `name_taken` exists.
7. **`"profile": ""` in `POST /api/v1/tunnel`** counts as absent.
8. **`active_profile` and `profile` are absent** (not `null`) in the Status when no profile is active.
9. **Behaviour, not shape:** switching the tunnel on now arms the kill switch and blocks LAN IPv6 and LAN DNS before
   the home endpoint is resolved, so a failing switch-on answers `502` with `state: "connecting"` and LAN traffic held,
   where the old binary left the LAN open until the next repair. The LAN connections are flushed after every switch,
   also a failed one.
10. **`tunnel.kill_switch_ipv6`** is new in the Status (additive): the kill switch now has an IPv6 routing rule next to
    the IPv4 one. `kill_switch` keeps its meaning (the IPv4 rule). Backpocket's page shows "armed" only when both are.

### Per-device traffic and speed limits (2026-12-23, relative to the Devices build's original specification)

11. **`POST /api/v1/clients/limit` requires both `down_kbps` and `up_kbps`**: a missing one is `bad_request`, so a
    client bug cannot remove a limit by leaving a field out.
12. **The requester's own device can be limited from 500 kbit/s each way** (the owner's choice, 2026-12-23): lower gets `limit_out_of_range` with `"min_kbps": 500`. Earlier builds answered `409 own_device` to any limit on it; removing one was always allowed.
13. **`POST /api/v1/clients/reset` answers `404` only without any record.** A MAC that has only a saved limit (never
    seen) resets fine (its counters are zero anyway).
14. **Which clients are listed**: online now, seen since the start of the monthly period, or with a saved limit.
15. **Speeds are 0 on the first reading** of a new association (a band hop, a re-association, Backpocket's start).
16. **The limit call returns before the rules are applied**; `limits.state` shows the outcome on the next `GET`
    (`apply_failed` up to about 30 s later).
17. **`CLIENTS_OFF`**: with `/data/backpocket/CLIENTS_OFF` present at start, the three endpoints answer `404 not_found` like
    an older build.

### Backpocket 1.0: the rename and the system endpoints

18. **New wire names**: the header `X-Backpocket: 1` and the cookie `backpocket_session`. The old `X-Homenet: 1` and
    `homenet_session` are deprecated but still accepted, and login still sets `homenet_session` (first) next to the new
    cookie, because Pocket Router 1.0.6 uses the old names. Error texts say Backpocket; codes did not change.
19. **The system endpoints are new** (`/api/v1/system`, `update/check`, `update/install`, `settings`, `uninstall`):
    older builds answer `404 not_found` there, and clients hide what needs them. `bad_request` also covers the system
    writes; `busy`, `no_update` and `version_changed` are new codes.
20. **Updates after the review of 1.0** (still additive): the state `needs_setup` and `available.needs_setup` (a release
    that changes the launcher is only for Backpocket Setup); `installing` lasts until the new build has run healthy
    for 5 minutes, and `busy` answers check and install during that time; `available.size` counts only the binary,
    the one file an update downloads; the uninstall answers after STOP and the hook removal, and with their errors.
    The page and the API follow the LAN's address when the owner changes it (the Host check with them). The
    uninstall's `202` may hold `"hook_left": true` (an unusual rc.local keeps its line).
21. **`self` in the Client** (additive): `GET /api/v1/clients` marks the requester's own device with `"self": true`, found
    the same way as the own-device floor of `POST /api/v1/clients/limit`, so a client can show "This device" and offer
    only limits from 500 kbit/s there. Absent everywhere else; older builds never send it.
