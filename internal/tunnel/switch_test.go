package tunnel

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"github.com/devXpro/backpocket/internal/fakerouter"
	"github.com/devXpro/backpocket/internal/wgconf"
)

func newProfile(t *testing.T, addr, dns, endpoint string, psk bool) *wgconf.Profile {
	t.Helper()
	priv, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	peer, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	p := &wgconf.Profile{
		PrivateKey:    priv,
		Address:       netip.MustParsePrefix(addr),
		PeerPublicKey: peer.PublicKey(),
		Endpoint:      endpoint,
		AllowedIPs:    []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")},
	}
	if dns != "" {
		p.DNS = netip.MustParseAddr(dns)
	}
	if psk {
		k, err := wgtypes.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		p.PresharedKey = &k
	}
	return p
}

// resolver answers for the endpoints in ok and fails for every other one.
func resolver(ok ...string) Resolver {
	return func(endpoint string) (*net.UDPAddr, error) {
		if !slices.Contains(ok, endpoint) {
			return nil, errors.New("no such host")
		}
		return &net.UDPAddr{IP: net.IPv4(203, 0, 113, byte(len(endpoint))), Port: 51820}, nil
	}
}

// holds reports whether wg0 holds exactly profile p: keys, peer and address.
func holds(r *fakerouter.Router, p *wgconf.Profile) bool {
	var psk wgtypes.Key
	if p.PresharedKey != nil {
		psk = *p.PresharedKey
	}
	return r.Link && r.Dev.PublicKey == p.PrivateKey.PublicKey() && len(r.Dev.Peers) == 1 &&
		r.Dev.Peers[0].PublicKey == p.PeerPublicKey && r.Dev.Peers[0].PresharedKey == psk &&
		slices.Equal(r.Addrs, []string{p.Address.String()})
}

// dnsMatches reports whether the DNS redirect is exactly the one p needs.
func dnsMatches(r *fakerouter.Router, p *wgconf.Profile) bool {
	if !p.DNS.IsValid() {
		return len(r.DNSTargets()) == 0
	}
	return slices.Equal(r.DNSTargets(), []string{p.DNS.String(), p.DNS.String()})
}

// watch checks the no-leak invariants after every step of the router:
//   - the kill switch rule never disappears;
//   - LAN IPv6 forwarding stays rejected (the IPv4 kill switch does not cover it);
//   - while the steering rule and the table route exist, wg0 holds one of the
//     given profiles completely and the DNS redirect matches that profile;
//   - with guardDNS, LAN DNS to the router stays rejected.
func watch(t *testing.T, r *fakerouter.Router, guardDNS bool, profiles ...*wgconf.Profile) {
	t.Helper()
	r.After = func(call string) {
		if !r.KillSwitch() || !r.KillSwitch6() {
			t.Fatalf("kill switch missing after %q", call)
		}
		if !r.Hooked("ip6tables", "filter", "FORWARD", "HOMENET6_FWD") {
			t.Fatalf("LAN IPv6 not rejected after %q", call)
		}
		if guardDNS && !r.Hooked("iptables", "filter", "INPUT", "HOMENET_IN") {
			t.Fatalf("LAN DNS to the router not rejected after %q", call)
		}
		if !r.Steering() || !r.Route {
			return
		}
		for _, p := range profiles {
			if holds(r, p) && dnsMatches(r, p) {
				return
			}
		}
		t.Fatalf("LAN traffic steered into a half-configured wg0 after %q (addrs %v, DNS %v)", call, r.Addrs, r.DNSTargets())
	}
}

func TestSwitchWhileOnNeverLeaks(t *testing.T) {
	r := fakerouter.New()
	cfg := Default()
	a := newProfile(t, "10.5.5.7/32", "10.5.5.1", "a.example.net:51820", false)
	b := newProfile(t, "10.6.6.9/24", "10.6.6.1", "b.example.net:51820", true)
	b.MTU = 1300
	resolve := resolver(a.Endpoint, b.Endpoint)
	if err := Up(r, r, resolve, cfg, a); err != nil {
		t.Fatal(err)
	}
	if !holds(r, a) || !r.Steering() || !r.KillSwitch() {
		t.Fatalf("not up on A: addrs=%v steering=%v", r.Addrs, r.Steering())
	}
	watch(t, r, true, a, b)
	start := len(r.Calls)
	if err := Switch(r, r, resolve, cfg, b); err != nil {
		t.Fatal(err)
	}
	r.After = nil
	if !holds(r, b) || !r.Steering() || !r.Route || r.MTU != 1300 {
		t.Fatalf("not up on B: addrs=%v steering=%v route=%v mtu=%d", r.Addrs, r.Steering(), r.Route, r.MTU)
	}
	if got := r.DNSTargets(); !slices.Equal(got, []string{"10.6.6.1", "10.6.6.1"}) {
		t.Errorf("DNS redirect = %v, want only the new DNS", got)
	}
	calls := r.Calls[start:]
	steerOff := slices.Index(calls, "ip rule del iif br-lan lookup 100 pref 90")
	configure := slices.Index(calls, "wg set wg0")
	steerOn := slices.Index(calls, "ip rule add iif br-lan lookup 100 pref 90")
	if steerOff < 0 || configure < steerOff || steerOn < configure {
		t.Errorf("order: steering off %d, configure %d, steering on %d in %v", steerOff, configure, steerOn, calls)
	}
	for _, c := range calls {
		if strings.Contains(c, "rule del iif br-lan unreachable") || c == "ip link del dev wg0" {
			t.Errorf("a switch must not run %q", c)
		}
	}
}

