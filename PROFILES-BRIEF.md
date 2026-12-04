# Brief: WireGuard profiles in homenet (2026-12-04)

## Goal

homenet keeps several WireGuard profiles instead of one hand-placed `profile.conf`. The owner adds them without ADB:
- from the iPhone app (Pocket Router): QR scan, `.conf` file or pasted text;
- from homenet's own web page on `:9191`, which works without the app: pasted text, a `.conf` file, or a photo of the
  QR code.

He picks which profile is active and turns the tunnel on and off as before.

This is code only. Nothing touches the router: the deploy is a separate step that needs the owner's go and a time
window.

Rollback point: `u60-stack/snapshots/homenet-deployed-20261204-0917.tar.gz`, the current sources and binary. There is
no git; never run git.

## Read first

- `u60-stack/HANDOFF.md` sections 5, 6 and 9 (facts, homenet, safety rules), and `homenet/` in full: `wgconf`,
  `tunnel`, `firewall`, `daemon`, `auth`, `cmd/homenet/main.go`, `deploy/start.sh`, `internal/daemon/index.html`.
- `device-logs/2026-12-03-04`, `-06`, `-07` and `-08`: how the tunnel, the page, the WAN-drop test and the autostart
  were proven.

## Contract (the iOS app is built against it; keep it exactly, document any forced deviation)

Every endpoint needs the session cookie. Every state change also needs `X-Homenet: 1`, and the Host check stays.
Responses are JSON. Errors are `{"error": "<English text>", "code": "<stable code>"}`. The app is localized into 14
languages and shows its own text per `code`, so every error needs a code.

| Method and path | Body | Result |
|---|---|---|
| `GET /api/v1/profiles` | - | `{"profiles": [Profile...]}` in the user's order |
| `POST /api/v1/profiles` | JSON `{"name", "config"}`, or multipart: `name` plus one of `config` (text), `file` (`.conf`), `qr` (image) | `201` with the Profile; `?dry_run=1` validates and returns the Profile WITHOUT saving it (the preview) |
| `PATCH /api/v1/profiles/{id}` | `{"name"}` | `200` with the Profile |
| `DELETE /api/v1/profiles/{id}` | - | `204`; `409 active_profile` if it is the active profile while the tunnel is on |
| `POST /api/v1/tunnel` | `{"enabled": bool, "profile": "<id>"}`; `profile` is optional, and without it the call behaves as today | `200` with the status, as today |
| `GET /api/v1/status` | - | as today, plus `"active_profile": {"id", "name"}` (additive) |

Profile object:

```
{"id", "name", "active": bool, "created_at": RFC3339, "summary": <the existing wgconf.Summary>}
```

Never return a private key or a preshared key, in any response, log line or error.

Error codes:
- `invalid_config`, `too_many_peers` (more than one `[Peer]`), `missing_field`;
- `name_required`, `name_taken`;
- `not_found`, `active_profile`, `limit_reached`, `too_large`;
- `qr_not_found`, `qr_not_wireguard`, `unsupported_image`.

Limits:
- config text: 16 KiB at most;
- image: 10 MiB at most;
- 20 profiles at most;
- name: 1-40 characters, trimmed, unique without regard to case.

IDs are opaque short strings, stable across renames.

## Behaviour

- **Storage:**
  - `/data/homenet/profiles/<id>.conf`: mode 0600, the directory 0700;
  - `/data/homenet/profiles.json`: the metadata (id, name, created_at, order);
  - every write is atomic (temp file, fsync, rename).

  `state.json` becomes `{"enabled": bool, "profile": "<id>"}`. Keep the `"enabled"` key's format compatible with
  `deploy/start.sh`, whose grep for `"enabled": *true` arms the kill switch early at boot. The old binary must still
  read the new `state.json`: unknown keys are ignored. Check that.
- **Migration on start:** if the store is empty and the legacy `-profile` file exists (`/data/homenet/profile.conf`),
  import it as "Home" and make it active. Leave the legacy file where it is: it is the rollback path for the old
  binary.
- **Switching** the active profile while the tunnel is on must never leak:
  - the kill switch (`ip rule` 91) stays armed throughout;
  - wg0 is reconfigured in place: keys, peer, address, MTU;
  - the DNS DNAT follows the new profile, and stale rules from the old plan are removed. Check that
    `firewall.Ensure` really drops them, and fix it if it does not;
  - afterwards the LAN connections are flushed, as a full apply does now.

  If the new profile fails (resolve, configure), stay closed: the kill switch holds, `last_error` is set, and the
  owner switches back from the page or the app. The router's own address stays reachable from the LAN throughout:
  the local table comes first. Keep it so.
- **The rest:**
  - deleting the active profile while the tunnel is off is allowed; the state then points to no profile, and
    switching the tunnel on without a profile returns an error with a code;
  - the CLI `plan` and `up` keep working with `-profile FILE`.
- **QR on the web page:** decode on the router in Go, so the page does not depend on browser features.
  - Use a pure-Go decoder with a permissive licence (for example `github.com/makiuchi-d/gozxing`, Apache-2.0; check
    the licence and the module, and use `/Users/devxpro/go/pkg/mod/` if it is already there).
  - Measure the stripped arm64 binary size before and after. If the decoder adds more than about 3 MB, propose the
    alternative instead of shipping it.
  - Accept JPEG and PNG; answer `unsupported_image` for others (HEIC).
  - On iPhone, `<input type="file" accept="image/*">` already offers the camera over plain HTTP; no getUserMedia
    is needed.
- **Web page** (`internal/daemon/index.html`, embedded, no CDN, mobile-first, the current look):
  - a profile list with the active one marked and a tap to switch, with confirmation when the tunnel is on;
  - "Add profile": a name plus pasted text, a `.conf` file or a QR photo, then a preview (dry run) showing address,
    endpoint, DNS and full tunnel or not, then Save;
  - rename and delete;
  - the big ON/OFF button stays, as does the login.

## Quality

- **Tests:**
  - the store: atomic writes, migration, limits, ordering;
  - the handlers: auth, CSRF, the Host check, every error code, dry run, multipart, the size limits, the second-peer
    rejection, delete while active;
  - the switching order with the fake runner: no window without the kill switch, and the DNS rule replaced;
  - QR decode on images generated in the test with throwaway keys from `wgtypes.GeneratePrivateKey`;
  - a test that no response body ever contains a private or preshared key.
- `go test ./...` passes and `golangci-lint run ./...` reports 0 issues.
- Build `GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o bin/homenet-linux-arm64
  ./cmd/homenet` and print its sha256 and size.

## Documentation

- `homenet/API.md`: the complete HTTP contract, the existing endpoints plus these, with examples and error codes.
  This is the app's contract.
- `homenet/DEPLOY-PROFILES.md`: the exact deploy steps (HANDOFF section 6 "Redeploy"), what the migration does on
  first start, the rollback, and the after-deploy checklist (see the four device logs listed in "Read first"). The
  checklist:
  - leak tests;
  - kill switch;
  - switch the profile while on;
  - the mobile-data drop;
  - a reboot.

## Rules

- Touch only `homenet/`. Never run git, never contact the router, no ADB.
- No Perl. Python only in a venv.
- Code and comments in English.
- Progress: `homenet/PROFILES-PROGRESS.md`, one line per finished step.
