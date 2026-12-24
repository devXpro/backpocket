# Router commands (the installer's contract)

Backpocket Setup installs, repairs and removes Backpocket by running the `backpocket` binary on the router over
`adb shell`. This page is the contract between the two: the commands, what each one changes, and what it prints.
It only grows; nothing listed here changes meaning.

The commands run as root, either from where the installer pushed the payload (`/tmp/backpocket-setup/backpocket`,
before anything is installed) or from the install (`/data/backpocket/backpocket`). None of them reboots the router.

## Output

- **stdout carries exactly one line: one JSON object.** Nothing else is printed there, and stderr stays empty (only a
  crash of the binary itself would write to it).
- **Success:** exit code `0` and the command's object.
- **Failure:** exit code `1` (`2` for a usage error) and `{"error": "<code>", "message": "<English text>"}`. The code is
  stable; the message is for logs and may change.
- `hook`, `migrate` and `uninstall` also append what they change to `/data/backpocket/serve.log` while that folder
  exists (lines start with `backpocket <command>:`). `version`, `selftest` and `selfcheck` write nothing at all.

## `backpocket version`

```json
{"version":"1.0.0","commit":"abc1234"}
```

`version` is set at build time (`dev` for a local build). `commit` is the short git commit, `""` when unknown.

## `backpocket selftest`

Exits `0` fast and proves the binary runs on this CPU. Touches nothing. The updater runs it on a downloaded build
before swapping it in; the installer runs it on the pushed payload.

```json
{"ok":true,"version":"1.0.0","commit":"abc1234","arch":"arm64"}
```

A binary for another CPU fails to start at all (the shell reports an exec format error, exit code 126 or 2 from
busybox): treat any exit code but `0` as "does not run here".

## `backpocket selfcheck`

Read only: it runs `ubus call uci get` once and reads files under `/data`, `/etc`, `/proc` and `/sys`. It works from
`/tmp` before anything is installed.

```json
{
  "model": "MU5250",
  "firmware": "BD_STDPLMU5250V1.0.0B02",
  "supported": true,
  "data_free_mb": 1843,
  "tools": {"tc": true, "iw": true, "ip": true, "ubus": true, "ifb": true},
  "rc_local": {"present": true, "writable": true, "hook": "absent", "legacy_hook": true},
  "installs": {
    "homenet": {"present": true, "version": "", "running": true, "disabled": false},
    "backpocket": {"present": false, "version": "", "running": false, "disabled": false}
  },
  "conflicts": [],
  "problems": []
}
```

| Field | Meaning |
|---|---|
| `model`, `firmware` | `model_name` and `wa_inner_version` from `uci get zwrt_common_info common_config`, as the stock web page reads them; `""` when ubus does not answer |
| `supported` | the model is `MU5250` (U60 Pro). Backpocket runs on nothing else |
| `data_free_mb` | free space on `/data` in MiB |
| `tools` | `tc`, `iw`, `ip` and `ubus` are found (also in `/sbin`, `/usr/sbin`, `/bin`, `/usr/bin`); `ifb`: `/sys/class/net/ifb0` or `ifb1` exists |
| `rc_local.present`, `.writable` | `/etc/rc.local` exists, and it and `/etc` are writable (not a read-only filesystem) |
| `rc_local.hook` | `installed` when rc.local is a usual one (see `hook`) and holds the hook line (below) exactly once; else `absent` |
| `rc_local.legacy_hook` | the old `/data/homenet` line is there |
| `installs.homenet` | the install from before the rename: `present` (the folder exists), `running` (its daemon runs). `version` is always `""`: those builds have none |
| `installs.backpocket` | `/data/backpocket`: `present`, `version` (from its own `backpocket version`, `""` if that fails), `running`, `disabled` (`DISABLE` or `STOP` is there, so it will not start at boot) and `reason` (the file name and its first line, e.g. `DISABLE failed-boots=3 at=1766491234`; absent when not disabled) |
| `conflicts` | other add-ons found: the installer warns and lets the user decide. Codes below |
| `problems` | what keeps Backpocket from installing; empty when fine. Abort on any. Codes below |

**Problems:**

