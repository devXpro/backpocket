# Backpocket

Root-level add-on for the ZTE U60 Pro 5G router: things the stock web admin cannot do, running on the router itself.
It comes with a small web page on the router (`http://192.168.0.1:9191`) and an HTTP API that the iPhone app
[Pocket Router](https://pocket-router.devxpro.net) uses: when Backpocket is on the router, the app shows its extra
sections.

> **Status.** In daily use on one router: U60 Pro with the stock firmware `BD_STDPLMU5250V1.0.0B02`. Other models and
> firmware versions are untested. There is no installer yet: deployment is manual over ADB (see `docs/`). Backpocket
> runs as root on your router: use it at your own risk. Not affiliated with ZTE.

## What it does

| Part | What it does |
|---|---|
| VPN (`homenet`) | WireGuard full tunnel for every device on the router's Wi-Fi to a home router, with a fail-closed kill switch (IPv4 and IPv6) and DNS through the tunnel; several profiles (import from a QR photo, a file or pasted text) |
| Devices | traffic per device from the Wi-Fi driver's own counters (today, this month, reset), live speed per device, and per-device speed limits (download and upload, from 100 kbit/s) |

Why the Wi-Fi driver: on this router Qualcomm's hardware offload carries forwarded traffic past the kernel, so
conntrack, iptables and the interface counters see only a few percent of it, and so do the stock firmware's own
per-device statistics. The driver's station counters match the modem's.

More root features (for example eSIM and SIM management) will live here as further parts.

## How it fits on the router

- One binary, `/data/homenet/homenet` (`serve` runs the API, the page, the tunnel, the counters and the limits), and a
  launcher `/data/homenet/start.sh`, started from `/etc/rc.local`. All state lives in `/data/homenet`.
- Off switches, files in `/data/homenet`: `DISABLE` (no autostart at the next boot), `CLIENTS_OFF` (no counting and
  no limits), `SHAPER_DRY_RUN` (limits are only logged).
- The API checks the router's own admin password through the stock login and never stores it. The page and the API
  accept only the router's own address in the `Host` header and need a CSRF header for every change.
- Speed limits use `tc` on the Wi-Fi interfaces and an unused `ifb`. While a limit is set and the tunnel is off, the
  hardware accelerator is switched off through the firmware's own function, as the stock speed limit does; the stock
  speed limit and Power Saving always win.

## Layout

- `cmd/homenet`: the binary (`plan`, `up`, `down`, `status`, `serve`). The Go module is still named `homenet`.
- `internal/`: `wgconf`, `tunnel`, `firewall`, `profiles`, `daemon` (HTTP API and page), `auth` (stock admin login
  check), `qr`, `atomicfile`, `clients` (per-device counters), `shaper` (per-device speed limits), `fakerouter` (the
  test double of the router).
- `deploy/start.sh`: the boot launcher.

## Docs

- `API.md`: the HTTP contract that Pocket Router depends on. Changes are additive only.
- `docs/deploy-profiles.md`: deploy, rollback and the leak checklist of the VPN profiles build.
- `docs/deploy-clients.md`: read-only checks, dry run, deploy, checklist and rollback of the Devices build, with the
  first deploy's results.

## Build and check

```sh
go test ./...
golangci-lint run ./...
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o bin/homenet-linux-arm64 ./cmd/homenet
```

The build is reproducible: the sha256 of each deployed binary is recorded in its `docs/deploy-*.md`, and the deployed
sources carry a `homenet-deployed-<date>` tag.
