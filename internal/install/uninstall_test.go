package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devXpro/backpocket/internal/firewall"
	"github.com/devXpro/backpocket/internal/layout"
	"github.com/devXpro/backpocket/internal/tunnel"
)

// tunnelOn puts what a running daemon leaves in the kernel on the fake
// router: the tunnel with its kill switch and chains, speed limits on two
// Wi-Fi interfaces and an ifb, the accelerator switched off by Backpocket.
func tunnelOn(t *testing.T, f *fakeSys) {
	t.Helper()
	r := f.r
	r.Rules[90] = []string{"iif br-lan lookup 100"}
	r.Rules[91] = []string{"iif br-lan unreachable"}
	r.Rules6[91] = []string{"iif br-lan unreachable"}
	r.Link, r.Up, r.Route = true, true, true
	cfg := tunnel.Default()
	if _, err := firewall.Ensure(r, firewall.AllChains(cfg.LAN, cfg.Iface)); err != nil {
		t.Fatal(err)
	}
	r.Qdiscs = map[string][]string{
		"wlan0": {"htb 1: root", "ingress ffff: ffff:fff1"}, "wlan2": {"htb 1: root", "ingress ffff: ffff:fff1"},
		"ifb0": {"htb 2: root"}, "br-lan": {"noqueue 0: root"}, "rmnet_data0": {"htb 1: root"}, // the stock QoS's own
	}
	r.UCI = map[string]string{"zwrt_router.tmp_router.close_ipa_acce": "1"}
	r.Calls = nil
}

func TestUninstallLeavesAStockRouter(t *testing.T) {
	f := newFakeSys(t)
	oldInstall(f)
	tunnelOn(t, f)
	write(t, filepath.Join(f.s.Dir, layout.Binary), "binary", 0o755)
	write(t, filepath.Join(f.s.Dir, layout.ShaperState), `{"accelerator_off_by_homenet":true}`+"\n", 0o600)
	write(t, filepath.Join(f.s.Dir, layout.PIDFile), "5000\n", 0o644)
	f.spawn(5001, "/bin/sh", filepath.Join(f.s.Dir, layout.Launcher))
	daemon := f.spawn(5000, filepath.Join(f.s.Dir, layout.Binary), "serve", "-dir", f.s.Dir)
	daemon.onTerm = func() {
		if !exists(filepath.Join(f.s.Dir, layout.Stop)) {
			t.Error("the daemon got SIGTERM before STOP was written")
		}
	}
	write(t, f.s.RCLocal, strings.Replace(stockLike, "exit 0\n", LegacyHookLine+"\n"+HookLine+"\nexit 0\n", 1), 0o644)

	res, err := f.s.Uninstall()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Removed, []string{"hook", f.s.Dir, f.s.OldDir}) {
		t.Errorf("removed %q", res.Removed)
	}
	if !slices.Equal(f.signals, []string{"TERM 5001", "TERM 5000", "TERM 4100", "TERM 4242"}) {
		t.Errorf("signals %q", f.signals)
	}
	if got := read(t, f.s.RCLocal); got != stockLike {
		t.Errorf("rc.local:\n%s", got)
	}
	if exists(f.s.Dir) || exists(f.s.OldDir) {
		t.Error("a folder is left")
	}
	r := f.r
	if len(r.Rules[90]) != 0 || len(r.Rules[91]) != 0 || len(r.Rules6[91]) != 0 || r.Link || r.Route {
		t.Errorf("tunnel left: rules %v / %v link=%v", r.Rules, r.Rules6, r.Link)
	}
	for key, rules := range r.Chains {
		if strings.Contains(key, "HOMENET") || strings.Contains(strings.Join(rules, " "), "HOMENET") {
			t.Errorf("chain left: %s %v", key, rules)
		}
	}
	want := map[string][]string{"wlan0": {"mq 0: root"}, "wlan2": {"mq 0: root"}, "br-lan": {"noqueue 0: root"}, "rmnet_data0": {"htb 1: root"}}
	for dev, qs := range want {
		if !slices.Equal(r.Qdiscs[dev], qs) {
			t.Errorf("%s qdiscs %v, want %v", dev, r.Qdiscs[dev], qs)
		}
	}
	if _, ok := r.Qdiscs["ifb0"]; ok {
		t.Errorf("ifb0 still shaped: %v", r.Qdiscs["ifb0"])
	}
	if r.UCI["zwrt_router.tmp_router.close_ipa_acce"] != "0" {
		t.Error("the accelerator must be back on")
	}
	if !slices.ContainsFunc(r.Calls, func(c string) bool { return strings.HasPrefix(c, "conntrack -D -f ipv4 -s 192.168.0.0/24") }) {
		t.Error("LAN connections must be flushed when the tunnel was on")
	}

	// Again: nothing left, nothing to do.
	f.signals = nil
	res, err = f.s.Uninstall()
	if err != nil || len(res.Removed) != 0 || len(f.signals) != 0 {
		t.Errorf("second uninstall: %+v %v %q", res, err, f.signals)
	}
}

