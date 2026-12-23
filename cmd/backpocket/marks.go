package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/devXpro/backpocket/internal/atomicfile"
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
