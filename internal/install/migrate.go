package install

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/devXpro/backpocket/internal/atomicfile"
	"github.com/devXpro/backpocket/internal/layout"
)

// MigrateResult is the answer of "backpocket migrate".
type MigrateResult struct {
	Migrated bool     `json:"migrated"`
	Items    []string `json:"items"` // the files moved, relative to the folder
}

// oldBinary is the daemon of the install from before the rename.
const oldBinary = "homenet"

// stateFiles are the old install's settings and state, in the order they are
// copied: profile files before the list that names them, the list before
// the on/off state that points into it. Binaries, launchers, logs and the pid
// file stay behind.
var stateFiles = []string{
	"profile.conf",   // the single profile of the first builds (imported once as "Home")
	"profiles.json",  // the profile list
	"state.json",     // the tunnel switch and the active profile
	"sessions.json",  // logins (the app stays signed in)
	"clients.json",   // counters and speed limits
	"shaper.json",    // whether the accelerator was switched off
	"CLIENTS_OFF",    // the owner's off switches
	"SHAPER_DRY_RUN", //
	"rc.local.orig",  // the owner's copy of the stock rc.local
}

// Migrate moves the old /data/homenet install into /data/backpocket without
// losing a setting: it stops the old launcher and daemon (DISABLE, then
// SIGTERM; the daemon saves its counters and leaves the tunnel as it is),
// copies the state, checks every copy byte for byte, removes the old hook
// line and then the old folder. Safe to run twice: without the old folder it
// does nothing. While the old folder exists its state wins, so a migrate cut
// short is finished by the next one. On a failure the old install is left in
// place and starts again at the next boot.
func (s System) Migrate() (MigrateResult, error) {
	res := MigrateResult{Items: []string{}}
	if !exists(s.OldDir) {
		return res, nil
	}
	if s.running(s.Dir, layout.Binary) {
		return res, fail("backpocket_running", "Backpocket is running from %s; migrate runs before its first start", s.Dir)
	}
	// The hook install that follows would refuse an unusual rc.local, and the old install would be gone: refuse
	// now, while nothing has changed.
	if rc, err := os.ReadFile(s.RCLocal); err == nil && !RCLocalUsual(rc) {
		return res, errUnusual
	}
	// DISABLE stops the old launcher. Ours says so in its first words, so a later run puts the old install back
	// on a failure even after a run that was cut short; the owner's own DISABLE stays.
	disable := filepath.Join(s.OldDir, layout.Disable)
	if !exists(disable) {
		if err := os.WriteFile(disable, []byte(migratingNote+s.Dir+"\n"), 0o644); err != nil {
			return res, fail("stop_failed", "cannot stop the old launcher: %v", err)
		}
	}
	undo := func() {
		if b, err := os.ReadFile(disable); err == nil && strings.HasPrefix(string(b), migratingNote) {
			_ = os.Remove(disable)
		}
	}
	if err := s.stopInstall(s.OldDir, oldBinary); err != nil {
		undo()
		return res, err
	}
	items, err := s.copyState()
	if err != nil {
		undo()
		return res, err
	}
	s.logf("migrate: copied %d items from %s", len(items), s.OldDir)
	if rc, err := os.ReadFile(s.RCLocal); err == nil {
		next, err := removeLegacyHook(rc)
		if err == nil && !bytes.Equal(next, rc) {
			err = s.writeRCLocal(rc, next, true)
		}
		if err != nil {
			undo()
			return res, err
		}
		if !bytes.Equal(next, rc) {
			s.logf("migrate: removed the old hook line")
		}
	}
	if err := os.RemoveAll(s.OldDir); err != nil {
		return res, fail("remove_failed", "%v", err)
	}
	s.logf("migrate: removed %s", s.OldDir)
	res.Migrated, res.Items = true, items
	return res, nil
}

// migratingNote starts the DISABLE migrate writes into the old folder.
const migratingNote = "migrating to "

// removeLegacyHook drops the old line, which must stand alone at top level.
func removeLegacyHook(rc []byte) ([]byte, error) {
	if !RCLocalUsual(rc) {
		return nil, errUnusual
	}
	lines := splitLines(rc)
	kept := make([]line, 0, len(lines))
	for _, l := range lines {
		if !isLine(l, LegacyHookLine) {
			kept = append(kept, l)
		}
	}
	if len(kept) == len(lines) {
		return rc, nil
	}
	return joinLines(kept), nil
}

// copyState copies the old state files and the profiles, each atomically and
// with its mode, and reads every copy back.
func (s System) copyState() ([]string, error) {
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return nil, fail("copy_failed", "%v", err)
	}
	var items []string
	copyOne := func(rel string) error {
		src, dst := filepath.Join(s.OldDir, rel), filepath.Join(s.Dir, rel)
		st, err := os.Lstat(src)
		if errors.Is(err, os.ErrNotExist) || err == nil && !st.Mode().IsRegular() {
			return nil
		}
		if err != nil {
			return fail("copy_failed", "%s: %v", rel, err)
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return fail("copy_failed", "%s: %v", rel, err)
		}
		if err := atomicfile.Write(dst, data, st.Mode().Perm()); err != nil {
			return fail("copy_failed", "%s: %v", rel, err)
		}
		if back, err := os.ReadFile(dst); err != nil || !bytes.Equal(back, data) {
			return fail("verify_failed", "%s: the copy differs from the original", rel)
		}
		items = append(items, rel)
		return nil
	}
	// Profiles first: the list must never name a file that is not there yet.
	if entries, err := os.ReadDir(filepath.Join(s.OldDir, "profiles")); err == nil {
		dir := filepath.Join(s.Dir, "profiles")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fail("copy_failed", "%v", err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, fail("copy_failed", "%v", err)
		}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".conf") {
				if err := copyOne("profiles/" + e.Name()); err != nil {
					return nil, err
				}
			}
		}
	}
	for _, name := range stateFiles {
		if err := copyOne(name); err != nil {
			return nil, err
		}
	}
	return items, nil
}
