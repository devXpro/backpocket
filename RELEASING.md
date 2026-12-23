# Releasing Backpocket

Routers update themselves from the GitHub releases of `devXpro/backpocket`. This page is how to cut a beta, promote
it to stable, and rotate the signing key. Only the maintainer does this; `scripts/release.sh` never publishes unless
it is given `--publish`.

## What a release is

| Asset | What |
|---|---|
| `backpocket-linux-arm64` | the binary, built with `-trimpath`, `CGO_ENABLED=0`, no VCS stamp, the version and commit set by `-ldflags -X` |
| `start.sh` | the launcher (`deploy/start.sh`) |
| `manifest.json` | version, channel, date (the commit's), commit, supported models (`MU5250`), notes URL, and each file's name, sha256 and size |
| `manifest.json.sig` | base64 ed25519 signatures over the manifest's exact bytes, one per line |

- **Channels.** A router on `stable` takes the release GitHub marks **Latest** (by default the newest release that is
  not a pre-release); on `beta`, the newest release of all, by version. A router never goes back to an older version.
  The channel is set on the page (System) and kept in `/data/backpocket/channel`.
- **How a router asks.** Stable never uses GitHub's API: the router reads
  `https://github.com/devXpro/backpocket/releases/latest/download/manifest.json`, then the signature and, on Install,
  the files from `https://github.com/devXpro/backpocket/releases/download/v<version>/<name>`. These links redirect to
  the release CDN, which is outside the API's quota of 60 requests an hour per IP address (behind a carrier's NAT
  many routers share one address). Beta lists the releases through the API, the only way to see pre-releases; when
  that quota is used up, the check takes the stable path for that time instead.
- **Keep Latest a Backpocket release.** The release GitHub marks Latest must carry the four assets: a stable router
  reads nothing else. Anything else published here (a Backpocket Setup build, say) goes into a Backpocket release or is
  published with `--latest=false`.
- **What a router does:** it checks once a day (and when the owner presses Check for Updates), downloads only the
  manifest and its signature, verifies them against the public keys built into the binary it runs
  (`internal/update/keys.go`), checks the manifest's channel (a stable router takes only a manifest signed as
  `stable`), and shows the size. Only Install (or auto-install, off by default) downloads the binary; it must match
  the manifest's size and sha256, pass its `selftest` and report the manifest's version. Then the swap and the
  restart. The update counts as done only after the new build has run healthy for 5 minutes; until then no other
  update can start, and if the new build keeps failing (5 failed starts, also across reboots, or 3 boots in a row
  without a healthy start) the launcher rolls it back. A rolled-back version is never offered to that router again.
- **The launcher is never updated over the air.** A release whose `start.sh` differs from the router's (by sha256) is
  shown as "needs Backpocket Setup" (`needs_setup`) and not installed. So a change to `deploy/start.sh` means a Setup
  release: publish the router release as usual (its manifest lists `start.sh`, and Setup embeds the payload), and tell
  owners to run Backpocket Setup's update; routers that keep the old launcher stay on the version before.
- `dist/payload/` holds the four assets after a build; Backpocket Setup embeds them.
- **Reproducible:** the same commit and Go version (the one in `go.mod`, 1.25.9) give the same bytes. To check a
  release, run the dry run on its commit and compare the sha256 values with the manifest's.

## Once: the release key

The private key is an ed25519 seed that lives only in the macOS Keychain, item `backpocket-release-signing`. It never
goes to a file or the screen: `bp-sign keygen` writes it only to a pipe, and the release script pipes it from the
Keychain into `bp-sign`.

```sh
seed=$(go run ./cmd/bp-sign keygen 2>release-key.pub)   # the seed stays in this shell's memory
printf 'add-generic-password -U -a backpocket -s backpocket-release-signing -w %s\n' "$seed" | security -i
unset seed
cat release-key.pub && rm release-key.pub                # the public key, nothing secret
```

