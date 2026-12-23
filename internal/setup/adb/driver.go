package adb

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/devXpro/backpocket/internal/setup/sysexec"
)

// ErrDriverDeclined means Windows' administrator prompt was declined or the
// driver store refused the package.
var ErrDriverDeclined = errors.New("the driver wasn't added")

// DriverINF is the driver's setup file inside the folder Fetcher.Get returns
// for USBDriver.
func DriverINF(dir string) string { return filepath.Join(dir, "android_winusb.inf") }

// InstallDriver adds Google's USB driver to Windows' driver store with
// pnputil, behind the administrator prompt. It binds by itself only to
// devices the driver lists; for the router the user then picks "Android ADB
// Interface" once in Device Manager.
func InstallDriver(ctx context.Context, inf string) error {
	if runtime.GOOS != "windows" {
		return fmt.Errorf("the USB driver is only for Windows")
	}
	ps := "Start-Process -FilePath pnputil.exe -Verb RunAs -Wait -WindowStyle Hidden " +
		"-ArgumentList '/add-driver','\"" + strings.ReplaceAll(inf, "'", "''") + "\"','/install'"
	cmd := sysexec.Command(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden",
		"-Command", ps)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %v: %s", ErrDriverDeclined, err, strings.TrimSpace(string(out)))
	}
	return nil
}
