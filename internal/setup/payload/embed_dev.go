//go:build !release

package payload

import "embed"

//go:embed testdata/stub
var embedded embed.FS

const (
	embeddedRoot = "testdata/stub"
	isStub       = true
)