| Code | Meaning |
|---|---|
| `model_unknown` | ubus gave no model |
| `unsupported_model` | the model is not `MU5250` |
| `data_missing` | `/data` is not there |
| `low_space` | less than 32 MiB free on `/data` (a build, the previous build kept for rollback, an update's download) |
| `missing_tc`, `missing_iw`, `missing_ip`, `missing_ubus` | the tool is not on the router |
| `missing_ifb` | neither `ifb0` nor `ifb1` exists |
| `rclocal_missing` | `/etc/rc.local` does not exist (Backpocket never creates it) |
| `rclocal_readonly` | `/etc/rc.local` or `/etc` is not writable |
| `rclocal_unusual` | `/etc/rc.local` has a shape Backpocket does not edit (see `hook`): another add-on or a hand edit changed it |

**Conflicts:**

| Code | Found |
|---|---|
| `openu60` | one of `/data/zte-agent`, `/data/open-u60`, `/data/openu60`, `/data/open-u60-dashboards`, `/data/www.current` (open-u60-pro, MU5250-OpenUI, openu60) |
| `init_sh` | `/data/init.sh` (the mu5250_tweaking guide's boot script) |
| `dropbear` | `/data/bin/dropbear`, a running `dropbear`, or anything listening on TCP port 2222 |

## `backpocket hook install [--fresh]|remove|status`

```json
{"hook":"installed","changed":true}
```

`hook` is the state afterwards (`installed` or `absent`, as in `selfcheck`); `changed` says whether this call changed
anything.

The hook is exactly this line in `/etc/rc.local`:

```sh
[ -x /data/backpocket/start.sh ] && ( /data/backpocket/start.sh >/dev/null 2>&1 & ) # backpocket
```

The firmware runs `sh /etc/rc.local` at the end of boot and waits for it; the line starts the launcher in the
background and returns at once.

A line counts as the hook when it is the command exactly (`[ -x ... & )`), maybe followed by whitespace and a `#`
comment of any words; the same holds for the legacy line
`[ -x /data/homenet/start.sh ] && ( /data/homenet/start.sh >/dev/null 2>&1 & )`, which the old install wrote with
`# homenet autostart` after it. Anything else on the line, or the command spelled another way, does not count.

- **install** puts the line right before the final `exit 0` (the stock file ends with one), or at the end when the
  file has no exit at all. It also removes the legacy line and any extra copy of its own line.
  It also deletes from `/data/backpocket` what keeps this build from starting: `DISABLE`, `STOP` and `failed-boots`
  (with `boot-failed` and `slow-start`). Installing the hook means "start this build at the next boot": this is how
  Install and Repair clear the boot guard. An update's leftovers stay, so an update that is still pending keeps its
  rollback.
- **install --fresh** does the same and also deletes an update's leftovers: `pending-update`, `pending-fails`,
  `rolled-back`, `backpocket.prev`, `start.sh.prev`. Pass it only right after placing new files (Install, or a
  Repair that places them): a build just placed must never be rolled back to the `.prev` of an update it replaced.

  For both, `changed` is `true` if rc.local or one of those files changed.
- **remove** deletes the hook line and the legacy line.
- **status** reads only.

**Only usual files are edited.** Backpocket changes an rc.local only when its last statement is `exit 0` at column 0
and no other `exit` appears anywhere, or when it has no `exit` at all, and only when the hook lines stand alone at top
level. Anything else is refused with `rclocal_unusual` and nothing changes: an indented or a second `exit`, an `exit`
inside a function, an `if` or after `&&`, a heredoc, a quoted string or a line that goes on to the next line, blocks
that do not close, or a hook line inside a block. `status` answers `absent` for such a file, and `selfcheck` lists
the problem `rclocal_unusual`.

Every other line stays byte for byte (line endings, trailing spaces, a missing final newline; the one exception: when
the hook is appended to a file whose last line has no newline, that line gets one). A changed rc.local is written
atomically: a temporary file in `/etc`, synced, renamed over `/etc/rc.local`, `/etc` synced; the mode stays, and
`restorecon /etc/rc.local` puts its SELinux label back where `restorecon` exists (B02's boot script runs
`setenforce 0`, so SELinux is permissive there, but the label is kept right anyway). A copy of the file as it was
goes to `/data/backpocket/rc.local.bak` first (install and remove). Running a command twice
changes nothing the second time. A firmware update replaces rc.local and so removes the hook: run `hook install`
again (Repair).

Errors: `usage`, `rclocal_missing` (install only; remove and status answer `absent`), `rclocal_unusual`,
`rclocal_unreadable`, `backup_failed`, `rclocal_write_failed`. Nothing is changed when one of them is returned.

## `backpocket migrate`

Moves the install from before the rename, `/data/homenet`, into `/data/backpocket` without losing a setting. Run it
after the new build is in `/data/backpocket` and before Backpocket's first start there.

```json
{"migrated":true,"items":["profiles/q7rn2mxa.conf","profile.conf","profiles.json","state.json","sessions.json","clients.json","shaper.json","CLIENTS_OFF","rc.local.orig"]}
```

1. Without `/data/homenet` it does nothing: `{"migrated":false,"items":[]}`. So it is safe to run twice.
2. It refuses while a Backpocket daemon runs from `/data/backpocket` (`backpocket_running`) and when rc.local is
   unusual (`rclocal_unusual`: the `hook install` after it would refuse too, and the old install would be gone). In
   both cases nothing has changed.
3. It stops the old install: `/data/homenet/DISABLE` (the old launcher checks it before every restart; migrate's own
   starts with `migrating to`), SIGTERM to the old launcher, then SIGTERM to the old daemon (checked by its command
   line, `/data/homenet/homenet serve`). The old daemon saves its counters and leaves the tunnel as it is, so the VPN
   keeps working until the reboot. A daemon still there after 30 s gets SIGKILL, if its command line still says it
   is that daemon.
4. It copies the state, each file atomically with its own mode (keys stay `0600`, `profiles/` `0700`), and reads every
   copy back byte for byte. `items` lists what was copied: the profiles (`profiles/<id>.conf`), `profile.conf`,
   `profiles.json`, `state.json` (VPN on/off and the active profile), `sessions.json` (logins: the app stays signed
   in), `clients.json` (counters and speed limits), `shaper.json`, the owner's switches `CLIENTS_OFF` and
   `SHAPER_DRY_RUN`, and `rc.local.orig` (the owner's copy of the stock rc.local); whichever exist. The builds
   (`homenet`, `homenet.prev`), the launchers (`start.sh`, `start.sh.prev`), the logs (`serve.log`, `autodown.log`)
   and `serve.pid` stay behind and go with the folder.
5. It removes the legacy hook line from rc.local, with or without its comment (with the backup as in `hook`), then
   `/data/homenet`.

While `/data/homenet` exists its state wins: a migrate cut short is finished by the next run. If a step fails,
migrate removes its own `DISABLE`, also one an earlier run cut short left behind (the owner's own `DISABLE` stays),
and leaves the old folder and its hook line, so the old install starts again at the next boot.

Errors: `backpocket_running`, `rclocal_unusual`, `stop_failed`, `copy_failed`, `verify_failed`, `rclocal_unreadable`,
`backup_failed`, `rclocal_write_failed`, `remove_failed`.

## `backpocket uninstall`

Leaves a stock router. The installer reboots afterwards.

```json
{"removed":["hook","/data/backpocket","/data/homenet"]}
```

1. Unhooks first, so nothing starts Backpocket again whatever happens next: `/data/backpocket/STOP` (the launcher
   ends instead of restarting), `/data/homenet/DISABLE` for an old install, and the hook line and the legacy line
   removed from rc.local. An unusual rc.local stays as it is: its line does nothing once the folder is gone, and when
   it names a launcher the answer holds `"hook_left": true`. If this step fails, the `STOP` and `DISABLE` it wrote are
   deleted again, so a running Backpocket goes on as before and its next exit is not taken for an uninstall.
2. Stops Backpocket: SIGTERM to the launcher, then SIGTERM to the daemon, which with `STOP` present undoes its changes
   on the way out (the tunnel with its kill switch and firewall chains, the speed limits, the accelerator). SIGKILL
   after 30 s, only if the pid's command line still says it is that daemon. An old `/data/homenet` install is stopped
   the same way.
3. Undoes whatever a daemon left behind, in case none was running: removes the tunnel (the `ip` rules
   `iif br-lan lookup 100` at 90 and `iif br-lan unreachable` at 91 for IPv4 and IPv6, deleted by that selector so a
   firmware rule at the same preference stays; table 100, `wg0`, the `HOMENET_*` chains; LAN connections are flushed
   when the tunnel was on), the speed limit qdiscs on `wlan*` and the `ifb`, and switches the hardware accelerator back
   on if Backpocket switched it off. Stock rules and qdiscs are not touched.
4. Removes `/data/backpocket` and `/data/homenet`.

`removed` lists `"hook"` when rc.local changed, then each folder removed. A second run answers `{"removed":[]}`. Over
an unusual rc.local that names a launcher: `{"removed":["/data/backpocket"],"hook_left":true}`.

Errors: `stop_failed` (STOP cannot be written, or a daemon does not stop; the folders are still there),
`rclocal_unreadable`, `rclocal_write_failed`, `remove_failed`.

The page's Remove (`POST /api/v1/system/uninstall`) runs the same steps from the daemon itself: it answers only after
step 1, with these error codes when step 1 fails, and with `"hook_left": true` in its answer when the line stays.

## The files in `/data/backpocket`

| File | What |
|---|---|
| `backpocket`, `start.sh` | the build and its launcher. Updates replace only the binary and keep `backpocket.prev` for the rollback; the launcher comes only with Backpocket Setup |
| `state.json`, `profiles.json`, `profiles/`, `profile.conf` | the VPN: on/off, the active profile, the profiles (keys, `0600`) |
| `sessions.json` | logins to the page and the app (hashes only) |
| `clients.json`, `shaper.json` | per-device counters and limits, the accelerator state |
| `channel`, `auto-install` | update settings: `stable` or `beta`; `on` or `off` |
| `update.json`, `update/` | the updater's state and its downloads |
| `serve.log`, `serve.pid` | the log (trimmed at boot) and the daemon's pid |
| `DISABLE` | no start at boot. The owner's off switch; the boot guard writes its reason into it. `hook install` clears it |
| `STOP` | the launcher ends; written by uninstall |
| `CLIENTS_OFF`, `SHAPER_DRY_RUN` | the owner's switches for the Devices part |
| `failed-boots`, `boot-failed`, `slow-start`, `pending-update`, `pending-fails`, `rolled-back`, `stopped` | the launcher's guards (see `deploy/start.sh`). `boot-failed` (the launcher saw the daemon fail before it got healthy) and `slow-start` (the daemon ran 90 s without getting healthy, left in case it hangs until a restart) are counted into `failed-boots` at the next boot. The daemon also leaves the markers `applied` and `healthy` for the boot in `/tmp/backpocket` (mode `0700`, root's: the launcher trusts no other), where the launcher also keeps `lock` (flock: one launcher at a time; the daemon it starts holds it too) |
| `rc.local.bak` | `/etc/rc.local` as it was before the last hook change |

## Install, repair and remove, in order

What Backpocket Setup does with these commands (for reference; the installer owns the flow):

- **Install:** push the payload to `/tmp/backpocket-setup/`, `chmod 755`; `selftest`; `selfcheck` (stop on
  `problems`, warn on `conflicts`); `mkdir -p /data/backpocket` and move `backpocket` and `start.sh` there;
  `migrate` if `installs.homenet.present`; `hook install --fresh`; reboot with the stock call. Then
  `GET http://192.168.0.1:9191/api/v1/system` reports the version: it needs a session (`POST /api/v1/login` with the
  admin password, API.md); without one, Backpocket 1.0 answers `401 login_required` and older builds `404`.
  Before the router is rebooted, `backpocket version` over adb says the same.
- **Payload names:** the release asset is `backpocket-linux-arm64`; on the router it is `/data/backpocket/backpocket`.
- **Placing files:** `/tmp` and `/data` are different filesystems, so `mv /tmp/... /data/...` copies into the
  target path. Over an install that may be running, copy to a temporary name in `/data/backpocket` first
  (`backpocket.new`), then `mv` it over the real name: a rename on the same filesystem never touches the running
  binary or the launcher a shell is reading.
- **Repair** (a firmware update removed the hook): `selfcheck`, `hook install`, reboot. A Repair that places new
  files first, as an Install does, ends with `hook install --fresh` instead.
- **Remove:** `uninstall`, reboot.

## Error codes

| Code | Command |
|---|---|
| `usage` | any: an unknown command or argument (exit code 2) |
| `selftest_failed` | selftest |
| `rclocal_missing`, `rclocal_unreadable`, `backup_failed`, `rclocal_write_failed` | hook, migrate, uninstall |
| `rclocal_unusual` | hook install and remove, migrate |
| `backpocket_running` | migrate |
| `stop_failed` | migrate, uninstall |
| `copy_failed`, `verify_failed` | migrate |
| `remove_failed` | migrate, uninstall |
| `internal` | any: an unexpected failure; the message says what |
