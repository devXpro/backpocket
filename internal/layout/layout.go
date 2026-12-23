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
	Launcher = "start.sh"   // started by the rc.local hook
	Prev     = ".prev"      // suffix of the previous build, kept by an update for the launcher's rollback
	PIDFile  = "serve.pid"
	Log      = "serve.log"

	// Switches the owner, the installer or the launcher create.
	Disable = "DISABLE" // no start at boot; the boot guard writes its reason into it
	Stop    = "STOP"    // the launcher ends and the daemon undoes its changes on the way out (uninstall)

	// The launcher's protocol with the daemon.
	FailedBoots   = "failed-boots"   // boots in a row in which Backpocket never got healthy
	PendingUpdate = "pending-update" // "from=X to=Y", written by the updater, removed by the new build once healthy
	RolledBack    = "rolled-back"    // the launcher rolled an update back: "from=X to=Y at=T code=N"
	Stopped       = "stopped"        // the crash guard stopped the launcher: "at=T code=N"

	RCLocalBackup = "rc.local.bak" // /etc/rc.local as it was before the last hook change
	ShaperState   = "shaper.json"
)
