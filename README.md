# Backpocket

Root-level tools for the ZTE U60 Pro (stock firmware `BD_STDPLMU5250V1.0.0B02`): things the stock web admin cannot
do. They run on the router itself, installed once over ADB. The companion iPhone app is Pocket Router
(`devXpro/pocket-router`).

## Components

| Component | What it does | State |
|---|---|---|
| `homenet` | WireGuard full tunnel for every LAN client to the home router, with a fail-closed kill switch (IPv4 and IPv6), DNS through the tunnel, several profiles (QR/file/paste import), a small web page on `:9191`, and an HTTP API used by Pocket Router's VPN section | in daily use on the owner's router since 2026-12-03; the profiles build has been deployed since 2026-12-04 (tag `homenet-deployed-2026-12-04`) |

More root features (for example eSIM and SIM management) will live here as further components.

## Layout

- `cmd/homenet`: the binary (`plan`, `up`, `down`, `status`, `serve`). The Go module is still named `homenet`. It
  installs as `/data/homenet/homenet` with `/data/homenet/start.sh` as the autostart, and keeps those names on the
  router until a planned rename.
- `internal/`: wgconf, tunnel, firewall, profiles, daemon (HTTP API and page), auth (stock admin login check), qr,
  atomicfile.
- `deploy/start.sh`: the boot launcher, hooked from `/etc/rc.local`.

## Docs

- `API.md`: the HTTP contract that Pocket Router depends on. Changes are additive only.
- `DEPLOY-PROFILES.md`: deploy, rollback and the after-deploy leak checklist.
- `PROFILES-BRIEF.md`, `PROFILES-PROGRESS.md`: how the profiles build was specified and built.

## Build and check

```sh
go test ./...
golangci-lint run ./...
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o bin/homenet-linux-arm64 ./cmd/homenet
```

The build is reproducible. The sha256 of the binary on the router is recorded in `DEPLOY-PROFILES.md`.
