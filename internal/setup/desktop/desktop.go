// Package desktop opens things on the user's computer: the browser, a file
// in its folder, Windows' Device Manager.
package desktop

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"time"

	"github.com/devXpro/backpocket/internal/setup/sysexec"
)

func run(name string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return sysexec.Command(ctx, name, args...).Run()
}

// OpenURL opens url in the default browser.
func OpenURL(url string) error {
	switch runtime.GOOS {
	case "darwin":
		return run("open", url)
	case "windows":
		return run("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		return run("xdg-open", url)
	}
}

// Reveal shows path in the file manager, selected where the system can.
func Reveal(path string) error {
	switch runtime.GOOS {
	case "darwin":
		return run("open", "-R", path)
	case "windows":
		// explorer.exe exits with 1 even when it worked.
		_ = run("explorer", "/select,", path)
		return nil
	default:
		return run("xdg-open", filepath.Dir(path))
	}
}

// OpenFolder opens a folder in the file manager.
func OpenFolder(dir string) error {
	switch runtime.GOOS {
	case "darwin":
		return run("open", dir)
	case "windows":
		_ = run("explorer", dir)
		return nil
	default:
		return run("xdg-open", dir)
	}
}

// DeviceManager opens Windows' Device Manager.
func DeviceManager() error {
	if runtime.GOOS != "windows" {
		return fmt.Errorf("device manager is a windows tool")
	}
	return run("mmc", "devmgmt.msc")
}

// System is the real desktop, for flow.Config.Desktop.
type System struct{}

// Reveal shows a file in its folder.
func (System) Reveal(path string) error { return Reveal(path) }

// OpenFolder opens a folder.
func (System) OpenFolder(dir string) error { return OpenFolder(dir) }

// DeviceManager opens Windows' Device Manager.
func (System) DeviceManager() error { return DeviceManager() }