func TestSwitchFailureStaysClosed(t *testing.T) {
	r := fakerouter.New()
	cfg := Default()
	a := newProfile(t, "10.5.5.7/32", "10.5.5.1", "a.example.net:51820", false)
	b := newProfile(t, "10.6.6.9/32", "10.6.6.1", "b.example.net:51820", false)
	resolve := resolver(a.Endpoint) // B's endpoint does not resolve
	if err := Up(r, r, resolve, cfg, a); err != nil {
		t.Fatal(err)
	}
	watch(t, r, true, a, b)
	if err := Switch(r, r, resolve, cfg, b); err == nil {
		t.Fatal("want an error")
	}
	if r.Steering() {
		t.Fatal("LAN traffic still flows through the old profile after a failed switch")
	}
	// The watchdog keeps trying B and must not steer into A meanwhile.
	if err := Repair(r, r, resolve, cfg, b, time.Now(), 3*time.Minute); err == nil {
		t.Fatal("repair with an unresolvable endpoint must fail")
	}
	if r.Steering() {
		t.Fatal("repair steered LAN traffic into the old profile")
	}
	// The owner switches back.
	if err := Switch(r, r, resolve, cfg, a); err != nil {
		t.Fatal(err)
	}
	if !holds(r, a) || !r.Steering() {
		t.Errorf("switch back failed: addrs=%v steering=%v", r.Addrs, r.Steering())
	}
}

