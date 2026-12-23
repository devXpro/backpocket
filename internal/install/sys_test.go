package install

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devXpro/backpocket/internal/fakerouter"
	"github.com/devXpro/backpocket/internal/layout"
)

// fakeSys is a router for the install commands: folders in a temp dir, a
// fake /proc with fake processes, and the fake router for the commands.
type fakeSys struct {
	t       *testing.T
	s       System
	r       *fakerouter.Router
	procs   map[int]*fakeProc
	signals []string // "TERM 101" in order
	logs    *bytes.Buffer
}

type fakeProc struct {
	argv     []string
	alive    bool
	stubborn bool   // ignores SIGTERM
	onTerm   func() // what the process does on its way out
}

const commonConfig = `{"values":{"model_name":"MU5250","wa_inner_version":"BD_STDPLMU5250V1.0.0B02"}}`

// ubusRouter is the fake router plus the stock "uci get" reply.
type ubusRouter struct {
	*fakerouter.Router
	model string
}

func (u ubusRouter) Run(name string, args ...string) (string, error) {
	if name == "ubus" && len(args) == 4 && args[2] == "get" {
		if u.model == "" {
			return "", fmt.Errorf("ubus: not found")
		}
		return strings.Replace(commonConfig, "MU5250", u.model, 1), nil
	}
	return u.Router.Run(name, args...)
}

func newFakeSys(t *testing.T) *fakeSys {
	t.Helper()
	f := &fakeSys{t: t, s: fsRoot(t), r: fakerouter.New(), procs: map[int]*fakeProc{}, logs: &bytes.Buffer{}}
	f.s.Runner = ubusRouter{Router: f.r, model: "MU5250"}
	f.s.Log = log.New(f.logs, "", 0)
	f.s.Sleep = func(time.Duration) {}
	f.s.LookPath = func(file string) (string, error) { return "/usr/sbin/" + file, nil }
	f.s.Signal = func(pid int, sig syscall.Signal) error {
		name := map[syscall.Signal]string{syscall.SIGTERM: "TERM", syscall.SIGKILL: "KILL"}[sig]
		f.signals = append(f.signals, name+" "+strconv.Itoa(pid))
		p := f.procs[pid]
		if p == nil || !p.alive {
			return syscall.ESRCH
		}
		if sig == syscall.SIGKILL || sig == syscall.SIGTERM && !p.stubborn {
			if p.onTerm != nil && sig == syscall.SIGTERM {
				p.onTerm()
			}
			p.alive = false
			_ = os.RemoveAll(filepath.Join(f.s.Proc, strconv.Itoa(pid)))
		}
		return nil
	}
	f.s.Alive = func(pid int) bool { return f.procs[pid] != nil && f.procs[pid].alive }
	return f
}

// spawn adds a running process with this command line.
func (f *fakeSys) spawn(pid int, argv ...string) *fakeProc {
	f.t.Helper()
	p := &fakeProc{argv: argv, alive: true}
	f.procs[pid] = p
	write(f.t, filepath.Join(f.s.Proc, strconv.Itoa(pid), "cmdline"), strings.Join(argv, "\x00")+"\x00", 0o644)
	return p
}

// Review finding 11: after 30 s the pid may belong to another process; it is
// killed only while its command line is still our daemon's.
func TestStopNeverKillsAReusedPid(t *testing.T) {
	f := newFakeSys(t)
	write(t, filepath.Join(f.s.Dir, layout.Binary), "binary", 0o755)
	daemon := f.spawn(6000, filepath.Join(f.s.Dir, layout.Binary), "serve", "-dir", f.s.Dir)
	daemon.stubborn = true
	f.s.Sleep = func(time.Duration) { // while we wait, the daemon dies and its pid goes to something else
		write(f.t, filepath.Join(f.s.Proc, "6000", "cmdline"), "/usr/sbin/dnsmasq\x00", 0o644)
	}
	if err := f.s.stopInstall(f.s.Dir, layout.Binary); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !slices.Equal(f.signals, []string{"TERM 6000"}) {
		t.Errorf("signals %q: the reused pid must not be killed", f.signals)
	}
}
