package clients

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fake answers the commands the tracker runs.
type fake struct {
	stations map[string]string // iface -> iw station dump output; absent = no such device
	offset   string
	clear    string
	ubusDown bool // date and the clear day read fail
	calls    []string
}

func (f *fake) Run(name string, args ...string) (string, error) {
	call := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, call)
	switch {
	case name == "iw":
		out, ok := f.stations[args[1]]
		if !ok {
			return "command failed: No such device (-19)", errors.New("exit status 237")
		}
		return out, nil
	case call == "uci -q show wireless":
		return "wireless.main_2g=wifi-iface\nwireless.main_2g.ifname='wlan0'\nwireless.main_5g.ifname='wlan2'\n" +
			"wireless.guest_2g.ifname='wlan1'\nwireless.guest_5g.ifname='wlan3'\nwireless.wifi0=wifi-device", nil
	case name == "date" && f.ubusDown, strings.Contains(call, "get_wwandst_clearday") && f.ubusDown:
		return "", errors.New("timeout")
	case name == "date":
		return f.offset, nil
	case strings.Contains(call, "get_wwandst_clearday"):
		return f.clear, nil
	case strings.Contains(call, "router_get_modified_lan_hostname"):
		return `{"devices":[{"mac":"aa:bb:cc:00:00:01","hostname":"Kid's iPad"}]}`, nil
	case strings.Contains(call, "router_wireless_access_list"):
		return `{"wireless_access_list_info":[{"mac_address":"AA:BB:CC:00:00:01","hostname":"iPad"},{"mac_address":"aa:bb:cc:00:00:02","hostname":"Pixel-7"}]}`, nil
	case strings.Contains(call, "router_lan_access_list"):
		return `{"lan_access_list_info":[]}`, nil
	case call == "ip -6 neigh show":
		return "fe80::1 dev br-lan lladdr aa:bb:cc:00:00:09 REACHABLE", nil
	}
	return "", fmt.Errorf("fake: unknown command %q", call)
}

func dump(entries ...string) string { return strings.Join(entries, "\n") }

func sta(mac string, rx, tx uint64, connected int) string {
	return fmt.Sprintf("Station %s (on wlanX)\n\tinactive time:\t10 ms\n\trx bytes:\t%d\n\trx packets:\t12\n\ttx bytes:\t%d\n\ttx packets:\t9\n\tsignal:  \t-50 dBm\n\tconnected time:\t%d seconds", mac, rx, tx, connected)
}

const (
	macA = "AA:BB:CC:00:00:01"
	macB = "AA:BB:CC:00:00:02"
)

type env struct {
	t   *testing.T
	f   *fake
	tr  *Tracker
	now time.Time
}

