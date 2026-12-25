# Backpocket Setup

Backpocket Setup is the one-button desktop installer for Backpocket on the ZTE U60 Pro (MU5250). It runs on macOS,
Windows and Linux, serves its own page on `127.0.0.1`, and opens it in the default browser. It installs only through
the router's own features: the admin login, the stock USB debugging (ADB) call, and Backpocket's router commands
(`docs/router-cli.md`). Nothing is flashed.

## What it does

1. **Finds the router** at the computer's default gateway, then at `192.168.0.1`, with anonymous reads only: the
   stock login page's `web_login_info`, `uci get zwrt_common_info common_config` (the firmware lets the zero session
   read it), and as a fallback the login page's own `/config.json` (`DEVICE_MODEL`) and `/version`. It also probes
   `GET :9191/api/v1/system`: no answer = not running, `404 not_found` = an old build without updates over the air,
   anything else (`401`, `200`, `421`) = a current build.
2. **Model check:** MU5250 only. **Firmware:** `STD_PL_MU5250V1.0.0B02` is "tested"; anything else asks for an
   explicit confirmation before an install.
3. **Password:** asked in the page, kept only in memory for one operation, never logged or written. One stock login
   per submit (`zwrt_web web_login`, `auth.StockHash`), never retried on its own. The page shows the attempts left and
   the lock countdown the router reports; while locked no password is sent.
4. **USB debugging offered?** `zwrt_bsp.usb list` (read only). Its reply also names the port's current mode, which
   Setup remembers: B02's normal mode is `"user"` (the owner's router: `{"mode": "user", "typec_cc": "cc1",
   "connect": 1, "usb2rj45": 0}`, and `"user"` again after a reboot). A missing object or method, or a `set` that
   answers status 3, ends with "Your firmware doesn't offer USB debugging, and Backpocket installs only through the
   router's own features." No workarounds.
5. **adb:** Google's platform-tools, downloaded at start-up (before the USB port changes mode) into
   `<user cache>/Backpocket Setup/`, checked against a pinned sha256, reused next time. Linux on ARM has no official
   build: Setup uses the system's `adb` or explains how to install it.
