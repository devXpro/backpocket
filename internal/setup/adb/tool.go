package adb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/devXpro/backpocket/internal/setup/sysexec"
)

// Tool runs one adb executable.
type Tool struct {
	Path string
	Env  []string // extra environment (the fake adb's address in tests)
}

// exitMarker goes after every shell command: the router's adbd may not pass
// the command's exit status back, so the status comes back as text.
const exitMarker = "; printf '\\n__BP_EXIT=%s\\n' $?"

// ErrLost means adb lost the router in the middle of a command.
var ErrLost = errors.New("the connection to the router over USB was lost")

func (t Tool) run(ctx context.Context, args ...string) (string, string, error) {
	cmd := sysexec.Command(ctx, t.Path, args...)
	cmd.Env = append(os.Environ(), t.Env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// StartServer starts adb's background server, so the first device list is quick.
func (t Tool) StartServer(ctx context.Context) error {
	_, stderr, err := t.run(ctx, "start-server")
	if err != nil {
		return fmt.Errorf("adb start-server: %v: %s", err, strings.TrimSpace(stderr))
	}
	return nil
}

// KillServer stops adb's background server (best effort), so nothing of ours
// stays running after Setup quits.
func (t Tool) KillServer() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, _ = t.run(ctx, "kill-server")
}

// Device is one line of "adb devices -l".
type Device struct {
	Serial string
	State  string // "device", "unauthorized", "no permissions", "offline", ...
	Info   string
}

// Devices lists what adb sees.
func (t Tool) Devices(ctx context.Context) ([]Device, error) {
	out, stderr, err := t.run(ctx, "devices", "-l")
	if err != nil {
		return nil, fmt.Errorf("adb devices: %v: %s", err, strings.TrimSpace(stderr))
	}
	return parseDevices(out), nil
}

func parseDevices(out string) []Device {
	var devs []Device
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r", ""), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "List of devices") || strings.HasPrefix(line, "*") {
			continue
		}
		serial, rest, ok := strings.Cut(line, "\t")
		if !ok {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			serial, rest = fields[0], strings.Join(fields[1:], " ")
		}
		d := Device{Serial: serial}
		switch {
		case strings.HasPrefix(rest, "no permissions"):
			d.State = "no permissions"
		default:
			d.State, d.Info, _ = strings.Cut(rest, " ")
		}
		if d.State != "no permissions" {
			d.Info = strings.TrimSpace(d.Info)
		} else {
			d.Info = rest
		}
		devs = append(devs, d)
	}
	return devs
}

// Push copies a local file to the router.
func (t Tool) Push(ctx context.Context, serial, local, remote string) error {
	_, stderr, err := t.run(ctx, "-s", serial, "push", local, remote)
	if err != nil {
		return fmt.Errorf("adb push %s: %v: %s", remote, err, strings.TrimSpace(stderr))
	}
	return nil
}

// ShellResult is a finished shell command on the router.
type ShellResult struct {
	Out  string // stdout and stderr as the router printed them, LF line ends
	Code int    // the command's exit status
}

// Shell runs one command line on the router. cmd must be built with Quote
// for every argument that isn't a fixed word.
func (t Tool) Shell(ctx context.Context, serial, cmd string) (ShellResult, error) {
	out, stderr, err := t.run(ctx, "-s", serial, "shell", cmd+exitMarker)
	res, ok := parseShell(out)
	if !ok {
		if err != nil {
			return res, fmt.Errorf("%w (%v: %s)", ErrLost, err, strings.TrimSpace(stderr))
		}
		return res, ErrLost
	}
	return res, nil
}

func parseShell(out string) (ShellResult, bool) {
	out = strings.ReplaceAll(out, "\r\n", "\n")
	i := strings.LastIndex(out, "\n__BP_EXIT=")
	if i < 0 {
		return ShellResult{Out: out}, false
	}
	code, err := strconv.Atoi(strings.TrimSpace(out[i+len("\n__BP_EXIT="):]))
	if err != nil {
		return ShellResult{Out: out}, false
	}
	return ShellResult{Out: strings.TrimSuffix(out[:i], "\n"), Code: code}, true
}

// Quote quotes s for the router's shell.
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