func TestTeardownLeavesAStockRouterAlone(t *testing.T) {
	f := newFakeSys(t)
	f.r.Qdiscs = map[string][]string{"wlan0": {"mq 0: root"}, "br-lan": {"noqueue 0: root"}}
	f.r.UCI = map[string]string{"zwrt_router.tmp_router.close_ipa_acce": "1"} // the stock speed limit switched it off
	n := len(f.r.Calls)
	Teardown(f.r, log.New(io.Discard, "", 0), filepath.Join(f.s.Dir, layout.ShaperState))
	for _, c := range f.r.Calls[n:] {
		if strings.HasPrefix(c, "conntrack") || strings.HasPrefix(c, "tc qdisc del") || strings.HasPrefix(c, "sh ") {
			t.Errorf("teardown on a stock router ran %q", c)
		}
	}
	if f.r.UCI["zwrt_router.tmp_router.close_ipa_acce"] != "1" {
		t.Error("the accelerator belongs to the firmware here: it must stay as it is")
	}
}

// Review finding 8: an unusual rc.local does not stop an uninstall. It stays
// as it is: its line does nothing once the folder is gone. Second pass,
// finding 8: the answer says the line is left (hook_left).
func TestUninstallLeavesAnUnusualRCLocalAlone(t *testing.T) {
	for _, c := range []struct {
		rc       string
		hookLeft bool
	}{
		{"if [ -f /x ]; then\n\t" + HookLine + "\nfi\nexit 0\n", true},
		{"if [ -f /x ]; then\n\t" + LegacyHookLine + "\nfi\nexit 0\n", true},
		{"if [ -f /x ]; then\n\techo hi\nfi\nexit 0\n", false}, // unusual, but nothing of Backpocket's in it
	} {
		f := newFakeSys(t)
		write(t, filepath.Join(f.s.Dir, layout.Binary), "binary", 0o755)
		write(t, f.s.RCLocal, c.rc, 0o644)
		var out bytes.Buffer
		if code := Main([]string{"uninstall"}, f.s, &out); code != 0 {
			t.Fatalf("uninstall: exit %d %s", code, out.String())
		}
		var res UninstallResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil || !slices.Equal(res.Removed, []string{f.s.Dir}) || res.HookLeft != c.hookLeft {
			t.Errorf("uninstall over %q: %s (%v)", c.rc, out.String(), err)
		}
		if strings.Contains(out.String(), "hook_left") != c.hookLeft {
			t.Errorf("hook_left must be in the JSON only when the line is left: %s", out.String())
		}
		if read(t, f.s.RCLocal) != c.rc {
			t.Error("an unusual rc.local was changed")
		}
	}
}

// Review 2, finding 4: a Remove whose rc.local step fails takes back the STOP
// (and an old install's DISABLE) it wrote, so the daemon's next exit is not
// taken for an uninstall; the error says why. A STOP that was there before
// stays.
func TestUnhookTakesBackItsStopWhenTheHookStays(t *testing.T) {
	for _, stopBefore := range []bool{false, true} {
		f := newFakeSys(t)
		oldInstall(f)
		write(t, filepath.Join(f.s.Dir, layout.Binary), "binary", 0o755)
		if stopBefore {
			write(t, filepath.Join(f.s.Dir, layout.Stop), "the owner's\n", 0o644)
		}
		write(t, f.s.RCLocal, withHook(stockLike), 0o644)
		etc := filepath.Dir(f.s.RCLocal)
		if err := os.Chmod(etc, 0o555); err != nil { // rc.local cannot be replaced
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(etc, 0o755) })
		changed, _, err := f.s.Unhook()
		var e *Error
		if !errors.As(err, &e) || e.Code != "rclocal_write_failed" || changed {
			t.Fatalf("unhook over a read-only /etc: %v %v", changed, err)
		}
		if got := exists(filepath.Join(f.s.Dir, layout.Stop)); got != stopBefore {
			t.Errorf("STOP there before %v, after %v", stopBefore, got)
		}
		if exists(filepath.Join(f.s.OldDir, layout.Disable)) {
			t.Error("the old install's DISABLE must go too")
		}
		if read(t, f.s.RCLocal) != withHook(stockLike) {
			t.Error("rc.local changed")
		}
	}
}

// Review finding 10: Unhook is what the page's Remove waits for: STOP and the
// hook removal are done when it returns.
func TestUnhookWritesStopAndRemovesTheHook(t *testing.T) {
	f := newFakeSys(t)
	write(t, filepath.Join(f.s.Dir, layout.Binary), "binary", 0o755)
	write(t, f.s.RCLocal, withHook(stockLike), 0o644)
	changed, hookLeft, err := f.s.Unhook()
	if err != nil || !changed || hookLeft || !exists(filepath.Join(f.s.Dir, layout.Stop)) || read(t, f.s.RCLocal) != stockLike {
		t.Errorf("unhook: %v %v, rc.local:\n%s", changed, err, read(t, f.s.RCLocal))
	}
	if len(f.signals) != 0 || !exists(f.s.Dir) {
		t.Error("Unhook must not stop or remove anything yet")
	}
	// Twice: nothing more to do.
	if changed, _, err := f.s.Unhook(); err != nil || changed {
		t.Errorf("second unhook: %v %v", changed, err)
	}
}
