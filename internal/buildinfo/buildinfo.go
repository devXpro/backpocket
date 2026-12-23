// Package buildinfo holds the version and commit of this build. Releases set
// both at build time (scripts/release.sh):
//
//	-ldflags "-X github.com/devXpro/backpocket/internal/buildinfo.Version=1.0.0
//	          -X github.com/devXpro/backpocket/internal/buildinfo.Commit=abc1234"
package buildinfo

import "runtime/debug"

// Set by -ldflags -X. A plain "go build" gives "dev" and the commit Go
// recorded from git, if any.
var (
	Version = "dev"
	Commit  = ""
)

// Get returns the version and the short commit.
func Get() (version, commit string) {
	commit = Commit
	if commit == "" {
		if bi, ok := debug.ReadBuildInfo(); ok {
			for _, s := range bi.Settings {
				if s.Key == "vcs.revision" && len(s.Value) >= 7 {
					commit = s.Value[:7]
				}
			}
		}
	}
	return Version, commit
}
