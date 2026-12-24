package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"github.com/devXpro/backpocket/internal/fakerouter"
	"github.com/devXpro/backpocket/internal/firewall"
	"github.com/devXpro/backpocket/internal/install"
	"github.com/devXpro/backpocket/internal/profiles"
	"github.com/devXpro/backpocket/internal/tunnel"
	"github.com/devXpro/backpocket/internal/update"
)

// The boot script (deploy/start.sh) runs for real, under dash when the system
// has it (the nearest to busybox ash), else sh. Its "ip", "iptables" and
// "ip6tables" are this test binary behind symlinks: with BACKPOCKET_FAKE_ROUTER
// set, it acts on a fake router whose state lives in that JSON file. So does
// "backpocket-down", which a fake build runs for "backpocket down". Its
// "flock" is this binary too: "flock -n FD" as busybox has it.
func TestMain(m *testing.M) {
	if state := os.Getenv("BACKPOCKET_FAKE_ROUTER"); state != "" {
		if filepath.Base(os.Args[0]) == "flock" {
			os.Exit(fakeFlock(os.Args[1:]))
		}
		os.Exit(fakeCommand(state, filepath.Base(os.Args[0]), os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fakeFlock takes an exclusive lock on the open file behind FD without
// waiting, as "flock -n FD" does: it lasts while the launcher (or a child of
// it) keeps that file open. Exit 1 when someone else holds it.
func fakeFlock(args []string) int {
	if len(args) != 2 || args[0] != "-n" {
		fmt.Fprintln(os.Stderr, "fake flock: want -n FD")
		return 2
	}
	fd, err := strconv.Atoi(args[1])
	if err != nil {
		return 2
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return 1
	}
	return 0
}

func fakeCommand(statePath, name string, args []string) int {
	r := fakerouter.New()
	if b, err := os.ReadFile(statePath); err == nil {
		if err := json.Unmarshal(b, r); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
	}
	var (
		out string
		err error
	)
	if name == "backpocket-down" { // the fake build's "backpocket down"
		tunnel.Down(r, tunnel.Default())
	} else {
		out, err = r.Run(name, args...)
	}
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
	bin    string // the fake commands on PATH
	booted string // BACKPOCKET_BOOT_DONE: the firmware's boot marker, "1"
	state  string // the fake router's state file
	uptime string // BACKPOCKET_UPTIME: the launcher's clock, in seconds
	trace  string // one line per daemon start and per sleep
	marks  string // BACKPOCKET_MARKS, the folder of the daemon's markers (applied, healthy): new at every boot
	env    []string
}

// fakeDown is the first line of every fake build: "backpocket down" takes
// the tunnel down on the fake router.
const fakeDown = "[ \"$1\" = down ] && exec backpocket-down\n"

func newBoot(t *testing.T, stateJSON string) *boot {
	t.Helper()
	dir, bin, tmp := t.TempDir(), t.TempDir(), t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ip", "iptables", "ip6tables", "backpocket-down", "flock"} {
		if err := os.Symlink(exe, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	b := &boot{t: t, dir: dir, bin: bin, state: filepath.Join(tmp, "router.json"), uptime: filepath.Join(tmp, "uptime"),
		trace: filepath.Join(tmp, "trace"), marks: filepath.Join(tmp, "marks"), booted: filepath.Join(tmp, "booted")}
	files := map[string]string{
		b.uptime:                    "1000.00 1800.00\n",
		b.booted:                    "1\n",
		filepath.Join(bin, "sleep"): "#!/bin/sh\necho \"sleep:$1\" >>\"$TRACE\"\n" + advance("$1"),
		filepath.Join(dir, "backpocket"): "#!/bin/sh\n" + fakeDown + // one healthy "serve", then the launcher stops
			"touch \"$BACKPOCKET_MARKS/applied\" \"$BACKPOCKET_MARKS/healthy\"\n" +
			"echo serve >>\"$TRACE\"\necho \"$*\" >\"$TRACE.args\"\nrm -f \"$BACKPOCKET_DIR/failed-boots\" \"$BACKPOCKET_DIR/boot-failed\" \"$BACKPOCKET_DIR/slow-start\"\ntouch \"$BACKPOCKET_DIR/DISABLE\"\n",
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
		"BACKPOCKET_UPTIME=" + b.uptime, "BACKPOCKET_BOOT_DONE=" + b.booted, "TRACE=" + b.trace,
		"BACKPOCKET_MARKS=" + b.marks}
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
	body := "#!/bin/sh\n" + fakeDown + "echo " + label + " >>\"$TRACE\"\n" +
		"n=$(( $(cat \"" + count + "\" 2>/dev/null || echo 0) + 1 ))\necho $n >\"" + count + "\"\n" +
		advance(strconv.Itoa(secs)) + then + "\nexit " + strconv.Itoa(code) + "\n"
	if err := os.WriteFile(filepath.Join(b.dir, name), []byte(body), 0o755); err != nil {
		b.t.Fatal(err)
	}
}

// start is a boot: /tmp's markers are gone (their folder is there, as the
// daemon makes it), and the launcher runs once, as rc.local starts it, until
// it ends or a fake build cuts the power (kills it). It returns what the
// launcher left in its log.
func (b *boot) start() string {
	b.t.Helper()
	if err := os.RemoveAll(b.marks); err != nil {
		b.t.Fatal(err)
	}
	if err := os.Mkdir(b.marks, 0o700); err != nil {
		b.t.Fatal(err)
	}
	return b.launch()
}

// launch runs the launcher once more in the same boot: the markers stay. A
// fake build can start another launcher itself: "$TEST_SHELL" "$LAUNCHER".
func (b *boot) launch() string {
	b.t.Helper()
	shell := "sh"
	if p, err := exec.LookPath("dash"); err == nil {
		shell = p
	}
	launcher, err := filepath.Abs(filepath.Join("..", "..", "deploy", "start.sh"))
	if err != nil {
		b.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, launcher)
	cmd.Env = append(slices.Clone(b.env), "TEST_SHELL="+shell, "LAUNCHER="+launcher)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	cut := errors.As(err, &exit) && exit.String() == "signal: killed" && ctx.Err() == nil
	if err != nil && !cut {
		b.t.Fatalf("start.sh: %v\n%s", err, out)
	}
	log, _ := os.ReadFile(filepath.Join(b.dir, "serve.log"))
	return string(log)
}

// powerCut is shell code for a fake build: the power goes, the launcher dies
// on the spot.
const powerCut = "kill -9 $PPID; exit 1"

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

// setRouter makes r the fake router's state, its calls forgotten.
func (b *boot) setRouter(r *fakerouter.Router) {
	b.t.Helper()
	r.Calls = nil
	data, err := json.Marshal(r)
	if err != nil {
		b.t.Fatal(err)
	}
	if err := os.WriteFile(b.state, data, 0o600); err != nil {
		b.t.Fatal(err)
	}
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
			if strings.Contains(c, "rule add iif br-lan unreachable") || strings.Contains(c, "rule del iif br-lan unreachable") {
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
	// Five failures of 30 s each (never 5 within 2 minutes, and healthy once, so no give-up), one run of 700 s,
	// then the uninstall's STOP.
	b.build("backpocket", "b", 30, 1, "touch \"$BACKPOCKET_MARKS/healthy\"\n[ $n -eq 6 ] && { "+advance("670")+"exit 0; }\n[ $n -ge 7 ] && { touch \"$BACKPOCKET_DIR/STOP\"; exit 0; }")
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
		if healthyFirst { // the first start got healthy, then it crashed: the boot does not count as failed
			then = "[ $n -eq 1 ] && { touch \"$BACKPOCKET_MARKS/healthy\"; rm -f \"$BACKPOCKET_DIR/failed-boots\"; }"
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
		// The failed boot is left for the next boot to count ("" is the empty boot-failed).
		if want := map[bool]string{false: "", true: "<none>"}[healthyFirst]; b.file("boot-failed") != want || !strings.Contains(log, "crash guard") {
			t.Errorf("boot-failed = %q\n%s", b.file("boot-failed"), log)
		}
	}
}

func TestLauncherRollsBackAnUpdateThatNeverStarts(t *testing.T) {
	for _, secs := range []int{1, 100} { // fast failures, and failures too far apart for the crash guard
		b := newBoot(t, "")
		b.put("pending-update", "from=1.0.0 to=1.0.1\n")
		b.put("start.sh", "the launcher\n")
		b.build("backpocket", "new", secs, 1, "")
		b.build("backpocket.prev", "old", 1, 0, "touch \"$BACKPOCKET_DIR/STOP\"")
		log := b.start()
		want := []string{"new", "sleep:5", "new", "sleep:5", "new", "sleep:5", "new", "sleep:5", "new", "sleep:5", "old"}
		if got := b.lines(); !slices.Equal(got, want) {
			t.Errorf("%d s: starts %q, want %q\n%s", secs, got, want, log)
		}
		if s := b.file("rolled-back"); !strings.HasPrefix(s, "from=1.0.0 to=1.0.1 at=") || !strings.HasSuffix(s, " code=1") {
			t.Errorf("rolled-back = %q", s)
		}
		for name, content := range map[string]string{"pending-update": "<none>", "pending-fails": "<none>", "backpocket.prev": "<none>",
			"start.sh": "the launcher", "stopped": "<none>"} {
			if got := b.file(name); got != content {
				t.Errorf("%d s: %s = %q, want %q", secs, name, got, content)
			}
		}
		if !strings.Contains(log, "rolled back to the previous build") {
			t.Errorf("log:\n%s", log)
		}
	}
}

// From the live test: a broken update took 3.5 minutes to roll back, with
// the page down, because the launcher backed off between its tries. While an
// update is pending it now restarts after a fixed 5 s.
func TestLauncherRollsBackABrokenUpdateInHalfAMinute(t *testing.T) {
	b := newBoot(t, "")
	b.put("pending-update", "from=1.0.0 to=1.0.1\n")
	b.build("backpocket", "new", 0, 1, "") // exits at once
	b.build("backpocket.prev", "old", 0, 0, "touch \"$BACKPOCKET_DIR/STOP\"")
	log := b.start()
	want := []string{"new", "sleep:5", "new", "sleep:5", "new", "sleep:5", "new", "sleep:5", "new", "sleep:5", "old"}
	if got := b.lines(); !slices.Equal(got, want) {
		t.Errorf("starts %q, want %q\n%s", got, want, log)
	}
	// The fake clock: the boot starts at 1000 s and the builds take none of it.
	took := -1
	for _, l := range strings.Split(log, "\n") {
		if _, rest, ok := strings.Cut(l, "uptime="); ok && strings.Contains(l, "rolled back to the previous build") {
			s, _, _ := strings.Cut(rest, ".")
			if n, err := strconv.Atoi(s); err == nil {
				took = n - 1000
			}
		}
	}
	t.Logf("rolled back %d s (fake time) after the first start", took)
	if took < 0 || took > 40 {
		t.Errorf("rolled back %d s after the first start, want 40 s at most\n%s", took, log)
	}
}

func TestLauncherKeepsAnUpdateThatWasConfirmed(t *testing.T) {
	b := newBoot(t, "")
	b.put("pending-update", "from=1.0.0 to=1.0.1\n")
	b.build("backpocket.prev", "old", 1, 0, "")
	// The new build runs healthy until its update is confirmed (pending-update goes), then crashes: no rollback,
	// the crash guard stops it.
	b.build("backpocket", "new", 1, 1, "[ $n -eq 1 ] && { touch \"$BACKPOCKET_MARKS/healthy\"; rm -f \"$BACKPOCKET_DIR/pending-update\"; }")
	b.start()
	if got := b.lines(); slices.Contains(got, "old") || len(got) != 9 {
		t.Errorf("starts %q", got)
	}
	if b.file("rolled-back") != "<none>" || b.file("stopped") == "<none>" || b.file("backpocket.prev") == "<none>" {
		t.Errorf("rolled-back %q, stopped %q", b.file("rolled-back"), b.file("stopped"))
	}
}

// Healthy is not confirmed: a build that gets healthy and keeps crashing
// before its 5 minutes is still rolled back.
func TestLauncherRollsBackAnUpdateHealthyButNotConfirmed(t *testing.T) {
	b := newBoot(t, "")
	b.put("pending-update", "from=1.0.0 to=1.0.1\n")
	b.build("backpocket.prev", "old", 1, 0, "touch \"$BACKPOCKET_DIR/STOP\"")
	b.build("backpocket", "new", 1, 1, "touch \"$BACKPOCKET_MARKS/healthy\"")
	log := b.start()
	if got := b.lines(); len(got) != 11 || got[len(got)-1] != "old" {
		t.Errorf("starts %q\n%s", got, log)
	}
	if !strings.HasPrefix(b.file("rolled-back"), "from=1.0.0 to=1.0.1 at=") {
		t.Errorf("rolled-back = %q", b.file("rolled-back"))
	}
}

// Review finding 2: the count of a pending update's failed starts lives in a
// file, so reboots in between do not start it again from zero.
func TestLauncherPendingUpdateCountSurvivesReboots(t *testing.T) {
	b := newBoot(t, "")
	b.put("pending-update", "from=1.0.0 to=1.0.1\n")
	b.build("backpocket.prev", "old", 1, 0, "touch \"$BACKPOCKET_DIR/STOP\"")
	// Every third start the power goes: two failed starts per boot reach the launcher.
	b.build("backpocket", "new", 100, 1, "[ $((n % 3)) -eq 0 ] && { "+powerCut+"; }")
	for boot, tries := range []string{"2", "4"} {
		b.start()
		if b.file("pending-fails") != tries || b.file("rolled-back") != "<none>" {
			t.Fatalf("boot %d: pending-fails %q, rolled-back %q", boot+1, b.file("pending-fails"), b.file("rolled-back"))
		}
	}
	log := b.start() // the fifth failed start rolls back
	if got := b.lines(); got[len(got)-1] != "old" || !strings.Contains(log, "rolled back to the previous build") {
		t.Errorf("third boot: starts %q\n%s", got, log)
	}
	for name, want := range map[string]string{"pending-update": "<none>", "pending-fails": "<none>", "backpocket.prev": "<none>", "DISABLE": "<none>"} {
		if got := b.file(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

// Review finding 2: the boot guard rolls a pending update back instead of
// switching Backpocket off; DISABLE only when nothing is left to roll back to.
func TestBootGuardRollsBackAPendingUpdate(t *testing.T) {
	b := newBoot(t, `{"enabled":true}`)
	b.put("failed-boots", "3\n")
	b.put("pending-update", "from=1.0.0 to=1.0.1\n")
	b.put("pending-fails", "2\n")
	b.build("backpocket", "new", 1, 1, "")
	b.build("backpocket.prev", "old", 1, 0, "touch \"$BACKPOCKET_MARKS/applied\"; touch \"$BACKPOCKET_DIR/STOP\"")
	log := b.start()
	if got := b.lines(); !slices.Equal(got, []string{"old"}) {
		t.Errorf("starts %q\n%s", got, log)
	}
	if s := b.file("rolled-back"); !strings.HasPrefix(s, "from=1.0.0 to=1.0.1 at=") || !strings.HasSuffix(s, " boots=3") {
		t.Errorf("rolled-back = %q", s)
	}
	for name, want := range map[string]string{"DISABLE": "<none>", "failed-boots": "<none>", "pending-update": "<none>", "pending-fails": "<none>"} {
		if got := b.file(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if r := b.router(); !r.KillSwitch() || !r.KillSwitch6() {
		t.Error("after the rollback the boot goes on as usual: the kill switch is armed early")
	}

	// Nothing to roll back to: the router runs as stock.
	b2 := newBoot(t, `{"enabled":true}`)
	b2.put("failed-boots", "3\n")
	b2.put("pending-update", "from=1.0.0 to=1.0.1\n")
	b2.build("backpocket", "new", 1, 1, "")
	b2.start()
	if got := b2.lines(); len(got) != 0 || !strings.HasPrefix(b2.file("DISABLE"), "failed-boots=3 at=") {
		t.Errorf("no .prev: starts %q, DISABLE %q", got, b2.file("DISABLE"))
	}
}

// Review finding 6: a boot counts as failed only when the daemon ran and
// exited with an error without getting healthy. Power cuts never count.
func TestLauncherCountsOnlyBootsInWhichTheDaemonFailed(t *testing.T) {
	b := newBoot(t, "")
	b.build("backpocket", "b", 1, 0, powerCut)
	for range 4 {
		b.start()
	}
	if b.file("failed-boots") != "<none>" || b.file("DISABLE") != "<none>" {
		t.Fatalf("power cuts counted: failed-boots %q, DISABLE %q", b.file("failed-boots"), b.file("DISABLE"))
	}
	if got := b.lines(); len(got) != 4 {
		t.Errorf("starts %q", got)
	}
	// One failed exit, then the power goes: that boot counts, once, at the next boot.
	b.put("failed-boots", "1\n")
	b.build("backpocket", "b2", 1, 1, "[ $n -ge 2 ] && { "+powerCut+"; }")
	b.start()
	if b.file("failed-boots") != "1" || b.file("boot-failed") != "" {
		t.Errorf("failed-boots %q, boot-failed %q", b.file("failed-boots"), b.file("boot-failed"))
	}
	// The next boots: the power goes before the daemon runs, twice. The failed boot counts in the first, and
	// nothing more in the second.
	b.lines()
	if err := os.WriteFile(b.booted, []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.bin, "sleep"), []byte("#!/bin/sh\n"+powerCut+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		b.start()
	}
	if got := b.lines(); len(got) != 0 || b.file("failed-boots") != "2" || b.file("boot-failed") != "<none>" {
		t.Errorf("power cuts before the daemon: starts %q, failed-boots %q, boot-failed %q", got, b.file("failed-boots"), b.file("boot-failed"))
	}
}

// Review 2, finding 2: a start that hangs until the owner restarts the router
// counts at the next boot through the daemon's slow-start note, as a failed
// boot and as a failed start of a pending update; the launcher removes the
// note of a start it saw end, which it counts itself.
func TestLauncherCountsAStartThatHungUntilAReboot(t *testing.T) {
	note := "echo \"version=1.0.1 at=1798106400\" >\"$BACKPOCKET_DIR/slow-start\"\n"
	b := newBoot(t, "")
	b.build("backpocket", "b", 90, 0, note+powerCut) // 90 s without getting healthy, then the power goes
	for boot := 1; boot <= 3; boot++ {
		log := b.start()
		want := map[int]string{1: "<none>", 2: "1", 3: "2"}[boot]
		if b.file("failed-boots") != want || b.file("slow-start") == "<none>" {
			t.Fatalf("boot %d: failed-boots %q, want %q; slow-start %q\n%s", boot, b.file("failed-boots"), want, b.file("slow-start"), log)
		}
		if boot > 1 && !strings.Contains(log, "a start hung until the reboot (version=1.0.1 at=1798106400)") {
			t.Errorf("boot %d: the log must say why:\n%s", boot, log)
		}
	}
	log := b.start() // the third failed boot is counted: the boot guard
	if got := b.lines(); len(got) != 3 || !strings.HasPrefix(b.file("DISABLE"), "failed-boots=3 at=") {
		t.Errorf("starts %q, DISABLE %q\n%s", got, b.file("DISABLE"), log)
	}

	// A pending update whose fifth start hangs is rolled back at the next boot.
	b = newBoot(t, "")
	b.put("pending-update", "from=1.0.0 to=1.0.1\n")
	b.put("pending-fails", "4\n")
	b.build("backpocket", "new", 90, 0, note+powerCut)
	b.build("backpocket.prev", "old", 1, 0, "touch \"$BACKPOCKET_DIR/STOP\"")
	b.start()
	log = b.start()
	if got := b.lines(); !slices.Equal(got, []string{"new", "old"}) {
		t.Errorf("starts %q\n%s", got, log)
	}
	if s := b.file("rolled-back"); !strings.HasPrefix(s, "from=1.0.0 to=1.0.1 at=") || !strings.HasSuffix(s, " tries=5") {
		t.Errorf("rolled-back = %q", s)
	}
	for name, want := range map[string]string{"pending-update": "<none>", "pending-fails": "<none>", "failed-boots": "<none>",
		"slow-start": "<none>", "DISABLE": "<none>"} {
		if got := b.file(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}

	// The note of a start the launcher saw end goes at once: the launcher counts that start itself. The second
	// start looks for it, then the power goes.
	b = newBoot(t, "")
	b.build("backpocket", "b", 90, 1, "[ $n -ge 2 ] && { [ -e \"$BACKPOCKET_DIR/slow-start\" ] && echo stale-note >>\"$TRACE\"; "+powerCut+"; }\n"+note)
	b.start()
	if got := b.lines(); !slices.Equal(got, []string{"b", "sleep:5", "b"}) || b.file("boot-failed") != "" {
		t.Errorf("starts %q, boot-failed %q", got, b.file("boot-failed"))
	}
	b.build("backpocket", "b2", 1, 0, "touch \"$BACKPOCKET_DIR/STOP\"")
	b.start()
	if b.file("failed-boots") != "1" {
		t.Errorf("one failed boot counted twice or not at all: failed-boots %q", b.file("failed-boots"))
	}
}

// Review findings 4c and, in the second pass, 1: a launcher that gives up
// leaves a working stock LAN, DNS included, whatever the daemon left half
// done; only a tunnel that steers LAN traffic (rule 90) stays, as the owner
// chose. The applied marker no longer decides: a later start may have held
// the LAN again.
func TestGivingUpLeavesAStockLAN(t *testing.T) {
	cfg := tunnel.Default()
	// held is a router whose daemon died in a switch: the kill switch and the
	// whole firewall of the last profile are there, the steering rule is not
	// (unless steering).
	held := func(steering bool) *fakerouter.Router {
		r := fakerouter.New()
		if _, err := firewall.Ensure(r, firewall.Plan(firewall.Config{LAN: cfg.LAN, WG: cfg.Iface, DNS: netip.MustParseAddr("10.5.5.1")})); err != nil {
			t.Fatal(err)
		}
		if err := tunnel.Hold(r, cfg); err != nil {
			t.Fatal(err)
		}
		r.Link = true
		if steering {
			if _, err := r.Run("ip", "rule", "add", "iif", cfg.LAN, "lookup", "100", "pref", "90"); err != nil {
				t.Fatal(err)
			}
		}
		return r
	}
	// What holds LAN traffic or its DNS: the jumps into these chains.
	guards := [][4]string{{"iptables", "filter", "INPUT", "HOMENET_IN"}, {"iptables", "nat", "PREROUTING", "HOMENET_PRE"},
		{"ip6tables", "filter", "INPUT", "HOMENET6_IN"}, {"ip6tables", "filter", "FORWARD", "HOMENET6_FWD"}}
	applied := "touch \"$BACKPOCKET_MARKS/applied\""
	removed := "backpocket down removed the rest of the tunnel"
	for _, c := range []struct {
		name     string
		router   *fakerouter.Router // the router before the launcher; nil: as it boots
		secs     int
		then     string
		noBinary bool
		down     string // shell for "backpocket down" instead of the fake one
		limit    string // BACKPOCKET_DOWN_LIMIT
		stays    bool   // the tunnel steers LAN traffic: everything stays
		downLog  string // what the log says about "backpocket down"; "" when it does not run
	}{
		{name: "armed early, fast crashes", secs: 1, downLog: removed},
		{name: "armed early, slow crashes", secs: 100, downLog: removed},
		{name: "no binary", noBinary: true},
		{name: "died in a switch", router: held(false), secs: 1, then: applied, downLog: removed},
		{name: "died in a switch, down fails", router: held(false), secs: 1, then: applied, down: "exit 1",
			downLog: "backpocket down failed or was stopped after 20 s"},
		// Third pass, finding 1: B02 has no timeout command. The LAN is released before "backpocket down" runs, and
		// a down that hangs is killed by the launcher's own watchdog (without it the launcher would wait 30 s, past
		// the 20 s start allows).
		{name: "died in a switch, down hangs", router: held(false), secs: 1, then: applied, down: "exec /bin/sleep 30", limit: "1",
			downLog: "backpocket down failed or was stopped after 1 s"},
		{name: "the tunnel steers", router: held(true), secs: 1, then: applied, stays: true},
	} {
		b := newBoot(t, `{"enabled":true,"profile":"abcdefgh"}`)
		if c.router != nil {
			b.setRouter(c.router)
		}
		b.build("backpocket", "b", c.secs, 1, c.then)
		if c.noBinary {
			if err := os.Remove(filepath.Join(b.dir, "backpocket")); err != nil {
				t.Fatal(err)
			}
		}
		if c.down != "" {
			down := filepath.Join(b.bin, "backpocket-down")
			if err := os.Remove(down); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(down, []byte("#!/bin/sh\n"+c.down+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if c.limit != "" {
			b.env = append(b.env, "BACKPOCKET_DOWN_LIMIT="+c.limit)
		}
		log := b.start()
		r := b.router()
		if !c.noBinary && b.file("stopped") == "<none>" {
			t.Errorf("%s: the launcher did not give up", c.name)
		}
		if c.stays {
			if !r.Steering() || !r.KillSwitch() || !r.KillSwitch6() || !r.Link || !strings.Contains(log, "it stays, as the owner chose") {
				t.Errorf("%s: the tunnel must stay: steering %v kill %v/%v link %v\n%s", c.name, r.Steering(), r.KillSwitch(), r.KillSwitch6(), r.Link, log)
			}
			for _, g := range guards {
				if !r.Hooked(g[0], g[1], g[2], g[3]) {
					t.Errorf("%s: %s gone", c.name, g[3])
				}
			}
			continue
		}
		if len(r.Rules[90]) > 0 || r.KillSwitch() || r.KillSwitch6() {
			t.Errorf("%s: rules left %v / %v", c.name, r.Rules, r.Rules6)
		}
		for _, g := range guards {
			if slices.Contains(r.Chains[g[0]+"/"+g[1]+"/"+g[2]], "-A "+g[2]+" -j "+g[3]) {
				t.Errorf("%s: %s %s still jumps to %s: LAN traffic or DNS stays held", c.name, g[0], g[2], g[3])
			}
		}
		if c.downLog == removed {
			for key := range r.Chains {
				if strings.Contains(key, "HOMENET") {
					t.Errorf("%s: chain left: %s", c.name, key)
				}
			}
			if r.Link {
				t.Errorf("%s: wg0 left", c.name)
			}
		}
		if !strings.Contains(log, "the kill switch and the LAN guards are removed") || c.downLog != "" && !strings.Contains(log, c.downLog) ||
			c.downLog == "" && strings.Contains(log, "backpocket down") {
			t.Errorf("%s: the log must say what went:\n%s", c.name, log)
		}
	}
	// With the tunnel off nothing was armed, and giving up touches nothing.
	b := newBoot(t, `{"enabled":false}`)
	b.build("backpocket", "b", 1, 1, "")
	b.start()
	if _, err := os.Stat(b.state); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the tunnel was off, yet the launcher ran ip: %q", b.router().Calls)
	}
}

// Third pass, finding 2: the firmware's scripts add rules without a
// preference, and with only the kill switch there the kernel puts such a rule
// at 90. The launcher does not take it for the steering: giving up still
// releases the LAN, and neither the launcher nor "backpocket down" deletes it.
func TestGivingUpLeavesAForeignRuleAt90(t *testing.T) {
	b := newBoot(t, `{"enabled":true,"profile":"abcdefgh"}`)
	r := fakerouter.New()
	if err := tunnel.ArmKillSwitch(r, tunnel.Default()); err != nil {
		t.Fatal(err)
	}
	// sbin/multi_pdns_set_router_policy.sh: "ip rule add fwmark $mark/0xff table $table_index".
	if _, err := r.Run("ip", "rule", "add", "fwmark", "0x20000/0xff", "table", "201"); err != nil {
		t.Fatal(err)
	}
	foreign := []string{"fwmark 0x20000/0xff table 201"}
	if !slices.Equal(r.Rules[90], foreign) {
		t.Fatalf("the kernel's choice: %v", r.Rules)
	}
	b.setRouter(r)
	b.build("backpocket", "b", 1, 1, "")
	log := b.start()
	r = b.router()
	if r.KillSwitch() || r.KillSwitch6() || !strings.Contains(log, "the kill switch and the LAN guards are removed") ||
		strings.Contains(log, "it stays, as the owner chose") {
		t.Errorf("the firmware's rule at 90 was taken for the steering: rules %v / %v\n%s", r.Rules, r.Rules6, log)
	}
	if !slices.Equal(r.Rules[90], foreign) {
		t.Errorf("the firmware's rule went: %v", r.Rules)
	}
	for _, c := range r.Calls {
		if strings.HasPrefix(c, "ip rule del pref") || strings.HasPrefix(c, "ip -6 rule del pref") {
			t.Errorf("a rule was deleted by its preference alone: %q", c)
		}
	}
}

// Third pass, finding 3: one launcher at a time. A second one started while
// the first runs (here by the first one's daemon, after a note the first
// one's boot already counted) ends at once with exit 0 and says so: it counts
// nothing and starts nothing. Once the first one ended, the lock is free in
// the same boot; without flock the launcher runs unguarded.
func TestLauncherRunsOnce(t *testing.T) {
	b := newBoot(t, `{"enabled":true,"profile":"abcdefgh"}`)
	b.put("boot-failed", "")
	// Only the first start nests a launcher, so an unguarded one cannot recurse.
	b.build("backpocket", "b", 1, 0, "echo \"version=1.0.0 at=1\" >\"$BACKPOCKET_DIR/slow-start\"\n"+
		"[ $n -eq 1 ] && { \"$TEST_SHELL\" \"$LAUNCHER\"; echo \"second:$?\" >>\"$TRACE\"; }\ntouch \"$BACKPOCKET_DIR/STOP\"")
	log := b.start()
	if got := b.lines(); !slices.Equal(got, []string{"b", "second:0"}) {
		t.Errorf("starts %q\n%s", got, log)
	}
	if strings.Count(log, "another launcher runs in this boot: this one ends") != 1 || strings.Count(log, "boot hook") != 1 ||
		b.file("failed-boots") != "1" {
		t.Errorf("failed-boots %q\n%s", b.file("failed-boots"), log)
	}
	if r := b.router(); len(r.Rules[91]) != 1 || len(r.Rules6[91]) != 1 {
		t.Errorf("the second launcher touched the kill switch: %v / %v", r.Rules, r.Rules6)
	}

	// The same boot, the first launcher gone: the next one runs.
	if err := os.Remove(filepath.Join(b.dir, "STOP")); err != nil {
		t.Fatal(err)
	}
	b.build("backpocket", "b2", 1, 0, "touch \"$BACKPOCKET_DIR/STOP\"")
	log = b.launch()
	if got := b.lines(); !slices.Equal(got, []string{"b2"}) || strings.Count(log, "another launcher runs") != 1 {
		t.Errorf("after the first one ended: starts %q\n%s", got, log)
	}

	// Without flock, or with a markers folder it cannot use, the launcher goes on unguarded.
	for _, c := range []struct {
		name  string
		setup func(b *boot)
	}{
		{"no flock", func(b *boot) {
			if err := os.Remove(filepath.Join(b.bin, "flock")); err != nil {
				t.Fatal(err)
			}
		}},
		{"a file where the folder belongs", func(b *boot) {
			if err := os.RemoveAll(b.marks); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(b.marks, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		b := newBoot(t, "")
		b.run() // a boot (its folder made); run takes away the DISABLE its healthy serve leaves
		b.lines()
		c.setup(b)
		b.build("backpocket", "b", 1, 0, "touch \"$BACKPOCKET_DIR/STOP\"")
		if log := b.launch(); !slices.Equal(b.lines(), []string{"b"}) || strings.Contains(log, "another launcher") {
			t.Errorf("%s: the launcher must run unguarded:\n%s", c.name, log)
		}
	}
}

// Review 2, finding 3: a rollback that fails (here the previous build cannot
// be moved back) is a reason to give up, not to restart the new build forever.
func TestLauncherGivesUpWhenTheRollbackFails(t *testing.T) {
	b := newBoot(t, `{"enabled":true,"profile":"abcdefgh"}`)
	b.put("pending-update", "from=1.0.0 to=1.0.1\n")
	if err := os.Mkdir(filepath.Join(b.dir, "backpocket.prev"), 0o755); err != nil {
		t.Fatal(err)
	}
	b.build("backpocket", "new", 100, 1, "") // too far apart for the crash guard's 2 minutes
	log := b.start()
	want := []string{"new", "sleep:5", "new", "sleep:5", "new", "sleep:5", "new", "sleep:5", "new"}
	if got := b.lines(); !slices.Equal(got, want) {
		t.Errorf("starts %q, want %q\n%s", got, want, log)
	}
	if b.file("stopped") == "<none>" || b.file("rolled-back") != "<none>" || !strings.Contains(log, "the previous build cannot be put back") {
		t.Errorf("stopped %q, rolled-back %q\n%s", b.file("stopped"), b.file("rolled-back"), log)
	}
	if r := b.router(); r.KillSwitch() || r.KillSwitch6() {
		t.Error("giving up must release the LAN")
	}
}

// Review 2, finding 6: only the daemon's own markers count. A healthy marker
// that is a symlink, or sits in a folder that is a symlink, is not trusted:
// the boot counts as failed and the crash guard stops a build that never got
// healthy.
func TestLauncherTrustsOnlyItsOwnMarkers(t *testing.T) {
	for _, c := range []struct {
		name    string
		healthy string // shell: how the fake build leaves its healthy marker
		trusted bool
	}{
		{"a file in the folder", `touch "$BACKPOCKET_MARKS/healthy"`, true},
		{"a symlink", `touch "$TRACE.x"; ln -sf "$TRACE.x" "$BACKPOCKET_MARKS/healthy"`, false},
		{"in a symlinked folder", `mkdir -p "$TRACE.d"; touch "$TRACE.d/healthy"; rm -rf "$BACKPOCKET_MARKS"; ln -s "$TRACE.d" "$BACKPOCKET_MARKS"`, false},
	} {
		b := newBoot(t, "")
		// Failures too far apart for the crash guard's 2 minutes; the sixth start ends the boot.
		b.build("backpocket", "b", 100, 1, c.healthy+"\n[ $n -ge 6 ] && { touch \"$BACKPOCKET_DIR/STOP\"; exit 0; }")
		log := b.start()
		starts := 0
		for _, l := range b.lines() {
			if l == "b" {
				starts++
			}
		}
		if c.trusted && (starts != 6 || b.file("stopped") != "<none>" || b.file("boot-failed") != "<none>") {
			t.Errorf("%s: starts %d, stopped %q, boot-failed %q\n%s", c.name, starts, b.file("stopped"), b.file("boot-failed"), log)
		}
		if !c.trusted && (starts != 5 || b.file("stopped") == "<none>" || b.file("boot-failed") != "") {
			t.Errorf("%s: trusted a fake marker: starts %d, stopped %q, boot-failed %q\n%s", c.name, starts, b.file("stopped"), b.file("boot-failed"), log)
		}
	}
}

func TestLauncherBootGuardLeavesAStockRouter(t *testing.T) {
	b := newBoot(t, `{"enabled":true,"profile":"abcdefgh"}`)
	b.build("backpocket", "b", 1, 1, "") // never healthy
	// Each boot counts at the next one.
	for boot := 1; boot <= 3; boot++ {
		b.start()
		if got := b.file("failed-boots"); got != map[int]string{1: "<none>", 2: "1", 3: "2"}[boot] || b.file("boot-failed") != "" {
			t.Fatalf("boot %d: failed-boots = %q, boot-failed %q", boot, got, b.file("boot-failed"))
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
	if _, err := (install.System{Dir: b.dir, RCLocal: rc}).Hook("install", false); err != nil {
		t.Fatal(err)
	}
	b.start()
	if got := b.lines(); len(got) != 9 || b.file("failed-boots") != "<none>" || b.file("boot-failed") != "" {
		t.Errorf("after hook install: starts %q, failed-boots %q, boot-failed %q", got, b.file("failed-boots"), b.file("boot-failed"))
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
	if b.file("failed-boots") != "<none>" || b.file("boot-failed") != "<none>" {
		t.Error("a healthy start must leave no failed boot")
	}
}

// The updater's swap and the launcher's rollback together: a new build that
// never starts leaves the old build and launcher in place again.
func TestUpdateSwapThenLauncherRollback(t *testing.T) {
	b := newBoot(t, "")
	b.build("backpocket", "old", 1, 0, "touch \"$BACKPOCKET_DIR/STOP\"")
	b.put("start.sh", "the launcher\n")
	b.build("downloaded-binary", "new", 1, 1, "")
	oldBinary := b.file("backpocket")
	if err := update.Swap(b.dir, filepath.Join(b.dir, "downloaded-binary"), "from=1.0.0 to=1.0.1"); err != nil {
		t.Fatal(err)
	}
	if b.file("start.sh") != "the launcher" || b.file("pending-update") != "from=1.0.0 to=1.0.1" {
		t.Fatalf("after the swap: start.sh %q, pending %q", b.file("start.sh"), b.file("pending-update"))
	}
	log := b.start()
	want := []string{"new", "sleep:5", "new", "sleep:5", "new", "sleep:5", "new", "sleep:5", "new", "sleep:5", "old"}
	if got := b.lines(); !slices.Equal(got, want) {
		t.Errorf("starts %q, want %q\n%s", got, want, log)
	}
	for name, content := range map[string]string{"backpocket": oldBinary, "start.sh": "the launcher", "backpocket.prev": "<none>",
		"start.sh.prev": "<none>", "pending-update": "<none>"} {
		if got := b.file(name); got != content {
			t.Errorf("%s = %q, want %q", name, got, content)
		}
	}
	if !strings.HasPrefix(b.file("rolled-back"), "from=1.0.0 to=1.0.1 at=") {
		t.Errorf("rolled-back = %q", b.file("rolled-back"))
	}
}