func TestRepairRebuildsAForeignProfileWithTrafficHeld(t *testing.T) {
	r := fakerouter.New()
	cfg := Default()
	a := newProfile(t, "10.5.5.7/32", "10.5.5.1", "a.example.net:51820", false)
	b := newProfile(t, "10.5.5.7/32", "10.5.5.1", "b.example.net:51820", true) // same address and DNS, other keys
	resolve := resolver(a.Endpoint, b.Endpoint)
	if err := Up(r, r, resolve, cfg, a); err != nil {
		t.Fatal(err)
	}
	r.Handshake = time.Now()
	watch(t, r, true, a, b)
	if err := Repair(r, r, resolve, cfg, b, time.Now(), 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	if !holds(r, b) || !r.Steering() {
		t.Errorf("repair left wg0 on the old profile: steering=%v", r.Steering())
	}
}

func TestSwitchFollowsDNSBothWays(t *testing.T) {
	r := fakerouter.New()
	cfg := Default()
	a := newProfile(t, "10.5.5.7/32", "10.5.5.1", "a.example.net:51820", false)
	c := newProfile(t, "10.7.7.2/32", "", "c.example.net:51820", false)
	resolve := resolver(a.Endpoint, c.Endpoint)
	if err := Up(r, r, resolve, cfg, a); err != nil {
		t.Fatal(err)
	}
	watch(t, r, false, a, c)
	if err := Switch(r, r, resolve, cfg, c); err != nil {
		t.Fatal(err)
	}
	for _, chain := range []string{"iptables/nat/HOMENET_PRE", "iptables/filter/HOMENET_IN"} {
		if _, ok := r.Chains[chain]; ok {
			t.Errorf("%s left over by the profile with DNS", chain)
		}
	}
	if err := Switch(r, r, resolve, cfg, a); err != nil {
		t.Fatal(err)
	}
	if !dnsMatches(r, a) || !r.Hooked("iptables", "nat", "PREROUTING", "HOMENET_PRE") || !r.Hooked("iptables", "filter", "INPUT", "HOMENET_IN") {
		t.Errorf("DNS redirect not back: %v", r.DNSTargets())
	}
}

func TestHoldBlocksLANButNotTheRouter(t *testing.T) {
	r := fakerouter.New()
	cfg := Default()
	if err := Hold(r, cfg); err != nil {
		t.Fatal(err)
	}
	if !r.KillSwitch() || !r.KillSwitch6() || r.Steering() {
		t.Fatalf("kill=%v steering=%v", r.KillSwitch(), r.Steering())
	}
	for _, c := range [][3]string{{"ip6tables", "FORWARD", "HOMENET6_FWD"}, {"ip6tables", "INPUT", "HOMENET6_IN"}, {"iptables", "INPUT", "HOMENET_IN"}} {
		if !r.Hooked(c[0], "filter", c[1], c[2]) {
			t.Errorf("%s %s not hooked", c[0], c[2])
		}
	}
	// The local table (pref 0) still comes first, so the page and the stock
	// web UI on 192.168.0.1 stay reachable from the LAN.
	if !slices.Equal(r.Rules[0], []string{"lookup local"}) {
		t.Errorf("local table rule changed: %v", r.Rules[0])
	}
	n := len(r.Calls)
	if err := Hold(r, cfg); err != nil {
		t.Fatal(err)
	}
	for _, c := range r.Calls[n:] {
		if strings.Contains(c, " -A ") || strings.Contains(c, "rule add") || strings.Contains(c, " -N ") {
			t.Errorf("a second Hold must change nothing, ran %q", c)
		}
	}
}

func TestSwitchArmsTheKillSwitchBeforeResolving(t *testing.T) {
	r := fakerouter.New()
	p := newProfile(t, "10.5.5.7/32", "10.5.5.1", "a.example.net:51820", false)
	if err := Switch(r, r, resolver(), Default(), p); err == nil {
		t.Fatal("want an error")
	}
	if !r.KillSwitch() || !r.KillSwitch6() || !r.Hooked("ip6tables", "filter", "FORWARD", "HOMENET6_FWD") || r.Steering() {
		t.Errorf("an owner's switch-on that cannot resolve must still block: kill=%v steering=%v", r.KillSwitch(), r.Steering())
	}
}

func TestDownLeavesNothingBehind(t *testing.T) {
	r := fakerouter.New()
	cfg := Default()
	p := newProfile(t, "10.5.5.7/32", "10.5.5.1", "a.example.net:51820", false)
	if err := Up(r, r, resolver(p.Endpoint), cfg, p); err != nil {
		t.Fatal(err)
	}
	if !r.KillSwitch() || !r.KillSwitch6() || !r.Steering() {
		t.Fatalf("up: kill=%v kill6=%v steering=%v", r.KillSwitch(), r.KillSwitch6(), r.Steering())
	}
	Down(r, cfg)
	for _, rules := range []map[int][]string{r.Rules, r.Rules6} {
		if len(rules[90]) > 0 || len(rules[91]) > 0 {
			t.Errorf("rules left: %v", rules)
		}
	}
	for key, rules := range r.Chains {
		if strings.Contains(key, "HOMENET") || strings.Contains(strings.Join(rules, " "), "HOMENET") {
			t.Errorf("%s left: %v", key, rules)
		}
	}
	if r.Link {
		t.Error("wg0 left")
	}
	if s := GetStatus(r, r, cfg, time.Now()); s.KillSwitch || s.KillSwitchIPv6 || s.Steering || s.Link {
		t.Errorf("status after down: %+v", s)
	}
}

// Third review pass, finding 2: the firmware's scripts add rules without a
// preference, and with only the kill switch there the kernel puts such a
// rule at 90. Rules of the firmware's at 90 and 91 are never taken for ours:
// the status, Hold, Up and Down go by the selector and leave them be.
func TestForeignRulesAtOurPreferencesStay(t *testing.T) {
	r := fakerouter.New()
	cfg := Default()
	if err := ArmKillSwitch(r, cfg); err != nil {
		t.Fatal(err)
	}
	// sbin/multi_pdns_set_router_policy.sh: "ip rule add fwmark $mark/0xff table $table_index".
	if _, err := r.Run("ip", "rule", "add", "fwmark", "0x20000/0xff", "table", "201"); err != nil {
		t.Fatal(err)
	}
	foreign90 := []string{"fwmark 0x20000/0xff table 201"}
	if !slices.Equal(r.Rules[90], foreign90) {
		t.Fatalf("the kernel's choice for a rule without a preference: %v", r.Rules)
	}
	r.Rules6[91] = []string{"fwmark 0x30000/0xff table 202"}
	r.Rules6[91] = append(r.Rules6[91], "iif br-lan unreachable")
	if s := GetStatus(r, r, cfg, time.Now()); s.Steering || !s.KillSwitch || !s.KillSwitchIPv6 {
		t.Errorf("status: %+v", s)
	}
	if err := Hold(r, cfg); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.Rules[90], foreign90) || r.Steering() || !r.KillSwitch() {
		t.Errorf("Hold took the firmware's rule for the steering: %v", r.Rules)
	}
	p := newProfile(t, "10.5.5.7/32", "10.5.5.1", "a.example.net:51820", false)
	if err := Up(r, r, resolver(p.Endpoint), cfg, p); err != nil {
		t.Fatal(err)
	}
	if !r.Steering() || !slices.Contains(r.Rules[90], foreign90[0]) {
		t.Errorf("up: %v", r.Rules)
	}
	Down(r, cfg)
	if !slices.Equal(r.Rules[90], foreign90) || !slices.Equal(r.Rules6[91], []string{"fwmark 0x30000/0xff table 202"}) || r.KillSwitch() {
		t.Errorf("after down: %v / %v", r.Rules, r.Rules6)
	}
	if HasRules(r, cfg) {
		t.Error("only the firmware's rules are left: HasRules must say no")
	}
}
