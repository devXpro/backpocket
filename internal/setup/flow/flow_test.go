package flow_test

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devXpro/backpocket/internal/setup/fakeworld"
	"github.com/devXpro/backpocket/internal/setup/flow"
	"github.com/devXpro/backpocket/internal/setup/payload"
)

func TestMain(m *testing.M) {
	fakeworld.RunAdbIfChild()
	os.Exit(m.Run())
}

const password = "admin-pass"

var fast = flow.Timing{
	DeviceWait: 600 * time.Millisecond, Poll: 10 * time.Millisecond, RebootDown: 3 * time.Second,
	RebootUp: 3 * time.Second, BPWait: 3 * time.Second, GoneWait: 150 * time.Millisecond, Request: time.Second,
}

type harness struct {
	t       *testing.T
	w       *fakeworld.World
	e       *flow.Engine
	states  <-chan flow.State
	last    flow.State
	diagDir string
}

func newHarness(t *testing.T, setup func(w *fakeworld.World)) *harness {
	t.Helper()
	w := fakeworld.New()
	w.RebootDelay = 300 * time.Millisecond
	if setup != nil {
		setup(w)
	}
	w.Start()
	t.Cleanup(w.Close)
	p, err := payload.Load()
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, w: w, diagDir: t.TempDir()}
	h.e = flow.New(flow.Config{
		Targets: func() []flow.Target {
			return []flow.Target{{Host: "192.168.0.1", StockURL: w.Stock.URL, BackpocketURL: w.BPSrv.URL}}
		},
		Payload: p, AllowDevPayload: true, ADBPath: exe, ADBEnv: w.AdbEnv(), DiagDir: h.diagDir,
		Timing: fast, GOOS: "darwin", SetupVersion: "test",
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	states, stop := h.e.Subscribe()
	t.Cleanup(stop)
	h.states = states
	go h.e.Run(ctx)
	return h
}

// expect waits for a screen that asks something (has actions).
func (h *harness) expect(name string) flow.State {
	h.t.Helper()
	timeout := time.After(60 * time.Second) // generous: under -race every fake adb call starts a race-enabled binary
	for {
		select {
		case st := <-h.states:
			h.last = st
			waiting := len(st.Actions) > 0 && !slices.Equal(st.Actions, []string{"cancel"})
			if st.Screen == name && waiting {
				return st
			}
			if waiting && st.Screen != name {
				h.t.Fatalf("screen %q (error %+v, data %v), want %q; router: %s", st.Screen, st.Error, st.Data, name, h.w.Status())
			}
		case <-timeout:
			h.t.Fatalf("no %q screen; last %q %+v; router: %s", name, h.last.Screen, h.last.Error, h.w.Status())
		}
	}
}

func (h *harness) answer(st flow.State, action string, opts ...func(*flow.Answer)) {
	h.t.Helper()
	a := flow.Answer{Seq: st.Seq, Action: action}
	for _, o := range opts {
		o(&a)
	}
	if err := h.e.Answer(a); err != nil {
		h.t.Fatalf("answer %s on %s: %v", action, st.Screen, err)
	}
}

func withPassword(p string) func(*flow.Answer) { return func(a *flow.Answer) { a.Password = p } }

func withOption(k string, v bool) func(*flow.Answer) {
	return func(a *flow.Answer) { a.Options = map[string]bool{k: v} }
}

// connect walks from the start screen to a router on adb.
func (h *harness) connect(action string) {
	h.t.Helper()
	h.answer(h.expect("home"), action)
	h.answer(h.expect("password"), "submit", withPassword(password))
	h.answer(h.expect("cable"), "continue")
}

func (h *harness) noSecretsInLogs() {
	h.t.Helper()
	h.w.Lock()
	defer h.w.Unlock()
	for _, l := range append(append([]string{}, h.w.ADBLog...), h.w.UbusLog...) {
		if strings.Contains(l, password) {
			h.t.Fatalf("the password went into a command: %s", l)
		}
	}
}

func (h *harness) file(path string) (string, bool) {
	h.w.Lock()
	defer h.w.Unlock()
	b, ok := h.w.Files[path]
	return string(b), ok
}

func (h *harness) noStagedFiles() {
	h.t.Helper()
	for _, p := range h.w.Paths() {
		if strings.HasPrefix(p, "/tmp/") {
			h.t.Fatalf("left behind: %s", p)
		}
	}
}

func (h *harness) usbNormal() {
	h.t.Helper()
	h.w.Lock()
	defer h.w.Unlock()
	if h.w.USBMode != h.w.NormalMode {
		h.t.Fatalf("USB left in %q, want %q", h.w.USBMode, h.w.NormalMode)
	}
	// Only the mode list reported ever goes back: never "rndis" on a router
	// that booted in "user" (macOS has no RNDIS driver).
	for _, m := range h.w.USBSets {
		if m != "debug" && m != h.w.NormalMode {
			h.t.Fatalf("set the USB port to %q; it was %q", m, h.w.NormalMode)
		}
	}
}

func TestFreshInstall(t *testing.T) {
	h := newHarness(t, nil)
	home := h.expect("home")
	if home.Router == nil || home.Router.Model != "MU5250" || !home.Router.Tested || home.Router.Backpocket != "absent" {
		t.Fatalf("router %+v", home.Router)
	}
	if !slices.Contains(home.Actions, "install") {
		t.Fatalf("actions %v", home.Actions)
	}
	h.answer(home, "install")
	h.answer(h.expect("password"), "submit", withPassword(password))
	h.answer(h.expect("cable"), "continue")
	ready := h.expect("ready")
	if ready.Data["copy"] != true || ready.Data["migrate"] != false || ready.Data["autoUpdates"] != "1" {
		t.Fatalf("plan %v", ready.Data)
	}
	h.answer(ready, "install", withOption("autoUpdatesOff", true))
	done := h.expect("done")
	if done.Data["version"] != "0.0.0-dev" || done.Data["url"] != h.w.BPSrv.URL {
		t.Fatalf("done %v", done.Data)
	}
	if b, ok := h.file("/data/backpocket/backpocket"); !ok || !strings.Contains(b, "version=0.0.0-dev") {
		t.Fatal("binary not installed")
	}
	if _, ok := h.file("/data/backpocket/start.sh"); !ok {
		t.Fatal("start.sh not installed")
	}
	h.w.Lock()
	if h.w.Hook != "installed" || h.w.AutoUpdate != "0" || h.w.Rebooted != 1 || h.w.BP != fakeworld.BPCurrent {
		t.Errorf("router after install: %s", "hook="+h.w.Hook+" auto="+h.w.AutoUpdate)
	}
	h.w.Unlock()
	h.usbNormal()
	h.noStagedFiles()
	h.noSecretsInLogs()
	if h.e.Busy() {
		t.Fatal("still busy")
	}
}

func TestInstallKeepsAutomaticUpdatesWhenUnticked(t *testing.T) {
	h := newHarness(t, nil)
	h.connect("install")
	h.answer(h.expect("ready"), "install", withOption("autoUpdatesOff", false))
	h.expect("done")
	if h.w.AutoUpdate != "1" {
		t.Fatal("Automatic Updates changed without the tick")
	}
}

func TestMigrateFromHomenet(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) { w.InstallLegacy() })
	home := h.expect("home")
	if home.Router.Backpocket != "legacy" || !slices.Contains(home.Actions, "update") {
		t.Fatalf("home %+v %v", home.Router, home.Actions)
	}
	h.answer(home, "update")
	h.answer(h.expect("password"), "submit", withPassword(password))
	h.answer(h.expect("cable"), "continue")
	ready := h.expect("ready")
	if ready.Data["migrate"] != true {
		t.Fatalf("plan %v", ready.Data)
	}
	h.answer(ready, "install", withOption("autoUpdatesOff", true))
	h.expect("done")
	for _, p := range h.w.Paths() {
		if strings.HasPrefix(p, "/data/homenet") {
			t.Fatalf("old folder left: %s", p)
		}
	}
	if _, ok := h.file("/data/backpocket/state.json"); !ok {
		t.Fatal("state not migrated")
	}
	if h.w.Hook != "installed" {
		t.Fatalf("hook %s", h.w.Hook)
	}
}

