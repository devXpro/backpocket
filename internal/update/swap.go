package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/devXpro/backpocket/internal/atomicfile"
	"github.com/devXpro/backpocket/internal/layout"
)

// Swap makes a downloaded build current in dir. For the launcher, then the
// binary: the current file is kept as <name>.prev (a hard link, so the name
// is never missing, not even after a power cut), and the new file is renamed
// over the current name. A running binary or launcher keeps its old copy; the
// launcher starts the new binary when the daemon exits and runs the new
// launcher from the next boot. pending (for example "from=1.0.0 to=1.0.1") is
// written to pending-update right before the binary moves, so from then on
// the launcher rolls back a build that never gets healthy. newBinary and
// newLauncher must be on the same filesystem as dir. On an error nothing is
// left half done: the launcher is put back and pending-update removed.
func Swap(dir, newBinary, newLauncher, pending string) (err error) {
	bin, launcher := filepath.Join(dir, layout.Binary), filepath.Join(dir, layout.Launcher)
	if err := keepPrev(launcher); err != nil {
		return err
	}
	if err := os.Rename(newLauncher, launcher); err != nil {
		return fmt.Errorf("swap the launcher: %w", err)
	}
	pendingPath := filepath.Join(dir, layout.PendingUpdate)
	defer func() {
		if err != nil { // back to the old launcher, no pending update
			_ = os.Rename(launcher+layout.Prev, launcher)
			_ = os.Remove(pendingPath)
		}
	}()
	if err := keepPrev(bin); err != nil {
		return err
	}
	if err := atomicfile.Write(pendingPath, []byte(pending+"\n"), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", layout.PendingUpdate, err)
	}
	if err := os.Rename(newBinary, bin); err != nil {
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
