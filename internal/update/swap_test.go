package update

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/devXpro/backpocket/internal/layout"
)

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func content(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return "<none>"
	}
	return string(b)
}

func TestSwapKeepsThePreviousBuild(t *testing.T) {
	dir := t.TempDir()
	bin, launcher := filepath.Join(dir, layout.Binary), filepath.Join(dir, layout.Launcher)
	put(t, bin, "v1 binary")
	put(t, launcher, "v1 launcher")
	// A running process holds the old binary open: it must keep reading the old bytes.
	running, err := os.Open(bin)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = running.Close() }()

	for i, v := range []string{"v2", "v3"} {
		put(t, filepath.Join(dir, "update", BinaryAsset), v+" binary")
		put(t, filepath.Join(dir, "update", LauncherAsset), v+" launcher")
		prev := []string{"v1", "v2"}[i]
		if err := Swap(dir, filepath.Join(dir, "update", BinaryAsset), filepath.Join(dir, "update", LauncherAsset), "from="+prev+" to="+v); err != nil {
			t.Fatal(err)
		}
		for path, want := range map[string]string{
			bin: v + " binary", bin + ".prev": prev + " binary", launcher: v + " launcher", launcher + ".prev": prev + " launcher",
			filepath.Join(dir, layout.PendingUpdate): "from=" + prev + " to=" + v + "\n",
		} {
			if got := content(t, path); got != want {
				t.Errorf("%s: %s = %q, want %q", v, filepath.Base(path), got, want)
			}
		}
		if st, err := os.Stat(bin); err != nil || st.Mode().Perm() != 0o755 {
			t.Errorf("%s: binary mode %v", v, st.Mode())
		}
	}
	old := make([]byte, 9)
	if _, err := running.ReadAt(old, 0); err != nil || string(old) != "v1 binary" {
		t.Errorf("the running process sees %q", old)
	}
}

func TestSwapFailureLeavesTheOldBuild(t *testing.T) {
	dir := t.TempDir()
	put(t, filepath.Join(dir, layout.Binary), "v1 binary")
	put(t, filepath.Join(dir, layout.Launcher), "v1 launcher")
	put(t, filepath.Join(dir, "update", LauncherAsset), "v2 launcher")
	// The new binary is missing: the swap fails after the launcher moved.
	if err := Swap(dir, filepath.Join(dir, "update", BinaryAsset), filepath.Join(dir, "update", LauncherAsset), "from=v1 to=v2"); err == nil {
		t.Fatal("swap without a binary must fail")
	}
	for name, want := range map[string]string{layout.Binary: "v1 binary", layout.Launcher: "v1 launcher", layout.PendingUpdate: "<none>"} {
		if got := content(t, filepath.Join(dir, name)); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}
