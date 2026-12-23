package install

import (
	"bytes"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/devXpro/backpocket/internal/layout"
	"github.com/devXpro/backpocket/internal/shaper"
	"github.com/devXpro/backpocket/internal/tunnel"
)

// UninstallResult is the answer of "backpocket uninstall".
type UninstallResult struct {
	Removed []string `json:"removed"` // "hook", then the folders removed
}

// installs are the two folders an uninstall clears, and the file that keeps
// each one's launcher from starting its daemon again.
func (s System) installs() []struct{ dir, bin, block string } {
	return []struct{ dir, bin, block string }{
		{s.Dir, layout.Binary, layout.Stop},
		{s.OldDir, oldBinary, layout.Disable},
	}
}

// Unhook is the part of an uninstall that must be done before anything is
// reported: STOP for Backpocket's launcher (DISABLE for an old homenet one)
// and the rc.local lines removed. From then on nothing starts Backpocket
// again, whatever happens to the rest. An unusual rc.local is left as it is:
// its line does nothing once the folder is gone. It reports whether rc.local
// changed.
func (s System) Unhook() (bool, error) {
	for _, in := range s.installs() {
		if !exists(in.dir) {
			continue
		}
		if err := os.WriteFile(filepath.Join(in.dir, in.block), []byte("uninstall\n"), 0o644); err != nil {
			return false, fail("stop_failed", "%v", err)
		}
	}
	rc, err := os.ReadFile(s.RCLocal)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fail("rclocal_unreadable", "%v", err)
	case !RCLocalUsual(rc):
		s.logf("uninstall: %s has an unusual shape and stays as it is; its Backpocket line does nothing once the folder is gone", s.RCLocal)
		return false, nil
	}
	next, _ := RemoveHooks(rc)
	if bytes.Equal(next, rc) {
		return false, nil
	}
	if err := s.writeRCLocal(rc, next, false); err != nil {
		return false, err
	}
	return true, nil
}

// Uninstall leaves a stock router: Unhook, then it stops Backpocket (the
// launcher, then a graceful stop of the daemon, which undoes its changes on
// the way out) and an old homenet install the same way, undoes whatever a
// daemon left behind and removes both folders. It never reboots. Called from
// the daemon itself (the page's Remove), it skips its own process: the daemon
// has stopped its loops before.
func (s System) Uninstall() (UninstallResult, error) {
	res := UninstallResult{Removed: []string{}}
	unhooked, err := s.Unhook()
	if err != nil {
		return res, err
	}
	if unhooked {
		res.Removed = append(res.Removed, "hook")
	}
	installs := s.installs()
	for _, in := range installs {
		if !exists(in.dir) {
			continue
		}
		if err := s.stopInstall(in.dir, in.bin); err != nil {
			return res, err
		}
	}
	Teardown(s.Runner, s.Log, filepath.Join(s.Dir, layout.ShaperState), filepath.Join(s.OldDir, layout.ShaperState))
	for _, in := range installs {
		if !exists(in.dir) {
			continue
		}
		if err := os.RemoveAll(in.dir); err != nil {
			return res, fail("remove_failed", "%v", err)
		}
		res.Removed = append(res.Removed, in.dir)
	}
	return res, nil
}

// Teardown undoes what a Backpocket daemon may have left in the kernel: the
// tunnel with its kill switch rules and firewall chains (LAN connections are
// flushed when it was on, so devices reconnect the stock way at once), the
// speed limit qdiscs, and the hardware accelerator if Backpocket switched it
// off. Stock rules and qdiscs stay. Safe to run when nothing is there.
func Teardown(r Runner, logger *log.Logger, shaperStates ...string) {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	cfg := tunnel.Default()
	out, _ := r.Run("ip", "rule", "show")
	on := false
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "90:") || strings.HasPrefix(l, "91:") {
			on = true
		}
	}
	tunnel.Down(r, cfg)
	if on {
		logger.Printf("tunnel removed, flushed LAN connections %v", tunnel.FlushLAN(r, cfg.LAN))
	}
	shaper.Cleanup(r, logger, shaperStates...)
}
