package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/devXpro/backpocket/internal/atomicfile"
	"github.com/devXpro/backpocket/internal/layout"
)

// Swap makes a downloaded binary current in dir. The current binary is kept
// as backpocket.prev (a hard link, so the name is never missing, not even
// after a power cut), and the new one is renamed over the current name; a
// running binary keeps its old copy. pending (for example "from=1.0.0
// to=1.0.1") goes to pending-update right before the binary moves, so from
// then on the launcher rolls back a build that never gets healthy. newBinary
// must be on the same filesystem as dir. The launcher is never swapped: only
// Backpocket Setup places it. On an error nothing changes but .prev.
func Swap(dir, newBinary, pending string) error {
	bin := filepath.Join(dir, layout.Binary)
	if err := keepPrev(bin); err != nil {
		return err
	}
	pendingPath := filepath.Join(dir, layout.PendingUpdate)
	if err := atomicfile.Write(pendingPath, []byte(pending+"\n"), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", layout.PendingUpdate, err)
	}
	_ = os.Remove(filepath.Join(dir, layout.PendingFails)) // a fresh count for this update
	if err := os.Rename(newBinary, bin); err != nil {
		_ = os.Remove(pendingPath)
		return fmt.Errorf("swap the binary: %w", err)
	}
	return atomicfile.SyncDir(dir)
}

// keepPrev makes path.prev the same file as path: a hard link, or a copy
// where links do not work.
func keepPrev(path string) error {
	prev := path + layout.Prev
	if err := os.Remove(prev); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove the old %s: %w", filepath.Base(prev), err)
	}
	st, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil // nothing to keep (a first install by hand)
	}
	if err != nil {
		return err
	}
	if os.Link(path, prev) == nil {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return atomicfile.Write(prev, b, st.Mode().Perm())
}