6. **Cable**, then `zwrt_bsp.usb set {"mode":"debug"}` and a wait for a *new* adb device (phones already plugged in
   are ignored). Timeout help: charge-only cables, hubs, ports; on Windows the one-time driver step; on Linux the
   udev rule; several new devices: unplug the others. When `list` already reports `"debug"` (left on earlier),
   Setup doesn't switch anything: it asks each attached adb device read-only (`ubus call uci get
   zwrt_common_info common_config`) and uses the one with this router's model and firmware; with none, it waits
   for the router as usual. It then leaves the port as it found it on every early exit; the reboot brings `"user"`
   back.
7. **Checks before any write:** the payload goes to `/tmp/backpocket-setup/` (`adb push`, `chmod 755`, sha256 on the
   router when `sha256sum` exists), then `backpocket selftest` and `backpocket selfcheck`. Any `problems` stop here;
   `conflicts` are shown and the user decides.
8. **Plan:** what is there now (`/data/backpocket/backpocket version`, `selfcheck`'s `installs`, the Automatic
   Updates setting). Files are copied unless the installed version is the same or newer (then it is a repair: hook
   only). The old `/data/homenet` is migrated when it is there and no Backpocket daemon runs from `/data/backpocket`
   (`migrate` would refuse with `backpocket_running`; `hook install` still drops the old hook line).
9. **Install:** `mkdir -p /data/backpocket`; each file goes `mv /tmp/... /data/backpocket/<name>.new` (a copy:
   different filesystems), then `mv <name>.new <name>` (a rename that never touches a running binary or launcher);
   `backpocket migrate` when planned; then the hook. After new files or a migrate it is `backpocket hook install
   --fresh`, which clears `DISABLE`, `STOP`, `failed-boots` and the update leftovers (`.prev` files,
   `pending-update`, `pending-fails`, `rolled-back`). A repair (no new files) runs plain `backpocket hook install`,
   which clears only `DISABLE`, `STOP` and `failed-boots`, so an unfinished update's safety net survives. Either
   way the boot guard lifts. When ticked (default) and on, Automatic Updates go off with the
   stock call `ubus call zwrt_zte_dm set_update_mode '{"dm_update_mode":"0"}'` and a read-back;
   `rm -rf /tmp/backpocket-setup`. If `hook install` refuses with `rclocal_unusual` (rc.local isn't shaped like the
   stock file, and the core changed nothing), the install stops like on a `selfcheck` problem: on a router that had
   no Backpocket before, `backpocket uninstall` takes the copied files off again (an existing install, or settings
   migrated from `/data/homenet`, stay); no reboot; the USB mode goes back; the page asks for diagnostics and a
   GitHub issue.
10. **Restart** with the stock web's call `ubus call zwrt_mc.device.manager device_reboot '{"moduleName":"web"}'`
    (it also puts the USB port back to normal), wait for the router to go down and come back, then sign in to
    `:9191` with the same password and check that `/api/v1/system` reports the version just installed.

**Remove** runs the payload's `backpocket uninstall` from `/tmp`, restarts the router, and checks that nothing
answers on `:9191` for 90 s. When the answer has `"hook_left": true` (an unusual rc.local kept its line), the last
screen says so plainly: the line does nothing once the folder is gone.

**Collect diagnostics** saves a zip in Downloads: `selfcheck`, `hook status`, the
installed version, folder listings, and the logs and launcher files of `/data/backpocket` and `/data/homenet`
(`*.log`, `*.reason`, `DISABLE`, `STOP`, `failed-boots`, `pending-update`, `rolled-back`, `stopped`, `channel`,
`auto-install`, `update.json`), with passwords, tokens, keys, salts, long hex strings and the VPN endpoint removed.
Profiles, sessions and state never go in. It changes nothing on the router but the USB mode, which it puts back.
Every way out before the restart (cancel, a problem, an error) removes `/tmp/backpocket-setup` and puts the USB
port back into exactly the mode `list` reported before the switch (`"user"` on B02; `"user"` when the reply named
none), with `zwrt_bsp.usb set`: over the network, or over adb if the network is gone. Setup never sends `"rndis"`
unless `list` reported it: macOS has no RNDIS driver, so a Mac would lose its USB network until a reboot. Then it
ends the admin session.

### What Setup changes on the router, and nothing else

- the USB port's mode, only with the stock call;
- `/tmp/backpocket-setup` and `/data/backpocket` (plus whatever `backpocket migrate` / `uninstall` do);
- the rc.local hook, only through `backpocket hook install`;
- Automatic Updates, only when ticked;
- a restart, with the stock call.

### The router commands it relies on

From `docs/router-cli.md` (CORE-BRIEF task 5), as `adb shell` commands. Setup appends
`; printf '\n__BP_EXIT=%s\n' $?` to every command, because the router's adbd may not pass exit codes back.

| Command | What Setup reads |
|---|---|
| `backpocket selftest` | exit 0 (any other code: does not run here) |
| `backpocket selfcheck` | `problems`, `conflicts` (codes: the page names the known ones, shows others as they are), `installs.homenet.present`, `installs.backpocket.running`; all of it goes into diagnostics |
| `backpocket version` | `version` |
| `backpocket hook install [--fresh]` / `status` | `hook` = `installed`; error code `rclocal_unusual` |
| `backpocket migrate` | exit 0 |
| `backpocket uninstall` | exit 0, `removed`, `hook_left` |

Errors: exit 1 (2 for usage) with `{"error": "<code>", "message": "..."}`, shown in the error's details. Setup reads the
one JSON line from the first `{`.

## The program

- `cmd/backpocket-setup`: the program; `-no-browser` prints the address instead, `-version` prints the versions.
- `internal/setup/stock`: the stock web API client (glance, login with lockout, the USB call).
- `internal/setup/bpapi`: Backpocket's own API on `:9191` (presence, login, version).
- `internal/setup/adb`: pinned downloads, the device wait, push and shell, the Windows driver.
- `internal/setup/flow`: the engine: every screen, every flow, diagnostics.
- `internal/setup/ui`: the page (`web/`, catalogs in `web/i18n/`), its server, one instance per user.
- `internal/setup/payload`: the embedded payload (`release` build tag) or the test stub.
- `internal/setup/fakeworld`: the fake router and fake adb for tests and the demo.
- `internal/setup/cmd/setup-demo`: the whole program against the fake router.
- `internal/setup/cmd/mkicns`: packs the macOS icon.

**The page** listens on `127.0.0.1` at a random port; every API call needs the random token from the opened URL, and
only that exact `Host` is answered. It quits about 8 s after the page closes, unless the router is mid-change (USB
debugging on, files moving), and 10 minutes after start if no page ever connected. A second launch finds the running
instance (address kept in `<user cache>/Backpocket Setup/instance.url`, mode 0600) and reads its state from the first
event of `/api/events`:

- the same Setup version carrying the same Backpocket version: the launch opens its page (or prints it with
  `-no-browser`) and exits;
- another version that is working on the router (`busy`: USB debugging on, files moving; or a step still running,
  such as the wait for the router after its restart): the same, plus one line on stderr that the other Setup is
  still working on the router;
- another version that is idle: the launch asks it to quit with `POST /api/quit` (the `X-Setup-Token` header and
  `Content-Type: application/json`, like `/api/answer`; it answers `204`, or `409` when it is working by then,
  which is handled as above), waits up to 5 s for it to give up `instance.url`, and starts normally (after 5 s too,
  with a line on stderr). The old tab says Setup was closed. A Setup older than `/api/quit` can't be asked: it
  stays until its tab is closed, and the new launch starts anyway with a line on stderr. Starting next to it is
  safe for the address file: each instance removes `instance.url` only while it still holds its own address.

On macOS the app is `LSUIElement` (no Dock icon); because a second double-click on a running `.app` only activates
it, the page is the way back while it runs.

**Links into the router.** Before "Open Backpocket" (the Done screen, and Home when Backpocket runs) the page checks
that the browser itself can reach it: `fetch('http://<router>:9191/', {mode: 'no-cors'})` with a 4 s timeout (the
CSP's `connect-src` allows `http:` for this). On macOS 15+ a browser needs Local Network permission, and the probe
also makes macOS ask. If it fails on macOS, the button gives way to the steps (System Settings → Privacy & Security →
Local Network, turn on the browser, named from its user agent) and Check Again; elsewhere, a hint about the router's
Wi-Fi or USB, firewalls and VPNs. While the router restarts, the page shows the time spent ("Restarting takes 1–2
minutes…", and after 3 minutes a hint to check the router's screen). A tab whose Setup has quit says so after 10 s of
failed reconnects instead of spinning.

**Languages:** Pocket Router's 14, one catalog each in `internal/setup/ui/web/i18n/`: `en`, `ru`, `uk`, `de`, `pl`,
`es`, `fr`, `it`, `pt-BR`, `nl`, `tr`, `ar` (right to left), `zh-Hans`, `zh-Hant`. English and Russian are written;
the other 12 start as copies of English. Translators: `internal/setup/ui/web/i18n/README.md`. The page picks the
browser's language (`zh-CN`/`zh-SG` → `zh-Hans`, `zh-TW`/`zh-HK` → `zh-Hant`, any `pt` → `pt-BR`, otherwise
English), and a menu of native names switches it (remembered in the browser). Arabic sets `dir="rtl"`; the CSS uses
logical properties, chevrons mirror, and paths, commands and values stay left to right. Numbers, sizes and times go
through `Intl` in the chosen language, plurals through `Intl.PluralRules` (`<key>.one`, `.few`, … `.other`). The
catalog tests check that every catalog has exactly en's keys (plural forms aside), the same placeholders, valid JSON,
and no "root"; a new language also needs its native name in `LANGS` in `app.js`.

## Pinned downloads

| File | Size | sha256 |
|---|---|---|
| `platform-tools_r37.0.3-darwin.zip` | 16597626 | `df21339b9371fef9b19264404338dc686f59a88a1dce634b963da344909001d6` |
| `platform-tools_r37.0.3-linux.zip` | 9571024 | `214548146cadb2ca3508143d8a1d4be4c59de5bb837253e3ede89ed74cf450d1` |
| `platform-tools_r37.0.3-win.zip` | 8188601 | `89d108360a3bf2924d3bea837239edaccc22fd6ff5befd3787c4348a9fe4f09d` |
| `usb_driver_r13-windows.zip` | 8682039 | `360b01d3dfb6c41621a3a64ae570dfac2c9a40cca1b5a1f136ae90d02f5e9e0b` |

All from `https://dl.google.com/android/repository/`. r37.0.3 is the stable channel in `repository2-3.xml` on
2026-12-23 (37.0.4 is on the dev channel); sizes and SHA-1s match Google's index. The macOS adb is universal
(arm64 + x86_64). To move to a newer release: download the zips, check their SHA-1 against `repository2-3.xml`,
and update `internal/setup/adb/fetch.go`.

## Build

```sh
# after the core's scripts/release.sh has filled dist/payload
scripts/build-setup.sh
# signing and notarization (macOS)
SIGN_IDENTITY="Developer ID Application: … (TEAMID)" NOTARY_PROFILE=<profile> scripts/build-setup.sh
# a test build with the stub payload (it refuses to install anything)
SETUP_DEV=1 scripts/build-setup.sh
```

Output in `dist/setup/` (git-ignored), names fixed because the site links to
`https://github.com/devXpro/backpocket/releases/latest/download/<name>`:
`Backpocket-Setup-macOS.zip` (universal `.app`), `Backpocket-Setup-Windows-x64.zip` (GUI `.exe` with icon and an
asInvoker manifest, made with go-winres v0.3.3), `Backpocket-Setup-Linux-x64.tar.gz`,
`Backpocket-Setup-Linux-arm64.tar.gz`, `SHA256SUMS`. No cgo; `-trimpath`. The version is the payload's
(`SETUP_VERSION` overrides it).

**Windows is unsigned.** SmartScreen shows "Windows protected your PC" on first run: "More info", then "Run anyway".
The download page should say so. Windows support is marked beta in the page.

## Test

```sh
go test ./...
golangci-lint run ./...
go run ./internal/setup/cmd/setup-demo -scenario fresh -browser
```

The tests run every flow end to end against `fakeworld` (a fake stock web API, a fake Backpocket on its own port,
and a fake adb, which is the test binary itself): a fresh install, the migrate from `/data/homenet`, firmware without
the call (missing, or refused), a wrong password, the lockout, a charge-only cable (retry and cancel), Linux
permissions, an admin session that expires while the user finds a cable, a `selfcheck` problem, conflicts (go on
and stop), repair after a firmware update, an update by cable over a stopped build, uninstall, diagnostics (with the
redaction), untested firmware, an unsupported model, stale answers. No network, no real router, no USB device.

Demo scenarios (`-scenario`): `fresh`, `searching`, `legacy`, `current`, `repair`, `nocall`, `setrefused`,
`untested`, `unsupported`, `norouter`, `charge`, `permission`, `problems`, `conflicts`, `lockout`, `download`,
`windows`, `notback`, `blocked` (the browser is refused, as without Local Network permission), `slowreboot`.
The fake admin password is `admin-pass`.
