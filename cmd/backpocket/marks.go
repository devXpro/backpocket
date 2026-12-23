package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/devXpro/backpocket/internal/atomicfile"
	"github.com/devXpro/backpocket/internal/layout"
)

// writeMarker leaves a marker for the launcher in dir: a folder of mode 0700
// owned by this process's user (root on the router), never a symlink. A folder
// someone else made is refused, so nobody can fake a marker the launcher acts
// on.
func writeMarker(dir, name, content string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	switch {
	case !st.IsDir():
		return fmt.Errorf("%s is not a folder", dir)
	case !ok || int(sys.Uid) != os.Geteuid():
		return fmt.Errorf("%s belongs to someone else", dir)
	case st.Mode().Perm() != 0o700:
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	return atomicfile.Write(filepath.Join(dir, name), []byte(content), 0o600)
}

// startWatch leaves the slow-start note in the folder when the daemon is not
// healthy after a while, from a timer that fires even when the start-up hangs
// for good. The launcher removes the note when it sees the start end, so the
// next boot finds it only after a start that hung until a reboot, and counts
// it: a failed boot, and a failed start of a pending update.
type startWatch struct {
	dir   string
	mu    sync.Mutex
	over  bool
	timer *time.Timer
}

func watchStart(dir, version string, after time.Duration, logger *log.Logger) *startWatch {
	w := &startWatch{dir: dir}
	w.timer = time.AfterFunc(after, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.over {
			return
		}
		logger.Printf("not healthy after %s: unless it gets healthy, the next boot counts this one as failed", after)
		note := fmt.Sprintf("version=%s at=%d\n", version, time.Now().Unix())
		if err := atomicfile.Write(filepath.Join(dir, layout.SlowStart), []byte(note), 0o644); err != nil {
			logger.Printf("slow-start note: %v", err)
		}
	})
	return w
}

// healthy ends the watch: the start-up is done, so neither this boot nor the
// ones before it count as failed any more.
func (w *startWatch) healthy() {
	w.stop()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, name := range []string{layout.SlowStart, layout.BootFailed, layout.FailedBoots} {
		_ = os.Remove(filepath.Join(w.dir, name))
	}
}

// stop ends the watch without a note.
func (w *startWatch) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.over = true
	w.timer.Stop()
}
