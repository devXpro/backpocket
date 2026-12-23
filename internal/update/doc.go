// Package update keeps Backpocket up to date over the air from GitHub
// releases of devXpro/backpocket.
//
// A release carries backpocket-linux-arm64, start.sh, manifest.json (the
// version, channel, date, supported models, notes URL and each file's name,
// sha256 and size) and manifest.json.sig (an ed25519 signature over the
// manifest's exact bytes). The updater checks once a day and on demand, and
// downloads only when the owner presses Install or turned auto-install on:
// the router is often on paid mobile data. The stable channel reads the
// latest release through the repository's download links, never the REST
// API, whose 60 requests an hour are shared by every router behind a
// carrier's NAT; the beta channel needs the API to see pre-releases and
// falls back to the stable path when that limit is reached.
//
// An install downloads to update/, checks the signature against the keys
// built into this binary, then each file's size and sha256, runs the new
// binary's self-test, and swaps: the current build becomes .prev, the new one
// current, by rename on the same filesystem (a running binary is never
// overwritten). It writes pending-update and exits; the launcher starts the
// new build, which confirms the update once healthy, or the launcher rolls it
// back (deploy/start.sh).
package update
