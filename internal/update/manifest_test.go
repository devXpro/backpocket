package update

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// release is a signed release built in a test: its files, the manifest and
// the signature.
type release struct {
	version  string
	binary   []byte
	launcher []byte
	manifest []byte
	sig      []byte
}

func newKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func fileOf(name string, data []byte) File {
	sum := sha256.Sum256(data)
	return File{Name: name, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}
}

// testLauncher is the launcher of every test release unless one says
// otherwise; the test routers have it installed.
const testLauncher = "#!/bin/sh\n# launcher v2\n"

func makeRelease(t *testing.T, key ed25519.PrivateKey, version string, edit func(*Manifest)) release {
	t.Helper()
	return makeReleaseWith(t, key, version, testLauncher, edit)
}

// makeReleaseWith makes a release whose start.sh is launcher.
func makeReleaseWith(t *testing.T, key ed25519.PrivateKey, version, launcher string, edit func(*Manifest)) release {
	t.Helper()
	r := release{version: version, binary: []byte("binary " + version), launcher: []byte(launcher)}
	m := Manifest{Version: version, Channel: Stable, Date: "2026-12-24T10:00:00Z", Commit: "abc1234", Models: []string{"MU5250"},
		NotesURL: "https://github.com/devXpro/backpocket/releases/tag/v" + version,
		Files:    []File{fileOf(BinaryAsset, r.binary), fileOf(LauncherAsset, r.launcher)}}
	if edit != nil {
		edit(&m)
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	r.manifest = append(b, '\n')
	r.sig = Sign(r.manifest, key)
	return r
}

func pub(key ed25519.PrivateKey) ed25519.PublicKey { return key.Public().(ed25519.PublicKey) }

func TestVerifyManifest(t *testing.T) {
	key, other := newKey(t), newKey(t)
	r := makeRelease(t, key, "1.0.1", nil)
	m, err := Verify(r.manifest, r.sig, []ed25519.PublicKey{pub(key)})
	if err != nil || m.Version != "1.0.1" || m.Size() != int64(len(r.binary)+len(r.launcher)) || !m.Supports("MU5250") || m.Supports("MU5252") {
		t.Fatalf("good manifest: %+v %v", m, err)
	}
	// Rotation: the old key and the new one are both trusted for a while,
	// and releases carry both signatures, one per line.
	if _, err := Verify(r.manifest, r.sig, []ed25519.PublicKey{pub(other), pub(key)}); err != nil {
		t.Errorf("a key second in the list: %v", err)
	}
	both := append(Sign(r.manifest, other), r.sig...)
	for _, keys := range [][]ed25519.PublicKey{{pub(key)}, {pub(other)}} {
		if _, err := Verify(r.manifest, both, keys); err != nil {
			t.Errorf("two signatures, one trusted key: %v", err)
		}
	}
	if _, err := Verify(r.manifest, append([]byte("garbage\n"), r.sig...), []ed25519.PublicKey{pub(key)}); err != nil {
		t.Errorf("a bad line before a good one: %v", err)
	}

	tampered := bytes.Replace(r.manifest, []byte(`"MU5250"`), []byte(`"MU5251"`), 1)
	for name, c := range map[string]struct {
		manifest, sig []byte
		keys          []ed25519.PublicKey
	}{
		"tampered":         {tampered, r.sig, []ed25519.PublicKey{pub(key)}},
		"one more newline": {append(bytes.Clone(r.manifest), '\n'), r.sig, []ed25519.PublicKey{pub(key)}},
		"unknown key":      {r.manifest, r.sig, []ed25519.PublicKey{pub(other)}},
		"no keys":          {r.manifest, r.sig, nil},
		"empty signature":  {r.manifest, nil, []ed25519.PublicKey{pub(key)}},
		"garbage":          {r.manifest, []byte("not base64!"), []ed25519.PublicKey{pub(key)}},
		"short signature":  {r.manifest, []byte(base64.StdEncoding.EncodeToString([]byte("short"))), []ed25519.PublicKey{pub(key)}},
		"other's":          {r.manifest, Sign(r.manifest, other), []ed25519.PublicKey{pub(key)}},
	} {
		if _, err := Verify(c.manifest, c.sig, c.keys); !errors.Is(err, ErrSignature) {
			t.Errorf("%s: %v, want ErrSignature", name, err)
		}
	}

	for name, edit := range map[string]func(*Manifest){
		"bad version":   func(m *Manifest) { m.Version = "one" },
		"bad channel":   func(m *Manifest) { m.Channel = "nightly" },
		"no models":     func(m *Manifest) { m.Models = nil },
		"http notes":    func(m *Manifest) { m.NotesURL = "http://example.com/" },
		"a third file":  func(m *Manifest) { m.Files = append(m.Files, fileOf("extra", []byte("x"))) },
		"one file":      func(m *Manifest) { m.Files = m.Files[:1] },
		"a path":        func(m *Manifest) { m.Files[0].Name = "../backpocket-linux-arm64" },
		"zero size":     func(m *Manifest) { m.Files[0].Size = 0 },
		"too big":       func(m *Manifest) { m.Files[1].Size = MaxLauncher + 1 },
		"short sha256":  func(m *Manifest) { m.Files[0].SHA256 = "abc" },
		"upper sha256":  func(m *Manifest) { m.Files[0].SHA256 = strings.ToUpper(m.Files[0].SHA256) },
		"the same file": func(m *Manifest) { m.Files[1] = m.Files[0] },
	} {
		bad := makeRelease(t, key, "1.0.1", edit)
		if _, err := Verify(bad.manifest, bad.sig, []ed25519.PublicKey{pub(key)}); !errors.Is(err, ErrManifest) {
			t.Errorf("%s: %v, want ErrManifest", name, err)
		}
	}
	// Fields a later manifest may add are fine.
	extra := bytes.Replace(r.manifest, []byte(`"version"`), []byte(`"min_firmware": "B02", "version"`), 1)
	if _, err := Verify(extra, Sign(extra, key), []ed25519.PublicKey{pub(key)}); err != nil {
		t.Errorf("an unknown field: %v", err)
	}
}

func TestCheckerSizeAndSum(t *testing.T) {
	data := []byte("the binary")
	good := fileOf(BinaryAsset, data)
	c := NewChecker(good)
	if _, err := c.Write(data[:4]); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write(data[4:]); err != nil || c.Done() != nil {
		t.Errorf("good file: %v %v", err, c.Done())
	}
	c = NewChecker(good)
	if _, err := c.Write(append(bytes.Clone(data), '!')); err == nil {
		t.Error("a byte more than the manifest says must fail at once")
	}
	c = NewChecker(good)
	_, _ = c.Write(data[:5])
	if c.Done() == nil {
		t.Error("a short file must fail")
	}
	c = NewChecker(good)
	_, _ = c.Write([]byte("the binarY"))
	if c.Done() == nil {
		t.Error("a changed byte must fail")
	}
}

func TestParseKeys(t *testing.T) {
	keys, err := ParseKeys(TrustedKeys)
	if err != nil || len(keys) == 0 {
		t.Fatalf("the built-in keys: %v", err)
	}
	if _, err := ParseKeys([]string{"c2hvcnQ="}); err == nil {
		t.Error("a short key must fail")
	}
}