func TestFirmwareWithoutUSBDebugging(t *testing.T) {
	t.Run("object missing", func(t *testing.T) {
		h := newHarness(t, func(w *fakeworld.World) { w.NoUSBCall = true })
		h.answer(h.expect("home"), "install")
		h.answer(h.expect("password"), "submit", withPassword(password))
		h.answer(h.expect("no-usb-debug"), "home")
		h.expect("home")
		h.usbNormal()
		for _, l := range h.w.ADBLog {
			if strings.HasPrefix(l, "-s ") {
				t.Fatalf("adb touched a device: %s", l)
			}
		}
	})
	t.Run("set refused", func(t *testing.T) {
		h := newHarness(t, func(w *fakeworld.World) { w.SetRefused = true })
		h.connect("install")
		h.answer(h.expect("no-usb-debug"), "home")
		h.expect("home")
		h.usbNormal()
	})
}

func countLogins(w *fakeworld.World) int {
	w.Lock()
	defer w.Unlock()
	n := 0
	for _, c := range w.UbusLog {
		if c == "zwrt_web web_login" {
			n++
		}
	}
	return n
}

func TestWrongPassword(t *testing.T) {
	h := newHarness(t, nil)
	h.answer(h.expect("home"), "install")
	h.answer(h.expect("password"), "submit", withPassword("nope"))
	again := h.expect("password")
	if again.Data["wrong"] != true || again.Data["attemptsLeft"] != 4 {
		t.Fatalf("after a wrong password: %v", again.Data)
	}
	h.answer(again, "submit", withPassword(password))
	h.expect("cable")
	if n := countLogins(h.w); n != 2 {
		t.Fatalf("%d logins, want 2 (no retries)", n)
	}
}

