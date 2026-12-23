// Package layout names Backpocket's folder on the router and the files in it.
// deploy/start.sh (the launcher) uses the same names: keep them in step.
package layout

// Folders.
const (
	Dir    = "/data/backpocket" // everything Backpocket keeps
	OldDir = "/data/homenet"    // the install from before the rename, moved by "backpocket migrate"
)

// Files in Dir.
const (
	Binary   = "backpocket" // the current build
	Launcher = "start.sh"   // started by the rc.local hook; placed by Backpocket Setup, never by an update
	Prev     = ".prev"      // suffix of the previous build, kept by an update for the launcher's rollback
	PIDFile  = "serve.pid"
	Log      = "serve.log"

	// Switches the owner, the installer or the launcher create.
	Disable = "DISABLE" // no start at boot; the boot guard writes its reason into it
	Stop    = "STOP"    // the launcher ends and the daemon undoes its changes on the way out (uninstall)

	// The launcher's protocol with the daemon.
	FailedBoots   = "failed-boots"   // boots in a row in which the daemon ran and never got healthy, counted at the next boot
	BootFailed    = "boot-failed"    // the launcher saw the daemon fail in this boot before it got healthy
	SlowStart     = "slow-start"     // the daemon ran 90 s without getting healthy; the launcher removes it when it sees that start end
	PendingUpdate = "pending-update" // "from=X to=Y", written by the updater, removed once the new build is confirmed
	PendingFails  = "pending-fails"  // failed starts of the pending update, across boots
	RolledBack    = "rolled-back"    // the launcher rolled an update back: "from=X to=Y at=T code=N" or "... boots=N"
	Stopped       = "stopped"        // the launcher gave up until the next boot: "at=T code=N"

	RCLocalBackup = "rc.local.bak" // /etc/rc.local as it was before the last hook change
	ShaperState   = "shaper.json"
)

// Markers the daemon leaves for the launcher in /tmp, so they last one boot.
// They live in MarkerDir, mode 0700 and owned by root; the launcher trusts a
// marker only when both the folder and the file are its owner's.
const (
	MarkerDir     = "/tmp/backpocket"
	AppliedMarker = "applied" // the daemon applied the saved state successfully in this boot
	HealthyMarker = "healthy" // the daemon got healthy in this boot
)