func newEnv(t *testing.T, start time.Time) *env {
	t.Helper()
	e := &env{t: t, f: &fake{stations: map[string]string{"wlan0": "", "wlan2": ""}, offset: "+0100",
		clear: `{"enable":"1","clearday":"1"}`}, now: start}
	dir := t.TempDir()
	for _, n := range []string{"wlan0", "wlan2"} {
		if err := os.MkdirAll(filepath.Join(dir, "net", n), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	e.tr = &Tracker{Runner: e.f, Path: filepath.Join(dir, "clients.json"), ARPPath: filepath.Join(dir, "arp"),
		SysNet: filepath.Join(dir, "net"), Now: func() time.Time { return e.now }, Log: log.New(io.Discard, "", 0)}
	e.tr.Load()
	return e
}

// restart is a new tracker (a new process) on the same file.
func (e *env) restart() {
	e.tr = &Tracker{Runner: e.f, Path: e.tr.Path, ARPPath: e.tr.ARPPath, SysNet: e.tr.SysNet, Now: func() time.Time { return e.now }, Log: e.tr.Log}
	e.tr.Load()
}

func (e *env) poll(d time.Duration) {
	e.now = e.now.Add(d)
	e.tr.Poll()
}

func (e *env) client(mac string) View {
	e.t.Helper()
	v, err := e.tr.Client(mac)
	if err != nil {
		e.t.Fatalf("client %s: %v", mac, err)
	}
	return v
}

var t0 = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

func TestParseStations(t *testing.T) {
	got := parseStations(dump(sta("aa:bb:cc:00:00:01", 100, 200, 30), "Station zz (on wlan2)\n\trx bytes:\t5",
		"Station aa:bb:cc:00:00:02 (on wlan2)\n\trx bytes:\t18446744073709551615\n\ttx bytes:\t7"))
	want := []station{{macA, 100, 200, 30}, {macB, 18446744073709551615, 7, -1}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestParseIfaces(t *testing.T) {
	got := parseIfaces("wireless.main_2g.ifname='wlan0'\nwireless.main_5g.ifname=wlan2\nwireless.guest_6g.ifname='wlan5'\nwireless.mesh_5g.ifname='wlan9'")
	want := []Iface{{"wlan0", "2.4g", false}, {"wlan2", "5g", false}, {"wlan5", "6g", true}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestDeltasSpeedsAndNames(t *testing.T) {
	e := newEnv(t, t0)
	// Connected long before Backpocket started: its counters so far are not counted.
	e.f.stations["wlan2"] = sta(macA, 1000, 5000, 600)
	e.poll(0)
	if v := e.client(macA); v.Today != (Amount{}) || !v.Online || v.Iface != "wlan2" || v.Band != "5g" || v.Guest {
		t.Fatalf("first sight: %+v", v)
	}
	e.f.stations["wlan2"] = sta(macA, 3000, 9000, 602)
	e.poll(2 * time.Second)
	v := e.client(macA)
	if v.Today != (Amount{Down: 4000, Up: 2000}) || v.Month != v.Today || v.DownBps != 2000 || v.UpBps != 1000 {
		t.Fatalf("after a poll: %+v", v)
	}
	if v.Name != "Kid's iPad" {
		t.Fatalf("name %q: the user-set name wins", v.Name)
	}
	if v.CountingSince != "2026-11-30T23:00:00Z" {
		t.Fatalf("counting_since %s, want local midnight of the 1st", v.CountingSince)
	}
}

func TestReassociationAndBandHop(t *testing.T) {
	e := newEnv(t, t0)
	e.f.stations["wlan2"] = sta(macA, 1000, 5000, 600)
	e.poll(0)
	e.f.stations["wlan2"] = sta(macA, 2000, 7000, 602)
	e.poll(2 * time.Second) // +2000 down, +1000 up

	// Re-association on the same band: counters went down, all of the new ones count.
	e.f.stations["wlan2"] = sta(macA, 300, 400, 1)
	e.poll(2 * time.Second)
	if v := e.client(macA); v.Today != (Amount{Down: 2400, Up: 1300}) {
		t.Fatalf("after re-association: %+v", v.Today)
	}

	// Connected time going down alone also means a new association.
	e.f.stations["wlan2"] = sta(macA, 500, 600, 0)
	e.poll(2 * time.Second)
	if v := e.client(macA); v.Today != (Amount{Down: 3000, Up: 1800}) {
		t.Fatalf("after a quick re-association: %+v", v.Today)
	}

	// Band hop: gone from wlan2, new association on wlan0 counted in full.
	e.f.stations["wlan2"] = ""
	e.f.stations["wlan0"] = sta(macA, 50, 80, 1)
	e.poll(2 * time.Second)
	v := e.client(macA)
	if v.Today != (Amount{Down: 3080, Up: 1850}) || v.Iface != "wlan0" || v.Band != "2.4g" {
		t.Fatalf("after band hop: %+v", v)
	}
	// And back: a fresh first sight on wlan2.
	e.f.stations["wlan0"] = ""
	e.f.stations["wlan2"] = sta(macA, 10, 20, 1)
	e.poll(2 * time.Second)
	if v := e.client(macA); v.Today != (Amount{Down: 3100, Up: 1860}) {
		t.Fatalf("after hopping back: %+v", v.Today)
	}
}

func TestMissingInterfaceKeepsReadings(t *testing.T) {
	e := newEnv(t, t0)
	e.f.stations["wlan2"] = sta(macA, 1000, 1000, 600)
	e.poll(0)
	delete(e.f.stations, "wlan2") // Wi-Fi restart: the interface is gone for a moment
	e.poll(2 * time.Second)
	if v := e.client(macA); v.Online {
		t.Fatalf("still online: %+v", v)
	}
	e.f.stations["wlan2"] = sta(macA, 1500, 1200, 610)
	e.poll(2 * time.Second)
	if v := e.client(macA); v.Today != (Amount{Down: 200, Up: 500}) {
		t.Fatalf("after the interface came back: %+v", v.Today)
	}
}

func TestDayAndMonthRollover(t *testing.T) {
	// Local time is UTC+1; the period starts on the 15th.
	e := newEnv(t, time.Date(2026, 12, 14, 22, 59, 0, 0, time.UTC)) // 23:59 local on the 14th
	e.f.clear = `{"enable":"1","clearday":15}`
	e.f.stations["wlan2"] = sta(macA, 0, 0, 1)
	e.poll(0)
	e.f.stations["wlan2"] = sta(macA, 100, 1000, 3)
	e.poll(2 * time.Second)
	if v := e.client(macA); v.Today.Down != 1000 || v.Month.Down != 1000 || v.CountingSince != "2026-11-14T23:00:00Z" {
		t.Fatalf("before midnight: %+v", v)
	}
	e.f.stations["wlan2"] = sta(macA, 200, 3000, 63)
	e.poll(time.Minute) // 00:00 local on the 15th: a new day and a new period
	v := e.client(macA)
	if v.Today.Down != 2000 || v.Month.Down != 2000 || v.CountingSince != "2026-12-14T23:00:00Z" {
		t.Fatalf("after midnight: %+v", v)
	}
	e.f.stations["wlan2"] = sta(macA, 300, 4000, 3663)
	e.poll(time.Hour) // the next day's midnight is still far
	e.now = e.now.Add(24 * time.Hour)
	if v := e.client(macA); v.Today != (Amount{}) || v.Month.Down != 3000 {
		t.Fatalf("next day without a poll: %+v", v)
	}
}

func TestPeriodStart(t *testing.T) {
	d := func(s string) time.Time { x, _ := time.Parse(time.DateOnly, s); return x }
	for _, c := range []struct {
		date string
		cd   int
		want string
	}{
		{"2026-12-23", 1, "2026-12-01"},
		{"2026-12-01", 1, "2026-12-01"},
		{"2026-12-14", 15, "2026-11-15"},
		{"2026-03-05", 31, "2026-02-28"},
		{"2026-02-28", 31, "2026-02-28"},
		{"2026-01-10", 20, "2025-12-20"},
	} {
		if got := periodStart(d(c.date), c.cd).Format(time.DateOnly); got != c.want {
			t.Errorf("%s day %d: %s, want %s", c.date, c.cd, got, c.want)
		}
	}
}

func TestClearDayOff(t *testing.T) {
	e := newEnv(t, t0)
	e.f.clear = `{"enable":"0","clearday":"15"}`
	e.f.stations["wlan2"] = sta(macA, 0, 0, 1)
	e.poll(0)
	if v := e.client(macA); v.CountingSince != "2026-11-30T23:00:00Z" {
		t.Fatalf("counting_since %s, want the 1st", v.CountingSince)
	}
}

func TestUnsetClockDoesNotRollOver(t *testing.T) {
	e := newEnv(t, t0)
	e.f.stations["wlan2"] = sta(macA, 0, 0, 1)
	e.poll(0)
	e.f.stations["wlan2"] = sta(macA, 0, 500, 3)
	e.poll(2 * time.Second)
	e.now = time.Date(2025, 1, 4, 0, 22, 0, 0, time.UTC) // a boot before NTP
	if v := e.client(macA); v.Today.Down != 500 || v.Month.Down != 500 {
		t.Fatalf("unset clock reset the counters: %+v", v)
	}
}

func TestResetAndLimit(t *testing.T) {
	e := newEnv(t, t0)
	e.f.stations["wlan2"] = sta(macA, 0, 0, 1)
	e.poll(0)
	e.f.stations["wlan2"] = sta(macA, 100, 900, 3)
	e.poll(2 * time.Second)
	v, err := e.tr.Reset(macA)
	if err != nil || v.Today != (Amount{}) || v.Month != (Amount{}) || v.CountingSince != "2026-12-23T12:00:02Z" {
		t.Fatalf("reset: %+v %v", v, err)
	}
	if _, err := e.tr.Reset(macB); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reset of an unknown MAC: %v", err)
	}
	e.f.stations["wlan2"] = sta(macA, 150, 1000, 5)
	e.poll(2 * time.Second)
	if v := e.client(macA); v.Today != (Amount{Down: 100, Up: 50}) {
		t.Fatalf("counting after the reset: %+v", v.Today)
	}

	// A limit for a MAC never seen: listed, and applies when it shows up.
	v, err = e.tr.SetLimit(macB, Limit{DownKbps: 5000})
	if err != nil || v.Limit == nil || *v.Limit != (Limit{DownKbps: 5000}) || v.Online {
		t.Fatalf("limit: %+v %v", v, err)
	}
	if l := e.tr.Limits(); len(l) != 1 || l[macB].DownKbps != 5000 {
		t.Fatalf("limits %v", l)
	}
	if list := e.tr.Clients(); len(list) != 2 || list[0].MAC != macA {
		t.Fatalf("list %+v", list)
	}
	v, err = e.tr.SetLimit(macB, Limit{})
	if err != nil || v.Limit != nil || len(e.tr.Limits()) != 0 {
		t.Fatalf("removing: %+v %v", v, err)
	}
	if list := e.tr.Clients(); len(list) != 1 {
		t.Fatalf("a never-seen MAC without a limit is still listed: %+v", list)
	}
}

func TestFailedSaveChangesNothing(t *testing.T) {
	e := newEnv(t, t0)
	e.f.stations["wlan2"] = sta(macA, 0, 0, 1)
	e.poll(0)
	e.f.stations["wlan2"] = sta(macA, 100, 900, 3)
	e.poll(2 * time.Second)
	e.tr.Path = filepath.Join(e.t.TempDir(), "missing", "clients.json")
	if _, err := e.tr.Reset(macA); err == nil {
		t.Fatal("reset saved into a missing directory")
	}
	if _, err := e.tr.SetLimit(macB, Limit{UpKbps: 1000}); err == nil {
		t.Fatal("limit saved into a missing directory")
	}
	if v := e.client(macA); v.Today.Down != 900 {
		t.Fatalf("counters changed: %+v", v)
	}
	if _, err := e.tr.Client(macB); !errors.Is(err, ErrNotFound) || len(e.tr.Limits()) != 0 {
		t.Fatalf("limit kept: %v %v", err, e.tr.Limits())
	}
}

func TestPersistenceRoundTripAndRestart(t *testing.T) {
	e := newEnv(t, t0)
	e.f.stations["wlan2"] = dump(sta(macA, 0, 0, 1), sta(macB, 0, 0, 1))
	e.poll(0)
	e.f.stations["wlan2"] = dump(sta(macA, 100, 1000, 3), sta(macB, 10, 10, 3))
	e.poll(2 * time.Second)
	if _, err := e.tr.SetLimit(macA, Limit{DownKbps: 2000, UpKbps: 1000}); err != nil {
		t.Fatal(err)
	}
	if err := e.tr.Save(); err != nil { // as on SIGTERM
		t.Fatal(err)
	}
	st, err := os.Stat(e.tr.Path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("file: %v %v", st, err)
	}

	// The same associations go on while Backpocket restarts: the gap is counted.
	e.restart()
	e.f.stations["wlan2"] = dump(sta(macA, 150, 1600, 13), sta(macB, 10, 10, 2))
	e.poll(10 * time.Second)
	a := e.client(macA)
	if a.Today != (Amount{Down: 1600, Up: 150}) || a.Limit == nil || a.Limit.DownKbps != 2000 {
		t.Fatalf("A after restart: %+v", a)
	}
	// B re-associated during the restart: all of its new counters are new.
	if b := e.client(macB); b.Today != (Amount{Down: 20, Up: 20}) {
		t.Fatalf("B after restart: %+v", b.Today)
	}
}

func TestRestartAfterRebootCountsNewAssociations(t *testing.T) {
	e := newEnv(t, t0)
	e.f.stations["wlan2"] = sta(macA, 0, 0, 1)
	e.poll(0)
	e.f.stations["wlan2"] = sta(macA, 0, 1000, 3)
	e.poll(2 * time.Second)
	if err := e.tr.Save(); err != nil {
		t.Fatal(err)
	}
	e.restart()
	// After a reboot 5 minutes later the iPhone has been connected 40 s.
	e.f.stations["wlan2"] = sta(macA, 50, 700, 40)
	e.poll(5 * time.Minute)
	if v := e.client(macA); v.Today.Down != 1700 {
		t.Fatalf("after reboot: %+v", v.Today)
	}
}

func TestCorruptFileStartsEmpty(t *testing.T) {
	e := newEnv(t, t0)
	if err := os.WriteFile(e.tr.Path, []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.restart()
	if len(e.tr.Clients()) != 0 {
		t.Fatal("not empty")
	}
	if _, err := os.Stat(e.tr.Path + ".bad"); err != nil {
		t.Fatalf("bad file not kept: %v", err)
	}
}

func TestPrune(t *testing.T) {
	e := newEnv(t, t0)
	e.f.stations["wlan2"] = sta(macA, 0, 0, 1)
	e.poll(0)
	e.f.stations["wlan2"] = ""
	e.poll(63 * 24 * time.Hour)
	if _, err := e.tr.Client(macA); !errors.Is(err, ErrNotFound) {
		t.Fatalf("not pruned: %v", err)
	}
}

func TestMACOf(t *testing.T) {
	e := newEnv(t, t0)
	arp := "IP address       HW type     Flags       HW address            Mask     Device\n" +
		"192.168.0.30     0x1         0x2         aa:bb:cc:00:00:01     *        br-lan\n" +
		"192.168.0.31     0x1         0x0         00:00:00:00:00:00     *        br-lan\n"
	if err := os.WriteFile(e.tr.ARPPath, []byte(arp), 0o600); err != nil {
		t.Fatal(err)
	}
	for ip, want := range map[string]string{"192.168.0.30": macA, "192.168.0.31": "", "192.168.0.99": "",
		"fe80::1": "AA:BB:CC:00:00:09", "nope": ""} {
		if got := e.tr.MACOf(ip); got != want {
			t.Errorf("%s: %q, want %q", ip, got, want)
		}
	}
}

func TestNormalizeMAC(t *testing.T) {
	for in, want := range map[string]string{"aa:bb:cc:dd:ee:ff": "AA:BB:CC:DD:EE:FF", "AA-BB-CC-DD-EE-FF": "AA:BB:CC:DD:EE:FF",
		"aa:bb:cc": "", "": "", "00:00:00:00:00:00:00:01": ""} {
		got, ok := NormalizeMAC(in)
		if got != want || ok != (want != "") {
			t.Errorf("%q: %q %v", in, got, ok)
		}
	}
}

func TestMissingInterfacesAreNotAsked(t *testing.T) {
	e := newEnv(t, t0)
	e.poll(0)
	for _, c := range e.f.calls {
		if strings.HasPrefix(c, "iw dev wlan1") || strings.HasPrefix(c, "iw dev wlan3") {
			t.Fatalf("asked a missing interface: %s", c)
		}
	}
	if !slices.Contains(e.f.calls, "iw dev wlan2 station dump") {
		t.Fatalf("calls %v", e.f.calls)
	}
}

func TestRestartWithFailingUbusKeepsTheMonth(t *testing.T) {
	e := newEnv(t, t0) // the 23rd, clear day 15
	e.f.clear = `{"enable":"1","clearday":"15"}`
	e.f.stations["wlan2"] = sta(macA, 0, 0, 1)
	e.poll(0)
	e.f.stations["wlan2"] = sta(macA, 100, 1000, 3)
	e.poll(2 * time.Second)
	if err := e.tr.Save(); err != nil {
		t.Fatal(err)
	}
	// Backpocket restarts while ubus and date fail (not ready, a timeout).
	e.f.ubusDown = true
	e.restart()
	e.f.stations["wlan2"] = sta(macA, 200, 2000, 8)
	e.poll(3 * time.Second)
	v := e.client(macA)
	if v.Month.Down != 2000 || v.Today.Down != 2000 || v.CountingSince != "2026-12-14T23:00:00Z" {
		t.Fatalf("after a restart with ubus down: %+v", v)
	}
	// The reads are tried again at the next poll, not an hour later.
	e.f.ubusDown = false
	e.f.calls = nil
	e.poll(2 * time.Second)
	if !slices.ContainsFunc(e.f.calls, func(c string) bool { return strings.Contains(c, "get_wwandst_clearday") }) ||
		!slices.Contains(e.f.calls, "date +%z") {
		t.Fatalf("not retried: %v", e.f.calls)
	}
	if v := e.client(macA); v.Month.Down != 2000 {
		t.Fatalf("after ubus came back: %+v", v)
	}
}

func TestFreshStartWithoutUbusDoesNotRollOver(t *testing.T) {
	e := newEnv(t, t0)
	e.f.ubusDown = true
	e.f.clear = `{"enable":"1","clearday":"15"}`
	e.f.stations["wlan2"] = sta(macA, 0, 0, 1)
	e.poll(0)
	e.f.stations["wlan2"] = sta(macA, 100, 1000, 3)
	e.poll(2 * time.Second)
	e.f.ubusDown = false
	e.f.stations["wlan2"] = sta(macA, 100, 1500, 5)
	e.poll(2 * time.Second)
	v := e.client(macA)
	if v.Month.Down != 1500 || v.Today.Down != 1500 || v.CountingSince != "2026-12-14T23:00:00Z" {
		t.Fatalf("the first known clear day zeroed the counts: %+v", v)
	}
}