func TestLockout(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) { w.FailsLeft = 1 })
	h.answer(h.expect("home"), "install")
	h.answer(h.expect("password"), "submit", withPassword("nope"))
	locked := h.expect("password")
	if secs, _ := locked.Data["lockSeconds"].(int); secs < 290 {
		t.Fatalf("lock: %v", locked.Data)
	}
	h.answer(locked, "submit", withPassword(password))
	h.expect("password")
	if n := countLogins(h.w); n != 1 {
		t.Fatalf("%d logins, want 1: nothing goes out during the lock", n)
	}
}

func TestChargeOnlyCable(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) { w.DataCable = false })
	h.connect("install")
	nd := h.expect("no-device")
	if nd.Data["reason"] != "none" || slices.Contains(nd.Actions, "driver") {
		t.Fatalf("no-device %v %v", nd.Data, nd.Actions)
	}
	if !h.e.Busy() {
		t.Fatal("USB debugging is on: must be busy")
	}
	// The user swaps the cable and tries again.
	h.w.Lock()
	h.w.DataCable = true
	h.w.Unlock()
	h.answer(nd, "retry")
	h.answer(h.expect("ready"), "home")
	h.expect("home")
	h.usbNormal()
	h.noStagedFiles()
}

func TestChargeOnlyCableCancel(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) { w.DataCable = false })
	h.connect("install")
	h.answer(h.expect("no-device"), "cancel")
	h.expect("home")
	h.usbNormal()
	if h.e.Busy() {
		t.Fatal("still busy")
	}
}

func TestLinuxPermissions(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) { w.NoPermission = true })
	h.connect("install")
	nd := h.expect("no-device")
	if nd.Data["reason"] != "permission" {
		t.Fatalf("reason %v", nd.Data)
	}
	h.answer(nd, "cancel")
	h.expect("home")
	h.usbNormal()
}

func TestSessionExpiresWhileUserFindsCable(t *testing.T) {
	h := newHarness(t, nil)
	h.answer(h.expect("home"), "install")
	h.answer(h.expect("password"), "submit", withPassword(password))
	cable := h.expect("cable")
	h.w.ExpireSessions()
	h.answer(cable, "continue")
	h.answer(h.expect("ready"), "home")
	h.expect("home")
	h.usbNormal()
}

func TestSelfcheckProblemStops(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) { w.Problems = []string{"low_space"} })
	h.connect("install")
	p := h.expect("problems")
	if got, _ := p.Data["problems"].([]string); len(got) != 1 || got[0] != "low_space" {
		t.Fatalf("problems %v", p.Data)
	}
	h.answer(p, "home")
	h.expect("home")
	h.usbNormal()
	h.noStagedFiles()
	for _, path := range h.w.Paths() {
		if strings.HasPrefix(path, "/data/") {
			t.Fatalf("wrote %s despite a problem", path)
		}
	}
	if h.w.Hook != "absent" || h.w.Rebooted != 0 {
		t.Fatal("changed the router despite a problem")
	}
}

