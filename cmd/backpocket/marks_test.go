package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Review 2, finding 6: the markers live in a folder of mode 0700 that the
// daemon's user owns; a symlink or a file in its place is refused.
func TestWriteMarker(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "backpocket")
	if err := writeMarker(dir, "healthy", "1.0.0\n"); err != nil {
		t.Fatal(err)
	}
	mode := func(path string) os.FileMode {
		t.Helper()
		st, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		return st.Mode()
	}
	if m := mode(dir); !m.IsDir() || m.Perm() != 0o700 {
		t.Errorf("folder mode %v", m)
	}
	if m := mode(filepath.Join(dir, "healthy")); !m.IsRegular() || m.Perm() != 0o600 {
		t.Errorf("marker mode %v", m)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "healthy")); err != nil || string(b) != "1.0.0\n" {
		t.Errorf("marker %q (%v)", b, err)
	}

	// A folder of ours with a looser mode is tightened.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeMarker(dir, "applied", "1.0.0\n"); err != nil {
		t.Fatal(err)
	}
	if m := mode(dir); m.Perm() != 0o700 {
		t.Errorf("folder mode after a write %v", m)
	}

	// A symlink in the folder's place is refused, and nothing is written where it points.
	other := filepath.Join(base, "other")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	if err := writeMarker(link, "healthy", "x\n"); err == nil {
		t.Error("a symlinked folder was accepted")
	}
	if _, err := os.Stat(filepath.Join(other, "healthy")); err == nil {
		t.Error("a marker was written through the symlink")
	}
	// So is a file.
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeMarker(file, "healthy", "x\n"); err == nil {
		t.Error("a file in the folder's place was accepted")
	}
}
