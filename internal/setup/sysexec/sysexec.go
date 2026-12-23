// Package sysexec starts helper programs without flashing a console window
// on Windows (Setup itself is a GUI program there).
package sysexec

import (
	"context"
	"os/exec"
)

// Command is exec.CommandContext with the window hidden on Windows.
func Command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	hide(cmd)
	return cmd
}