func TestConflicts(t *testing.T) {
	t.Run("go on", func(t *testing.T) {
		h := newHarness(t, func(w *fakeworld.World) { w.Conflicts = []string{"openu60"} })
		h.connect("install")
		c := h.expect("conflicts")
		if got, _ := c.Data["conflicts"].([]string); len(got) != 1 {
			t.Fatalf("conflicts %v", c.Data)
		}
		h.answer(c, "continue")
		h.answer(h.expect("ready"), "install", withOption("autoUpdatesOff", true))
		h.expect("done")
	})
	t.Run("stop", func(t *testing.T) {
		h := newHarness(t, func(w *fakeworld.World) { w.Conflicts = []string{"dropbear"} })
		h.connect("install")
		h.answer(h.expect("conflicts"), "home")
		h.expect("home")
		h.usbNormal()
		if _, ok := h.file("/data/backpocket/backpocket"); ok {
			t.Fatal("installed after the user stopped")
		}
	})
}

func TestRepairAfterFirmwareUpdate(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) { w.InstallCurrent("0.0.0-dev", false) })
	home := h.expect("home")
	if home.Router.Backpocket != "absent" || !slices.Contains(home.Actions, "repair") {
		t.Fatalf("home %+v %v", home.Router, home.Actions)
	}
	before, _ := h.file("/data/backpocket/backpocket")
	h.answer(home, "repair")
	h.answer(h.expect("password"), "submit", withPassword(password))
	h.answer(h.expect("cable"), "continue")
	ready := h.expect("ready")
	if ready.Data["copy"] != false || ready.Data["from"] != "0.0.0-dev" {
		t.Fatalf("plan %v", ready.Data)
	}
	h.answer(ready, "install", withOption("autoUpdatesOff", true))
	h.expect("done")
	if after, _ := h.file("/data/backpocket/backpocket"); after != before {
		t.Fatal("repair replaced the binary")
	}
	if h.w.Hook != "installed" {
		t.Fatal("hook not back")
	}
	h.noStagedFiles()
}

func TestUpdateOlderBuildByCable(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) {
		w.InstallCurrent("0.0.0-alpha", true)
		w.Files["/data/backpocket/DISABLE"] = []byte("boot guard: never healthy\n")
	})
	home := h.expect("home")
	if home.Router.Backpocket != "current" {
		t.Fatalf("home %+v", home.Router)
	}
	h.answer(home, "update")
	h.answer(h.expect("password"), "submit", withPassword(password))
	h.answer(h.expect("cable"), "continue")
	ready := h.expect("ready")
	if ready.Data["copy"] != true {
		t.Fatalf("plan %v", ready.Data)
	}
	h.answer(ready, "install", withOption("autoUpdatesOff", true))
	if d := h.expect("done"); d.Data["version"] != "0.0.0-dev" {
		t.Fatalf("done %v", d.Data)
	}
	if _, ok := h.file("/data/backpocket/DISABLE"); ok {
		t.Fatal("DISABLE left in place")
	}
}

func TestUninstall(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) { w.InstallCurrent("0.0.0-dev", true) })
	h.answer(h.expect("home"), "remove")
	h.answer(h.expect("remove-confirm"), "continue")
	h.answer(h.expect("password"), "submit", withPassword(password))
	h.answer(h.expect("cable"), "continue")
	h.expect("removed")
	for _, p := range h.w.Paths() {
		if strings.HasPrefix(p, "/data/") || strings.HasPrefix(p, "/tmp/") {
			t.Fatalf("left: %s", p)
		}
	}
	if h.w.Hook != "absent" || h.w.BP != fakeworld.BPNone || h.w.Rebooted != 1 {
		t.Fatalf("router %s", h.w.Status())
	}
	h.usbNormal()
}

func TestDiagnostics(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) { w.InstallLegacy() })
	h.connect("diagnostics")
	done := h.expect("diag-done")
	path, _ := done.Data["path"].(string)
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = zr.Close() }()
	names := map[string]string{}
	for _, f := range zr.File {
		rc, _ := f.Open()
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		names[f.Name] = string(b)
	}
	for _, want := range []string{"README.txt", "selfcheck.json", "hook.json", "logs/homenet/serve.log"} {
		if _, ok := names[want]; !ok {
			t.Errorf("missing %s; have %v", want, names)
		}
	}
	for _, text := range names {
		if strings.Contains(text, "c2VjcmV0") {
			t.Fatal("a private key went into diagnostics")
		}
	}
	if _, ok := names["logs/homenet/state.json"]; ok {
		t.Fatal("state went into diagnostics")
	}
	h.usbNormal()
	h.noStagedFiles()
	if h.w.Rebooted != 0 {
		t.Fatal("diagnostics rebooted the router")
	}
	h.answer(done, "home")
	h.expect("home")
}

