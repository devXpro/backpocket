// Command backpocket-setup is Backpocket Setup: a one-button installer that
// puts Backpocket on a ZTE U60 Pro through the router's own USB debugging.
// It serves its page on 127.0.0.1 and opens it in the default browser.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/devXpro/backpocket/internal/setup/adb"
	"github.com/devXpro/backpocket/internal/setup/app"
	"github.com/devXpro/backpocket/internal/setup/desktop"
	"github.com/devXpro/backpocket/internal/setup/discover"
	"github.com/devXpro/backpocket/internal/setup/flow"
	"github.com/devXpro/backpocket/internal/setup/payload"
)

// version is set at build time: -ldflags "-X main.version=1.0.0".
var version = "dev"

func main() {
	p, perr := payload.Load()
	cache, err := adb.DefaultCacheDir()
	if err != nil {
		cache = filepath.Join(os.TempDir(), "Backpocket Setup")
	}
	cfg := flow.Config{
		Targets: func() []flow.Target {
			var out []flow.Target
			for _, h := range discover.Candidates() {
				out = append(out, flow.HostTarget(h))
			}
			return out
		},
		Payload:      p,
		PayloadErr:   perr,
		Fetcher:      &adb.Fetcher{CacheDir: cache},
		DiagDir:      diagDir(),
		Desktop:      desktop.System{},
		SetupVersion: version,
	}
	opt := app.Options{StateDir: cache, Grace: 8 * time.Second}
	for _, a := range os.Args[1:] {
		switch a {
		case "-no-browser", "--no-browser":
			opt.NoBrowser = true
		case "-version", "--version":
			fmt.Println("Backpocket Setup", version, "carrying Backpocket", p.Version)
			return
		}
	}
	if err := app.Run(cfg, opt); err != nil {
		fmt.Fprintln(os.Stderr, "backpocket-setup:", err)
		os.Exit(1)
	}
}

// diagDir is the user's Downloads folder, or the home folder without one.
func diagDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return os.TempDir()
	}
	if d := filepath.Join(home, "Downloads"); isDir(d) {
		return d
	}
	return home
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}
