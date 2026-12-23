// Package install keeps Backpocket's footprint on the router: the rc.local
// hook, the read-only selfcheck, the move from the old /data/homenet install,
// and the uninstall. The installer runs these through the router commands in
// docs/router-cli.md.
//
// Iron rules (the router must never be bricked): writes go only to
// /data/backpocket, the old /data/homenet, and one line of /etc/rc.local.
// Nothing here touches a stock daemon, a partition or the USB nodes, and
// nothing reboots the router.
package install

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/devXpro/backpocket/internal/layout"
)

// Runner runs a command and returns its combined output.
type Runner interface {
	Run(name string, args ...string) (string, error)
}

// System is the router as these commands see it. Real returns the router's
// own paths; tests point every path into a temporary folder.
type System struct {
	Dir     string // /data/backpocket
	OldDir  string // /data/homenet
	Data    string // /data
	RCLocal string // /etc/rc.local
	Proc    string // /proc
	SysNet  string // /sys/class/net

	Runner   Runner                            // ubus, ip, iptables, tc, uci, conntrack
	LookPath func(file string) (string, error) // tools for the selfcheck
	Signal   func(pid int, sig syscall.Signal) error
	Alive    func(pid int) bool
	Sleep    func(time.Duration)
	Log      *log.Logger
}

// Real returns the router's paths and the real process calls.
func Real(r Runner, logger *log.Logger) System {
	s := System{
		Dir: layout.Dir, OldDir: layout.OldDir, Data: "/data", RCLocal: "/etc/rc.local", Proc: "/proc",
		SysNet: "/sys/class/net", Runner: r, Log: logger, Sleep: time.Sleep, LookPath: lookPath,
		Signal: func(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) },
	}
	s.Alive = func(pid int) bool { return alive(s.Proc, pid) }
	return s
}

// lookPath finds a tool also in the system folders an adb shell may lack in
// its PATH.
func lookPath(file string) (string, error) {
	if p, err := exec.LookPath(file); err == nil {
		return p, nil
	}
	for _, dir := range []string{"/sbin", "/usr/sbin", "/bin", "/usr/bin"} {
		p := filepath.Join(dir, file)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", exec.ErrNotFound
}

// alive reports whether pid runs and is not a zombie.
func alive(proc string, pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	b, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(pid), "stat"))
	if err != nil {
		return true
	}
	// "pid (comm) S ...": the state follows the last ')'.
	if i := bytes.LastIndexByte(b, ')'); i >= 0 && len(b) > i+2 && b[i+2] == 'Z' {
		return false
	}
	return true
}

// Error is a failure with a stable code for the installer.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func fail(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func (s System) logf(format string, args ...any) {
	if s.Log != nil {
		s.Log.Printf(format, args...)
	}
}

// argv reads a process's command line; nil when it is gone or unreadable.
func (s System) argv(pid int) []string {
	b, err := os.ReadFile(filepath.Join(s.Proc, strconv.Itoa(pid), "cmdline"))
	if err != nil || len(b) == 0 {
		return nil
	}
	return strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
}

// pids lists every process whose command line matches.
func (s System) pids(match func(argv []string) bool) []int {
	entries, err := os.ReadDir(s.Proc)
	if err != nil {
		return nil
	}
	var out []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 || pid == os.Getpid() {
			continue
		}
		if argv := s.argv(pid); argv != nil && match(argv) {
			out = append(out, pid)
		}
	}
	return out
}

// isDaemon matches "<bin> serve ...".
func isDaemon(bin string) func([]string) bool {
	return func(argv []string) bool { return len(argv) >= 2 && argv[0] == bin && argv[1] == "serve" }
}

// isLauncher matches a shell running script, or script itself.
func isLauncher(script string) func([]string) bool {
	return func(argv []string) bool {
		if argv[0] == script {
			return true
		}
		switch filepath.Base(argv[0]) {
		case "sh", "ash", "dash", "bash", "busybox":
			return len(argv) >= 2 && argv[1] == script
		}
		return false
	}
}

// daemons returns the daemons of the install in dir: the one in its pid file
// (checked by its command line) and any other found in /proc.
func (s System) daemons(dir, bin string) []int {
	match := isDaemon(filepath.Join(dir, bin))
	pids := s.pids(match)
	if b, err := os.ReadFile(filepath.Join(dir, layout.PIDFile)); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 1 && pid != os.Getpid() && !slices.Contains(pids, pid) {
			if argv := s.argv(pid); argv != nil && match(argv) {
				pids = append(pids, pid)
			}
		}
	}
	return pids
}

// running reports whether a daemon of the install in dir runs.
func (s System) running(dir, bin string) bool {
	for _, pid := range s.daemons(dir, bin) {
		if s.Alive(pid) {
			return true
		}
	}
	return false
}

// stopInstall stops the launcher and the daemon of the install in dir. The
// caller has already written the file that keeps the launcher from starting
// the daemon again (STOP or the old DISABLE). The launcher goes first, so it
// cannot restart the daemon; the daemon gets SIGTERM, a graceful stop, and
// SIGKILL only if it is still there after 30 s (with STOP the daemon first
// undoes its changes, which waits for its loops).
func (s System) stopInstall(dir, bin string) error {
	for _, pid := range s.pids(isLauncher(filepath.Join(dir, layout.Launcher))) {
		s.logf("stopping launcher %d (%s)", pid, dir)
		_ = s.Signal(pid, syscall.SIGTERM)
	}
	pids := s.daemons(dir, bin)
	for _, pid := range pids {
		s.logf("stopping daemon %d (%s)", pid, dir)
		_ = s.Signal(pid, syscall.SIGTERM)
	}
	// A pid counts only while it is still our daemon: after 30 s it may belong to another process.
	match := isDaemon(filepath.Join(dir, bin))
	ours := func(pid int) bool {
		if !s.Alive(pid) {
			return false
		}
		argv := s.argv(pid)
		return argv != nil && match(argv)
	}
	if s.waitGone(pids, ours, 30*time.Second) {
		return nil
	}
	for _, pid := range pids {
		if ours(pid) {
			s.logf("daemon %d ignored SIGTERM, killing it", pid)
			_ = s.Signal(pid, syscall.SIGKILL)
		}
	}
	if s.waitGone(pids, ours, 5*time.Second) {
		return nil
	}
	return fail("stop_failed", "the daemon in %s does not stop", dir)
}

// waitGone waits until none of pids is running as ours says, at most limit.
func (s System) waitGone(pids []int, ours func(int) bool, limit time.Duration) bool {
	const step = 100 * time.Millisecond
	for waited := time.Duration(0); ; waited += step {
		if !slices.ContainsFunc(pids, ours) {
			return true
		}
		if waited >= limit {
			return false
		}
		s.Sleep(step)
	}
}