func TestUntestedFirmwareNeedsConfirmation(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) { w.Firmware = "CN_MU5250V1.0.0B27" })
	home := h.expect("home")
	if home.Router.Tested {
		t.Fatal("B27 marked tested")
	}
	h.answer(home, "install")
	h.answer(h.expect("untested"), "continue")
	h.expect("password")
}

func TestUnsupportedModel(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) { w.Model = "MU5120" })
	st := h.expect("unsupported")
	if st.Router == nil || st.Router.Model != "MU5120" {
		t.Fatalf("router %+v", st.Router)
	}
}

func TestStaleAnswersIgnored(t *testing.T) {
	h := newHarness(t, nil)
	home := h.expect("home")
	if err := h.e.Answer(flow.Answer{Seq: home.Seq + 1, Action: "install"}); err == nil {
		t.Fatal("an answer for a future screen was taken")
	}
	if err := h.e.Answer(flow.Answer{Seq: home.Seq, Action: "submit"}); err == nil {
		t.Fatal("an action the screen doesn't offer was taken")
	}
	h.answer(home, "install")
	if err := h.e.Answer(flow.Answer{Seq: home.Seq, Action: "install"}); err == nil {
		t.Fatal("a second answer to one screen was taken")
	}
	h.expect("password")
}

// A current Backpocket runs and an old /data/homenet is still there: migrate
// would refuse (backpocket_running), so Setup leaves it and only updates.
func TestUpdateWithLeftoverHomenet(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) {
		w.InstallCurrent("0.0.0-alpha", true)
		w.Files["/data/homenet/state.json"] = []byte(`{"enabled": false}`)
	})
	h.answer(h.expect("home"), "update")
	h.answer(h.expect("password"), "submit", withPassword(password))
	h.answer(h.expect("cable"), "continue")
	ready := h.expect("ready")
	if ready.Data["migrate"] != false || ready.Data["copy"] != true {
		t.Fatalf("plan %v", ready.Data)
	}
	h.answer(ready, "install", withOption("autoUpdatesOff", true))
	h.expect("done")
	for _, p := range h.w.Paths() {
		if strings.HasSuffix(p, ".new") {
			t.Fatalf("temporary file left: %s", p)
		}
	}
}

// B02 boots with its USB port in "user". Cancelling puts back exactly that,
// over the network.
func TestCancelRestoresUserMode(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) { w.DataCable = false })
	h.connect("install")
	h.answer(h.expect("no-device"), "cancel")
	h.expect("home")
	h.usbNormal()
	h.w.Lock()
	defer h.w.Unlock()
	if !slices.Equal(h.w.USBSets, []string{"debug", "user"}) {
		t.Fatalf("USB sets %v, want debug then user", h.w.USBSets)
	}
}

// A port that was in another mode before Setup ("rndis" here) goes back to
// that mode, as list reported it, after a stop with adb connected.
func TestRestoresTheModeListReported(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) {
		w.USBMode, w.NormalMode = "rndis", "rndis"
		w.Problems = []string{"low_space"}
	})
	h.connect("install")
	h.answer(h.expect("problems"), "home")
	h.expect("home")
	h.usbNormal()
	h.w.Lock()
	defer h.w.Unlock()
	if !slices.Equal(h.w.USBSets, []string{"debug", "rndis"}) {
		t.Fatalf("USB sets %v, want debug then rndis", h.w.USBSets)
	}
}

// Without the network (the computer's link was the USB cable), the mode goes
// back over adb with the same stock call.
func TestRestoresOverADBWhenTheNetworkIsGone(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) { w.Problems = []string{"low_space"} })
	h.connect("install")
	p := h.expect("problems")
	h.w.Lock()
	h.w.NetworkDown = true // the stock web is out of reach; adb still answers
	h.w.Unlock()
	h.answer(p, "home")
	h.expect("no-router") // back at the start, the router is out of reach over the network
	h.w.Lock()
	defer h.w.Unlock()
	if h.w.USBMode != "user" || !slices.Equal(h.w.USBSets, []string{"debug", "user"}) {
		t.Fatalf("mode %q, sets %v", h.w.USBMode, h.w.USBSets)
	}
}