`security -i` reads the command from the pipe, so the seed never appears in a process list. Back the seed up where
you keep such secrets (a password manager, never a plain file). A lost key means no router can verify a release
anymore until it is reinstalled with Backpocket Setup.

Then put the public key **first** in `TrustedKeys` in `internal/update/keys.go`, drop `PlaceholderKey` from the list,
commit. Builds that still carry only the placeholder verify no update at all, and `--publish` refuses to release when
the signature does not verify with the keys in the source. The first build to ship with the real key goes to routers
through Backpocket Setup (a router can only verify keys its own build knows).

The first signing in a session may show the Keychain's dialog asking to let `security` read the item: allow it.

## Cut a beta

1. On the commit to release: `go test ./...` passes, `golangci-lint run ./...` reports 0 issues, the tree is clean,
   and the commit is pushed (the release points the new tag at it).
2. Dry run: `scripts/release.sh 1.1.0-beta.1 --beta`. It builds `dist/payload/`, signs, verifies against the keys
   in the source and prints the sha256 values. Read the manifest.
3. Publish: `scripts/release.sh 1.1.0-beta.1 --beta --publish`. It refuses a dirty tree, another Go version, an
   existing tag or release, and a signature the routers would refuse, then runs `gh release create v1.1.0-beta.1
   --prerelease` with the four assets and generated notes.
4. On a router on the beta channel (the owner's): System, Check for Updates, Install. The page shows the download,
   then Backpocket restarts into the new build and shows "Installing…" until the build has run healthy for 5 minutes;
   then System says "Updated from ...". If the new build does not start, the launcher goes back to the old one and
   System says "Rolled back from 1.1.0-beta.1".

Fix and repeat with `1.1.0-beta.2`, and so on.

## Promote to stable

Release the same commit again as the plain version:

```sh
git checkout <the beta's commit>
scripts/release.sh 1.1.0            # dry run
scripts/release.sh 1.1.0 --publish
```

The code is the same as the beta's; only the version string and the manifest's channel differ, so stable routers show
`1.1.0` and beta routers move from `1.1.0-beta.N` to `1.1.0` too (a release is newer than its pre-releases). This is
the only way to promote: flipping the beta's GitHub release to a full release does not work, because its signed
manifest says `beta` and stable routers refuse it.

## A bad release

- Delete it on GitHub (`gh release delete vX --cleanup-tag`): routers that have not installed it no longer see it.
- Routers where it failed to start rolled back by themselves and will not take that version again.
- Routers where it runs badly get the fix as a higher version: publish `X.Y.Z+1` (never reuse a version).

## Rotate the signing key

A router trusts only the keys of the build it runs, so the new key has to reach the routers before it signs alone.

1. Make the new key as above, in a new Keychain item (say `backpocket-release-signing-2`).
2. Put its public key first in `TrustedKeys`, keep the old one second, commit.
3. Release with both signatures for a while: `BACKPOCKET_SIGNING_ITEMS="backpocket-release-signing-2
   backpocket-release-signing" scripts/release.sh ...`. Every router verifies it, whichever key it knows, and installs
   the build that trusts the new key.
4. When the routers you care about run such a build (a few releases later), sign with the new item only, remove the
   old key from `TrustedKeys`, and delete the old Keychain item.

If the old key leaked, skip step 3's grace period: remove the old key at once and reinstall routers with Backpocket
Setup.

## Notes

- Checks need no token. Stable checks use only the download links; beta checks use the REST API (60 requests an hour
  per IP address, shared behind a carrier's NAT) and fall back to the stable path when that quota is used up, so a
  beta router then sees the latest stable release until its next check; a beta already on offer stays when that
  path offers nothing.
- Routers run builds of several versions with whatever launcher Setup last placed: keep the launcher's protocol
  (`internal/layout`: `pending-update`, `pending-fails`, `rolled-back`, `stopped`, `failed-boots`, `boot-failed`,
  `slow-start`, `STOP`, `DISABLE` and the markers `applied` and `healthy` in `/tmp/backpocket`) compatible between
  releases.
