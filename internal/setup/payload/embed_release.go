//go:build release

package payload

import "embed"

// The release build needs ./release filled from dist/payload by
// scripts/build-setup.sh.
//
//go:embed release/backpocket-linux-arm64 release/start.sh release/manifest.json
var embedded embed.FS

const (
	embeddedRoot = "release"
	isStub       = false
)