// hook install refuses an rc.local that isn't shaped like the stock file.
// On a fresh router the copied files come off again; no reboot, USB back.
func TestUnusualRCLocalOnFreshRouter(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) { w.UnusualRC = true })
	h.connect("install")
	h.answer(h.expect("ready"), "install", withOption("autoUpdatesOff", true))
	failed := h.expect("failed")
	if failed.Error == nil || failed.Error.Key != "err.rclocal_unusual" {
		t.Fatalf("error %+v", failed.Error)
	}
	for _, p := range h.w.Paths() {
		if strings.HasPrefix(p, "/data/") || strings.HasPrefix(p, "/tmp/") {
			t.Fatalf("left on the router: %s", p)
		}
	}
	h.w.Lock()
	if h.w.Rebooted != 0 || h.w.Hook != "absent" || h.w.AutoUpdate != "1" {
		t.Errorf("router changed: %s", "rebooted="+fmt.Sprint(h.w.Rebooted)+" hook="+h.w.Hook+" auto="+h.w.AutoUpdate)
	}
	h.w.Unlock()
	h.usbNormal()
	h.answer(failed, "home")
	h.expect("home")
}

// On a router that already had Backpocket, its files (and settings) stay.
func TestUnusualRCLocalKeepsAnExistingInstall(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) {
		w.InstallCurrent("0.0.0-dev", false)
		w.Files["/data/backpocket/state.json"] = []byte(`{"enabled": true}`)
		w.UnusualRC = true
	})
	h.connect("repair")
	h.answer(h.expect("ready"), "install", withOption("autoUpdatesOff", true))
	if f := h.expect("failed"); f.Error.Key != "err.rclocal_unusual" {
		t.Fatalf("error %+v", f.Error)
	}
	if _, ok := h.file("/data/backpocket/state.json"); !ok {
		t.Fatal("the owner's settings were removed")
	}
	if h.w.Rebooted != 0 {
		t.Fatal("rebooted")
	}
	h.usbNormal()
	h.noStagedFiles()
}

func hookCalls(w *fakeworld.World) []string {
	w.Lock()
	defer w.Unlock()
	return append([]string(nil), w.HookCalls...)
}

// New files (install, update by cable, migrate) get "hook install --fresh",
// which also clears the update leftovers.
func TestFreshHookAfterNewFiles(t *testing.T) {
	for _, tc := range []struct {
		name, action string
		setup        func(*fakeworld.World)
	}{
		{"install", "install", nil},
		{"update by cable", "update", func(w *fakeworld.World) {
			w.InstallCurrent("0.0.0-alpha", true)
			w.Files["/data/backpocket/backpocket.prev"] = []byte("old")
			w.Files["/data/backpocket/pending-update"] = []byte("1.0.1")
		}},
		{"migrate", "update", func(w *fakeworld.World) { w.InstallLegacy() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.setup)
			h.connect(tc.action)
			h.answer(h.expect("ready"), "install", withOption("autoUpdatesOff", true))
			h.expect("done")
			if got := hookCalls(h.w); !slices.Equal(got, []string{"hook install --fresh"}) {
				t.Fatalf("hook calls %v", got)
			}
			for _, name := range []string{"backpocket.prev", "pending-update"} {
				if _, ok := h.file("/data/backpocket/" + name); ok {
					t.Fatalf("%s left after new files", name)
				}
			}
		})
	}
}

// A repair places no files: plain "hook install", so an unfinished update's
// safety net (.prev, pending-update) survives, while the boot guard lifts.
func TestRepairKeepsUpdateSafetyNet(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) {
		w.InstallCurrent("0.0.0-dev", false)
		w.Files["/data/backpocket/backpocket.prev"] = []byte("previous build")
		w.Files["/data/backpocket/pending-update"] = []byte("0.0.0-dev")
		w.Files["/data/backpocket/DISABLE"] = []byte("failed-boots=3")
	})
	h.connect("repair")
	h.answer(h.expect("ready"), "install", withOption("autoUpdatesOff", true))
	h.expect("done")
	if got := hookCalls(h.w); !slices.Equal(got, []string{"hook install"}) {
		t.Fatalf("hook calls %v", got)
	}
	for _, name := range []string{"backpocket.prev", "pending-update"} {
		if _, ok := h.file("/data/backpocket/" + name); !ok {
			t.Fatalf("repair removed %s", name)
		}
	}
	if _, ok := h.file("/data/backpocket/DISABLE"); ok {
		t.Fatal("the boot guard wasn't lifted")
	}
}

