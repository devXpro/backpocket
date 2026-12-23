package update

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"strings"
)

// The assets of a release.
const (
	BinaryAsset    = "backpocket-linux-arm64"
	LauncherAsset  = "start.sh"
	ManifestAsset  = "manifest.json"
	SignatureAsset = "manifest.json.sig"
)

// Size limits for what the updater downloads.
const (
	MaxManifest  = 64 << 10
	MaxSignature = 1 << 10
	MaxBinary    = 64 << 20
	MaxLauncher  = 1 << 20
)

// Errors of the manifest checks.
var (
	ErrSignature = errors.New("the manifest is not signed by a trusted key")
	ErrManifest  = errors.New("bad manifest")
)

// Manifest is manifest.json, signed with the release key.
type Manifest struct {
	Version  string   `json:"version"`
	Channel  string   `json:"channel"` // the channel the build was cut for
	Date     string   `json:"date"`    // RFC 3339
	Commit   string   `json:"commit,omitempty"`
	Models   []string `json:"models"` // router models it runs on, e.g. ["MU5250"]
	NotesURL string   `json:"notes_url"`
	Files    []File   `json:"files"`
}

// File is one asset the manifest vouches for.
type File struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"` // lower-case hex
	Size   int64  `json:"size"`
}

// File returns the manifest's entry for an asset.
func (m *Manifest) File(name string) (File, bool) {
	for _, f := range m.Files {
		if f.Name == name {
			return f, true
		}
	}
	return File{}, false
}

// Size is the download size: every file.
func (m *Manifest) Size() int64 {
	var n int64
	for _, f := range m.Files {
		n += f.Size
	}
	return n
}

// Supports reports whether the build runs on this router model.
func (m *Manifest) Supports(model string) bool {
	for _, x := range m.Models {
		if x == model {
			return true
		}
	}
	return false
}

// ParseKeys decodes base64 ed25519 public keys.
func ParseKeys(keys []string) ([]ed25519.PublicKey, error) {
	out := make([]ed25519.PublicKey, 0, len(keys))
	for _, k := range keys {
		b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(k))
		if err != nil || len(b) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("public key %.12s...: not a base64 ed25519 key", k)
		}
		out = append(out, ed25519.PublicKey(b))
	}
	return out, nil
}

// Sign returns the signature file for a manifest: base64 of the ed25519
// signature over its exact bytes, and a newline.
func Sign(manifest []byte, key ed25519.PrivateKey) []byte {
	return []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(key, manifest)) + "\n")
}

// Verify checks that one of keys signed the manifest's exact bytes, then
// reads and checks the manifest: a version, a known channel, models, an
// https notes URL, and exactly the binary and the launcher with a sha256
// and a size within limits. sig holds one base64 signature per line: during
// a key rotation a release is signed with the old and the new key, and any
// trusted line is enough.
func Verify(manifest, sig []byte, keys []ed25519.PublicKey) (*Manifest, error) {
	if !signed(manifest, sig, keys) {
		return nil, ErrSignature
	}
	var m Manifest // unknown fields are fine: later manifests may add some
	if err := json.Unmarshal(manifest, &m); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManifest, err)
	}
	if err := m.check(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManifest, err)
	}
	return &m, nil
}

func signed(manifest, sig []byte, keys []ed25519.PublicKey) bool {
	for _, line := range bytes.Fields(sig) {
		raw, err := base64.StdEncoding.DecodeString(string(line))
		if err != nil || len(raw) != ed25519.SignatureSize {
			continue
		}
		for _, k := range keys {
			if ed25519.Verify(k, manifest, raw) {
				return true
			}
		}
	}
	return false
}

func (m *Manifest) check() error {
	if _, err := ParseVersion(m.Version); err != nil {
		return err
	}
	if m.Channel != Stable && m.Channel != Beta {
		return fmt.Errorf("channel %q", m.Channel)
	}
	if len(m.Models) == 0 {
		return errors.New("no models")
	}
	if !strings.HasPrefix(m.NotesURL, "https://") {
		return errors.New("notes_url must be https")
	}
	limits := map[string]int64{BinaryAsset: MaxBinary, LauncherAsset: MaxLauncher}
	if len(m.Files) != len(limits) {
		return fmt.Errorf("%d files, want %s and %s", len(m.Files), BinaryAsset, LauncherAsset)
	}
	for _, f := range m.Files {
		limit, ok := limits[f.Name]
		if !ok {
			return fmt.Errorf("unknown file %q", f.Name)
		}
		delete(limits, f.Name)
		if f.Size <= 0 || f.Size > limit {
			return fmt.Errorf("%s: size %d", f.Name, f.Size)
		}
		if b, err := hex.DecodeString(f.SHA256); err != nil || len(b) != sha256.Size || f.SHA256 != strings.ToLower(f.SHA256) {
			return fmt.Errorf("%s: sha256 %q", f.Name, f.SHA256)
		}
	}
	return nil
}

// Checker hashes a download as it is written and refuses a byte more than
// the manifest says.
type Checker struct {
	file File
	h    hash.Hash
	n    int64
}

// NewChecker checks a download against its manifest entry.
func NewChecker(f File) *Checker { return &Checker{file: f, h: sha256.New()} }

func (c *Checker) Write(p []byte) (int, error) {
	if c.n+int64(len(p)) > c.file.Size {
		return 0, fmt.Errorf("%s: larger than the %d bytes the manifest says", c.file.Name, c.file.Size)
	}
	c.n += int64(len(p))
	return c.h.Write(p)
}

// Done checks the size and the sha256 of everything written.
func (c *Checker) Done() error {
	if c.n != c.file.Size {
		return fmt.Errorf("%s: %d bytes, the manifest says %d", c.file.Name, c.n, c.file.Size)
	}
	if got := hex.EncodeToString(c.h.Sum(nil)); got != c.file.SHA256 {
		return fmt.Errorf("%s: sha256 differs from the manifest", c.file.Name)
	}
	return nil
}
