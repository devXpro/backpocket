package install

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/devXpro/backpocket/internal/device"
	"github.com/devXpro/backpocket/internal/layout"
)

// MinFreeMB is the space /data needs: the build, the previous build kept for
// a rollback, and an update's download.
const MinFreeMB = 32

// Report is the answer of "backpocket selfcheck".
type Report struct {
	Model      string   `json:"model"`
	Firmware   string   `json:"firmware"`
	Supported  bool     `json:"supported"`
	DataFreeMB int64    `json:"data_free_mb"`
	Tools      Tools    `json:"tools"`
	RCLocal    RCLocal  `json:"rc_local"`
	Installs   Installs `json:"installs"`
	Conflicts  []string `json:"conflicts"` // other add-ons found on the router; the installer warns
	Problems   []string `json:"problems"`  // what keeps Backpocket from installing; empty when fine
}

// Tools reports the commands and interfaces Backpocket uses.
type Tools struct {
	TC   bool `json:"tc"`
	IW   bool `json:"iw"`
	IP   bool `json:"ip"`
	Ubus bool `json:"ubus"`
	IFB  bool `json:"ifb"` // ifb0 or ifb1, for upload limits
}

// RCLocal reports /etc/rc.local.
type RCLocal struct {
	Present    bool   `json:"present"`
	Writable   bool   `json:"writable"`
	Hook       string `json:"hook"`        // installed | absent
	LegacyHook bool   `json:"legacy_hook"` // the old /data/homenet line is there
}

// Installs reports the old and the current install.
type Installs struct {
	Homenet    Install `json:"homenet"`
	Backpocket Install `json:"backpocket"`
}

// Install is one install folder.
type Install struct {
	Present  bool   `json:"present"`
	Version  string `json:"version"`  // "" when unknown (the old homenet has none)
	Running  bool   `json:"running"`  // its daemon runs now
	Disabled bool   `json:"disabled"` // DISABLE or STOP keeps it from starting at boot
	Reason   string `json:"reason,omitempty"`
}

// Conflict codes and what each one looks for.
var conflictDirs = []struct{ code, name string }{
	{"openu60", "zte-agent"}, // open-u60-pro, MU5250-OpenUI and openu60 all run this agent
	{"openu60", "open-u60"},
	{"openu60", "openu60"},
	{"openu60", "open-u60-dashboards"},
	{"openu60", "www.current"},
	{"init_sh", "init.sh"},       // mu5250_tweaking's boot script
	{"dropbear", "bin/dropbear"}, // MU5250-OpenUI's SSH server
}

// SelfCheck looks at the router and changes nothing. It runs from /tmp before
// anything is installed.
func (s System) SelfCheck() Report {
	r := Report{Conflicts: []string{}, Problems: []string{}}
	problem := func(code string) { r.Problems = append(r.Problems, code) }

	info, err := device.Read(s.Runner)
	r.Model, r.Firmware, r.Supported = info.Model, info.Firmware, err == nil && info.Supported()
	switch {
	case err != nil:
		problem("model_unknown")
	case !r.Supported:
		problem("unsupported_model")
	}

	var st syscall.Statfs_t
	if fi, err := os.Stat(s.Data); err != nil || !fi.IsDir() || syscall.Statfs(s.Data, &st) != nil {
		problem("data_missing")
	} else {
		r.DataFreeMB = int64(uint64(st.Bavail) * uint64(st.Bsize) >> 20)
		if r.DataFreeMB < MinFreeMB {
			problem("low_space")
		}
	}

	has := func(tool string) bool {
		_, err := s.LookPath(tool)
		return err == nil
	}
	r.Tools = Tools{TC: has("tc"), IW: has("iw"), IP: has("ip"), Ubus: has("ubus"),
		IFB: exists(filepath.Join(s.SysNet, "ifb0")) || exists(filepath.Join(s.SysNet, "ifb1"))}
	for _, t := range []struct {
		ok   bool
		code string
	}{{r.Tools.TC, "missing_tc"}, {r.Tools.IW, "missing_iw"}, {r.Tools.IP, "missing_ip"}, {r.Tools.Ubus, "missing_ubus"}, {r.Tools.IFB, "missing_ifb"}} {
		if !t.ok {
			problem(t.code)
		}
	}

	r.RCLocal.Hook = HookAbsent
	if rc, err := os.ReadFile(s.RCLocal); err == nil {
		r.RCLocal.Present = true
		r.RCLocal.Hook, r.RCLocal.LegacyHook = HookState(rc), HasLegacyHook(rc)
		path, err := filepath.EvalSymlinks(s.RCLocal)
		r.RCLocal.Writable = err == nil && unix.Access(path, unix.W_OK) == nil && unix.Access(filepath.Dir(path), unix.W_OK) == nil
		if !r.RCLocal.Writable {
			problem("rclocal_readonly")
		}
		if !RCLocalUsual(rc) {
			problem("rclocal_unusual")
		}
	} else {
		problem("rclocal_missing")
	}

	r.Installs.Homenet = s.install(s.OldDir, "homenet", false)
	r.Installs.Backpocket = s.install(s.Dir, layout.Binary, true)

	for _, c := range conflictDirs {
		if exists(filepath.Join(s.Data, c.name)) {
			r.addConflict(c.code)
		}
	}
	if s.dropbear() {
		r.addConflict("dropbear")
	}
	return r
}

func (r *Report) addConflict(code string) {
	for _, c := range r.Conflicts {
		if c == code {
			return
		}
	}
	r.Conflicts = append(r.Conflicts, code)
}

func (s System) install(dir, bin string, ours bool) Install {
	in := Install{Present: exists(dir)}
	if !in.Present {
		return in
	}
	in.Running = s.running(dir, bin)
	if ours {
		in.Version = version(filepath.Join(dir, bin))
	}
	for _, name := range []string{layout.Disable, layout.Stop} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			in.Disabled = true
			in.Reason = strings.TrimSpace(name + " " + firstLine(b))
			break
		}
	}
	return in
}

func firstLine(b []byte) string {
	s, _, _ := strings.Cut(string(b), "\n")
	if len(s) > 200 {
		s = s[:200]
	}
	return strings.TrimSpace(s)
}

// version asks a Backpocket binary for its version; "" when it cannot say.
func version(bin string) string {
	if _, err := os.Stat(bin); err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "version").Output()
	if err != nil {
		return ""
	}
	var v struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(out, &v) != nil {
		return ""
	}
	return v.Version
}

// dropbear reports a dropbear process or anything listening on TCP 2222.
func (s System) dropbear() bool {
	if len(s.pids(func(argv []string) bool { return filepath.Base(argv[0]) == "dropbear" })) > 0 {
		return true
	}
	for _, name := range []string{"tcp", "tcp6"} {
		if listens(filepath.Join(s.Proc, "net", name), 2222) {
			return true
		}
	}
	return false
}

// listens reads /proc/net/tcp{,6}: "sl local_address rem_address st ...",
// the port in hex after the colon, st 0A = LISTEN.
func listens(path string, port int) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 || fields[3] != "0A" {
			continue
		}
		_, hexPort, _ := strings.Cut(fields[1], ":")
		if p, err := strconv.ParseUint(hexPort, 16, 16); err == nil && int(p) == port {
			return true
		}
	}
	return false
}