// uninstall on an unusual rc.local leaves the line (hook_left): the removed
// screen says so.
func TestUninstallReportsHookLeft(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) {
		w.InstallCurrent("0.0.0-dev", true)
		w.UnusualRC = true
	})
	h.answer(h.expect("home"), "remove")
	h.answer(h.expect("remove-confirm"), "continue")
	h.answer(h.expect("password"), "submit", withPassword(password))
	h.answer(h.expect("cable"), "continue")
	removed := h.expect("removed")
	if removed.Data["hookLeft"] != true {
		t.Fatalf("removed %v", removed.Data)
	}
	if _, ok := h.file("/data/backpocket/backpocket"); ok {
		t.Fatal("folder still there")
	}
	h.usbNormal()
}

// The owner's rc.local: the legacy line with its comment, right before
// "exit 0". After the migrate only Backpocket's line is there, in its place.
func TestMigrateRewritesTheOwnersRCLocal(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) { w.InstallLegacy() })
	before, _ := h.file("/etc/rc.local")
	if !strings.Contains(before, fakeworld.LegacyLine+"\nexit 0\n") {
		t.Fatalf("fake rc.local:\n%s", before)
	}
	h.connect("update")
	h.answer(h.expect("ready"), "install", withOption("autoUpdatesOff", true))
	h.expect("done")
	after, _ := h.file("/etc/rc.local")
	if strings.Contains(after, "/data/homenet") || !strings.HasSuffix(after, fakeworld.HookLine+"\nexit 0\n") {
		t.Fatalf("rc.local after the migrate:\n%s", after)
	}
}

// USB debugging was left on before Setup started: the router is attached
// already and never shows up as a new device. Setup finds it by asking it
// (a phone plugged in too is ignored) and never touches the port's mode.
func TestDebugAlreadyOn(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) {
		w.USBMode = "debug" // NormalMode stays "user": the reboot brings that back
		w.OtherDevices = []string{"PHONE1"}
	})
	h.connect("install")
	h.answer(h.expect("ready"), "install", withOption("autoUpdatesOff", true))
	h.expect("done")
	h.w.Lock()
	defer h.w.Unlock()
	if len(h.w.USBSets) != 0 {
		t.Fatalf("Setup switched the port: %v", h.w.USBSets)
	}
	if h.w.USBMode != "user" || h.w.Hook != "installed" {
		t.Fatalf("after install: usb %q hook %q", h.w.USBMode, h.w.Hook)
	}
}

// Stopping early with debugging already on leaves the port as Setup found it.
func TestDebugAlreadyOnStopLeavesItOn(t *testing.T) {
	h := newHarness(t, func(w *fakeworld.World) {
		w.USBMode = "debug"
		w.Problems = []string{"low_space"}
	})
	h.connect("install")
	h.answer(h.expect("problems"), "home")
	h.expect("home")
	h.noStagedFiles()
	if h.e.Busy() {
		t.Fatal("still busy")
	}
	h.w.Lock()
	defer h.w.Unlock()
	if h.w.USBMode != "debug" || len(h.w.USBSets) != 0 {
		t.Fatalf("usb %q, sets %v", h.w.USBMode, h.w.USBSets)
	}
}

// The page shows how long the router has been restarting: the active step
// carries when it started.
func TestActiveStepCarriesItsStart(t *testing.T) {
	h := newHarness(t, nil)
	h.connect("install")
	h.answer(h.expect("ready"), "install", withOption("autoUpdatesOff", true))
	start := time.Now().Add(-time.Second).UnixMilli()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case st := <-h.states:
			for _, s := range st.Steps {
				if s.ID == "online" && s.State == "active" {
					if s.Since < start || s.Since > time.Now().UnixMilli() {
						t.Fatalf("online since %d, now %d", s.Since, time.Now().UnixMilli())
					}
					return
				}
			}
		case <-timeout:
			t.Fatal("never saw the router restarting")
		}
	}
}
