package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"github.com/devXpro/backpocket/internal/fakerouter"
	"github.com/devXpro/backpocket/internal/install"
	"github.com/devXpro/backpocket/internal/profiles"
	"github.com/devXpro/backpocket/internal/tunnel"
	"github.com/devXpro/backpocket/internal/update"
)

// The boot script (deploy/start.sh) runs for real, under dash when the system
// has it (the nearest to busybox ash), else sh. Its "ip" is this test binary
// behind a symlink: with BACKPOCKET_FAKE_ROUTER set, it acts on a fake router
// whose state lives in that JSON file.
func TestMain(m *testing.M) {
	if state := os.Getenv("BACKPOCKET_FAKE_ROUTER"); state != "" {
		os.Exit(fakeCommand(state, filepath.Base(os.Args[0]), os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeCommand(statePath, name string, args []string) int {
	r := fakerouter.New()
	if b, err := os.ReadFile(statePath); err == nil {
		if err := json.Unmarshal(b, r); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
	}
	out, err := r.Run(name, args...)
	b, merr := json.Marshal(r)
	if merr != nil || os.WriteFile(statePath, b, 0o600) != nil {
		fmt.Fprintln(os.Stderr, "fake router: cannot save state")
		return 2
	}
	if out != "" {
		fmt.Println(out)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// boot is a router for the launcher: its folder, fake commands on PATH (ip is
// the fake router, sleep only moves a fake clock) and a trace of what ran.
type boot struct {
	t      *testing.T
	dir    string // BACKPOCKET_DIR
	state  string // the fake router's state file
	uptime string // BACKPOCKET_UPTIME: the launcher's clock, in seconds
	trace  string // one line per daemon start and per sleep
	env    []string
}

func newBoot(t *testing.T, stateJSON string) *boot {
	t.Helper()
	dir, bin, tmp := t.TempDir(), t.TempDir(), t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(bin, "ip")); err != nil {
		t.Fatal(err)
	}
	b := &boot{t: t, dir: dir, state: filepath.Join(tmp, "router.json"), uptime: filepath.Join(tmp, "uptime"), trace: filepath.Join(tmp, "trace")}
	files := map[string]string{
		b.uptime:                     "1000.00 1800.00\n",
		filepath.Join(tmp, "booted"): "1\n",
		filepath.Join(bin, "sleep"):  "#!/bin/sh\necho \"sleep:$1\" >>\"$TRACE\"\n" + advance("$1"),
		filepath.Join(dir, "backpocket"): "#!/bin/sh\n" + // one healthy "serve", then the launcher stops
			"echo serve >>\"$TRACE\"\necho \"$*\" >\"$TRACE.args\"\nrm -f \"$BACKPOCKET_DIR/failed-boots\"\ntouch \"$BACKPOCKET_DIR/DISABLE\"\n",
	}
	for path, body := range files {
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if stateJSON != "" {
		if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(stateJSON), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	b.env = []string{"PATH=" + bin + ":/usr/bin:/bin", "BACKPOCKET_DIR=" + dir, "BACKPOCKET_FAKE_ROUTER=" + b.state,
		"BACKPOCKET_UPTIME=" + b.uptime, "BACKPOCKET_BOOT_DONE=" + filepath.Join(tmp, "booted"), "TRACE=" + b.trace}
	return b
}

// advance is shell code that moves the fake clock by secs.
func advance(secs string) string {
	return "u=$(cut -d. -f1 \"$BACKPOCKET_UPTIME\")\necho \"$((u + " + secs + ")).00 0\" >\"$BACKPOCKET_UPTIME\"\n"
}

// build writes a fake build at name in the folder: each start is traced as
// its label, takes secs of the fake clock, runs then (shell; $n is the
// start's number for this build) and exits with code.
func (b *boot) build(name, label string, secs, code int, then string) {
	b.t.Helper()
	count := filepath.Join(filepath.Dir(b.trace), label+".count")
	body := "#!/bin/sh\necho " + label + " >>\"$TRACE\"\n" +
		"n=$(( $(cat \"" + count + "\" 2>/dev/null || echo 0) + 1 ))\necho $n >\"" + count + "\"\n" +
		advance(strconv.Itoa(secs)) + then + "\nexit " + strconv.Itoa(code) + "\n"
	if err := os.WriteFile(filepath.Join(b.dir, name), []byte(body), 0o755); err != nil {
		b.t.Fatal(err)
	}
}

// start runs the launcher once, as rc.local does at boot, and returns what it
// left in its log.
func (b *boot) start() string {
	b.t.Helper()
	shell := "sh"
	if p, err := exec.LookPath("dash"); err == nil {
		shell = p
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, filepath.Join("..", "..", "deploy", "start.sh"))
	cmd.Env = b.env
	if out, err := cmd.CombinedOutput(); err != nil {
		b.t.Fatalf("start.sh: %v\n%s", err, out)
	}
	log, _ := os.ReadFile(filepath.Join(b.dir, "serve.log"))
	return string(log)
}

// run starts the launcher once and checks that it ran serve once.
func (b *boot) run() {
	b.t.Helper()
	b.start()
	if err := os.Remove(filepath.Join(b.dir, "DISABLE")); err != nil {
		b.t.Fatalf("the launcher never ran serve: %v", err)
	}
}

// lines returns the trace and empties it.
func (b *boot) lines() []string {
	b.t.Helper()
	data, err := os.ReadFile(b.trace)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		b.t.Fatal(err)
	}
	_ = os.Remove(b.trace)
	return strings.Fields(string(data))
}

func (b *boot) file(name string) string {
	data, err := os.ReadFile(filepath.Join(b.dir, name))
	if err != nil {
		return "<none>"
	}
	return strings.TrimSpace(string(data))
}

func (b *boot) put(name, content string) {
	b.t.Helper()
	if err := os.WriteFile(filepath.Join(b.dir, name), []byte(content), 0o644); err != nil {
		b.t.Fatal(err)
	}
}

func (b *boot) router() *fakerouter.Router {
	b.t.Helper()
	r := fakerouter.New()
	data, err := os.ReadFile(b.state)
	if errors.Is(err, os.ErrNotExist) {
		return r
	}
	if err != nil || json.Unmarshal(data, r) != nil {
		b.t.Fatalf("router state: %v", err)
	}
	return r
}

func TestBootScriptArmsBothKillSwitchesAndTheDaemonAdoptsThem(t *testing.T) {
	// The new state format, and the old binary's ("enabled": true with a space).
	for _, state := range []string{`{"enabled":true,"profile":""}`, `{"enabled": true}`} {
		b := newBoot(t, state)
		b.run()
		r := b.router()
		want := []string{"ip rule show", "ip rule add iif br-lan unreachable pref 91", "ip -6 rule show", "ip -6 rule add iif br-lan unreachable pref 91"}
		if !r.KillSwitch() || !r.KillSwitch6() || !slices.Equal(r.Calls, want) {
			t.Fatalf("state %s: kill=%v kill6=%v calls=%q", state, r.KillSwitch(), r.KillSwitch6(), r.Calls)
		}
		b.run() // the launcher started again without a reboot
		if r = b.router(); len(r.Rules[91]) != 1 || len(r.Rules6[91]) != 1 || len(r.Calls) != len(want)+2 {
			t.Fatalf("second start: rules %v / %v, calls %q", r.Rules[91], r.Rules6[91], r.Calls)
		}

		// The daemon starts on this router with the tunnel on.
		priv, _ := wgtypes.GeneratePrivateKey()
		peer, _ := wgtypes.GeneratePrivateKey()
		conf := fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.5.5.7/32\nDNS=10.5.5.1\n[Peer]\nPublicKey=%s\nEndpoint=h.example.net:51820\n", priv, peer.PublicKey())
		if err := os.WriteFile(filepath.Join(b.dir, "profile.conf"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
		d := &Daemon{Cfg: tunnel.Default(), ProfilePath: filepath.Join(b.dir, "profile.conf"), StatePath: filepath.Join(b.dir, "state.json"),
			Profiles: &profiles.Store{Dir: filepath.Join(b.dir, "profiles"), MetaPath: filepath.Join(b.dir, "profiles.json"), Now: time.Now},
			Runner:   r, Dev: r, Now: time.Now, Stale: time.Minute, Log: log.New(io.Discard, "", 0),
			Resolve: func(string) (*net.UDPAddr, error) {
				return &net.UDPAddr{IP: net.IPv4(203, 0, 113, 7), Port: 51820}, nil
			}}
		if err := d.Load(); err != nil {
			t.Fatal(err)
		}
		booted := len(r.Calls)
		d.Run(time.Hour, closed())
		for _, c := range r.Calls[booted:] {
			if strings.Contains(c, "rule add iif br-lan unreachable") || strings.Contains(c, "rule del pref 91") {
				t.Errorf("the daemon must adopt the boot rules, ran %q", c)
			}
		}
		if len(r.Rules[91]) != 1 || len(r.Rules6[91]) != 1 || !r.Steering() || d.Status().LastError != "" {
			t.Fatalf("after the daemon's start: %v / %v steering=%v err=%q", r.Rules[91], r.Rules6[91], r.Steering(), d.Status().LastError)
		}
		// Switching off leaves nothing of the tunnel behind.
		if err := d.SetTunnel(false, ""); err != nil {
			t.Fatal(err)
		}
		if len(r.Rules[91]) != 0 || len(r.Rules6[91]) != 0 || len(r.Rules[90]) != 0 {
			t.Errorf("rules left after off: %v / %v", r.Rules, r.Rules6)
		}
		for key := range r.Chains {
			if strings.Contains(key, "HOMENET") {
				t.Errorf("chain left after off: %s", key)
			}
		}
	}
}

func TestBootScriptLeavesTheRouterAloneWhenOff(t *testing.T) {
	for _, state := range []string{`{"enabled":false,"profile":"abcdefgh"}`, `{"enabled": false}`, ""} {
		b := newBoot(t, state)
		b.run()
		if _, err := os.Stat(b.state); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("state %q: start.sh ran ip commands: %q", state, b.router().Calls)
		}
	}
}

func TestLauncherBacksOff(t *testing.T) {
	b := newBoot(t, "")
	// Five failures of 30 s each (never 5 within 2 minutes), one run of 700 s, then the uninstall's STOP.
	b.build("backpocket", "b", 30, 1, "[ $n -eq 6 ] && { "+advance("670")+"exit 0; }\n[ $n -ge 7 ] && { touch \"$BACKPOCKET_DIR/STOP\"; exit 0; }")
	log := b.start()
	want := []string{"b", "sleep:5", "b", "sleep:10", "b", "sleep:20", "b", "sleep:40", "b", "sleep:60", "b", "sleep:5", "b"}
	if got := b.lines(); !slices.Equal(got, want) {
		t.Errorf("starts and waits %q, want %q\n%s", got, want, log)
	}
	if !strings.Contains(log, "STOP found, launcher stops") || b.file("stopped") != "<none>" {
		t.Errorf("log:\n%s", log)
	}
}

func TestLauncherCrashGuardStopsUntilTheNextBoot(t *testing.T) {
	for _, healthyFirst := range []bool{false, true} {
		b := newBoot(t, "")
		then := ""
		if healthyFirst { // the first start got healthy, then it crashed: this boot still counts as failed
			then = "[ $n -eq 1 ] && rm -f \"$BACKPOCKET_DIR/failed-boots\""
		}
		b.build("backpocket", "b", 1, 2, then)
		log := b.start()
		want := []string{"b", "sleep:5", "b", "sleep:10", "b", "sleep:20", "b", "sleep:40", "b"}
		if got := b.lines(); !slices.Equal(got, want) {
			t.Errorf("starts and waits %q, want %q\n%s", got, want, log)
		}
		if s := b.file("stopped"); !strings.HasPrefix(s, "at=") || !strings.HasSuffix(s, " code=2") {
			t.Errorf("stopped = %q", s)
		}
		if b.file("failed-boots") != "1" || !strings.Contains(log, "crash guard") {
			t.Errorf("failed-boots = %q\n%s", b.file("failed-boots"), log)
		}
	}
}

func TestLauncherRollsBackAnUpdateThatNeverStarts(t *testing.T) {
	for _, secs := range []int{1, 100} { // fast failures, and failures too far apart for the crash guard
		b := newBoot(t, "")
		b.put("pending-update", "from=1.0.0 to=1.0.1\n")
		b.put("start.sh", "new launcher\n")
		b.put("start.sh.prev", "old launcher\n")
		b.build("backpocket", "new", secs, 1, "")
		b.build("backpocket.prev", "old", 1, 0, "touch \"$BACKPOCKET_DIR/STOP\"")
		log := b.start()
		want := []string{"new", "sleep:5", "new", "sleep:10", "new", "sleep:20", "new", "sleep:40", "new", "sleep:5", "old"}
		if got := b.lines(); !slices.Equal(got, want) {
			t.Errorf("%d s: starts %q, want %q\n%s", secs, got, want, log)
		}
		if s := b.file("rolled-back"); !strings.HasPrefix(s, "from=1.0.0 to=1.0.1 at=") || !strings.HasSuffix(s, " code=1") {
			t.Errorf("rolled-back = %q", s)
		}
		for name, content := range map[string]string{"pending-update": "<none>", "backpocket.prev": "<none>", "start.sh": "old launcher",
			"start.sh.prev": "<none>", "stopped": "<none>"} {
			if got := b.file(name); got != content {
				t.Errorf("%d s: %s = %q, want %q", secs, name, got, content)
			}
		}
		if !strings.Contains(log, "rolled back to the previous build") {
			t.Errorf("log:\n%s", log)
		}
	}
}

func TestLauncherKeepsAnUpdateThatGotHealthy(t *testing.T) {
	b := newBoot(t, "")
	b.put("pending-update", "from=1.0.0 to=1.0.1\n")
	b.build("backpocket.prev", "old", 1, 0, "")
	// The new build gets healthy (it confirms the update), then crashes: no rollback, the crash guard stops it.
	b.build("backpocket", "new", 1, 1, "[ $n -eq 1 ] && rm -f \"$BACKPOCKET_DIR/pending-update\"")
	b.start()
	if got := b.lines(); slices.Contains(got, "old") || len(got) != 9 {
		t.Errorf("starts %q", got)
	}
	if b.file("rolled-back") != "<none>" || b.file("stopped") == "<none>" || b.file("backpocket.prev") == "<none>" {
		t.Errorf("rolled-back %q, stopped %q", b.file("rolled-back"), b.file("stopped"))
	}
}

func TestLauncherBootGuardLeavesAStockRouter(t *testing.T) {
	b := newBoot(t, `{"enabled":true,"profile":"abcdefgh"}`)
	b.build("backpocket", "b", 1, 1, "") // never healthy
	for boot := 1; boot <= 3; boot++ {
		b.start()
		if got := b.file("failed-boots"); got != strconv.Itoa(boot) {
			t.Fatalf("boot %d: failed-boots = %q", boot, got)
		}
		if got := b.lines(); len(got) != 9 {
			t.Fatalf("boot %d: starts %q", boot, got)
		}
	}
	calls := len(b.router().Calls)
	log := b.start() // the fourth: stock
	if got := b.lines(); len(got) != 0 {
		t.Errorf("the boot guard ran %q", got)
	}
	if s := b.file("DISABLE"); !strings.HasPrefix(s, "failed-boots=3 at=") || !strings.Contains(log, "boot guard") {
		t.Errorf("DISABLE = %q\n%s", s, log)
	}
	if r := b.router(); len(r.Calls) != calls {
		t.Errorf("a disabled boot touched the router: %q", r.Calls[calls:])
	}
	b.start() // and stays stock
	if got := b.lines(); len(got) != 0 {
		t.Errorf("a disabled boot ran %q", got)
	}

	// Install or Repair clears it: the next boot runs Backpocket again.
	rc := filepath.Join(t.TempDir(), "rc.local")
	if err := os.WriteFile(rc, []byte("exit 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := (install.System{Dir: b.dir, RCLocal: rc}).Hook("install"); err != nil {
		t.Fatal(err)
	}
	b.start()
	if got := b.lines(); len(got) != 9 || b.file("failed-boots") != "1" {
		t.Errorf("after hook install: starts %q, failed-boots %q", got, b.file("failed-boots"))
	}
}

func TestLauncherStop(t *testing.T) {
	b := newBoot(t, `{"enabled":true}`)
	b.put("STOP", "uninstall\n")
	b.start()
	if got := b.lines(); len(got) != 0 {
		t.Errorf("STOP at boot ran %q", got)
	}
	if _, err := os.Stat(b.state); !errors.Is(err, os.ErrNotExist) {
		t.Error("STOP at boot touched the router")
	}
	if err := os.Remove(filepath.Join(b.dir, "STOP")); err != nil {
		t.Fatal(err)
	}
	// Uninstall during a run: no restart, no wait.
	b.build("backpocket", "b", 1, 0, "touch \"$BACKPOCKET_DIR/STOP\"")
	log := b.start()
	if got := b.lines(); !slices.Equal(got, []string{"b"}) || !strings.Contains(log, "STOP found, launcher stops") {
		t.Errorf("starts %q\n%s", got, log)
	}
}

func TestLauncherRunsServeWithItsFolder(t *testing.T) {
	b := newBoot(t, "")
	b.run()
	args, err := os.ReadFile(b.trace + ".args")
	if err != nil || strings.TrimSpace(string(args)) != "serve -dir "+b.dir {
		t.Errorf("serve args %q (%v)", args, err)
	}
	if b.file("failed-boots") != "<none>" {
		t.Error("a healthy start must leave no failed boot")
	}
}

// The updater's swap and the launcher's rollback together: a new build that
// never starts leaves the old build and launcher in place again.
func TestUpdateSwapThenLauncherRollback(t *testing.T) {
	b := newBoot(t, "")
	b.build("backpocket", "old", 1, 0, "touch \"$BACKPOCKET_DIR/STOP\"")
	b.put("start.sh", "old launcher\n")
	b.build("downloaded-binary", "new", 1, 1, "")
	b.put("downloaded-launcher", "new launcher\n")
	oldBinary := b.file("backpocket")
	if err := update.Swap(b.dir, filepath.Join(b.dir, "downloaded-binary"), filepath.Join(b.dir, "downloaded-launcher"), "from=1.0.0 to=1.0.1"); err != nil {
		t.Fatal(err)
	}
	if b.file("start.sh") != "new launcher" || b.file("pending-update") != "from=1.0.0 to=1.0.1" {
		t.Fatalf("after the swap: start.sh %q, pending %q", b.file("start.sh"), b.file("pending-update"))
	}
	log := b.start()
	want := []string{"new", "sleep:5", "new", "sleep:10", "new", "sleep:20", "new", "sleep:40", "new", "sleep:5", "old"}
	if got := b.lines(); !slices.Equal(got, want) {
		t.Errorf("starts %q, want %q\n%s", got, want, log)
	}
	for name, content := range map[string]string{"backpocket": oldBinary, "start.sh": "old launcher", "backpocket.prev": "<none>",
		"start.sh.prev": "<none>", "pending-update": "<none>"} {
		if got := b.file(name); got != content {
			t.Errorf("%s = %q, want %q", name, got, content)
		}
	}
	if !strings.HasPrefix(b.file("rolled-back"), "from=1.0.0 to=1.0.1 at=") {
		t.Errorf("rolled-back = %q", b.file("rolled-back"))
	}
}
