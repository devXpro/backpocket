//go:build windows

package adb

import (
	"os/exec"
	"syscall"
)

// createNoWindow is CREATE_NO_WINDOW: adb.exe is a console program, and
// Setup has no console, so without it every adb call would flash a window.
const createNoWindow = 0x08000000

func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}
