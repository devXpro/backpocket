// Package payload is the router-side files Setup carries: the Backpocket
// binary for the router and its launcher, with the release manifest. The
// release build embeds dist/payload (copied to ./release by
// scripts/build-setup.sh, build tag "release"); other builds embed a stub
// that is only good for the fake router.
package payload

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
)

// File names in the payload, as the core's scripts/release.sh writes them.
const (
	BinaryName   = "backpocket-linux-arm64"
	StartName    = "start.sh"
	ManifestName = "manifest.json"
)

// Payload is a checked payload.
type Payload struct {
	Version string
	Channel string
	Dev     bool // the stub: never for a real router
	Binary  []byte
	StartSh []byte
}

type manifest struct {
	Version string `json:"version"`
	Channel string `json:"channel"`
	Files   []struct {
		Name   string `json:"name"`
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	} `json:"files"`
}

// Load reads and checks the embedded payload.
func Load() (Payload, error) {
	sub, err := fs.Sub(embedded, embeddedRoot)
	if err != nil {
		return Payload{}, err
	}
	p, err := FromFS(sub)
	p.Dev = isStub
	return p, err
}

// FromFS reads a payload folder and checks every file against the manifest's
// size and sha256.
func FromFS(fsys fs.FS) (Payload, error) {
	raw, err := fs.ReadFile(fsys, ManifestName)
	if err != nil {
		return Payload{}, fmt.Errorf("payload: %w", err)
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Payload{}, fmt.Errorf("payload: manifest: %w", err)
	}
	if m.Version == "" {
		return Payload{}, fmt.Errorf("payload: the manifest has no version")
	}
	files := map[string][]byte{}
	for _, f := range m.Files {
		b, err := fs.ReadFile(fsys, f.Name)
		if err != nil {
			return Payload{}, fmt.Errorf("payload: %w", err)
		}
		sum := sha256.Sum256(b)
		if int64(len(b)) != f.Size || hex.EncodeToString(sum[:]) != f.SHA256 {
			return Payload{}, fmt.Errorf("payload: %s doesn't match the manifest", f.Name)
		}
		files[f.Name] = b
	}
	p := Payload{Version: m.Version, Channel: m.Channel, Binary: files[BinaryName], StartSh: files[StartName]}
	if p.Binary == nil || p.StartSh == nil {
		return Payload{}, fmt.Errorf("payload: the manifest must list %s and %s", BinaryName, StartName)
	}
	return p, nil
}
