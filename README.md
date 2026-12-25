# Backpocket

Backpocket adds to the ZTE U60 Pro 5G router (MU5250) what its stock firmware cannot do, running on the router
itself:

- **VPN home route.** Every device on the router's Wi-Fi goes to the internet through a WireGuard tunnel to your home
  router, as if it were at home. A kill switch (IPv4 and IPv6) blocks traffic while the tunnel is down, and DNS goes
  through the tunnel. Keep several profiles; add one from a photo of its QR code, a `.conf` file or pasted text.
- **Devices.** Traffic per device (today, this month), live speed, and a speed limit per device, down and up. The
  numbers come from the Wi-Fi driver, the only per-device counters on this router that see traffic the hardware
  offload forwards.
- **Its own page** at `http://192.168.0.1:9191`: sign in with the router's admin password.
- **The iPhone app [Pocket Router](https://apps.apple.com/app/id6842612310)** ([site](https://pocket-router.devxpro.net))
  finds Backpocket on the router and shows its sections.
- **Updates over the air** from this repository's releases: signed, checked before they replace anything, and
  downloaded only when you press Install (the router is often on paid mobile data). Stable or beta, your choice.

## Install

**Backpocket Setup** (macOS, Windows, Linux) installs it with one button. It uses the router's own USB debugging (ADB),
which the router turns on when asked with your admin password, and a USB data cable (charge-only cables are common:
if nothing is found, try another cable). Nothing is flashed or unlocked: Backpocket lives in one folder,
`/data/backpocket`, and starts from one line in `/etc/rc.local`. You can remove it at any time, from its page or with
Backpocket Setup. See `docs/setup.md`.

Moving from a hand-made install in `/data/homenet` (Backpocket's old name)? Setup moves it, settings and all.

## Routers and firmware

| Router | Firmware | |
|---|---|---|
| U60 Pro, MU5250 | STD_PL B02 (`BD_STDPLMU5250V1.0.0B02`) | tested |
| MU5250 | CN B28 and later, HK B04 | the stock USB debugging call was removed: Setup cannot install |
| MU5252 | any | the stock call is refused: not supported |
| MU5250 | any other | unknown: Setup checks for the stock call and asks before it goes on |

**Firmware updates** rewrite `/etc/rc.local`, so Backpocket no longer starts afterwards; its folder and settings stay.
Run Backpocket Setup's **Repair** to put the autostart back. A newer firmware may also remove USB debugging, and then
Setup cannot reach the router at all, so Setup offers to turn the router's automatic firmware updates off.

## Safety

- Backpocket writes only to `/data/backpocket` and one line of `/etc/rc.local`. It never touches partitions, the boot
  chain, stock services, the USB settings, firmware updates or the ZTE cloud, and it adds no SSH server.
- It never restarts the router. A broken Backpocket leaves a working stock router: an update that does not start is
  rolled back to the previous build (also across restarts); a build that keeps failing is stopped until the next
  boot; and after three boots in a row in which it never got healthy (it failed, or hung until the router was
  restarted), a pending update is rolled back, or, with nothing to roll back to, Backpocket turns itself off until
  Setup's Repair or a reinstall.
- With the VPN on, the kill switch holds the devices' traffic while the tunnel is down and Backpocket runs: that is
  its job. At boot it is armed before Backpocket starts. If Backpocket then keeps failing and gives up while the
  tunnel does not carry the devices' traffic, it takes the whole tunnel down, the kill switch and the DNS and IPv6
  guards included, so the router works the stock way, DNS too, without the VPN, instead of holding the devices'
  traffic with nothing left to release it. A tunnel that carries their traffic stays: WireGuard runs without
  Backpocket.
- Updates are signed with an ed25519 key; the router checks the signature, every file's size and sha256 and the new
  build's self-test before it swaps anything, and keeps the previous build.
- The page and the API check the admin password with the router's own login (and its lockout) and never store it.
- Backpocket runs on the router with full system rights. Install it only on a router that is yours, and use it at your
  own risk.

## Remove

On the page: **System → Remove Backpocket**, with the admin password. Or Backpocket Setup's **Remove**. Both undo
Backpocket's changes (the tunnel and its kill switch, the speed limits) and delete its folder and its `/etc/rc.local`
line; restart the router afterwards. The router is then exactly as before.

## Build from source

Go 1.25.9 (as in `go.mod`), no cgo.

```sh
go test ./...                # the launcher's tests need dash or another POSIX sh
golangci-lint run ./...
scripts/release.sh 1.0.0 --unsigned   # dist/payload: the router binary, the launcher, the manifest
```

The build is reproducible: the same commit and Go version give the same bytes, so anyone can check a release against
its manifest. Releases are cut as in `RELEASING.md`.

## Layout

- `cmd/backpocket`: the router binary. `serve` is the daemon (the page, the API, the tunnel, the counters, the limits,
  the updater); `version`, `selftest`, `selfcheck`, `hook`, `migrate` and `uninstall` are the installer's commands;
  `plan`, `up`, `down` and `status` are the tunnel's tools.
- `cmd/bp-sign`: makes and signs release manifests.
- `deploy/start.sh`: the launcher, with the crash, rollback and boot guards.
- `internal/`: `daemon` (the API and the page), `tunnel`, `firewall`, `wgconf`, `profiles`, `qr`, `auth` (the stock
  login check), `clients` (per-device counters), `shaper` (speed limits), `update` (updates over the air), `install`
  (the hook, the checks, the move from `/data/homenet`, the uninstall), `device`, `layout`, `buildinfo`, `atomicfile`,
  and `fakerouter`, the test double of the router.

## Docs

- `API.md`: the HTTP API the app, the page and Setup use. Changes are additive only.
- `docs/router-cli.md`: the router commands Backpocket Setup runs.
- `RELEASING.md`: cutting a beta, promoting it to stable, rotating the signing key.
- `docs/history/`: the hand deploys from before the first release.

## Licence

MIT, see `LICENSE`.

**No warranty.** Backpocket is provided as is, without warranty of any kind. You install and use it at your own risk:
the authors are not liable for damage to your router, lost data, costs or warranty claims. Installing software on
the router may affect the warranty from ZTE or your carrier. Backpocket Setup asks you to confirm this before it
installs, updates or repairs anything.

Backpocket is not affiliated with, endorsed by or sponsored by ZTE. ZTE and U60 Pro are trademarks of their owners.
