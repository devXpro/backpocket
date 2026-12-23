package update

// Update states, as GET /api/v1/system shows them.
const (
	StateIdle        = "idle"        // nothing to install (or not checked yet)
	StateChecking    = "checking"    // asking GitHub
	StateAvailable   = "available"   // a newer build is out: Available says which and how big
	StateDownloading = "downloading" // Downloaded of Available.Size bytes so far
	StateInstalling  = "installing"  // the checks and the swap; then the new build runs until it is confirmed
	StateFailed      = "failed"      // the last check or install failed: Reason says why
	StateRolledBack  = "rolled_back" // the new build did not start, the launcher went back: RolledBackFrom
	StateNeedsSetup  = "needs_setup" // Available changes the launcher: only Backpocket Setup installs it
)

// Channels.
const (
	Stable = "stable" // the newest release that is not a pre-release
	Beta   = "beta"   // the newest release, pre-releases included
)

// Release is an update on offer.
type Release struct {
	Version    string `json:"version"`
	Size       int64  `json:"size"` // bytes Install downloads: the binary
	NotesURL   string `json:"notes_url"`
	Date       string `json:"date,omitempty"`
	Prerelease bool   `json:"prerelease"`
	NeedsSetup bool   `json:"needs_setup,omitempty"` // its launcher differs from the installed one: Setup installs it
}

// Event is the last thing that happened to the build, kept across restarts.
type Event struct {
	Kind    string `json:"kind"`              // installed | failed | rolled_back | stopped
	Version string `json:"version,omitempty"` // installed: the new build; failed, rolled_back: the one that failed
	From    string `json:"from,omitempty"`    // installed, rolled_back: the build before
	Reason  string `json:"reason,omitempty"`
	At      string `json:"at"` // RFC 3339, UTC
}

// Event kinds.
const (
	EventInstalled  = "installed"
	EventFailed     = "failed"
	EventRolledBack = "rolled_back"
	EventStopped    = "stopped" // the launcher's crash guard stopped Backpocket until the next boot
)

// Status is the updater's state.
type Status struct {
	State          string   `json:"state"`
	CheckedAt      string   `json:"checked_at,omitempty"` // the last finished check, RFC 3339 UTC
	Available      *Release `json:"available,omitempty"`  // available, downloading, installing; also failed after a known one
	Downloaded     int64    `json:"downloaded,omitempty"` // downloading: bytes so far
	Reason         string   `json:"reason,omitempty"`     // failed
	RolledBackFrom string   `json:"rolled_back_from,omitempty"`
	Last           *Event   `json:"last,omitempty"`
}

// Settings are the owner's update choices.
type Settings struct {
	Channel     string `json:"channel"`      // stable | beta
	AutoInstall bool   `json:"auto_install"` // install without asking (off by default: the router is often on paid data)
}
